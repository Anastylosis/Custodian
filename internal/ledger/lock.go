package ledger

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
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
	f, err := os.OpenFile(path+".lock", os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, fmt.Errorf("ledger: opening the run lock: %w", err)
	}
	if err := lockFile(f); err != nil {
		_ = f.Close()
		return nil, err
	}
	return func() { _ = unlockFile(f); _ = f.Close() }, nil
}

func followLinks(path string) string {
	for range 40 {
		fi, err := os.Lstat(path)
		if err != nil || fi.Mode()&os.ModeSymlink == 0 {
			break
		}
		target, err := os.Readlink(path)
		if err != nil {
			break
		}
		if !filepath.IsAbs(target) {
			target = filepath.Join(filepath.Dir(path), target)
		}
		path = target
	}
	if dir, err := filepath.EvalSymlinks(filepath.Dir(path)); err == nil {
		path = filepath.Join(dir, filepath.Base(path))
	}
	return path
}
