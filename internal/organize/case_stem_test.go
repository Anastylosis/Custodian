package organize

import (
	"context"
	"path"
	"strings"
	"testing"

	"github.com/Anastylosis/Custodian/internal/config"
	stash "github.com/Anastylosis/stash-go"
)

func TestACaseOnlyDifferenceIsAlreadyCorrect(t *testing.T) {
	ctx := context.Background()
	l := newTestLedger(t)
	cfg := defaultCfg()
	seedScan(t, l, []stash.Scene{{ID: "1", Title: "Pool Day", Date: "2024-01-01", UpdatedAt: "x", Performers: performers("Ann"),
		Files: []stash.File{file("a", "/inbox/a.mp4", "a.mp4", 1080)}}})
	first, err := Scan(ctx, l, &config.Config{Organize: *cfg}, ScanOptions{})
	if err != nil {
		t.Fatal(err)
	}
	target := first.Entries[0].TargetPath
	// Filed earlier when the performer was spelled "ann": folder and name differ only in case.
	lower := strings.ToLower(target)
	seedScan(t, l, []stash.Scene{{ID: "1", Title: "Pool Day", Date: "2024-01-01", UpdatedAt: "y", Performers: performers("Ann"),
		Files: []stash.File{file("a", lower, path.Base(lower), 1080)}}})
	res, err := Scan(ctx, l, &config.Config{Organize: *cfg}, ScanOptions{})
	if err != nil {
		t.Fatal(err)
	}
	e := res.Entries[0]
	if e.Status == "move" || e.Status == "rename" {
		t.Errorf("case-only difference planned as %s: %s -> %s (Stash's moveFiles refuses it on SMB, every run)", e.Status, e.CurrentPath, e.TargetPath)
	}
}

func TestTwoScenesCannotBeFiledToOneStem(t *testing.T) {
	ctx := context.Background()
	l := newTestLedger(t)
	cfg := defaultCfg()
	seedScan(t, l, []stash.Scene{
		{ID: "1", Title: "Pool Day", Date: "2024-01-01", UpdatedAt: "x", Performers: performers("Ann"),
			Files: []stash.File{file("a", "/inbox/a.mp4", "a.mp4", 1080)}},
		{ID: "2", Title: "Pool Day", Date: "2024-01-01", UpdatedAt: "x", Performers: performers("Ann"),
			Files: []stash.File{file("b", "/inbox2/b.wmv", "b.wmv", 1080)}},
	})
	res, err := Scan(ctx, l, &config.Config{Organize: *cfg}, ScanOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if res.Conflicts == 0 {
		for _, e := range res.Entries {
			t.Logf("%s %s -> %s", e.Status, e.CurrentPath, e.TargetPath)
		}
		t.Errorf("two scenes planned onto one stem with no conflict")
	}
}
