package evidence

import (
	"context"
	"testing"

	"github.com/Anastylosis/Custodian/internal/keeper"
	"github.com/Anastylosis/Custodian/internal/ledger"
	stash "github.com/Anastylosis/stash-go"
)

func r13Verdicts(t *testing.T, l *ledger.Ledger) {
	gs, _ := l.Groups(context.Background(), ledger.GroupFilter{})
	for _, g := range gs {
		t.Logf("group %s %s (%s)", g.Signature, g.Verdict, g.Reason)
	}
}

func TestCopiesMatchingTheRuntimeCompeteOnQuality(t *testing.T) {
	ctx := context.Background()
	l := newTestLedger(t)
	sid := stash.StashID{Endpoint: "https://sb", ID: "uuid-1"}
	seedScenes(t, l, []stash.Scene{fixtureScene("1", 3520, 8_000_000_000, "h1", sid), fixtureScene("2", 3680, 1_000_000_000, "h2", sid)})
	putCanonical(t, l, "1", "stash-box", "https://sb", 3600)
	putCanonical(t, l, "2", "stash-box", "https://sb", 3600)
	runScan(t, l)
	r13Verdicts(t, l)
	k := keptBy(t, l)
	t.Logf("kept %q", k)
	if err := l.MarkComplete(ctx, "1", "checked: no intro", "2026-12-17T00:00:00Z"); err != nil {
		t.Fatal(err)
	}
	k2 := keptBy(t, l)
	gs, _ := l.Groups(ctx, ledger.GroupFilter{Verdict: Certain})
	if len(gs) == 1 {
		files, _ := l.PrimaryFiles(ctx, gs[0].SceneIDs)
		r := keeper.DefaultRules()
		r.Cuts, _ = l.CutScenes(ctx, gs[0].SceneIDs)
		t.Logf("after complete: cuts=%v steps=%+v", r.Cuts, keeper.Choose(gs[0], files, r).Steps)
	}
	if k == "2" && k2 == "2" {
		t.Errorf("8 GB copy matching canonical dropped for 1 GB one, and groups complete cannot change it (kept %q then %q)", k, k2)
	}
}

func TestPartialEligibleCopiesCompeteOnQuality(t *testing.T) {
	l := newTestLedger(t)
	sid := stash.StashID{Endpoint: "https://sb", ID: "uuid-1"}
	seedScenes(t, l, []stash.Scene{
		fixtureScene("1", 3520, 8_000_000_000, "h1", sid),
		fixtureScene("2", 3680, 1_000_000_000, "h2", sid),
		fixtureScene("3", 1800, 500_000_000, "h3", sid),
	})
	for _, id := range []string{"1", "2", "3"} {
		putCanonical(t, l, id, "stash-box", "https://sb", 3600)
	}
	runScan(t, l)
	r13Verdicts(t, l)
	if k := keptBy(t, l); k == "2" {
		t.Errorf("partial: eligible 8 GB copy dropped for the 1 GB one")
	}
}
