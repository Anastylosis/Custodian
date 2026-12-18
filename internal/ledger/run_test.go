package ledger

import (
	"context"
	"testing"
)

// finishSync begins and finishes one sync run and returns its id.
func finishSync(t *testing.T, l *Ledger, kind string, summary RunSummary) int64 {
	t.Helper()
	ctx := context.Background()
	runID, err := l.BeginRun(ctx, kind, "")
	if err != nil {
		t.Fatalf("BeginRun: %v", err)
	}
	if err := l.FinishRun(ctx, runID, summary); err != nil {
		t.Fatalf("FinishRun: %v", err)
	}
	return runID
}

// A run's mark is only ever written by a run that says it completed: a
// failed one must read back as incomplete, whatever mark it was handed.
func TestFinishRunRecordsTheHighWaterMarkOnlyWhenComplete(t *testing.T) {
	ctx := context.Background()

	tests := []struct {
		name         string
		summary      RunSummary
		wantComplete bool
		wantMark     string
	}{
		{"complete with a mark", RunSummary{Complete: true, HighWater: "2024-06-15T10:00:00Z"}, true, "2024-06-15T10:00:00Z"},
		{"complete, empty library", RunSummary{Complete: true}, true, ""},
		{"failed, mark ignored", RunSummary{HighWater: "2024-06-15T10:00:00Z", Notes: "boom"}, false, ""},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			l := newTestLedger(t)
			finishSync(t, l, "incremental", tc.summary)

			r, err := l.LastRun(ctx)
			if err != nil {
				t.Fatalf("LastRun: %v", err)
			}
			if r.Complete != tc.wantComplete || r.HighWater != tc.wantMark {
				t.Errorf("Complete, HighWater = %v, %q, want %v, %q", r.Complete, r.HighWater, tc.wantComplete, tc.wantMark)
			}
		})
	}
}

func TestLastCompleteSyncSkipsFailedInterruptedAndOtherRuns(t *testing.T) {
	ctx := context.Background()
	l := newTestLedger(t)

	if r, err := l.LastCompleteSync(ctx); err != nil || r != nil {
		t.Fatalf("LastCompleteSync on an empty ledger = %v, %v, want nil, nil", r, err)
	}

	good := finishSync(t, l, "full", RunSummary{Complete: true, HighWater: "2024-06-15T10:00:00Z"})
	// A failed sync, an interrupted one, and a scan that (wrongly) claims a
	// mark: none of them may move the mark.
	finishSync(t, l, "incremental", RunSummary{HighWater: "2024-09-01T00:00:00Z", Notes: "boom"})
	if _, err := l.BeginRun(ctx, "incremental", "2024-06-15T09:59:00Z"); err != nil {
		t.Fatalf("BeginRun (interrupted): %v", err)
	}
	finishSync(t, l, "scan", RunSummary{Complete: true, HighWater: "2024-12-01T00:00:00Z"})

	r, err := l.LastCompleteSync(ctx)
	if err != nil {
		t.Fatalf("LastCompleteSync: %v", err)
	}
	if r == nil || r.ID != good || r.HighWater != "2024-06-15T10:00:00Z" {
		t.Errorf("LastCompleteSync = %+v, want run %d with its own mark", r, good)
	}
}

func TestLastCompleteSyncOnAClosedLedger(t *testing.T) {
	l := newTestLedger(t)
	if err := l.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if _, err := l.LastCompleteSync(context.Background()); err == nil {
		t.Error("LastCompleteSync on a closed ledger should fail")
	}
}

// A ledger from before the mark was stored on the run: opening it must add
// the column, and must not invent a mark. A legacy sync that finished
// cleanly reads back as complete with no mark (so the next sync is full and
// is not reported as following a failure); one that failed or never
// finished stays incomplete.
func TestOpenMigratesRunToHighWater(t *testing.T) {
	ctx := context.Background()
	l := newTestLedger(t)
	if _, err := l.DB().ExecContext(ctx, `DROP TABLE run`); err != nil {
		t.Fatalf("dropping run: %v", err)
	}
	if _, err := l.DB().ExecContext(ctx, `
		CREATE TABLE run (
		  id INTEGER PRIMARY KEY AUTOINCREMENT, started_at TEXT NOT NULL, finished_at TEXT,
		  kind TEXT NOT NULL, since TEXT, scenes_seen INTEGER NOT NULL DEFAULT 0,
		  files_seen INTEGER NOT NULL DEFAULT 0, scenes_gone INTEGER NOT NULL DEFAULT 0,
		  stash_version TEXT NOT NULL DEFAULT '', notes TEXT NOT NULL DEFAULT '')`); err != nil {
		t.Fatalf("creating the old run table: %v", err)
	}
	if _, err := l.DB().ExecContext(ctx, `
		INSERT INTO run(id, started_at, finished_at, kind, notes) VALUES
		  (1, '2024-01-01T00:00:00Z', '2024-01-01T00:01:00Z', 'full', 'tombstoned 0 scenes, 0 files'),
		  (2, '2024-01-02T00:00:00Z', '2024-01-02T00:00:01Z', 'incremental', ''),
		  (3, '2024-01-03T00:00:00Z', '2024-01-03T00:00:01Z', 'incremental', 'mirror: fetching scenes (page 2): boom'),
		  (4, '2024-01-04T00:00:00Z', NULL, 'incremental', ''),
		  (5, '2024-01-05T00:00:00Z', '2024-01-05T00:00:01Z', 'scan', '')`); err != nil {
		t.Fatalf("seeding old runs: %v", err)
	}
	if _, err := l.DB().ExecContext(ctx, `DELETE FROM schema_version`); err != nil {
		t.Fatalf("clearing schema_version: %v", err)
	}
	if _, err := l.DB().ExecContext(ctx, `INSERT INTO schema_version(version) VALUES(6)`); err != nil {
		t.Fatalf("stamping the old schema_version: %v", err)
	}

	if err := l.applySchema(ctx); err != nil {
		t.Fatalf("applySchema on an old ledger: %v", err)
	}

	want := map[int64]bool{1: true, 2: true, 3: false, 4: false, 5: false}
	for id, complete := range want {
		var mark *string
		if err := l.DB().QueryRowContext(ctx, `SELECT high_water FROM run WHERE id = ?`, id).Scan(&mark); err != nil {
			t.Fatalf("reading run %d: %v", id, err)
		}
		if (mark != nil) != complete {
			t.Errorf("run %d complete = %v, want %v", id, mark != nil, complete)
		}
		if mark != nil && *mark != "" {
			t.Errorf("run %d high_water = %q, want empty: a legacy run never recorded one", id, *mark)
		}
	}

	r, err := l.LastCompleteSync(ctx)
	if err != nil {
		t.Fatalf("LastCompleteSync after migration: %v", err)
	}
	if r == nil || r.ID != 2 || r.HighWater != "" {
		t.Errorf("LastCompleteSync = %+v, want run 2 with no mark", r)
	}

	// The backfill is a one-off: a run that fails after the migration must
	// not be promoted by the next Open.
	if _, err := l.DB().ExecContext(ctx,
		`INSERT INTO run(id, started_at, finished_at, kind, notes) VALUES(6, '2024-01-06T00:00:00Z', '2024-01-06T00:00:01Z', 'incremental', '')`); err != nil {
		t.Fatalf("seeding a later run: %v", err)
	}
	if err := l.applySchema(ctx); err != nil {
		t.Fatalf("applySchema again: %v", err)
	}
	var mark *string
	if err := l.DB().QueryRowContext(ctx, `SELECT high_water FROM run WHERE id = 6`).Scan(&mark); err != nil {
		t.Fatalf("reading run 6: %v", err)
	}
	if mark != nil {
		t.Errorf("run 6 high_water = %q, want NULL: the backfill must run once", *mark)
	}
}

// A run table the migration cannot alter or backfill must fail Open loudly
// rather than leave a ledger whose mark silently never advances.
func TestMigrateRunHighWaterReportsItsFailures(t *testing.T) {
	tests := []struct {
		name    string
		replace string
	}{
		{"column cannot be added", `CREATE VIEW run AS SELECT 1 AS id`},
		{"backfill cannot run", `CREATE TABLE run (id INTEGER PRIMARY KEY, high_water TEXT)`},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			l := newTestLedger(t)
			if _, err := l.DB().ExecContext(ctx, `DROP TABLE run`); err != nil {
				t.Fatalf("dropping run: %v", err)
			}
			if _, err := l.DB().ExecContext(ctx, tc.replace); err != nil {
				t.Fatalf("replacing run: %v", err)
			}
			if _, err := l.DB().ExecContext(ctx, `DELETE FROM schema_version`); err != nil {
				t.Fatalf("clearing schema_version: %v", err)
			}
			if err := l.applySchema(ctx); err == nil {
				t.Error("applySchema should fail")
			}
		})
	}
}
