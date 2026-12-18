package ledger

import (
	"context"
	"path/filepath"
	"testing"

	stash "github.com/Anastylosis/stash-go"
)

// Upgrading to v10 marks every scene a stored judgement found shorter, and
// turns a hold an older build wrote only as a reason into the row now read.
func TestUpgradeSeedsCutsAndCarriesOldHolds(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "custodian.ledger.sqlite")
	l, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	runID, _ := l.BeginRun(ctx, "scan", "")
	if err := l.ReplaceGroups(ctx, runID, []Group{
		{Signature: "a+b", SceneIDs: []string{"1", "2"}, Verdict: VerdictPartial, Evidence: []Evidence{
			{Generator: "canonical_duration", Kind: "canonical_duration", Detail: "2: stash-box: 5895s actual vs 6000s canonical (shorter)"},
		}},
		{Signature: "c+d", SceneIDs: []string{"3", "4"}, Verdict: VerdictConflicted,
			Reason: "canonical runtime no longer on file for every scene — was partial; run `custodian scan`"},
	}); err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{`DELETE FROM schema_version WHERE version >= 10`, `DELETE FROM cut_suspect`} {
		if _, err := l.DB().Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	_ = l.Close()

	l, err = Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = l.Close() }()
	cuts, err := l.CutScenes(ctx, []string{"1", "2"})
	if err != nil || len(cuts) != 1 || cuts["2"] == "" {
		t.Errorf("cuts = %v, %v; want scene 2 marked", cuts, err)
	}
	held, err := l.HeldGroups(ctx)
	if err != nil || held["c+d"] == "" {
		t.Errorf("held = %v, %v; want the old hold carried as a row", held, err)
	}
}

// The operator's word that a file is complete lifts its mark and keeps
// judgements from marking that file again.
func TestMarkCompleteKeepsAFileUnmarked(t *testing.T) {
	ctx := context.Background()
	l := newTestLedger(t)
	runID, _ := l.BeginRun(ctx, "full", "")
	if err := l.UpsertScenes(ctx, runID, []stash.Scene{{ID: "7", Files: []stash.File{{ID: "f7", Path: "/d/x.mp4",
		Fingerprints: []stash.Fingerprint{{Type: "oshash", Value: "abc123"}}}}}}); err != nil {
		t.Fatal(err)
	}
	if err := l.MarkCut(ctx, "7", CutMark{Source: "stash-box", Canon: 6000, Detail: "short"}, 0); err != nil {
		t.Fatal(err)
	}
	if err := l.MarkComplete(ctx, "7", "extra footage in the entry", "2026-12-17T00:00:00Z"); err != nil {
		t.Fatal(err)
	}
	if err := l.MarkCut(ctx, "7", CutMark{Source: "stash-box", Canon: 6000, Detail: "short again"}, 0); err != nil {
		t.Fatal(err)
	}
	if cuts, err := l.CutScenes(ctx, []string{"7"}); err != nil || len(cuts) != 0 {
		t.Errorf("cuts = %v, %v; want none after the operator's word", cuts, err)
	}
}

// A ledger an earlier build stamped v10 with an older cut_suspect shape gets
// the current table, re-seeded, rather than failing on every mark.
func TestUpgradeRebuildsAnOlderCutTable(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "custodian.ledger.sqlite")
	l, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{
		`DROP TABLE cut_suspect`,
		`CREATE TABLE cut_suspect (file_key TEXT NOT NULL, scene_id TEXT NOT NULL, source TEXT NOT NULL DEFAULT '', canon REAL NOT NULL DEFAULT 0, detail TEXT NOT NULL DEFAULT '', run_id INTEGER, PRIMARY KEY (file_key, scene_id))`,
		`DELETE FROM schema_version WHERE version >= 11`,
		`INSERT INTO schema_version(version) VALUES(10)`,
	} {
		if _, err := l.DB().Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	_ = l.Close()
	l, err = Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = l.Close() }()
	if err := l.MarkCut(ctx, "1", CutMark{Source: "stash-box", Origin: "https://sb", Canon: 6000}, 0); err != nil {
		t.Errorf("MarkCut on the rebuilt table: %v", err)
	}
}

func TestStatsCountsCutMarksAndTheUnanswered(t *testing.T) {
	ctx := context.Background()
	l := newTestLedger(t)
	if err := l.MarkCut(ctx, "1", CutMark{Source: "stash-box", Origin: "https://sb", Canon: 6000}, 0); err != nil {
		t.Fatal(err)
	}
	st, err := l.Stats(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if st.CutMarks != 1 || st.CutMarksUnanswered != 1 {
		t.Errorf("CutMarks = %d, unanswered %d; want 1 and 1", st.CutMarks, st.CutMarksUnanswered)
	}
}

func TestUnmarkCompleteLetsAFileBeMarkedAgain(t *testing.T) {
	ctx := context.Background()
	l := newTestLedger(t)
	runID, _ := l.BeginRun(ctx, "full", "")
	if err := l.UpsertScenes(ctx, runID, []stash.Scene{{ID: "7", Files: []stash.File{{ID: "f7", Path: "/d/x.mp4",
		Fingerprints: []stash.Fingerprint{{Type: "oshash", Value: "abc123"}}}}}}); err != nil {
		t.Fatal(err)
	}
	if err := l.MarkComplete(ctx, "7", "oops", "2026-12-17T00:00:00Z"); err != nil {
		t.Fatal(err)
	}
	if err := l.UnmarkComplete(ctx, "7"); err != nil {
		t.Fatal(err)
	}
	if err := l.MarkCut(ctx, "7", CutMark{Source: "stash-box", Origin: "o", Accuser: "7", Canon: 6000}, 0); err != nil {
		t.Fatal(err)
	}
	if cuts, _ := l.CutScenes(ctx, []string{"7"}); len(cuts) != 1 {
		t.Errorf("cuts = %v; want the file marked again after the undo", cuts)
	}
}

// A stored judgement measured a file; a scene whose file has since changed
// length holds another one, so the upgrade does not mark it.
func TestUpgradeSkipsASeedWhoseFileChanged(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "custodian.ledger.sqlite")
	l, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	runID, _ := l.BeginRun(ctx, "full", "")
	if err := l.UpsertScenes(ctx, runID, []stash.Scene{{ID: "2", Files: []stash.File{{ID: "f2", Path: "/d/x.mp4", Duration: 6000,
		Fingerprints: []stash.Fingerprint{{Type: "oshash", Value: "new"}}}}}}); err != nil {
		t.Fatal(err)
	}
	if err := l.ReplaceGroups(ctx, runID, []Group{{Signature: "a+b", SceneIDs: []string{"1", "2"}, Verdict: VerdictPartial, Evidence: []Evidence{
		{Generator: "canonical_duration", Kind: "canonical_duration", Detail: "2: stash-box: 5895s actual vs 6000s canonical (shorter)"},
	}}}); err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{`DELETE FROM schema_version WHERE version >= 10`, `DELETE FROM cut_suspect`} {
		if _, err := l.DB().Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	_ = l.Close()
	if l, err = Open(path); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = l.Close() }()
	if cuts, _ := l.CutScenes(ctx, []string{"2"}); len(cuts) != 0 {
		t.Errorf("cuts = %v; want no seed on the replaced 6000s file", cuts)
	}
}
