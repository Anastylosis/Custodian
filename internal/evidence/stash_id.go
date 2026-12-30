package evidence

import (
	"context"
	"fmt"
	"slices"

	"github.com/Anastylosis/Custodian/internal/ledger"
)

// StashIDGenerator emits groups from stash-box entries shared by more than
// one live scene — near-proof of identity (REBUILD.md §4.2).
type StashIDGenerator struct{}

// Name identifies this generator in evidence rows and logs.
func (StashIDGenerator) Name() string { return "stash_id" }

// Find groups live scenes sharing one (endpoint, stash_id) pair.
func (StashIDGenerator) Find(ctx context.Context, l *ledger.Ledger) ([]Group, error) {
	clusters, err := l.SharedStashIDs(ctx)
	if err != nil {
		return nil, fmt.Errorf("evidence: stash_id: %w", err)
	}

	aside, err := l.SetAside(ctx)
	if err != nil {
		return nil, fmt.Errorf("evidence: stash_id: %w", err)
	}

	groups := make([]Group, 0, len(clusters))
	for _, c := range clusters {
		c.Scenes = slices.DeleteFunc(c.Scenes, func(sc ledger.ClusterScene) bool { return aside[sc.SceneID] != "" })
		if len(c.Scenes) < 2 {
			continue
		}
		g := stashIDGroup(c)
		// Sharing one endpoint's id does not outweigh another endpoint giving
		// the scenes different ids: that is a rejection's doubt.
		conflicts, err := stashIDConflictEvidence(ctx, l, "stash_id", g.SceneIDs)
		if err != nil {
			return nil, err
		}
		g.Evidence = append(g.Evidence, conflicts...)
		groups = append(groups, g)
	}
	return groups, nil
}

// stashIDGroup builds a candidate group from one cluster: the signature is
// the cluster's scenes' primary-file oshashes, sorted and joined by "+" (a
// scene without one contributes "scene:<id>" instead), stable across Stash
// scene-id churn. Reclaimable is every scene's primary-file size minus the
// largest — phase 2 does not choose a keeper, so this is an upper bound.
func stashIDGroup(c ledger.StashIDCluster) Group {
	sceneIDs := make([]string, len(c.Scenes))
	oshash := make(map[string]string, len(c.Scenes))
	sizes := make([]int64, len(c.Scenes))
	for i, sc := range c.Scenes {
		sceneIDs[i] = sc.SceneID
		oshash[sc.SceneID] = sc.Oshash
		sizes[i] = sc.Size
	}
	total, largest := sumAndLargest(sizes)

	evs := []Evidence{{
		Generator: "stash_id",
		Kind:      "shared_stash_id",
		Detail:    fmt.Sprintf("%s %s", c.Endpoint, c.StashID),
	}}
	for i := 0; i < len(c.Scenes); i++ {
		for j := i + 1; j < len(c.Scenes); j++ {
			evs = append(evs, durationSpreadEvidence(c.Scenes[i].Duration, c.Scenes[j].Duration))
		}
	}

	return Group{
		Signature:   groupSignature(sceneIDs, oshash),
		SceneIDs:    sceneIDs,
		Evidence:    evs,
		Reclaimable: total - largest,
	}
}

// durationSpreadEvidence is durationSpreadEvidenceFor pinned to "stash_id" —
// kept as its own name since tests reach it directly.
func durationSpreadEvidence(a, b float64) Evidence {
	return durationSpreadEvidenceFor("stash_id", a, b)
}
