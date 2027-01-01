package reclaim

import (
	"reflect"
	"strings"
	"testing"

	"github.com/Anastylosis/Custodian/internal/evidence"
	"github.com/Anastylosis/Custodian/internal/ledger"
	stash "github.com/Anastylosis/stash-go"
)

func TestLinkRules(t *testing.T) {
	const box, other = "https://box/graphql", "https://other/graphql"
	id := func(ep, v string) stash.StashID { return stash.StashID{Endpoint: ep, ID: v} }
	scene := func(ids ...stash.StashID) stash.Scene { return stash.Scene{StashIDs: ids} }
	rules := linkRules{length: 600, known: map[stash.StashID][]float64{
		id(box, "right"): {605}, id(box, "wrong"): {2200}, id(box, "most"): {2200, 598},
	}}
	for name, c := range map[string]struct {
		rules  linkRules
		keeper stash.Scene
		losers []stash.Scene
		want   []stash.StashID // nil: the keeper's links are not written
		drops  []StashIDDrop
	}{
		"a link of the right length": {rules, scene(), []stash.Scene{scene(id(box, "right"))}, []stash.StashID{id(box, "right")}, nil},
		"one nobody knows about":     {rules, scene(), []stash.Scene{scene(id(box, "new"))}, []stash.StashID{id(box, "new")}, nil},
		"most copies are this long":  {rules, scene(), []stash.Scene{scene(id(box, "most"))}, []stash.StashID{id(box, "most")}, nil},
		"a wrong link, twice": {rules, scene(id(other, "x")), []stash.Scene{scene(id(box, "wrong")), scene(id(box, "wrong"))}, nil,
			[]StashIDDrop{{Endpoint: box, Dropped: "wrong", Why: "the linked scene runs 2200s, the kept file 600s"}}},
		"a wrong link makes room for the next": {rules, scene(), []stash.Scene{scene(id(box, "wrong")), scene(id(box, "right"))}, []stash.StashID{id(box, "right")},
			[]StashIDDrop{{Endpoint: box, Dropped: "wrong", Why: "the linked scene runs 2200s, the kept file 600s"}}},
		"the keeper has it itself":   {rules, scene(id(box, "wrong")), []stash.Scene{scene(id(box, "wrong"))}, nil, nil},
		"length unknown, or vouched": {linkRules{known: rules.known}, scene(), []stash.Scene{scene(id(box, "wrong"))}, []stash.StashID{id(box, "wrong")}, nil},
		"two entries, nothing settled": {rules, scene(id(box, "right")), []stash.Scene{scene(id(box, "twin"))}, nil,
			[]StashIDDrop{{Endpoint: box, Kept: "right", Dropped: "twin"}}},
		"the loser's entry won": {linkRules{winners: map[string]string{box: "twin"}}, scene(id(other, "x"), id(box, "right")), []stash.Scene{scene(id(box, "twin"))},
			[]stash.StashID{id(other, "x"), id(box, "twin")}, []StashIDDrop{{Endpoint: box, Kept: "twin", Dropped: "right"}}},
		"the loser's entry won, beside another and a new link": {linkRules{winners: map[string]string{box: "twin"}}, scene(id(box, "right")),
			[]stash.Scene{scene(id(box, "third")), scene(id(box, "twin"), id(other, "x"))}, []stash.StashID{id(box, "twin"), id(other, "x")},
			[]StashIDDrop{{Endpoint: box, Kept: "twin", Dropped: "right"}, {Endpoint: box, Kept: "twin", Dropped: "third"}}},
		"the keeper's entry won": {linkRules{winners: map[string]string{box: "right"}}, scene(id(box, "right")), []stash.Scene{scene(id(box, "twin"))}, nil,
			[]StashIDDrop{{Endpoint: box, Kept: "right", Dropped: "twin"}}},
		"the winner has left the group": {linkRules{winners: map[string]string{box: "gone"}}, scene(id(box, "right")), []stash.Scene{scene(id(box, "twin"))}, nil,
			[]StashIDDrop{{Endpoint: box, Kept: "right", Dropped: "twin"}}},
	} {
		keeper, before := c.keeper, append([]stash.StashID(nil), c.keeper.StashIDs...)
		u, drops := c.rules.union(keeper, c.losers)
		if !reflect.DeepEqual(u.StashIDs, c.want) || !reflect.DeepEqual(drops, c.drops) {
			t.Errorf("%s:\n got %v %+v\nwant %v %+v", name, u.StashIDs, drops, c.want, c.drops)
		}
		if !reflect.DeepEqual(keeper.StashIDs, before) {
			t.Errorf("%s: the keeper as it was is changed: %v", name, keeper.StashIDs)
		}
	}
}

func TestStashIDDropsRendered(t *testing.T) {
	var b strings.Builder
	WriteStashIDDrops(&b, []StashIDDrop{
		{Signature: "aa+bb", Endpoint: "box", Kept: "k", Dropped: "d"}, {Signature: "cc+dd", Endpoint: "box", Dropped: "w", Why: "the reason"},
	}, false)
	for _, want := range []string{"would drop 1, where a group joined two entries", "keeps k, drops d\n", "would drop 1 that look wrong", "box w: the reason\n"} {
		if !strings.Contains(b.String(), want) {
			t.Errorf("no %q in:\n%s", want, b.String())
		}
	}
}

func TestSettledLinksReadsWhatRejudgeWrote(t *testing.T) {
	got := evidence.SettledLinks([]ledger.Evidence{
		{Kind: "duration_spread", Detail: "x y over z"},
		{Kind: "stash_id_resolved", Detail: "https://box/graphql w1 over l1, l2 — same titles; the earliest release"},
		{Kind: "stash_id_resolved", Detail: "nonsense"},
	})
	if !reflect.DeepEqual(got, map[string]string{"https://box/graphql": "w1"}) {
		t.Errorf("%v", got)
	}
}

// What a union writes, and undo takes back, when a loser's link is wrong on
// one stash-box and its entry the original on another.
func TestApplyAndUndoDecideLinks(t *testing.T) {
	const box, other = "https://sb", "https://other"
	keeper := scene("10", "/data/keep/best.mp4", 4<<30)
	keeper.StashIDs = []stash.StashID{{Endpoint: box, ID: "reissue"}}
	loser := scene("11", "/data/tmp/worse.mp4", 2<<30)
	loser.StashIDs = []stash.StashID{{Endpoint: box, ID: "original"}, {Endpoint: other, ID: "wrong"}}
	scenes := []stash.Scene{keeper, loser}
	f, c := newFakeStash(t, scenes...)
	l := newLedger(t)
	seedGroups(t, l, planned{sig1, "10", scenes})
	ctx := t.Context()
	files, err := l.PrimaryFiles(ctx, []string{"10"})
	if err != nil || files["10"].Duration <= 0 {
		t.Fatalf("%+v %v", files, err)
	}
	if err := l.PutEntry(ctx, ledger.Entry{SceneID: "11", Endpoint: other, EntryID: "wrong", Found: true, Duration: 4 * files["10"].Duration}); err != nil {
		t.Fatal(err)
	}
	if err := l.UpdateVerdict(ctx, sig1, ledger.VerdictCertain, "settled", []ledger.Evidence{
		{Generator: "canonical_duration", Kind: "stash_id_resolved", Detail: box + " original over reissue — one title; the earlier"},
	}); err != nil {
		t.Fatal(err)
	}
	groups, err := l.Groups(ctx, ledger.GroupFilter{})
	if err != nil || len(groups) != 1 {
		t.Fatalf("%+v %v", groups, err)
	}
	said, err := PlannedStashIDDrops(ctx, l, groups)
	if err != nil {
		t.Fatal(err)
	}

	rep, err := Apply(ctx, c, l, Options{Commit: true, BackupDir: t.TempDir()})
	if err != nil || !rep.Groups[0].Done {
		t.Fatalf("%v\n%s", err, rep.String())
	}
	if sc, _ := f.scene("10"); len(sc.StashIDs) != 1 || sc.StashIDs[0].ID != "original" {
		t.Errorf("the keeper has %v", sc.StashIDs)
	}
	did := rep.StashIDDrops()
	if len(did) != 2 || did[0].Dropped != "wrong" || did[0].Why == "" || did[1].Kept != "original" || did[1].Dropped != "reissue" || !reflect.DeepEqual(said, did) {
		t.Errorf("plan said %+v\napply did %+v", said, did)
	}

	if _, err := Undo(ctx, c, l, UndoOptions{Commit: true, Signature: sig1}); err != nil {
		t.Fatal(err)
	}
	if sc, _ := f.scene("10"); len(sc.StashIDs) != 1 || sc.StashIDs[0].ID != "reissue" {
		t.Errorf("after undo the keeper has %v", sc.StashIDs)
	}
}
