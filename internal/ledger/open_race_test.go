package ledger

import (
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestABrokenSchemaFailsAtOnce(t *testing.T) {
	p := filepath.Join(t.TempDir(), "l.sqlite")
	db, err := sql.Open("sqlite", p)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`CREATE TABLE scene (id TEXT PRIMARY KEY)`); err != nil {
		t.Fatal(err)
	}
	_ = db.Close()
	start := time.Now()
	l, err := Open(p)
	el := time.Since(start)
	if l != nil {
		_ = l.Close()
	}
	t.Logf("err=%v elapsed=%v", err, el)
	if err != nil && el > 1500*time.Millisecond {
		t.Errorf("DEFECT: a permanent schema error took %v to surface", el)
	}
}

func TestASymlinkToAMissingLedgerSharesTheLock(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "nas", "ledger.sqlite")
	link := filepath.Join(dir, "ledger.sqlite")
	if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	rel1, err := Lock(link)
	if err != nil {
		t.Fatal(err)
	}
	defer rel1()
	l, err := Open(link) // first run creates the target through the link
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = l.Close() }()
	rel2, err := Lock(link)
	if err == nil {
		rel2()
		t.Errorf("DEFECT: second run got the lock while the first holds it (lock files: %s.lock vs %s.lock)", link, target)
	}
}

func r15OldLedger(t *testing.T) string {
	p := filepath.Join(t.TempDir(), "l.sqlite")
	l, err := Open(p)
	if err != nil {
		t.Fatal(err)
	}
	_ = l.Close()
	db, err := sql.Open("sqlite", p)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	for _, q := range []string{
		`DROP TABLE cut_suspect`,
		`CREATE TABLE cut_suspect (file_key TEXT NOT NULL, scene_id TEXT NOT NULL, source TEXT NOT NULL DEFAULT '', canon REAL NOT NULL DEFAULT 0, detail TEXT NOT NULL DEFAULT '', run_id INTEGER, PRIMARY KEY (file_key, scene_id))`,
		`INSERT INTO cut_suspect(file_key, scene_id, source, detail) VALUES('scene:9', '9', 'old', 'old mark')`,
		`INSERT INTO candidate_evidence(signature, generator, kind, detail) VALUES('s', 'canonical_duration', 'x', '1: stash-box: 3000s actual vs 3600s canonical (shorter)')`,
		`DELETE FROM schema_version`,
		`INSERT INTO schema_version(version) VALUES(10)`,
	} {
		if _, err := db.Exec(q); err != nil {
			t.Fatal(q, err)
		}
	}
	return p
}

func r15Cuts(t *testing.T, p string) string {
	db, err := sql.Open("sqlite", p)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	rows, err := db.Query(`SELECT file_key, scene_id, source, origin, accuser, detail FROM cut_suspect`)
	if err != nil {
		return "ERR " + err.Error()
	}
	defer func() { _ = rows.Close() }()
	var out []string
	for rows.Next() {
		var a, b, c, d, e, f string
		_ = rows.Scan(&a, &b, &c, &d, &e, &f)
		out = append(out, fmt.Sprintf("%s|%s|%s|%s|%s|%s", a, b, c, d, e, f))
	}
	var n int
	_ = db.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE name = 'cut_suspect_new'`).Scan(&n)
	if n > 0 {
		out = append(out, "LEFTOVER cut_suspect_new")
	}
	sort.Strings(out)
	return strings.Join(out, "\n")
}

func TestConcurrentUpgradesRebuildOnce(t *testing.T) {
	ref := r15OldLedger(t)
	l, err := Open(ref)
	if err != nil {
		t.Fatal(err)
	}
	_ = l.Close()
	want := r15Cuts(t, ref)
	bad := 0
	for round := 0; round < 8; round++ {
		p := r15OldLedger(t)
		var wg sync.WaitGroup
		errs := make([]error, 8)
		for i := range errs {
			wg.Add(1)
			go func(i int) {
				defer wg.Done()
				l, err := Open(p)
				if err == nil {
					_ = l.Close()
				}
				errs[i] = err
			}(i)
		}
		wg.Wait()
		for _, e := range errs {
			if e != nil {
				bad++
				t.Logf("round %d: open error: %v", round, e)
			}
		}
		if got := r15Cuts(t, p); got != want {
			bad++
			t.Logf("round %d:\n got %s\nwant %s", round, got, want)
		}
	}
	if bad > 0 {
		t.Errorf("DEFECT: %d divergences from a single upgrade", bad)
	}
}

// Prototype fix tried (passes the three organize repros; the commit's two settle tests pass once their mover gets WithRoots): see r15_proto.diff
