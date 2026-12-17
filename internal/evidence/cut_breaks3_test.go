package evidence

import (
	"context"
	"testing"

	"github.com/Anastylosis/Custodian/internal/ledger"
	stash "github.com/Anastylosis/stash-go"
)

// A mark seeded at upgrade names no endpoint; another endpoint's match does
// not lift it.
func TestASeededMarkOutlastsAnotherEndpoint(t *testing.T) {
	ctx := context.Background()
	l := newTestLedger(t)
	sb := stash.StashID{Endpoint: "https://sb", ID: "uuid-1"}
	fd := stash.StashID{Endpoint: "https://fansdb", ID: "fd-2"}
	seedScenes(t, l, []stash.Scene{
		fixtureScene("1", 7200, 1_000_000, "h1", sb),
		fixtureScene("2", 7100, 4_000_000, "h2", sb, fd),
	})
	// What seedCuts writes for an old "(shorter)" row against StashDB.
	if err := l.MarkCut(ctx, "2", ledger.CutMark{Source: "stash-box", Canon: 7200, Detail: "seeded"}, 0); err != nil {
		t.Fatal(err)
	}
	// StashDB row not usable (pre-v8 row without lookup key / not refetched yet); FansDB answers 7100.
	putCanonical(t, l, "2", "stash-box", "https://fansdb", 7100)
	runScan(t, l)
	cuts, _ := l.CutScenes(ctx, []string{"1", "2"})
	if k := keptBy(t, l); k == "2" {
		t.Fatalf("seeded StashDB mark lifted by FansDB match; cut 2 kept (cuts=%v)", cuts)
	}
}

// Only the complete copy has a runtime: the cut, with none of its own, is
// measured against the group's.
func TestACopyWithoutItsOwnRuntimeIsMeasuredByTheGroups(t *testing.T) {
	ctx := context.Background()
	l := newTestLedger(t)
	sid := stash.StashID{Endpoint: "https://sb", ID: "uuid-1"}
	seedScenes(t, l, []stash.Scene{fixtureScene("1", 7200, 1_000_000, "h1", sid), fixtureScene("2", 7100, 4_000_000, "h2", sid)})
	putCanonical(t, l, "1", "fss", "cat", 7200)
	runScan(t, l)
	runRejudge(t, l)
	gs, _ := l.Groups(ctx, ledger.GroupFilter{})
	for _, g := range gs {
		t.Logf("group %s %v %s", g.Verdict, g.SceneIDs, g.Reason)
	}
	cuts, _ := l.CutScenes(ctx, []string{"1", "2"})
	if k := keptBy(t, l); k == "2" {
		t.Fatalf("scene 2 is 100s short of the group's 7200s runtime and is kept (cuts=%v)", cuts)
	}
}
