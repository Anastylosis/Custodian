package evidence

import (
	"context"
	"fmt"
	"slices"
	"sort"
	"strings"

	"github.com/Anastylosis/Custodian/internal/ledger"
)

// liveCopies is every live scene but those set aside in quarantine.
func liveCopies(ctx context.Context, l *ledger.Ledger) ([]ledger.SceneSignals, error) {
	scenes, err := l.LiveSceneSignals(ctx)
	if err != nil {
		return nil, err
	}
	aside, err := l.SetAside(ctx)
	if err != nil {
		return nil, err
	}
	return slices.DeleteFunc(scenes, func(sc ledger.SceneSignals) bool { return aside[sc.SceneID] != "" }), nil
}

// groupSignature is the signature rule every generator shares: sorted
// primary-file oshashes, "scene:<id>" when a scene's primary file carries
// none, joined by "+". Two generators that find the same scenes always
// produce the same signature, so Run's merge-by-signature step ties their
// evidence together instead of duplicating the group.
func groupSignature(sceneIDs []string, oshash map[string]string) string {
	tokens := make([]string, len(sceneIDs))
	for i, id := range sceneIDs {
		if h := oshash[id]; h != "" {
			tokens[i] = h
		} else {
			tokens[i] = "scene:" + id
		}
	}
	sort.Strings(tokens)
	return strings.Join(tokens, "+")
}

// durationSpreadEvidenceFor is durationSpreadEvidence generalized to any
// generator name.
func durationSpreadEvidenceFor(generator string, a, b float64) Evidence {
	spread := a - b
	if spread < 0 {
		spread = -spread
	}
	return Evidence{
		Generator: generator,
		Kind:      "duration_spread",
		Value:     &spread,
		Detail:    fmt.Sprintf("%gs vs %gs", a, b),
	}
}

// stashIDConflictEvidence checks whether the scenes in a group already carry
// different stash_ids for the same endpoint — a candidate stash-box
// mis-tag (REBUILD.md §4.2) — and returns one row per endpoint they disagree
// on, in endpoint order. Every one is reported because every one has to be
// settled before the rejection lifts (resolveRejection), and the operator
// reading the group should see the same list. It does NOT detect a shared
// stash_id: that case is the stash_id generator's own group, which Run's
// merge-by-signature step ties to this one automatically.
func stashIDConflictEvidence(ctx context.Context, l *ledger.Ledger, generator string, sceneIDs []string) ([]Evidence, error) {
	byScene, err := l.SceneStashIDs(ctx, sceneIDs)
	if err != nil {
		return nil, fmt.Errorf("evidence: %s: checking stash_id conflicts: %w", generator, err)
	}

	perEndpoint := map[string]map[string]bool{}
	var endpoints []string
	for _, refs := range byScene {
		for _, ref := range refs {
			if perEndpoint[ref.Endpoint] == nil {
				perEndpoint[ref.Endpoint] = map[string]bool{}
				endpoints = append(endpoints, ref.Endpoint)
			}
			perEndpoint[ref.Endpoint][ref.StashID] = true
		}
	}
	sort.Strings(endpoints)

	var out []Evidence
	for _, endpoint := range endpoints {
		ids := perEndpoint[endpoint]
		if len(ids) < 2 {
			continue
		}
		sorted := make([]string, 0, len(ids))
		for id := range ids {
			sorted = append(sorted, id)
		}
		sort.Strings(sorted)
		out = append(out, Evidence{
			Generator: generator,
			Kind:      "stash_id_conflict",
			Detail:    fmt.Sprintf("%s %s", endpoint, strings.Join(sorted, " vs ")),
		})
	}
	return out, nil
}

// sumAndLargest totals sizes and returns the largest — the Reclaimable
// upper bound shared by the cross-scene generators (total minus the copy
// that would be kept).
func sumAndLargest(sizes []int64) (total, largest int64) {
	for _, s := range sizes {
		total += s
		if s > largest {
			largest = s
		}
	}
	return total, largest
}

func floatPtr(v float64) *float64 { return &v }
