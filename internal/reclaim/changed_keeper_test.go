package reclaim

import (
	"slices"
	"testing"
	"time"

	"github.com/Anastylosis/Custodian/internal/evidence"
	"github.com/Anastylosis/Custodian/internal/ledger"
	stash "github.com/Anastylosis/stash-go"
)

func withDur(d float64) func(*stash.Scene) {
	return func(sc *stash.Scene) { sc.Files[0].Duration = d }
}

func changedKeeperSetup(t *testing.T) (*fakeStash, *stash.Client, *ledger.Ledger, stash.Scene) {
	scenes := []stash.Scene{
		scene("10", "/data/keep/best.mp4", 4<<30, withOshash("aaaaaaaaaaaaaaaa"), withDur(6000)),
		scene("11", "/data/_quarantine/worse.mp4", 2<<30, withOshash("bbbbbbbbbbbbbbbb"), withDur(6000), withTag(DefaultTag),
			withTitle("T"), func(sc *stash.Scene) { sc.Date = "2020-01-01" }),
	}
	f, c := newFakeStash(t, scenes...)
	l := newLedger(t)
	quarantinedGroup(t, l, "aaaaaaaaaaaaaaaa+bbbbbbbbbbbbbbbb", "10", scenes, 60*24*time.Hour)
	if err := l.PutCanonical(t.Context(), ledger.Canonical{SceneID: "11", Source: "fss", Origin: "cat", Duration: 6000,
		LookupKey: "T\x1f2020-01-01", FetchedRun: 1}); err != nil {
		t.Fatal(err)
	}
	// Between apply and prune the keeper's file is replaced by a 3000 s cut.
	cut := scene("10", "/data/keep/best.mp4", 1<<30, withOshash("cccccccccccccccc"), withDur(3000))
	cut.Files[0].ID = "f10b"
	f.scenes["10"] = cut
	return f, c, l, cut
}

func TestPruneRefusesAKeeperWhoseFileChangedSinceApply(t *testing.T) {
	f, c, l, _ := changedKeeperSetup(t)
	if err := evidence.MarkScenes(t.Context(), l, 0); err != nil { // runPrune's first step
		t.Fatal(err)
	}
	if _, err := Prune(t.Context(), c, l, PruneOptions{Commit: true, BackupDir: t.TempDir()}); err != nil {
		t.Fatal(err)
	}
	if slices.Contains(f.writes(), "deleteFiles") {
		t.Fatalf("prune merged into keeper 10 whose Stash file is a 3000 s cut of the 6000 s scene and deleted the complete copy: %v", f.writes())
	}
}

// Control: after a sync the ledger sees the cut and prune refuses.
func TestPruneRefusesOnceSynced(t *testing.T) {
	f, c, l, cut := changedKeeperSetup(t)
	run, _ := l.BeginRun(t.Context(), "full", "")
	if err := l.UpsertScenes(t.Context(), run, []stash.Scene{cut}); err != nil {
		t.Fatal(err)
	}
	if err := evidence.MarkScenes(t.Context(), l, 0); err != nil {
		t.Fatal(err)
	}
	if _, err := Prune(t.Context(), c, l, PruneOptions{Commit: true, BackupDir: t.TempDir()}); err != nil {
		t.Fatal(err)
	}
	if slices.Contains(f.writes(), "deleteFiles") {
		t.Fatalf("control: %v", f.writes())
	}
}
