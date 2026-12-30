package vfs

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/pkg/sftp"
	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/agent"
	"golang.org/x/crypto/ssh/knownhosts"
)

// SSHConfig describes how to reach the machine holding the library.
//
// This backend exists for the common case where Stash and its storage live on
// a NAS while custodian runs on a workstation that has no mount. It speaks
// SFTP rather than shelling out to ssh, which matters for a media library:
// filenames routinely contain spaces, '+', '(', "'" and '&', all of which are
// hazards when interpolated into a remote shell command.
type SSHConfig struct {
	Host string
	Port int
	User string

	// KeyFile is an optional private key path. When empty, the agent is tried
	// first, then the usual default key locations.
	KeyFile string
	// Passphrase decrypts KeyFile when it is encrypted.
	Passphrase string
	// Password enables password auth. Prefer keys or the agent.
	Password string

	// KnownHostsFile defaults to ~/.ssh/known_hosts.
	KnownHostsFile string
	// AcceptNewHostKey trusts (and records) an unknown host on first contact,
	// mirroring ssh's StrictHostKeyChecking=accept-new. An already-known host
	// whose key CHANGED is always rejected, regardless of this setting.
	AcceptNewHostKey bool

	// Timeout for the initial connection. Defaults to 15s.
	Timeout time.Duration

	// KeepAlive is how often the session is probed with OpenSSH's keepalive
	// request. Defaults to 30s. A run over a big library holds the session
	// for hours, mostly idle between videos, which is when a NAT table or a
	// sleeping NAS drops it without either end being told.
	KeepAlive time.Duration
}

// SSH is an FS backed by an SFTP session.
type SSH struct {
	client *sftp.Client
	conn   *ssh.Client
	label  string

	// downErr is the connection-level failure that took the backend down, or
	// nil while it is up. It is sticky: there is no reconnect, so every call
	// after it answers ErrBackendDown instead of a fresh-looking error.
	mu      sync.Mutex
	downErr error

	// closing is closed by Close to stop the keepalive goroutine, and
	// keepaliveDone by that goroutine when it has. Both are nil on a backend
	// that runs none.
	closing       chan struct{}
	closeOnce     sync.Once
	keepaliveDone chan struct{}
}

// closeGrace bounds how long Close waits for the SFTP session to end
// politely. On a connection that died without a word that wait never ends by
// itself, and Close is the last thing a run does.
var closeGrace = 5 * time.Second

// isConnectionError tells a failure of the connection from a failure of one
// path. pkg/sftp answers every request on a dead session with "connection
// lost"; the rest are what the transport underneath reports when a write or a
// read hits a closed or reset socket. Permission and not-found errors are
// per-file and deliberately absent.
func isConnectionError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, sftp.ErrSSHFxConnectionLost) || errors.Is(err, sftp.ErrSSHFxNoConnection) {
		return true
	}
	var st *sftp.StatusError
	if errors.As(err, &st) {
		code := st.FxCode()
		return code == sftp.ErrSSHFxConnectionLost || code == sftp.ErrSSHFxNoConnection
	}
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) ||
		errors.Is(err, io.ErrClosedPipe) || errors.Is(err, net.ErrClosed) {
		return true
	}
	var ne net.Error
	return errors.As(err, &ne)
}

// markDown records the failure that took the backend down. The first cause
// wins: it is the one worth reading.
func (s *SSH) markDown(cause error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.downErr == nil {
		s.downErr = cause
	}
}

// ready is every operation's first step: the caller's context, then whether
// the backend is already known to be down.
func (s *SSH) ready(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.downErr != nil {
		return fmt.Errorf("%w: %s: %w", ErrBackendDown, s.label, s.downErr)
	}
	return nil
}

// wrap passes a per-file error through and turns a connection-level one into
// ErrBackendDown, marking the backend down for every later call.
func (s *SSH) wrap(err error) error {
	if !isConnectionError(err) {
		return err
	}
	s.markDown(err)
	return fmt.Errorf("%w: %s: %w", ErrBackendDown, s.label, err)
}

// expandHome resolves a leading ~ in a config-supplied key/known_hosts path.
// The result is a path on this machine's own filesystem, not a Stash path —
// filepath.Join, not path.Join, so it comes out in the OS's own notation.
func expandHome(p string) string {
	if p == "" || !strings.HasPrefix(p, "~") {
		return p
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return p
	}
	return filepath.Join(home, strings.TrimPrefix(p, "~"))
}

const dialTimeout = 15 * time.Second

// authMethods assembles the auth attempts in the order a user would expect:
// explicit key, then agent, then default key locations, then password. All
// keys go into one method: x/crypto uses only the first of each kind. The
// agent signs through its connection, so done is called after the login.
func authMethods(cfg SSHConfig) (methods []ssh.AuthMethod, done func(), err error) {
	done = func() {}
	var keys []ssh.Signer
	add := func(signers ...ssh.Signer) {
		for _, k := range signers {
			// A server gives up after a few keys, so none is offered twice.
			if !slices.ContainsFunc(keys, func(have ssh.Signer) bool {
				return bytes.Equal(have.PublicKey().Marshal(), k.PublicKey().Marshal())
			}) {
				keys = append(keys, k)
			}
		}
	}

	if cfg.KeyFile != "" {
		p := expandHome(cfg.KeyFile)
		buf, err := os.ReadFile(p)
		if err != nil {
			return nil, done, fmt.Errorf("read key %q: %w", p, err)
		}
		signer, err := parseKey(buf, cfg.Passphrase)
		if err != nil {
			return nil, done, fmt.Errorf("parse key %q (encrypted keys need sidecars.ssh.passphrase): %w", p, err)
		}
		add(signer)
	}

	held, agentConn, agentErr := agentSigners(cfg.Timeout)
	if agentConn != nil {
		done = func() { _ = agentConn.Close() }
	}
	add(held...)

	if cfg.KeyFile == "" {
		// Default key locations are on this machine, so filepath — not
		// path — builds them.
		if home, err := os.UserHomeDir(); err == nil {
			for _, name := range []string{"id_ed25519", "id_rsa", "id_ecdsa"} {
				buf, err := os.ReadFile(filepath.Join(home, ".ssh", name))
				if err != nil {
					continue
				}
				if signer, err := parseKey(buf, cfg.Passphrase); err == nil {
					add(signer)
				}
			}
		}
	}
	if len(keys) > 0 {
		methods = append(methods, ssh.PublicKeys(keys...))
	}

	if cfg.Password != "" {
		methods = append(methods, ssh.Password(cfg.Password),
			ssh.KeyboardInteractive(func(_, _ string, qs []string, _ []bool) ([]string, error) {
				ans := make([]string, len(qs))
				for i := range qs {
					ans[i] = cfg.Password
				}
				return ans, nil
			}))
	}

	if len(methods) == 0 {
		done()
		err := errors.New("no usable SSH credentials: set sidecars.ssh.key_file, run ssh-agent, or set a password")
		if agentErr != nil {
			err = fmt.Errorf("%w (%w)", err, agentErr)
		}
		return nil, func() {}, err
	}
	return methods, done, nil
}

// parseKey reads a private key. The passphrase is for keys that have one.
func parseKey(buf []byte, passphrase string) (ssh.Signer, error) {
	signer, err := ssh.ParsePrivateKey(buf)
	var encrypted *ssh.PassphraseMissingError
	if errors.As(err, &encrypted) && passphrase != "" {
		return ssh.ParsePrivateKeyWithPassphrase(buf, []byte(passphrase))
	}
	return signer, err
}

// agentSigners are the keys of the running ssh-agent, if there is one. An
// agent that does not answer within limit is given up.
func agentSigners(limit time.Duration) ([]ssh.Signer, io.Closer, error) {
	sock := os.Getenv("SSH_AUTH_SOCK")
	if sock == "" {
		return nil, nil, nil
	}
	if limit == 0 {
		limit = dialTimeout
	}
	conn, err := net.DialTimeout("unix", sock, limit)
	if err != nil {
		return nil, nil, fmt.Errorf("ssh-agent: %w", err)
	}
	if err := conn.SetDeadline(time.Now().Add(limit)); err != nil {
		_ = conn.Close()
		return nil, nil, fmt.Errorf("ssh-agent: %w", err)
	}
	keys, err := agent.NewClient(conn).Signers()
	if err != nil {
		_ = conn.Close()
		return nil, nil, fmt.Errorf("ssh-agent: %w", err)
	}
	// Signing may wait for the person to confirm it; the login has its own limit.
	_ = conn.SetDeadline(time.Time{})
	return keys, conn, nil
}

// hostKeyCallback verifies the server against known_hosts.
func hostKeyCallback(cfg SSHConfig) (ssh.HostKeyCallback, error) {
	verify, khPath, err := knownHosts(cfg)
	if err != nil {
		return nil, err
	}
	return trustPolicy(cfg, verify, khPath), nil
}

// knownHosts opens known_hosts and returns its strict verifier: the one that
// only ever answers from the file. NewSSH needs it bare as well as wrapped —
// asking the accept-new wrapper about a probe key would record the probe.
func knownHosts(cfg SSHConfig) (ssh.HostKeyCallback, string, error) {
	khPath := expandHome(cfg.KnownHostsFile)
	if khPath == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return nil, "", fmt.Errorf("locate known_hosts: %w", err)
		}
		// known_hosts lives on this machine, so filepath — not path.
		khPath = filepath.Join(home, ".ssh", "known_hosts")
	}

	if _, err := os.Stat(khPath); errors.Is(err, os.ErrNotExist) {
		if !cfg.AcceptNewHostKey {
			return nil, "", fmt.Errorf("%s does not exist; connect once with ssh, or set sidecars.ssh.accept_new_host_key: true", khPath)
		}
		if f, err := os.OpenFile(khPath, os.O_CREATE|os.O_WRONLY, 0o600); err == nil {
			_ = f.Close()
		}
	}

	verify, err := knownhosts.New(khPath)
	if err != nil {
		return nil, "", fmt.Errorf("read %s: %w", khPath, err)
	}
	return verify, khPath, nil
}

// trustPolicy wraps the strict verifier with accept_new_host_key, when set.
func trustPolicy(cfg SSHConfig, verify ssh.HostKeyCallback, khPath string) ssh.HostKeyCallback {
	if !cfg.AcceptNewHostKey {
		return verify
	}
	return func(hostname string, remote net.Addr, key ssh.PublicKey) error {
		err := verify(hostname, remote, key)
		if err == nil {
			return nil
		}
		// A changed key on a KNOWN host is never acceptable — that is what a
		// man-in-the-middle looks like. Only a genuinely unknown host is
		// trusted on first contact.
		var ke *knownhosts.KeyError
		if errors.As(err, &ke) && len(ke.Want) == 0 {
			return appendKnownHost(khPath, hostname, key)
		}
		return err
	}
}

// hostKeyAlgorithmsFor returns the host key algorithms to ask this server
// for: the ones whose key type known_hosts already holds for it, or nil — the
// library's own order — when it holds none.
//
// A server with several host keys presents the first type the CLIENT lists.
// OpenSSH lists ed25519 first and so records an ed25519 line; x/crypto lists
// ecdsa and rsa ahead of it, gets one of those presented, and known_hosts
// then reports a key mismatch for a host it knows perfectly well — by a key
// it was never shown. accept_new_host_key cannot help, because the host is
// not new. OpenSSH avoids this the same way: it moves the types it has on
// record to the front.
//
// The types come from asking the verifier about a key nobody holds and
// reading what it wanted instead (KeyError.Want), which keeps known_hosts'
// own matching — hashed names, wildcards, [host]:port — in one place.
func hostKeyAlgorithmsFor(verify ssh.HostKeyCallback, addr string, remote net.Addr) []string {
	pub, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return nil
	}
	probe, err := ssh.NewPublicKey(pub)
	if err != nil {
		return nil
	}
	var ke *knownhosts.KeyError
	if !errors.As(verify(addr, remote, probe), &ke) {
		return nil
	}

	var algos []string
	seen := map[string]bool{}
	for _, known := range ke.Want {
		if isCertAuthorityLine(known.Filename, known.Line) {
			// The line holds the CA's key, whose type says nothing about the
			// host certificate's. Leave the default, which offers them all.
			return nil
		}
		for _, a := range algorithmsForKeyType(known.Key.Type()) {
			if !seen[a] {
				seen[a] = true
				algos = append(algos, a)
			}
		}
	}
	return algos
}

// algorithmsForKeyType maps a known_hosts key type to the signature
// algorithms a server can use with that key. They are the same name except
// for RSA, where "ssh-rsa" names the key and the server signs with either
// SHA-2 variant or, on an old one, the SHA-1 original. A type this build of
// x/crypto does not implement maps to nothing.
func algorithmsForKeyType(keyType string) []string {
	if keyType == ssh.KeyAlgoRSA {
		return []string{ssh.KeyAlgoRSASHA512, ssh.KeyAlgoRSASHA256, ssh.KeyAlgoRSA}
	}
	if slices.Contains(ssh.SupportedAlgorithms().HostKeys, keyType) ||
		slices.Contains(ssh.InsecureAlgorithms().HostKeys, keyType) {
		return []string{keyType}
	}
	return nil
}

// isCertAuthorityLine reports whether line n (1-based) of a known_hosts file
// is a @cert-authority entry. knownhosts.KnownKey does not carry the marker.
func isCertAuthorityLine(file string, n int) bool {
	buf, err := os.ReadFile(file)
	if err != nil {
		return false
	}
	lines := strings.Split(string(buf), "\n")
	if n < 1 || n > len(lines) {
		return false
	}
	return strings.HasPrefix(strings.TrimSpace(lines[n-1]), "@cert-authority")
}

func appendKnownHost(khPath, hostname string, key ssh.PublicKey) error {
	f, err := os.OpenFile(khPath, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return fmt.Errorf("record new host key: %w", err)
	}
	defer func() { _ = f.Close() }()
	_, err = f.WriteString(knownhosts.Line([]string{hostname}, key) + "\n")
	return err
}

// NewSSH dials the host and opens an SFTP session.
func NewSSH(ctx context.Context, cfg SSHConfig) (*SSH, error) {
	if cfg.Host == "" {
		return nil, errors.New("sidecars.ssh.host is required")
	}
	if cfg.User == "" {
		return nil, errors.New("sidecars.ssh.user is required")
	}
	if cfg.Port == 0 {
		cfg.Port = 22
	}
	if cfg.Timeout == 0 {
		cfg.Timeout = dialTimeout
	}
	if cfg.KeepAlive == 0 {
		cfg.KeepAlive = 30 * time.Second
	}

	auths, done, err := authMethods(cfg)
	if err != nil {
		return nil, err
	}
	defer done()
	verify, khPath, err := knownHosts(cfg)
	if err != nil {
		return nil, err
	}

	addr := net.JoinHostPort(cfg.Host, fmt.Sprint(cfg.Port))
	d := net.Dialer{Timeout: cfg.Timeout}
	rawConn, err := d.DialContext(ctx, "tcp", addr)
	if err != nil {
		return nil, fmt.Errorf("dial %s: %w", addr, err)
	}

	// ClientConfig.Timeout is only honoured by ssh.Dial, for the TCP connect
	// already done above; ssh.NewClientConn has no deadline of its own. A
	// server that accepts and then says nothing — a port forward to a host
	// that is down, a NAS half asleep — would hold the handshake forever. The
	// deadline sits on the socket until the SFTP session is open and comes
	// off after: left on, it would cut a healthy session off mid-run.
	if err := rawConn.SetDeadline(time.Now().Add(cfg.Timeout)); err != nil {
		_ = rawConn.Close()
		return nil, fmt.Errorf("set the handshake deadline for %s: %w", addr, err)
	}
	stopOnCancel := context.AfterFunc(ctx, func() { _ = rawConn.Close() })
	defer stopOnCancel()

	c, chans, reqs, err := ssh.NewClientConn(rawConn, addr, &ssh.ClientConfig{
		User:              cfg.User,
		Auth:              auths,
		HostKeyCallback:   trustPolicy(cfg, verify, khPath),
		HostKeyAlgorithms: hostKeyAlgorithmsFor(verify, addr, rawConn.RemoteAddr()),
		Timeout:           cfg.Timeout,
	})
	if err != nil {
		_ = rawConn.Close()
		return nil, fmt.Errorf("ssh handshake with %s (within %s): %w", addr, cfg.Timeout, err)
	}
	conn := ssh.NewClient(c, chans, reqs)

	sc, err := sftp.NewClient(conn)
	if err != nil {
		_ = conn.Close()
		return nil, fmt.Errorf("start sftp on %s (is the sftp subsystem enabled?): %w", addr, err)
	}
	if err := rawConn.SetDeadline(time.Time{}); err != nil {
		_ = sc.Close()
		_ = conn.Close()
		return nil, fmt.Errorf("clear the handshake deadline for %s: %w", addr, err)
	}

	s := &SSH{
		client: sc, conn: conn, label: fmt.Sprintf("ssh://%s@%s", cfg.User, addr),
		closing: make(chan struct{}), keepaliveDone: make(chan struct{}),
	}
	go s.keepalive(cfg.KeepAlive)
	return s, nil
}

// keepalive probes the session every interval until Close, and takes the
// backend down when a probe fails or goes unanswered.
//
// Without it a connection that died quietly is only discovered by the next
// SFTP call — which, on a socket nobody has closed, waits for the kernel's
// TCP timeout, many minutes into a run that is holding a lock on nothing.
// "keepalive@openssh.com" is the request OpenSSH's own ServerAliveInterval
// sends; any reply, including "unknown request", proves the far end is there.
func (s *SSH) keepalive(interval time.Duration) {
	defer close(s.keepaliveDone)
	tick := time.NewTicker(interval)
	defer tick.Stop()
	for {
		select {
		case <-s.closing:
			return
		case <-tick.C:
		}
		if err := s.probe(interval); err != nil {
			select {
			case <-s.closing:
				// Close got there first: the probe failed because we hung
				// up, which is not the backend going down.
			default:
				s.markDown(fmt.Errorf("keepalive: %w", err))
				// Unblocks any SFTP call waiting on a socket that will never
				// answer; they fail as connection-lost and read ErrBackendDown.
				_ = s.conn.Close()
			}
			return
		}
	}
}

// probe sends one keepalive and waits up to timeout for the reply.
// ssh.Client.SendRequest has no deadline of its own, hence the goroutine.
func (s *SSH) probe(timeout time.Duration) error {
	replied := make(chan error, 1)
	go func() {
		_, _, err := s.conn.SendRequest("keepalive@openssh.com", true, nil)
		replied <- err
	}()
	wait := time.NewTimer(timeout)
	defer wait.Stop()
	select {
	case err := <-replied:
		return err
	case <-wait.C:
		return fmt.Errorf("no reply within %s", timeout)
	case <-s.closing:
		return nil
	}
}

func (s *SSH) Describe() string { return s.label }

func (s *SSH) Close() error {
	s.closeOnce.Do(func() {
		if s.closing != nil {
			close(s.closing)
		}
	})

	var first error
	switch {
	case s.client == nil:
	case s.conn == nil:
		first = s.client.Close()
	default:
		// Ending the SFTP session waits for the server to acknowledge it,
		// which a dead connection never does. Closing the transport below
		// releases the wait either way.
		ended := make(chan error, 1)
		go func() { ended <- s.client.Close() }()
		grace := time.NewTimer(closeGrace)
		defer grace.Stop()
		select {
		case first = <-ended:
		case <-grace.C:
		}
	}
	if s.conn != nil {
		if err := s.conn.Close(); err != nil && first == nil && !errors.Is(err, net.ErrClosed) {
			first = err
		}
	}
	if s.keepaliveDone != nil {
		<-s.keepaliveDone
	}
	return first
}

func (s *SSH) ReadDir(ctx context.Context, dir string) ([]Entry, error) {
	if err := s.ready(ctx); err != nil {
		return nil, err
	}
	entries, err := s.client.ReadDir(dir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, s.wrap(fmt.Errorf("list %q: %w", dir, err))
	}
	out := make([]Entry, 0, len(entries))
	for _, e := range entries {
		out = append(out, Entry{Name: e.Name(), IsDir: e.IsDir(), Size: e.Size(), Link: e.Mode()&os.ModeSymlink != 0})
	}
	return out, nil
}

func (s *SSH) Open(ctx context.Context, p string) (io.ReadCloser, error) {
	if err := s.ready(ctx); err != nil {
		return nil, err
	}
	f, err := s.client.Open(p)
	if err != nil {
		return nil, s.wrap(fmt.Errorf("open %q: %w", p, err))
	}
	return f, nil
}

func (s *SSH) Exists(ctx context.Context, p string) (bool, error) {
	if err := s.ready(ctx); err != nil {
		return false, err
	}
	_, err := s.client.Lstat(p)
	if err == nil {
		return true, nil
	}
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	return false, s.wrap(fmt.Errorf("stat %q: %w", p, err))
}

func (s *SSH) MkdirAll(ctx context.Context, dir string) error {
	if err := s.ready(ctx); err != nil {
		return err
	}
	if err := s.client.MkdirAll(dir); err != nil {
		return s.wrap(fmt.Errorf("mkdir %q: %w", dir, err))
	}
	return nil
}

func (s *SSH) Rename(ctx context.Context, src, dst string) error {
	if err := s.ready(ctx); err != nil {
		return err
	}
	if ok, err := s.Exists(ctx, src); err != nil {
		return err
	} else if !ok {
		return fmt.Errorf("%w: %s", ErrNotExist, src)
	}
	if ok, err := s.Exists(ctx, dst); err != nil {
		return err
	} else if ok {
		return fmt.Errorf("%w: %s", ErrExist, dst)
	}
	if err := s.client.MkdirAll(path.Dir(dst)); err != nil {
		return s.wrap(fmt.Errorf("mkdir for %q: %w", dst, err))
	}
	err := s.client.Rename(src, dst)
	if err == nil {
		return nil
	}
	if isConnectionError(err) {
		return s.wrap(fmt.Errorf("rename %q: %w", src, err))
	}
	// A NAS library often spans several mounts, where the server refuses a
	// rename across them. Fall back to streaming the file over.
	return s.copyThenRemove(src, dst)
}

func (s *SSH) copyThenRemove(src, dst string) error {
	in, err := s.client.Open(src)
	if err != nil {
		return s.wrap(fmt.Errorf("open %q: %w", src, err))
	}
	defer func() { _ = in.Close() }()

	tmp := dst + ".sj-partial"
	out, err := s.client.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_TRUNC)
	if err != nil {
		return s.wrap(fmt.Errorf("create %q: %w", tmp, err))
	}
	if _, err := io.Copy(out, in); err != nil {
		_ = out.Close()
		_ = s.client.Remove(tmp)
		return s.wrap(fmt.Errorf("copy %q → %q: %w", src, dst, err))
	}
	if err := out.Close(); err != nil {
		_ = s.client.Remove(tmp)
		return s.wrap(fmt.Errorf("close %q: %w", tmp, err))
	}
	if err := s.client.Rename(tmp, dst); err != nil {
		_ = s.client.Remove(tmp)
		return s.wrap(fmt.Errorf("finalise %q: %w", dst, err))
	}
	if err := s.client.Remove(src); err != nil {
		return s.wrap(fmt.Errorf("copied to %q but could not remove original %q: %w", dst, src, err))
	}
	return nil
}

func (s *SSH) Create(ctx context.Context, p string) (io.WriteCloser, error) {
	if err := s.ready(ctx); err != nil {
		return nil, err
	}
	if err := s.client.MkdirAll(path.Dir(p)); err != nil {
		return nil, s.wrap(fmt.Errorf("mkdir for %q: %w", p, err))
	}
	f, err := s.client.OpenFile(p, os.O_WRONLY|os.O_CREATE|os.O_TRUNC)
	if err != nil {
		return nil, s.wrap(fmt.Errorf("create %q: %w", p, err))
	}
	return f, nil
}

func (s *SSH) Remove(ctx context.Context, p string) error {
	if err := s.ready(ctx); err != nil {
		return err
	}
	if err := s.client.Remove(p); err != nil && !errors.Is(err, os.ErrNotExist) {
		return s.wrap(fmt.Errorf("remove %q: %w", p, err))
	}
	return nil
}
