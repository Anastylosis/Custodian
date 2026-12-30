package ledger

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestScratchIsACopy(t *testing.T) {
	ctx := context.Background()
	p := filepath.Join(t.TempDir(), "l.sqlite")
	l, err := Open(p)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = l.Close() }()
	// Still in the write-ahead log, as beside a running sync.
	for range 300 {
		if _, err := l.BeginRun(ctx, "scan", ""); err != nil {
			t.Fatal(err)
		}
	}
	before, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	c, err := Scratch(ctx, p)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.Close() }()
	count := func(l *Ledger) (n int) {
		if err := l.db.QueryRow(`SELECT COUNT(*) FROM run`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	for range 500 {
		if _, err := c.BeginRun(ctx, "plan", ""); err != nil {
			t.Fatal(err)
		}
	}
	// A cancelled query must not lose the one connection the copy lives in.
	gone, cancel := context.WithCancel(ctx)
	cancel()
	_, _ = c.BeginRun(gone, "plan", "")
	if a, b := count(l), count(c); a != 300 || b != 800 {
		t.Errorf("the ledger has %d runs, the copy %d", a, b)
	}
	after, err := os.ReadFile(p)
	if err != nil || string(after) != string(before) {
		t.Errorf("the ledger's file changed: %v", err)
	}
}

func TestScratchRefusesAnOldLedger(t *testing.T) {
	p := filepath.Join(t.TempDir(), "l.sqlite")
	if err := os.WriteFile(p, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Scratch(context.Background(), p); !errors.Is(err, ErrOldLedger) {
		t.Errorf("got %v", err)
	}
}
