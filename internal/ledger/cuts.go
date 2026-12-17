package ledger

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
)

// primaryKeySQL is a scene's file_key: its live primary file's oshash, or
// scene:<id> where it has none, as signatures spell it.
const primaryKeySQL = `COALESCE((SELECT NULLIF(f.oshash, '') FROM file f
	WHERE f.scene_id = ? AND f.is_primary = 1 AND f.gone_run IS NULL), 'scene:' || ?)`

// MarkCut records that sceneID's primary file was found shorter than its
// canonical runtime.
func (l *Ledger) MarkCut(ctx context.Context, sceneID, detail string, runID int64) error {
	_, err := l.db.ExecContext(ctx, `INSERT INTO cut_suspect(file_key, scene_id, detail, run_id)
		VALUES(`+primaryKeySQL+`, ?, ?, ?)
		ON CONFLICT(file_key) DO UPDATE SET scene_id = excluded.scene_id, detail = excluded.detail, run_id = excluded.run_id`,
		sceneID, sceneID, sceneID, detail, nullableRun(runID))
	if err != nil {
		return fmt.Errorf("ledger: marking scene %s a cut: %w", sceneID, err)
	}
	return nil
}

// ClearCut lifts the mark on sceneID's primary file.
func (l *Ledger) ClearCut(ctx context.Context, sceneID string) error {
	if _, err := l.db.ExecContext(ctx, `DELETE FROM cut_suspect WHERE file_key = `+primaryKeySQL, sceneID, sceneID); err != nil {
		return fmt.Errorf("ledger: clearing the cut mark on scene %s: %w", sceneID, err)
	}
	return nil
}

// CutScenes maps each of sceneIDs whose primary file is marked a cut to the
// mark's detail.
func (l *Ledger) CutScenes(ctx context.Context, sceneIDs []string) (map[string]string, error) {
	out := map[string]string{}
	for _, id := range sceneIDs {
		var detail string
		err := l.db.QueryRowContext(ctx, `SELECT detail FROM cut_suspect WHERE file_key = `+primaryKeySQL, id, id).Scan(&detail)
		if err == nil {
			out[id] = detail
		} else if !errors.Is(err, sql.ErrNoRows) {
			return nil, fmt.Errorf("ledger: reading the cut mark on scene %s: %w", id, err)
		}
	}
	return out, nil
}

func nullableRun(id int64) any {
	if id == 0 {
		return nil
	}
	return id
}

// seedCuts marks, on upgrade, every scene a live group's stored judgement
// already found shorter, and turns the hold older builds wrote only as a
// reason into the row later builds read.
func (l *Ledger) seedCuts(ctx context.Context) error {
	rows, err := l.db.QueryContext(ctx, `
		SELECT e.detail FROM candidate_evidence e
		JOIN candidate_group g ON g.signature = e.signature AND g.gone_run IS NULL
		WHERE e.generator = 'canonical_duration' AND e.detail LIKE '%(shorter)'`)
	if err != nil {
		return fmt.Errorf("ledger: reading stored judgements: %w", err)
	}
	var ids []string
	for rows.Next() {
		var d string
		if err := rows.Scan(&d); err != nil {
			_ = rows.Close()
			return err
		}
		if id, _, ok := strings.Cut(d, ":"); ok {
			ids = append(ids, id)
		}
	}
	_ = rows.Close()
	for _, id := range ids {
		if err := l.MarkCut(ctx, id, "found shorter before this ledger was upgraded", 0); err != nil {
			return err
		}
	}
	_, err = l.db.ExecContext(ctx, `
		INSERT INTO candidate_evidence(signature, generator, kind, detail)
		SELECT g.signature, 'canonical_duration', 'canonical_hold', 'held for review, was ' || g.verdict
		FROM candidate_group g
		WHERE g.gone_run IS NULL
		  AND (g.reason LIKE 'canonical runtime no longer on file%' OR g.reason LIKE 'a canonical runtime is waiting%')
		  AND NOT EXISTS (SELECT 1 FROM candidate_evidence e WHERE e.signature = g.signature AND e.kind = 'canonical_hold')`)
	if err != nil {
		return fmt.Errorf("ledger: carrying older holds forward: %w", err)
	}
	return nil
}
