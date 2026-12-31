package vfs

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/agent"

	"github.com/Anastylosis/shared/sshconn"
)

// runAgent serves an ssh-agent that holds keys, and names it in the environment.
func runAgent(t *testing.T, keys ...ed25519.PrivateKey) {
	t.Helper()
	ring := agent.NewKeyring()
	for _, k := range keys {
		if err := ring.Add(agent.AddedKey{PrivateKey: k}); err != nil {
			t.Fatal(err)
		}
	}
	dir, err := os.MkdirTemp("", "ag") // t.TempDir can be too long for a socket
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	sock := filepath.Join(dir, "s")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Skipf("unix sockets unavailable: %v", err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() { _ = agent.ServeAgent(ring, c); _ = c.Close() }()
		}
	}()
	t.Setenv("SSH_AUTH_SOCK", sock)
}

func newKey(t *testing.T) (ed25519.PrivateKey, ssh.PublicKey) {
	t.Helper()
	_, k, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	s, err := ssh.NewSignerFromKey(k)
	if err != nil {
		t.Fatal(err)
	}
	return k, s.PublicKey()
}

// login connects with cfg's credentials to a server that takes only want, and
// says how many keys it was offered.
func login(t *testing.T, home string, want ssh.PublicKey, cfg sshconn.Config) (offered int, err error) {
	t.Helper()
	host := ed25519HostKey(t)
	srv := newTestSSHServerWith(t, func(c *ssh.ServerConfig) {
		c.PublicKeyCallback = func(_ ssh.ConnMetadata, k ssh.PublicKey) (*ssh.Permissions, error) {
			offered++
			if want != nil && bytes.Equal(k.Marshal(), want.Marshal()) {
				return nil, nil
			}
			return nil, errors.New("unknown key")
		}
	}, host)
	kh := filepath.Join(home, "known_hosts")
	writeKnownHosts(t, kh, srv.knownHostsAddr(), host.PublicKey())
	full := srv.config(kh)
	full.KeyFile, full.Passphrase, full.Password = cfg.KeyFile, cfg.Passphrase, cfg.Password
	s, err := NewSSH(context.Background(), full)
	if err == nil {
		_ = s.Close()
	}
	return offered, err
}

// Every source of keys is tried, not only the first one that exists.
func TestNewSSH_TriesTheKeysOfEverySource(t *testing.T) {
	setup := func(t *testing.T) (home, dotSSH string) {
		home = sshTestEnv(t)
		dotSSH = filepath.Join(home, ".ssh")
		if err := os.Mkdir(dotSSH, 0o700); err != nil {
			t.Fatal(err)
		}
		return home, dotSSH
	}
	t.Run("an empty agent, then a default key", func(t *testing.T) {
		home, dir := setup(t)
		runAgent(t)
		if _, err := login(t, home, pubKey(t, genKey(t, dir, "id_ed25519", "")), sshconn.Config{}); err != nil {
			t.Error(err)
		}
	})
	t.Run("an agent with another key, then a default key", func(t *testing.T) {
		home, dir := setup(t)
		other, _ := newKey(t)
		runAgent(t, other)
		if _, err := login(t, home, pubKey(t, genKey(t, dir, "id_ed25519", "")), sshconn.Config{}); err != nil {
			t.Error(err)
		}
	})
	t.Run("a refused key_file, then the agent", func(t *testing.T) {
		home, dir := setup(t)
		k, pub := newKey(t)
		runAgent(t, k)
		if _, err := login(t, home, pub, sshconn.Config{KeyFile: genKey(t, dir, "nas", "")}); err != nil {
			t.Error(err)
		}
	})
	t.Run("the second default key", func(t *testing.T) {
		home, dir := setup(t)
		genKey(t, dir, "id_ed25519", "")
		if _, err := login(t, home, pubKey(t, genKey(t, dir, "id_rsa", "")), sshconn.Config{}); err != nil {
			t.Error(err)
		}
	})
	t.Run("a passphrase does not rule out a key without one", func(t *testing.T) {
		home, dir := setup(t)
		if _, err := login(t, home, pubKey(t, genKey(t, dir, "id_ed25519", "")), sshconn.Config{Passphrase: "hunter2"}); err != nil {
			t.Error(err)
		}
	})
	t.Run("refused keys, then the password", func(t *testing.T) {
		home, dir := setup(t)
		k, _ := newKey(t)
		runAgent(t, k)
		genKey(t, dir, "id_ed25519", "")
		if n, err := login(t, home, nil, sshconn.Config{Password: "pw"}); err != nil || n != 2 {
			t.Errorf("%d keys offered, %v", n, err)
		}
	})
	t.Run("a key in both places is offered once", func(t *testing.T) {
		home, dir := setup(t)
		buf, err := os.ReadFile(genKey(t, dir, "id_ed25519", ""))
		if err != nil {
			t.Fatal(err)
		}
		raw, err := ssh.ParseRawPrivateKey(buf)
		if err != nil {
			t.Fatal(err)
		}
		runAgent(t, *raw.(*ed25519.PrivateKey))
		if n, err := login(t, home, nil, sshconn.Config{}); err == nil || n != 1 {
			t.Errorf("%d keys offered, %v", n, err)
		}
	})
}

// What a failed login says names the settings that would help.
func TestNewSSH_SaysWhatToSet(t *testing.T) {
	home := sshTestEnv(t)
	host := ed25519HostKey(t)
	srv := newTestSSHServer(t, host)
	known, empty := filepath.Join(home, "known_hosts"), filepath.Join(home, "empty")
	writeKnownHosts(t, known, srv.knownHostsAddr(), host.PublicKey())
	if err := os.WriteFile(empty, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	locked := genKey(t, home, "locked", "secret")
	for name, tc := range map[string]struct {
		change func(*sshconn.Config)
		want   string
	}{
		"nothing to log in with": {func(c *sshconn.Config) { c.Password = "" }, "set sidecars.ssh.key_file or password_env"},
		"no such key":            {func(c *sshconn.Config) { c.KeyFile = filepath.Join(home, "typo") }, "sidecars.ssh.key_file: "},
		"a key with a passphrase": {func(c *sshconn.Config) {
			c.Password, c.KeyFile = "", locked
		}, "set sidecars.ssh.passphrase_env"},
		"no known_hosts": {func(c *sshconn.Config) { c.KnownHostsFile = filepath.Join(home, "none") }, "sidecars.ssh.accept_new_host_key"},
		"a new host":     {func(c *sshconn.Config) { c.KnownHostsFile = empty }, "sidecars.ssh.accept_new_host_key"},
	} {
		cfg := srv.config(known)
		tc.change(&cfg)
		if _, err := NewSSH(context.Background(), cfg); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: %v", name, err)
		}
	}
	// A changed key is not something to accept.
	writeKnownHosts(t, empty, srv.knownHostsAddr(), ed25519HostKey(t).PublicKey())
	if _, err := NewSSH(context.Background(), srv.config(empty)); err == nil || strings.Contains(err.Error(), "accept_new_host_key") {
		t.Errorf("a changed key: %v", err)
	}
}
