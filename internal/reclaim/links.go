package reclaim

import (
	"context"
	"fmt"
	"slices"

	"github.com/Anastylosis/Custodian/internal/evidence"
	"github.com/Anastylosis/Custodian/internal/ledger"
	stash "github.com/Anastylosis/stash-go"
)

// linkRules decide which stash-box links a union puts on the keeper, from
// what the ledger knows about the entries they lead to.
type linkRules struct {
	// length is the keeper's; 0 takes every link as it comes.
	length float64
	// winners is the entry judged the original, by endpoint, where the
	// group's scenes had two.
	winners map[string]string
	// known is how long the linked scene runs, and most copies of it.
	known map[stash.StashID][]float64
}

func readLinkRules(ctx context.Context, l *ledger.Ledger, g ledger.Group) (linkRules, error) {
	r := linkRules{winners: evidence.SettledLinks(g.Evidence), known: map[stash.StashID][]float64{}}
	files, err := l.PrimaryFiles(ctx, []string{g.Keeper})
	if err != nil {
		return r, err
	}
	keeper, ok := files[g.Keeper]
	if !ok {
		return r, nil
	}
	// A copy the user has called whole is right, and the entry's length not.
	whole, err := l.CompleteFor(ctx, keeper.Oshash, g.Keeper)
	if err != nil {
		return r, err
	}
	if !whole {
		r.length = keeper.Duration
	}
	canons, err := l.Canonicals(ctx, g.SceneIDs)
	if err != nil {
		return r, err
	}
	for _, cs := range canons {
		for _, c := range cs {
			if c.Source == "stash-box" && c.Duration > 0 {
				id := stash.StashID{Endpoint: c.Origin, ID: c.LookupKey}
				r.known[id] = append(r.known[id], c.Duration)
			}
		}
	}
	entries, err := l.Entries(ctx, g.SceneIDs...)
	if err != nil {
		return r, err
	}
	for _, es := range entries {
		for _, e := range es {
			if !e.Found || e.Duration <= 0 {
				continue
			}
			id := stash.StashID{Endpoint: e.Endpoint, ID: e.EntryID}
			r.known[id] = append(r.known[id], e.Duration)
			if len(e.Lengths) > 0 {
				r.known[id] = append(r.known[id], float64(e.Lengths[0].Seconds))
			}
		}
	}
	return r, nil
}

// wrong says why a link cannot be the keeper's, "" when it may be.
func (r linkRules) wrong(id stash.StashID) string {
	known := r.known[stash.StashID{Endpoint: id.Endpoint, ID: id.ID}]
	if r.length <= 0 || len(known) == 0 || slices.ContainsFunc(known, func(d float64) bool {
		return evidence.LengthAgrees(r.length, d, evidence.DefaultTrimmed)
	}) {
		return ""
	}
	return fmt.Sprintf("the linked scene runs %.0fs, the kept file %.0fs", known[0], r.length)
}

// union is stash.Union with the links decided by r.
func (r linkRules) union(keeper stash.Scene, losers []stash.Scene) (stash.SceneUpdate, []StashIDDrop) {
	var drops []StashIDDrop
	losers = slices.Clone(losers)
	for i := range losers {
		losers[i].StashIDs = slices.DeleteFunc(slices.Clone(losers[i].StashIDs), func(id stash.StashID) bool {
			if slices.ContainsFunc(keeper.StashIDs, func(k stash.StashID) bool { return k.Endpoint == id.Endpoint && k.ID == id.ID }) {
				return false
			}
			why := r.wrong(id)
			if why == "" {
				return false
			}
			if d := (StashIDDrop{Endpoint: id.Endpoint, Dropped: id.ID, Why: why}); !slices.Contains(drops, d) {
				drops = append(drops, d)
			}
			return true
		})
	}
	update, conflicts := stash.Union(keeper, losers, stash.DefaultUnionPolicy())
	for _, c := range conflicts {
		won := r.winners[c.Endpoint]
		if won == "" || won == c.Kept || !slices.ContainsFunc(conflicts, func(o stash.Conflict) bool { return o.Endpoint == c.Endpoint && o.Dropped == won }) {
			drops = append(drops, StashIDDrop{Endpoint: c.Endpoint, Kept: c.Kept, Dropped: c.Dropped})
			continue
		}
		ids := update.StashIDs
		if ids == nil {
			ids = keeper.StashIDs
		}
		ids = slices.Clone(ids)
		for i := range ids {
			if ids[i].Endpoint == c.Endpoint && ids[i].ID == c.Kept {
				ids[i] = stash.StashID{Endpoint: c.Endpoint, ID: won}
			}
		}
		update.StashIDs = ids
		for _, lost := range []string{c.Kept, c.Dropped} {
			if d := (StashIDDrop{Endpoint: c.Endpoint, Kept: won, Dropped: lost}); lost != won && !slices.Contains(drops, d) {
				drops = append(drops, d)
			}
		}
	}
	return update, drops
}
