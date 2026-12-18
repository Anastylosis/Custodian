package ledger

import (
	"context"
	"testing"
)

// A sync that failed part-way (mirror still calls FinishRun) is not the last sync.
func TestR22AFailedSyncIsNotTheLastFinishedSync(t *testing.T) {
	ctx := context.Background()
	l := newTestLedger(t)
	ok, _ := l.BeginRun(ctx, "full", "")
	_ = l.FinishRun(ctx, ok, RunSummary{Complete: true, HighWater: "m"})
	failed, _ := l.BeginRun(ctx, "incremental", "m")
	_ = l.FinishRun(ctx, failed, RunSummary{Notes: "stash went away", Complete: false})
	r, err := l.LastFinishedRunOfKind(ctx, "full", "incremental")
	if err != nil {
		t.Fatal(err)
	}
	if r == nil || r.ID != ok {
		t.Errorf("last finished sync = run %v, want %d; run %d failed", r, ok, failed)
	}
}
