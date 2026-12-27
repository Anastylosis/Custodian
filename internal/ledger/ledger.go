// Package ledger is the SQLite mirror of a Stash library: scene and file
// state, run history, operator decisions and the mutation log. Rows are
// never deleted — a gone scene or file is tombstoned, not removed. The one
// exception is canonical, a cache of what outside authorities said rather
// than a record of the library (see DeleteCanonicals).
package ledger

import (
	"context"
	"database/sql"
	_ "embed"
	"errors"
	"fmt"
	"os"
	"regexp"
	"strings"
	"time"

	// Registers the "sqlite" driver; Open dials it by name.
	_ "modernc.org/sqlite"
)

//go:embed schema.sql
var schemaSQL string

// schemaTableList and schemaTableCount name every table schema.sql creates,
// so one added without a version bump is still created.
var schemaTableList, schemaTableCount = func() (string, int) {
	names := regexp.MustCompile(`(?i)CREATE TABLE IF NOT EXISTS (\w+)`).FindAllStringSubmatch(schemaSQL, -1)
	quoted := make([]string, len(names))
	for i, m := range names {
		quoted[i] = "'" + m[1] + "'"
	}
	return strings.Join(quoted, ", "), len(names)
}()

// URIPath escapes what a file: URI would read as its query or fragment.
func URIPath(path string) string { return uriEscaper.Replace(path) }

var uriEscaper = strings.NewReplacer("%", "%25", "?", "%3f", "#", "%23")

// schemaTables is schema.sql without its pragmas, which cannot run inside a
// transaction.
var schemaTables = regexp.MustCompile(`(?mi)^PRAGMA [^;]*;\s*$`).ReplaceAllString(schemaSQL, "")

// currentSchemaVersion is the schema version this build knows how to apply.
const currentSchemaVersion = 12

// Ledger wraps a database/sql connection to the ledger's SQLite file.
type Ledger struct {
	db *sql.DB
	// reader is an open without the run lock: it leaves upgrade seeding to
	// a locked writer.
	reader bool
}

// Open opens (or creates) the ledger at path and applies the embedded
// schema. Idempotent — calling Open twice on the same file is fine.
func Open(path string) (*Ledger, error) { return open(path, false) }

func open(path string, reader bool) (*Ledger, error) {
	if err := refuseForeign(path); err != nil {
		return nil, err
	}
	dsn := "file:" + URIPath(path) + "?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)&_pragma=foreign_keys(on)"
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("ledger: opening sqlite at %s: %w", path, err)
	}
	// modernc/sqlite is happiest with one writer; cap to keep behavior obvious.
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)

	l := &Ledger{db: db, reader: reader}
	// A reader opens without the run lock, so two first opens or upgrades can
	// meet; the loser finds the work done on a later try.
	for try := 0; ; try++ {
		err = l.applySchema(context.Background())
		if err == nil {
			return l, nil
		}
		if try == 4 || !transient(err) {
			_ = db.Close()
			return nil, err
		}
		time.Sleep(time.Duration(200*(try+1)) * time.Millisecond)
	}
}

// Close closes the underlying database.
func (l *Ledger) Close() error {
	return l.db.Close()
}

// DB returns the raw *sql.DB. Exposed for tests and ad-hoc queries;
// production code should use the typed methods on Ledger.
func (l *Ledger) DB() *sql.DB {
	return l.db
}

// ErrNotALedger refuses a database that holds tables but not a ledger's.
var ErrNotALedger = errors.New("ledger: this is not a custodian ledger (it has tables, none of them a ledger's) — nothing was changed; check --ledger")

// refuseForeign reads an existing file, with no pragmas, before the WAL pragma or
// schema.sql can touch it: one with tables but none of a ledger's is someone
// else's database, such as the pre-rebuild custodian.sqlite.
func refuseForeign(path string) error {
	if fi, err := os.Stat(path); err != nil || fi.Size() == 0 {
		return nil
	}
	db, err := sql.Open("sqlite", "file:"+URIPath(path)+"?_pragma=busy_timeout(5000)") // no journal pragma: a read changes nothing
	if err != nil {
		return fmt.Errorf("ledger: opening sqlite at %s: %w", path, err)
	}
	defer func() { _ = db.Close() }()
	var tables, ours int
	if err := db.QueryRow(
		`SELECT COUNT(*), COUNT(*) FILTER (WHERE name IN ('scene', 'candidate_group'))
		 FROM sqlite_master WHERE type = 'table' AND name NOT LIKE 'sqlite_%'`).Scan(&tables, &ours); err != nil {
		return fmt.Errorf("ledger: reading the tables of %s: %w", path, err)
	}
	if tables > 0 && ours == 0 {
		return fmt.Errorf("%w: %s", ErrNotALedger, path)
	}
	return nil
}

func (l *Ledger) createTables(ctx context.Context) error {
	if _, err := l.db.ExecContext(ctx, "BEGIN IMMEDIATE"); err != nil {
		return fmt.Errorf("ledger: applying schema: %w", err)
	}
	if _, err := l.db.ExecContext(ctx, schemaTables); err != nil {
		_, _ = l.db.ExecContext(ctx, "ROLLBACK")
		return fmt.Errorf("ledger: applying schema: %w", err)
	}
	if _, err := l.db.ExecContext(ctx, "COMMIT"); err != nil {
		_, _ = l.db.ExecContext(ctx, "ROLLBACK")
		return fmt.Errorf("ledger: applying schema: %w", err)
	}
	return nil
}

// applySchema runs the embedded schema.sql, which is always the latest
// shape for tables that don't exist yet, then migrates any column an older
// database is missing and stamps schema_version.
func (l *Ledger) applySchema(ctx context.Context) error {
	// One transaction, so a concurrent first open never sees half a ledger
	// (refuseForeign would call it someone else's). The DSN sets the pragmas.
	// A current ledger takes no write lock: a reader opens beside a writer.
	var have, tables int
	_ = l.db.QueryRowContext(ctx, `SELECT MAX(version) FROM schema_version`).Scan(&have)
	_ = l.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM sqlite_master WHERE type = 'table' AND name IN (`+schemaTableList+`)`).Scan(&tables)
	if have < currentSchemaVersion || tables < schemaTableCount {
		if err := l.createTables(ctx); err != nil {
			return err
		}
	}

	var current int
	if err := l.db.QueryRowContext(ctx, `SELECT COALESCE(MAX(version), 0) FROM schema_version`).Scan(&current); err != nil {
		return fmt.Errorf("ledger: reading schema_version: %w", err)
	}

	if current < 3 {
		if err := l.addColumnIfMissing(ctx, "candidate_group", "keeper", "TEXT"); err != nil {
			return err
		}
	}

	if current < 4 {
		if err := l.addColumnIfMissing(ctx, "candidate_group", "applied_run", "INTEGER"); err != nil {
			return err
		}
		if err := l.addColumnIfMissing(ctx, "mutation_log", "ok", "INTEGER"); err != nil {
			return err
		}
	}

	if current < 6 {
		if err := l.addColumnIfMissing(ctx, "canonical", "release_date", "TEXT NOT NULL DEFAULT ''"); err != nil {
			return err
		}
		if err := l.addColumnIfMissing(ctx, "canonical", "richness", "INTEGER NOT NULL DEFAULT 0"); err != nil {
			return err
		}
	}

	if current < 7 {
		if err := l.migrateRunHighWater(ctx); err != nil {
			return err
		}
	}

	if current < 8 {
		// No backfill from scene_stash_id: that would assert the very thing
		// the column exists to check. A row from before it has an empty key
		// and reads as unknown until `canon` fetches it again.
		if err := l.addColumnIfMissing(ctx, "canonical", "lookup_key", "TEXT NOT NULL DEFAULT ''"); err != nil {
			return err
		}
	}

	if current < 9 {
		if err := l.migrateDecisionPairs(ctx); err != nil {
			return err
		}
	}

	// Development builds stamped v10 and v11 with other cut_suspect shapes,
	// and may have lifted marks this one keeps, so the shape is checked on
	// every open: rebuild, then seed again (idempotent, so an interrupted
	// upgrade just repeats it).
	rebuilt, err := l.rebuildCutTable(ctx)
	if err != nil {
		return err
	}
	// The rebuild leaves a marker its own transaction commits, so a seed the
	// process did not live to run is run on the next open.
	var todo int
	if err := l.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM upgrade_todo WHERE name = 'seed_cuts'`).Scan(&todo); err != nil {
		return fmt.Errorf("ledger: reading upgrade_todo: %w", err)
	}
	switch {
	case (current < 11 || rebuilt) && l.reader:
		// Seeding under no lock could race a writer's `groups complete`:
		// left to the next locked run.
		if _, err := l.db.ExecContext(ctx, `INSERT OR IGNORE INTO upgrade_todo(name) VALUES ('seed_cuts')`); err != nil {
			return fmt.Errorf("ledger: noting upgrade_todo: %w", err)
		}
	case (current < 11 || rebuilt || todo > 0) && !l.reader:
		if err := l.seedCuts(ctx); err != nil {
			return err
		}
		if _, err := l.db.ExecContext(ctx, `DELETE FROM upgrade_todo WHERE name = 'seed_cuts'`); err != nil {
			return fmt.Errorf("ledger: clearing upgrade_todo: %w", err)
		}
	}

	if current >= currentSchemaVersion {
		return nil
	}
	if _, err := l.db.ExecContext(ctx, `INSERT INTO schema_version(version) VALUES(?)`, currentSchemaVersion); err != nil {
		return fmt.Errorf("ledger: recording schema_version=%d: %w", currentSchemaVersion, err)
	}
	return nil
}

// addColumnIfMissing ALTERs table to add column with the given type
// declaration, unless PRAGMA table_info already reports it — schema.sql's
// CREATE TABLE IF NOT EXISTS never adds a column to a table that already
// exists, so a new column on an old table needs this instead.
func (l *Ledger) addColumnIfMissing(ctx context.Context, table, column, decl string) error {
	rows, err := l.db.QueryContext(ctx, fmt.Sprintf(`PRAGMA table_info(%s)`, table))
	if err != nil {
		return fmt.Errorf("ledger: reading %s columns: %w", table, err)
	}
	found := false
	for rows.Next() {
		var cid int
		var name, ctype string
		var notNull, pk int
		var dflt sql.NullString
		if err := rows.Scan(&cid, &name, &ctype, &notNull, &dflt, &pk); err != nil {
			_ = rows.Close()
			return fmt.Errorf("ledger: scanning %s column info: %w", table, err)
		}
		if name == column {
			found = true
		}
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return fmt.Errorf("ledger: reading %s column info: %w", table, err)
	}
	_ = rows.Close()
	if found {
		return nil
	}
	if _, err := l.db.ExecContext(ctx, fmt.Sprintf(`ALTER TABLE %s ADD COLUMN %s %s`, table, column, decl)); err != nil {
		return fmt.Errorf("ledger: adding %s.%s: %w", table, column, err)
	}
	return nil
}

// migrateRunHighWater adds run.high_water and, on a ledger that predates
// it, marks the syncs that finished cleanly as complete with an EMPTY mark.
//
// No mark is invented for them: the old mark was MAX(scene.updated_at), which
// a failed sync anywhere in the ledger's history may already have pushed past
// scenes it never fetched, so the first sync after the upgrade has to be a
// full one. The empty mark only keeps that sync from being reported as
// following a failure. A legacy sync is known to have finished cleanly by
// its notes — mirror wrote the error there, and nothing or the tombstone
// count otherwise.
func (l *Ledger) migrateRunHighWater(ctx context.Context) error {
	if err := l.addColumnIfMissing(ctx, "run", "high_water", "TEXT"); err != nil {
		return err
	}
	if _, err := l.db.ExecContext(ctx,
		`UPDATE run SET high_water = ''
		 WHERE high_water IS NULL AND kind IN ('full', 'incremental')
		   AND finished_at IS NOT NULL AND (notes = '' OR notes LIKE 'tombstoned %')`); err != nil {
		return fmt.Errorf("ledger: backfilling run.high_water: %w", err)
	}
	return nil
}

// transient is an applySchema error another process's open can cause: the
// file busy, or the version it stamped first.
func transient(err error) bool {
	m := err.Error()
	return strings.Contains(m, "locked") || strings.Contains(m, "busy") || strings.Contains(m, "BUSY") ||
		strings.Contains(m, "UNIQUE constraint failed: schema_version")
}

// OpenForReading opens the ledger like Open, but leaves any write an upgrade
// needs (seeding cut marks) to a locked writer, and where it cannot be
// written at all (a read-only folder or mount, or another user's file) opens
// it read-only. Such a copy must already be at this build's schema.
func OpenForReading(path string) (*Ledger, error) {
	// A ledger this user cannot write is never opened the ordinary way: that
	// leaves -wal and -shm owned by the reader, which its owner then cannot
	// write.
	if writable(path) {
		l, err := open(path, true)
		if err == nil || !readOnlyErr(err) {
			return l, err
		}
	}
	wal, walErr := os.Stat(path + "-wal")
	_, shmErr := os.Stat(path + "-shm")
	var dsn string
	switch {
	case walErr != nil || wal.Size() == 0:
		dsn = "file:" + URIPath(path) + "?mode=ro&immutable=1" // nothing in a WAL to miss
	case shmErr == nil:
		dsn = "file:" + URIPath(path) + "?mode=ro"
	default:
		return nil, fmt.Errorf("ledger: %s cannot be written and has a write-ahead log but no -shm: open it once as its owner", path)
	}
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("ledger: opening %s read-only: %w", path, err)
	}
	db.SetMaxOpenConns(1)
	var v int
	if err := db.QueryRow(`SELECT COALESCE(MAX(version), 0) FROM schema_version`).Scan(&v); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("ledger: reading %s read-only: %w", path, err)
	}
	if v < currentSchemaVersion {
		_ = db.Close()
		return nil, fmt.Errorf("ledger: %s is read-only here and its schema (v%d) is older than this build's: open it once where it can be written", path, v)
	}
	return &Ledger{db: db}, nil
}

// ErrOldLedger is a file OpenNoUpgrade will not read: an empty one, or a
// ledger at an older schema than this build's.
var ErrOldLedger = errors.New("ledger: not at this build's schema")

// OpenNoUpgrade opens a ledger for reading and leaves its contents alone
// whatever they are, where OpenForReading would upgrade or fill it. For a
// reader nobody started for the purpose, such as an AI's call, which must not
// change the schema beside a command that holds the run lock.
func OpenNoUpgrade(path string) (*Ledger, error) {
	if fi, err := os.Stat(path); err != nil {
		return nil, fmt.Errorf("ledger: %w", err)
	} else if fi.Size() == 0 {
		return nil, ErrOldLedger
	}
	if err := refuseForeign(path); err != nil {
		return nil, err
	}
	if !writable(path) {
		return OpenForReading(path) // cannot write there, and checks the version
	}
	// Not mode=ro, which cannot read a write-ahead log whose -shm is gone.
	db, err := sql.Open("sqlite", "file:"+URIPath(path)+"?mode=rw&_pragma=busy_timeout(5000)&_pragma=query_only(on)")
	if err != nil {
		return nil, fmt.Errorf("ledger: opening %s: %w", path, err)
	}
	db.SetMaxOpenConns(1)
	var v, tables int
	err = db.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE type = 'table' AND name IN (` + schemaTableList + `)`).Scan(&tables)
	if err == nil && tables == schemaTableCount {
		err = db.QueryRow(`SELECT COALESCE(MAX(version), 0) FROM schema_version`).Scan(&v)
	}
	if err == nil && v < currentSchemaVersion {
		err = ErrOldLedger
	}
	if err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("ledger: reading %s: %w", path, err)
	}
	return &Ledger{db: db, reader: true}, nil
}

// writable reports whether this user can open the ledger for writing; a
// ledger not there yet is created by the ordinary open.
func writable(path string) bool {
	f, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		return os.IsNotExist(err)
	}
	_ = f.Close()
	return true
}

// UpgradePending reports an upgrade step a reader left to the next locked
// run (seeding cut marks): until then marks the upgrade brings are missing.
func (l *Ledger) UpgradePending(ctx context.Context) bool {
	var n int
	if err := l.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM upgrade_todo`).Scan(&n); err != nil {
		return false
	}
	return n > 0
}

func readOnlyErr(err error) bool {
	m := err.Error()
	return strings.Contains(m, "readonly") || strings.Contains(m, "read-only") || strings.Contains(m, "unable to open")
}
