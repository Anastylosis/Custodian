package evidence

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/Anastylosis/Custodian/internal/ledger"
	stash "github.com/Anastylosis/stash-go"
)

// groups complete then --undo: a mark no current answer re-creates (here a
// group mark whose accuser row has gone stale) is not restored.
func TestCompleteThenUndoRestoresTheMark(t *testing.T) {
	ctx := context.Background()
	if k := r8Collision(t, false, func(l *ledger.Ledger) {
		mustExec(t, l, `DELETE FROM canonical WHERE scene_id = '1'`)
		runRejudge(t, l)
		if err := MarkScenes(ctx, l, 0); err != nil {
			t.Fatal(err)
		}
		if c, _ := l.CutScenes(ctx, []string{"2"}); len(c) == 0 {
			t.Fatal("setup: mark should outlast the stale row")
		}
		if err := l.MarkComplete(ctx, "2", "oops", "2026-12-17T00:00:00Z"); err != nil {
			t.Fatal(err)
		}
		if err := l.UnmarkComplete(ctx, "2"); err != nil {
			t.Fatal(err)
		}
		runRejudge(t, l) // what the undo message says to run next
	}); k == "2" {
		t.Fatal("after complete + --undo scene 2 (5890 s of 6000 s) is kept: undo did not bring back the mark complete lifted")
	}
}

// A confirmed group whose copy Stash could not probe (duration 0) is never
// measured, and plan keeps it over the copy that matches the runtime.
func TestAnUnmeasuredCopyIsNotKept(t *testing.T) {
	l := newTestLedger(t)
	sid := stash.StashID{Endpoint: "https://sb", ID: "uuid-1"}
	a, b := fixtureScene("1", 6000, 3_000_000_000, "h1", sid), fixtureScene("2", 0, 3_100_000_000, "h2", sid)
	for _, sc := range []*stash.Scene{&a, &b} {
		sc.Files[0].Width, sc.Files[0].Height, sc.Files[0].BitRate, sc.Files[0].VideoCodec = 1920, 1080, 4_000_000, "h264"
	}
	b.Files[0].Width, b.Files[0].Height = 3840, 2160
	seedScenes(t, l, []stash.Scene{a, b})
	putCanonical(t, l, "1", "stash-box", "https://sb", 6000)
	putCanonical(t, l, "2", "stash-box", "https://sb", 6000)
	runScan(t, l)
	confirm(t, l, currentSignature(t, l))
	runRejudge(t, l)
	if err := MarkScenes(context.Background(), l, 0); err != nil {
		t.Fatal(err)
	}
	if k := keptBy(t, l); k == "2" {
		t.Fatal("scene 2, never measured (duration 0), kept over scene 1 matching 6000 s")
	}
}

// cfa829b and 7958a6a stamp v11 with a four-column cut_suspect (no accuser).
// HEAD's current < 11 gate never rebuilds it, and their marks are lost or
// every marking command fails.
func TestAV11LedgerFromAnEarlierBuildOpens(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "custodian.ledger.sqlite")
	l, err := ledger.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	sid := stash.StashID{Endpoint: "https://sb", ID: "uuid-1"}
	seedScenes(t, l, []stash.Scene{fixtureScene("1", 6000, 1_000_000, "h1", sid), fixtureScene("2", 5890, 4_000_000, "h2", sid)})
	putCanonical(t, l, "1", "fss", "cat", 6000)
	runScan(t, l)
	mustExec(t, l, `DROP TABLE cut_suspect`)
	mustExec(t, l, `CREATE TABLE cut_suspect (file_key TEXT NOT NULL, scene_id TEXT NOT NULL, source TEXT NOT NULL DEFAULT '',
		origin TEXT NOT NULL DEFAULT '', canon REAL NOT NULL DEFAULT 0, detail TEXT NOT NULL DEFAULT '', run_id INTEGER,
		PRIMARY KEY (file_key, scene_id, source, origin))`)
	mustExec(t, l, `INSERT INTO cut_suspect(file_key, scene_id, source, origin, canon, detail) VALUES('h2', '2', 'fss', 'cat', 6000, 'old')`)
	_ = l.Close()
	l, err = ledger.Open(path)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer func() { _ = l.Close() }()
	if err := MarkScenes(ctx, l, 0); err != nil {
		t.Fatalf("MarkScenes on a cfa829b v11 ledger: %v", err)
	}
}
