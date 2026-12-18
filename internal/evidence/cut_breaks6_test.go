package evidence

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/Anastylosis/Custodian/internal/ledger"
	stash "github.com/Anastylosis/stash-go"
)

// Both copies unprobed, runtime on file: what does scan/plan do?
func TestNothingProbedIsNotKept(t *testing.T) {
	l := newTestLedger(t)
	sid := stash.StashID{Endpoint: "https://sb", ID: "uuid-1"}
	seedScenes(t, l, []stash.Scene{fixtureScene("1", 0, 3_000_000_000, "h1", sid), fixtureScene("2", 0, 1_000_000_000, "h2", sid)})
	putCanonical(t, l, "1", "stash-box", "https://sb", 6000)
	putCanonical(t, l, "2", "stash-box", "https://sb", 6000)
	runScan(t, l)
	gs, _ := l.Groups(context.Background(), ledger.GroupFilter{})
	for _, g := range gs {
		t.Logf("after scan: %s %s (%s)", g.Signature, g.Verdict, g.Reason)
	}
	runRejudge(t, l)
	gs, _ = l.Groups(context.Background(), ledger.GroupFilter{})
	for _, g := range gs {
		t.Logf("after rejudge: %s %s", g.Signature, g.Verdict)
	}
	t.Logf("kept unconfirmed: %q", keptBy(t, l))
	confirm(t, l, currentSignature(t, l))
	runRejudge(t, l)
	gs, _ = l.Groups(context.Background(), ledger.GroupFilter{})
	for _, g := range gs {
		t.Logf("after confirm+rejudge: %s %s", g.Signature, g.Verdict)
	}
	if k := keptBy(t, l); k != "" {
		t.Errorf("kept %q though no copy was ever measured against the 6000 s runtime", k)
	}
}

func countMarks(t *testing.T, l *ledger.Ledger, scene string) int {
	var n int
	if err := l.DB().QueryRow(`SELECT COUNT(*) FROM cut_suspect WHERE scene_id = ?`, scene).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// complete / undo twice, on a carried-over mark.
func TestCompleteUndoCyclesKeepTheMark(t *testing.T) {
	ctx := context.Background()
	l := newTestLedger(t)
	sid := stash.StashID{Endpoint: "https://sb", ID: "uuid-1"}
	seedScenes(t, l, []stash.Scene{fixtureScene("1", 6000, 1_000_000, "h1", sid), fixtureScene("2", 5890, 4_000_000, "h2", sid)})
	runScan(t, l)
	mustExec(t, l, `INSERT INTO cut_suspect(file_key, scene_id, detail) VALUES('h2', '2', 'carried')`)
	for i := 0; i < 2; i++ {
		if err := l.MarkComplete(ctx, "2", "x", "2026-12-17T00:00:00Z"); err != nil {
			t.Fatal(err)
		}
		if n := countMarks(t, l, "2"); n != 0 {
			t.Fatalf("round %d: complete left %d", i, n)
		}
		if err := l.UnmarkComplete(ctx, "2"); err != nil {
			t.Fatal(err)
		}
		if n := countMarks(t, l, "2"); n != 1 {
			t.Fatalf("round %d: undo restored %d marks, want 1", i, n)
		}
	}
	// undo without a prior complete, and complete twice in a row
	if err := l.UnmarkComplete(ctx, "2"); err != nil {
		t.Fatal(err)
	}
	_ = l.MarkComplete(ctx, "2", "x", "t")
	_ = l.MarkComplete(ctx, "2", "x", "t")
	_ = l.UnmarkComplete(ctx, "2")
	if n := countMarks(t, l, "2"); n != 1 {
		t.Fatalf("complete twice then undo: %d marks", n)
	}
}

// 336b16f shape (file_key sole PK) and 4-col shape with two answers on one file.
func TestRebuildKeepsEveryShapesMarks(t *testing.T) {
	for name, ddl := range map[string][]string{
		"336b16f": {`CREATE TABLE cut_suspect (file_key TEXT PRIMARY KEY, scene_id TEXT NOT NULL, detail TEXT NOT NULL DEFAULT '', run_id INTEGER)`,
			`INSERT INTO cut_suspect(file_key, scene_id, detail) VALUES('h2', '2', 'old')`},
		"4col": {`CREATE TABLE cut_suspect (file_key TEXT NOT NULL, scene_id TEXT NOT NULL, source TEXT NOT NULL DEFAULT '',
		origin TEXT NOT NULL DEFAULT '', canon REAL NOT NULL DEFAULT 0, detail TEXT NOT NULL DEFAULT '', run_id INTEGER,
		PRIMARY KEY (file_key, scene_id, source, origin))`,
			`INSERT INTO cut_suspect(file_key, scene_id, source, origin) VALUES('h2', '2', 'fss', 'cat'), ('h2', '2', 'stash-box', 'sb'), ('scene:3', '3', 'fss', 'cat')`},
	} {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "l.sqlite")
			l, err := ledger.Open(path)
			if err != nil {
				t.Fatal(err)
			}
			sid := stash.StashID{Endpoint: "https://sb", ID: "uuid-1"}
			seedScenes(t, l, []stash.Scene{fixtureScene("1", 6000, 1_000_000, "h1", sid), fixtureScene("2", 5890, 4_000_000, "h2", sid), fixtureScene("3", 5890, 4_000_000, "", sid)})
			runScan(t, l)
			mustExec(t, l, `DROP TABLE cut_suspect`)
			for _, q := range ddl {
				mustExec(t, l, q)
			}
			_ = l.Close()
			for i := 0; i < 2; i++ {
				l, err = ledger.Open(path)
				if err != nil {
					t.Fatalf("open %d: %v", i, err)
				}
				if err := MarkScenes(context.Background(), l, 0); err != nil {
					t.Fatalf("open %d: MarkScenes: %v", i, err)
				}
				c, _ := l.CutScenes(context.Background(), []string{"2", "3"})
				if _, ok := c["2"]; !ok {
					t.Errorf("open %d: scene 2 lost its mark", i)
				}
				if name == "4col" {
					if _, ok := c["3"]; !ok {
						t.Errorf("open %d: scene 3 lost its mark", i)
					}
				}
				_ = l.Close()
			}
		})
	}
}
