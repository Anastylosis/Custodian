package reclaim

import (
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Anastylosis/Custodian/internal/evidence"
	"github.com/Anastylosis/Custodian/internal/ledger"
	stash "github.com/Anastylosis/stash-go"
)

// Both copies unprobed (duration 0) while a 6000 s runtime is on file: scan
// calls it certain ("durations agree", 0 = 0), nothing is ever marked, and
// apply's and prune's unprobed rule only fires beside a measured copy.
func r10Unprobed(t *testing.T, liveKeeperDur float64) []string {
	scenes := []stash.Scene{
		scene("10", "/data/keep/best.mp4", 4<<30, withOshash("aaaaaaaaaaaaaaaa"), withDur(0)),
		scene("11", "/data/_quarantine/worse.mp4", 2<<30, withOshash("bbbbbbbbbbbbbbbb"), withDur(0), withTag(DefaultTag),
			withTitle("T"), func(sc *stash.Scene) { sc.Date = "2020-01-01" }),
	}
	f, c := newFakeStash(t, scenes...)
	l := newLedger(t)
	quarantinedGroup(t, l, "aaaaaaaaaaaaaaaa+bbbbbbbbbbbbbbbb", "10", scenes, 60*24*time.Hour)
	if err := l.PutCanonical(t.Context(), ledger.Canonical{SceneID: "11", Source: "fss", Origin: "cat", Duration: 6000,
		LookupKey: "T\x1f2020-01-01", FetchedRun: 1}); err != nil {
		t.Fatal(err)
	}
	live := f.scenes["10"]
	live.Files[0].Duration = liveKeeperDur // Stash probed it since; same bytes, same oshash
	f.scenes["10"] = live
	if err := evidence.MarkScenes(t.Context(), l, 0); err != nil {
		t.Fatal(err)
	}
	if _, err := Prune(t.Context(), c, l, PruneOptions{Commit: true, BackupDir: t.TempDir()}); err != nil {
		t.Fatal(err)
	}
	return f.writes()
}

func TestPruneRefusesAnUnmeasuredKeeper(t *testing.T) {
	if w := r10Unprobed(t, 0); slices.Contains(w, "deleteFiles") {
		t.Errorf("never measured: prune deleted the loser although a 6000 s runtime is on file and keeper 10 has no duration: %v", w)
	}
}

func TestPruneHoldsTheLiveKeeperToTheRuntimes(t *testing.T) {
	if w := r10Unprobed(t, 3000); slices.Contains(w, "deleteFiles") {
		t.Errorf("Stash now says keeper 10 is 3000 s of 6000 s (ledger not synced): prune deleted the loser: %v", w)
	}
}

// Keeper had no oshash at scan and apply (token scene:10); Stash computes it
// before prune. Prune refuses for good: scan never rewrites a quarantined group.
func TestPruneSendsAChangedKeeperToUndo(t *testing.T) {
	scenes := []stash.Scene{
		scene("10", "/data/keep/best.mp4", 4<<30, withDur(6000)),
		scene("11", "/data/_quarantine/worse.mp4", 2<<30, withOshash("bbbbbbbbbbbbbbbb"), withDur(6000), withTag(DefaultTag)),
	}
	f, c := newFakeStash(t, scenes...)
	l := newLedger(t)
	sig := "bbbbbbbbbbbbbbbb+scene:10"
	quarantinedGroup(t, l, sig, "10", scenes, 60*24*time.Hour)
	live := f.scenes["10"]
	live.Files[0].Fingerprints = []stash.Fingerprint{{Type: "oshash", Value: "aaaaaaaaaaaaaaaa"}}
	f.scenes["10"] = live
	run, _ := l.BeginRun(t.Context(), "full", "")
	if err := l.UpsertScenes(t.Context(), run, []stash.Scene{live, scenes[1]}); err != nil { // the sync the hint asks for
		t.Fatal(err)
	}
	ts, _ := l.TerminalSignatures(t.Context())
	rep, err := Prune(t.Context(), c, l, PruneOptions{Commit: true, BackupDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("terminal (scan skips): %v; writes %v; reason: %s", ts[sig], f.writes(), rep.Groups[0].Reason)
	if !rep.Groups[0].Skipped || !strings.Contains(rep.Groups[0].Reason, "custodian undo") {
		t.Errorf("group = %+v; want it held with undo as the way out", rep.Groups[0])
	}
}
