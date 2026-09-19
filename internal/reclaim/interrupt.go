package reclaim

import (
	"context"
	"errors"
	"fmt"

	"github.com/Anastylosis/Custodian/internal/ledger"
)

// errInterrupted is why a write was not sent: the run's context was cancelled
// — Ctrl-C, or a SIGTERM — before it went.
var errInterrupted = errors.New("interrupted")

// interruptedBefore is asked before every write, and is the only place a
// cancelled context is allowed to stop one. Cancellation is observed BETWEEN
// writes, never during: a request cut off in flight leaves a row marked failed
// for a move Stash may well have made, and that is the log undo and prune both
// trust.
func interruptedBefore(ctx context.Context, m ledger.Mutation) error {
	if ctx.Err() == nil {
		return nil
	}
	return fmt.Errorf("%w before the %s of %s — it was not sent, and nothing after it", errInterrupted, m.Kind, m.Target)
}

// interruptedRun is the error a run returns when it stopped for a cancelled
// context, its report filled in with what was done up to then.
func interruptedRun(ctx context.Context, what string) error {
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("reclaim: %s interrupted — the write in flight was finished and logged, nothing was sent after it: %w", what, err)
	}
	return nil
}

// sendLogged sends one write, recording it in the mutation log before it goes
// and stamping the outcome after. Both the write and the log rows are detached
// from the caller's cancellation: once a write is on its way it finishes and is
// stamped, whatever happens to the run (stash-go's client carries its own
// request timeout, so detached is not unbounded).
func sendLogged(ctx context.Context, l *ledger.Ledger, m ledger.Mutation, send func(context.Context) error) error {
	ctx = context.WithoutCancel(ctx)
	id, err := l.AppendMutation(ctx, m)
	if err != nil {
		return err
	}
	if err := send(ctx); err != nil {
		_ = l.MarkMutation(ctx, id, false, err.Error())
		return err
	}
	return l.MarkMutation(ctx, id, true, "")
}
