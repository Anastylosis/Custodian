package ledger

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/Anastylosis/shared/runlock"
)

// ErrLocked means another custodian run holds the ledger.
var ErrLocked = errors.New("another custodian run is using this ledger — wait for it to finish")

// Lock takes the exclusive run lock beside the ledger at path, so two runs
// cannot interleave writes; the OS drops it if the process dies. Release
// with the returned func.
func Lock(path string) (func(), error) {
	// Beside the real file: a symlink to the ledger must share its lock,
	// even before the file it names exists.
	path = followLinks(path)
	l, err := runlock.Try(path + ".lock")
	if errors.Is(err, runlock.ErrLocked) {
		return nil, ErrLocked
	}
	if err != nil {
		return nil, fmt.Errorf("ledger: taking the run lock: %w", err)
	}
	return func() { _ = l.Close() }, nil
}

func followLinks(path string) string {
	if resolved, err := filepath.EvalSymlinks(path); err == nil {
		return resolved
	}
	// The ledger does not exist yet: let the kernel create it through the
	// links (an empty file is a new ledger to Open), then resolve it.
	if f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o644); err == nil { // SQLite's own mode
		_ = f.Close()
		if resolved, err := filepath.EvalSymlinks(path); err == nil {
			return resolved
		}
	}
	return path
}
