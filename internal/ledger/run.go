package ledger

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"time"
)

// Run is one sync's history and audit record.
type Run struct {
	ID           int64
	StartedAt    string
	FinishedAt   string
	Kind         string // "full" | "incremental"
	Since        string
	ScenesSeen   int
	FilesSeen    int
	ScenesGone   int
	StashVersion string
	Notes        string
	// Complete is true for a sync that finished without error, and only
	// then is HighWater meaningful: the newest scene.updated_at the run (or
	// a complete sync before it) observed, in Stash's notation and Stash's
	// clock. Empty when the library had nothing to observe.
	Complete  bool
	HighWater string
}

// RunSummary is what FinishRun records once a sync completes.
type RunSummary struct {
	ScenesSeen   int
	FilesSeen    int
	ScenesGone   int
	StashVersion string
	Notes        string
	// Complete says the sync saw everything it asked for. HighWater is
	// stored only when it is set: a failed or partial sync must never move
	// the mark the next incremental sync starts from, because the scenes it
	// did not reach may be older than the newest one it did.
	Complete  bool
	HighWater string
}

// BeginRun records the start of a sync and returns its run id.
func (l *Ledger) BeginRun(ctx context.Context, kind, since string) (int64, error) {
	res, err := l.db.ExecContext(ctx,
		`INSERT INTO run(started_at, kind, since) VALUES(?, ?, ?)`,
		time.Now().UTC().Format(time.RFC3339), kind, nullIfEmpty(since))
	if err != nil {
		return 0, fmt.Errorf("ledger: beginning run: %w", err)
	}
	id, err := res.LastInsertId()
	if err != nil {
		return 0, fmt.Errorf("ledger: reading new run id: %w", err)
	}
	return id, nil
}

// FinishRun records a sync's outcome against its run id.
func (l *Ledger) FinishRun(ctx context.Context, runID int64, summary RunSummary) error {
	// NULL, not '', is what marks a run incomplete: a complete sync of an
	// empty library has an empty mark and is still a complete sync.
	var highWater any
	if summary.Complete {
		highWater = summary.HighWater
	}
	_, err := l.db.ExecContext(ctx,
		`UPDATE run SET finished_at = ?, scenes_seen = ?, files_seen = ?,
		   scenes_gone = ?, stash_version = ?, notes = ?, high_water = ?
		 WHERE id = ?`,
		time.Now().UTC().Format(time.RFC3339), summary.ScenesSeen, summary.FilesSeen,
		summary.ScenesGone, summary.StashVersion, summary.Notes, highWater, runID)
	if err != nil {
		return fmt.Errorf("ledger: finishing run %d: %w", runID, err)
	}
	return nil
}

// LastRun returns the most recently started run of any kind, or nil if
// none has run yet.
func (l *Ledger) LastRun(ctx context.Context) (*Run, error) {
	row := l.db.QueryRowContext(ctx,
		`SELECT `+runColumns+` FROM run ORDER BY id DESC LIMIT 1`)
	return scanRun(row, "reading last run")
}

// LastRunOfKind returns the most recently started run whose kind is one of
// kinds — e.g. LastRunOfKind(ctx, "full", "incremental") for the last sync,
// as opposed to LastRun, which would also match a "scan" run. Nil if none
// has run yet.
func (l *Ledger) LastRunOfKind(ctx context.Context, kinds ...string) (*Run, error) {
	if len(kinds) == 0 {
		return nil, nil
	}
	placeholders := make([]string, len(kinds))
	args := make([]any, len(kinds))
	for i, k := range kinds {
		placeholders[i] = "?"
		args[i] = k
	}
	row := l.db.QueryRowContext(ctx, fmt.Sprintf(
		`SELECT `+runColumns+` FROM run WHERE kind IN (%s) ORDER BY id DESC LIMIT 1`,
		strings.Join(placeholders, ",")),
		args...)
	return scanRun(row, "reading last run of kind")
}

// LastFinishedRunOfKind is LastRunOfKind over runs that finished whole: what
// `status` and `doctor` mean by the last sync or scan. A failed sync is
// finished too, but sets no high-water mark.
func (l *Ledger) LastFinishedRunOfKind(ctx context.Context, kinds ...string) (*Run, error) {
	if len(kinds) == 0 {
		return nil, nil
	}
	placeholders := make([]string, len(kinds))
	args := make([]any, len(kinds))
	for i, k := range kinds {
		placeholders[i] = "?"
		args[i] = k
	}
	row := l.db.QueryRowContext(ctx, fmt.Sprintf(
		`SELECT `+runColumns+` FROM run WHERE kind IN (%s) AND finished_at IS NOT NULL
		 AND (kind NOT IN ('full', 'incremental') OR high_water IS NOT NULL) ORDER BY id DESC LIMIT 1`,
		strings.Join(placeholders, ",")),
		args...)
	return scanRun(row, "reading last finished run of kind")
}

// LastCompleteSync returns the newest sync run that finished without error,
// or nil if none has. Its HighWater is where the next incremental sync
// starts from — never MAX(scene.updated_at): pages arrive sorted by path and
// each commits on its own, so a sync that died on a later page has already
// stored the library's newest timestamp while older scenes went unfetched,
// and a mark read off the scene rows would hide those for good.
func (l *Ledger) LastCompleteSync(ctx context.Context) (*Run, error) {
	row := l.db.QueryRowContext(ctx,
		`SELECT `+runColumns+` FROM run
		 WHERE kind IN ('full', 'incremental') AND high_water IS NOT NULL
		 ORDER BY id DESC LIMIT 1`)
	return scanRun(row, "reading last complete sync")
}

// runColumns is the column list scanRun expects, in its order.
// RunByID returns one run, or nil if there is none with that id.
func (l *Ledger) RunByID(ctx context.Context, id int64) (*Run, error) {
	return scanRun(l.db.QueryRowContext(ctx, `SELECT `+runColumns+` FROM run WHERE id = ?`, id), fmt.Sprintf("reading run %d", id))
}

const runColumns = `id, started_at, finished_at, kind, since, scenes_seen, files_seen,
		        scenes_gone, stash_version, notes, high_water`

func scanRun(row *sql.Row, errContext string) (*Run, error) {
	var r Run
	var finishedAt, since, highWater sql.NullString
	err := row.Scan(&r.ID, &r.StartedAt, &finishedAt, &r.Kind, &since, &r.ScenesSeen,
		&r.FilesSeen, &r.ScenesGone, &r.StashVersion, &r.Notes, &highWater)
	switch {
	case err == sql.ErrNoRows:
		return nil, nil
	case err != nil:
		return nil, fmt.Errorf("ledger: %s: %w", errContext, err)
	}
	r.FinishedAt = finishedAt.String
	r.Since = since.String
	r.Complete = highWater.Valid
	r.HighWater = highWater.String
	return &r, nil
}

func nullIfEmpty(s string) any {
	if s == "" {
		return nil
	}
	return s
}
