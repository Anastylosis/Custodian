package evidence

import (
	"fmt"
	"sort"
	"strings"

	"github.com/Anastylosis/Custodian/internal/ledger"
)

// promotedKind marks a `probable` group made `certain` because a runtime on
// file matches every copy (promote). Filed as canonical_duration, so the next
// judgement replaces it.
const promotedKind = "canonical_promoted"

// probableReason is Judge's reason for a `probable` group, which a promoted
// group goes back to when its runtimes stop vouching for it.
const probableReason = "durations agree"

// promotable reports whether g is a group promote speaks for: `probable` as
// the generators left it, or `certain` only because promote made it so.
// Anything a stash_id, a settled conflict or the operator ties together is
// judged the ordinary way.
func promotable(g *Group, confirmed bool) bool {
	if canonicalMayDecide(g, confirmed) || hasEvidenceKind(g, "multifile") || hasEvidenceKind(g, "multifile_mismatch") {
		return false
	}
	return g.Verdict == Probable || g.Verdict == Certain && hasEvidenceKind(g, promotedKind)
}

// promote is what a runtime from outside the library makes of a `probable`
// group: phash, filename or title_date found it and its copies run alike, and
// what usually makes such a pair two things is one of them being a longer or
// shorter cut. A runtime on file for every scene that every copy matches, the
// scenes' runtimes agreeing with each other, rules that out, and the group is
// `certain`. Anything less — a scene without a runtime, a copy off its
// runtime, runtimes that disagree, an answer waiting to be fetched again —
// leaves it `probable`: it is never made `partial` or `mistag` on this
// evidence, as a title match gives every scene the same answer.
func promote(j canonicalJudgement, ids []string, awaiting map[string]bool) (verdict, reason string, evs []Evidence) {
	if j.State != canonJudged || j.Verdict != Certain || anyScene(ids, awaiting) {
		return Probable, probableReason, nil
	}
	reason = "every copy matches the runtime on file: " + describeRuntimes(j.Canons, ids)
	evs = append(append([]Evidence(nil), j.Evidence...), Evidence{
		Generator: "canonical_duration", Kind: promotedKind, Detail: "probable -> certain: " + reason,
	})
	return Certain, reason, evs
}

// describeRuntimes names each distinct answer the group was judged on:
// source, runtime and how it was matched.
func describeRuntimes(canons map[string][]ledger.Canonical, ids []string) string {
	seen := map[string]bool{}
	var parts []string
	for _, id := range ids {
		for _, c := range canons[id] {
			p := fmt.Sprintf("%s %.0fs", orUnknown(c.Source), c.Duration)
			if c.MatchedBy != "" {
				p += " (" + c.MatchedBy + ")"
			}
			if !seen[p] {
				seen[p] = true
				parts = append(parts, p)
			}
		}
	}
	sort.Strings(parts)
	return strings.Join(parts, "; ")
}

// PromotedReason returns why a group was promoted from `probable`, or "".
func PromotedReason(g ledger.Group) string {
	d, _ := evidenceDetail(&g, promotedKind)
	return d
}
