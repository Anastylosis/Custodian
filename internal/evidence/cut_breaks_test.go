package evidence

import (
	"context"
	"testing"

	"github.com/Anastylosis/Custodian/internal/ledger"
	stash "github.com/Anastylosis/stash-go"
)

// Byte-identical files in two scenes: one scene's judgement cannot lift the
// other's mark.
func TestACutMarkBelongsToItsSceneNotItsBytes(t *testing.T) {
	ctx := context.Background()
	l := newTestLedger(t)
	a := stash.StashID{Endpoint: "https://sb", ID: "uuid-A"}
	b := stash.StashID{Endpoint: "https://sb", ID: "uuid-B"}
	seedScenes(t, l, []stash.Scene{
		fixtureScene("1", 6000, 1_000_000, "h1", a),
		fixtureScene("2", 5895, 4_000_000, "hc", a),
		fixtureScene("4", 5895, 4_000_000, "hc", b),
		fixtureScene("5", 5900, 3_000_000, "h5", b),
	})
	for _, id := range []string{"1", "2"} {
		putCanonical(t, l, id, "stash-box", "https://sb", 6000)
	}
	for _, id := range []string{"4", "5"} {
		putCanonical(t, l, id, "stash-box", "https://sb", 5895)
	}
	runScan(t, l)
	cuts, _ := l.CutScenes(ctx, []string{"2"})
	t.Logf("after scan 1: cuts=%v", cuts)
	seedScenes(t, l, []stash.Scene{fixtureScene("3", 5990, 2_000_000, "h3", a)})
	runScan(t, l)
	cuts, _ = l.CutScenes(ctx, []string{"2"})
	t.Logf("after scan 2: cuts=%v", cuts)
	gs, _ := l.Groups(ctx, ledger.GroupFilter{})
	for _, g := range gs {
		t.Logf("group %s %v %s", g.Verdict, g.SceneIDs, g.Reason)
	}
	if k := keptBy(t, l); k == "2" {
		t.Fatalf("the cut (scene 2) is the keeper")
	}
}

// The stricter answer losing its runtime does not let a lenient one clear the mark.
func TestALenientAnswerDoesNotClearAMark(t *testing.T) {
	ctx := context.Background()
	l := newTestLedger(t)
	sid := stash.StashID{Endpoint: "https://sb", ID: "uuid-1"}
	seedScenes(t, l, []stash.Scene{fixtureScene("1", 6000, 1_000_000, "h1", sid), fixtureScene("2", 5895, 4_000_000, "h2", sid)})
	for _, id := range []string{"1", "2"} {
		putCanonical(t, l, id, "stash-box", "https://sb", 6000)
		putCanonical(t, l, id, "fss", "", 5960)
	}
	runScan(t, l)
	cuts, _ := l.CutScenes(ctx, []string{"2"})
	t.Logf("after scan: cuts=%v kept=%s", cuts, keptBy(t, l))
	for _, id := range []string{"1", "2"} {
		putCanonical(t, l, id, "stash-box", "https://sb", 0)
	}
	runRejudge(t, l)
	cuts, _ = l.CutScenes(ctx, []string{"2"})
	t.Logf("after rejudge: cuts=%v", cuts)
	if k := keptBy(t, l); k == "2" {
		t.Fatalf("the cut (scene 2) is the keeper")
	}
}

// After apply, nothing judges the quarantined group again, so a keeper
// later shown short is never marked and prune's refusal never fires.
func TestRejudgeMarksAKeeperShownShortAfterApply(t *testing.T) {
	ctx := context.Background()
	l := newTestLedger(t)
	sid := stash.StashID{Endpoint: "https://sb", ID: "uuid-1"}
	seedScenes(t, l, []stash.Scene{fixtureScene("1", 6000, 1_000_000, "h1", sid), fixtureScene("2", 5895, 4_000_000, "h2", sid)})
	runScan(t, l)
	k := keptBy(t, l)
	t.Logf("planned keeper without canonicals: %s", k)
	mustExec(t, l, `UPDATE candidate_group SET verdict = 'quarantined', keeper = '2'`)
	for _, id := range []string{"1", "2"} {
		putCanonical(t, l, id, "stash-box", "https://sb", 6000)
	}
	runScan(t, l)
	runRejudge(t, l)
	cuts, _ := l.CutScenes(ctx, []string{"2"})
	if len(cuts) == 0 {
		t.Fatalf("keeper 2 is 105s short of 6000s but unmarked after scan+rejudge; prune would merge into it")
	}
}

// Upgrading a ledger on which a new copy already replaced the partial group:
// seedCuts reads live groups only, so the cut goes unmarked.
func TestUpgradeSeedsCutsFromGoneGroups(t *testing.T) {
	ctx := context.Background()
	path := t.TempDir() + "/l.sqlite"
	l, err := ledger.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	sid := stash.StashID{Endpoint: "https://sb", ID: "uuid-1"}
	seedScenes(t, l, []stash.Scene{fixtureScene("1", 6000, 1_000_000, "h1", sid), fixtureScene("2", 5895, 4_000_000, "h2", sid)})
	for _, id := range []string{"1", "2"} {
		putCanonical(t, l, id, "stash-box", "https://sb", 6000)
	}
	runScan(t, l)
	seedScenes(t, l, []stash.Scene{fixtureScene("3", 5990, 2_000_000, "h3", sid)})
	runScan(t, l)
	mustExec(t, l, `DELETE FROM cut_suspect`)
	mustExec(t, l, `DELETE FROM schema_version`)
	mustExec(t, l, `INSERT INTO schema_version(version) VALUES(9)`)
	var n int
	_ = l.DB().QueryRow(`SELECT COUNT(*) FROM candidate_evidence WHERE detail LIKE '%(shorter)'`).Scan(&n)
	t.Logf("stored shorter rows (any group): %d", n)
	_ = l.Close()
	l, err = ledger.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = l.Close() }()
	cuts, _ := l.CutScenes(ctx, []string{"2"})
	if len(cuts) == 0 {
		t.Fatalf("upgrade seeded no mark; kept=%s", keptBy(t, l))
	}
}
