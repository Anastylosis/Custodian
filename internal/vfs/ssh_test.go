package vfs

import (
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/knownhosts"

	"github.com/Anastylosis/shared/sshconn"
)

// genKey writes an ed25519 keypair (optionally passphrase-protected) to
// dir/name and dir/name.pub, and returns the private key path.
func genKey(t *testing.T, dir, name, passphrase string) string {
	t.Helper()
	priv := filepath.Join(dir, name)
	args := []string{"-t", "ed25519", "-N", passphrase, "-f", priv, "-q", "-C", ""}
	cmd := exec.Command("ssh-keygen", args...)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("ssh-keygen: %v: %s", err, out)
	}
	return priv
}

func pubKey(t *testing.T, privPath string) ssh.PublicKey {
	t.Helper()
	buf, err := os.ReadFile(privPath + ".pub")
	if err != nil {
		t.Fatal(err)
	}
	k, _, _, _, err := ssh.ParseAuthorizedKey(buf)
	if err != nil {
		t.Fatal(err)
	}
	return k
}

func writeKnownHosts(t *testing.T, path, hostname string, key ssh.PublicKey) {
	t.Helper()
	line := knownhosts.Line([]string{hostname}, key) + "\n"
	if err := os.WriteFile(path, []byte(line), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestNewSSH_RequiresHostAndUser(t *testing.T) {
	if _, err := NewSSH(context.Background(), sshconn.Config{}); err == nil {
		t.Error("NewSSH with no host should error")
	}
	if _, err := NewSSH(context.Background(), sshconn.Config{Host: "example.com"}); err == nil {
		t.Error("NewSSH with no user should error")
	}
}

// newTestSSH is an SSH backend over a real connection to an in-process server,
// whose files are in memory.
func newTestSSH(t *testing.T) *SSH {
	t.Helper()
	s, _ := newKillableSSH(t)
	return s
}

func TestSSH_Close(t *testing.T) {
	s := newTestSSH(t)
	if err := s.Close(); err != nil {
		t.Errorf("Close: %v", err)
	}
	// Cleanup closes it a second time, which does nothing.
}

func TestSSH_HonoursACancelledContext(t *testing.T) {
	s := newTestSSH(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	if _, err := s.ReadDir(ctx, "/a"); !errors.Is(err, context.Canceled) {
		t.Errorf("ReadDir = %v, want context.Canceled", err)
	}
	if _, err := s.Open(ctx, "/a"); !errors.Is(err, context.Canceled) {
		t.Errorf("Open = %v, want context.Canceled", err)
	}
	if _, err := s.Exists(ctx, "/a"); !errors.Is(err, context.Canceled) {
		t.Errorf("Exists = %v, want context.Canceled", err)
	}
	if err := s.MkdirAll(ctx, "/a"); !errors.Is(err, context.Canceled) {
		t.Errorf("MkdirAll = %v, want context.Canceled", err)
	}
	if err := s.Rename(ctx, "/a", "/b"); !errors.Is(err, context.Canceled) {
		t.Errorf("Rename = %v, want context.Canceled", err)
	}
	if _, err := s.Create(ctx, "/a"); !errors.Is(err, context.Canceled) {
		t.Errorf("Create = %v, want context.Canceled", err)
	}
	if err := s.Remove(ctx, "/a"); !errors.Is(err, context.Canceled) {
		t.Errorf("Remove = %v, want context.Canceled", err)
	}
}

func TestSSH_MkdirAllAndReadDir(t *testing.T) {
	s := newTestSSH(t)
	ctx := context.Background()

	if err := s.MkdirAll(ctx, "/lib/Show"); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	w, err := s.Create(ctx, "/lib/Show/ep01.srt")
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if _, err := io.WriteString(w, "subtitle body"); err != nil {
		t.Fatalf("write: %v", err)
	}
	if err := w.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}

	entries, err := s.ReadDir(ctx, "/lib/Show")
	if err != nil {
		t.Fatalf("ReadDir: %v", err)
	}
	if len(entries) != 1 || entries[0].Name != "ep01.srt" || entries[0].Size != int64(len("subtitle body")) {
		t.Errorf("ReadDir = %+v, want one 13-byte ep01.srt", entries)
	}
}

// A missing directory is emptiness, not an error — mirrors Local's contract.
func TestSSH_ReadDirTreatsAMissingDirectoryAsEmpty(t *testing.T) {
	s := newTestSSH(t)
	entries, err := s.ReadDir(context.Background(), "/nope")
	if err != nil {
		t.Fatalf("ReadDir of a missing directory errored: %v", err)
	}
	if len(entries) != 0 {
		t.Errorf("entries = %+v, want none", entries)
	}
}

func TestSSH_OpenReadsWhatWasWritten(t *testing.T) {
	s := newTestSSH(t)
	ctx := context.Background()
	w, err := s.Create(ctx, "/a.srt")
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if _, err := io.WriteString(w, "hello"); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}

	r, err := s.Open(ctx, "/a.srt")
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	got, err := io.ReadAll(r)
	_ = r.Close()
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != "hello" {
		t.Errorf("read %q, want hello", got)
	}
}

func TestSSH_OpenMissingFileErrors(t *testing.T) {
	s := newTestSSH(t)
	if _, err := s.Open(context.Background(), "/nope.srt"); err == nil {
		t.Fatal("opening a missing file returned no error")
	}
}

func TestSSH_Exists(t *testing.T) {
	s := newTestSSH(t)
	ctx := context.Background()
	w, err := s.Create(ctx, "/there")
	if err != nil {
		t.Fatal(err)
	}
	_ = w.Close()

	if ok, err := s.Exists(ctx, "/there"); err != nil || !ok {
		t.Errorf("Exists(there) = %v, %v; want true, nil", ok, err)
	}
	if ok, err := s.Exists(ctx, "/absent"); err != nil || ok {
		t.Errorf("Exists(absent) = %v, %v; want false, nil", ok, err)
	}
}

func TestSSH_RenameMovesTheFile(t *testing.T) {
	s := newTestSSH(t)
	ctx := context.Background()
	w, err := s.Create(ctx, "/loose/x.srt")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := io.WriteString(w, "body"); err != nil {
		t.Fatal(err)
	}
	_ = w.Close()

	// Rename into a directory that does not exist yet — Rename must create it.
	if err := s.Rename(ctx, "/loose/x.srt", "/library/Show/x.srt"); err != nil {
		t.Fatalf("Rename: %v", err)
	}
	if ok, _ := s.Exists(ctx, "/loose/x.srt"); ok {
		t.Error("source still exists after a move")
	}
	if ok, _ := s.Exists(ctx, "/library/Show/x.srt"); !ok {
		t.Error("destination missing after a move")
	}
}

func TestSSH_RenameMissingSourceErrors(t *testing.T) {
	s := newTestSSH(t)
	err := s.Rename(context.Background(), "/nope.srt", "/dst.srt")
	if !errors.Is(err, ErrNotExist) {
		t.Fatalf("error = %v, want ErrNotExist", err)
	}
}

func TestSSH_RenameNeverOverwrites(t *testing.T) {
	s := newTestSSH(t)
	ctx := context.Background()
	for _, p := range []string{"/new.srt", "/existing.srt"} {
		w, err := s.Create(ctx, p)
		if err != nil {
			t.Fatal(err)
		}
		_ = w.Close()
	}

	err := s.Rename(ctx, "/new.srt", "/existing.srt")
	if !errors.Is(err, ErrExist) {
		t.Fatalf("error = %v, want ErrExist", err)
	}
}

func TestSSH_RemoveMissingFileIsNotAnError(t *testing.T) {
	s := newTestSSH(t)
	if err := s.Remove(context.Background(), "/nope"); err != nil {
		t.Errorf("Remove of a missing file = %v, want nil", err)
	}
}

func TestSSH_RemoveDeletesTheFile(t *testing.T) {
	s := newTestSSH(t)
	ctx := context.Background()
	w, err := s.Create(ctx, "/gone.srt")
	if err != nil {
		t.Fatal(err)
	}
	_ = w.Close()

	if err := s.Remove(ctx, "/gone.srt"); err != nil {
		t.Fatalf("Remove: %v", err)
	}
	if ok, _ := s.Exists(ctx, "/gone.srt"); ok {
		t.Error("file still exists after Remove")
	}
}

// copyThenRemove is SSH's cross-mount fallback, exercised directly the same
// way Local's is: it is unreachable through Rename against InMemHandler,
// which never refuses a same-server rename.
func TestSSH_CopyThenRemove(t *testing.T) {
	s := newTestSSH(t)
	ctx := context.Background()
	w, err := s.Create(ctx, "/src.srt")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := io.WriteString(w, "streamed across"); err != nil {
		t.Fatal(err)
	}
	_ = w.Close()
	if err := s.MkdirAll(ctx, "/dst"); err != nil {
		t.Fatal(err)
	}

	if err := s.copyThenRemove("/src.srt", "/dst/out.srt"); err != nil {
		t.Fatalf("copyThenRemove: %v", err)
	}
	if ok, _ := s.Exists(ctx, "/src.srt"); ok {
		t.Error("source survived a move")
	}
	r, err := s.Open(ctx, "/dst/out.srt")
	if err != nil {
		t.Fatalf("Open dst: %v", err)
	}
	got, _ := io.ReadAll(r)
	_ = r.Close()
	if string(got) != "streamed across" {
		t.Errorf("content did not survive the copy: %q", got)
	}
	// No leftover partial file at the real path.
	if ok, _ := s.Exists(ctx, "/dst/out.srt.sj-partial"); ok {
		t.Error("temporary file left behind")
	}
}

func TestSSH_CopyThenRemoveOpenSourceFails(t *testing.T) {
	s := newTestSSH(t)
	if err := s.copyThenRemove("/nope.srt", "/dst.srt"); err == nil {
		t.Fatal("expected an error when the source cannot be opened")
	}
}
