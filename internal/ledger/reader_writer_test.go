package ledger

import (
	"context"
	"database/sql"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"
)

func rwruns(t *testing.T, l *Ledger) int {
	var n int
	if err := l.DB().QueryRow(`SELECT COUNT(*) FROM run`).Scan(&n); err != nil {
		t.Fatalf("count: %v", err)
	}
	return n
}

func TestReaderWriterHelper(t *testing.T) {
	p := os.Getenv("READER_WRITER_LEDGER")
	if p == "" {
		t.Skip("helper")
	}
	w, err := Open(p)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = w.DB().Exec(`PRAGMA wal_autocheckpoint=0`)
	if os.Getenv("READER_WRITER_OLD") != "" { // as the build before upgrade_todo left it
		_, _ = w.DB().Exec(`DROP TABLE upgrade_todo`)
		_, _ = w.DB().Exec(`PRAGMA wal_checkpoint(TRUNCATE)`) // months of use: the schema is in the main file
	}
	for i := 0; i < 3; i++ {
		if _, err := w.BeginRun(context.Background(), "full", ""); err != nil {
			t.Fatal(err)
		}
	}
	_ = os.WriteFile(p+".ready", nil, 0o644)
	if os.Getenv("R18_STAY") != "" {
		time.Sleep(5 * time.Second)
	}
	os.Exit(0) // no Close: the WAL is left as a killed run leaves it
}

func rwReadOnlyFolder(t *testing.T, stay, old bool) {
	skipOnWindows(t, "chmod does not make a folder read-only")
	if os.Geteuid() == 0 {
		t.Skip("root")
	}
	dir := t.TempDir()
	p := filepath.Join(dir, "custodian.ledger.sqlite")
	cmd := exec.Command(os.Args[0], "-test.run", "^TestReaderWriterHelper$")
	cmd.Env = append(os.Environ(), "READER_WRITER_LEDGER="+p)
	if stay {
		cmd.Env = append(cmd.Env, "R18_STAY=1")
	}
	if old {
		cmd.Env = append(cmd.Env, "READER_WRITER_OLD=1")
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = cmd.Process.Kill(); _ = cmd.Wait() }()
	for i := 0; i < 100; i++ {
		if _, err := os.Stat(p + ".ready"); err == nil {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if !stay {
		_ = cmd.Wait()
	}
	ents, _ := os.ReadDir(dir)
	for _, e := range ents {
		fi, _ := e.Info()
		t.Logf("file %s %d", e.Name(), fi.Size())
	}
	for _, s := range []string{"", "-wal", "-shm"} {
		_ = os.Chmod(p+s, 0o444)
	}
	_ = os.Chmod(dir, 0o555)
	defer func() { _ = os.Chmod(dir, 0o755) }()
	_, oerr := Open(p)
	t.Logf("plain Open: %v", oerr)
	r, err := OpenForReading(p)
	if err != nil {
		t.Fatalf("OpenForReading: %v", err)
	}
	defer func() { _ = r.Close() }()
	got := rwruns(t, r)
	t.Logf("reader sees %d runs, writer committed 3", got)
	if got != 3 {
		t.Errorf("immutable fallback reads stale data: %d runs of 3", got)
	}
}

func TestAReadOnlyFolderReaderSeesALiveWriter(t *testing.T)   { rwReadOnlyFolder(t, true, false) }
func TestAReadOnlyFolderReaderSeesAKilledWriter(t *testing.T) { rwReadOnlyFolder(t, false, false) }
func TestAReadOnlyFolderReaderSeesALiveWritersOldLedger(t *testing.T) {
	rwReadOnlyFolder(t, true, true)
}
func TestAReadOnlyFolderReaderSeesAKilledWritersOldLedger(t *testing.T) {
	rwReadOnlyFolder(t, false, true)
}

func TestAnotherUsersLedgerIsReadWithItsWAL(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root")
	}
	dir := t.TempDir()
	p := filepath.Join(dir, "custodian.ledger.sqlite")
	l, err := Open(p)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := l.DB().Exec(`DROP TABLE upgrade_todo`); err != nil {
		t.Fatal(err)
	}
	_ = l.Close()
	w, err := sql.Open("sqlite", p+"?_pragma=journal_mode(WAL)&_pragma=wal_autocheckpoint(0)")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = w.Close() }()
	w.SetMaxOpenConns(1)
	for i := 0; i < 3; i++ {
		if _, err := w.Exec(`INSERT INTO run(started_at, kind) VALUES('x', 'full')`); err != nil {
			t.Fatal(err)
		}
	}
	_ = os.Chmod(p, 0o444)
	_, oerr := Open(p)
	t.Logf("plain Open: %v", oerr)
	r, err := OpenForReading(p)
	if err != nil {
		t.Fatalf("OpenForReading: %v", err)
	}
	defer func() { _ = r.Close() }()
	t.Logf("reader sees %d runs, writer committed 3", rwruns(t, r))
	if rwruns(t, r) != 3 {
		t.Errorf("writable folder, permission error: immutable fallback misses the WAL")
	}
}

func TestAMissingLedgerInAReadOnlyFolderSaysSo(t *testing.T) {
	skipOnWindows(t, "chmod does not make a folder read-only")
	if os.Geteuid() == 0 {
		t.Skip("root")
	}
	dir := t.TempDir()
	_ = os.Chmod(dir, 0o555)
	defer func() { _ = os.Chmod(dir, 0o755) }()
	_, err := OpenForReading(filepath.Join(dir, "typo.sqlite"))
	t.Logf("missing ledger: %v", err)
}

func TestModeRoReadsTheWAL(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root")
	}
	dir := t.TempDir()
	p := filepath.Join(dir, "custodian.ledger.sqlite")
	l, err := Open(p)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = l.DB().Exec(`DROP TABLE upgrade_todo`)
	_ = l.Close()
	w, _ := sql.Open("sqlite", p+"?_pragma=journal_mode(WAL)&_pragma=wal_autocheckpoint(0)")
	defer func() { _ = w.Close() }()
	for i := 0; i < 3; i++ {
		if _, err := w.Exec(`INSERT INTO run(started_at, kind) VALUES('x', 'full')`); err != nil {
			t.Fatal(err)
		}
	}
	_ = os.Chmod(p, 0o444)
	r, _ := sql.Open("sqlite", "file:"+p+"?mode=ro")
	defer func() { _ = r.Close() }()
	var n int
	err = r.QueryRow(`SELECT COUNT(*) FROM run`).Scan(&n)
	t.Logf("mode=ro sees %d runs (err %v)", n, err)
	if n != 3 {
		t.Errorf("mode=ro misses WAL too")
	}
}

func TestAMarkerOnAReadOnlyFileStillReadsTheWAL(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root")
	}
	dir := t.TempDir()
	p := filepath.Join(dir, "custodian.ledger.sqlite")
	l, err := Open(p)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = l.DB().Exec(`INSERT INTO upgrade_todo(name) VALUES('seed_cuts')`)
	_ = l.Close()
	w, _ := sql.Open("sqlite", p+"?_pragma=journal_mode(WAL)&_pragma=wal_autocheckpoint(0)")
	defer func() { _ = w.Close() }()
	for i := 0; i < 3; i++ {
		_, _ = w.Exec(`INSERT INTO run(started_at, kind) VALUES('x', 'full')`)
	}
	_ = os.Chmod(p, 0o444)
	_, oerr := Open(p)
	t.Logf("plain Open: %v", oerr)
	r, err := OpenForReading(p)
	if err != nil {
		t.Fatalf("OpenForReading: %v", err)
	}
	defer func() { _ = r.Close() }()
	if n := rwruns(t, r); n != 3 {
		t.Errorf("marker + read-only file: immutable reads %d runs of 3", n)
	}
}

func TestModeRoInAReadOnlyFolder(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root")
	}
	dir := t.TempDir()
	p := filepath.Join(dir, "custodian.ledger.sqlite")
	cmd := exec.Command(os.Args[0], "-test.run", "^TestReaderWriterHelper$")
	cmd.Env = append(os.Environ(), "READER_WRITER_LEDGER="+p, "READER_WRITER_OLD=1")
	_ = cmd.Run()
	for _, s := range []string{"", "-wal", "-shm"} {
		_ = os.Chmod(p+s, 0o444)
	}
	_ = os.Chmod(dir, 0o555)
	defer func() { _ = os.Chmod(dir, 0o755) }()
	r, _ := sql.Open("sqlite", "file:"+p+"?mode=ro")
	defer func() { _ = r.Close() }()
	var n int
	err := r.QueryRow(`SELECT COUNT(*) FROM run`).Scan(&n)
	t.Logf("mode=ro, read-only folder: %d runs (err %v)", n, err)
	if n != 3 {
		t.Errorf("mode=ro misses the WAL")
	}
}

func TestLockCreatesTheLedgerUnderTheUmask(t *testing.T) {
	dir := t.TempDir()
	a, b := filepath.Join(dir, "a.sqlite"), filepath.Join(dir, "b.sqlite")
	rel, err := Lock(a)
	if err != nil {
		t.Fatal(err)
	}
	la, _ := Open(a)
	_ = la.Close()
	rel()
	lb, _ := Open(b)
	_ = lb.Close()
	fa, _ := os.Stat(a)
	fb, _ := os.Stat(b)
	t.Logf("through Lock: %v; Open alone: %v", fa.Mode(), fb.Mode())
}
