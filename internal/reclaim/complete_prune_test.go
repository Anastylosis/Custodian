package reclaim

import (
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Anastylosis/Custodian/internal/ledger"
	stash "github.com/Anastylosis/stash-go"
)

func TestCompleteUnblocksPruneShortOfARuntime(t *testing.T) {
	scenes := []stash.Scene{
		scene("10", "/data/keep/a.mp4", 4<<30, withOshash("aaaaaaaaaaaaaaaa"), withDur(1800),
			func(sc *stash.Scene) { sc.StashIDs = []stash.StashID{{Endpoint: "https://sb/graphql", ID: "sbid-1"}} }),
		scene("11", "/data/_quarantine/b.mp4", 2<<30, withOshash("bbbbbbbbbbbbbbbb"), withDur(1800), withTag(DefaultTag)),
	}
	f, c := newFakeStash(t, scenes...)
	l := newLedger(t)
	sig := "aaaaaaaaaaaaaaaa+bbbbbbbbbbbbbbbb"
	quarantinedGroup(t, l, sig, "10", scenes, 60*24*time.Hour)
	if err := l.PutCanonical(t.Context(), ledger.Canonical{SceneID: "10", Source: "stash-box", Origin: "https://sb/graphql", Duration: 2000, LookupKey: "sbid-1", FetchedRun: 1}); err != nil {
		t.Fatal(err)
	}
	rep, _ := Prune(t.Context(), c, l, PruneOptions{})
	if !rep.Groups[0].Skipped || !strings.Contains(rep.Groups[0].Reason, "groups complete") {
		t.Fatalf("before complete: %+v; want it held, naming groups complete", rep.Groups[0])
	}
	if err := l.MarkComplete(t.Context(), "10", "checked", "2026-12-17T00:00:00Z"); err != nil {
		t.Fatal(err)
	}
	if _, err := Prune(t.Context(), c, l, PruneOptions{Commit: true, BackupDir: t.TempDir()}); err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(f.writes(), "deleteFiles") {
		t.Errorf("complete did not unblock prune: writes %v", f.writes())
	}
}

func TestCompleteDoesNotUnblockPruneShortOfACopy(t *testing.T) {
	scenes := []stash.Scene{
		scene("10", "/data/keep/a.mp4", 4<<30, withOshash("aaaaaaaaaaaaaaaa"), withDur(1500)),
		scene("11", "/data/_quarantine/b.mp4", 2<<30, withOshash("bbbbbbbbbbbbbbbb"), withDur(1800), withTag(DefaultTag)),
	}
	f, c := newFakeStash(t, scenes...)
	l := newLedger(t)
	sig := "aaaaaaaaaaaaaaaa+bbbbbbbbbbbbbbbb"
	quarantinedGroup(t, l, sig, "10", scenes, 60*24*time.Hour)
	if err := l.MarkComplete(t.Context(), "10", "checked", "2026-12-17T00:00:00Z"); err != nil {
		t.Fatal(err)
	}
	rep, err := Prune(t.Context(), c, l, PruneOptions{Commit: true, BackupDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	if slices.Contains(f.writes(), "deleteFiles") || !strings.Contains(rep.Groups[0].Reason, "custodian undo") {
		t.Errorf("group %+v, writes %v; want it held with undo as the way out", rep.Groups[0], f.writes())
	}
}
