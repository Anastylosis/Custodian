package ledger

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"
)

// primaryKeySQL is a scene's file_key: its live primary file's oshash (the one
// PrimaryFiles reads where an old ledger holds two), or scene:<id>.
const primaryKeySQL = `COALESCE((SELECT NULLIF(f.oshash, '') FROM file f
	WHERE f.scene_id = ?1 AND f.is_primary = 1 AND f.gone_run IS NULL
	ORDER BY f.seen_run DESC, f.id DESC LIMIT 1), 'scene:' || ?1)`

// cutKeysSQL also matches a mark made before the file had an oshash.
const cutKeysSQL = `scene_id = ?1 AND file_key IN (` + primaryKeySQL + `, 'scene:' || ?1)`

// CutMark is the answer a scene's file was found shorter than.
type CutMark struct {
	Source, Origin, Detail string
	// Accuser is the scene whose answer it was; '' for a carried-over mark.
	Accuser string
	Canon   float64
}

// MarkCut records that sceneID's primary file fell short of the given answer.
// Each source and endpoint keeps its own row; the operator's word that the
// file is complete (MarkComplete) stops marking altogether.
func (l *Ledger) MarkCut(ctx context.Context, sceneID string, m CutMark, runID int64) error {
	if ok, err := l.markedComplete(ctx, sceneID); err != nil || ok {
		return err
	}
	_, err := l.db.ExecContext(ctx, `INSERT INTO cut_suspect(file_key, scene_id, source, origin, accuser, canon, detail, run_id)
		VALUES(`+primaryKeySQL+`, ?1, ?2, ?3, ?7, ?4, ?5, ?6)
		ON CONFLICT(file_key, scene_id, source, origin, accuser) DO UPDATE SET
		  canon = excluded.canon, detail = excluded.detail, run_id = excluded.run_id`,
		sceneID, m.Source, m.Origin, m.Canon, m.Detail, nullableRun(runID), m.Accuser)
	if err != nil {
		return fmt.Errorf("ledger: marking scene %s a cut: %w", sceneID, err)
	}
	return nil
}

// CutMarkOf returns the mark on sceneID's file, if any.
func (l *Ledger) CutMarkOf(ctx context.Context, sceneID string) (CutMark, bool, error) {
	var m CutMark
	err := l.db.QueryRowContext(ctx, `SELECT source, origin, canon, detail FROM cut_suspect WHERE `+cutKeysSQL+`
		ORDER BY canon DESC LIMIT 1`, sceneID).Scan(&m.Source, &m.Origin, &m.Canon, &m.Detail)
	if errors.Is(err, sql.ErrNoRows) {
		return CutMark{}, false, nil
	}
	if err != nil {
		return CutMark{}, false, fmt.Errorf("ledger: reading the cut mark on scene %s: %w", sceneID, err)
	}
	return m, true, nil
}

// ClearCutFrom lifts the row one answer — accuser's (source, origin) — put on
// sceneID's file.
func (l *Ledger) ClearCutFrom(ctx context.Context, sceneID, source, origin, accuser string) error {
	if accuser == "" {
		return nil
	}
	if _, err := l.db.ExecContext(ctx, `DELETE FROM cut_suspect WHERE `+cutKeysSQL+` AND source = ?2 AND origin = ?3 AND accuser = ?4`,
		sceneID, source, origin, accuser); err != nil {
		return fmt.Errorf("ledger: clearing the cut mark on scene %s: %w", sceneID, err)
	}
	return nil
}

// ClearCut lifts every mark on sceneID's file for that scene.
func (l *Ledger) ClearCut(ctx context.Context, sceneID string) error {
	if _, err := l.db.ExecContext(ctx, `DELETE FROM cut_suspect WHERE `+cutKeysSQL, sceneID); err != nil {
		return fmt.Errorf("ledger: clearing the cut mark on scene %s: %w", sceneID, err)
	}
	return nil
}

// CutScenes maps each of sceneIDs whose file is marked to the mark's detail.
func (l *Ledger) CutScenes(ctx context.Context, sceneIDs []string) (map[string]string, error) {
	out := map[string]string{}
	for _, id := range sceneIDs {
		m, ok, err := l.CutMarkOf(ctx, id)
		if err != nil {
			return nil, err
		}
		if ok {
			out[id] = m.Detail
		}
	}
	return out, nil
}

// MarkComplete records the operator's word that sceneID's current file is
// complete whatever its canonical runtime says, and lifts its mark.
func (l *Ledger) MarkComplete(ctx context.Context, sceneID, reason, decidedAt string) error {
	key, err := l.completeKey(ctx, sceneID)
	if err != nil {
		return err
	}
	if strings.HasPrefix(key, "complete:scene:") {
		// Without an oshash the word would cover whatever file the scene gets next.
		return fmt.Errorf("scene %s's file has no oshash yet — let Stash compute it (scan or generate), sync, then try again", sceneID)
	}
	if err := l.PutDecision(ctx, Decision{Key: key, Kind: "complete", DecidedAt: decidedAt, Notes: reason}); err != nil {
		return err
	}
	if _, err := l.db.ExecContext(ctx, `INSERT OR REPLACE INTO cut_lifted SELECT file_key, scene_id, source, origin, accuser, canon, detail, run_id
		FROM cut_suspect WHERE `+cutKeysSQL, sceneID); err != nil {
		return fmt.Errorf("ledger: keeping the lifted marks of scene %s: %w", sceneID, err)
	}
	return l.ClearCut(ctx, sceneID)
}

// UnmarkComplete withdraws the operator's word on sceneID's current file; the
// next judgement may mark it again.
func (l *Ledger) UnmarkComplete(ctx context.Context, sceneID string) error {
	key, err := l.completeKey(ctx, sceneID)
	if err != nil {
		return err
	}
	if err := l.DeleteDecision(ctx, key); err != nil {
		return err
	}
	// Put back what complete lifted: some no answer on file would make again.
	if _, err := l.db.ExecContext(ctx, `INSERT OR IGNORE INTO cut_suspect SELECT file_key, scene_id, source, origin, accuser, canon, detail, run_id
		FROM cut_lifted WHERE `+cutKeysSQL, sceneID); err != nil {
		return fmt.Errorf("ledger: restoring the marks of scene %s: %w", sceneID, err)
	}
	_, err = l.db.ExecContext(ctx, `DELETE FROM cut_lifted WHERE `+cutKeysSQL, sceneID)
	return err
}

func (l *Ledger) markedComplete(ctx context.Context, sceneID string) (bool, error) {
	key, err := l.completeKey(ctx, sceneID)
	if err != nil {
		return false, err
	}
	_, ok, err := l.GetDecision(ctx, key)
	return ok, err
}

func (l *Ledger) completeKey(ctx context.Context, sceneID string) (string, error) {
	var fileKey string
	if err := l.db.QueryRowContext(ctx, `SELECT `+primaryKeySQL, sceneID).Scan(&fileKey); err != nil {
		return "", fmt.Errorf("ledger: reading the file of scene %s: %w", sceneID, err)
	}
	return "complete:" + fileKey + ":" + sceneID, nil
}

func nullableRun(id int64) any {
	if id == 0 {
		return nil
	}
	return id
}

// seedCuts marks, on upgrade, every scene any stored judgement found shorter
// — in a group since gone too, which is where the old hold leaked — and turns
// a hold older builds wrote only as a reason into the row later builds read.
func (l *Ledger) seedCuts(ctx context.Context) error {
	rows, err := l.db.QueryContext(ctx, `
		SELECT detail FROM candidate_evidence
		WHERE generator = 'canonical_duration' AND detail LIKE '%(shorter)'`)
	if err != nil {
		return fmt.Errorf("ledger: reading stored judgements: %w", err)
	}
	type seed struct {
		id     string
		m      CutMark
		actual float64
	}
	var seeds []seed
	for rows.Next() {
		var d string
		if err := rows.Scan(&d); err != nil {
			_ = rows.Close()
			return err
		}
		// "<scene>: <source>: <actual>s actual vs <canon>s canonical (shorter)"
		parts := strings.SplitN(d, ": ", 3)
		if len(parts) < 3 {
			continue
		}
		m := CutMark{Source: parts[1], Detail: "found shorter before this ledger was upgraded: " + parts[2]}
		before, after, ok := strings.Cut(parts[2], " vs ")
		if ok {
			if c, err := strconv.ParseFloat(strings.TrimSuffix(strings.Fields(after)[0], "s"), 64); err == nil {
				m.Canon = c
			}
		}
		actual, _ := strconv.ParseFloat(strings.TrimSuffix(strings.Fields(before + " ")[0], "s"), 64)
		seeds = append(seeds, seed{parts[0], m, actual})
	}
	_ = rows.Close()
	for _, s := range seeds {
		// The judgement measured a file; a scene whose file has since changed
		// length holds another one, judged afresh.
		files, err := l.PrimaryFiles(ctx, []string{s.id})
		if err != nil {
			return err
		}
		if f, ok := files[s.id]; ok && s.actual > 0 && f.Duration > 0 && (f.Duration < s.actual-1 || f.Duration > s.actual+1) {
			continue
		}
		if err := l.MarkCut(ctx, s.id, s.m, 0); err != nil {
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

// LiveGroupScenes lists every scene in a live group, whatever its verdict.
func (l *Ledger) LiveGroupScenes(ctx context.Context) ([]string, error) {
	rows, err := l.db.QueryContext(ctx, `SELECT DISTINCT cs.scene_id FROM candidate_scene cs
		JOIN candidate_group g ON g.signature = cs.signature AND g.gone_run IS NULL ORDER BY cs.scene_id`)
	if err != nil {
		return nil, fmt.Errorf("ledger: listing scenes in live groups: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var out []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out = append(out, id)
	}
	return out, rows.Err()
}

// rebuildCutTable brings a cut_suspect table of an earlier shape to the
// current one in one transaction, keeping every mark it held as a carried-over
// mark (no source, origin or accuser), which no answer lifts.
func (l *Ledger) rebuildCutTable(ctx context.Context) (bool, error) {
	// Read without a lock first: a current table, the usual case, needs no
	// write, so a read-only copy opens and a reader never waits on a writer.
	if current, _, err := cutTableShape(ctx, l.db); err != nil || current {
		return false, err
	}
	tx, err := l.db.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback() }()
	// The write lock before the shape is read again: a second process
	// upgrading at once waits, then finds the table already rebuilt.
	if _, err := tx.ExecContext(ctx, `DELETE FROM cut_suspect WHERE 0`); err != nil {
		return false, fmt.Errorf("ledger: locking cut_suspect: %w", err)
	}
	current, cols, err := cutTableShape(ctx, tx)
	if err != nil || current {
		return false, err
	}
	detail := "'carried over from an earlier build'"
	if cols["detail"] {
		detail = "detail"
	}
	for _, q := range []string{
		`CREATE TABLE cut_suspect_new (
		  file_key TEXT NOT NULL, scene_id TEXT NOT NULL, source TEXT NOT NULL DEFAULT '',
		  origin TEXT NOT NULL DEFAULT '', accuser TEXT NOT NULL DEFAULT '', canon REAL NOT NULL DEFAULT 0,
		  detail TEXT NOT NULL DEFAULT '', run_id INTEGER,
		  PRIMARY KEY (file_key, scene_id, source, origin, accuser))`,
		`INSERT OR IGNORE INTO cut_suspect_new(file_key, scene_id, detail) SELECT file_key, scene_id, ` + detail + ` FROM cut_suspect`,
		`DROP TABLE cut_suspect`,
		`ALTER TABLE cut_suspect_new RENAME TO cut_suspect`,
		`INSERT OR IGNORE INTO upgrade_todo(name) VALUES ('seed_cuts')`,
	} {
		if _, err := tx.ExecContext(ctx, q); err != nil {
			return false, fmt.Errorf("ledger: rebuilding cut_suspect: %w", err)
		}
	}
	return true, tx.Commit()
}

type querier interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
}

// cutTableShape reports whether cut_suspect has the current key, and its columns.
func cutTableShape(ctx context.Context, q querier) (bool, map[string]bool, error) {
	cols := map[string]bool{}
	pk := 0
	rows, err := q.QueryContext(ctx, `PRAGMA table_info(cut_suspect)`)
	if err != nil {
		return false, nil, fmt.Errorf("ledger: reading cut_suspect: %w", err)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var cid, notnull, pkPos int
		var name, typ string
		var dflt sql.NullString
		if err := rows.Scan(&cid, &name, &typ, &notnull, &dflt, &pkPos); err != nil {
			return false, nil, err
		}
		cols[name] = true
		if pkPos > 0 {
			pk++
		}
	}
	return pk == 5 && cols["accuser"], cols, rows.Err()
}

// CompleteFor reports whether the operator marked the file with this oshash
// complete for the scene — read against the file as Stash has it now, so a
// file swapped in since is not covered.
func (l *Ledger) CompleteFor(ctx context.Context, oshash, sceneID string) (bool, error) {
	if oshash == "" {
		return false, nil
	}
	_, ok, err := l.GetDecision(ctx, "complete:"+oshash+":"+sceneID)
	return ok, err
}

// RecordMerged notes that copies of these durations, and whatever was merged
// into the scenes merged away, now live on in keeper only as its history.
func (l *Ledger) RecordMerged(ctx context.Context, keeper string, durations []float64, merged []string, runID int64) error {
	longest := 0.0
	for _, d := range durations {
		longest = math.Max(longest, d)
	}
	prior, err := l.MergedLengths(ctx, append([]string{keeper}, merged...))
	if err != nil {
		return err
	}
	for _, d := range prior {
		longest = math.Max(longest, d)
	}
	if longest <= 0 {
		return nil
	}
	_, err = l.db.ExecContext(ctx, `INSERT INTO merged_length (scene_id, duration, run_id) VALUES (?, ?, ?)
		ON CONFLICT (scene_id) DO UPDATE SET duration = MAX(duration, excluded.duration), run_id = excluded.run_id`,
		keeper, longest, nullableRun(runID))
	if err != nil {
		return fmt.Errorf("ledger: recording what was merged into %s: %w", keeper, err)
	}
	return nil
}

// MergedLengths returns, per scene, the longest copy prune merged into it.
func (l *Ledger) MergedLengths(ctx context.Context, sceneIDs []string) (map[string]float64, error) {
	out := map[string]float64{}
	if len(sceneIDs) == 0 {
		return out, nil
	}
	placeholders, args := inClause(sceneIDs)
	rows, err := l.db.QueryContext(ctx, `SELECT scene_id, duration FROM merged_length WHERE scene_id IN (`+placeholders+`)`, args...)
	if err != nil {
		return nil, fmt.Errorf("ledger: reading merged lengths: %w", err)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var id string
		var d float64
		if err := rows.Scan(&id, &d); err != nil {
			return nil, err
		}
		out[id] = d
	}
	return out, rows.Err()
}

// KeeperElsewhere returns the signature and verdict of another live group
// apply acts on — certain, partial, or quarantined awaiting prune — whose
// stored keeper is sceneID, or "".
func (l *Ledger) KeeperElsewhere(ctx context.Context, sceneID, signature string) (string, string, error) {
	var sig, verdict string
	err := l.db.QueryRowContext(ctx, `SELECT signature, verdict FROM candidate_group
		WHERE keeper = ? AND signature <> ? AND gone_run IS NULL AND verdict IN (?, ?, ?) ORDER BY signature LIMIT 1`,
		sceneID, signature, VerdictCertain, VerdictPartial, VerdictQuarantined).Scan(&sig, &verdict)
	if errors.Is(err, sql.ErrNoRows) {
		return "", "", nil
	}
	if err != nil {
		return "", "", fmt.Errorf("ledger: looking for groups kept by scene %s: %w", sceneID, err)
	}
	return sig, verdict, nil
}

// Wholeness gathers what keeper.Whole measures a group's copies against: its
// usable runtimes on file, the scenes marked complete, and the longest copy
// merged into each.
func (l *Ledger) Wholeness(ctx context.Context, ids []string) ([]float64, map[string]bool, map[string]float64, error) {
	canons, err := l.Canonicals(ctx, ids)
	if err != nil {
		return nil, nil, nil, err
	}
	var runtimes []float64
	for _, id := range ids {
		for _, c := range canons[id] {
			if c.Duration > 0 {
				runtimes = append(runtimes, c.Duration)
			}
		}
	}
	complete := map[string]bool{}
	for _, id := range ids {
		ok, err := l.markedComplete(ctx, id)
		if err != nil {
			return nil, nil, nil, err
		}
		complete[id] = ok
	}
	merged, err := l.MergedLengths(ctx, ids)
	return runtimes, complete, merged, err
}

// AppliedFile is one loser file apply quarantined for a group.
type AppliedFile struct {
	SceneID, FileID, Path string
	Duration              float64
	// Primary is set by LastFiles only.
	Primary bool
}

// RecordApplied notes a loser file apply is about to quarantine.
func (l *Ledger) RecordApplied(ctx context.Context, signature string, f AppliedFile) error {
	_, err := l.db.ExecContext(ctx, `INSERT INTO applied_file (signature, scene_id, file_id, path, duration) VALUES (?, ?, ?, ?, ?)
		ON CONFLICT (signature, file_id) DO UPDATE SET scene_id = excluded.scene_id, path = excluded.path, duration = excluded.duration`,
		signature, f.SceneID, f.FileID, f.Path, f.Duration)
	if err != nil {
		return fmt.Errorf("ledger: recording file %s of %s: %w", f.FileID, signature, err)
	}
	return nil
}

// AppliedFiles lists the loser files apply quarantined for a group.
func (l *Ledger) AppliedFiles(ctx context.Context, signature string) ([]AppliedFile, error) {
	rows, err := l.db.QueryContext(ctx, `SELECT scene_id, file_id, path, duration FROM applied_file WHERE signature = ? ORDER BY file_id`, signature)
	if err != nil {
		return nil, fmt.Errorf("ledger: reading files applied for %s: %w", signature, err)
	}
	defer func() { _ = rows.Close() }()
	var out []AppliedFile
	for rows.Next() {
		var f AppliedFile
		if err := rows.Scan(&f.SceneID, &f.FileID, &f.Path, &f.Duration); err != nil {
			return nil, err
		}
		out = append(out, f)
	}
	return out, rows.Err()
}

// SetAside returns the scenes a quarantined group holds as losers, whose file
// is still where apply put it, each with that group's signature. They are
// settled: no longer copies for another group to weigh. One moved back, by
// undo or by hand, counts again.
func (l *Ledger) SetAside(ctx context.Context) (map[string]string, error) {
	// A multifile group sets aside spare files, never the scene.
	rows, err := l.db.QueryContext(ctx, `SELECT a.scene_id, a.signature FROM applied_file a
		JOIN candidate_group g ON g.signature = a.signature
		JOIN file f ON f.id = a.file_id AND f.scene_id = a.scene_id AND f.path = a.path
		WHERE g.verdict = '`+VerdictQuarantined+`' AND a.scene_id != g.keeper AND f.gone_run IS NULL AND f.is_primary = 1
			AND (SELECT COUNT(*) FROM candidate_scene c WHERE c.signature = a.signature) > 1`)
	if err != nil {
		return nil, fmt.Errorf("ledger: reading the quarantined copies: %w", err)
	}
	defer func() { _ = rows.Close() }()
	out := map[string]string{}
	for rows.Next() {
		var scene, sig string
		if err := rows.Scan(&scene, &sig); err != nil {
			return nil, fmt.Errorf("ledger: scanning a quarantined copy: %w", err)
		}
		out[scene] = sig
	}
	return out, rows.Err()
}

// QuarantinedWith returns the signature of another quarantined group holding
// sceneID as a loser, or "".
func (l *Ledger) QuarantinedWith(ctx context.Context, sceneID, signature string) (string, error) {
	groups, err := l.Groups(ctx, GroupFilter{Verdict: VerdictQuarantined})
	if err != nil {
		return "", err
	}
	for _, g := range groups {
		// A multifile group quarantines spare files, never the scene.
		if g.Signature == signature || g.Keeper == sceneID || len(g.SceneIDs) < 2 {
			continue
		}
		if slices.Contains(g.SceneIDs, sceneID) {
			return g.Signature, nil
		}
	}
	return "", nil
}

// LastFiles returns, per scene, the files the ledger last saw on it, gone or
// not: where a loser deleted by hand last was, and how long it ran.
func (l *Ledger) LastFiles(ctx context.Context, sceneIDs []string) (map[string][]AppliedFile, error) {
	out := map[string][]AppliedFile{}
	if len(sceneIDs) == 0 {
		return out, nil
	}
	placeholders, args := inClause(sceneIDs)
	// Only files the scene still had when it went: one it dropped long before
	// was never a copy in its group.
	rows, err := l.db.QueryContext(ctx, `SELECT f.scene_id, f.id, f.path, f.duration, f.is_primary FROM file f JOIN scene s ON s.id = f.scene_id
		WHERE f.scene_id IN (`+placeholders+`) AND (f.gone_run IS NULL OR (s.gone_run IS NOT NULL AND f.gone_run >= s.gone_run))
		ORDER BY f.scene_id, f.id`, args...)
	if err != nil {
		return nil, fmt.Errorf("ledger: reading last files: %w", err)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var f AppliedFile
		if err := rows.Scan(&f.SceneID, &f.FileID, &f.Path, &f.Duration, &f.Primary); err != nil {
			return nil, err
		}
		out[f.SceneID] = append(out[f.SceneID], f)
	}
	return out, rows.Err()
}

// FileLivesOn returns the live scene and path the ledger last saw a file on,
// if that scene is not the one given.
func (l *Ledger) FileLivesOn(ctx context.Context, fileID, sceneID string) (string, string, error) {
	var scene, path string
	err := l.db.QueryRowContext(ctx, `SELECT f.scene_id, f.path FROM file f JOIN scene s ON s.id = f.scene_id
		WHERE f.id = ? AND f.scene_id <> ? AND f.gone_run IS NULL AND s.gone_run IS NULL`, fileID, sceneID).Scan(&scene, &path)
	if errors.Is(err, sql.ErrNoRows) {
		return "", "", nil
	}
	return scene, path, err
}

// ForgetApplied drops a group's applied_file rows once undo has reversed it.
func (l *Ledger) ForgetApplied(ctx context.Context, signature string) error {
	if _, err := l.db.ExecContext(ctx, `DELETE FROM applied_file WHERE signature = ?`, signature); err != nil {
		return fmt.Errorf("ledger: clearing files applied for %s: %w", signature, err)
	}
	return nil
}

// OtherGroupOn returns another live group — certain, partial or quarantined —
// holding sceneID, with multi saying whether to look for multifile groups
// (one scene) or groups of scenes where sceneID is not the keeper; "" if none.
func (l *Ledger) OtherGroupOn(ctx context.Context, sceneID, signature string, multi bool) (string, string, error) {
	for _, v := range []string{VerdictQuarantined, VerdictCertain, VerdictPartial} {
		groups, err := l.Groups(ctx, GroupFilter{Verdict: v})
		if err != nil {
			return "", "", err
		}
		for _, g := range groups {
			if g.Signature == signature || !slices.Contains(g.SceneIDs, sceneID) {
				continue
			}
			if multi && len(g.SceneIDs) == 1 && v == VerdictQuarantined {
				return g.Signature, v, nil
			}
			if !multi && len(g.SceneIDs) > 1 && g.Keeper != "" && g.Keeper != sceneID {
				return g.Signature, v, nil
			}
		}
	}
	return "", "", nil
}

// RecordMergedFor is RecordMerged for a group: where runtimes on file vouched
// for its keeper, a longer copy is held at the longest runtime — the runtimes
// leave with the merged scenes, and a copy's extra over them (credits,
// padding) must not later outweigh the keeper's own wholeness.
func (l *Ledger) RecordMergedFor(ctx context.Context, keeper string, groupScenes []string, durations []float64, merged []string, runID int64) error {
	runtimes, _, _, err := l.Wholeness(ctx, groupScenes)
	if err != nil {
		return err
	}
	// What the merged scenes carried from earlier merges is held the same way.
	carried, err := l.MergedLengths(ctx, merged)
	if err != nil {
		return err
	}
	for _, d := range carried {
		durations = append(durations, d)
	}
	if len(runtimes) > 0 {
		longest := slices.Max(runtimes)
		for i, d := range durations {
			durations[i] = math.Min(d, longest)
		}
	}
	return l.RecordMerged(ctx, keeper, durations, nil, runID)
}

// AppliedBy lists the groups whose apply recorded quarantining this file.
func (l *Ledger) AppliedBy(ctx context.Context, fileID string) ([]string, error) {
	rows, err := l.db.QueryContext(ctx, `SELECT signature FROM applied_file WHERE file_id = ? ORDER BY signature`, fileID)
	if err != nil {
		return nil, fmt.Errorf("ledger: reading who applied file %s: %w", fileID, err)
	}
	defer func() { _ = rows.Close() }()
	var out []string
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			return nil, err
		}
		out = append(out, s)
	}
	return out, rows.Err()
}

// ServerIdentity is the server kind and URL the ledger was first used with,
// or "" for a ledger never stamped (or one older than the stamp).
func (l *Ledger) ServerIdentity(ctx context.Context) (kind, url string, err error) {
	err = l.db.QueryRowContext(ctx, `SELECT kind, url FROM server_identity WHERE id = 1`).Scan(&kind, &url)
	if errors.Is(err, sql.ErrNoRows) || (err != nil && strings.Contains(err.Error(), "no such table")) {
		return "", "", nil
	}
	return kind, url, err
}

// StampServer records the server a ledger mirrors, once.
func (l *Ledger) StampServer(ctx context.Context, kind, url string) error {
	if _, err := l.db.ExecContext(ctx, `INSERT OR IGNORE INTO server_identity (id, kind, url) VALUES (1, ?, ?)`, kind, url); err != nil {
		return fmt.Errorf("ledger: recording the server: %w", err)
	}
	return nil
}

// RebindServer records a new address for the server the ledger mirrors.
func (l *Ledger) RebindServer(ctx context.Context, url string) error {
	if _, err := l.db.ExecContext(ctx, `UPDATE server_identity SET url = ? WHERE id = 1`, url); err != nil {
		return fmt.Errorf("ledger: recording the server's new address: %w", err)
	}
	return nil
}
