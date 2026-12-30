package vfs

import (
	"context"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"errors"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/pkg/sftp"
	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/knownhosts"
)

// testSSHServer is an in-process SSH server on a loopback socket, serving the
// in-memory SFTP handler. Unlike newSFTPTestClient's pipe it goes through
// NewSSH itself — the TCP dial, the handshake and host key verification —
// which is where these tests' subjects live.
type testSSHServer struct {
	host string
	port int

	// keepalives counts the keepalive@openssh.com requests received.
	keepalives atomic.Int32
	// mute makes the server swallow keepalives without replying, the way a
	// connection that is still open but no longer going anywhere behaves.
	mute atomic.Bool
}

func ed25519HostKey(t *testing.T) ssh.Signer {
	t.Helper()
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("ed25519.GenerateKey: %v", err)
	}
	s, err := ssh.NewSignerFromKey(priv)
	if err != nil {
		t.Fatalf("NewSignerFromKey: %v", err)
	}
	return s
}

func ecdsaHostKey(t *testing.T) ssh.Signer {
	t.Helper()
	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("ecdsa.GenerateKey: %v", err)
	}
	s, err := ssh.NewSignerFromKey(priv)
	if err != nil {
		t.Fatalf("NewSignerFromKey: %v", err)
	}
	return s
}

func newTestSSHServer(t *testing.T, hostKeys ...ssh.Signer) *testSSHServer {
	t.Helper()
	return newTestSSHServerWith(t, func(*ssh.ServerConfig) {}, hostKeys...)
}

func newTestSSHServerWith(t *testing.T, change func(*ssh.ServerConfig), hostKeys ...ssh.Signer) *testSSHServer {
	t.Helper()
	cfg := &ssh.ServerConfig{
		PasswordCallback: func(_ ssh.ConnMetadata, pw []byte) (*ssh.Permissions, error) {
			if string(pw) == "pw" {
				return nil, nil
			}
			return nil, errors.New("wrong password")
		},
	}
	change(cfg)
	for _, k := range hostKeys {
		cfg.AddHostKey(k)
	}

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	tcp := ln.Addr().(*net.TCPAddr)
	srv := &testSSHServer{host: "127.0.0.1", port: tcp.Port}

	go func() {
		for {
			raw, err := ln.Accept()
			if err != nil {
				return
			}
			t.Cleanup(func() { _ = raw.Close() })
			go srv.serve(raw, cfg)
		}
	}()
	return srv
}

func (s *testSSHServer) serve(raw net.Conn, cfg *ssh.ServerConfig) {
	conn, chans, reqs, err := ssh.NewServerConn(raw, cfg)
	if err != nil {
		return
	}
	defer func() { _ = conn.Close() }()

	go func() {
		for req := range reqs {
			if req.Type == "keepalive@openssh.com" {
				s.keepalives.Add(1)
				if s.mute.Load() {
					continue
				}
			}
			if req.WantReply {
				_ = req.Reply(false, nil)
			}
		}
	}()

	for nc := range chans {
		if nc.ChannelType() != "session" {
			_ = nc.Reject(ssh.UnknownChannelType, "session only")
			continue
		}
		ch, chReqs, err := nc.Accept()
		if err != nil {
			return
		}
		go func() {
			for req := range chReqs {
				ok := req.Type == "subsystem" && strings.Contains(string(req.Payload), "sftp")
				_ = req.Reply(ok, nil)
				if ok {
					go func() {
						_ = sftp.NewRequestServer(ch, sftp.InMemHandler()).Serve()
						_ = ch.Close() // as sshd does when the subsystem exits
					}()
				}
			}
		}()
	}
}

// knownHostsAddr is the name known_hosts files a non-default port under.
func (s *testSSHServer) knownHostsAddr() string {
	return knownhosts.Normalize(net.JoinHostPort(s.host, strconv.Itoa(s.port)))
}

// sshTestEnv keeps NewSSH away from the developer's own keys, agent and
// known_hosts, and returns a home directory to put a known_hosts in.
func sshTestEnv(t *testing.T) string {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("SSH_AUTH_SOCK", "")
	return home
}

func (s *testSSHServer) config(knownHosts string) SSHConfig {
	return SSHConfig{
		Host: s.host, Port: s.port, User: "me", Password: "pw",
		KnownHostsFile: knownHosts, Timeout: 5 * time.Second,
	}
}

// The reported failure. OpenSSH negotiates ed25519 first and records that one
// line; Go's default order prefers ecdsa, so a server holding both presents
// its ecdsa key, and known_hosts — which knows this host, by another key —
// answers "key mismatch". accept_new_host_key cannot help: the host is known.
func TestNewSSH_KnownHostIsVerifiedByTheKeyTypeOnRecord(t *testing.T) {
	for _, acceptNew := range []bool{false, true} {
		home := sshTestEnv(t)
		ed, ec := ed25519HostKey(t), ecdsaHostKey(t)
		srv := newTestSSHServer(t, ed, ec)
		kh := filepath.Join(home, "known_hosts")
		writeKnownHosts(t, kh, srv.knownHostsAddr(), ed.PublicKey())

		cfg := srv.config(kh)
		cfg.AcceptNewHostKey = acceptNew
		fs, err := NewSSH(context.Background(), cfg)
		if err != nil {
			t.Fatalf("accept_new=%v: NewSSH to a correctly known host: %v", acceptNew, err)
		}
		if _, err := fs.ReadDir(context.Background(), "/"); err != nil {
			t.Errorf("accept_new=%v: ReadDir over the new session: %v", acceptNew, err)
		}
		_ = fs.Close()

		// Nothing was learned on the side: the file still holds the one line.
		body, err := os.ReadFile(kh)
		if err != nil {
			t.Fatal(err)
		}
		if n := strings.Count(strings.TrimSpace(string(body)), "\n") + 1; n != 1 {
			t.Errorf("accept_new=%v: known_hosts now has %d lines, want the original 1:\n%s", acceptNew, n, body)
		}
	}
}

// An RSA line is the case the name mapping exists for: known_hosts says
// "ssh-rsa", and a current server signs with rsa-sha2-512 or -256. Offering
// the bare key type alone would find no algorithm in common.
func TestNewSSH_KnownHostWithAnRSAKeyOnRecord(t *testing.T) {
	home := sshTestEnv(t)
	priv, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("rsa.GenerateKey: %v", err)
	}
	rsaKey, err := ssh.NewSignerFromKey(priv)
	if err != nil {
		t.Fatalf("NewSignerFromKey: %v", err)
	}
	srv := newTestSSHServer(t, ecdsaHostKey(t), rsaKey)
	kh := filepath.Join(home, "known_hosts")
	writeKnownHosts(t, kh, srv.knownHostsAddr(), rsaKey.PublicKey())

	fs, err := NewSSH(context.Background(), srv.config(kh))
	if err != nil {
		t.Fatalf("NewSSH to a host known by its RSA key: %v", err)
	}
	_ = fs.Close()
}

// Narrowing the algorithms to the type on record must not turn a changed key
// into an accepted one.
func TestNewSSH_AChangedKeyOfTheRecordedTypeIsStillRejected(t *testing.T) {
	home := sshTestEnv(t)
	srv := newTestSSHServer(t, ed25519HostKey(t), ecdsaHostKey(t))
	kh := filepath.Join(home, "known_hosts")
	writeKnownHosts(t, kh, srv.knownHostsAddr(), ed25519HostKey(t).PublicKey()) // some other ed25519 key

	cfg := srv.config(kh)
	cfg.AcceptNewHostKey = true
	if fs, err := NewSSH(context.Background(), cfg); err == nil {
		_ = fs.Close()
		t.Fatal("NewSSH accepted a host whose recorded key does not match")
	}
}

// An unknown host has no type on record, so the library's own order stands
// and accept_new_host_key works as before.
func TestNewSSH_UnknownHostStillFollowsAcceptNew(t *testing.T) {
	home := sshTestEnv(t)
	srv := newTestSSHServer(t, ed25519HostKey(t), ecdsaHostKey(t))
	kh := filepath.Join(home, "known_hosts")

	if fs, err := NewSSH(context.Background(), srv.config(kh)); err == nil {
		_ = fs.Close()
		t.Fatal("NewSSH trusted an unknown host without accept_new_host_key")
	}

	cfg := srv.config(kh)
	cfg.AcceptNewHostKey = true
	fs, err := NewSSH(context.Background(), cfg)
	if err != nil {
		t.Fatalf("NewSSH with accept_new_host_key: %v", err)
	}
	_ = fs.Close()
	body, _ := os.ReadFile(kh)
	if !strings.Contains(string(body), srv.knownHostsAddr()) {
		t.Errorf("the new host was not recorded:\n%s", body)
	}

	// And the recorded line is enough to come back without accept_new.
	fs, err = NewSSH(context.Background(), srv.config(kh))
	if err != nil {
		t.Fatalf("NewSSH to the host just recorded: %v", err)
	}
	_ = fs.Close()
}

func TestHostKeyAlgorithmsFor(t *testing.T) {
	ed, ec := ed25519HostKey(t).PublicKey(), ecdsaHostKey(t).PublicKey()
	addr := "nas.example:22"
	remote := &net.TCPAddr{IP: net.IPv4(192, 0, 2, 1), Port: 22}

	for _, tc := range []struct {
		name  string
		lines []string
		want  []string
	}{
		{"unknown host", nil, nil},
		{"ed25519 only", []string{knownhosts.Line([]string{"nas.example"}, ed)}, []string{ssh.KeyAlgoED25519}},
		{"two types, in the file's order", []string{
			knownhosts.Line([]string{"nas.example"}, ec), knownhosts.Line([]string{"nas.example"}, ed),
		}, []string{ssh.KeyAlgoECDSA256, ssh.KeyAlgoED25519}},
		{"another host's line is not this host's", []string{knownhosts.Line([]string{"other.example"}, ed)}, nil},
		{"a certificate authority leaves the default alone", []string{
			"@cert-authority nas.example " + strings.TrimSpace(string(ssh.MarshalAuthorizedKey(ed))),
		}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			kh := filepath.Join(t.TempDir(), "known_hosts")
			if err := os.WriteFile(kh, []byte(strings.Join(tc.lines, "\n")+"\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			verify, err := knownhosts.New(kh)
			if err != nil {
				t.Fatalf("knownhosts.New: %v", err)
			}
			got := hostKeyAlgorithmsFor(verify, addr, remote)
			if strings.Join(got, ",") != strings.Join(tc.want, ",") {
				t.Errorf("hostKeyAlgorithmsFor = %v, want %v", got, tc.want)
			}
		})
	}
}

// An ssh-rsa line in known_hosts names the key, not the signature: the server
// may sign with either SHA-2 variant, and both must be offered before the
// SHA-1 original.
func TestAlgorithmsForKeyType(t *testing.T) {
	for _, tc := range []struct {
		keyType string
		want    []string
	}{
		{ssh.KeyAlgoRSA, []string{ssh.KeyAlgoRSASHA512, ssh.KeyAlgoRSASHA256, ssh.KeyAlgoRSA}},
		{ssh.KeyAlgoED25519, []string{ssh.KeyAlgoED25519}},
		{ssh.KeyAlgoECDSA384, []string{ssh.KeyAlgoECDSA384}},
		{"no-such-algorithm", nil},
	} {
		if got := algorithmsForKeyType(tc.keyType); strings.Join(got, ",") != strings.Join(tc.want, ",") {
			t.Errorf("algorithmsForKeyType(%q) = %v, want %v", tc.keyType, got, tc.want)
		}
	}
}

// ClientConfig.Timeout only covers ssh.Dial's TCP connect. A server that
// accepts and then says nothing used to hold NewSSH forever.
func TestNewSSH_AHandshakeThatNeverAnswersTimesOut(t *testing.T) {
	home := sshTestEnv(t)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			t.Cleanup(func() { _ = c.Close() }) // accepted, and then silence
		}
	}()

	kh := filepath.Join(home, "known_hosts")
	if err := os.WriteFile(kh, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		fs, err := NewSSH(context.Background(), SSHConfig{
			Host: "127.0.0.1", Port: ln.Addr().(*net.TCPAddr).Port, User: "me", Password: "pw",
			KnownHostsFile: kh, Timeout: 200 * time.Millisecond,
		})
		if err == nil {
			_ = fs.Close()
		}
		done <- err
	}()
	select {
	case err := <-done:
		if err == nil || !strings.Contains(err.Error(), "handshake") {
			t.Fatalf("NewSSH = %v, want a handshake timeout", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("NewSSH is still waiting on a silent server long after its 200ms timeout")
	}
}

// A cancelled context ends a handshake in progress, not only the dial.
func TestNewSSH_ACancelledContextEndsTheHandshake(t *testing.T) {
	home := sshTestEnv(t)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			t.Cleanup(func() { _ = c.Close() })
		}
	}()
	kh := filepath.Join(home, "known_hosts")
	if err := os.WriteFile(kh, nil, 0o600); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(100*time.Millisecond, cancel)
	done := make(chan error, 1)
	go func() {
		fs, err := NewSSH(ctx, SSHConfig{
			Host: "127.0.0.1", Port: ln.Addr().(*net.TCPAddr).Port, User: "me", Password: "pw",
			KnownHostsFile: kh, Timeout: time.Minute,
		})
		if err == nil {
			_ = fs.Close()
		}
		done <- err
	}()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("NewSSH succeeded against a server that never spoke")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("NewSSH ignored the cancelled context and is waiting out its one-minute timeout")
	}
}

// The deadline is for the handshake only: left on the socket it would cut a
// healthy session off mid-run.
func TestNewSSH_TheHandshakeDeadlineDoesNotOutliveTheHandshake(t *testing.T) {
	home := sshTestEnv(t)
	ed := ed25519HostKey(t)
	srv := newTestSSHServer(t, ed)
	kh := filepath.Join(home, "known_hosts")
	writeKnownHosts(t, kh, srv.knownHostsAddr(), ed.PublicKey())

	cfg := srv.config(kh)
	cfg.Timeout = 300 * time.Millisecond
	fs, err := NewSSH(context.Background(), cfg)
	if err != nil {
		t.Fatalf("NewSSH: %v", err)
	}
	defer func() { _ = fs.Close() }()
	time.Sleep(2 * cfg.Timeout)
	if _, err := fs.ReadDir(context.Background(), "/"); err != nil {
		t.Fatalf("ReadDir after the handshake timeout had passed: %v", err)
	}
}

func TestSSH_KeepaliveIsSentAndStopsOnClose(t *testing.T) {
	home := sshTestEnv(t)
	ed := ed25519HostKey(t)
	srv := newTestSSHServer(t, ed)
	kh := filepath.Join(home, "known_hosts")
	writeKnownHosts(t, kh, srv.knownHostsAddr(), ed.PublicKey())

	cfg := srv.config(kh)
	cfg.KeepAlive = 20 * time.Millisecond
	fs, err := NewSSH(context.Background(), cfg)
	if err != nil {
		t.Fatalf("NewSSH: %v", err)
	}
	waitFor(t, "two keepalives", func() bool { return srv.keepalives.Load() >= 2 })
	if _, err := fs.ReadDir(context.Background(), "/"); err != nil {
		t.Fatalf("a session whose keepalives are answered must stay up: %v", err)
	}

	if err := fs.Close(); err != nil {
		t.Logf("Close: %v", err)
	}
	select {
	case <-fs.keepaliveDone:
	case <-time.After(5 * time.Second):
		t.Fatal("the keepalive goroutine outlived Close")
	}
	// Closing is not the backend failing.
	if fs.downErr != nil {
		t.Errorf("Close marked the backend down: %v", fs.downErr)
	}
}

// A connection that stays open but stops answering is the case only a
// keepalive can see. The next call must say the backend is down rather than
// hang on it.
func TestSSH_AnUnansweredKeepaliveTakesTheBackendDown(t *testing.T) {
	home := sshTestEnv(t)
	ed := ed25519HostKey(t)
	srv := newTestSSHServer(t, ed)
	kh := filepath.Join(home, "known_hosts")
	writeKnownHosts(t, kh, srv.knownHostsAddr(), ed.PublicKey())

	cfg := srv.config(kh)
	cfg.KeepAlive = 30 * time.Millisecond
	fs, err := NewSSH(context.Background(), cfg)
	if err != nil {
		t.Fatalf("NewSSH: %v", err)
	}
	defer func() { _ = fs.Close() }()
	if _, err := fs.ReadDir(context.Background(), "/"); err != nil {
		t.Fatalf("ReadDir while healthy: %v", err)
	}

	srv.mute.Store(true)
	waitFor(t, "the backend to be marked down", func() bool {
		fs.mu.Lock()
		defer fs.mu.Unlock()
		return fs.downErr != nil
	})
	_, err = fs.ReadDir(context.Background(), "/")
	if !errors.Is(err, ErrBackendDown) || !strings.Contains(err.Error(), "keepalive") {
		t.Fatalf("ReadDir after an unanswered keepalive = %v, want ErrBackendDown naming the keepalive", err)
	}
}

func waitFor(t *testing.T, what string, ok func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !ok() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}
