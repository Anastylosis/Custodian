package evidence

import (
	"context"
	"testing"

	"github.com/Anastylosis/Custodian/internal/ledger"
	stash "github.com/Anastylosis/stash-go"
)

func dumpGroups(t *testing.T, l *ledger.Ledger, at string) {
	gs, _ := l.Groups(context.Background(), ledger.GroupFilter{})
	for _, g := range gs {
		t.Logf("%s: %s %s (%s)", at, g.Signature, g.Verdict, g.Reason)
	}
}

func TestUnprobedCopiesAreNotCertain(t *testing.T) {
	l := newTestLedger(t)
	sid := stash.StashID{Endpoint: "https://sb", ID: "uuid-1"}
	seedScenes(t, l, []stash.Scene{fixtureScene("1", 0, 3_000_000_000, "h1", sid), fixtureScene("2", 0, 1_000_000_000, "h2", sid)})
	runScan(t, l)
	runRejudge(t, l)
	dumpGroups(t, l, "after scan+rejudge")
	if k := keptBy(t, l); k != "" {
		t.Errorf("no copy measured, no runtime: plan keeps %q", k)
	}
}

func TestConfirmedReReleaseKeepsTheLongerCut(t *testing.T) {
	l := newTestLedger(t)
	a := stash.StashID{Endpoint: "https://sb", ID: "uuid-a"}
	b := stash.StashID{Endpoint: "https://sb", ID: "uuid-b"}
	seedScenes(t, l, []stash.Scene{fixtureScene("1", 6000, 1_000_000_000, "h1", a), fixtureScene("2", 5400, 3_000_000_000, "h2", b)})
	putCanonical(t, l, "1", "stash-box", "https://sb", 6000)
	putCanonical(t, l, "2", "stash-box", "https://sb", 5400)
	if err := l.ReplaceGroups(context.Background(), 1, []ledger.Group{{Signature: "h1+h2", SceneIDs: []string{"1", "2"}, Verdict: Conflicted, Reason: "x"}}); err != nil {
		t.Fatal(err)
	}
	confirm(t, l, "h1+h2")
	runRejudge(t, l)
	dumpGroups(t, l, "after confirm+rejudge")
	if k := keptBy(t, l); k != "1" {
		t.Errorf("kept %q, want 1 (the copy matching the longer entry)", k)
	}
}

func TestEntriesApartPastTheCutLineKeepNothing(t *testing.T) {
	l := newTestLedger(t)
	a := stash.StashID{Endpoint: "https://sb", ID: "uuid-a"}
	b := stash.StashID{Endpoint: "https://sb", ID: "uuid-b"}
	seedScenes(t, l, []stash.Scene{fixtureScene("1", 6000, 1_000_000_000, "h1", a), fixtureScene("2", 6000, 3_000_000_000, "h2", b)})
	putCanonical(t, l, "1", "stash-box", "https://sb", 6000)
	putCanonical(t, l, "2", "stash-box", "https://sb", 6110)
	if err := l.ReplaceGroups(context.Background(), 1, []ledger.Group{{Signature: "h1+h2", SceneIDs: []string{"1", "2"}, Verdict: Conflicted, Reason: "x"}}); err != nil {
		t.Fatal(err)
	}
	confirm(t, l, "h1+h2")
	runRejudge(t, l)
	dumpGroups(t, l, "after confirm+rejudge")
	// The 90 s cut line is stricter than the 120 s entry tolerance: nothing
	// is kept until the operator says which copy is whole.
	if k := keptBy(t, l); k != "" {
		t.Errorf("kept %q though each copy is short of an entry", k)
	}
}
