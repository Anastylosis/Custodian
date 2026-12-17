package ledger

import (
	"database/sql"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func r16Ledger(t *testing.T) string {
	p := filepath.Join(t.TempDir(), "l.sqlite")
	l, err := Open(p)
	if err != nil {
		t.Fatal(err)
	}
	_ = l.Close()
	return p
}

func TestTheRebuildLockIsAWriteLock(t *testing.T) {
	p := r16Ledger(t)
	a, _ := sql.Open("sqlite", p+"?_pragma=journal_mode(WAL)")
	b, _ := sql.Open("sqlite", p+"?_pragma=journal_mode(WAL)&_pragma=busy_timeout(0)")
	defer func() { _ = a.Close() }()
	defer func() { _ = b.Close() }()
	tx, err := a.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.Exec(`DELETE FROM cut_suspect WHERE 0`); err != nil {
		t.Fatal(err)
	}
	_, err = b.Exec(`INSERT INTO schema_version(version) VALUES(999)`)
	t.Logf("second writer: %v", err)
	if err == nil || !strings.Contains(err.Error(), "locked") {
		t.Errorf("no-op DELETE did not take the write lock")
	}
}

func TestAReaderOpensBesideAWriter(t *testing.T) {
	p := r16Ledger(t)
	a, _ := sql.Open("sqlite", p+"?_pragma=journal_mode(WAL)")
	defer func() { _ = a.Close() }()
	tx, _ := a.Begin()
	if _, err := tx.Exec(`INSERT INTO schema_version(version) VALUES(998)`); err != nil {
		t.Fatal(err)
	}
	release := sync.OnceFunc(func() { _ = tx.Rollback() })
	time.AfterFunc(7*time.Second, release)
	start := time.Now()
	l, err := Open(p)
	if err == nil {
		_ = l.Close()
	}
	release() // Windows cannot remove a file still held open
	t.Logf("reader Open took %v err=%v", time.Since(start), err)
	if time.Since(start) > 2*time.Second {
		t.Errorf("DEFECT: a read-only command's Open blocked %v behind a writer's transaction", time.Since(start))
	}
}

func TestALinkInALinkedFolderSharesTheLock(t *testing.T) {
	root := t.TempDir()
	target := filepath.Join(root, "srv", "x")
	if err := os.MkdirAll(target, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "srv", "target.sqlite"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, filepath.Join(root, "data")); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(root, "data", "l.sqlite")
	if err := os.Symlink("../target.sqlite", link); err != nil {
		t.Fatal(err)
	}
	direct := filepath.Join(root, "srv", "target.sqlite")
	got, want := followLinks(link), followLinks(direct)
	t.Logf("via link=%s direct=%s", got, want)
	rel, err := Lock(direct)
	if err != nil {
		t.Fatal(err)
	}
	defer rel()
	rel2, err := Lock(link)
	if err == nil {
		rel2()
		t.Errorf("DEFECT: lock via %s taken while %s is locked (lock file %s.lock vs %s.lock)", link, direct, got, want)
	}
}

func TestAReadOnlyLedgerFileOpens(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root")
	}
	p := r16Ledger(t)
	_ = os.Chmod(p, 0o444)
	l, err := Open(p)
	if err == nil {
		_ = l.Close()
	}
	t.Logf("read-only file open: %v", err)
	if err != nil {
		t.Errorf("DEFECT: read-only ledger file cannot be opened: %v", err)
	}
}
