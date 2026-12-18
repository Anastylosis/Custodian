package vfs_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/Anastylosis/Custodian/internal/pathmap"
	"github.com/Anastylosis/Custodian/internal/sidecar"
	"github.com/Anastylosis/Custodian/internal/vfs"
)

// Both backends answer a missing directory with an empty listing. These pin
// what sidecar.Plan builds on top of that contract, against each real backend
// rather than the in-memory double: a video the backend cannot see is refused,
// and one it can see is planned.

func planner(t *testing.T, fs vfs.FS, local string) *sidecar.Mover {
	t.Helper()
	mp, err := pathmap.New([]pathmap.Rule{{StashPrefix: "/data", LocalPrefix: local}})
	if err != nil {
		t.Fatalf("pathmap.New: %v", err)
	}
	mv, err := sidecar.NewMover(fs, mp, nil)
	if err != nil {
		t.Fatalf("NewMover: %v", err)
	}
	return mv
}

// The chrooted-SFTP shape: the login is rooted at the share, so the library
// is at /Videos on the wire, while path_map was written with the NAS's own
// /share/main/Videos. Every listing comes back empty and nothing errors.
func TestSSH_PlanRefusesALibraryTheLoginCannotSee(t *testing.T) {
	ctx := context.Background()
	fs := vfs.NewTestSSH(t)
	for _, p := range []string{"/Videos/a/clip.mp4", "/Videos/a/clip.en.srt"} {
		w, err := fs.Create(ctx, p)
		if err != nil {
			t.Fatalf("Create %q: %v", p, err)
		}
		if err := w.Close(); err != nil {
			t.Fatalf("Close %q: %v", p, err)
		}
	}

	_, err := planner(t, fs, "/share/main/Videos").Plan(ctx, "/data/a/clip.mp4", "/data/b/clip.mp4")
	if !errors.Is(err, sidecar.ErrVideoNotVisible) {
		t.Fatalf("Plan through the wrong root = %v, want ErrVideoNotVisible", err)
	}

	moves, err := planner(t, fs, "/Videos").Plan(ctx, "/data/a/clip.mp4", "/data/b/clip.mp4")
	if err != nil || len(moves) != 1 || moves[0].DstLocal != "/Videos/b/clip.en.srt" {
		t.Fatalf("Plan through the chroot's own root = (%+v, %v), want the one sidecar", moves, err)
	}
}

// The unmounted-share shape, on the local backend.
func TestLocal_PlanRefusesAnUnmountedLibrary(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "a"), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"clip.mp4", "clip.en.srt"} {
		if err := os.WriteFile(filepath.Join(root, "a", name), []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	_, err := planner(t, vfs.NewLocal(), filepath.Join(root, "not-mounted")).Plan(ctx, "/data/a/clip.mp4", "/data/b/clip.mp4")
	if !errors.Is(err, sidecar.ErrVideoNotVisible) {
		t.Fatalf("Plan through an unmounted root = %v, want ErrVideoNotVisible", err)
	}

	moves, err := planner(t, vfs.NewLocal(), root).Plan(ctx, "/data/a/clip.mp4", "/data/b/clip.mp4")
	if err != nil || len(moves) != 1 {
		t.Fatalf("Plan through the mounted root = (%+v, %v), want the one sidecar", moves, err)
	}
}
