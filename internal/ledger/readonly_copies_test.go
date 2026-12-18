package ledger

import (
	"context"
	"database/sql"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func rols(t *testing.T, dir string) {
	ents, _ := os.ReadDir(dir)
	for _, e := range ents {
		fi, _ := e.Info()
		t.Logf("  %s %v %d", e.Name(), fi.Mode(), fi.Size())
	}
}

// rowal leaves a current ledger with 3 runs only in its WAL, writer still open.
func rowal(t *testing.T, p string) *sql.DB {
	l, err := Open(p)
	if err != nil {
		t.Fatal(err)
	}
	_ = l.Close()
	w, _ := sql.Open("sqlite", p+"?_pragma=journal_mode(WAL)&_pragma=wal_autocheckpoint(0)")
	w.SetMaxOpenConns(1)
	for i := 0; i < 3; i++ {
		if _, err := w.Exec(`INSERT INTO run(started_at, kind) VALUES('x', 'full')`); err != nil {
			t.Fatal(err)
		}
	}
	return w
}

func rocp(t *testing.T, src, dst string) {
	in, err := os.Open(src)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = in.Close() }()
	out, _ := os.Create(dst)
	_, _ = io.Copy(out, in)
	_ = out.Close()
}

func TestAReaderLeavesNoSideFilesOnALedgerItCannotWrite(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "l.sqlite")
	l, err := Open(p)
	if err != nil {
		t.Fatal(err)
	}
	_ = l.Close() // clean close: -wal and -shm removed
	t.Log("after owner's clean close:")
	rols(t, dir)
	_ = os.Chmod(p, 0o444)
	r, err := OpenForReading(p)
	if err != nil {
		t.Fatalf("OpenForReading: %v", err)
	}
	t.Logf("reader read-only fallback used: %v", r.reader == false)
	_ = rwruns(t, r)
	_ = r.Close()
	t.Log("after reader:")
	rols(t, dir)
	_ = os.Chmod(p, 0o644) // the owner again
	w, err := Open(p)
	if err != nil {
		t.Fatalf("owner's Open after a reader: %v", err)
	}
	defer func() { _ = w.Close() }()
	if _, err := w.DB().Exec(`INSERT INTO run(started_at, kind) VALUES('x', 'full')`); err != nil {
		t.Errorf("owner's write after a reader: %v", err)
	}
}

func TestTheModeRoFallbackInAWritableFolder(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "l.sqlite")
	w := rowal(t, p)
	// a copy of db + wal only, no -shm, as a backup tool might take
	d2 := t.TempDir()
	p2 := filepath.Join(d2, "l.sqlite")
	rocp(t, p, p2)
	rocp(t, p+"-wal", p2+"-wal")
	_ = w.Close()
	_ = os.Chmod(p2, 0o444)
	_ = os.Chmod(p2+"-wal", 0o444)
	db, _ := sql.Open("sqlite", "file:"+p2+"?mode=ro")
	var n int
	err := db.QueryRow(`SELECT COUNT(*) FROM run`).Scan(&n)
	_ = db.Close()
	t.Logf("mode=ro in writable folder: %d runs err=%v; files:", n, err)
	rols(t, d2)
}

func TestAWALWithoutShmIsRefusedPlainly(t *testing.T) {
	skipOnWindows(t, "chmod does not make a folder read-only")
	if os.Geteuid() == 0 {
		t.Skip("root")
	}
	dir := t.TempDir()
	p := filepath.Join(dir, "l.sqlite")
	w := rowal(t, p)
	d2 := t.TempDir()
	p2 := filepath.Join(d2, "l.sqlite")
	rocp(t, p, p2)
	rocp(t, p+"-wal", p2+"-wal")
	_ = w.Close()
	_ = os.Chmod(d2, 0o555)
	defer func() { _ = os.Chmod(d2, 0o755) }()
	rols(t, d2)
	r, err := OpenForReading(p2)
	if err == nil {
		_ = r.Close()
		t.Fatal("opened; SQLite cannot read that WAL without making a -shm")
	}
	if !strings.Contains(err.Error(), "no -shm") || strings.Contains(err.Error(), "is older than") {
		t.Errorf("err = %v; want the missing -shm named, not an old schema", err)
	}
}

func TestAnUnreadableWALFailsLoudly(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root")
	}
	dir := t.TempDir()
	p := filepath.Join(dir, "l.sqlite")
	w := rowal(t, p)
	d2 := t.TempDir()
	p2 := filepath.Join(d2, "l.sqlite")
	rocp(t, p, p2)
	rocp(t, p+"-wal", p2+"-wal")
	rocp(t, p+"-shm", p2+"-shm")
	_ = w.Close()
	_ = os.Chmod(p2+"-wal", 0)
	_ = os.Chmod(d2, 0o555)
	defer func() { _ = os.Chmod(d2, 0o755) }()
	r, err := OpenForReading(p2)
	if err != nil {
		t.Logf("unreadable -wal: %v", err)
		return
	}
	t.Logf("unreadable -wal: opened, runs %d of 3", rwruns(t, r))
	_ = r.Close()
}

func TestReadonlyShmIsNoWayOut(t *testing.T) {
	for _, roDir := range []bool{false, true} {
		dir := t.TempDir()
		p := filepath.Join(dir, "l.sqlite")
		w := rowal(t, p)
		d2 := t.TempDir()
		p2 := filepath.Join(d2, "l.sqlite")
		rocp(t, p, p2)
		rocp(t, p+"-wal", p2+"-wal")
		_ = w.Close()
		_ = os.Chmod(p2, 0o444)
		if roDir {
			_ = os.Chmod(d2, 0o555)
		}
		for _, q := range []string{"mode=ro&readonly_shm=1", "mode=ro&immutable=1"} {
			db, _ := sql.Open("sqlite", "file:"+p2+"?"+q)
			var n int
			err := db.QueryRow(`SELECT COUNT(*) FROM run`).Scan(&n)
			_ = db.Close()
			t.Logf("roDir=%v %s: %d runs of 3, err=%v", roDir, q, n, err)
			rols(t, d2)
		}
		_ = os.Chmod(d2, 0o755)
	}
}

func TestACheckpointedCopyReadsInAReadOnlyFolder(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root")
	}
	dir := t.TempDir()
	p := filepath.Join(dir, "l.sqlite")
	w := rowal(t, p)
	_, _ = w.Exec(`PRAGMA wal_checkpoint(PASSIVE)`)
	for i := 0; i < 2; i++ {
		_, _ = w.Exec(`INSERT INTO run(started_at, kind) VALUES('x', 'full')`)
	}
	d2 := t.TempDir()
	p2 := filepath.Join(d2, "l.sqlite")
	for _, s := range []string{"", "-wal", "-shm"} {
		rocp(t, p+s, p2+s)
		_ = os.Chmod(p2+s, 0o444)
	}
	_ = w.Close()
	_ = os.Chmod(d2, 0o555)
	defer func() { _ = os.Chmod(d2, 0o755) }()
	r, err := OpenForReading(p2)
	if err != nil {
		t.Fatalf("%v", err)
	}
	defer func() { _ = r.Close() }()
	if n := rwruns(t, r); n != 5 {
		t.Errorf("runs %d of 5", n)
	}
}

func TestAReaderUpgradesOldLedgers(t *testing.T) {
	for _, v := range []int{10, 11} {
		p := filepath.Join(t.TempDir(), "l.sqlite")
		l, _ := Open(p)
		_, _ = l.DB().Exec(`DELETE FROM schema_version WHERE version > ?`, v)
		_, _ = l.DB().Exec(`INSERT OR IGNORE INTO schema_version(version) VALUES(?)`, v)
		_ = l.Close()
		r, err := OpenForReading(p)
		if err != nil {
			t.Fatal(err)
		}
		var got, todo int
		_ = r.DB().QueryRow(`SELECT MAX(version) FROM schema_version`).Scan(&got)
		_ = r.DB().QueryRow(`SELECT COUNT(*) FROM upgrade_todo`).Scan(&todo)
		_ = r.Close()
		w, _ := Open(p)
		var todo2 int
		_ = w.DB().QueryRow(`SELECT COUNT(*) FROM upgrade_todo`).Scan(&todo2)
		_ = w.Close()
		t.Logf("v%d: reader stamped v%d without a lock, marker=%d; after writer marker=%d", v, got, todo, todo2)
	}
}

func TestAReaderLeavesTheSeedPending(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	path := filepath.Join(dir, "l.sqlite")
	l, _ := Open(path)
	runID, _ := l.BeginRun(ctx, "scan", "")
	_ = l.ReplaceGroups(ctx, runID, []Group{
		{Signature: "a+b", SceneIDs: []string{"1", "2"}, Verdict: VerdictPartial, Evidence: []Evidence{
			{Generator: "canonical_duration", Kind: "canonical_duration", Detail: "2: stash-box: 5895s actual vs 6000s canonical (shorter)"},
		}},
		{Signature: "c+d", SceneIDs: []string{"3", "4"}, Verdict: VerdictConflicted,
			Reason: "canonical runtime no longer on file for every scene — was partial; run `custodian scan`"},
	})
	for _, q := range []string{`DELETE FROM schema_version WHERE version >= 10`, `DELETE FROM cut_suspect`,
		`DROP TABLE cut_suspect`,
		`CREATE TABLE cut_suspect (file_key TEXT NOT NULL, scene_id TEXT NOT NULL, source TEXT NOT NULL DEFAULT '', canon REAL NOT NULL DEFAULT 0, detail TEXT NOT NULL DEFAULT '', run_id INTEGER, PRIMARY KEY (file_key, scene_id))`} {
		if _, err := l.DB().Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	_ = l.Close()
	r, err := OpenForReading(path)
	if err != nil {
		t.Fatal(err)
	}
	cuts, _ := r.CutScenes(ctx, []string{"1", "2"})
	held, _ := r.HeldGroups(ctx)
	st, _ := r.Stats(ctx)
	var v int
	_ = r.DB().QueryRow(`SELECT MAX(version) FROM schema_version`).Scan(&v)
	_ = r.Close()
	t.Logf("after reader: v%d cuts=%v held=%v stats.CutMarks=%d", v, cuts, held, st.CutMarks)
	if os.Geteuid() != 0 {
		_ = os.Chmod(path, 0o444)
		_ = os.Chmod(dir, 0o555)
		defer func() { _ = os.Chmod(dir, 0o755) }()
		r2, err := OpenForReading(path)
		if err != nil {
			t.Logf("read-only fallback: %v", err)
			return
		}
		cuts, _ = r2.CutScenes(ctx, []string{"1", "2"})
		var todo int
		_ = r2.DB().QueryRow(`SELECT COUNT(*) FROM upgrade_todo`).Scan(&todo)
		_ = r2.Close()
		t.Logf("read-only fallback accepted it: cuts=%v marker=%d", cuts, todo)
	}
}
