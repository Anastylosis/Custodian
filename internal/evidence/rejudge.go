package evidence

import (
	"context"
	"fmt"
	"math"
	"sort"
	"strings"
	"time"

	"github.com/Anastylosis/Custodian/internal/ledger"
)

// Trimmed is how far a copy may fall short of its canonical duration and
// still count as the same scene — a cut intro/outro, not a clip
// (REBUILD.md §0, "Trimmed copies"): match if |d-c| <= min(pct*c, seconds).
type Trimmed struct {
	Percent float64
	Seconds float64
}

// DefaultTrimmed is REBUILD.md §0's proposed threshold: <= 5% and <= 90s.
var DefaultTrimmed = Trimmed{Percent: 0.05, Seconds: 90}

// class is one scene's classification against its canonical duration.
type class int

const (
	classMatch class = iota
	classShorter
	classLonger
)

func (c class) label() string {
	switch c {
	case classMatch:
		return "match"
	case classShorter:
		return "shorter"
	default:
		return "longer"
	}
}

// RejudgeExample is one group Rejudge moved, kept for a short human-readable
// summary.
type RejudgeExample struct {
	Signature string
	From      string
	To        string
	Reason    string
}

// RejudgeSummary counts what Rejudge moved groups to, and a handful of
// examples.
type RejudgeSummary struct {
	ToCertain int
	ToPartial int
	ToMistag  int
	// Resolved counts the `rejected` groups whose stash_id conflict the
	// endpoint's own answers settled, freeing them to be classified like
	// any other group.
	Resolved int
	// Unjudged counts the groups left as they were because a scene in them
	// has no live primary file, so there was no duration to hold against its
	// canonical.
	Unjudged int
	// Reverted counts the `partial` and `mistag` groups sent back to review
	// because the canonicals they were judged on no longer count, and the
	// promoted groups sent back to `probable`.
	Reverted int
	// Promoted counts, among ToCertain, the `probable` groups a runtime on
	// file for every scene made `certain` (promote).
	Promoted int
	Examples []RejudgeExample
	Duration time.Duration
}

// maxExamples caps RejudgeSummary.Examples.
const maxExamples = 5

// Rejudge re-classifies every live group a canonical judgement can reach —
// `conflicted`, `certain` and `rejected` as `scan` left them, and `partial`
// and `mistag` as an earlier judgement did — that has a canonical duration
// for every one of its scenes: the canonical_duration generator from
// REBUILD.md §4.2. Run makes the same judgement at scan time, through the
// same judgeAgainstCanonicals; Rejudge is how canonicals fetched since, or a
// different threshold, reach the groups without a rescan.
//
// A `conflicted`, `certain` or `rejected` group without a canonical for every
// scene is left untouched, and so is a `rejected` one unless resolveConflict
// can show its two stash-box entries are one scene. A `partial` or `mistag`
// in the same position has lost what it stood on and goes back to review —
// see revert.
func Rejudge(ctx context.Context, l *ledger.Ledger, trimmed Trimmed) (RejudgeSummary, error) {
	start := time.Now()
	var sum RejudgeSummary

	var groups []ledger.Group
	for _, v := range []string{Conflicted, Certain, Rejected, ledger.VerdictPartial, ledger.VerdictMistag, ledger.VerdictQuarantined, Probable} {
		gs, err := l.Groups(ctx, ledger.GroupFilter{Verdict: v})
		if err != nil {
			return RejudgeSummary{}, fmt.Errorf("evidence: rejudge: %w", err)
		}
		groups = append(groups, gs...)
	}

	awaiting, err := l.ScenesAwaitingCanonical(ctx)
	if err != nil {
		return RejudgeSummary{}, fmt.Errorf("evidence: rejudge: %w", err)
	}

	for _, g := range groups {
		if g.Verdict == ledger.VerdictQuarantined {
			continue // applied: not rejudge's to move; markScenes covers its files
		}
		base, err := scanVerdict(ctx, l, g)
		if err != nil {
			return RejudgeSummary{}, err
		}
		j, err := judgeAgainstCanonicals(ctx, l, g, base == Rejected, trimmed)
		if err != nil {
			return RejudgeSummary{}, err
		}
		confirmed, err := confirmedDuplicate(ctx, l, &g)
		if err != nil {
			return RejudgeSummary{}, err
		}

		if promotable(&g, confirmed) {
			if err := rejudgePromotable(ctx, l, g, j, awaiting, &sum); err != nil {
				return RejudgeSummary{}, err
			}
			continue
		}

		newVerdict, reason := confirmedVerdict(j, confirmed)
		evs := j.Evidence
		if j.State == canonJudged {
			var hold []Evidence
			newVerdict, reason, hold = awaitingCap(newVerdict, reason, g.SceneIDs, awaiting)
			evs = append(evs, hold...)
		}
		// Without a stash_id, a settled conflict or a confirmation, a canonical
		// cannot make a duplicate; an older build promoted such groups anyway.
		if !canonicalMayDecide(&g, confirmed) && !hasEvidenceKind(&g, "multifile") {
			if g.Verdict != Certain && !derivedVerdict(g.Verdict) {
				continue
			}
			newVerdict, reason, evs = Conflicted, "no shared stash_id or confirmation ties these scenes together — was "+g.Verdict+"; run `custodian scan`", nil
			sum.Reverted++
		} else {
			switch j.State {
			case canonUnmeasured:
				sum.Unjudged++
				continue
			case canonMissing, canonUnresolved, canonSingleScene:
				hold, _ := evidenceDetail(&g, "canonical_hold")
				switch {
				case derivedVerdict(g.Verdict) || base == Rejected && g.Verdict != Rejected:
					newVerdict, reason, evs = revert(g.Verdict, g, base)
					sum.Reverted++
				case g.Verdict == Certain && (hold != "" || anyScene(g.SceneIDs, awaiting)):
					// The hold scan applies, so the two agree on the same ledger.
					newVerdict, reason, evs = Conflicted, holdReason(heldWas(hold, Certain)), []Evidence{holdEvidence(heldWas(hold, Certain))}
					sum.Reverted++
				default:
					continue
				}
			}
		}

		moved := newVerdict != g.Verdict
		if !moved && sameCanonicalEvidence(g, evs) {
			continue
		}
		reason = standingReason(g, newVerdict, reason)
		if err := l.UpdateVerdict(ctx, g.Signature, newVerdict, reason, evs); err != nil {
			return RejudgeSummary{}, fmt.Errorf("evidence: rejudge: %w", err)
		}
		if !moved {
			continue
		}

		// A conflict counts as settled when the group leaves `rejected`, not
		// each time a group that already left it is read again.
		if j.Resolved && g.Verdict == Rejected {
			sum.Resolved++
		}
		switch newVerdict {
		case Certain:
			sum.ToCertain++
		case ledger.VerdictPartial:
			sum.ToPartial++
		case ledger.VerdictMistag:
			sum.ToMistag++
		}
		if len(sum.Examples) < maxExamples {
			sum.Examples = append(sum.Examples, RejudgeExample{
				Signature: g.Signature, From: g.Verdict, To: newVerdict, Reason: reason,
			})
		}
	}

	if err := MarkScenes(ctx, l, 0); err != nil {
		return RejudgeSummary{}, err
	}
	sum.Duration = time.Since(start)
	return sum, nil
}

// rejudgePromotable is Rejudge for a group promote speaks for: promoted,
// left `probable`, or sent back to it.
func rejudgePromotable(ctx context.Context, l *ledger.Ledger, g ledger.Group, j canonicalJudgement, awaiting map[string]bool, sum *RejudgeSummary) error {
	if j.State == canonUnmeasured && g.Verdict == Probable {
		sum.Unjudged++
		return nil
	}
	newVerdict, reason, evs := promote(j, g.SceneIDs, awaiting)
	if newVerdict == g.Verdict && sameCanonicalEvidence(g, evs) {
		return nil
	}
	if err := l.UpdateVerdict(ctx, g.Signature, newVerdict, reason, evs); err != nil {
		return fmt.Errorf("evidence: rejudge: %w", err)
	}
	if newVerdict == g.Verdict {
		return nil
	}
	if newVerdict == Certain {
		sum.ToCertain++
		sum.Promoted++
	} else {
		sum.Reverted++
	}
	if len(sum.Examples) < maxExamples {
		sum.Examples = append(sum.Examples, RejudgeExample{
			Signature: g.Signature, From: g.Verdict, To: newVerdict, Reason: reason,
		})
	}
	return nil
}

// derivedVerdict reports whether v is a verdict only a canonical judgement
// reaches — one that stands on canonical_duration evidence and nothing else.
func derivedVerdict(v string) bool {
	return v == ledger.VerdictPartial || v == ledger.VerdictMistag
}

// scanVerdict answers the one thing Rejudge needs to know about what `scan`
// made of a group it is reading back as `partial` or `mistag`: was it
// `rejected`? That decides whether its stash_id conflict must be settled
// again before it is judged, and where it returns to when it cannot be.
//
// It is Policy.Judge's first rule and applyDecision, replayed on the evidence
// the scan stored: a stash_id_conflict rejects, unless the operator confirmed
// the group a duplicate. Any other group reads as `conflicted` — held for
// review — because the certain/conflicted line depends on the tolerance that
// scan was run with, which Rejudge does not know; the next scan redraws it.
//
// A `certain` or `conflicted` carrying a stash_id_conflict is settled again
// too: scan rejects such a group unless the operator confirmed it.
func scanVerdict(ctx context.Context, l *ledger.Ledger, g ledger.Group) (string, error) {
	if g.Verdict == Rejected {
		return Rejected, nil
	}
	notRejected := g.Verdict
	if derivedVerdict(g.Verdict) {
		notRejected = Conflicted
	}
	if _, conflict := stashIDConflictReason(&g); !conflict {
		return notRejected, nil
	}
	d, ok, err := l.GetDecision(ctx, g.Signature)
	if err != nil {
		return "", fmt.Errorf("evidence: rejudge: reading decision for %s: %w", g.Signature, err)
	}
	if ok && d.Kind == "duplicate" {
		return notRejected, nil
	}
	return Rejected, nil
}

// revert is where a `partial` or `mistag` group goes when it can no longer
// be judged against canonicals: a scene's stash_id was corrected and its
// stored runtime stopped counting, a source withdrew its answer, or the
// stash-box no longer says the group's two entries are one scene. The
// verdict and its canonical_duration rows go together — `plan` reads a
// partial group's complete copies out of those rows, and `apply` acts on
// `partial` by default, so leaving either behind keeps a quarantine
// plannable on an answer custodian has itself stopped trusting.
func revert(was string, g ledger.Group, base string) (verdict, reason string, evs []Evidence) {
	if base == Rejected {
		detail, _ := stashIDConflictReason(&g)
		return Rejected, detail, nil
	}
	return Conflicted, holdReason(was), []Evidence{holdEvidence(was)}
}

// holdEvidence marks a group held for review because the canonicals it was
// judged on stopped counting. Filed as canonical_duration so the next real
// judgement replaces it; until then scan and rejudge keep the group out of
// `certain`, even after canon has dropped the rows that are gone.
func holdEvidence(was string) Evidence {
	return Evidence{Generator: "canonical_duration", Kind: "canonical_hold", Detail: "held for review, was " + was}
}

// heldWas reads the verdict a hold row recorded, else falls back.
func heldWas(detail, fallback string) string {
	if was, ok := strings.CutPrefix(detail, "held for review, was "); ok {
		return was
	}
	return fallback
}

func holdReason(was string) string {
	return "held for review until its canonical runtimes are fetched again — was " + was +
		"; run `custodian canon`, then `custodian rejudge`, or decide it with `custodian groups confirm`"
}

// standingReason keeps the reason a group already has when a canonical
// judgement agrees with its verdict. A `certain` that stays `certain` may be
// the operator's own confirmation, and their note is worth more on the group
// than "matches canonical duration"; the canonical rows say the rest. A
// `partial` or `mistag` reason names scenes and runtimes, so it follows the
// judgement even when the verdict does not move.
func standingReason(g ledger.Group, verdict, reason string) string {
	if verdict == g.Verdict && !derivedVerdict(verdict) && g.Reason != "" {
		return g.Reason
	}
	return reason
}

// sameCanonicalEvidence reports whether g already carries exactly the
// canonical_duration rows a judgement produced, so an idle Rejudge writes
// nothing. Compared as sorted details: the rows' order is not part of what
// they say.
func sameCanonicalEvidence(g ledger.Group, evs []Evidence) bool {
	var have, want []string
	for _, e := range g.Evidence {
		if e.Generator == "canonical_duration" {
			have = append(have, e.Detail)
		}
	}
	for _, e := range evs {
		want = append(want, e.Detail)
	}
	sort.Strings(have)
	sort.Strings(want)
	if len(have) != len(want) {
		return false
	}
	for i := range have {
		if have[i] != want[i] {
			return false
		}
	}
	return true
}

// canonicalState says how far judging a group against its canonicals got.
type canonicalState int

const (
	// canonJudged: the group has a verdict from its canonical runtimes.
	canonJudged canonicalState = iota
	// canonMissing: not every scene has a canonical carrying a runtime.
	canonMissing
	// canonUnresolved: the group is rejected for a stash_id conflict the
	// endpoint's own answers do not settle.
	canonUnresolved
	// canonUnmeasured: a scene has no live primary file, or one with no
	// duration — nothing to hold against the canonical.
	canonUnmeasured
	// canonSingleScene: the group is one scene — a multifile group. A
	// canonical runtime can say one scene's metadata is off; it cannot say
	// whether that scene's files are copies of each other, which is the only
	// question such a group asks. Judged anyway, a scene matching its own
	// runtime would make a `certain` of files the generator had just refused
	// to call the same.
	canonSingleScene
)

// canonicalJudgement is judgeAgainstCanonicals' answer. Verdict, Reason and
// Evidence are set only when State is canonJudged.
type canonicalJudgement struct {
	State    canonicalState
	Verdict  string
	Reason   string
	Evidence []Evidence
	// Resolved says the judgement went through a settled stash_id conflict.
	Resolved bool
	// Judgements is each scene's class, when the group got that far, and
	// Canons the rows it was judged on.
	Judgements []sceneJudgement
	Canons     map[string][]ledger.Canonical
}

// judgeAgainstCanonicals is the judgement `scan` and `rejudge` share, so the
// two can never disagree about a group: read the scenes' canonicals, settle
// the stash_id conflict first when the group is rejected for one, measure
// every scene's primary file, and classify (judgeGroup). It reads the ledger
// and writes nothing.
func judgeAgainstCanonicals(ctx context.Context, l *ledger.Ledger, g ledger.Group, rejected bool, trimmed Trimmed) (canonicalJudgement, error) {
	if len(g.SceneIDs) < 2 {
		return canonicalJudgement{State: canonSingleScene}, nil
	}
	canons, err := l.Canonicals(ctx, g.SceneIDs)
	if err != nil {
		return canonicalJudgement{}, fmt.Errorf("evidence: rejudge: %w", err)
	}
	canons = usableCanonicals(canons)
	if !everySceneHasCanonical(g.SceneIDs, canons) {
		return canonicalJudgement{State: canonMissing}, nil
	}

	var resolutions []conflictResolution
	if rejected {
		res, ok, err := resolveRejection(ctx, l, g, canons)
		if err != nil {
			return canonicalJudgement{}, err
		}
		if !ok {
			return canonicalJudgement{State: canonUnresolved}, nil
		}
		resolutions = res
	}

	files, err := l.PrimaryFiles(ctx, g.SceneIDs)
	if err != nil {
		return canonicalJudgement{}, fmt.Errorf("evidence: rejudge: %w", err)
	}
	if !everySceneHasDuration(g.SceneIDs, files) {
		return canonicalJudgement{State: canonUnmeasured}, nil
	}

	verdict, reason, judgements := judgeGroup(g, files, canons, trimmed)
	j := canonicalJudgement{State: canonJudged, Verdict: verdict, Reason: reason, Judgements: judgements, Canons: canons}
	for _, res := range resolutions {
		j.Evidence = append(j.Evidence, res.evidence())
		j.Resolved = true
	}
	for _, sj := range judgements {
		j.Evidence = append(j.Evidence, canonicalDurationEvidence(sj))
	}
	return j, nil
}

// resolveRejection asks resolveConflict whether a `rejected` group's
// stash_id conflict is one scene under two of an endpoint's entries — once
// for EVERY endpoint the group's scenes disagree on, and all of them must
// say yes. A library linked to two stash-boxes can hold two scenes that one
// endpoint files as a re-upload of each other and the other files as two
// releases; the second opinion is exactly the doubt a rejection exists to
// keep.
//
// The endpoints are read from the scenes' current stash_ids, not from the
// group's evidence: a ledger scanned before the generators reported every
// conflicting endpoint carries a row for the first one only. The evidence
// still has to be there — a group rejected for anything else is left alone.
func resolveRejection(ctx context.Context, l *ledger.Ledger, g ledger.Group, canons map[string][]ledger.Canonical) ([]conflictResolution, bool, error) {
	if _, ok := stashIDConflictReason(&g); !ok {
		return nil, false, nil
	}

	refs, err := l.SceneStashIDs(ctx, g.SceneIDs)
	if err != nil {
		return nil, false, fmt.Errorf("evidence: rejudge: reading stash_ids: %w", err)
	}
	conflicts, ok := conflictingEndpoints(g.SceneIDs, refs)
	if !ok || len(conflicts) == 0 {
		return nil, false, nil
	}

	sceneRefs, err := l.SceneRefs(ctx, g.SceneIDs)
	if err != nil {
		return nil, false, fmt.Errorf("evidence: rejudge: reading studios: %w", err)
	}
	studios := make(map[string]string, len(sceneRefs))
	for _, r := range sceneRefs {
		studios[r.ID] = r.Studio
	}

	out := make([]conflictResolution, 0, len(conflicts))
	for _, c := range conflicts {
		res, ok := resolveConflict(g, c.endpoint, c.ids, studios, canons, RuntimeTolerance)
		if !ok {
			return nil, false, nil
		}
		out = append(out, res)
	}
	return out, true, nil
}

// endpointConflict is one endpoint the scenes of a group disagree on, and
// the stash_id each scene carries for it.
type endpointConflict struct {
	endpoint string
	ids      map[string]string
}

// conflictingEndpoints lists, in endpoint order, every endpoint on which the
// given scenes carry more than one stash_id. It reports ok=false when one
// scene carries two different ids for a conflicting endpoint: there is then
// no single entry to hold that scene to, and nothing to resolve against.
func conflictingEndpoints(sceneIDs []string, refs map[string][]ledger.StashIDRef) ([]endpointConflict, bool) {
	byEndpoint := map[string]*endpointConflict{}
	distinct := map[string]map[string]bool{}
	ambiguous := map[string]bool{}
	for _, sceneID := range sceneIDs {
		for _, r := range refs[sceneID] {
			c := byEndpoint[r.Endpoint]
			if c == nil {
				c = &endpointConflict{endpoint: r.Endpoint, ids: map[string]string{}}
				byEndpoint[r.Endpoint] = c
				distinct[r.Endpoint] = map[string]bool{}
			}
			if have, ok := c.ids[sceneID]; ok && have != r.StashID {
				ambiguous[r.Endpoint] = true
			}
			c.ids[sceneID] = r.StashID
			distinct[r.Endpoint][r.StashID] = true
		}
	}

	var out []endpointConflict
	for endpoint, c := range byEndpoint {
		if len(distinct[endpoint]) < 2 {
			continue
		}
		if ambiguous[endpoint] {
			return nil, false
		}
		out = append(out, *c)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].endpoint < out[j].endpoint })
	return out, true
}

// usableCanonicals drops canonical rows carrying no runtime. A stash-box
// entry frequently has no duration, and `canon` stores the row regardless —
// it still records that the scene was matched. Judging against one is worse
// than not judging at all: classify measures against a canonical of 0, so
// every real duration reads as longer than canonical and the group is forced
// to `mistag`, which is exactly the verdict that says the metadata is wrong.
// Dropping the row instead leaves the scene with no canonical, so Rejudge
// skips its group and the scan's own verdict stands.
func usableCanonicals(in map[string][]ledger.Canonical) map[string][]ledger.Canonical {
	out := make(map[string][]ledger.Canonical, len(in))
	for id, cs := range in {
		kept := make([]ledger.Canonical, 0, len(cs))
		for _, c := range cs {
			if c.Duration > 0 {
				kept = append(kept, c)
			}
		}
		if len(kept) > 0 {
			out[id] = kept
		}
	}
	return out
}

func everySceneHasCanonical(ids []string, canons map[string][]ledger.Canonical) bool {
	if len(ids) == 0 {
		return false
	}
	for _, id := range ids {
		if len(canons[id]) == 0 {
			return false
		}
	}
	return true
}

// everySceneHasDuration reports whether every scene has a live primary file
// with a measured duration. ledger.PrimaryFiles leaves out a scene whose
// primary is tombstoned, and a map miss reads as a duration of zero — which
// classify calls "shorter", making a `partial` of the group with that scene
// as the clip. A file Stash could not probe carries the same zero. Neither is
// a measurement, so the group is not judged at all.
func everySceneHasDuration(ids []string, files map[string]ledger.PrimaryFile) bool {
	for _, id := range ids {
		if f, ok := files[id]; !ok || f.Duration <= 0 {
			return false
		}
	}
	return true
}

// sceneJudgement is one scene's classification against its canonical
// duration.
type sceneJudgement struct {
	SceneID string
	Actual  float64
	Canon   float64
	Source  string
	Origin  string
	Class   class
}

// judgeGroup classifies every scene in g against its canonical(s) and folds
// the classifications into a group verdict, per REBUILD.md §4.2:
//
//   - a scene whose own canonical rows disagree with each other -> the
//     whole group is `mistag`, reason "sources disagree";
//   - two scenes whose canonicals disagree with each other -> `mistag`,
//     reason naming both scenes and both runtimes (canonicalsDisagree);
//   - all scenes match -> `certain` (quality decides from here);
//   - at least one match and every other is shorter -> `partial`;
//   - any scene longer than its canonical -> `mistag`, reason quoting the
//     worst-disagreeing scene's durations.
func judgeGroup(g ledger.Group, files map[string]ledger.PrimaryFile, canons map[string][]ledger.Canonical, t Trimmed) (verdict, reason string, judgements []sceneJudgement) {
	for _, id := range g.SceneIDs {
		if _, _, disagree := sceneCanonical(canons[id], t); disagree {
			return ledger.VerdictMistag, "sources disagree", nil
		}
		judgements = append(judgements, worstClass(id, files[id].Duration, canons[id], t))
	}

	if a, b, disagree := canonicalsDisagree(judgements, canons, t); disagree {
		return ledger.VerdictMistag,
			fmt.Sprintf("authorities give these scenes different runtimes: scene %s %.0fs (%s) vs scene %s %.0fs (%s)",
				a.SceneID, a.Canon, orUnknown(a.Source), b.SceneID, b.Canon, orUnknown(b.Source)),
			judgements
	}

	anyMatch, anyLonger := false, false
	var worst sceneJudgement
	worstDiff := -1.0
	for _, j := range judgements {
		switch j.Class {
		case classMatch:
			anyMatch = true
		case classLonger:
			anyLonger = true
		}
		if diff := math.Abs(j.Actual - j.Canon); diff > worstDiff {
			worstDiff, worst = diff, j
		}
	}

	switch {
	case allMatch(judgements):
		return Certain, "matches canonical duration", judgements
	case anyMatch && !anyLonger:
		return ledger.VerdictPartial, fmt.Sprintf("scene %s matches canonical; other(s) shorter", matchedSceneIDs(judgements)), judgements
	default:
		return ledger.VerdictMistag,
			fmt.Sprintf("scene %s: %.0fs vs canonical %.0fs", worst.SceneID, worst.Actual, worst.Canon),
			judgements
	}
}

// canonicalsDisagree reports the pair of scenes whose canonical runtimes are
// furthest apart, when any pair is further apart than one scene's runtime
// told twice could be.
//
// Classifying each scene against its own canonical answers "is this file a
// full copy of what its metadata says it is?". It never asked whether the
// scenes' metadata says they are the same thing — and different canonicals
// per scene are normal: FSS answers per title, several stash-box endpoints
// each have their own entry, and a filename or title_date group shares no
// stash_id at all. A 600s scene matching a 600s entry beside a 1200s scene
// matching a 1200s entry is two scenes, each correctly catalogued; called
// `certain` it cost one of them. With one scene short of its own, unrelated,
// canonical it came out `partial`, with that scene named the clip.
//
// The line is durationsAgree under RuntimeTolerance, min(2%, 90s) — the
// rule resolveConflict holds two stash-box entries to, not Trimmed — between
// rows of one source and origin. Two scenes are held to a source they share;
// only with none in common are different sources compared, and then at
// Trimmed, the line sceneCanonical draws between sources on one scene. REBUILD.md
// §0 defines the trimmed threshold for a *copy* against its canonical: a
// file can lose an intro, an authority's runtime cannot, so a real gap
// between two authorities is a different cut or a different scene. Sharing
// resolveConflict's rule also means a conflict it settles is never bounced
// here on the same two numbers. RuntimeTolerance rather than the scan's own
// --tolerance flags, as resolveRejection uses, so `scan` and `rejudge` cannot
// draw the line differently.
//
// The verdict is `mistag` — ledger.VerdictMistag's own words, "the group's
// canonicals disagree with each other": the fix is looking at the metadata,
// and `apply` deletes nothing for it.
func canonicalsDisagree(js []sceneJudgement, canons map[string][]ledger.Canonical, t Trimmed) (a, b sceneJudgement, disagree bool) {
	worst := -1.0
	for i := 0; i < len(js); i++ {
		for k := i + 1; k < len(js); k++ {
			if scenesAgree(canons[js[i].SceneID], canons[js[k].SceneID], t) {
				continue
			}
			if gap := math.Abs(js[i].Canon - js[k].Canon); gap > worst {
				worst, a, b, disagree = gap, js[i], js[k], true
			}
		}
	}
	return a, b, disagree
}

// scenesAgree reports whether two scenes' canonical rows can describe one
// scene: on a source and origin both have, by RuntimeTolerance; with none in
// common, any pair of rows within Trimmed.
func scenesAgree(ra, rb []ledger.Canonical, t Trimmed) bool {
	shared := false
	for _, x := range ra {
		for _, y := range rb {
			if x.Source == y.Source && x.Origin == y.Origin {
				shared = true
				if durationsAgree(x.Duration, y.Duration, RuntimeTolerance) {
					return true
				}
			}
		}
	}
	if shared {
		return false
	}
	for _, x := range ra {
		for _, y := range rb {
			if math.Abs(x.Duration-y.Duration) <= math.Min(t.Percent*math.Max(x.Duration, y.Duration), t.Seconds) {
				return true
			}
		}
	}
	return false
}

// worstClass classifies a scene against each of its rows and keeps the worst:
// two sources may differ by the trimmed line between them, and a file judged
// only against the longer-lenient one could be a cut of the other.
func worstClass(id string, actual float64, cs []ledger.Canonical, t Trimmed) sceneJudgement {
	rank := map[class]int{classMatch: 0, classShorter: 1, classLonger: 2}
	var worst sceneJudgement
	for i, c := range cs {
		j := sceneJudgement{SceneID: id, Actual: actual, Canon: c.Duration, Source: c.Source, Origin: c.Origin, Class: classify(actual, c.Duration, t)}
		if i == 0 || rank[j.Class] > rank[worst.Class] {
			worst = j
		}
	}
	return worst
}

func allMatch(js []sceneJudgement) bool {
	for _, j := range js {
		if j.Class != classMatch {
			return false
		}
	}
	return true
}

func matchedSceneIDs(js []sceneJudgement) string {
	var ids []string
	for _, j := range js {
		if j.Class == classMatch {
			ids = append(ids, j.SceneID)
		}
	}
	return strings.Join(ids, ", ")
}

// classify compares a scene's actual duration d against its canonical c:
// match within the trimmed tolerance, shorter or longer beyond it.
func classify(d, c float64, t Trimmed) class {
	diff := math.Abs(d - c)
	limit := math.Min(t.Percent*c, t.Seconds)
	switch {
	case diff <= limit:
		return classMatch
	case d < c:
		return classShorter
	default:
		return classLonger
	}
}

// LengthAgrees reports whether a file this long can be the whole of a scene
// whose known runtime is canon, by the line Rejudge draws.
func LengthAgrees(actual, canon float64, t Trimmed) bool {
	return classify(actual, canon, t) == classMatch
}

// sceneCanonical picks one scene's canonical value from its (possibly
// several) canonical rows. More than one row disagreeing by more than the
// trimmed tolerance is reported as such — REBUILD.md §4.2's "sources
// disagree" example (stash-box 1137s vs FSS 600s).
func sceneCanonical(cs []ledger.Canonical, t Trimmed) (value float64, source string, disagree bool) {
	if len(cs) == 0 {
		return 0, "", false
	}
	value, source = cs[0].Duration, cs[0].Source
	for _, c := range cs[1:] {
		limit := math.Min(t.Percent*math.Max(c.Duration, value), t.Seconds)
		if math.Abs(c.Duration-value) > limit {
			return 0, "", true
		}
	}
	return value, source, false
}

// canonicalDurationEvidence is the per-scene evidence.Rejudge stores
// (REBUILD.md §4.2: "Evidence rows canonical_duration per scene with detail
// 'source: c s'"). The scene id leads Detail because candidate_evidence has
// no scene_id column; plan.go's completeSceneIDs parses this same prefix to
// build a `partial` group's Eligible set.
func canonicalDurationEvidence(j sceneJudgement) Evidence {
	val := j.Canon
	return Evidence{
		Generator: "canonical_duration",
		Kind:      "canonical_duration",
		Detail: fmt.Sprintf("%s: %s: %.0fs actual vs %.0fs canonical (%s)",
			j.SceneID, orUnknown(j.Source), j.Actual, j.Canon, j.Class.label()),
		Value: &val,
	}
}

func orUnknown(s string) string {
	if s == "" {
		return "unknown"
	}
	return s
}

// CompleteSceneIDs returns the scene ids a `partial` group's
// canonical_duration evidence classified "match" — the Eligible set `plan`
// restricts internal/keeper.Choose to for that group.
func CompleteSceneIDs(g ledger.Group) []string {
	var out []string
	for _, e := range g.Evidence {
		if e.Generator != "canonical_duration" || !strings.HasSuffix(e.Detail, "(match)") {
			continue
		}
		id, _, ok := strings.Cut(e.Detail, ":")
		if !ok {
			continue
		}
		out = append(out, strings.TrimSpace(id))
	}
	return out
}

// MarkScenes measures every scene in a live group, whatever its group's
// verdict or how far its group could be judged, against each answer on file
// for it, at the default trimmed line whatever the command line says. A file
// shorter than an answer is marked for that answer; a file matching an answer
// lifts that answer's mark and no other. plan never keeps a marked file, so
// this alone decides whether a cut can be kept.
func MarkScenes(ctx context.Context, l *ledger.Ledger, runID int64) error {
	ids, err := l.LiveGroupScenes(ctx)
	if err != nil {
		return fmt.Errorf("evidence: %w", err)
	}
	canons, files, err := measured(ctx, l, ids)
	if err != nil {
		return err
	}
	for _, id := range ids {
		// A file never probed (no duration) cannot be shown complete: against
		// a runtime it classifies short, and is marked until it is measured.
		f, ok := files[id]
		if !ok {
			continue
		}
		// A mark seeded at upgrade names no endpoint, so no answer can show it
		// is that endpoint's; it stays until `groups complete`.
		for _, c := range canons[id] {
			switch classify(f.Duration, c.Duration, DefaultTrimmed) {
			case classShorter:
				err = markFrom(ctx, l, id, f.Duration, c, id, runID)
			case classMatch:
				err = l.ClearCutFrom(ctx, id, c.Source, c.Origin, id)
			}
			if err != nil {
				return fmt.Errorf("evidence: %w", err)
			}
		}
	}
	return markAcrossGroups(ctx, l, canons, files, runID)
}

// markAcrossGroups measures each copy in a group plan can act on against
// every copy's answers too: those groups are tied by a stash_id, a settled
// conflict or the operator, so a runtime one copy has is the scene's, and a
// copy with none of its own could otherwise never be found short. It only
// marks; it runs after the per-scene pass, so its marks stand.
func markAcrossGroups(ctx context.Context, l *ledger.Ledger, canons map[string][]ledger.Canonical, files map[string]ledger.PrimaryFile, runID int64) error {
	for _, v := range []string{Certain, ledger.VerdictPartial, ledger.VerdictQuarantined} {
		groups, err := l.Groups(ctx, ledger.GroupFilter{Verdict: v})
		if err != nil {
			return fmt.Errorf("evidence: %w", err)
		}
		for _, g := range groups {
			for _, id := range g.SceneIDs {
				f, ok := files[id]
				if !ok {
					continue
				}
				for _, other := range g.SceneIDs {
					if other == id {
						continue
					}
					for _, c := range canons[other] {
						var err error
						switch classify(f.Duration, c.Duration, DefaultTrimmed) {
						case classShorter:
							err = markFrom(ctx, l, id, f.Duration, c, other, runID)
						case classMatch:
							// Only the answer that accused can acquit.
							err = l.ClearCutFrom(ctx, id, c.Source, c.Origin, other)
						}
						if err != nil {
							return fmt.Errorf("evidence: %w", err)
						}
					}
				}
			}
		}
	}
	return nil
}

func markFrom(ctx context.Context, l *ledger.Ledger, id string, actual float64, c ledger.Canonical, accuser string, runID int64) error {
	whose := ""
	if accuser != id {
		whose = " of scene " + accuser
	}
	detail := fmt.Sprintf("%.0fs vs %.0fs canonical (%s%s)", actual, c.Duration, orUnknown(c.Source), whose)
	if actual <= 0 {
		detail = fmt.Sprintf("never measured (no duration) vs %.0fs canonical (%s%s)", c.Duration, orUnknown(c.Source), whose)
	}
	return l.MarkCut(ctx, id, ledger.CutMark{Source: c.Source, Origin: c.Origin, Accuser: accuser, Canon: c.Duration, Detail: detail}, runID)
}

// measured reads the usable canonicals and primary files of ids in chunks,
// below SQLite's limit on bound variables.
func measured(ctx context.Context, l *ledger.Ledger, ids []string) (map[string][]ledger.Canonical, map[string]ledger.PrimaryFile, error) {
	canons := map[string][]ledger.Canonical{}
	files := map[string]ledger.PrimaryFile{}
	for start := 0; start < len(ids); start += 500 {
		chunk := ids[start:min(start+500, len(ids))]
		c, err := l.Canonicals(ctx, chunk)
		if err != nil {
			return nil, nil, fmt.Errorf("evidence: %w", err)
		}
		for k, v := range usableCanonicals(c) {
			canons[k] = v
		}
		f, err := l.PrimaryFiles(ctx, chunk)
		if err != nil {
			return nil, nil, fmt.Errorf("evidence: %w", err)
		}
		for k, v := range f {
			files[k] = v
		}
	}
	return canons, files, nil
}

// awaitingCap keeps a group out of `certain` while one of its scenes has an
// answer canon has yet to fetch again: judged on the rest alone, the lenient
// source could be the only one left.
func awaitingCap(verdict, reason string, ids []string, awaiting map[string]bool) (string, string, []Evidence) {
	if verdict != Certain || !anyScene(ids, awaiting) {
		return verdict, reason, nil
	}
	return Conflicted, holdReason(Certain), []Evidence{holdEvidence(Certain)}
}
