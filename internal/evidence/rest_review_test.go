package evidence

import (
	"context"
	"testing"

	"github.com/Anastylosis/Custodian/internal/ledger"
	stash "github.com/Anastylosis/stash-go"
)

func TestAStashIDGroupCarriesAnotherEndpointsConflict(t *testing.T) {
	ctx := context.Background()
	l := newTestLedger(t)
	shared := stash.StashID{Endpoint: "https://stashdb", ID: "S"}
	seedScenes(t, l, []stash.Scene{
		fixtureScene("1", 1800, 1000, "hA", shared, stash.StashID{Endpoint: "https://fansdb", ID: "F1"}),
		fixtureScene("2", 1801, 900, "hB", shared, stash.StashID{Endpoint: "https://fansdb", ID: "F2"}),
	})
	if _, err := Run(ctx, l, []Generator{StashIDGenerator{}}, Policy{Tolerance: DefaultTolerance}); err != nil {
		t.Fatal(err)
	}
	gs, _ := l.Groups(ctx, ledger.GroupFilter{})
	for _, g := range gs {
		t.Logf("verdict=%s reason=%s", g.Verdict, g.Reason)
		if g.Verdict == Certain {
			t.Errorf("BUG: group with conflicting fansdb ids is certain")
		}
	}
}

func TestTitleDateIgnoresTitlesThatFoldToNothing(t *testing.T) {
	ctx := context.Background()
	l := newTestLedger(t)
	a := fixtureScene("1", 3600, 1000, "hA")
	a.Title, a.Date = "花子の休日", "2024-01-01"
	b := fixtureScene("2", 3650, 900, "hB")
	b.Title, b.Date = "さくらの夏", "2024-01-01"
	seedScenes(t, l, []stash.Scene{a, b})
	gs, err := TitleDateGenerator{}.Find(ctx, l)
	if err != nil {
		t.Fatal(err)
	}
	if len(gs) != 0 {
		t.Errorf("BUG: unrelated titles grouped: %+v", gs[0].Evidence[0])
	}
}

func TestTitleDateCarriesStashIDConflicts(t *testing.T) {
	ctx := context.Background()
	l := newTestLedger(t)
	a := fixtureScene("1", 1800, 1000, "hA", stash.StashID{Endpoint: "e", ID: "X"})
	a.Title, a.Date = "Bonus", "2024-01-01"
	b := fixtureScene("2", 1800, 900, "hB", stash.StashID{Endpoint: "e", ID: "Y"})
	b.Title, b.Date = "Bonus", "2024-01-01"
	seedScenes(t, l, []stash.Scene{a, b})
	if _, err := Run(ctx, l, []Generator{TitleDateGenerator{}}, Policy{Tolerance: DefaultTolerance}); err != nil {
		t.Fatal(err)
	}
	gs, _ := l.Groups(ctx, ledger.GroupFilter{})
	for _, g := range gs {
		t.Logf("verdict=%s", g.Verdict)
		if g.Verdict != Rejected {
			t.Errorf("BUG: title_date group with conflicting stash_ids on one endpoint is %s, not rejected", g.Verdict)
		}
	}
}
