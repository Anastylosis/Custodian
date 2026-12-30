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
	"testing"

	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/agent"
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
func login(t *testing.T, home string, want ssh.PublicKey, cfg SSHConfig) (offered int, err error) {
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
		if _, err := login(t, home, pubKey(t, genKey(t, dir, "id_ed25519", "")), SSHConfig{}); err != nil {
			t.Error(err)
		}
	})
	t.Run("an agent with another key, then a default key", func(t *testing.T) {
		home, dir := setup(t)
		other, _ := newKey(t)
		runAgent(t, other)
		if _, err := login(t, home, pubKey(t, genKey(t, dir, "id_ed25519", "")), SSHConfig{}); err != nil {
			t.Error(err)
		}
	})
	t.Run("a refused key_file, then the agent", func(t *testing.T) {
		home, dir := setup(t)
		k, pub := newKey(t)
		runAgent(t, k)
		if _, err := login(t, home, pub, SSHConfig{KeyFile: genKey(t, dir, "nas", "")}); err != nil {
			t.Error(err)
		}
	})
	t.Run("the second default key", func(t *testing.T) {
		home, dir := setup(t)
		genKey(t, dir, "id_ed25519", "")
		if _, err := login(t, home, pubKey(t, genKey(t, dir, "id_rsa", "")), SSHConfig{}); err != nil {
			t.Error(err)
		}
	})
	t.Run("a passphrase does not rule out a key without one", func(t *testing.T) {
		home, dir := setup(t)
		if _, err := login(t, home, pubKey(t, genKey(t, dir, "id_ed25519", "")), SSHConfig{Passphrase: "hunter2"}); err != nil {
			t.Error(err)
		}
	})
	t.Run("refused keys, then the password", func(t *testing.T) {
		home, dir := setup(t)
		k, _ := newKey(t)
		runAgent(t, k)
		genKey(t, dir, "id_ed25519", "")
		if n, err := login(t, home, nil, SSHConfig{Password: "pw"}); err != nil || n != 2 {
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
		if n, err := login(t, home, nil, SSHConfig{}); err == nil || n != 1 {
			t.Errorf("%d keys offered, %v", n, err)
		}
	})
}

// An agent that hangs up is passed over, and named when nothing else is left.
func TestAuthMethods_BrokenAgent(t *testing.T) {
	sshTestEnv(t)
	t.Setenv("SSH_AUTH_SOCK", filepath.Join(t.TempDir(), "gone"))
	if _, _, err := authMethods(SSHConfig{}); err == nil || !bytes.Contains([]byte(err.Error()), []byte("ssh-agent: ")) {
		t.Errorf("%v", err)
	}
	if m, _, err := authMethods(SSHConfig{Password: "pw"}); err != nil || len(m) != 2 {
		t.Errorf("%d methods, %v", len(m), err)
	}
}
