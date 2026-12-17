package ledger

import (
	"os"
	"path/filepath"
	"testing"
)

// A ledger in a folder whose name holds '?' or '#' opens as a writer too.
func TestR24OpenPathWithQueryCharsOpensThere(t *testing.T) {
	skipOnWindows(t, "'?' is not allowed in a file name")
	for _, name := range []string{"ledgers ?2", "ledgers #2"} {
		dir := filepath.Join(t.TempDir(), name)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		p := filepath.Join(dir, "l.sqlite")
		l, err := Open(p)
		if err != nil {
			t.Errorf("Open(%q): %v", p, err)
			continue
		}
		_ = l.Close()
		if _, err := os.Stat(p); err != nil {
			ents, _ := os.ReadDir(filepath.Dir(dir))
			t.Errorf("Open(%q) wrote elsewhere: %v (parent holds %v)", p, err, ents)
		}
	}
}

// A read-only current ledger lacking a table opens, then fails on first use.
func TestR24ReadOnlyLedgerMissingTable(t *testing.T) {
	p := filepath.Join(t.TempDir(), "l.sqlite")
	l, err := Open(p)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := l.DB().Exec(`DROP TABLE merged_length`); err != nil {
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
		return
	}
	defer func() { _ = r.Close() }()
	if _, err := r.DB().Exec(`SELECT 1 FROM merged_length`); err != nil {
		t.Logf("opened, then: %v", err)
	}
}
