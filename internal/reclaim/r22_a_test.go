package reclaim

import (
	"context"
	"testing"

	"github.com/Anastylosis/Custodian/internal/ledger"
)

// A gone loser whose primary changed after apply still holds the keeper to the copy apply quarantined.
func TestR22GoneLoserHoldsKeeperToAppliedCopyAfterPrimarySwap(t *testing.T) {
	w := newR19World(t, 1)
	w.everSig = map[string]bool{}
	for _, o := range r20Parse("new:1:2:60000 new:2:0:60500 cycle:31") {
		w.exec20(o)
	}
	ctx := context.Background()
	af, _ := w.l.AppliedFiles(ctx, firstQuarantined(t, w))
	t.Logf("applied: %+v", af)
	// a short clip lands on the quarantined loser and becomes its primary
	for _, o := range r20Parse("new:9:4:5030000 handmerge:9:2") {
		w.exec20(o)
	}
	w.f.mu.Lock()
	sc := w.f.scenes["2"]
	sc.Files[0], sc.Files[1] = sc.Files[1], sc.Files[0]
	w.f.scenes["2"] = sc
	w.f.mu.Unlock()
	w.sync()
	w.exec20(r20Parse("rm:2")[0])
	w.sync()
	for _, g := range w.prune(false, 0) {
		t.Logf("prune %s done=%v skipped=%v %s", g.Signature, g.Done, g.Skipped, g.Reason)
	}
	m, _ := w.l.MergedLengths(ctx, []string{"1"})
	if m["1"] < 6050 {
		t.Errorf("merged_length(1) = %.0f, want loser 2's quarantined copy, 6050", m["1"])
	}
}

func firstQuarantined(t *testing.T, w *r19World) string {
	gs, _ := w.l.Groups(context.Background(), ledger.GroupFilter{Verdict: ledger.VerdictQuarantined})
	if len(gs) == 0 {
		t.Fatal("nothing quarantined")
	}
	t.Logf("group %v keeper %s", gs[0].SceneIDs, gs[0].Keeper)
	return gs[0].Signature
}
