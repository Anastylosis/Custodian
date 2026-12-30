package evidence

import (
	"path/filepath"
	"testing"

	"github.com/Anastylosis/Custodian/internal/ledger"
	stash "github.com/Anastylosis/stash-go"
)

func TestCopiesInQuarantineAreNoNewSaving(t *testing.T) {
	ctx := t.Context()
	l, err := ledger.Open(filepath.Join(t.TempDir(), "l.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = l.Close() }()
	run, err := l.BeginRun(ctx, "full", "")
	if err != nil {
		t.Fatal(err)
	}
	var scenes []stash.Scene
	for id, f := range map[string]stash.File{
		"1": {ID: "1", Path: "/data/a/1.mp4", Size: 500},
		"2": {ID: "2", Path: "/data/_quarantine/2.mp4", Size: 300},
		"3": {ID: "3", Path: "/data/b/3.mp4", Size: 200},
	} {
		scenes = append(scenes, stash.Scene{ID: id, Files: []stash.File{f}})
	}
	if err := l.UpsertScenes(ctx, run, scenes); err != nil {
		t.Fatal(err)
	}
	groups := []Group{
		{SceneIDs: []string{"1", "2"}, Reclaimable: 300},
		{SceneIDs: []string{"1", "2", "3"}, Reclaimable: 500},
		{SceneIDs: []string{"1", "3"}, Reclaimable: 200},
	}
	if err := (Policy{QuarantineDir: "/data/_quarantine"}).freshSavings(ctx, l, groups); err != nil {
		t.Fatal(err)
	}
	for i, want := range []int64{0, 200, 200} {
		if groups[i].Reclaimable != want {
			t.Errorf("group %d: reclaimable %d, want %d", i, groups[i].Reclaimable, want)
		}
	}
}
