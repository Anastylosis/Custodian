package organize

import (
	"context"
	"testing"

	"github.com/Anastylosis/Custodian/internal/config"
	stash "github.com/Anastylosis/stash-go"
)

// A video already filed at the stem holds it against a move with another extension.
func TestR22AnExistingFileHoldsItsStem(t *testing.T) {
	ctx := context.Background()
	l := newTestLedger(t)
	cfg := defaultCfg()
	one := []stash.Scene{{ID: "2", Title: "Pool Day", Date: "2024-01-01", UpdatedAt: "x", Performers: performers("Ann"),
		Files: []stash.File{file("b", "/inbox2/b.wmv", "b.wmv", 1080)}}}
	seedScan(t, l, one)
	first, err := Scan(ctx, l, &config.Config{Organize: *cfg}, ScanOptions{})
	if err != nil {
		t.Fatal(err)
	}
	filed := first.Entries[0].TargetPath
	seedScan(t, l, []stash.Scene{
		{ID: "1", Title: "Pool Day", Date: "2024-01-01", UpdatedAt: "y", Performers: performers("Ann"),
			Files: []stash.File{file("a", "/inbox/a.mp4", "a.mp4", 1080)}},
		{ID: "2", Title: "Pool Day", Date: "2024-01-01", UpdatedAt: "y", Performers: performers("Ann"),
			Files: []stash.File{file("b", filed, "x.wmv", 1080)}},
	})
	res, err := Scan(ctx, l, &config.Config{Organize: *cfg}, ScanOptions{})
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range res.Entries {
		t.Logf("%s %s %s -> %s", e.SceneID, e.Status, e.CurrentPath, e.TargetPath)
		if e.SceneID == "1" && e.Status == "move" {
			t.Errorf("scene 1 moved to %s beside %s: one stem, two videos", e.TargetPath, filed)
		}
	}
}
