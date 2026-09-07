package evidence

import (
	"fmt"
	"math"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"github.com/Anastylosis/Custodian/internal/ledger"
)

// A stash_id conflict — two scenes carrying different stash_ids for one
// endpoint — is `rejected` on the evidence `scan` can see, because two
// different entries usually mean two different scenes. A stash-box says
// otherwise often enough to be worth asking: it carries the same scene
// twice when a studio re-releases it under another label, when a title is
// re-cut ("Mom" -> "Step-Mom"), when someone re-uploads a "FULL VERSION",
// or when two entries differ only in an apostrophe. `canon` has already
// fetched what the endpoint says about both entries; resolveConflict reads
// those two answers and decides whether the conflict is one scene after
// all.
//
// It is deliberately hard to satisfy. Saying "same scene" here lets `plan`
// choose a keeper and `apply` quarantine the other copy, so every doubt —
// a missing runtime, runtimes that disagree, titles numbered as different
// scenes of one release — leaves the group rejected.

// conflictResolution is resolveConflict's answer: the entry to treat as
// canonical for the group, and why it won.
type conflictResolution struct {
	Endpoint string
	Winner   string
	Losers   []string
	Why      string
}

// evidence renders the resolution as the row stored on the group. The
// generator is canonical_duration because that is what UpdateVerdict
// clears before writing, which keeps a re-run from stacking duplicates.
func (r conflictResolution) evidence() Evidence {
	return Evidence{
		Generator: "canonical_duration",
		Kind:      "stash_id_resolved",
		Detail: fmt.Sprintf("%s %s over %s — %s",
			r.Endpoint, r.Winner, strings.Join(r.Losers, ", "), r.Why),
	}
}

// resolveConflict decides whether the scenes of a group rejected for a
// stash_id conflict are one scene under two of the endpoint's entries.
//
// ids maps scene id to the stash_id that scene carries for endpoint, and
// canons holds every canonical row `canon` stored. It reports ok=false —
// leave the group rejected — unless all of:
//
//   - every scene has a canonical from this endpoint carrying a runtime;
//   - those runtimes agree within t (a re-cut is a different scene);
//   - no two titles are numbered as different scenes of one release
//     ("Forsaken, Scene #03" is not "Forsaken, Scene #04").
//
// The winner is the earliest release date — the original, not the
// re-release — and where the dates tie or are missing, the entry carrying
// more metadata, which also ranks a merged-away entry (returned stripped of
// performers, tags and urls) below the live one. A remaining tie falls to
// the lower stash_id so the answer never depends on map order.
func resolveConflict(g ledger.Group, endpoint string, ids map[string]string, canons map[string][]ledger.Canonical, t Tolerance) (conflictResolution, bool) {
	type entry struct {
		sceneID string
		stashID string
		canon   ledger.Canonical
	}

	entries := make([]entry, 0, len(g.SceneIDs))
	seen := map[string]bool{}
	for _, sceneID := range g.SceneIDs {
		stashID := ids[sceneID]
		if stashID == "" {
			return conflictResolution{}, false
		}
		c, ok := canonicalFrom(canons[sceneID], endpoint)
		if !ok {
			return conflictResolution{}, false
		}
		if seen[stashID] {
			continue
		}
		seen[stashID] = true
		entries = append(entries, entry{sceneID: sceneID, stashID: stashID, canon: c})
	}
	if len(entries) < 2 {
		return conflictResolution{}, false
	}

	for i := 0; i < len(entries); i++ {
		for j := i + 1; j < len(entries); j++ {
			a, b := entries[i].canon, entries[j].canon
			if !durationsAgree(a.Duration, b.Duration, t) {
				return conflictResolution{}, false
			}
			if differentSceneNumbers(a.Title, b.Title) {
				return conflictResolution{}, false
			}
		}
	}

	sort.Slice(entries, func(i, j int) bool {
		return entries[i].stashID < entries[j].stashID
	})

	dates := make([]string, len(entries))
	for i, e := range entries {
		dates[i] = e.canon.ReleaseDate
	}

	best, why := entries[0], ""
	if datesDecide(dates) {
		for _, e := range entries[1:] {
			if e.canon.ReleaseDate < best.canon.ReleaseDate {
				best = e
			}
		}
		why = "earliest release " + best.canon.ReleaseDate
	} else {
		for _, e := range entries[1:] {
			if e.canon.Richness > best.canon.Richness {
				best = e
			}
		}
		why = fmt.Sprintf("richer entry (%d)", best.canon.Richness)
		if dates[0] != "" && sameDates(dates) {
			why = "same release date " + dates[0] + ", " + why
		}
	}

	res := conflictResolution{Endpoint: endpoint, Winner: best.stashID, Why: why}
	for _, e := range entries {
		if e.stashID != best.stashID {
			res.Losers = append(res.Losers, e.stashID)
		}
	}
	return res, true
}

// datesDecide reports whether the release dates can pick a winner: every
// entry has one, and they are not all the same day. One missing date makes
// "earliest" meaningless, and identical dates — which is what a re-titled
// or re-cut entry of the same release carries — decide nothing.
func datesDecide(dates []string) bool {
	for _, d := range dates {
		if d == "" {
			return false
		}
	}
	return !sameDates(dates)
}

// sameDates reports whether every date is the first one.
func sameDates(dates []string) bool {
	for _, d := range dates[1:] {
		if d != dates[0] {
			return false
		}
	}
	return true
}

// canonicalFrom picks the row this endpoint produced, if it carries a
// runtime — a row without one says the scene was matched, not how long the
// entry is, and every comparison here is a comparison of runtimes.
func canonicalFrom(cs []ledger.Canonical, endpoint string) (ledger.Canonical, bool) {
	for _, c := range cs {
		if c.Source == "stash-box" && c.Origin == endpoint && c.Duration > 0 {
			return c, true
		}
	}
	return ledger.Canonical{}, false
}

// durationsAgree reports whether two of the endpoint's own runtimes are
// close enough to be the same scene. This is a stricter question than
// classify's: both numbers come from the stash-box, so a real difference
// between them is a different cut, not a trimmed copy.
func durationsAgree(a, b float64, t Tolerance) bool {
	limit := math.Min(t.Percent*math.Max(a, b), t.Seconds)
	return math.Abs(a-b) <= limit
}

// sceneNumberRE matches the numbering a stash-box puts on the scenes of one
// release: "Forsaken, Scene #03", "Vol 1", "Part 2", "Episode 4".
var sceneNumberRE = regexp.MustCompile(`(?i)\b(?:scene|part|episode|ep|vol|volume)\.?\s*#?\s*(\d{1,3})\b`)

// differentSceneNumbers reports whether two titles are numbered as
// different scenes of one release. Both titles must carry a number — a
// stash-box routinely omits it on one entry, and a missing number is not
// evidence of anything. Equal numbers, or numbers on only one side, are
// left to the other checks.
func differentSceneNumbers(a, b string) bool {
	na, oka := lastSceneNumber(a)
	nb, okb := lastSceneNumber(b)
	return oka && okb && na != nb
}

// lastSceneNumber returns the final scene number in a title. The last one
// wins because a release's own number comes first ("Vol 1 - Moving In,
// Scene #2").
func lastSceneNumber(title string) (int, bool) {
	m := sceneNumberRE.FindAllStringSubmatch(title, -1)
	if len(m) == 0 {
		return 0, false
	}
	n, err := strconv.Atoi(m[len(m)-1][1])
	if err != nil {
		return 0, false
	}
	return n, true
}
