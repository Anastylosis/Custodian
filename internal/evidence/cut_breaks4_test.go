package evidence

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/Anastylosis/Custodian/internal/ledger"
	stash "github.com/Anastylosis/stash-go"
)

// R8-1: a v10 ledger from 336b16f holds a mark the current evidence no longer
// shows (its runtime has since been withdrawn); the v11 rebuild drops it, and
// the operator's confirm then keeps the cut.
func TestUpgradeKeepsMarksAnOlderBuildMade(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "custodian.ledger.sqlite")
	l, err := ledger.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	sid := stash.StashID{Endpoint: "https://sb", ID: "uuid-1"}
	seedScenes(t, l, []stash.Scene{fixtureScene("1", 6000, 1_000_000, "h1", sid), fixtureScene("2", 5895, 4_000_000, "h2", sid)})
	putCanonical(t, l, "1", "stash-box", "https://sb", 6000)
	putCanonical(t, l, "2", "stash-box", "https://sb", 6000)
	runScan(t, l)
	runRejudge(t, l)
	if c, _ := l.CutScenes(ctx, []string{"2"}); len(c) == 0 {
		t.Fatal("setup: 2 unmarked")
	}
	// canon asks again and the entry is gone: the rows are deleted.
	mustExec(t, l, `DELETE FROM canonical`)
	runRejudge(t, l)
	runScan(t, l)
	if c, _ := l.CutScenes(ctx, []string{"2"}); len(c) == 0 {
		t.Fatal("setup: mark lost before the upgrade")
	}
	var shorter int
	_ = l.DB().QueryRow(`SELECT COUNT(*) FROM candidate_evidence WHERE detail LIKE '%(shorter)'`).Scan(&shorter)
	t.Logf("(shorter) evidence rows left: %d", shorter)
	// The same mark, as 336b16f's table held it.
	mustExec(t, l, `DROP TABLE cut_suspect`)
	mustExec(t, l, `CREATE TABLE cut_suspect (file_key TEXT PRIMARY KEY, scene_id TEXT NOT NULL, detail TEXT NOT NULL DEFAULT '', run_id INTEGER)`)
	mustExec(t, l, `INSERT INTO cut_suspect(file_key, scene_id, detail) VALUES('h2', '2', '5895s vs 6000s canonical (stash-box)')`)
	mustExec(t, l, `DELETE FROM schema_version WHERE version >= 11`)
	mustExec(t, l, `INSERT INTO schema_version(version) VALUES(10)`)
	_ = l.Close()

	l, err = ledger.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = l.Close() }()
	if c, _ := l.CutScenes(ctx, []string{"2"}); len(c) == 0 {
		t.Logf("v11 rebuild dropped scene 2's mark")
	}
	sig := currentSignature(t, l)
	confirm(t, l, sig)
	if err := MarkScenes(ctx, l, 0); err != nil { // what plan runs first
		t.Fatal(err)
	}
	if k := keptBy(t, l); k == "2" {
		t.Fatalf("the cut 2 is kept after the v11 rebuild dropped its mark")
	}
}

// R8-1b: a v10 ledger already in the current shape, where a66935a's
// ClearCutFrom (origin IN (?, ”)) lifted a seeded mark on another endpoint's
// match: v11 does not re-seed, so the (shorter) row still on file in a gone
// group never marks scene 2 again.
func TestUpgradeReseedsAV10Ledger(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "custodian.ledger.sqlite")
	l, err := ledger.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	sb := stash.StashID{Endpoint: "https://sb", ID: "uuid-1"}
	fd := stash.StashID{Endpoint: "https://fansdb", ID: "fd-2"}
	seedScenes(t, l, []stash.Scene{fixtureScene("1", 7200, 1_000_000, "h1", sb), fixtureScene("2", 7100, 4_000_000, "h2", sb, fd)})
	runID, _ := l.BeginRun(ctx, "scan", "")
	if err := l.ReplaceGroups(ctx, runID, []ledger.Group{{Signature: "old", SceneIDs: []string{"2", "9"}, Verdict: ledger.VerdictPartial,
		Evidence: []ledger.Evidence{{Generator: "canonical_duration", Kind: "canonical_duration", Detail: "2: stash-box: 7100s actual vs 7200s canonical (shorter)"}}}}); err != nil {
		t.Fatal(err)
	}
	putCanonical(t, l, "2", "stash-box", "https://fansdb", 7100)
	runScan(t, l) // the old group goes; the stash_id group of 1 and 2 is live
	// What a66935a left: the seeded row lifted by FansDB's match.
	mustExec(t, l, `DELETE FROM cut_suspect`)
	mustExec(t, l, `DELETE FROM schema_version WHERE version >= 11`)
	mustExec(t, l, `INSERT INTO schema_version(version) VALUES(10)`)
	_ = l.Close()
	l, err = ledger.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = l.Close() }()
	if err := MarkScenes(ctx, l, 0); err != nil {
		t.Fatal(err)
	}
	cuts, _ := l.CutScenes(ctx, []string{"2"})
	if k := keptBy(t, l); k == "2" {
		t.Fatalf("v11 did not re-seed; the (shorter) row on file never marks 2 and it is kept (cuts=%v)", cuts)
	}
}

// Control, expected to pass: the same ledger stamped v9 is seeded.
func TestUpgradeSeedsAV9Ledger(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "custodian.ledger.sqlite")
	l, err := ledger.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	sb := stash.StashID{Endpoint: "https://sb", ID: "uuid-1"}
	fd := stash.StashID{Endpoint: "https://fansdb", ID: "fd-2"}
	seedScenes(t, l, []stash.Scene{fixtureScene("1", 7200, 1_000_000, "h1", sb), fixtureScene("2", 7100, 4_000_000, "h2", sb, fd)})
	runID, _ := l.BeginRun(ctx, "scan", "")
	if err := l.ReplaceGroups(ctx, runID, []ledger.Group{{Signature: "old", SceneIDs: []string{"2", "9"}, Verdict: ledger.VerdictPartial,
		Evidence: []ledger.Evidence{{Generator: "canonical_duration", Kind: "canonical_duration", Detail: "2: stash-box: 7100s actual vs 7200s canonical (shorter)"}}}}); err != nil {
		t.Fatal(err)
	}
	putCanonical(t, l, "2", "stash-box", "https://fansdb", 7100)
	runScan(t, l) // the old group goes; the stash_id group of 1 and 2 is live
	// What a66935a left: the seeded row lifted by FansDB's match.
	mustExec(t, l, `DELETE FROM cut_suspect`)
	mustExec(t, l, `DELETE FROM schema_version WHERE version >= 10`)
	mustExec(t, l, `INSERT INTO schema_version(version) VALUES(9)`)
	_ = l.Close()
	l, err = ledger.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = l.Close() }()
	if err := MarkScenes(ctx, l, 0); err != nil {
		t.Fatal(err)
	}
	cuts, _ := l.CutScenes(ctx, []string{"2"})
	if k := keptBy(t, l); k == "2" {
		t.Fatalf("v11 did not re-seed; the (shorter) row on file never marks 2 and it is kept (cuts=%v)", cuts)
	}
}

// R8-2: the group pass files scene 2's mark under scene 1's (fss, cat). Scene 2
// matches its own (fss, cat) row, so the per-scene pass deletes the mark every
// run and only the group pass restores it. Once scene 1's row is gone (canon
// finds no match) or stale (then confirm), nothing restores it and the copy
// 110 s short of 6000 s is kept. Without scene 2's own row the mark stays.
func r8Collision(t *testing.T, ownRow bool, change func(*ledger.Ledger)) string {
	t.Helper()
	ctx := context.Background()
	l := newTestLedger(t)
	sid := stash.StashID{Endpoint: "https://sb", ID: "uuid-1"}
	seedScenes(t, l, []stash.Scene{fixtureScene("1", 6000, 1_000_000, "h1", sid), fixtureScene("2", 5890, 4_000_000, "h2", sid)})
	putCanonical(t, l, "1", "fss", "cat", 6000)
	if ownRow {
		putCanonical(t, l, "2", "fss", "cat", 5890)
	}
	runScan(t, l)
	runRejudge(t, l)
	if c, _ := l.CutScenes(ctx, []string{"2"}); len(c) == 0 || keptBy(t, l) != "1" {
		t.Fatalf("setup: cuts=%v", c)
	}
	change(l)
	if err := MarkScenes(ctx, l, 0); err != nil { // plan's first step
		t.Fatal(err)
	}
	return keptBy(t, l)
}

func TestAGroupMarkOutlastsTheAccusingAnswer(t *testing.T) {
	if k := r8Collision(t, true, func(l *ledger.Ledger) {
		mustExec(t, l, `DELETE FROM canonical WHERE scene_id = '1'`)
		runRejudge(t, l)
	}); k == "2" {
		t.Fatal("scene 2 (5890 s) kept over scene 1 (6000 s): its mark was lifted by its own row, not the row that made it")
	}
}

func TestAGroupMarkOutlastsAStaleAccuserAndAConfirm(t *testing.T) {
	if k := r8Collision(t, true, func(l *ledger.Ledger) {
		mustExec(t, l, `UPDATE canonical SET lookup_key = 'x' WHERE scene_id = '1'`)
		runRejudge(t, l)
		confirm(t, l, currentSignature(t, l))
	}); k == "2" {
		t.Fatal("scene 2 (5890 s) kept after stale + confirm: its mark was lifted by its own row")
	}
}

// Control, expected to pass: with no row of its own, scene 2's mark stays.
func TestAGroupMarkStaysWithoutAnOwnAnswer(t *testing.T) {
	if k := r8Collision(t, false, func(l *ledger.Ledger) {
		mustExec(t, l, `DELETE FROM canonical WHERE scene_id = '1'`)
		runRejudge(t, l)
	}); k == "2" {
		t.Fatal("control failed")
	}
}
