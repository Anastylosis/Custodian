package reclaim

import (
	"slices"
	"strings"
	"testing"

	"github.com/Anastylosis/Custodian/internal/ledger"
	stash "github.com/Anastylosis/stash-go"
)

func TestPruneHoldsTheKeeperToLeftovers(t *testing.T) {
	f, c, l := mergedNotDeleted(t, PruneOptions{})
	f.mu.Lock()
	kept := f.scenes["10"]
	kept.Files = slices.Clone(kept.Files)
	for i := range kept.Files {
		switch kept.Files[i].ID {
		case "f10":
			kept.Files[i].Duration = 1200
		case "f11":
			kept.Files[i].Duration = 3600
		}
	}
	f.scenes["10"] = kept
	f.mu.Unlock()
	rep, err := Prune(t.Context(), c, l, PruneOptions{Commit: true, BackupDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("done=%v reason=%q writes=%v", rep.Groups[0].Done, rep.Groups[0].Reason, f.writes())
	if n := strings.Count(strings.Join(f.writes(), " "), "deleteFiles"); n != 1 || !strings.Contains(rep.Groups[0].Reason, "file f11") {
		t.Errorf("deleteFiles sent %d times, reason %q; want the 3600 s leftover kept", n, rep.Groups[0].Reason)
	}
}

func TestCompleteIsNotOfferedForAnUnprobedLoser(t *testing.T) {
	scenes := []stash.Scene{
		scene("10", "/data/keep/a.mp4", 4<<30, withOshash("aaaaaaaaaaaaaaaa"), withDur(1500)),
		scene("11", "/data/keep/b.mp4", 2<<30, withOshash("bbbbbbbbbbbbbbbb"), withDur(0)),
	}
	_, c := newFakeStash(t, scenes...)
	l := newLedger(t)
	sig := "aaaaaaaaaaaaaaaa+bbbbbbbbbbbbbbbb"
	seedGroups(t, l, planned{sig, "10", scenes})
	if err := l.MarkComplete(t.Context(), "10", "checked", "2026-12-17T00:00:00Z"); err != nil {
		t.Fatal(err)
	}
	rep, err := Apply(t.Context(), c, l, Options{Commit: true, BackupDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	g := rep.Groups[0]
	t.Logf("skipped=%v reason=%q", g.Skipped, g.Reason)
	if !g.Skipped || strings.Contains(g.Reason, "groups complete") {
		t.Errorf("hint offers `groups complete`, keeper already complete, still refused: %s", g.Reason)
	}
}

func TestCompleteDoesNotWaiveALongerCopy(t *testing.T) {
	scenes := []stash.Scene{
		scene("10", "/data/keep/a.mp4", 4<<30, withOshash("aaaaaaaaaaaaaaaa"), withDur(3000)),
		scene("11", "/data/keep/b.mp4", 2<<30, withOshash("bbbbbbbbbbbbbbbb"), withDur(3600)),
	}
	f, c := newFakeStash(t, scenes...)
	l := newLedger(t)
	sig := "aaaaaaaaaaaaaaaa+bbbbbbbbbbbbbbbb"
	seedGroups(t, l, planned{sig, "10", scenes})
	if err := l.MarkComplete(t.Context(), "10", "stash-box runtime counts the trailer", "2026-12-17T00:00:00Z"); err != nil {
		t.Fatal(err)
	}
	rep, err := Apply(t.Context(), c, l, Options{Commit: true, BackupDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	g := rep.Groups[0]
	t.Logf("done=%v reason=%q writes=%v", g.Done, g.Reason, f.writes())
	if g.Done {
		t.Errorf("kept 3000 s keeper (complete vs canonical) and quarantined 3600 s copy")
	}
}

func TestPlanKeepsTheLongerCopyAndApplyAgrees(t *testing.T) {
	scenes := []stash.Scene{
		scene("10", "/data/keep/a.mp4", 4<<30, withOshash("aaaaaaaaaaaaaaaa"), withDur(3520)),
		scene("11", "/data/keep/b.mp4", 2<<30, withOshash("bbbbbbbbbbbbbbbb"), withDur(3680)),
	}
	scenes[1].Files[0].Width, scenes[1].Files[0].Height = 1280, 720
	_, c := newFakeStash(t, scenes...)
	l := newLedger(t)
	sig := "aaaaaaaaaaaaaaaa+bbbbbbbbbbbbbbbb"
	seedGroups(t, l, planned{sig, "10", scenes})
	for _, id := range []string{"10", "11"} {
		if err := l.PutCanonical(t.Context(), ledger.Canonical{SceneID: id, Source: "stash-box", Origin: "https://sb/graphql", Duration: 3600, LookupKey: "sbid-1", FetchedRun: 1}); err != nil {
			t.Fatal(err)
		}
	}
	k := r11Plan(t, l, sig)
	rep, err := Apply(t.Context(), c, l, Options{Commit: true, BackupDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	g := rep.Groups[0]
	t.Logf("plan keeper=%s; apply skipped=%v reason=%q", k, g.Skipped, g.Reason)
	if k != "11" || g.Skipped {
		t.Errorf("plan kept %q, apply skipped=%v (%s); want 11 kept and applied", k, g.Skipped, g.Reason)
	}
}
