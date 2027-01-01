package ledger

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"time"
)

// EntryPerson is a performer as a stash-box entry lists them.
type EntryPerson struct {
	ID      string   `json:"id"`
	Name    string   `json:"name"`
	Gender  string   `json:"gender,omitempty"`
	Aliases []string `json:"aliases,omitempty"`
	// LocalID is the library's performer, where the server matched one.
	LocalID string `json:"local,omitempty"`
}

// EntryLength is a length other people's copies of an entry have.
type EntryLength struct {
	Seconds     int `json:"s"`
	Submissions int `json:"n"`
}

// Entry is what a stash-box said about a linked scene.
type Entry struct {
	SceneID, Endpoint, EntryID string
	// Found is false when the box did not give the linked entry back. Title is
	// then what it knows the file as instead, "" when nothing.
	Found            bool
	Title, Date      string
	Duration         float64
	StudioID, Studio string
	ParentID, Parent string // the studio's
	Performers       []EntryPerson
	Lengths          []EntryLength
	AskedAt          string
}

// PutEntry stores an answer in place of the scene's earlier one from that box.
func (l *Ledger) PutEntry(ctx context.Context, e Entry) error {
	people, err := json.Marshal(e.Performers)
	if err != nil {
		return err
	}
	lengths, err := json.Marshal(e.Lengths)
	if err != nil {
		return err
	}
	if e.AskedAt == "" {
		e.AskedAt = now()
	}
	_, err = l.db.ExecContext(ctx, `INSERT OR REPLACE INTO entry
		(scene_id, endpoint, entry_id, found, title, date, duration, studio_id, studio, parent_id, parent, performers, lengths, asked_at)
		VALUES(?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		e.SceneID, e.Endpoint, e.EntryID, e.Found, e.Title, e.Date, e.Duration, e.StudioID, e.Studio,
		e.ParentID, e.Parent, string(people), string(lengths), e.AskedAt)
	if err != nil {
		return fmt.Errorf("ledger: storing the entry of scene %s: %w", e.SceneID, err)
	}
	return nil
}

func now() string { return time.Now().UTC().Format(time.RFC3339) }

// Entries returns the answers that still describe their scene, by scene id:
// those asked for a stash_id the scene carries on that endpoint now.
// Of all scenes, or of those given.
func (l *Ledger) Entries(ctx context.Context, sceneIDs ...string) (map[string][]Entry, error) {
	where, args := "", []any(nil)
	if len(sceneIDs) > 0 {
		in, ids := inClause(sceneIDs)
		where, args = " WHERE e.scene_id IN ("+in+")", ids
	}
	rows, err := l.db.QueryContext(ctx, `
		SELECT e.scene_id, e.endpoint, e.entry_id, e.found, e.title, e.date, e.duration,
		       e.studio_id, e.studio, e.parent_id, e.parent, e.performers, e.lengths, e.asked_at
		FROM entry e
		JOIN scene_stash_id x ON x.scene_id = e.scene_id AND x.endpoint = e.endpoint AND x.stash_id = e.entry_id`+where+`
		ORDER BY e.scene_id, e.endpoint`, args...)
	if err != nil {
		return nil, fmt.Errorf("ledger: reading entries: %w", err)
	}
	defer func() { _ = rows.Close() }()
	out := map[string][]Entry{}
	for rows.Next() {
		var e Entry
		var people, lengths string
		if err := rows.Scan(&e.SceneID, &e.Endpoint, &e.EntryID, &e.Found, &e.Title, &e.Date, &e.Duration,
			&e.StudioID, &e.Studio, &e.ParentID, &e.Parent, &people, &lengths, &e.AskedAt); err != nil {
			return nil, fmt.Errorf("ledger: reading an entry: %w", err)
		}
		if err := json.Unmarshal([]byte(people), &e.Performers); err != nil {
			return nil, fmt.Errorf("ledger: entry of scene %s: %w", e.SceneID, err)
		}
		if err := json.Unmarshal([]byte(lengths), &e.Lengths); err != nil {
			return nil, fmt.Errorf("ledger: entry of scene %s: %w", e.SceneID, err)
		}
		out[e.SceneID] = append(out[e.SceneID], e)
	}
	return out, rows.Err()
}

// ScenesWithoutEntry lists the live scenes linked on endpoint that it has not
// been asked about for the stash_id they carry, or not since before.
func (l *Ledger) ScenesWithoutEntry(ctx context.Context, endpoint, before string) ([]string, error) {
	rows, err := l.db.QueryContext(ctx, `
		SELECT DISTINCT x.scene_id FROM scene_stash_id x
		JOIN scene s ON s.id = x.scene_id AND s.gone_run IS NULL
		WHERE x.endpoint = ? AND NOT EXISTS (
			SELECT 1 FROM entry e WHERE e.scene_id = x.scene_id AND e.endpoint = x.endpoint
			  AND e.entry_id = x.stash_id AND e.asked_at >= ?)
		ORDER BY CAST(x.scene_id AS INTEGER), x.scene_id`, endpoint, before)
	if err != nil {
		return nil, fmt.Errorf("ledger: listing linked scenes: %w", err)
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

// AuditPerson is a performer on a scene.
type AuditPerson struct{ ID, Name string }

// AuditFile is a live file of a scene.
type AuditFile struct {
	ID, Path, ModTime, Oshash string
	Size                      int64
	Duration                  float64
	Primary                   bool
}

// AuditScene is a live scene with all `audit` looks at.
type AuditScene struct {
	ID, Title, Date, StudioID, Studio string
	Performers                        []AuditPerson
	StashIDs                          []StashIDRef
	Files                             []AuditFile // the primary one first
}

// Subject names the scene in audit_ok: its primary file's oshash, which
// outlives a rescan, else its id.
func (s AuditScene) Subject() string {
	if len(s.Files) > 0 {
		return SceneToken(s.ID, s.Files[0].Oshash)
	}
	return SceneToken(s.ID, "")
}

// AuditScenes reads every live scene, in id order.
func (l *Ledger) AuditScenes(ctx context.Context) ([]AuditScene, error) {
	var out []AuditScene
	at := map[string]int{}
	err := l.each(ctx, `SELECT id, title, date, studio_id, studio_name FROM scene
		WHERE gone_run IS NULL ORDER BY CAST(id AS INTEGER), id`, func(rows *sql.Rows) error {
		var s AuditScene
		if err := rows.Scan(&s.ID, &s.Title, &s.Date, &s.StudioID, &s.Studio); err != nil {
			return err
		}
		at[s.ID] = len(out)
		out = append(out, s)
		return nil
	})
	if err != nil {
		return nil, err
	}
	err = l.each(ctx, `SELECT scene_id, performer_id, name FROM scene_performer`, func(rows *sql.Rows) error {
		var id string
		var p AuditPerson
		if err := rows.Scan(&id, &p.ID, &p.Name); err != nil {
			return err
		}
		if i, ok := at[id]; ok {
			out[i].Performers = append(out[i].Performers, p)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	err = l.each(ctx, `SELECT scene_id, endpoint, stash_id FROM scene_stash_id`, func(rows *sql.Rows) error {
		var id string
		var r StashIDRef
		if err := rows.Scan(&id, &r.Endpoint, &r.StashID); err != nil {
			return err
		}
		if i, ok := at[id]; ok {
			out[i].StashIDs = append(out[i].StashIDs, r)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	err = l.each(ctx, `SELECT scene_id, id, path, size, mod_time, duration, COALESCE(oshash, ''), is_primary
		FROM file WHERE gone_run IS NULL ORDER BY is_primary DESC, path`, func(rows *sql.Rows) error {
		var id string
		var f AuditFile
		if err := rows.Scan(&id, &f.ID, &f.Path, &f.Size, &f.ModTime, &f.Duration, &f.Oshash, &f.Primary); err != nil {
			return err
		}
		if i, ok := at[id]; ok {
			out[i].Files = append(out[i].Files, f)
		}
		return nil
	})
	return out, err
}

func (l *Ledger) each(ctx context.Context, query string, row func(*sql.Rows) error, args ...any) error {
	rows, err := l.db.QueryContext(ctx, query, args...)
	if err != nil {
		return fmt.Errorf("ledger: reading for the audit: %w", err)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		if err := row(rows); err != nil {
			return fmt.Errorf("ledger: reading for the audit: %w", err)
		}
	}
	return rows.Err()
}

// Results of a file check.
const (
	FileOK      = "ok"
	FileDamaged = "damaged"
	FileUnknown = "unknown" // a kind of file, or a file, the check cannot judge
)

// FileCheck is the outcome of a damage check.
type FileCheck struct {
	FileID    string
	Full      bool
	Size      int64
	ModTime   string
	Result    string
	Detail    string
	CheckedAt string
}

// PutFileCheck stores an outcome in place of the file's earlier one.
func (l *Ledger) PutFileCheck(ctx context.Context, c FileCheck) error {
	if c.CheckedAt == "" {
		c.CheckedAt = now()
	}
	_, err := l.db.ExecContext(ctx, `INSERT OR REPLACE INTO file_check
		(file_id, full, size, mod_time, result, detail, checked_at) VALUES(?, ?, ?, ?, ?, ?, ?)`,
		c.FileID, c.Full, c.Size, c.ModTime, c.Result, c.Detail, c.CheckedAt)
	if err != nil {
		return fmt.Errorf("ledger: storing a file check: %w", err)
	}
	return nil
}

// FileChecks returns the outcomes that still hold, by file id: those of files
// with the size and date they had then. A full check comes before a quick one.
func (l *Ledger) FileChecks(ctx context.Context) (map[string][]FileCheck, error) {
	out := map[string][]FileCheck{}
	err := l.each(ctx, `SELECT c.file_id, c.full, c.size, c.mod_time, c.result, c.detail, c.checked_at
		FROM file_check c JOIN file f ON f.id = c.file_id AND f.gone_run IS NULL
		WHERE f.size = c.size AND f.mod_time = c.mod_time ORDER BY c.full DESC`, func(rows *sql.Rows) error {
		var c FileCheck
		if err := rows.Scan(&c.FileID, &c.Full, &c.Size, &c.ModTime, &c.Result, &c.Detail, &c.CheckedAt); err != nil {
			return err
		}
		out[c.FileID] = append(out[c.FileID], c)
		return nil
	})
	return out, err
}

// AuditOK is a finding the user has called right.
type AuditOK struct {
	Subject, Check, Facts string
	// Label is how the finding read, for the list.
	Label     string
	DecidedAt string
}

// PutAuditOK records one.
func (l *Ledger) PutAuditOK(ctx context.Context, o AuditOK) error {
	if o.DecidedAt == "" {
		o.DecidedAt = now()
	}
	_, err := l.db.ExecContext(ctx, `INSERT OR REPLACE INTO audit_ok(subject, name, facts, label, decided_at)
		VALUES(?, ?, ?, ?, ?)`, o.Subject, o.Check, o.Facts, o.Label, o.DecidedAt)
	if err != nil {
		return fmt.Errorf("ledger: settling a finding: %w", err)
	}
	return nil
}

// DeleteAuditOK takes one back, and reports whether it was there.
func (l *Ledger) DeleteAuditOK(ctx context.Context, o AuditOK) (bool, error) {
	res, err := l.db.ExecContext(ctx, `DELETE FROM audit_ok WHERE subject = ? AND name = ? AND facts = ?`, o.Subject, o.Check, o.Facts)
	if err != nil {
		return false, fmt.Errorf("ledger: taking back a settled finding: %w", err)
	}
	n, err := res.RowsAffected()
	return n > 0, err
}

// AuditOKs lists them, newest first.
func (l *Ledger) AuditOKs(ctx context.Context) ([]AuditOK, error) {
	var out []AuditOK
	err := l.each(ctx, `SELECT subject, name, facts, label, decided_at FROM audit_ok
		ORDER BY decided_at DESC, label`, func(rows *sql.Rows) error {
		var o AuditOK
		if err := rows.Scan(&o.Subject, &o.Check, &o.Facts, &o.Label, &o.DecidedAt); err != nil {
			return err
		}
		out = append(out, o)
		return nil
	})
	return out, err
}
