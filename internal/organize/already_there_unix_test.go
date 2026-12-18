//go:build !windows

package organize

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/Anastylosis/Custodian/internal/pathmap"
	"github.com/Anastylosis/Custodian/internal/sidecar"
	"github.com/Anastylosis/Custodian/internal/vfs"
)

// Videos already at their targets as symlinks (a listing reports a link's
// own size) are already there, not three missing videos stopping the run.
func TestExecuteCountsSymlinkedVideosAlreadyAtTheirTargets(t *testing.T) {
	root := t.TempDir()
	store := filepath.Join(root, "store")
	if err := os.MkdirAll(filepath.Join(root, "data", "P"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(store, 0o755); err != nil {
		t.Fatal(err)
	}
	var froms []string
	for i := 1; i <= 3; i++ {
		v := filepath.Join(store, "v"+string(rune('0'+i))+".mp4")
		if err := os.WriteFile(v, make([]byte, 1000), 0o644); err != nil {
			t.Fatal(err)
		}
		target := filepath.Join(root, "data", "P", "2024-01-0"+string(rune('0'+i))+"_P-T_1080p.mp4")
		if err := os.Symlink(v, target); err != nil {
			t.Fatal(err)
		}
		froms = append(froms, filepath.Join(root, "incoming", "gone"+string(rune('0'+i))+".mp4"))
	}
	plan := manyPlan(froms...)
	for i := range plan.Moves {
		plan.Moves[i].TargetPath = filepath.Join(root, "data", "P", filepath.Base(plan.Moves[i].TargetPath))
	}
	mp, err := pathmap.New(nil)
	if err != nil {
		t.Fatal(err)
	}
	mv, err := sidecar.NewMover(vfs.NewLocal(), mp, nil)
	if err != nil {
		t.Fatal(err)
	}
	_, client := newFakeStash(t)
	report, err := Execute(context.Background(), client, newTestLedger(t), plan, mv, Options{Commit: true})
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if report.AlreadyThere != 3 || report.Stopped != "" {
		t.Errorf("already there %d, stopped %q; want all three found", report.AlreadyThere, report.Stopped)
	}
}
