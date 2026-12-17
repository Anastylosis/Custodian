package ledger

import (
	"database/sql"
	"os"
	"path/filepath"
	"testing"
)

func TestALedgerInAReadOnlyFolderOpensForReading(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root")
	}
	p := r16Ledger(t)
	dir := filepath.Dir(p)
	ents, _ := os.ReadDir(dir)
	for _, e := range ents {
		t.Logf("left: %s", e.Name())
	}
	_ = os.Chmod(p, 0o444)
	_ = os.Chmod(dir, 0o555)
	defer func() { _ = os.Chmod(dir, 0o755) }()
	l, err := OpenForReading(p)
	if err == nil {
		var n int
		err = l.DB().QueryRow(`SELECT COUNT(*) FROM scene`).Scan(&n)
		_ = l.Close()
	}
	t.Logf("read-only folder: %v", err)
	if err != nil {
		t.Errorf("ledger in a read-only folder cannot be read: %v", err)
	}
}

func TestADotDotLinkSharesTheLock(t *testing.T) {
	skipOnWindows(t, "a link's \"..\" resolves lexically")
	root := t.TempDir()
	// real/a/b exists; "hop" -> real/a/b; ledger link target "hop/../ledger.sqlite"
	if err := os.MkdirAll(filepath.Join(root, "real", "a", "b"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(root, "real", "a", "b"), filepath.Join(root, "hop")); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(root, "ledger.sqlite")
	if err := os.Symlink("hop/../ledger.sqlite", link); err != nil {
		t.Fatal(err)
	}
	before := followLinks(link)
	rel, err := Lock(link)
	if err != nil {
		t.Fatal(err)
	}
	defer rel()
	l, err := Open(link)
	if err != nil {
		t.Fatal(err)
	}
	_ = l.Close()
	after := followLinks(link)
	t.Logf("lock before file exists: %s ; after: %s", before, after)
	rel2, err := Lock(link)
	if err == nil {
		rel2()
		t.Errorf("second run locked %s.lock while first holds %s.lock", after, before)
	}
}

func TestAnImmutableOpenReads(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root")
	}
	p := r16Ledger(t)
	dir := filepath.Dir(p)
	_ = os.Chmod(dir, 0o555)
	defer func() { _ = os.Chmod(dir, 0o755) }()
	db, _ := sql.Open("sqlite", "file:"+p+"?mode=ro&immutable=1")
	defer func() { _ = db.Close() }()
	var n int
	err := db.QueryRow(`SELECT COUNT(*) FROM scene`).Scan(&n)
	t.Logf("immutable ro open: n=%d err=%v", n, err)
}

func TestAnInterruptedUpgradeStillSeeds(t *testing.T) {
	ref := r15OldLedger(t)
	setV11 := func(p string) {
		db, _ := sql.Open("sqlite", p)
		defer func() { _ = db.Close() }()
		if _, err := db.Exec(`DELETE FROM schema_version; INSERT INTO schema_version(version) VALUES(11)`); err != nil {
			t.Fatal(err)
		}
	}
	setV11(ref)
	l, err := Open(ref)
	if err != nil {
		t.Fatal(err)
	}
	_ = l.Close()
	want := r15Cuts(t, ref)

	p := r15OldLedger(t)
	setV11(p)
	db, _ := sql.Open("sqlite", p)
	killed := &Ledger{db: db}
	if _, err := killed.rebuildCutTable(t.Context()); err != nil { // committed; seedCuts never ran
		t.Fatal(err)
	}
	_ = db.Close()
	l, err = Open(p)
	if err != nil {
		t.Fatal(err)
	}
	_ = l.Close()
	if got := r15Cuts(t, p); got != want {
		t.Errorf("DEFECT (pre-existing): interrupted upgrade never seeds\n got %s\nwant %s", got, want)
	}
}

func TestADanglingLinkInALinkedFolderSharesTheLock(t *testing.T) {
	root := t.TempDir()
	target := filepath.Join(root, "srv", "x")
	_ = os.MkdirAll(target, 0o755)
	_ = os.Symlink(target, filepath.Join(root, "data"))
	link := filepath.Join(root, "data", "l.sqlite")
	_ = os.Symlink("../target.sqlite", link) // target missing
	before := followLinks(link)
	rel, err := Lock(link)
	if err != nil {
		t.Fatal(err)
	}
	defer rel()
	l, err := Open(link)
	if err != nil {
		t.Fatal(err)
	}
	_ = l.Close()
	after := followLinks(link)
	t.Logf("before=%s after=%s", before, after)
	if before != after {
		t.Errorf("lock name changes once the file exists")
	}
}
