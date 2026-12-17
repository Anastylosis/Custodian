package ledger

import (
	"errors"
	"os"
	"path/filepath"
	"sync"
	"testing"
)

func TestASymlinkSharesTheLock(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "target.sqlite")
	link := filepath.Join(dir, "link.sqlite")
	if err := os.WriteFile(target, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	rel, err := Lock(target)
	if err != nil {
		t.Fatal(err)
	}
	defer rel()
	rel2, err := Lock(link)
	if errors.Is(err, ErrLocked) {
		t.Log("symlink correctly refused")
		return
	}
	if err != nil {
		t.Fatal(err)
	}
	rel2()
	t.Errorf("DEFECT: Lock via symlink succeeded while the target path is locked")
}

func TestConcurrentFirstOpensAgree(t *testing.T) {
	fails := 0
	for round := 0; round < 20; round++ {
		p := filepath.Join(t.TempDir(), "l.sqlite")
		var wg sync.WaitGroup
		errs := make([]error, 4)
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
				fails++
				t.Logf("round %d: %v", round, e)
			}
		}
	}
	if fails > 0 {
		t.Errorf("DEFECT: %d concurrent Open(s) failed", fails)
	}
}
