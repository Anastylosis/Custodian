package ledger

import (
	"runtime"
	"testing"
)

// skipOnWindows skips a test of Unix-only behaviour: chmod read-only folders,
// unlinking open files, '?' in names, symlinks resolved through "..".
func skipOnWindows(t *testing.T, why string) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("unix only: " + why)
	}
}
