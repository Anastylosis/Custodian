package reclaim

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/Anastylosis/Custodian/internal/evidence"
	"github.com/Anastylosis/Custodian/internal/ledger"
	"github.com/Anastylosis/Custodian/internal/server"
	stash "github.com/Anastylosis/stash-go"
)

// submitTimeout bounds one stash-box: a merged group waits on it.
const submitTimeout = 2 * time.Minute

// planSubmit settles which stash-boxes are told about the group's copies. The
// server sends every file the keeper holds after the merge, so one copy of
// another length than the linked scene rules the stash-box out. It reports
// false for a group to leave as it is, which pg then explains.
func (p *pruner) planSubmit(ctx context.Context, g ledger.Group, keeper *stash.Scene, pg *PruneGroup) bool {
	if !p.opts.SubmitFingerprints {
		return true
	}
	if p.submitFailed {
		pg.Skipped, pg.Reason = true, "fingerprints could not be submitted earlier in this run; run prune again, or without --submit-fingerprints"
		return false
	}
	if _, ok := p.client.(server.FingerprintSubmitter); !ok {
		pg.Skipped, pg.Reason = true, "this server cannot submit fingerprints"
		return false
	}
	rules, err := readLinkRules(ctx, p.l, g)
	if err != nil {
		pg.Errs = append(pg.Errs, err.Error())
		return false
	}
	var lengths []float64
	for _, f := range keeper.Files {
		lengths = append(lengths, f.Duration)
	}
	for _, lo := range pg.Losers {
		lengths = append(lengths, lo.Duration)
	}
	for _, link := range keeper.StashIDs {
		known := rules.known[stash.StashID{Endpoint: link.Endpoint, ID: link.ID}]
		if len(known) == 0 {
			pg.Unsubmitted = append(pg.Unsubmitted, link.Endpoint+": the linked scene's length is not known")
			continue
		}
		i := slices.IndexFunc(lengths, func(d float64) bool {
			return d <= 0 || !slices.ContainsFunc(known, func(k float64) bool { return evidence.LengthAgrees(d, k, evidence.DefaultTrimmed) })
		})
		if i >= 0 {
			pg.Unsubmitted = append(pg.Unsubmitted, fmt.Sprintf("%s: a copy runs %.0fs, the linked scene %.0fs", link.Endpoint, lengths[i], known[0]))
			continue
		}
		pg.Submitted = append(pg.Submitted, link.Endpoint)
	}
	return true
}

// submit sends what planSubmit settled.
func (p *pruner) submit(ctx context.Context, a *applier, keeperID string, pg *PruneGroup) error {
	for i, endpoint := range pg.Submitted {
		ctx, cancel := context.WithTimeout(ctx, submitTimeout)
		err := a.do(ctx, ledger.Mutation{
			Kind: "submit", Target: "scene " + keeperID, To: endpoint, Note: "fingerprints of the keeper and its copies",
		}, func(ctx context.Context) error {
			ok, err := p.client.(server.FingerprintSubmitter).SubmitFingerprints(ctx, endpoint, keeperID)
			if err == nil && !ok {
				err = errors.New("the server did not submit them")
			}
			return err
		})
		cancel()
		if err != nil {
			p.submitFailed = true
			pg.Submitted, pg.Unsubmitted = pg.Submitted[:i], append(pg.Unsubmitted, endpoint+": "+err.Error())
			return err
		}
	}
	return nil
}
