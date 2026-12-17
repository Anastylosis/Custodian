// Package planning is `plan`'s choice of a keeper for every group, shared by
// the command and the tests that drive apply and prune through it.
package planning

import (
	"context"

	"github.com/Anastylosis/Custodian/internal/evidence"
	"github.com/Anastylosis/Custodian/internal/keeper"
	"github.com/Anastylosis/Custodian/internal/ledger"
)

// Choose chooses and stores a keeper for each group, larger groups first, and
// returns the indexes it planned and the bytes they would reclaim. A group
// another unsettled group already decides — applied, or planned under another
// verdict — waits for it (keeper.Overlaps).
func Choose(ctx context.Context, l *ledger.Ledger, groups []ledger.Group, files map[string]ledger.PrimaryFile, rules keeper.Rules) ([]int, int64, error) {
	var choices keeper.Overlaps
	planning := map[string]bool{}
	for _, g := range groups {
		planning[g.Signature] = true
	}
	for _, v := range []string{ledger.VerdictQuarantined, ledger.VerdictCertain, ledger.VerdictPartial} {
		others, err := l.Groups(ctx, ledger.GroupFilter{Verdict: v})
		if err != nil {
			return nil, 0, err
		}
		for _, g := range others {
			if !planning[g.Signature] && (g.Keeper != "" || v == ledger.VerdictQuarantined) {
				choices.Decided(g)
			}
		}
	}

	var planned []int
	var total int64
	for _, i := range keeper.LargestFirst(groups) {
		if len(groups[i].SceneIDs) < 2 {
			continue // a multifile group: scan already chose the file to keep
		}
		if v := groups[i].Verdict; v == ledger.VerdictQuarantined || v == ledger.VerdictReclaimed {
			continue // acted on: its keeper is what prune and undo read
		}
		gr := rules
		var err error
		if gr.Cuts, err = l.CutScenes(ctx, groups[i].SceneIDs); err != nil {
			return nil, 0, err
		}
		if gr.Runtimes, gr.Complete, gr.Merged, err = l.Wholeness(ctx, groups[i].SceneIDs); err != nil {
			return nil, 0, err
		}
		if groups[i].Verdict == ledger.VerdictPartial {
			gr.Eligible = evidence.CompleteSceneIDs(groups[i])
		}
		c := choices.Choose(groups[i], files, gr)

		var reclaimable int64
		for _, loser := range c.Losers {
			reclaimable += files[loser].Size
		}
		if err := l.SetChoice(ctx, groups[i].Signature, c.Keeper, c.Losers, c.Steps); err != nil {
			return nil, 0, err
		}
		groups[i].Keeper = c.Keeper
		groups[i].Steps = c.Steps
		groups[i].Reclaimable = reclaimable
		total += reclaimable
		planned = append(planned, i)
	}
	return planned, total, nil
}
