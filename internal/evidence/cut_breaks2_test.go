package evidence

import (
	"context"
	"testing"
	"time"

	"github.com/Anastylosis/Custodian/internal/ledger"
	stash "github.com/Anastylosis/stash-go"
)

// A: one scene has a canonical, the other none: the group is canonMissing,
// stays certain on duration tolerance, and the cut is never marked.
func TestACutIsMarkedWhenItsGroupLacksRuntimes(t *testing.T) {
	ctx := context.Background()
	l := newTestLedger(t)
	sid := stash.StashID{Endpoint: "https://sb", ID: "uuid-1"}
	seedScenes(t, l, []stash.Scene{fixtureScene("1", 7200, 1_000_000, "h1", sid), fixtureScene("2", 7100, 4_000_000, "h2", sid)})
	putCanonical(t, l, "2", "fss", "", 7200)
	runScan(t, l)
	runRejudge(t, l)
	cuts, _ := l.CutScenes(ctx, []string{"1", "2"})
	gs, _ := l.Groups(ctx, ledger.GroupFilter{})
	for _, g := range gs {
		t.Logf("group %s %v %s", g.Verdict, g.SceneIDs, g.Reason)
	}
	if k := keptBy(t, l); k == "2" && len(cuts) == 0 {
		t.Fatalf("scene 2 is 100s short of its 7200s canonical, unmarked, and the keeper")
	}
}

// B: applied group; canon later fetches two answers for the keeper that
// disagree beyond trimmed: judgeGroup returns "sources disagree" with no
// judgements, so rejudge marks nothing and prune merges into the cut.
func TestAnAppliedKeeperIsMarkedWhenSourcesDisagree(t *testing.T) {
	ctx := context.Background()
	l := newTestLedger(t)
	sid := stash.StashID{Endpoint: "https://sb", ID: "uuid-1"}
	seedScenes(t, l, []stash.Scene{fixtureScene("1", 7200, 1_000_000, "h1", sid), fixtureScene("2", 7100, 4_000_000, "h2", sid)})
	runScan(t, l)
	if k := keptBy(t, l); k != "2" {
		t.Fatalf("setup: keeper %s", k)
	}
	mustExec(t, l, `UPDATE candidate_group SET verdict = 'quarantined', keeper = '2'`)
	for _, id := range []string{"1", "2"} {
		putCanonical(t, l, id, "stash-box", "https://sb", 7200)
		putCanonical(t, l, id, "fss", "", 6900)
	}
	runScan(t, l)
	runRejudge(t, l)
	cuts, _ := l.CutScenes(ctx, []string{"2"})
	if len(cuts) == 0 {
		t.Fatalf("keeper 2 is 100s short of stash-box's 7200s but unmarked; prune merges into it")
	}
}

// B2: applied group; the loser (now in quarantine) has no canonical, the
// keeper has one it falls short of: canonMissing, so nothing is marked.
func TestAnAppliedKeeperIsMarkedWhenItsLoserLacksARuntime(t *testing.T) {
	ctx := context.Background()
	l := newTestLedger(t)
	sid := stash.StashID{Endpoint: "https://sb", ID: "uuid-1"}
	seedScenes(t, l, []stash.Scene{fixtureScene("1", 7200, 1_000_000, "h1", sid), fixtureScene("2", 7100, 4_000_000, "h2", sid)})
	runScan(t, l)
	mustExec(t, l, `UPDATE candidate_group SET verdict = 'quarantined', keeper = '2'`)
	putCanonical(t, l, "2", "fss", "", 7200)
	runScan(t, l)
	runRejudge(t, l)
	cuts, _ := l.CutScenes(ctx, []string{"2"})
	if len(cuts) == 0 {
		t.Fatalf("keeper 2 is 100s short of its 7200s canonical but unmarked; prune merges into it")
	}
}

// C: a looser --trimmed never marks, though clearing insists on DefaultTrimmed.
func TestALooseTrimmedFlagStillMarks(t *testing.T) {
	ctx := context.Background()
	l := newTestLedger(t)
	sid := stash.StashID{Endpoint: "https://sb", ID: "uuid-1"}
	seedScenes(t, l, []stash.Scene{fixtureScene("1", 7200, 1_000_000, "h1", sid), fixtureScene("2", 6700, 4_000_000, "h2", sid)})
	for _, id := range []string{"1", "2"} {
		putCanonical(t, l, id, "stash-box", "https://sb", 7200)
	}
	if _, err := Rejudge(ctx, l, Trimmed{Percent: 0.10, Seconds: 600}); err != nil {
		t.Fatal(err)
	}
	if _, err := Run(ctx, l, []Generator{StashIDGenerator{}}, Policy{Tolerance: Tolerance{Percent: 0.10, Seconds: 600}, Trimmed: Trimmed{Percent: 0.10, Seconds: 600}}); err != nil {
		t.Fatal(err)
	}
	cuts, _ := l.CutScenes(ctx, []string{"2"})
	if k := keptBy(t, l); k == "2" && len(cuts) == 0 {
		t.Fatalf("scene 2 is 500s short of 7200s (beyond DefaultTrimmed), unmarked and kept")
	}
}

// D: complete recorded on a file with no oshash keys on scene:<id>, so a
// later replacement file (also without oshash) is never marked.
func TestCompleteNeedsAFileHash(t *testing.T) {
	ctx := context.Background()
	l := newTestLedger(t)
	sid := stash.StashID{Endpoint: "https://sb", ID: "uuid-1"}
	seedScenes(t, l, []stash.Scene{fixtureScene("1", 7200, 1_000_000, "h1", sid), fixtureScene("2", 7190, 4_000_000, "", sid)})
	for _, id := range []string{"1", "2"} {
		putCanonical(t, l, id, "stash-box", "https://sb", 7200)
	}
	runScan(t, l)
	// Refused: without an oshash the word would cover the next file too.
	if err := l.MarkComplete(ctx, "2", "checked", time.Now().UTC().Format(time.RFC3339)); err == nil {
		t.Fatal("groups complete accepted a file with no oshash")
	}
	s2 := fixtureScene("2", 6000, 4_000_000, "", sid)
	s2.Files[0].ID = "f2b"
	seedScenes(t, l, []stash.Scene{fixtureScene("1", 7200, 1_000_000, "h1", sid), s2})
	runScan(t, l)
	runRejudge(t, l)
	cuts, _ := l.CutScenes(ctx, []string{"2"})
	if len(cuts) == 0 {
		t.Fatalf("scene 2's new 6000s file vs 7200s is unmarked because of a complete decision on the old file; kept=%s", keptBy(t, l))
	}
}

// E: a stricter answer from another source overwrites the mark's source; that
// source later revises, the first withdraws, and the mark clears on the
// lenient word alone (C2 by a hop).
func TestEachAnswerClearsOnlyItsOwnMark(t *testing.T) {
	ctx := context.Background()
	l := newTestLedger(t)
	sid := stash.StashID{Endpoint: "https://sb", ID: "uuid-1"}
	seedScenes(t, l, []stash.Scene{fixtureScene("1", 3500, 1_000_000, "h1", sid), fixtureScene("2", 3400, 4_000_000, "h2", sid)})
	step := func(name string) {
		runScan(t, l)
		runRejudge(t, l)
		m, ok, _ := l.CutMarkOf(ctx, "2")
		m1, ok1, _ := l.CutMarkOf(ctx, "1")
		gs, _ := l.Groups(ctx, ledger.GroupFilter{})
		t.Logf("%s: mark2=%v %+v mark1=%v %+v verdict=%s kept=%s", name, ok, m, ok1, m1, gs[0].Verdict, keptBy(t, l))
	}
	for _, id := range []string{"1", "2"} {
		putCanonical(t, l, id, "stash-box", "https://sb", 3500)
	}
	step("stash 3500")
	for _, id := range []string{"1", "2"} {
		putCanonical(t, l, id, "fss", "", 3580)
	}
	step("fss 3580")
	for _, id := range []string{"1", "2"} {
		putCanonical(t, l, id, "fss", "", 3420)
	}
	step("fss revised 3420")
	for _, id := range []string{"1", "2"} {
		putCanonical(t, l, id, "stash-box", "https://sb", 0)
	}
	step("stash withdrawn")
	if k := keptBy(t, l); k == "2" {
		t.Fatalf("scene 2, 100s short of stash-box's 3500s, is kept after stash-box withdrew")
	}
}
