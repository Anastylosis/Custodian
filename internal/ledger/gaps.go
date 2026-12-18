package ledger

import (
	"context"
	"database/sql"
	"fmt"
	"slices"
	"sort"
	"strings"

	"github.com/Anastylosis/Custodian/internal/pathmap"
)

// PhashGapFile is one live file with no phash: enough to hand its scene id
// to Stash's generate task and to print its path in a dry run.
type PhashGapFile struct {
	SceneID string `json:"scene_id"`
	Path    string `json:"path"`
}

// DirTally is one directory's share of the phash gap: how many of its live
// files carry no phash, out of how many live there at all, and those
// files' total bytes.
type DirTally struct {
	Dir   string `json:"dir"`
	Gap   int    `json:"gap"`
	Live  int    `json:"live"`
	Bytes int64  `json:"bytes"`
}

// PhashGap is the ledger's phash-gap tally (REBUILD.md §7 phase 0): live
// files that are healthy but were never sent through Stash's generate task.
type PhashGap struct {
	Count       int        `json:"count"`
	Bytes       int64      `json:"bytes"`
	WithStashID int        `json:"with_stash_id"`
	Dirs        []DirTally `json:"dirs"`
}

// phashRow is one live file, as both PhashGap and PhashGapScenes need it.
type phashRow struct {
	path       string
	dir        string
	size       int64
	noPhash    bool
	sceneID    string
	hasStashID bool
}

// phashRows loads every live file once, so PhashGap's per-directory tally
// and PhashGapScenes' scene list never disagree about what "live" means.
func (l *Ledger) phashRows(ctx context.Context) ([]phashRow, error) {
	rows, err := l.db.QueryContext(ctx, `
		SELECT f.path, f.basename, f.size, f.phash IS NULL, f.scene_id,
		       EXISTS(SELECT 1 FROM scene_stash_id ssi WHERE ssi.scene_id = f.scene_id)
		FROM file f
		WHERE f.gone_run IS NULL
		ORDER BY f.path`)
	if err != nil {
		return nil, fmt.Errorf("ledger: querying live files for the phash gap: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var out []phashRow
	for rows.Next() {
		var r phashRow
		var basename string
		if err := rows.Scan(&r.path, &basename, &r.size, &r.noPhash, &r.sceneID, &r.hasStashID); err != nil {
			return nil, fmt.Errorf("ledger: scanning live file row: %w", err)
		}
		r.dir = dirOf(r.path, basename)
		out = append(out, r)
	}
	return out, rows.Err()
}

// dirOf returns path's containing directory by trimming basename off its
// end, rather than searching for a separator: Stash always reports paths as
// POSIX (pathmap's doc comment), so this is exact wherever basename matches.
func dirOf(path, basename string) string {
	if basename == "" || !strings.HasSuffix(path, basename) {
		return path
	}
	return strings.TrimSuffix(strings.TrimSuffix(path, basename), "/")
}

// PhashGap computes the aggregate phash gap across the live library: how
// many files, how many bytes, how many belong to a scene that already
// carries a stash_id, and how the gap concentrates by directory.
func (l *Ledger) PhashGap(ctx context.Context) (PhashGap, error) {
	rows, err := l.phashRows(ctx)
	if err != nil {
		return PhashGap{}, err
	}

	var gap PhashGap
	byDir := map[string]*DirTally{}
	for _, r := range rows {
		t, ok := byDir[r.dir]
		if !ok {
			t = &DirTally{Dir: r.dir}
			byDir[r.dir] = t
		}
		t.Live++
		if !r.noPhash {
			continue
		}
		gap.Count++
		gap.Bytes += r.size
		t.Gap++
		t.Bytes += r.size
		if r.hasStashID {
			gap.WithStashID++
		}
	}

	for _, t := range byDir {
		if t.Gap > 0 {
			gap.Dirs = append(gap.Dirs, *t)
		}
	}
	sort.Slice(gap.Dirs, func(i, j int) bool {
		if gap.Dirs[i].Gap != gap.Dirs[j].Gap {
			return gap.Dirs[i].Gap > gap.Dirs[j].Gap
		}
		return gap.Dirs[i].Dir < gap.Dirs[j].Dir
	})
	return gap, nil
}

// PhashGapScenes returns the scene id and path of every live file with no
// phash, in path order — what `doctor --generate-phashes` hands to
// MetadataGenerate and what its dry run prints.
func (l *Ledger) PhashGapScenes(ctx context.Context) ([]PhashGapFile, error) {
	rows, err := l.phashRows(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]PhashGapFile, 0, len(rows))
	for _, r := range rows {
		if r.noPhash {
			out = append(out, PhashGapFile{SceneID: r.sceneID, Path: r.path})
		}
	}
	return out, nil
}

// QuarantineGap is live files sitting inside the quarantine directory that no
// quarantined group holds: put there by hand, left by a failed prune, or a
// copy Stash re-created there under a new id that nothing will ever release.
type QuarantineGap struct {
	Count int      `json:"count"`
	Bytes int64    `json:"bytes"`
	Paths []string `json:"paths"`
}

// QuarantineGap finds live files under dir, or under an earlier quarantine dir
// (QuarantineDirs), that no live quarantined group recorded moving
// (applied_file, by file id).
func (l *Ledger) QuarantineGap(ctx context.Context, dir string) (QuarantineGap, error) {
	// Earlier quarantine dirs too: a copy stranded there is as lost.
	dirs, err := l.QuarantineDirs(ctx)
	if err != nil {
		return QuarantineGap{}, err
	}
	if dir = strings.TrimRight(dir, `/\`); dir != "" {
		dirs = append(dirs, dir)
	}
	if len(dirs) == 0 {
		return QuarantineGap{}, nil
	}

	rows, err := l.db.QueryContext(ctx, `SELECT id, path, size FROM file WHERE gone_run IS NULL ORDER BY path`)
	if err != nil {
		return QuarantineGap{}, fmt.Errorf("ledger: querying live files for the quarantine gap: %w", err)
	}
	type liveFile struct {
		id, path string
		size     int64
	}
	var under []liveFile
	for rows.Next() {
		var f liveFile
		if err := rows.Scan(&f.id, &f.path, &f.size); err != nil {
			_ = rows.Close()
			return QuarantineGap{}, fmt.Errorf("ledger: scanning live file row: %w", err)
		}
		if slices.ContainsFunc(dirs, func(d string) bool { return inDir(f.path, d) }) {
			under = append(under, f)
		}
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return QuarantineGap{}, fmt.Errorf("ledger: reading live file rows: %w", err)
	}
	_ = rows.Close()

	own, err := l.heldInQuarantine(ctx)
	if err != nil {
		return QuarantineGap{}, err
	}

	var gap QuarantineGap
	for _, f := range under {
		if own[f.id] {
			continue
		}
		gap.Count++
		gap.Bytes += f.size
		gap.Paths = append(gap.Paths, f.path)
	}
	return gap, nil
}

// heldInQuarantine is the file ids live quarantined groups moved there.
func (l *Ledger) heldInQuarantine(ctx context.Context) (map[string]bool, error) {
	out := map[string]bool{}
	add := func(what, q string, args ...any) error {
		rows, err := l.db.QueryContext(ctx, q, args...)
		if err != nil {
			return fmt.Errorf("ledger: querying %s: %w", what, err)
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var target string
			if err := rows.Scan(&target); err != nil {
				return fmt.Errorf("ledger: scanning %s: %w", what, err)
			}
			for _, id := range strings.Split(strings.TrimPrefix(target, "file "), ", ") {
				out[id] = true
			}
		}
		return rows.Err()
	}
	if err := add("quarantined files",
		`SELECT af.file_id FROM applied_file af JOIN candidate_group cg ON cg.signature = af.signature
		 WHERE cg.gone_run IS NULL AND cg.verdict = ?`, VerdictQuarantined); err != nil {
		return nil, err
	}
	// Groups an older build quarantined have no applied_file rows.
	if err := add("older quarantined files",
		`SELECT f.id FROM file f JOIN candidate_scene cs ON cs.scene_id = f.scene_id
		 JOIN candidate_group cg ON cg.signature = cs.signature
		 WHERE f.gone_run IS NULL AND cg.gone_run IS NULL AND cg.verdict = ?
		   AND NOT EXISTS (SELECT 1 FROM applied_file af WHERE af.signature = cg.signature)`, VerdictQuarantined); err != nil {
		return nil, err
	}
	// Moved back or deleted since the last sync: the ledger has not seen it yet.
	if err := add("files acted on since the last sync",
		`SELECT target FROM mutation_log WHERE ok = 1 AND kind IN ('undo:move', 'delete')
		   AND run_id > COALESCE((SELECT MAX(id) FROM run WHERE kind IN ('full', 'incremental') AND finished_at IS NOT NULL), 0)`); err != nil {
		return nil, err
	}
	return out, nil
}

// QuarantineDirs is every folder an apply run moved a file into that still
// holds it — at the path it was moved to (whatever id Stash gives it now) or,
// renamed, under its own id. A folder emptied by undo or by hand is released;
// one quarantine_dir no longer names stays quarantine while it holds files.
// Paths are in Stash's notation.
func (l *Ledger) QuarantineDirs(ctx context.Context) ([]string, error) {
	// Per file, the latest word wins: an apply move not refused claims its
	// destination, an undo that went through ends the claim.
	rows, err := l.db.QueryContext(ctx,
		`SELECT m.kind, m.target, m.to_value, m.ok FROM mutation_log m JOIN run r ON r.id = m.run_id
		 WHERE (m.kind = 'move' AND r.kind = 'apply' AND m.to_value != '') OR m.kind = 'undo:move'
		 ORDER BY m.id`)
	if err != nil {
		return nil, fmt.Errorf("ledger: querying quarantine dirs: %w", err)
	}
	claims := map[string]string{}
	var order []string
	for rows.Next() {
		var kind, target, to string
		var ok sql.NullBool
		if err := rows.Scan(&kind, &target, &to, &ok); err != nil {
			_ = rows.Close()
			return nil, fmt.Errorf("ledger: scanning quarantine dir row: %w", err)
		}
		id := strings.TrimPrefix(target, "file ")
		switch {
		case kind == "move" && (!ok.Valid || ok.Bool):
			if _, seen := claims[id]; !seen {
				order = append(order, id)
			}
			claims[id] = to
		case kind == "undo:move" && ok.Valid && ok.Bool:
			delete(claims, id)
		}
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return nil, err
	}
	_ = rows.Close()
	if len(claims) == 0 {
		return nil, nil
	}
	live, err := l.LiveFilePaths(ctx)
	if err != nil {
		return nil, err
	}
	pathOf := make(map[string]string, len(live))
	for p, f := range live {
		pathOf[f.FileID] = p
	}
	seen := map[string]bool{}
	var out []string
	for _, id := range order {
		to, ok := claims[id]
		if !ok {
			continue
		}
		d := pathmap.Dir(to)
		if seen[d] {
			continue
		}
		_, there := live[to]
		if p, ok := pathOf[id]; there || (ok && inDir(p, d)) {
			seen[d] = true
			out = append(out, d)
		}
	}
	return out, nil
}

// inDir reports whether p lies inside dir, in either path notation.
func inDir(p, dir string) bool {
	dir = strings.TrimRight(dir, `/\`)
	if dir == "" || !strings.HasPrefix(p, dir) {
		return false
	}
	rest := p[len(dir):]
	return rest != "" && (rest[0] == '/' || rest[0] == '\\')
}

// ScenesWithoutPrimaryFile returns the ids of live scenes holding no live
// primary file, in scene id order.
func (l *Ledger) ScenesWithoutPrimaryFile(ctx context.Context) ([]string, error) {
	rows, err := l.db.QueryContext(ctx, `
		SELECT s.id FROM scene s
		WHERE s.gone_run IS NULL
		  AND s.id NOT IN (SELECT scene_id FROM file WHERE is_primary = 1 AND gone_run IS NULL)
		ORDER BY s.id`)
	if err != nil {
		return nil, fmt.Errorf("ledger: querying scenes without a primary file: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var out []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("ledger: scanning scene id: %w", err)
		}
		out = append(out, id)
	}
	return out, rows.Err()
}

// TombstonedGroupRef is one live candidate_group's reference to a member
// scene that is gone from Stash.
type TombstonedGroupRef struct {
	SceneID   string `json:"scene_id"`
	Signature string `json:"signature"`
	Verdict   string `json:"verdict"`
}

// TombstonedInLiveGroups returns every live candidate_group member whose
// scene has been tombstoned: it disappeared from Stash after `scan` last
// saw it, and a rescan hasn't rebuilt the group without it yet.
func (l *Ledger) TombstonedInLiveGroups(ctx context.Context) ([]TombstonedGroupRef, error) {
	rows, err := l.db.QueryContext(ctx, `
		SELECT cs.scene_id, cs.signature, cg.verdict
		FROM candidate_scene cs
		JOIN candidate_group cg ON cg.signature = cs.signature AND cg.gone_run IS NULL
		JOIN scene s ON s.id = cs.scene_id
		WHERE s.gone_run IS NOT NULL
		ORDER BY cs.signature, cs.scene_id`)
	if err != nil {
		return nil, fmt.Errorf("ledger: querying tombstoned scenes in live groups: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var out []TombstonedGroupRef
	for rows.Next() {
		var ref TombstonedGroupRef
		if err := rows.Scan(&ref.SceneID, &ref.Signature, &ref.Verdict); err != nil {
			return nil, fmt.Errorf("ledger: scanning tombstoned group row: %w", err)
		}
		out = append(out, ref)
	}
	return out, rows.Err()
}
