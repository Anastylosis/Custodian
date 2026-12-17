package ledger

import (
	"errors"
	"path/filepath"
	"testing"
)

func TestLockRefusesASecondRun(t *testing.T) {
	p := filepath.Join(t.TempDir(), "l.sqlite")
	release, err := Lock(p)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Lock(p); !errors.Is(err, ErrLocked) {
		t.Fatalf("second Lock = %v, want ErrLocked", err)
	}
	release()
	again, err := Lock(p)
	if err != nil {
		t.Fatalf("Lock after release: %v", err)
	}
	again()
}
