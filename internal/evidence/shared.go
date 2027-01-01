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

// splitConfirmedParts puts a part the operator confirmed on its own in place of
// the group that holds it, and the copies left out in another. What was left
// out is ruled apart from the part, so the whole would only be dismissed.
func splitConfirmedParts(ctx context.Context, l *ledger.Ledger, groups []Group) ([]Group, error) {
	parts, err := l.ConfirmedParts(ctx)
	if err != nil || len(parts) == 0 {
		return groups, err
	}
	var out []Group
	for _, g := range groups {
		tokens := ledger.SignatureTokens(g.Signature)
		var files map[string]ledger.PrimaryFile
		rest := slices.Clone(g.SceneIDs)
		for _, part := range parts {
			if len(part) >= len(tokens) || slices.ContainsFunc(part, func(t string) bool { return !slices.Contains(tokens, t) }) {
				continue
			}
			if files == nil {
				if files, err = l.PrimaryFiles(ctx, g.SceneIDs); err != nil {
					return nil, fmt.Errorf("evidence: %w", err)
				}
			}
			in := func(id string) bool { return slices.Contains(part, ledger.SceneToken(id, files[id].Oshash)) }
			ids := slices.DeleteFunc(slices.Clone(g.SceneIDs), func(id string) bool { return !in(id) })
			if len(ids) != len(part) || len(ids) == len(g.SceneIDs) {
				continue // a byte-identical copy joined: not the files confirmed
			}
			sub, err := subgroup(ctx, l, g, ids, files)
			if err != nil {
				return nil, err
			}
			out = append(out, sub)
			rest = slices.DeleteFunc(rest, in)
		}
		switch {
		case files == nil || len(rest) == len(g.SceneIDs):
			out = append(out, g)
		case len(rest) > 1:
			sub, err := subgroup(ctx, l, g, rest, files)
			if err != nil {
				return nil, err
			}
			out = append(out, sub)
		}
	}
	return out, nil
}

// splitDismissedCopies puts the copies a dismissal left alone in place of the
// group it was made on, and the dismissed ones, where there are several, in
// another: each is judged on its own evidence. A group a further copy has
// joined stays whole, since nobody has said which side that one belongs to.
func splitDismissedCopies(ctx context.Context, l *ledger.Ledger, groups []Group) ([]Group, error) {
	rulings, err := l.PartDismissals(ctx)
	if err != nil || len(rulings) == 0 {
		return groups, err
	}
	var out []Group
	for _, g := range groups {
		sides, files, err := dismissedSides(ctx, l, g, rulings)
		if err != nil {
			return nil, err
		}
		if len(sides) == 0 {
			out = append(out, g)
		}
		for _, ids := range sides {
			sub, err := subgroup(ctx, l, g, ids, files)
			if err != nil {
				return nil, err
			}
			out = append(out, sub)
		}
	}
	return out, nil
}

// dismissedSides is the scenes of g to each side of the first ruling that
// splits it, without a side of one scene.
func dismissedSides(ctx context.Context, l *ledger.Ledger, g Group, rulings []ledger.Decision) (sides [][]string, files map[string]ledger.PrimaryFile, err error) {
	tokens := ledger.SignatureTokens(g.Signature)
	for _, d := range rulings {
		known, dismissed := ledger.SignatureTokens(d.Key), d.Out()
		isOut := func(t string) bool { return slices.Contains(dismissed, t) }
		if slices.ContainsFunc(tokens, func(t string) bool { return !slices.Contains(known, t) }) ||
			!slices.ContainsFunc(tokens, isOut) || !slices.ContainsFunc(tokens, func(t string) bool { return !isOut(t) }) {
			continue
		}
		if files, err = l.PrimaryFiles(ctx, g.SceneIDs); err != nil {
			return nil, nil, fmt.Errorf("evidence: %w", err)
		}
		var stay, out []string
		for _, id := range g.SceneIDs {
			if isOut(ledger.SceneToken(id, files[id].Oshash)) {
				out = append(out, id)
			} else {
				stay = append(stay, id)
			}
		}
		for _, side := range [][]string{stay, out} {
			if len(side) > 1 {
				sides = append(sides, side)
			}
		}
		return sides, files, nil
	}
	return nil, nil, nil
}

// subgroup is g narrowed to some of its scenes: what ties them together stays,
// what compares them is made again.
func subgroup(ctx context.Context, l *ledger.Ledger, g Group, ids []string, files map[string]ledger.PrimaryFile) (Group, error) {
	out := Group{SceneIDs: ids}
	generator := ""
	for _, e := range g.Evidence {
		generator = e.Generator
		if e.Kind != "duration_spread" && e.Kind != "stash_id_conflict" {
			out.Evidence = append(out.Evidence, e)
		}
	}
	var tokens []string
	var sizes []int64
	for i, id := range ids {
		tokens = append(tokens, ledger.SceneToken(id, files[id].Oshash))
		sizes = append(sizes, files[id].Size)
		for _, other := range ids[i+1:] {
			out.Evidence = append(out.Evidence, durationSpreadEvidenceFor(generator, files[id].Duration, files[other].Duration))
		}
	}
	conflicts, err := stashIDConflictEvidence(ctx, l, generator, ids)
	if err != nil {
		return Group{}, err
	}
	out.Evidence = append(out.Evidence, conflicts...)
	out.Signature = ledger.Signature(tokens)
	total, largest := sumAndLargest(sizes)
	out.Reclaimable = total - largest
	return out, nil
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
