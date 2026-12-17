package sidecar

import (
	"errors"
	"fmt"

	"github.com/Anastylosis/Custodian/internal/vfs"
)

// MaxNotVisibleInARow is how many videos in a row may turn out not to be
// visible before a run stops. One is a stale path — the ledger is behind
// Stash, a file was moved by hand. Several in a row is the library itself not
// being reachable, and every video after them would go the same way.
const MaxNotVisibleInARow = 3

// MaxFailedInARow bounds distinct ordinary Plan errors in a row: one
// unreadable folder is noted however many videos it holds, but a mount
// answering EIO to every folder is a backend gone.
const MaxFailedInARow = 3

// Watch reads Plan's errors across one run and decides what they mean for the
// videos, which the callers cannot do one error at a time.
//
// Noting a Plan error and moving the video anyway is deliberate for an
// ordinary failure: one unreadable directory is never worth losing a reclaim
// over. Two errors are not ordinary. ErrVideoNotVisible means this machine is
// not looking at the file Stash is about to move or delete, so its subtitles
// cannot be found, let alone follow. vfs.ErrBackendDown means no later video's
// can be either. Moving on regardless strands subtitles for the rest of the
// run, and in prune the video they belonged to is then deleted.
//
// The zero value is ready to use. It is not safe for concurrent use; the runs
// that hold one are sequential.
type Watch struct {
	notVisible int
	failed     map[string]bool // distinct failures since the last success
	stopped    error
}

// Observe takes the error Plan returned for one video and reports whether
// that video must be left alone. It returns false for nil and for an ordinary
// error, which the caller notes and carries on from as before.
func (w *Watch) Observe(planErr error) (leaveVideoAlone bool) {
	switch {
	case planErr == nil:
		if w != nil {
			w.notVisible, w.failed = 0, nil
		}
		return false
	case errors.Is(planErr, vfs.ErrBackendDown):
		if w != nil && w.stopped == nil {
			w.stopped = fmt.Errorf("the library backend went away, so no more videos are touched: %w", planErr)
		}
		return true
	case errors.Is(planErr, ErrVideoNotVisible):
		if w == nil {
			return true
		}
		w.notVisible++
		if w.notVisible >= MaxNotVisibleInARow && w.stopped == nil {
			w.stopped = fmt.Errorf(
				"%d videos in a row are not visible, so the library is not reachable and no more videos are touched — check the mount, sidecars.path_map and `custodian doctor`; if files were moved outside custodian, `custodian sync --full`: %w",
				w.notVisible, planErr)
		}
		return true
	default:
		// Says nothing about visibility either way, so that streak stands.
		if w == nil {
			return false
		}
		// The same folder failing again repeats its message; only a new one counts.
		if w.failed == nil {
			w.failed = map[string]bool{}
		}
		w.failed[planErr.Error()] = true
		if len(w.failed) >= MaxFailedInARow && w.stopped == nil {
			w.stopped = fmt.Errorf(
				"sidecars could not be inspected in %d different places with nothing seen in between, so no more videos are touched — check `custodian doctor`: %w",
				len(w.failed), planErr)
		}
		return w.stopped != nil
	}
}

// Stopped returns why the run must not mutate another video, or nil while it
// may. Callers check it before each video, not after: the point is to stop
// BEFORE the next mutation.
func (w *Watch) Stopped() error {
	if w == nil {
		return nil
	}
	return w.stopped
}
