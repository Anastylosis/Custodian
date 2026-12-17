package ledger

import (
	"errors"
	"fmt"
	"os"
)

// ErrLocked means another custodian run holds the ledger.
var ErrLocked = errors.New("another custodian run is using this ledger — wait for it to finish")

// Lock takes the exclusive run lock beside the ledger at path, so two runs
// cannot interleave writes; the OS drops it if the process dies. Release
// with the returned func.
func Lock(path string) (func(), error) {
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
