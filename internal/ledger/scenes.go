package ledger

import (
	"context"
	"database/sql"
	"fmt"
	"path"
	"strings"

	stash "github.com/Anastylosis/stash-go"
)

// UpsertScenes writes one page of scenes into the ledger in a single
// transaction, replacing each scene's child tables wholesale and retiring
// the file rows a scene no longer holds (see retireOtherFiles).
func (l *Ledger) UpsertScenes(ctx context.Context, runID int64, scenes []stash.Scene) error {
	if len(scenes) == 0 {
		return nil
	}

	tx, err := l.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("ledger: beginning upsert transaction: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	stmts, err := prepareUpsertStatements(ctx, tx)
	if err != nil {
		return err
	}
	defer stmts.close()
	stmts.tx = tx

	for _, s := range scenes {
		if err := stmts.upsertScene(ctx, runID, s); err != nil {
			return err
		}
	}

	if err := tx.Commit(); err != nil {
		return fmt.Errorf("ledger: committing upsert: %w", err)
	}
	return nil
}

// upsertStatements are reused across every scene in one UpsertScenes call.
type upsertStatements struct {
	scene        *sql.Stmt
	delPerformer *sql.Stmt
	delTag       *sql.Stmt
	delURL       *sql.Stmt
	delStashID   *sql.Stmt
	insPerformer *sql.Stmt
	insTag       *sql.Stmt
	insURL       *sql.Stmt
	insStashID   *sql.Stmt
	file         *sql.Stmt

	// retire holds retireOtherFiles' statements by how many files the scene
	// kept: the NOT IN list is as long as that, and nearly every scene has
	// exactly one, so a full sync prepares one statement rather than 61k.
	tx     *sql.Tx
	retire map[int]*sql.Stmt
}

func prepareUpsertStatements(ctx context.Context, tx *sql.Tx) (*upsertStatements, error) {
	prep := func(query string) (*sql.Stmt, error) { return tx.PrepareContext(ctx, query) }

	var s upsertStatements
	var err error
	for _, step := range []struct {
		dst   **sql.Stmt
		query string
	}{
		{&s.scene, `INSERT INTO scene(id, title, code, date, studio_id, studio_name,
				organized, rating100, play_count, updated_at, seen_run, gone_run)
			VALUES(?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, NULL)
			ON CONFLICT(id) DO UPDATE SET
				title = excluded.title, code = excluded.code, date = excluded.date,
				studio_id = excluded.studio_id, studio_name = excluded.studio_name,
				organized = excluded.organized, rating100 = excluded.rating100,
				play_count = excluded.play_count, updated_at = excluded.updated_at,
				seen_run = excluded.seen_run, gone_run = NULL`},
		{&s.delPerformer, `DELETE FROM scene_performer WHERE scene_id = ?`},
		{&s.delTag, `DELETE FROM scene_tag WHERE scene_id = ?`},
		{&s.delURL, `DELETE FROM scene_url WHERE scene_id = ?`},
		{&s.delStashID, `DELETE FROM scene_stash_id WHERE scene_id = ?`},
		{&s.insPerformer, `INSERT INTO scene_performer(scene_id, performer_id, name) VALUES(?, ?, ?)`},
		{&s.insTag, `INSERT INTO scene_tag(scene_id, tag_id, name) VALUES(?, ?, ?)`},
		{&s.insURL, `INSERT INTO scene_url(scene_id, url) VALUES(?, ?)`},
		{&s.insStashID, `INSERT INTO scene_stash_id(scene_id, endpoint, stash_id) VALUES(?, ?, ?)`},
		{&s.file, `INSERT INTO file(id, scene_id, path, basename, size, mod_time, width, height,
				duration, video_codec, audio_codec, frame_rate, bit_rate, is_primary,
				oshash, md5, phash, seen_run, gone_run)
			VALUES(?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, NULL)
			ON CONFLICT(id) DO UPDATE SET
				scene_id = excluded.scene_id, path = excluded.path, basename = excluded.basename,
				size = excluded.size, mod_time = excluded.mod_time, width = excluded.width,
				height = excluded.height, duration = excluded.duration,
				video_codec = excluded.video_codec, audio_codec = excluded.audio_codec,
				frame_rate = excluded.frame_rate, bit_rate = excluded.bit_rate,
				is_primary = excluded.is_primary, oshash = excluded.oshash, md5 = excluded.md5,
				phash = excluded.phash, seen_run = excluded.seen_run, gone_run = NULL`},
	} {
		*step.dst, err = prep(step.query)
		if err != nil {
			s.close()
			return nil, fmt.Errorf("ledger: preparing upsert statements: %w", err)
		}
	}
	return &s, nil
}

func (s *upsertStatements) close() {
	for _, stmt := range []*sql.Stmt{
		s.scene, s.delPerformer, s.delTag, s.delURL, s.delStashID,
		s.insPerformer, s.insTag, s.insURL, s.insStashID, s.file,
	} {
		if stmt != nil {
			_ = stmt.Close()
		}
	}
	for _, stmt := range s.retire {
		_ = stmt.Close()
	}
}

func (s *upsertStatements) upsertScene(ctx context.Context, runID int64, sc stash.Scene) error {
	studioID, studioName := "", ""
	if sc.Studio != nil {
		studioID, studioName = sc.Studio.ID, sc.Studio.Name
	}

	if _, err := s.scene.ExecContext(ctx, sc.ID, sc.Title, sc.Code, sc.Date, studioID, studioName,
		boolToInt(sc.Organized), sc.Rating100, sc.PlayCount, sc.UpdatedAt, runID); err != nil {
		return fmt.Errorf("ledger: upserting scene %s: %w", sc.ID, err)
	}

	if err := s.replaceChildren(ctx, sc); err != nil {
		return err
	}

	for i, f := range sc.Files {
		oshash := fingerprintPtr(f, "oshash")
		md5 := fingerprintPtr(f, "md5")
		phash := fingerprintPtr(f, "phash")
		if _, err := s.file.ExecContext(ctx, f.ID, sc.ID, f.Path, f.Basename, f.Size, f.ModTime,
			f.Width, f.Height, f.Duration, f.VideoCodec, f.AudioCodec, f.FrameRate, f.BitRate,
			boolToInt(i == 0), oshash, md5, phash, runID); err != nil {
			return fmt.Errorf("ledger: upserting file %s (scene %s): %w", f.ID, sc.ID, err)
		}
	}
	return s.retireOtherFiles(ctx, runID, sc)
}

// retireOtherFiles tombstones the live file rows still filed under sc that
// Stash no longer lists on it — a file deleted, replaced, or reassigned.
//
// TombstoneUnseen only runs after a full sync, and an incremental one is the
// default. Until then such a row stayed live and, when it had been the
// primary, stayed is_primary too: the scene then had two live primaries,
// every query joining on "is_primary = 1 AND gone_run IS NULL" returned it
// twice, and a second plain file made a false multifile group of it.
//
// A file that moved to another scene is safe in either order. If that scene
// was upserted first, the row already carries its scene_id and does not
// match here; if it comes later, its upsert clears the gone_run set here.
// is_primary is dropped along with gone_run so that a reader which forgets
// the gone_run filter still cannot mistake the row for the scene's primary.
func (s *upsertStatements) retireOtherFiles(ctx context.Context, runID int64, sc stash.Scene) error {
	stmt, err := s.retireStmt(ctx, len(sc.Files))
	if err != nil {
		return err
	}
	args := make([]any, 0, len(sc.Files)+2)
	args = append(args, runID, sc.ID)
	for _, f := range sc.Files {
		args = append(args, f.ID)
	}
	if _, err := stmt.ExecContext(ctx, args...); err != nil {
		return fmt.Errorf("ledger: retiring files that left scene %s: %w", sc.ID, err)
	}
	return nil
}

func (s *upsertStatements) retireStmt(ctx context.Context, kept int) (*sql.Stmt, error) {
	if stmt, ok := s.retire[kept]; ok {
		return stmt, nil
	}
	query := `UPDATE file SET gone_run = ?, is_primary = 0 WHERE scene_id = ? AND gone_run IS NULL`
	if kept > 0 {
		query += ` AND id NOT IN (?` + strings.Repeat(",?", kept-1) + `)`
	}
	stmt, err := s.tx.PrepareContext(ctx, query)
	if err != nil {
		return nil, fmt.Errorf("ledger: preparing the file retirement: %w", err)
	}
	if s.retire == nil {
		s.retire = map[int]*sql.Stmt{}
	}
	s.retire[kept] = stmt
	return stmt, nil
}

func (s *upsertStatements) replaceChildren(ctx context.Context, sc stash.Scene) error {
	if _, err := s.delPerformer.ExecContext(ctx, sc.ID); err != nil {
		return fmt.Errorf("ledger: clearing performers for scene %s: %w", sc.ID, err)
	}
	for _, p := range sc.Performers {
		if _, err := s.insPerformer.ExecContext(ctx, sc.ID, p.ID, p.Name); err != nil {
			return fmt.Errorf("ledger: adding performer to scene %s: %w", sc.ID, err)
		}
	}

	if _, err := s.delTag.ExecContext(ctx, sc.ID); err != nil {
		return fmt.Errorf("ledger: clearing tags for scene %s: %w", sc.ID, err)
	}
	for _, t := range sc.Tags {
		if _, err := s.insTag.ExecContext(ctx, sc.ID, t.ID, t.Name); err != nil {
			return fmt.Errorf("ledger: adding tag to scene %s: %w", sc.ID, err)
		}
	}

	if _, err := s.delURL.ExecContext(ctx, sc.ID); err != nil {
		return fmt.Errorf("ledger: clearing urls for scene %s: %w", sc.ID, err)
	}
	for _, u := range sc.URLs {
		if _, err := s.insURL.ExecContext(ctx, sc.ID, u); err != nil {
			return fmt.Errorf("ledger: adding url to scene %s: %w", sc.ID, err)
		}
	}

	if _, err := s.delStashID.ExecContext(ctx, sc.ID); err != nil {
		return fmt.Errorf("ledger: clearing stash_ids for scene %s: %w", sc.ID, err)
	}
	for _, id := range sc.StashIDs {
		if _, err := s.insStashID.ExecContext(ctx, sc.ID, id.Endpoint, id.ID); err != nil {
			return fmt.Errorf("ledger: adding stash_id to scene %s: %w", sc.ID, err)
		}
	}
	return nil
}

// TombstoneUnseen marks scenes and files with seen_run < runID as gone.
// Only meaningful after a full sync.
func (l *Ledger) TombstoneUnseen(ctx context.Context, runID int64) (scenes, files int, err error) {
	sceneRes, err := l.db.ExecContext(ctx,
		`UPDATE scene SET gone_run = ? WHERE seen_run < ? AND gone_run IS NULL`, runID, runID)
	if err != nil {
		return 0, 0, fmt.Errorf("ledger: tombstoning scenes: %w", err)
	}
	sceneCount, err := sceneRes.RowsAffected()
	if err != nil {
		return 0, 0, fmt.Errorf("ledger: counting tombstoned scenes: %w", err)
	}

	fileRes, err := l.db.ExecContext(ctx,
		`UPDATE file SET gone_run = ? WHERE seen_run < ? AND gone_run IS NULL`, runID, runID)
	if err != nil {
		return 0, 0, fmt.Errorf("ledger: tombstoning files: %w", err)
	}
	fileCount, err := fileRes.RowsAffected()
	if err != nil {
		return 0, 0, fmt.Errorf("ledger: counting tombstoned files: %w", err)
	}

	return int(sceneCount), int(fileCount), nil
}

// SceneFile is one live file attached to a scene — what the multifile
// generator compares, first to decide whether the scene's files are the same
// bytes at all, then to pick which one survives.
type SceneFile struct {
	ID       string
	Path     string
	Basename string
	Size     int64
	// Oshash and MD5 are empty when Stash reported none for the file. md5 is
	// only there when the server has calculateMD5 on.
	Oshash string
	MD5    string
	// Duration is 0 for a file Stash never probed.
	Duration float64
}

// MultiFileScenes returns, for every live scene with more than one live
// file, that scene's files with the fingerprints the ledger holds for each.
//
// Sharing a scene does not make files byte-equivalent. Stash attaches a
// re-detected file to an existing scene by oshash/md5 at scan time
// (REBUILD.md §1.5, "Known Stash behaviours"), and those are copies; but
// sceneMerge and sceneAssignFile put whatever files they are given on one
// scene, and those are different encodes as often as not. The fingerprints
// are here so the caller can tell the two apart.
func (l *Ledger) MultiFileScenes(ctx context.Context) (map[string][]SceneFile, error) {
	rows, err := l.db.QueryContext(ctx, `
		SELECT scene_id, id, path, basename, size, oshash, md5, duration
		FROM file
		WHERE gone_run IS NULL AND scene_id IN (
			SELECT scene_id FROM file WHERE gone_run IS NULL GROUP BY scene_id HAVING COUNT(*) > 1
		)
		ORDER BY scene_id, id`)
	if err != nil {
		return nil, fmt.Errorf("ledger: querying multi-file scenes: %w", err)
	}
	defer func() { _ = rows.Close() }()

	out := map[string][]SceneFile{}
	for rows.Next() {
		var sceneID string
		var f SceneFile
		var oshash, md5 sql.NullString
		if err := rows.Scan(&sceneID, &f.ID, &f.Path, &f.Basename, &f.Size, &oshash, &md5, &f.Duration); err != nil {
			return nil, fmt.Errorf("ledger: scanning multi-file scene row: %w", err)
		}
		f.Oshash, f.MD5 = oshash.String, md5.String
		out[sceneID] = append(out[sceneID], f)
	}
	return out, rows.Err()
}

// SceneSignals is one live scene's identity for the filename and title_date
// generators: its own title/date/studio plus its primary file's basename,
// oshash, duration and size.
type SceneSignals struct {
	SceneID  string
	Title    string
	Date     string
	StudioID string
	Basename string
	Path     string
	Oshash   string
	Duration float64
	Size     int64
}

// LiveSceneSignals returns SceneSignals for every live scene with a live
// primary file, in scene id order.
func (l *Ledger) LiveSceneSignals(ctx context.Context) ([]SceneSignals, error) {
	rows, err := l.db.QueryContext(ctx, `
		SELECT s.id, s.title, s.date, s.studio_id, f.basename, f.path, f.oshash, f.duration, f.size
		FROM scene s
		JOIN file f ON f.scene_id = s.id AND f.is_primary = 1 AND f.gone_run IS NULL
		WHERE s.gone_run IS NULL
		ORDER BY s.id`)
	if err != nil {
		return nil, fmt.Errorf("ledger: querying live scene signals: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var out []SceneSignals
	for rows.Next() {
		var sig SceneSignals
		var oshash sql.NullString
		if err := rows.Scan(&sig.SceneID, &sig.Title, &sig.Date, &sig.StudioID,
			&sig.Basename, &sig.Path, &oshash, &sig.Duration, &sig.Size); err != nil {
			return nil, fmt.Errorf("ledger: scanning live scene signal row: %w", err)
		}
		sig.Oshash = oshash.String
		out = append(out, sig)
	}
	return out, rows.Err()
}

// SceneNames returns, for every live scene that has any, the names a store
// may put in front of its title: the studio's and each performer's.
func (l *Ledger) SceneNames(ctx context.Context) (map[string][]string, error) {
	rows, err := l.db.QueryContext(ctx, `
		SELECT id, studio_name FROM scene WHERE gone_run IS NULL AND studio_name != ''
		UNION ALL
		SELECT p.scene_id, p.name FROM scene_performer p
		JOIN scene s ON s.id = p.scene_id AND s.gone_run IS NULL
		WHERE p.name != ''`)
	if err != nil {
		return nil, fmt.Errorf("ledger: querying scene names: %w", err)
	}
	defer func() { _ = rows.Close() }()
	out := map[string][]string{}
	for rows.Next() {
		var id, name string
		if err := rows.Scan(&id, &name); err != nil {
			return nil, fmt.Errorf("ledger: scanning scene name row: %w", err)
		}
		out[id] = append(out[id], name)
	}
	return out, rows.Err()
}

func boolToInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

func fingerprintPtr(f stash.File, kind string) *string {
	if v, ok := f.Fingerprint(kind); ok {
		return &v
	}
	return nil
}

// SetFilePath records where a file is now after custodian moved it, so the
// next plan starts from there instead of from the path a sync last saw.
func (l *Ledger) SetFilePath(ctx context.Context, fileID, p string) error {
	_, err := l.db.ExecContext(ctx, `UPDATE file SET path = ?, basename = ? WHERE id = ?`, p, path.Base(p), fileID)
	if err != nil {
		return fmt.Errorf("ledger: setting the path of file %s: %w", fileID, err)
	}
	return nil
}

// OtherLiveFileAt reports whether a live file other than fileID is recorded at p.
func (l *Ledger) OtherLiveFileAt(ctx context.Context, p, fileID string) (bool, error) {
	var n int
	if err := l.db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM file WHERE path = ? AND id <> ? AND gone_run IS NULL`, p, fileID).Scan(&n); err != nil {
		return false, fmt.Errorf("ledger: looking for a file at %s: %w", p, err)
	}
	return n > 0, nil
}

// PendingSidecar is a subtitle `file` has yet to settle beside its video.
type PendingSidecar struct {
	FileID, Src, Suffix, Note string
	// Path and Size are the file's as the ledger has them; the subtitle
	// belongs beside Path.
	Path string
	Size int64
}

// AddPendingSidecar records a subtitle move before it is attempted.
func (l *Ledger) AddPendingSidecar(ctx context.Context, p PendingSidecar) error {
	_, err := l.db.ExecContext(ctx, `INSERT INTO pending_sidecar(file_id, src, suffix, note) VALUES(?, ?, ?, ?)
		ON CONFLICT(file_id, src) DO UPDATE SET suffix = excluded.suffix, note = excluded.note`,
		p.FileID, p.Src, p.Suffix, p.Note)
	if err != nil {
		return fmt.Errorf("ledger: recording pending subtitle %s: %w", p.Src, err)
	}
	return nil
}

// NotePendingSidecar records why a pending subtitle is still pending.
func (l *Ledger) NotePendingSidecar(ctx context.Context, p PendingSidecar) error {
	_, err := l.db.ExecContext(ctx, `INSERT INTO pending_sidecar (file_id, src, suffix, note) VALUES (?, ?, ?, ?)
		ON CONFLICT (file_id, src) DO UPDATE SET note = excluded.note`, p.FileID, p.Src, p.Suffix, p.Note)
	return err
}

// DeletePendingSidecar clears a subtitle that has been settled.
func (l *Ledger) DeletePendingSidecar(ctx context.Context, fileID, src string) error {
	if _, err := l.db.ExecContext(ctx, `DELETE FROM pending_sidecar WHERE file_id = ? AND src = ?`, fileID, src); err != nil {
		return fmt.Errorf("ledger: clearing pending subtitle %s: %w", src, err)
	}
	return nil
}

// PendingSidecars lists the pending subtitles of live files, with each
// file's current path.
func (l *Ledger) PendingSidecars(ctx context.Context) ([]PendingSidecar, error) {
	rows, err := l.db.QueryContext(ctx, `SELECT p.file_id, p.src, p.suffix, p.note, f.path, f.size
		FROM pending_sidecar p JOIN file f ON f.id = p.file_id AND f.gone_run IS NULL ORDER BY p.file_id, p.src`)
	if err != nil {
		return nil, fmt.Errorf("ledger: listing pending subtitles: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var out []PendingSidecar
	for rows.Next() {
		var p PendingSidecar
		if err := rows.Scan(&p.FileID, &p.Src, &p.Suffix, &p.Note, &p.Path, &p.Size); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// PendingSidecarsOfGoneFiles lists pending subtitles whose file has left the
// library: nothing will bring them anywhere, so they are reported and dropped.
func (l *Ledger) PendingSidecarsOfGoneFiles(ctx context.Context) ([]PendingSidecar, error) {
	rows, err := l.db.QueryContext(ctx, `SELECT p.file_id, p.src, p.suffix, p.note FROM pending_sidecar p
		WHERE NOT EXISTS (SELECT 1 FROM file f WHERE f.id = p.file_id AND f.gone_run IS NULL) ORDER BY p.file_id, p.src`)
	if err != nil {
		return nil, fmt.Errorf("ledger: listing pending subtitles of gone files: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var out []PendingSidecar
	for rows.Next() {
		var p PendingSidecar
		if err := rows.Scan(&p.FileID, &p.Src, &p.Suffix, &p.Note); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}
