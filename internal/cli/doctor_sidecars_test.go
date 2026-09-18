package cli

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Anastylosis/Custodian/internal/config"
	"github.com/Anastylosis/Custodian/internal/pathmap"
	"github.com/Anastylosis/Custodian/internal/sidecar"
	"github.com/Anastylosis/Custodian/internal/vfs"
)

// localSidecarsConfig maps Stash's /data onto a host directory, the way a
// mounted share is configured.
func localSidecarsConfig(root string) *config.Config {
	return &config.Config{Sidecars: config.SidecarsConfig{
		Enabled: true,
		Access:  "local",
		PathMap: []config.PathMapRule{{Stash: "/data", Local: root}},
	}}
}

// The promise MANUAL.md makes for doctor: a path_map that parses but points
// somewhere the library is not must fail here, not read as "no sidecars". The
// mapped root below exists and is readable — it just is not the library.
func TestDoctorSidecarsFailsWhenTheVideoIsNotVisible(t *testing.T) {
	resetDoctorFlags()
	t.Cleanup(resetDoctorFlags)
	flagDoctorPath = "/data/a/clip.mp4"

	for _, tc := range []struct {
		name string
		root func(t *testing.T) string
	}{
		{"the mapped root exists but holds no library", func(t *testing.T) string { return t.TempDir() }},
		{"nothing is mounted at the mapped root", func(t *testing.T) string { return filepath.Join(t.TempDir(), "not-mounted") }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cmd, out := newDoctorTestCmd("")
			failed := doctorSidecars(context.Background(), cmd, localSidecarsConfig(tc.root(t)), newDoctorTestLedger(t))
			if failed == 0 {
				t.Fatalf("doctorSidecars passed a path this machine cannot see:\n%s", out)
			}
			for _, want := range []string{"FAIL /data/a/clip.mp4", "not visible", "readable 0, failed 1", "path_map"} {
				if !strings.Contains(out.String(), want) {
					t.Errorf("output is missing %q:\n%s", want, out)
				}
			}
		})
	}
}

func TestDoctorSidecarsPassesAVisibleVideoAndListsItsSidecars(t *testing.T) {
	resetDoctorFlags()
	t.Cleanup(resetDoctorFlags)
	flagDoctorPath = "/data/a/clip.mp4"

	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "a"), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"clip.mp4", "clip.en.srt"} {
		if err := os.WriteFile(filepath.Join(root, "a", name), []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	cmd, out := newDoctorTestCmd("")
	if failed := doctorSidecars(context.Background(), cmd, localSidecarsConfig(root), newDoctorTestLedger(t)); failed != 0 {
		t.Fatalf("doctorSidecars failed a visible video:\n%s", out)
	}
	for _, want := range []string{"ok   /data/a/clip.mp4", "sidecar: clip.en.srt", "readable 1, failed 0, sidecars found 1"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("output is missing %q:\n%s", want, out)
		}
	}
}

// The probe itself is backend-agnostic; this pins the mixed case and the
// advice that follows a failure, over the in-memory backend.
func TestDoctorProbeCountsEachPathSeparately(t *testing.T) {
	mp, err := pathmap.New([]pathmap.Rule{{StashPrefix: "/data", LocalPrefix: "/mnt/lib"}})
	if err != nil {
		t.Fatal(err)
	}
	mover, err := sidecar.NewMover(vfs.NewMem("/mnt/lib/a/clip.mp4"), mp, nil)
	if err != nil {
		t.Fatal(err)
	}
	cmd, out := newDoctorTestCmd("")
	bad := doctorProbe(context.Background(), cmd.OutOrStdout(), mover, []string{"/data/a/clip.mp4", "/data/b/gone.mp4", "/elsewhere/c.mp4"})
	if bad != 2 {
		t.Fatalf("doctorProbe = %d failures, want 2:\n%s", bad, out)
	}
	for _, want := range []string{
		"ok   /data/a/clip.mp4", "FAIL /data/b/gone.mp4", "FAIL /elsewhere/c.mp4",
		"readable 1, failed 2", "custodian sync",
	} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("output is missing %q:\n%s", want, out)
		}
	}
}
