package reclaim

import (
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Anastylosis/Custodian/internal/ledger"
	stash "github.com/Anastylosis/stash-go"
)

const sigTwo = "scene:20+scene:21"

// Two groups old enough to prune, the first keeper linked on two stash-boxes,
// of which one is known to run as long as both copies.
func submitFixture(t *testing.T) (*fakeStash, *stash.Client, *ledger.Ledger) {
	t.Helper()
	keeper := scene("10", "/data/keep/best.mp4", 4<<30)
	keeper.StashIDs = []stash.StashID{{Endpoint: "https://sb", ID: "a"}, {Endpoint: "https://other", ID: "b"}}
	one := []stash.Scene{keeper, scene("11", "/data/_quarantine/worse.mp4", 2<<30, withTag(DefaultTag))}
	two := []stash.Scene{scene("20", "/data/keep/two.mp4", 4<<30), scene("21", "/data/_quarantine/two.mp4", 2<<30, withTag(DefaultTag))}
	f, c := newFakeStash(t, slices.Concat(one, two)...)
	l := newLedger(t)
	seedGroups(t, l, planned{sig1, "10", one}, planned{sigTwo, "20", two})
	runID, err := l.BeginRun(t.Context(), "apply", "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := l.DB().Exec(`UPDATE run SET started_at = ? WHERE id = ?`, time.Now().UTC().Add(-60*24*time.Hour).Format(time.RFC3339), runID); err != nil {
		t.Fatal(err)
	}
	for sig, scenes := range map[string][]stash.Scene{sig1: one, sigTwo: two} {
		if err := l.SetOutcome(t.Context(), sig, ledger.VerdictQuarantined, runID); err != nil {
			t.Fatal(err)
		}
		logQuarantine(t, l, runID, scenes[0].ID, scenes)
		pf := scenes[1].PrimaryFile()
		if err := l.RecordApplied(t.Context(), sig, ledger.AppliedFile{SceneID: scenes[1].ID, FileID: pf.ID, Path: pf.Path, Duration: pf.Duration}); err != nil {
			t.Fatal(err)
		}
	}
	entry := ledger.Entry{SceneID: "10", Endpoint: "https://sb", EntryID: "a", Found: true, Duration: keeper.Files[0].Duration}
	if err := l.PutEntry(t.Context(), entry); err != nil {
		t.Fatal(err)
	}
	return f, c, l
}

func TestPruneSubmitsFingerprintsBeforeTheDelete(t *testing.T) {
	f, c, l := submitFixture(t)
	dry, err := Prune(t.Context(), c, l, PruneOptions{SubmitFingerprints: true})
	if err != nil || len(f.writes()) != 0 {
		t.Fatalf("%v, sent %v", err, f.writes())
	}
	for _, want := range []string{"would submit to https://sb\n", "not submitted to https://other: the linked scene's length is not known"} {
		if !strings.Contains(dry.String(), want) {
			t.Errorf("no %q in\n%s", want, dry.String())
		}
	}
	rep, err := Prune(t.Context(), c, l, PruneOptions{Commit: true, BackupDir: t.TempDir(), SubmitFingerprints: true})
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"backupDatabase", "sceneMerge", "submitStashBoxFingerprints", "deleteFiles", "sceneMerge", "deleteFiles"}
	if got := f.writes(); !slices.Equal(got, want) {
		t.Errorf("writes = %v, want %v\n%s", got, want, rep.String())
	}
	in, _ := f.input(t, "submitStashBoxFingerprints", 0)["input"].(map[string]any)
	if in["stash_box_endpoint"] != "https://sb" || !slices.Equal(toStrings(in["scene_ids"]), []string{"10"}) {
		t.Errorf("submitted %v", in)
	}
	if !strings.Contains(rep.String(), "fingerprints: submitted to https://sb\n") {
		t.Errorf("not reported:\n%s", rep.String())
	}
}

func TestPruneDoesNotSubmitACopyOfAnotherLength(t *testing.T) {
	f, c, l := submitFixture(t)
	if err := l.PutEntry(t.Context(), ledger.Entry{SceneID: "10", Endpoint: "https://sb", EntryID: "a", Found: true, Duration: 9999}); err != nil {
		t.Fatal(err)
	}
	rep, err := Prune(t.Context(), c, l, PruneOptions{Commit: true, BackupDir: t.TempDir(), SubmitFingerprints: true})
	if err != nil || slices.Contains(f.writes(), "submitStashBoxFingerprints") || !strings.Contains(rep.String(), "the linked scene 9999s") {
		t.Errorf("%v, sent %v\n%s", err, f.writes(), rep.String())
	}
}

// Fingerprints that cannot go out cost no copy, and the next run finishes.
func TestPruneKeepsTheCopiesWhenSubmittingFails(t *testing.T) {
	f, c, l := submitFixture(t)
	f.failOn = map[string]string{"submitStashBoxFingerprints": "the box is down"}
	opts := PruneOptions{Commit: true, BackupDir: t.TempDir(), SubmitFingerprints: true}
	rep, err := Prune(t.Context(), c, l, opts)
	if err != nil {
		t.Fatal(err)
	}
	if got := f.writes(); !slices.Equal(got, []string{"backupDatabase", "sceneMerge", "submitStashBoxFingerprints"}) {
		t.Errorf("writes = %v\n%s", got, rep.String())
	}
	assertVerdict(t, l, sig1, ledger.VerdictQuarantined)
	assertVerdict(t, l, sigTwo, ledger.VerdictQuarantined)
	if !strings.Contains(rep.String(), "files were NOT deleted, because their fingerprints") || !strings.Contains(rep.String(), "earlier in this run") || strings.Contains(rep.String(), "submitted to https://sb\n") {
		t.Errorf("not said:\n%s", rep.String())
	}

	if m, err := l.MergedLengths(t.Context(), []string{"20"}); err != nil || len(m) != 0 {
		t.Errorf("the group left as it is counts as merged: %v %v", m, err)
	}
	f.failOn, opts.BackupDir = nil, t.TempDir()
	if rep, err = Prune(t.Context(), c, l, opts); err != nil {
		t.Fatal(err)
	}
	if got := f.writes()[3:]; !slices.Equal(got, []string{"backupDatabase", "submitStashBoxFingerprints", "deleteFiles", "sceneMerge", "deleteFiles"}) {
		t.Errorf("the second run wrote %v\n%s", got, rep.String())
	}
	assertVerdict(t, l, sig1, ledger.VerdictReclaimed)
	assertVerdict(t, l, sigTwo, ledger.VerdictReclaimed)
}
