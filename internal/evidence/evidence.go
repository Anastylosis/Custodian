// Package evidence turns ledger signals into duplicate-candidate groups.
// Generators emit evidence, not verdicts; a Policy reads the whole picture
// and judges (REBUILD.md §4.2).
package evidence

import (
	"context"
	"fmt"
	"math"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/Anastylosis/Custodian/internal/keeper"
	"github.com/Anastylosis/Custodian/internal/ledger"
)

// Evidence and Group are the ledger's persisted shape for a duplicate
// candidate; this package generates and judges them.
type Evidence = ledger.Evidence
type Group = ledger.Group
type Step = ledger.Step

// Verdict values a policy can reach. partial/mistag arrive from the
// canonical judgement Run and Rejudge share (judgeAgainstCanonicals), not
// from Judge.
const (
	Certain    = ledger.VerdictCertain
	Conflicted = ledger.VerdictConflicted
	Dismissed  = ledger.VerdictDismissed
	Probable   = ledger.VerdictProbable
	Rejected   = ledger.VerdictRejected
)

// Generator finds duplicate-candidate groups and the evidence behind them.
type Generator interface {
	Name() string
	Find(ctx context.Context, l *ledger.Ledger) ([]Group, error)
}

// Tolerance is how far two scene durations may disagree and still count as
// the same content: the smaller of a percentage of the longer one and a
// flat cap.
type Tolerance struct {
	Percent float64
	Seconds float64
}

// DefaultTolerance is REBUILD.md §4.2's starting point: min(2%, 120s).
var DefaultTolerance = Tolerance{Percent: 0.02, Seconds: 120}

// RuntimeTolerance is how close two runtimes on file must be to agree: never
// wider than the trimmed line, or a copy matching one would be a cut of the
// other and the group would keep nothing.
var RuntimeTolerance = Tolerance{Percent: 0.02, Seconds: 90}

// Policy judges a group's evidence into a verdict.
type Policy struct {
	Tolerance Tolerance
	// Trimmed is the threshold Run judges a group against its canonical
	// runtimes with, once every scene has one. The zero value means
	// DefaultTrimmed: a threshold of nothing would call every copy a clip.
	Trimmed Trimmed
	// QuarantineDir is the configured quarantine directory: a copy in it is
	// not counted as space a group could still free.
	QuarantineDir string
}

func (p Policy) trimmed() Trimmed {
	if p.Trimmed == (Trimmed{}) {
		return DefaultTrimmed
	}
	return p.Trimmed
}

// Judge sets Verdict and Reason from the set of evidence kinds a group
// carries (REBUILD.md §4.2):
//
//   - stash_id_conflict (scenes carry different stash_ids for the same
//     endpoint) -> rejected, wins over everything else;
//   - multifile_mismatch (files within one scene that are not provably the
//     same bytes) -> conflicted, whatever else the group carries: nothing
//     about durations or stash_ids makes two different files copies;
//   - multifile (files within one scene the generator has checked are
//     byte-equivalent) -> certain, no duration question;
//   - shared_stash_id -> certain/conflicted, from duration_spread agreement
//     (phase 2's original rule);
//   - else -> probable/conflicted from duration_spread agreement — a phash,
//     filename or title_date match with no stash_id corroboration yet.
//
// A group with no duration_spread evidence at all is never in conflict, so
// it lands on whichever side of the switch its other evidence puts it.
func (p Policy) Judge(g *Group) {
	if reason, ok := stashIDConflictReason(g); ok {
		g.Verdict = Rejected
		g.Reason = reason
		return
	}
	if reason, ok := evidenceDetail(g, "multifile_mismatch"); ok {
		g.Verdict = Conflicted
		g.Reason = reason
		return
	}
	if hasEvidenceKind(g, "multifile") {
		g.Verdict = Certain
		g.Reason = "byte-equivalent files attached to one scene"
		return
	}

	conflicted, worstDetail := p.durationConflict(g)
	switch {
	case conflicted:
		g.Verdict = Conflicted
		g.Reason = worstDetail
	case hasEvidenceKind(g, "shared_stash_id"):
		g.Verdict = Certain
		g.Reason = "durations agree"
	default:
		g.Verdict = Probable
		g.Reason = "durations agree"
	}
}

// durationConflict reports whether any duration_spread pair in g exceeds
// p.Tolerance, and the Detail of the worst-disagreeing pair.
func (p Policy) durationConflict(g *Group) (conflicted bool, worstDetail string) {
	var worstSpread float64
	for _, e := range g.Evidence {
		if e.Kind != "duration_spread" {
			continue
		}
		a, b, ok := parsePairDurations(e.Detail)
		if !ok {
			continue
		}
		if a <= 0 || b <= 0 {
			// Never probed: no measure can call the copies alike.
			return true, "a copy has no duration (never probed): " + e.Detail
		}
		longest := math.Max(a, b)
		spread := math.Abs(a - b)
		limit := math.Min(p.Tolerance.Percent*longest, p.Tolerance.Seconds)
		if spread > limit {
			conflicted = true
			if spread > worstSpread {
				worstSpread = spread
				worstDetail = e.Detail
			}
		}
	}
	return conflicted, worstDetail
}

// hasEvidenceKind reports whether g carries any evidence of the given kind.
func hasEvidenceKind(g *Group, kind string) bool {
	for _, e := range g.Evidence {
		if e.Kind == kind {
			return true
		}
	}
	return false
}

// stashIDConflictReason returns the Detail of g's stash_id_conflict
// evidence, if any.
func stashIDConflictReason(g *Group) (string, bool) {
	return evidenceDetail(g, "stash_id_conflict")
}

// evidenceDetail returns the Detail of g's first evidence of the given kind.
func evidenceDetail(g *Group, kind string) (string, bool) {
	for _, e := range g.Evidence {
		if e.Kind == kind {
			return e.Detail, true
		}
	}
	return "", false
}

// parsePairDurations reads the two seconds values out of a duration_spread
// evidence Detail formatted as "245s vs 1137s".
func parsePairDurations(detail string) (a, b float64, ok bool) {
	left, right, found := strings.Cut(detail, " vs ")
	if !found {
		return 0, 0, false
	}
	av, err1 := strconv.ParseFloat(strings.TrimSuffix(left, "s"), 64)
	bv, err2 := strconv.ParseFloat(strings.TrimSuffix(right, "s"), 64)
	if err1 != nil || err2 != nil {
		return 0, 0, false
	}
	return av, bv, true
}

// GeneratorSummary is one generator's yield within a scan: how many groups
// it found, and how many of those signatures the ledger had already seen
// from some earlier scan.
type GeneratorSummary struct {
	Found int
	New   int
	Known int
}

// Summary is what Run reports: groups and reclaimable bytes by verdict,
// plus each generator's own yield.
type Summary struct {
	Certain         int
	CertainBytes    int64
	Conflicted      int
	ConflictedBytes int64
	Dismissed       int
	DismissedBytes  int64
	Probable        int
	ProbableBytes   int64
	Rejected        int
	RejectedBytes   int64

	// Partial and Mistag count the groups whose scenes all carry a canonical
	// runtime, judged against it the way `rejudge` would.
	Partial      int
	PartialBytes int64
	Mistag       int
	MistagBytes  int64

	// MultifileMismatch counts, among Conflicted, the scenes holding several
	// files that are not the same bytes — a merge's leftovers, which the
	// operator has to look at in Stash because no rule here will pick one.
	MultifileMismatch int

	// VetoDismissed counts, among Dismissed, the groups dismissed only because
	// they hold a pair an earlier dismissal ruled apart.
	VetoDismissed      int
	VetoDismissedBytes int64

	// Settled counts groups the generators found again that `apply` or
	// `prune` has already acted on. They are left exactly as the acting run
	// recorded them, and judged by nobody.
	Settled    int
	Generators map[string]GeneratorSummary
	Duration   time.Duration
}

// Run executes every generator, merges their groups by signature so the
// same pair found by two generators accumulates evidence in one group
// instead of duplicating it, judges each merged group against p, applies
// any operator decision, holds the group against its canonical runtimes
// where it has them (judgeCanonical), and replaces the ledger's candidate
// groups for this run. Never talks to Stash on its own — generators that need the live
// server (phash) carry their own client; Run itself reads only what sync
// already mirrored.
func Run(ctx context.Context, l *ledger.Ledger, gens []Generator, p Policy) (Summary, error) {
	start := time.Now()

	runID, err := l.BeginRun(ctx, "scan", "")
	if err != nil {
		return Summary{}, fmt.Errorf("evidence: beginning run: %w", err)
	}

	existing, err := l.ExistingSignatures(ctx)
	if err != nil {
		return Summary{}, fmt.Errorf("evidence: reading existing signatures: %w", err)
	}

	// Groups apply or prune already acted on are not this run's to judge:
	// the losers' files moved but their oshashes did not, so the generators
	// still find them. Dropping them here keeps them out of the summary as
	// well as out of the ledger.
	settled, err := l.TerminalSignatures(ctx)
	if err != nil {
		return Summary{}, fmt.Errorf("evidence: reading settled signatures: %w", err)
	}

	index := map[string]*Group{}
	var order []string
	genSummaries := map[string]GeneratorSummary{}

	for _, gen := range gens {
		found, err := gen.Find(ctx, l)
		if err != nil {
			return Summary{}, fmt.Errorf("evidence: generator %s: %w", gen.Name(), err)
		}
		if found, err = splitConfirmedParts(ctx, l, found); err != nil {
			return Summary{}, err
		}
		if found, err = splitDismissedCopies(ctx, l, found); err != nil {
			return Summary{}, err
		}
		gs := GeneratorSummary{Found: len(found)}
		for _, fg := range found {
			if existing[fg.Signature] {
				gs.Known++
			} else {
				gs.New++
			}
			mergeGroup(index, &order, fg)
		}
		genSummaries[gen.Name()] = gs
	}

	stored, err := l.LiveVerdicts(ctx)
	if err != nil {
		return Summary{}, fmt.Errorf("evidence: reading stored verdicts: %w", err)
	}
	awaiting, err := l.ScenesAwaitingCanonical(ctx)
	if err != nil {
		return Summary{}, fmt.Errorf("evidence: %w", err)
	}
	heldFor, err := l.HeldGroups(ctx)
	if err != nil {
		return Summary{}, fmt.Errorf("evidence: %w", err)
	}

	vetoed := map[string]bool{}
	groups := make([]Group, 0, len(order))
	// The generators leave quarantined copies out, so their groups are counted
	// from the ledger, with those found again whole.
	aside, err := l.SetAside(ctx)
	if err != nil {
		return Summary{}, fmt.Errorf("evidence: %w", err)
	}
	settledSeen := map[string]bool{}
	for _, sig := range aside {
		settledSeen[sig] = true
	}
	for _, sig := range order {
		if settled[sig] {
			settledSeen[sig] = true
			continue
		}
		groups = append(groups, *index[sig])
	}

	for i := range groups {
		p.Judge(&groups[i])
		byPair, err := applyDecision(ctx, l, &groups[i])
		if err != nil {
			return Summary{}, err
		}
		if byPair {
			vetoed[groups[i].Signature] = true
		}
		if err := p.judgeCanonical(ctx, l, &groups[i], stored[groups[i].Signature], heldFor[groups[i].Signature], awaiting); err != nil {
			return Summary{}, err
		}
	}

	if err := p.freshSavings(ctx, l, groups); err != nil {
		return Summary{}, err
	}
	if err := l.ReplaceGroups(ctx, runID, groups); err != nil {
		return Summary{}, fmt.Errorf("evidence: replacing groups: %w", err)
	}
	if err := MarkScenes(ctx, l, runID); err != nil {
		return Summary{}, err
	}

	summary := summarize(groups)
	for _, g := range groups {
		if vetoed[g.Signature] && g.Verdict == Dismissed {
			summary.VetoDismissed++
			summary.VetoDismissedBytes += g.Reclaimable
		}
	}
	summary.Settled = len(settledSeen)
	summary.Generators = genSummaries
	summary.Duration = time.Since(start)

	if err := l.FinishRun(ctx, runID, ledger.RunSummary{
		Notes: fmt.Sprintf("certain %d, conflicted %d, dismissed %d, probable %d, rejected %d, partial %d, mistag %d",
			summary.Certain, summary.Conflicted, summary.Dismissed, summary.Probable, summary.Rejected,
			summary.Partial, summary.Mistag),
	}); err != nil {
		return Summary{}, fmt.Errorf("evidence: finishing run: %w", err)
	}

	return summary, nil
}

// freshSavings takes copies already in quarantine out of Reclaimable: moving
// them there was the saving, and the ledger that did it counts them.
func (p Policy) freshSavings(ctx context.Context, l *ledger.Ledger, groups []Group) error {
	dirs, err := l.QuarantineDirs(ctx)
	if err != nil {
		return fmt.Errorf("evidence: %w", err)
	}
	rules := keeper.Rules{QuarantineDir: p.QuarantineDir, OldQuarantineDirs: dirs}
	for i := range groups {
		if len(groups[i].SceneIDs) < 2 {
			continue // one scene's files: the generator chose among them
		}
		files, err := l.PrimaryFiles(ctx, groups[i].SceneIDs)
		if err != nil {
			return fmt.Errorf("evidence: %w", err)
		}
		var outside []int64
		for _, id := range groups[i].SceneIDs {
			if !rules.Quarantined(files[id].Path) {
				outside = append(outside, files[id].Size)
			}
		}
		if len(outside) < len(groups[i].SceneIDs) {
			total, largest := sumAndLargest(outside)
			groups[i].Reclaimable = total - largest
		}
	}
	return nil
}

// judgeCanonical holds a group against its scenes' canonical runtimes, the
// way Rejudge does and through the same judgeAgainstCanonicals, and lets that
// answer replace the one Judge reached from durations alone.
//
// REBUILD.md §4.2 lists canonical_duration among the generators, and says
// what it changes: "with a canonical runtime the question changes" — a copy
// within the trimmed threshold competes on quality, a shorter one is
// `partial`, a longer one `mistag`. That has to hold whichever command ran
// last. The two thresholds cross over: Tolerance's min(2%, 120s) is wider
// than Trimmed's min(5%, 90s) for anything past 75 minutes, so a scan blind
// to canonicals wrote a group `rejudge` had called `partial` back as
// `certain`, dropped the rows naming its complete copy, and left `plan` to
// choose between a scene and its cut on quality.
//
// The judgement is made afresh rather than carried over from the last run:
// the stored rows name scene ids, durations and canonicals as they were, and
// a sync since may have changed any of them.
//
// It reaches the verdicts Rejudge reads and no others. `dismissed` is the
// operator's. `probable` has no shared stash_id behind it, so its canonicals
// can only promote it to `certain` (promote), never make it `partial` or
// `mistag`. A group the operator confirmed is `certain` by now and is judged
// like any other; a `rejected` one must have its conflict settled first.
//
// Without usable canonicals the duration-only verdict can be `certain` for a
// cut, so a stored partial/mistag, or a group awaiting a refetch, goes to review.
func (p Policy) judgeCanonical(ctx context.Context, l *ledger.Ledger, g *Group, storedVerdict, held string, awaiting map[string]bool) error {
	switch g.Verdict {
	case Certain, Conflicted, Rejected, Probable:
	default:
		return nil
	}
	confirmed, err := confirmedDuplicate(ctx, l, g)
	if err != nil {
		return err
	}
	if g.Verdict == Probable {
		if !promotable(g, confirmed) {
			return nil
		}
		j, err := judgeAgainstCanonicals(ctx, l, *g, false, p.trimmed())
		if err != nil {
			return err
		}
		var evs []Evidence
		g.Verdict, g.Reason, evs = promote(j, g.SceneIDs, awaiting)
		g.Evidence = append(g.Evidence, evs...)
		return nil
	}
	j, err := judgeAgainstCanonicals(ctx, l, *g, g.Verdict == Rejected, p.trimmed())
	if err != nil {
		return err
	}
	switch j.State {
	case canonJudged:
		if !canonicalMayDecide(g, confirmed) {
			return nil
		}
	case canonMissing, canonUnresolved, canonSingleScene:
		var evs []Evidence
		switch {
		case derivedVerdict(storedVerdict):
			g.Verdict, g.Reason, evs = revert(storedVerdict, *g, g.Verdict)
		case g.Verdict != Rejected && (held != "" || g.Verdict == Certain && anyScene(g.SceneIDs, awaiting)):
			was := heldWas(held, storedVerdict)
			if was == "" {
				was = g.Verdict
			}
			g.Verdict, g.Reason, evs = Conflicted, holdReason(was), []Evidence{holdEvidence(was)}
		}
		g.Evidence = append(g.Evidence, evs...)
		return nil
	default:
		return nil
	}
	verdict, reason := confirmedVerdict(j, confirmed)
	verdict, reason, hold := awaitingCap(verdict, reason, g.SceneIDs, awaiting)
	g.Reason = standingReason(*g, verdict, reason)
	g.Verdict = verdict
	g.Evidence = append(append(g.Evidence, j.Evidence...), hold...)
	return nil
}

// confirmedDuplicate reports whether the operator confirmed g with `groups
// confirm`, read the way applyDecision reads it.
func confirmedDuplicate(ctx context.Context, l *ledger.Ledger, g *Group) (bool, error) {
	d, ok, err := l.GetDecision(ctx, g.Signature)
	if err != nil {
		return false, fmt.Errorf("evidence: reading decision for %s: %w", g.Signature, err)
	}
	return ok && d.Kind == "duplicate" && !hasEvidenceKind(g, "multifile_mismatch"), nil
}

// canonicalMayDecide: a canonical judgement moves a group to any verdict only
// when something besides a title, a filename or a picture ties its scenes
// together. FSS matches by title, so a title or filename group gets the same
// row on every scene by construction, and would otherwise be made `partial`
// or `mistag` on weaker evidence than leaves an agreeing pair `probable`.
// Such a group can only be promoted (promote).
func canonicalMayDecide(g *Group, confirmed bool) bool {
	return confirmed || hasEvidenceKind(g, "shared_stash_id") || hasEvidenceKind(g, "stash_id_conflict")
}

// CanonicalMayDecide is canonicalMayDecide for a group nobody confirmed.
func CanonicalMayDecide(g ledger.Group) bool { return canonicalMayDecide(&g, false) }

// confirmedVerdict keeps a confirmed group a duplicate without letting a cut
// win: a shorter copy beside complete ones makes it `partial`; a shorter copy
// with none complete, or beside a longer one, goes to review.
func confirmedVerdict(j canonicalJudgement, confirmed bool) (verdict, reason string) {
	if !confirmed || j.Verdict != ledger.VerdictMistag {
		return j.Verdict, j.Reason
	}
	var match, shorter, longer bool
	for _, s := range j.Judgements {
		switch s.Class {
		case classMatch:
			match = true
		case classShorter:
			shorter = true
		case classLonger:
			longer = true
		}
	}
	switch {
	case len(j.Judgements) == 0:
		return Conflicted, "confirmed, but a scene's sources disagree on its runtime"
	case shorter && match && !longer:
		return ledger.VerdictPartial, fmt.Sprintf("confirmed; scene %s matches canonical; other(s) shorter", matchedSceneIDs(j.Judgements))
	case shorter:
		return Conflicted, "confirmed, but a copy is shorter than its canonical and none can be shown complete — " + j.Reason
	default:
		return Certain, j.Reason
	}
}

func anyScene(ids []string, set map[string]bool) bool {
	for _, id := range ids {
		if set[id] {
			return true
		}
	}
	return false
}

// mergeGroup folds g into index by signature: a first sighting is copied in
// as-is; a repeat sighting (a different generator finding the same scenes)
// appends its evidence and steps, unions its scenes, and keeps the larger
// Reclaimable — the same underlying scenes should agree, but larger is the
// safe pick if a generator's own accounting ever drifts.
func mergeGroup(index map[string]*Group, order *[]string, g Group) {
	existing, ok := index[g.Signature]
	if !ok {
		copyG := g
		index[g.Signature] = &copyG
		*order = append(*order, g.Signature)
		return
	}
	existing.Evidence = append(existing.Evidence, g.Evidence...)
	existing.Steps = append(existing.Steps, g.Steps...)
	existing.SceneIDs = unionSceneIDs(existing.SceneIDs, g.SceneIDs)
	if g.Reclaimable > existing.Reclaimable {
		existing.Reclaimable = g.Reclaimable
	}
}

// unionSceneIDs merges and sorts two scene id lists — signature equality
// already implies the same underlying scenes, so this is mostly a dedupe.
func unionSceneIDs(a, b []string) []string {
	set := make(map[string]bool, len(a)+len(b))
	for _, id := range a {
		set[id] = true
	}
	for _, id := range b {
		set[id] = true
	}
	out := make([]string, 0, len(set))
	for id := range set {
		out = append(out, id)
	}
	sort.Strings(out)
	return out
}

// applyDecision overrides a group's verdict when the operator has already
// ruled on its signature: dismissed when they said it is not a duplicate,
// certain when they confirmed it is. Both survive a rescan because the
// signature is the group's file hashes, not its position in a run.
//
// A signature is the whole membership, though, and it changes whenever a
// copy arrives or leaves. A confirmation lapsing then is intended — that
// these files are one scene says nothing about a new one (REBUILD.md §4.1).
// A "not a duplicate" must not lapse: the two files the operator told apart
// would be judged from scratch inside the larger group, and one of them
// quarantined. So a group holding any pair an earlier decision ruled apart
// (ledger.VetoedPair) is dismissed too, its reason naming that decision —
// and that outranks a confirmation of the group itself, because being wrong
// in this direction costs nothing and `groups restore` lifts it. The group
// is dismissed whole rather than split around the pair: which of the two a
// third copy belongs with is exactly what nobody has looked at yet. Where the
// operator did say, splitDismissedCopies has split it before this.
func applyDecision(ctx context.Context, l *ledger.Ledger, g *Group) (byPair bool, err error) {
	d, ok, err := l.GetDecision(ctx, g.Signature)
	if err != nil {
		return false, fmt.Errorf("evidence: reading decision for %s: %w", g.Signature, err)
	}
	if ok && d.Vetoes() {
		g.Verdict = Dismissed
		g.Reason = decisionReason(d)
		return false, nil
	}

	veto, vetoed, err := l.VetoedPair(ctx, g.Signature)
	if err != nil {
		return false, fmt.Errorf("evidence: reading vetoed pairs for %s: %w", g.Signature, err)
	}
	if vetoed {
		g.Verdict = Dismissed
		g.Reason = ledger.VetoReason(veto)
		return true, nil
	}

	if !ok || d.Kind != "duplicate" {
		return false, nil
	}
	// `groups confirm` refuses a one-scene group, so this is a decision
	// recorded against the signature when it meant something else — the
	// primary file's oshash, before a merge put a second file beside it.
	// Confirming two scenes are one says nothing about these two files.
	if hasEvidenceKind(g, "multifile_mismatch") {
		return false, nil
	}
	g.Verdict = Certain
	g.Reason = decisionReason(d)
	return false, nil
}

// decisionReason is what a group says about the decision it carries: the
// operator's note, or the decision's value where they left none.
func decisionReason(d ledger.Decision) string {
	if d.Notes != "" {
		return d.Notes
	}
	return d.Value
}

func summarize(groups []Group) Summary {
	var s Summary
	for _, g := range groups {
		switch g.Verdict {
		case Certain:
			s.Certain++
			s.CertainBytes += g.Reclaimable
		case Conflicted:
			s.Conflicted++
			s.ConflictedBytes += g.Reclaimable
			if hasEvidenceKind(&g, "multifile_mismatch") {
				s.MultifileMismatch++
			}
		case Dismissed:
			s.Dismissed++
			s.DismissedBytes += g.Reclaimable
		case Probable:
			s.Probable++
			s.ProbableBytes += g.Reclaimable
		case Rejected:
			s.Rejected++
			s.RejectedBytes += g.Reclaimable
		case ledger.VerdictPartial:
			s.Partial++
			s.PartialBytes += g.Reclaimable
		case ledger.VerdictMistag:
			s.Mistag++
			s.MistagBytes += g.Reclaimable
		}
	}
	return s
}
