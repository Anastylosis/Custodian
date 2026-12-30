package ledger

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
)

// AdoptedGroup is one quarantined group of an earlier ledger, and what became
// of it here: taken over, taken over before, or left out with the reason.
type AdoptedGroup struct {
	Signature string
	AppliedAt string
	Keeper    string
	KeeperAt  string
	Files     []AdoptedFile
	Bytes     int64
	// Reason says why the group is left out; Known that this ledger has it.
	Reason string
	Known  bool

	oldRun       int64
	verdict, tag string
}

// AdoptedFile is one quarantined file, under the ids this server gives it.
type AdoptedFile struct {
	AppliedFile
	Size int64
	// From is where apply moved it from, At when.
	From, At string
}

// Adopt takes over what an earlier ledger quarantined, so that prune and undo
// work after the library moved to another server, whose ids are different.
// A file is known by its oshash and size, never by id or name alone, and only
// the records are copied: prune makes all of its own checks. Without commit
// nothing is written.
func (l *Ledger) Adopt(ctx context.Context, old *Ledger, quarantineDir, tag string, commit bool) ([]AdoptedGroup, error) {
	if strings.Trim(quarantineDir, `/\`) == "" {
		return nil, errors.New("ledger: no quarantine directory to take over files in")
	}
	groups, err := old.Groups(ctx, GroupFilter{Verdict: VerdictQuarantined})
	if err != nil {
		return nil, err
	}
	out := make([]AdoptedGroup, 0, len(groups))
	for _, g := range groups {
		a, err := l.matchQuarantined(ctx, old, g, quarantineDir, tag)
		if err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	if !commit {
		return out, nil
	}
	return out, l.recordAdopted(ctx, out)
}

// matchQuarantined finds one old group's files here, or the reason not to.
func (l *Ledger) matchQuarantined(ctx context.Context, old *Ledger, g Group, dir, tag string) (AdoptedGroup, error) {
	a := AdoptedGroup{Signature: g.Signature, AppliedAt: g.AppliedAt, oldRun: g.AppliedRun, verdict: VerdictCertain, tag: tag}
	for _, s := range g.Steps {
		if s.Rule == "completeness" {
			a.verdict = VerdictPartial
		}
	}
	if have, ok, err := l.GroupBySignature(ctx, g.Signature); err != nil {
		return a, err
	} else if ok && (have.Verdict == VerdictQuarantined || have.Verdict == VerdictReclaimed) {
		a.Known, a.Reason = true, "this ledger has it already ("+have.Verdict+")"
		return a, nil
	}
	if len(g.SceneIDs) < 2 {
		a.Reason = "its files are copies inside one scene, which are not taken over"
		return a, nil
	}
	if strings.Contains(g.Signature, "scene:") {
		a.Reason = "a file of it has no oshash, so it cannot be recognised here"
		return a, nil
	}
	if g.AppliedRun == 0 || g.AppliedAt == "" {
		a.Reason = "the earlier ledger does not say when it was quarantined"
		return a, nil
	}
	applied, err := old.AppliedFiles(ctx, g.Signature)
	if err != nil {
		return a, err
	}
	if len(applied) != len(g.SceneIDs)-1 {
		a.Reason = fmt.Sprintf("the earlier ledger recorded %d quarantined file(s) for %d losers — apply did not finish it, or an older version did not record them",
			len(applied), len(g.SceneIDs)-1)
		return a, nil
	}
	moves, err := old.MutationsByRun(ctx, g.AppliedRun)
	if err != nil {
		return a, err
	}
	for _, f := range applied {
		reason, err := l.matchFile(ctx, old, f, moves, dir, tag, &a)
		if err != nil {
			return a, err
		}
		if reason != "" {
			a.Files, a.Bytes, a.Reason = nil, 0, reason
			return a, nil
		}
	}

	hash, size, err := old.fileOf(ctx, `scene_id = ? AND is_primary = 1`, g.Keeper)
	if err != nil {
		return a, err
	}
	found, err := l.filesLike(ctx, hash, size)
	if err != nil {
		return a, err
	}
	found = slices.DeleteFunc(found, func(f likeFile) bool { return !f.primary || inDir(f.path, dir) })
	if len(found) != 1 || !slices.Contains(SignatureTokens(g.Signature), hash) {
		a.Files, a.Bytes = nil, 0
		a.Reason = fmt.Sprintf("the copy it kept is not in the library here (%d found) — these files may be the last copies", len(found))
		return a, nil
	}
	a.Keeper, a.KeeperAt = found[0].scene, found[0].path
	return a, nil
}

func (l *Ledger) matchFile(ctx context.Context, old *Ledger, f AppliedFile, moves []Mutation, dir, tag string, a *AdoptedGroup) (string, error) {
	i := slices.IndexFunc(moves, func(m Mutation) bool { return m.Kind == "move" && m.Target == "file "+f.FileID })
	if i < 0 || moves[i].OK == nil || !*moves[i].OK {
		return "the earlier ledger has no finished move of " + f.Path, nil
	}
	hash, size, err := old.fileOf(ctx, `id = ?`, f.FileID)
	if err != nil {
		return "", err
	}
	found, err := l.filesLike(ctx, hash, size)
	if err != nil {
		return "", err
	}
	found = slices.DeleteFunc(found, func(o likeFile) bool { return !inDir(o.path, dir) })
	switch {
	case len(found) == 0:
		return fmt.Sprintf("%s is not in %s here (deleted, moved back, or not synced)", f.Path, dir), nil
	case len(found) > 1:
		return fmt.Sprintf("%s matches %d files here", f.Path, len(found)), nil
	case !found[0].primary:
		return found[0].path + " is not its scene's primary file here", nil
	}
	var tagged int
	if err := l.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM scene_tag WHERE scene_id = ? AND name = ? COLLATE NOCASE`,
		found[0].scene, tag).Scan(&tagged); err != nil {
		return "", fmt.Errorf("ledger: reading the tags of scene %s: %w", found[0].scene, err)
	}
	if tagged == 0 {
		return fmt.Sprintf("scene %s does not carry %s: someone rescued it, or the tag did not come along", found[0].scene, tag), nil
	}
	a.Files = append(a.Files, AdoptedFile{
		AppliedFile: AppliedFile{SceneID: found[0].scene, FileID: found[0].id, Path: found[0].path, Duration: f.Duration},
		Size:        size, From: moves[i].From, At: moves[i].At,
	})
	a.Bytes += size
	return "", nil
}

// fileOf is the oshash and size the ledger last saw for one file.
func (l *Ledger) fileOf(ctx context.Context, where, arg string) (string, int64, error) {
	var hash sql.NullString
	var size int64
	err := l.db.QueryRowContext(ctx, `SELECT oshash, size FROM file WHERE `+where+` ORDER BY gone_run IS NULL DESC, seen_run DESC LIMIT 1`, arg).Scan(&hash, &size)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return "", 0, fmt.Errorf("ledger: reading a quarantined file: %w", err)
	}
	return hash.String, size, nil
}

type likeFile struct {
	id, scene, path string
	primary         bool
}

func (l *Ledger) filesLike(ctx context.Context, oshash string, size int64) ([]likeFile, error) {
	if oshash == "" || size <= 0 {
		return nil, nil
	}
	rows, err := l.db.QueryContext(ctx, `SELECT id, scene_id, path, is_primary FROM file
		WHERE gone_run IS NULL AND oshash = ? AND size = ? ORDER BY id`, oshash, size)
	if err != nil {
		return nil, fmt.Errorf("ledger: looking for a file by its oshash: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var out []likeFile
	for rows.Next() {
		var f likeFile
		if err := rows.Scan(&f.id, &f.scene, &f.path, &f.primary); err != nil {
			return nil, fmt.Errorf("ledger: scanning a file: %w", err)
		}
		out = append(out, f)
	}
	return out, rows.Err()
}

// recordAdopted writes the groups as apply would have left them, in one
// transaction. Each earlier apply run becomes one here, dated as it was, so
// prune's waiting time goes on from the day the files were moved.
func (l *Ledger) recordAdopted(ctx context.Context, groups []AdoptedGroup) error {
	tx, err := l.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("ledger: beginning Adopt transaction: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	exec := func(q string, args ...any) (sql.Result, error) {
		res, err := tx.ExecContext(ctx, q, args...)
		if err != nil {
			return nil, fmt.Errorf("ledger: taking over a quarantine: %w", err)
		}
		return res, nil
	}

	runs := map[int64]int64{}
	for _, g := range groups {
		if g.Reason != "" {
			continue
		}
		run, ok := runs[g.oldRun]
		if !ok {
			res, err := exec(`INSERT INTO run(started_at, finished_at, kind, notes) VALUES (?, ?, 'apply', ?)`,
				g.AppliedAt, time.Now().UTC().Format(time.RFC3339), fmt.Sprintf("taken over from run %d of an earlier ledger", g.oldRun))
			if err != nil {
				return err
			}
			if run, err = res.LastInsertId(); err != nil {
				return fmt.Errorf("ledger: reading new run id: %w", err)
			}
			runs[g.oldRun] = run
		}
		if err := adoptGroup(exec, run, g); err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("ledger: committing Adopt: %w", err)
	}
	return nil
}

func adoptGroup(exec func(string, ...any) (sql.Result, error), run int64, g AdoptedGroup) error {
	type stmt struct {
		q    string
		args []any
	}
	const note = "taken over from an earlier ledger"
	todo := []stmt{
		{`INSERT INTO candidate_group(signature, verdict, reason, reclaimable, keeper, applied_run, seen_run) VALUES (?, ?, ?, ?, ?, ?, ?)
			ON CONFLICT(signature) DO UPDATE SET verdict = excluded.verdict, reason = excluded.reason, reclaimable = excluded.reclaimable,
			keeper = excluded.keeper, applied_run = excluded.applied_run, gone_run = NULL`,
			[]any{g.Signature, VerdictQuarantined, note, g.Bytes, g.Keeper, run, run}},
		{`DELETE FROM candidate_scene WHERE signature = ?`, []any{g.Signature}},
		{`DELETE FROM candidate_step WHERE signature = ?`, []any{g.Signature}},
		{`INSERT INTO candidate_scene(signature, scene_id) VALUES (?, ?)`, []any{g.Signature, g.Keeper}},
	}
	// Undo returns the group to the verdict its steps show.
	rule := "earlier_ledger"
	if g.verdict == VerdictPartial {
		rule = "completeness"
	}
	todo = append(todo, stmt{`INSERT INTO candidate_step(signature, ord, rule, outcome, detail) VALUES (?, 0, ?, ?, ?)`,
		[]any{g.Signature, rule, g.Keeper + " wins", "chosen in an earlier ledger"}})
	for _, f := range g.Files {
		todo = append(todo,
			stmt{`INSERT INTO candidate_scene(signature, scene_id) VALUES (?, ?)`, []any{g.Signature, f.SceneID}},
			stmt{`INSERT OR REPLACE INTO applied_file(signature, scene_id, file_id, path, duration) VALUES (?, ?, ?, ?, ?)`,
				[]any{g.Signature, f.SceneID, f.FileID, f.Path, f.Duration}},
			stmt{`INSERT INTO mutation_log(run_id, at, kind, target, to_value, note, ok) VALUES (?, ?, 'tag', ?, ?, ?, 1)`,
				[]any{run, f.At, "scene " + f.SceneID, g.tag, note}},
			stmt{`INSERT INTO mutation_log(run_id, at, kind, target, from_value, to_value, note, ok) VALUES (?, ?, 'move', ?, ?, ?, ?, 1)`,
				[]any{run, f.At, "file " + f.FileID, f.From, f.Path, note}})
	}
	for _, s := range todo {
		if _, err := exec(s.q, s.args...); err != nil {
			return err
		}
	}
	return nil
}
