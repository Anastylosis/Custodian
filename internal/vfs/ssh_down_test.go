package vfs

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
)

// newKillableSSH is newTestSSH with a way to drop the connection mid-run, the
// way a NAS going to sleep or a Wi-Fi roam does.
func newKillableSSH(t *testing.T) (*SSH, func()) {
	t.Helper()
	home := sshTestEnv(t)
	key := ed25519HostKey(t)
	srv := newTestSSHServer(t, key)
	kh := filepath.Join(home, "known_hosts")
	writeKnownHosts(t, kh, srv.knownHostsAddr(), key.PublicKey())
	s, err := NewSSH(context.Background(), srv.config(kh))
	if err != nil {
		t.Fatalf("NewSSH: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s, func() {
		_ = srv.conn.Load().Close()
		// Wait for the client to notice, so the test does not race its
		// receive loop.
		_ = s.client.Wait()
	}
}

// A folder that cannot be made because a file is in the way says nothing about
// the connection.
func TestSSH_AFileInTheWayIsNotErrBackendDown(t *testing.T) {
	ctx := context.Background()
	s := newTestSSH(t)
	w, err := s.Create(ctx, "/lib/clip")
	if err != nil {
		t.Fatal(err)
	}
	_ = w.Close()
	if err := s.MkdirAll(ctx, "/lib/clip"); err == nil || errors.Is(err, ErrBackendDown) {
		t.Errorf("MkdirAll over a file = %v, want an ordinary error", err)
	}
	if _, err := s.ReadDir(ctx, "/lib"); err != nil {
		t.Errorf("the backend should still be up: %v", err)
	}
}

// Once the connection is gone every listing would come back as an error the
// callers note and carry on from, for every remaining video of the run. The
// backend has to say this is not one unreadable folder.
func TestSSH_ADroppedConnectionIsErrBackendDown(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name string
		call func(s *SSH) error
	}{
		{"ReadDir", func(s *SSH) error { _, err := s.ReadDir(ctx, "/lib"); return err }},
		{"Exists", func(s *SSH) error { _, err := s.Exists(ctx, "/lib/clip.mp4"); return err }},
		{"Open", func(s *SSH) error { _, err := s.Open(ctx, "/lib/clip.srt"); return err }},
		{"Create", func(s *SSH) error { _, err := s.Create(ctx, "/lib/new.srt"); return err }},
		{"MkdirAll", func(s *SSH) error { return s.MkdirAll(ctx, "/lib/b") }},
		{"Rename", func(s *SSH) error { return s.Rename(ctx, "/lib/clip.srt", "/lib/b/clip.srt") }},
		{"Remove", func(s *SSH) error { return s.Remove(ctx, "/lib/clip.srt") }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, kill := newKillableSSH(t)
			w, err := s.Create(ctx, "/lib/clip.srt")
			if err != nil {
				t.Fatalf("Create: %v", err)
			}
			_ = w.Close()

			kill()
			if err := tc.call(s); !errors.Is(err, ErrBackendDown) {
				t.Fatalf("%s after the connection dropped = %v, want ErrBackendDown", tc.name, err)
			}
			// And it stays down: there is no reconnect, so a later call must
			// not read as a fresh, ordinary failure.
			if _, err := s.Exists(ctx, "/lib/clip.mp4"); !errors.Is(err, ErrBackendDown) {
				t.Errorf("a later call = %v, want ErrBackendDown", err)
			}
		})
	}
}

// A per-file failure on a healthy connection is the ordinary error the callers
// are right to note and carry on from.
func TestSSH_APerFileFailureIsNotErrBackendDown(t *testing.T) {
	ctx := context.Background()
	s := newTestSSH(t)
	if _, err := s.Open(ctx, "/lib/missing.srt"); err == nil || errors.Is(err, ErrBackendDown) {
		t.Fatalf("Open(missing) = %v, want an ordinary error", err)
	}
	if err := s.Rename(ctx, "/lib/missing.srt", "/lib/b.srt"); !errors.Is(err, ErrNotExist) || errors.Is(err, ErrBackendDown) {
		t.Fatalf("Rename(missing) = %v, want ErrNotExist only", err)
	}
	if ok, err := s.Exists(ctx, "/lib/missing.srt"); ok || err != nil {
		t.Fatalf("Exists(missing) = (%v, %v), want (false, nil)", ok, err)
	}
	if _, err := s.ReadDir(ctx, "/lib"); err != nil {
		t.Fatalf("the backend should still be up: %v", err)
	}
}
