package cli

import (
	"context"
	"errors"
	"testing"

	"github.com/Anastylosis/Custodian/internal/config"
	"github.com/Anastylosis/Custodian/internal/ledger"
)

// `plan --verdict quarantined` (the flag is free text) re-plans an applied
// group: SetChoice overwrites the keeper and steps prune and undo read.
func TestPlanLeavesAQuarantinedGroupAlone(t *testing.T) {
	l := newPlanTestLedger(t)
	ctx := context.Background()
	insertSceneFile(t, l, "1", "/data/lib/k.mp4", "k.mp4", 9_000_000, 1920, 1080, 20_000_000, "hevc")
	insertSceneFile(t, l, "2", "/data/_q/l.mp4", "l.mp4", 1_000_000, 1920, 1080, 5_000_000, "h264")
	runID, _ := l.BeginRun(ctx, "scan", "")
	if err := l.ReplaceGroups(ctx, runID, []ledger.Group{{Signature: "sig1", SceneIDs: []string{"1", "2"}, Verdict: ledger.VerdictPartial}}); err != nil {
		t.Fatal(err)
	}
	if err := l.SetChoice(ctx, "sig1", "1", []string{"2"}, []ledger.Step{{Rule: "completeness", Outcome: "eligible: 1"}}); err != nil {
		t.Fatal(err)
	}
	if err := l.SetOutcome(ctx, "sig1", ledger.VerdictQuarantined, runID); err != nil {
		t.Fatal(err)
	}
	// keeper found short after apply (a new canonical arrived)
	if err := l.MarkCut(ctx, "1", ledger.CutMark{Detail: "short", Accuser: "1"}, 0); err != nil {
		t.Fatal(err)
	}
	groups, _ := l.Groups(ctx, ledger.GroupFilter{Verdict: ledger.VerdictQuarantined})
	files, _ := l.PrimaryFiles(ctx, allSceneIDs(groups))
	cfg := &config.Config{}
	cfg.Quarantine.Dir = "/data/_q"
	if _, _, err := choose(ctx, l, groups, files, cfg); err != nil {
		t.Fatalf("choose: %v", err)
	}
	if err := l.SetChoice(ctx, "sig1", "2", []string{"1"}, nil); !errors.Is(err, ledger.ErrSettledGroup) {
		t.Errorf("SetChoice on a quarantined group = %v, want ErrSettledGroup", err)
	}
	re, _ := l.Groups(ctx, ledger.GroupFilter{Verdict: ledger.VerdictQuarantined})
	t.Logf("after plan --verdict quarantined: keeper=%q steps=%+v", re[0].Keeper, re[0].Steps)
	if re[0].Keeper != "1" {
		t.Errorf("quarantined group's keeper rewritten from 1 to %q", re[0].Keeper)
	}
	for _, s := range re[0].Steps {
		if s.Rule == "completeness" {
			return
		}
	}
	t.Error("completeness step gone: undo's restoredVerdict now reads certain, not partial")
}
