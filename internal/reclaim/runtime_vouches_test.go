package reclaim

import (
	"testing"

	"github.com/Anastylosis/Custodian/internal/ledger"
	stash "github.com/Anastylosis/stash-go"
)

func TestACopyMatchingTheRuntimeCompetesOnQuality(t *testing.T) {
	scenes := []stash.Scene{
		scene("10", "/data/keep/a-4k.mp4", 8<<30, withOshash("aaaaaaaaaaaaaaaa"), withDur(3520)),
		scene("11", "/data/keep/b-480p.mp4", 1<<30, withOshash("bbbbbbbbbbbbbbbb"), withDur(3680)),
	}
	for i := range scenes {
		scenes[i].StashIDs = []stash.StashID{{Endpoint: "https://sb/graphql", ID: "sbid-1"}}
	}
	scenes[0].Files[0].Width, scenes[0].Files[0].Height = 3840, 2160
	scenes[1].Files[0].Width, scenes[1].Files[0].Height = 854, 480
	_, c := newFakeStash(t, scenes...)
	l := newLedger(t)
	sig := "aaaaaaaaaaaaaaaa+bbbbbbbbbbbbbbbb"
	seedGroups(t, l, planned{sig, "10", scenes})
	for _, id := range []string{"10", "11"} {
		if err := l.PutCanonical(t.Context(), ledger.Canonical{SceneID: id, Source: "stash-box", Origin: "https://sb/graphql", Duration: 3600, LookupKey: "sbid-1", FetchedRun: 1}); err != nil {
			t.Fatal(err)
		}
	}
	if err := l.MarkComplete(t.Context(), "10", "checked: only the intro is missing", "2026-12-17T00:00:00Z"); err != nil {
		t.Fatal(err)
	}
	k := r11Plan(t, l, sig)
	rep, err := Apply(t.Context(), c, l, Options{Commit: true, BackupDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	g := rep.Groups[0]
	t.Logf("plan keeper=%s; apply done=%v losers=%+v", k, g.Done, g.Losers)
	if k != "10" || !g.Done {
		t.Errorf("4K copy matching the runtime (and marked complete) quarantined; 480p kept")
	}
}
