package vfs

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path"

	"github.com/pkg/sftp"

	"github.com/Anastylosis/shared/sshconn"
)

// SSH is an FS backed by an SFTP session.
//
// This backend exists for the common case where Stash and its storage live on
// a NAS while custodian runs on a workstation that has no mount. It speaks
// SFTP rather than shelling out to ssh, which matters for a media library:
// filenames routinely contain spaces, '+', '(', "'" and '&', all of which are
// hazards when interpolated into a remote shell command.
type SSH struct {
	conn   *sshconn.Conn
	client *sftp.Client
}

// NewSSH dials the host and opens an SFTP session.
func NewSSH(ctx context.Context, cfg sshconn.Config) (*SSH, error) {
	if cfg.Host == "" {
		return nil, errors.New("sidecars.ssh.host is required")
	}
	if cfg.User == "" {
		return nil, errors.New("sidecars.ssh.user is required")
	}
	conn, err := sshconn.Dial(ctx, cfg)
	if err != nil {
		return nil, advise(err)
	}
	client, err := conn.SFTP(ctx)
	if err != nil {
		_ = conn.Close()
		return nil, fmt.Errorf("%w (is the sftp subsystem enabled?)", err)
	}
	return &SSH{conn: conn, client: client}, nil
}

// advise adds the settings that would help to a failed login.
func advise(err error) error {
	var key *sshconn.KeyError
	var login *sshconn.LoginError
	var host *sshconn.HostKeyError
	switch {
	case errors.Is(err, sshconn.ErrNoKnownHosts),
		errors.As(err, &host) && !host.Changed && !host.Revoked:
		return fmt.Errorf("%w; connect once with ssh, or set sidecars.ssh.accept_new_host_key: true", err)
	case errors.As(err, &key):
		return fmt.Errorf("sidecars.ssh.key_file: %w", err)
	case errors.As(err, &login) && len(login.NeedAgent) > 0:
		return fmt.Errorf("%w; set sidecars.ssh.passphrase_env, or add the key with ssh-add", err)
	case errors.Is(err, sshconn.ErrNoCredentials):
		return fmt.Errorf("%w; set sidecars.ssh.key_file or password_env, or run ssh-agent", err)
	}
	return err
}

// ready is every operation's first step: the caller's context, then whether
// the backend is already known to be down.
func (s *SSH) ready(ctx context.Context) error { return backendDown(s.conn.Ready(ctx)) }

// wrap passes a per-file error through and turns a connection-level one into
// ErrBackendDown. That is sticky: there is no reconnect.
func (s *SSH) wrap(err error) error { return backendDown(s.conn.Check(err)) }

func backendDown(err error) error {
	if errors.Is(err, sshconn.ErrDown) {
		return fmt.Errorf("%w: %w", ErrBackendDown, err)
	}
	return err
}

func (s *SSH) Describe() string { return "ssh://" + s.conn.String() }

func (s *SSH) Close() error { return s.conn.Close() }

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
	err := s.RenameOnly(ctx, src, dst)
	if !errors.Is(err, errRefused) {
		return err
	}
	// A NAS library often spans several mounts, where the server refuses a
	// rename across them. Fall back to streaming the file over.
	return s.copyThenRemove(src, dst)
}

// errRefused is a rename the server would not do, on a connection that works.
var errRefused = errors.New("the server refused the rename (are the two folders on different disks?)")

// RenameOnly is Rename that never copies the file.
func (s *SSH) RenameOnly(ctx context.Context, src, dst string) error {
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
	if sshconn.Lost(err) {
		return s.wrap(fmt.Errorf("rename %q: %w", src, err))
	}
	return fmt.Errorf("rename %q → %q: %w: %w", src, dst, errRefused, err)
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
