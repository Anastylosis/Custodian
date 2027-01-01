package evidence

import (
	"context"
	"maps"
	"slices"
	"testing"

	"github.com/Anastylosis/Custodian/internal/ledger"
	stash "github.com/Anastylosis/stash-go"
)

// Of copies 1, 2 and 3 only 1 and 2 were confirmed, 3 left out.
func TestAConfirmedPartIsAGroupOfItsOwn(t *testing.T) {
	ctx := context.Background()
	l := newTestLedger(t)
	sid := stash.StashID{Endpoint: "https://box.test/graphql", ID: "same"}
	all := []stash.Scene{
		fixtureScene("1", 1000, 900, "h1", sid), fixtureScene("2", 1000, 800, "h2", sid),
		fixtureScene("3", 2000, 5000, "h3", sid), fixtureScene("4", 2000, 4000, "h4", sid),
	}
	scan := func(scenes ...stash.Scene) map[string]string {
		t.Helper()
		seedScenes(t, l, scenes)
		if _, err := Run(ctx, l, []Generator{StashIDGenerator{}}, Policy{Tolerance: DefaultTolerance}); err != nil {
			t.Fatal(err)
		}
		groups, err := l.Groups(ctx, ledger.GroupFilter{})
		if err != nil {
			t.Fatal(err)
		}
		got := map[string]string{}
		for _, g := range groups {
			got[g.Signature] = g.Verdict
		}
		return got
	}
	want := func(what string, got, want map[string]string) {
		t.Helper()
		if len(got) != len(want) {
			t.Errorf("%s: groups %v, want %v", what, got, want)
		}
		for sig, v := range want {
			if got[sig] != v {
				t.Errorf("%s: %s is %q, want %q", what, sig, got[sig], v)
			}
		}
	}

	want("before", scan(all[:3]...), map[string]string{"h1+h2+h3": Conflicted})
	if err := l.PutDecision(ctx, ledger.Decision{Key: "h1+h2", Kind: "duplicate", Value: ledger.DecisionPart, Notes: "seen"}, "h3"); err != nil {
		t.Fatal(err)
	}
	want("confirmed", scan(all[:3]...), map[string]string{"h1+h2": Certain})
	g, _, err := l.GroupBySignature(ctx, "h1+h2")
	if err != nil || !slices.Equal(g.SceneIDs, []string{"1", "2"}) || g.Reclaimable != 800 {
		t.Errorf("part = %+v, %v", g, err)
	}
	for _, e := range g.Evidence {
		if e.Kind == "duration_spread" && e.Detail != "1000s vs 1000s" {
			t.Errorf("evidence of the whole group stayed: %+v", e)
		}
	}

	// A fourth copy joins: it is grouped with what was left out, not the part.
	want("a copy joined", scan(all...), map[string]string{"h1+h2": Certain, "h3+h4": Certain})

	// Copy 2 is gone: the one kept is still apart from the one left out.
	if _, err := l.DB().Exec(`UPDATE file SET gone_run = 99 WHERE oshash = 'h2'`); err != nil {
		t.Fatal(err)
	}
	if _, err := l.DB().Exec(`UPDATE scene SET gone_run = 99 WHERE id = '2'`); err != nil {
		t.Fatal(err)
	}
	want("after the reclaim", scan(all[0], all[2], all[3]), map[string]string{"h1+h3+h4": Dismissed})

	if err := l.DeleteDecision(ctx, "h1+h2"); err != nil {
		t.Fatal(err)
	}
	want("restored", scan(all[0], all[2], all[3]), map[string]string{"h1+h3+h4": Conflicted})
}

// Of copies 1, 2 and 3 only 3 was dismissed.
func TestTheCopiesADismissalLeftAloneAreJudgedOnTheirOwn(t *testing.T) {
	ctx := context.Background()
	l := newTestLedger(t)
	sid := stash.StashID{Endpoint: "https://box.test/graphql", ID: "same"}
	all := []stash.Scene{
		fixtureScene("1", 1000, 900, "h1", sid), fixtureScene("2", 1000, 800, "h2", sid),
		fixtureScene("3", 2000, 5000, "h3", sid), fixtureScene("4", 2000, 4000, "h4", sid),
	}
	check := func(what string, scenes []stash.Scene, want map[string]string) {
		t.Helper()
		seedScenes(t, l, scenes)
		if _, err := Run(ctx, l, []Generator{StashIDGenerator{}}, Policy{Tolerance: DefaultTolerance}); err != nil {
			t.Fatal(err)
		}
		groups, err := l.Groups(ctx, ledger.GroupFilter{})
		if err != nil {
			t.Fatal(err)
		}
		got := map[string]string{}
		for _, g := range groups {
			got[g.Signature] = g.Verdict
		}
		if !maps.Equal(got, want) {
			t.Errorf("%s: %v, want %v", what, got, want)
		}
	}
	dismiss := func(key string, out ...string) {
		t.Helper()
		d := ledger.Decision{Key: key, Kind: "not_duplicate", Notes: "seen"}
		if len(out) > 0 {
			d.Value = ledger.DismissOnly(out)
		}
		if err := l.PutDecision(ctx, d); err != nil {
			t.Fatal(err)
		}
	}

	dismiss("h1+h2+h3")
	check("dismissed whole", all[:3], map[string]string{"h1+h2+h3": Dismissed})
	dismiss("h1+h2+h3", "h3")
	check("narrowed", all[:3], map[string]string{"h1+h2": Certain})
	check("a copy joined", all, map[string]string{"h1+h2+h3+h4": Dismissed})
	dismiss("h1+h2+h3+h4", "h3", "h4")
	check("two dismissed", all, map[string]string{"h1+h2": Certain, "h3+h4": Certain})
	dismiss("h1+h2+h3+h4")
	check("dismissed whole again", all, map[string]string{"h1+h2+h3+h4": Dismissed})
	for _, key := range []string{"h1+h2+h3", "h1+h2+h3+h4"} {
		if err := l.DeleteDecision(ctx, key); err != nil {
			t.Fatal(err)
		}
	}
	check("restored", all, map[string]string{"h1+h2+h3+h4": Conflicted})
}
