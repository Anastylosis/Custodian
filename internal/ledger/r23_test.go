package ledger

import (
	"os"
	"path/filepath"
	"testing"
)

// A read-only ledger in a folder whose name holds '#' opens for reading.
func TestR23ReadOnlyLedgerPathWithHash(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "ledgers #2")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(dir, "l.sqlite")
	l, err := Open(p)
	if err != nil {
		t.Fatal(err)
	}
	_ = l.Close()
	if err := os.Chmod(p, 0o444); err != nil {
		t.Fatal(err)
	}
	if writable(p) {
		t.Skip("running as a user who can write anyway")
	}
	r, err := OpenForReading(p)
	if err != nil {
		ents, _ := os.ReadDir(filepath.Dir(dir))
		for _, e := range ents {
			t.Logf("left in parent: %q", e.Name())
		}
		t.Fatalf("OpenForReading(%s): %v", p, err)
	}
	_ = r.Close()
}

// A table missing from a current ledger is created on open.
func TestR23CurrentLedgerMissingTableIsNotCreated(t *testing.T) {
	p := filepath.Join(t.TempDir(), "l.sqlite")
	l, err := Open(p)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := l.DB().Exec(`DROP TABLE merged_length`); err != nil {
		t.Fatal(err)
	}
	_ = l.Close()
	l, err = Open(p)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = l.Close() }()
	var n int
	_ = l.DB().QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE name = 'merged_length'`).Scan(&n)
	if n == 0 {
		t.Error("schema.sql's merged_length was not created on a v12 ledger lacking it")
	}
}
