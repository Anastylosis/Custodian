package reclaim

import (
	"context"
	"fmt"
	"strings"

	"github.com/Anastylosis/Custodian/internal/ledger"
	stash "github.com/Anastylosis/stash-go"
)

// StashIDDrop is a stash_id the union onto a keeper drops. With Kept, the
// group joined two scenes carrying different ids on one stash-box, which is
// that stash-box listing one scene twice. Without, it was a loser's link to a
// scene of another length than the keeper (Why): a wrong link stays behind.
type StashIDDrop struct {
	Signature string
	Endpoint  string
	Kept      string
	Dropped   string
	Why       string
}

// PlannedStashIDDrops is what apply's union will drop across groups, read
// from the ledger the way apply reads Stash: the keeper's ids first, then
// each loser's in the group's order.
func PlannedStashIDDrops(ctx context.Context, l *ledger.Ledger, groups []ledger.Group) ([]StashIDDrop, error) {
	var out []StashIDDrop
	for _, g := range groups {
		if g.Keeper == "" || len(g.SceneIDs) < 2 {
			continue
		}
		refs, err := l.SceneStashIDs(ctx, g.SceneIDs)
		if err != nil {
			return nil, err
		}
		scene := func(id string) stash.Scene {
			sc := stash.Scene{ID: id}
			for _, r := range refs[id] {
				sc.StashIDs = append(sc.StashIDs, stash.StashID{Endpoint: r.Endpoint, ID: r.StashID})
			}
			return sc
		}
		var losers []stash.Scene
		for _, id := range g.SceneIDs {
			if id != g.Keeper {
				losers = append(losers, scene(id))
			}
		}
		rules, err := readLinkRules(ctx, l, g)
		if err != nil {
			return nil, err
		}
		_, drops := rules.union(scene(g.Keeper), losers)
		for _, d := range drops {
			d.Signature = g.Signature
			out = append(out, d)
		}
	}
	return out, nil
}

// WriteStashIDDrops renders drops as the lines `plan` and `apply` lead with.
func WriteStashIDDrops(b *strings.Builder, drops []StashIDDrop, did bool) {
	if len(drops) == 0 {
		return
	}
	v := "would drop"
	if did {
		v = "dropped"
	}
	var double, wrong []StashIDDrop
	for _, d := range drops {
		if d.Kept != "" {
			double = append(double, d)
		} else {
			wrong = append(wrong, d)
		}
	}
	if len(double) > 0 {
		fmt.Fprintf(b, "stash_ids:  %s %d, where a group joined two entries of one stash-box — a duplicate entry there, worth reporting upstream:\n", v, len(double))
	}
	for _, d := range double {
		fmt.Fprintf(b, "  group %s %s: keeps %s, drops %s\n", shortSignature(d.Signature), d.Endpoint, d.Kept, d.Dropped)
	}
	if len(wrong) > 0 {
		fmt.Fprintf(b, "stash_ids:  %s %d that look wrong, so the keeper does not get them:\n", v, len(wrong))
	}
	for _, d := range wrong {
		fmt.Fprintf(b, "  group %s %s %s: %s\n", shortSignature(d.Signature), d.Endpoint, d.Dropped, d.Why)
	}
}

// WriteMistagTagging renders the mistag tagging as the line `plan` and
// `apply` lead with.
func WriteMistagTagging(b *strings.Builder, tag string, groups, scenes int, did bool) {
	if groups == 0 {
		return
	}
	v := "would add"
	if did {
		v = "added"
	}
	fmt.Fprintf(b, "mistag:     %s %s to %d %s in %d %s — their metadata to review, no file moves\n",
		v, tag, scenes, plural(scenes, "scene"), groups, plural(groups, "group"))
}

func plural(n int, word string) string {
	if n == 1 {
		return word
	}
	return word + "s"
}
