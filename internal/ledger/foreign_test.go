package ledger

import (
	"crypto/sha256"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"testing"
)

// The pre-rebuild custodian.sqlite has its own schema_version; opening it as a
// ledger must refuse it and leave every byte as it was.
func TestOpenRefusesADatabaseThatIsNotALedger(t *testing.T) {
	for _, mode := range []string{"DELETE", "WAL"} {
		t.Run(mode, func(t *testing.T) { refusesForeign(t, mode) })
	}
}

func refusesForeign(t *testing.T, journal string) {
	path := filepath.Join(t.TempDir(), "custodian.sqlite")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{
		`PRAGMA journal_mode=` + journal,
		`CREATE TABLE schema_version(version INTEGER)`,
		`INSERT INTO schema_version VALUES (5)`,
		`CREATE TABLE scene_groups(id INTEGER PRIMARY KEY)`,
	} {
		if _, err := db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	_ = db.Close()
	before := sum(t, path)

	if l, err := Open(path); !errors.Is(err, ErrNotALedger) {
		if l != nil {
			_ = l.Close()
		}
		t.Fatalf("Open error = %v, want ErrNotALedger", err)
	}
	if sum(t, path) != before {
		t.Error("the refused file was changed")
	}
	for _, side := range []string{"-wal", "-shm"} {
		if _, err := os.Stat(path + side); err == nil {
			t.Errorf("the check left %s beside the refused file", side)
		}
	}
}

func sum(t *testing.T, path string) [32]byte {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return sha256.Sum256(b)
}
