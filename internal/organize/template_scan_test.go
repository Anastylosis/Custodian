package organize

import (
	"context"
	"path"
	"strings"
	"testing"

	"github.com/Anastylosis/Custodian/internal/config"
	stash "github.com/Anastylosis/stash-go"
)

func TestATemplateRendersAPlaceholderInATitleTheSameEveryRun(t *testing.T) {
	cfg := defaultCfg()
	scene := &stash.Scene{ID: "1", Title: "Best of {performer}", Date: "2024-01-01",
		Performers: []stash.Performer{{Name: "Ann"}}}
	f := &stash.File{Basename: "a.mp4", Height: 1080}
	seen := map[string]bool{}
	for i := 0; i < 200; i++ {
		p, _ := ComputeTargetPath(scene, f, cfg)
		seen[p] = true
	}
	if len(seen) > 1 {
		t.Errorf("BUG: %d different targets for one scene: %v", len(seen), seen)
	}
}

func TestATargetHeldByTheScenesOtherFileIsAConflict(t *testing.T) {
	ctx := context.Background()
	l := newTestLedger(t)
	cfg := defaultCfg()
	sc := stash.Scene{ID: "7", Title: "T", Date: "2024-01-01", UpdatedAt: "2024-01-01 00:00:00",
		Performers: performers("Ann"),
		Files: []stash.File{
			file("p", "/inbox/x.mp4", "x.mp4", 1080),
			file("s", "/data/Ann/2024-01-01_Ann-T_1080p.mp4", "2024-01-01_Ann-T_1080p.mp4", 1080),
		}}
	seedScan(t, l, []stash.Scene{sc})
	res, err := Scan(ctx, l, &config.Config{Organize: *cfg}, ScanOptions{})
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range res.Entries {
		t.Logf("%s %s -> %s (%s)", e.Status, e.CurrentPath, e.TargetPath, e.Reason)
		if e.Status == "move" && e.TargetPath == sc.Files[1].Path {
			t.Errorf("BUG: primary planned onto its own scene's other file at %s", e.TargetPath)
		}
	}
}

func TestTargetsDifferingOnlyInCaseCollide(t *testing.T) {
	ctx := context.Background()
	l := newTestLedger(t)
	cfg := defaultCfg()
	seedScan(t, l, []stash.Scene{
		{ID: "1", Title: "Pool Day", Date: "2024-01-01", UpdatedAt: "x", Performers: performers("Ann"),
			Files: []stash.File{file("a", "/inbox/a.mp4", "a.mp4", 1080)}},
		{ID: "2", Title: "pool day", Date: "2024-01-01", UpdatedAt: "x", Performers: performers("ann"),
			Files: []stash.File{file("b", "/inbox/b.mp4", "b.mp4", 1080)}},
	})
	res, err := Scan(ctx, l, &config.Config{Organize: *cfg}, ScanOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if res.Conflicts != 2 || res.Moves != 0 {
		t.Errorf("conflicts %d, moves %d; want both held as conflicts on an SMB share", res.Conflicts, res.Moves)
	}
}

func TestAFileOnlyChangingItsOwnCaseIsNotAConflict(t *testing.T) {
	ctx := context.Background()
	l := newTestLedger(t)
	cfg := defaultCfg()
	seedScan(t, l, []stash.Scene{
		{ID: "1", Title: "Pool Day", Date: "2024-01-01", UpdatedAt: "x", Performers: performers("Ann"),
			Files: []stash.File{file("a", "/inbox/a.mp4", "a.mp4", 1080)}},
	})
	first, err := Scan(ctx, l, &config.Config{Organize: *cfg}, ScanOptions{})
	if err != nil || len(first.Entries) != 1 {
		t.Fatalf("scan: %v %+v", err, first)
	}
	// The same file already sits at its target in other case.
	target := first.Entries[0].TargetPath
	seedScan(t, l, []stash.Scene{
		{ID: "1", Title: "Pool Day", Date: "2024-01-01", UpdatedAt: "y", Performers: performers("Ann"),
			Files: []stash.File{file("a", strings.ToLower(target), path.Base(strings.ToLower(target)), 1080)}},
	})
	res, err := Scan(ctx, l, &config.Config{Organize: *cfg}, ScanOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if res.Conflicts != 0 {
		t.Errorf("a file renaming only its own case was held as a conflict: %+v", res.Entries)
	}
}
