// Package keeper chooses the best copy in a duplicate-candidate group
// (REBUILD.md §4.3). Pure: no Stash calls, no writes — it scores the
// scenes ledger.Groups already assembled and returns a plan.
package keeper

import (
	"fmt"
	"math"
	"slices"
	"sort"
	"strconv"
	"strings"

	"github.com/Anastylosis/Custodian/internal/confirm"
	"github.com/Anastylosis/Custodian/internal/ledger"
	stash "github.com/Anastylosis/stash-go"
)

// Step is one rule keeper.Choose evaluated, so a report can quote why a
// scene won or tied: "tier: 1080p vs 720p → 9904 wins",
// "bitrate: 14.5 vs 14.4 Mbps → tie under 10%".
type Step = ledger.Step

// Choice is the keeper Choose picked for one group, the scenes it beat, and
// the rule trail that decided it.
type Choice struct {
	Keeper string
	Losers []string
	Steps  []Step
}

// Rules configures how Choose ranks scenes within a group. Zero value is
// not useful on its own for Filed — see DefaultRules.
type Rules struct {
	// BitrateSignificance is the fraction of the higher bitrate below which
	// two files' bitrates count as a tie.
	BitrateSignificance float64
	// SizeSignificance is the fraction of the larger size below which two
	// files' sizes count as a tie.
	SizeSignificance float64
	// CodecPreference ranks video codecs best first. A codec absent from
	// the list ranks below every listed codec and ties against other
	// absent codecs.
	CodecPreference []string
	// StagingPrefixes marks a path as not-yet-filed when it starts with
	// any of these prefixes. Used to build the default Filed when Filed is
	// nil.
	StagingPrefixes []string
	// Filed reports whether path is already filed — the location tiebreak.
	// Nil means "anywhere". Whatever it answers, a path under a
	// StagingPrefixes prefix or inside QuarantineDir is never filed: see
	// FiledPredicate.
	Filed func(path string) bool
	// QuarantineDir is the configured quarantine directory, in the server's
	// path notation. A file inside it is never filed. Empty means none.
	QuarantineDir string
	// OldQuarantineDirs are earlier quarantine dirs (ledger.QuarantineDirs),
	// treated as the current one.
	OldQuarantineDirs []string
	// Cuts are scenes whose file a canonical judgement found shorter
	// (ledger.CutScenes); none of them is ever the keeper.
	Cuts map[string]string
	// Runtimes are the group's usable runtimes on file. A copy within the
	// trimmed line of all of them is whole; only without that is it held to
	// the other copies (Whole).
	Runtimes []float64
	// Complete are scenes whose file the operator marked complete: their
	// runtime check is lifted, which leaves the copy comparison.
	Complete map[string]bool
	// Merged is, per scene, the longest copy prune already merged into it.
	Merged map[string]float64

	// Eligible restricts Choose's keeper pool to these scene ids — the
	// completeness rule for a `partial` group (REBUILD.md §4.3):
	// completeness sits above the quality chain, so only copies that
	// matched their canonical duration compete on tier/bitrate/codec/size.
	// Every group member not in Eligible is still a loser. Nil or empty
	// means every scene is eligible, Choose's behaviour for `certain`
	// groups.
	Eligible []string
	// Chosen is the scene the operator named to keep. It wins over quality, not
	// over being short of the other copies or sitting in quarantine.
	Chosen string
}

// defaultCodecPreference ranks every codec Stash reports in this library,
// best first. It is a preference order, not an efficiency order: the two
// agree from av1 down to mpeg1video, but prores heads the list despite
// being the least efficient of the lot, because an intra-only mastering
// codec is the best copy to keep when one turns up in a group.
//
// The ordering below av1/hevc/h264/vp9 matters because the codec rule only
// fires when tier ties and bitrates are within BitrateSignificance. A
// legacy codec needs more bitrate than a modern one for the same picture,
// so a wmv3 sitting at an hevc's bitrate is the worse copy and loses here
// — but before this list ran past vp9, every legacy codec ranked equal-last
// and tied against every other, falling through to size instead.
//
// A codec absent from the list still ranks below every listed one, so an
// unrecognised codec loses to mpeg1video rather than beating it.
var defaultCodecPreference = []string{
	"prores",
	"av1",
	"hevc",
	"h264",
	"vp9",
	"vp8",
	"vc1",
	"wmv3",
	"mpeg4",
	"vp6f",
	"msmpeg4v3",
	"wmv2",
	"msmpeg4v2",
	"wmv1",
	"rv30",
	"flv1",
	"h263",
	"mpeg2video",
	"mpeg1video",
	"mjpeg",
}

// DefaultRules is REBUILD.md §4.3's starting point.
func DefaultRules() Rules {
	staging := []string{"/data/tmp", "/data/nosort"}
	return Rules{
		BitrateSignificance: 0.10,
		SizeSignificance:    0.10,
		CodecPreference:     defaultCodecPreference,
		StagingPrefixes:     staging,
		Filed:               filedFunc(staging),
	}
}

// FiledPredicate is the location rule's effective test: r.Filed, with any
// path under a StagingPrefixes prefix or inside QuarantineDir disqualified
// whatever r.Filed says. Exported because the multifile generator ranks the
// files of one scene by the same test Choose ranks scenes by.
//
// The composition is the point. A caller-supplied Filed — organize.Filed,
// which asks only whether the path sits under the library root — calls
// /data/tmp4/x.mp4 filed, because the staging directories live inside the
// library too. That made the location rule a no-op for every file in the
// library and pushed its groups down to the older-scene-id backstop. The
// quarantine directory lives inside the library root for the same reason
// (moveFiles must be able to reach it, REBUILD.md §4.4), and a file parked
// there is one custodian put aside to delete: the last copy a tiebreak
// should prefer.
func (r Rules) FiledPredicate() func(string) bool {
	prefixes := r.StagingPrefixes
	if prefixes == nil {
		prefixes = DefaultRules().StagingPrefixes
	}
	under := r.Filed
	if under == nil {
		under = func(string) bool { return true }
	}
	return func(path string) bool {
		return under(path) && !hasStagingPrefix(path, prefixes) && r.quarantineOf(path) == ""
	}
}

// quarantineNames lists the quarantine dirs holding ids' files, for a message.
func (r Rules) quarantineNames(files map[string]ledger.PrimaryFile, ids []string) string {
	var dirs []string
	for _, id := range ids {
		if d := r.quarantineOf(files[id].Path); d != "" && !slices.Contains(dirs, d) {
			dirs = append(dirs, d)
		}
	}
	if len(dirs) == 0 {
		return "quarantine"
	}
	return strings.Join(dirs, ", ")
}

// Quarantined reports whether p sits in the quarantine dir, current or earlier.
func (r Rules) Quarantined(p string) bool { return r.quarantineOf(p) != "" }

// quarantineOf is the quarantine dir, current or earlier, holding p, or "".
func (r Rules) quarantineOf(p string) string {
	if insideDir(p, r.QuarantineDir) {
		return r.QuarantineDir
	}
	for _, d := range r.OldQuarantineDirs {
		if insideDir(p, d) {
			return d
		}
	}
	return ""
}

// insideDir reports whether p lies inside dir, at a path boundary — so
// /data/_quarantine2/x is not inside /data/_quarantine. Both are strings in
// the Stash server's notation, which may be Windows's, so either separator
// ends a component and neither path/filepath nor path is asked.
func insideDir(p, dir string) bool {
	dir = strings.TrimRight(dir, `/\`)
	if dir == "" || !strings.HasPrefix(p, dir) {
		return false
	}
	rest := p[len(dir):]
	return strings.HasPrefix(rest, "/") || strings.HasPrefix(rest, `\`)
}

func filedFunc(stagingPrefixes []string) func(string) bool {
	return func(path string) bool { return !hasStagingPrefix(path, stagingPrefixes) }
}

func hasStagingPrefix(path string, prefixes []string) bool {
	for _, p := range prefixes {
		if strings.HasPrefix(path, p) {
			return true
		}
	}
	return false
}

// Choose picks the keeper in g by folding the rule chain — tier, bitrate,
// codec, size, filed location, identified, older scene id (final, always decides) —
// pairwise over every scene. Every scene but the keeper is a loser.
//
// Completeness is not a rule among those: for a `certain` group, whose
// durations already agree within tolerance, every member is a candidate on
// quality alone (r.Eligible nil). For a `partial` group, the caller sets
// r.Eligible to the scenes that matched their canonical duration (§4.3):
// only those compete on the chain above, a leading "completeness" Step
// records which ones, and every scene outside Eligible is still a loser.
//
// A scene absent from files cannot be judged, and neither can its group:
// ledger.PrimaryFiles leaves out a scene whose primary file is tombstoned,
// and the zero PrimaryFile standing in for it is a 0x0, 0-byte copy that
// loses every rule — a loser chosen without anyone having looked at its
// file. Choose then names no keeper and no losers, only a step saying which
// scene stopped it; `apply` refuses a group with no keeper stored. That holds
// for a scene outside Eligible too: it would be a loser either way, and a
// loser is what gets quarantined.
func Choose(g ledger.Group, files map[string]ledger.PrimaryFile, r Rules) Choice {
	ids := g.SceneIDs
	if len(ids) == 0 {
		return Choice{}
	}
	for _, id := range ids {
		if _, ok := files[id]; !ok {
			return Choice{Steps: []Step{{
				Rule:    "primary_file",
				Outcome: "no keeper",
				Detail:  fmt.Sprintf("scene %s has no live primary file", id),
			}}}
		}
	}
	r.Filed = r.FiledPredicate()

	pool := ids
	var outside []string
	for _, id := range ids {
		if r.quarantineOf(files[id].Path) == "" {
			outside = append(outside, id)
		}
	}
	if len(outside) == 0 {
		return Choice{Steps: []Step{{
			Rule: "location", Outcome: "no keeper",
			Detail: "every scene's file is inside " + r.quarantineNames(files, ids),
		}}}
	}
	// A file a canonical judgement found shorter is a cut until shown otherwise.
	var cutStep *Step
	measured := false
	for _, id := range outside {
		measured = measured || files[id].Duration > 0
	}
	others := func(self string) []float64 {
		var ds []float64
		for _, id := range g.SceneIDs {
			if id != self {
				ds = append(ds, files[id].Duration)
			}
			ds = append(ds, r.Merged[id])
		}
		return ds
	}
	shorter := func(id string) bool {
		d := files[id].Duration
		return d > 0 && !Whole(d, r.Runtimes, r.Complete[id], others(id))
	}
	var whole, cut []string
	for _, id := range outside {
		// A file never probed cannot be shown complete; beside one that was,
		// it is not the copy kept.
		if _, ok := r.Cuts[id]; ok || (measured && files[id].Duration <= 0) || shorter(id) {
			cut = append(cut, id)
		} else {
			whole = append(whole, id)
		}
	}
	if len(cut) > 0 {
		if len(whole) == 0 {
			return Choice{Steps: []Step{{
				Rule: "cut", Outcome: "no keeper",
				Detail: fmt.Sprintf("every copy outside quarantine (%s) was found shorter than a runtime on file or another copy — "+
					"`custodian canon` to fetch a runtime, `custodian groups complete <id>` if one is whole, or bring a longer copy out of quarantine, sync and plan again", strings.Join(cut, ", ")),
			}}}
		}
		cutStep = &Step{Rule: "cut", Outcome: "excluded: " + strings.Join(cut, ", "),
			Detail: "found shorter than its canonical runtime or another copy"}
		outside = whole
	}
	// A file in quarantine may be deleted by hand; it must never be the copy kept.
	var excluded *Step
	var in []string
	where := r.QuarantineDir
	for _, id := range ids {
		if d := r.quarantineOf(files[id].Path); d != "" {
			in, where = append(in, id), d
		}
	}
	if len(in) > 0 {
		excluded = &Step{Rule: "location", Outcome: "excluded: " + strings.Join(in, ", "),
			Detail: "file inside " + where}
	}
	pool = outside
	var completeness *Step
	if len(r.Eligible) > 0 {
		if len(filterEligible(pool, r.Eligible)) == 0 && len(filterEligible(ids, r.Eligible)) > 0 {
			return Choice{Steps: []Step{{
				Rule: "completeness", Outcome: "no keeper",
				Detail: "every complete copy is inside " + r.quarantineNames(files, filterEligible(ids, r.Eligible)) + " or found shorter than a runtime on file or another copy — bring one out of quarantine, sync and plan again",
			}}}
		}
		if restricted := filterEligible(pool, r.Eligible); len(restricted) > 0 {
			pool = restricted
		}
		completeness = &Step{
			Rule:    "completeness",
			Outcome: fmt.Sprintf("eligible: %s", strings.Join(pool, ", ")),
			Detail:  fmt.Sprintf("%d of %d scenes match canonical duration", len(pool), len(ids)),
		}
	}

	best := pool[0]
	var steps []Step
	if r.Chosen != "" {
		if !slices.Contains(pool, r.Chosen) {
			return Choice{Steps: []Step{{Rule: "chosen", Outcome: "no keeper",
				Detail: fmt.Sprintf("scene %s was chosen to be kept, but its file is in quarantine or shorter than another copy or a runtime on file — "+
					"`custodian groups complete %s` if it is whole, or confirm the group again without --keep", r.Chosen, r.Chosen)}}}
		}
		best, pool = r.Chosen, pool[:1]
		steps = []Step{{Rule: "chosen", Outcome: best + " wins", Detail: "named with `groups confirm --keep`"}}
	}
	for _, challenger := range pool[1:] {
		winner, cmpSteps := compare(best, challenger, files, r)
		steps = cmpSteps
		if winner == challenger {
			best = challenger
		}
	}
	if cutStep != nil {
		steps = append([]Step{*cutStep}, steps...)
	}
	if excluded != nil {
		steps = append([]Step{*excluded}, steps...)
	}
	if completeness != nil {
		// First, as every reader of a partial group's steps expects.
		steps = append([]Step{*completeness}, steps...)
	}

	losers := make([]string, 0, len(ids)-1)
	for _, id := range ids {
		if id != best {
			losers = append(losers, id)
		}
	}
	return Choice{Keeper: best, Losers: losers, Steps: steps}
}

// filterEligible returns the subset of ids that appears in eligible,
// preserving ids' order.
func filterEligible(ids, eligible []string) []string {
	set := make(map[string]bool, len(eligible))
	for _, id := range eligible {
		set[id] = true
	}
	out := make([]string, 0, len(ids))
	for _, id := range ids {
		if set[id] {
			out = append(out, id)
		}
	}
	return out
}

// compare runs the rule chain between aID and bID and returns the winning
// scene id plus every rule it evaluated, in order — leading ties, then the
// rule that decided.
func compare(aID, bID string, files map[string]ledger.PrimaryFile, r Rules) (string, []Step) {
	a, b := files[aID], files[bID]
	var steps []Step

	tierCmp, tierDetail, tierTie := compareTier(a, b)
	if !tierTie {
		winner := pick(aID, bID, tierCmp)
		return winner, append(steps, Step{Rule: "tier", Detail: tierDetail, Outcome: winner + " wins"})
	}
	steps = append(steps, Step{Rule: "tier", Detail: tierDetail, Outcome: "tie"})

	brCmp, brDetail := significance(a.BitRate, b.BitRate, r.BitrateSignificance, formatMbps)
	if brCmp != 0 {
		winner := pick(aID, bID, brCmp)
		return winner, append(steps, Step{Rule: "bitrate", Detail: brDetail, Outcome: winner + " wins"})
	}
	steps = append(steps, Step{Rule: "bitrate", Detail: brDetail, Outcome: "tie under " + pct(r.BitrateSignificance)})

	codecCmp, codecDetail := compareCodec(a.VideoCodec, b.VideoCodec, r.CodecPreference)
	if codecCmp != 0 {
		winner := pick(aID, bID, codecCmp)
		return winner, append(steps, Step{Rule: "codec", Detail: codecDetail, Outcome: winner + " wins"})
	}
	steps = append(steps, Step{Rule: "codec", Detail: codecDetail, Outcome: "tie"})

	sizeCmp, sizeDetail := significance(a.Size, b.Size, r.SizeSignificance, formatBytes)
	if sizeCmp != 0 {
		winner := pick(aID, bID, sizeCmp)
		return winner, append(steps, Step{Rule: "size", Detail: sizeDetail, Outcome: winner + " wins"})
	}
	steps = append(steps, Step{Rule: "size", Detail: sizeDetail, Outcome: "tie under " + pct(r.SizeSignificance)})

	locWinner, locDetail, locTie := compareFiled(aID, bID, a.Path, b.Path, r.Filed)
	if !locTie {
		return locWinner, append(steps, Step{Rule: "location", Detail: locDetail, Outcome: locWinner + " wins"})
	}
	steps = append(steps, Step{Rule: "location", Detail: locDetail, Outcome: "tie"})

	// Equally good copies: the one with a stash_id is the one someone matched
	// and, as a rule, named and filed.
	if a.Identified != b.Identified {
		winner := bID
		detail := "no stash_id vs stash_id"
		if a.Identified {
			winner, detail = aID, "stash_id vs no stash_id"
		}
		return winner, append(steps, Step{Rule: "identified", Detail: detail, Outcome: winner + " wins"})
	}
	steps = append(steps, Step{Rule: "identified", Detail: "both alike", Outcome: "tie"})

	winner, detail := olderSceneID(aID, bID)
	return winner, append(steps, Step{Rule: "scene_id", Detail: detail, Outcome: winner + " wins (final)"})
}

// compareTier judges resolution tier via stash.TierOf, so 1080-tier beats
// 720-tier but 1920x1080 vs 1920x1088 ties. cmp is 1 if a wins, -1 if b
// wins, 0 for a tie.
func compareTier(a, b ledger.PrimaryFile) (cmp int, detail string, tie bool) {
	ta, tb := stash.TierOf(a.Width, a.Height), stash.TierOf(b.Width, b.Height)
	detail = fmt.Sprintf("%s vs %s", ta, tb)
	if ta == tb {
		return 0, detail, true
	}
	if ta > tb {
		return 1, detail, false
	}
	return -1, detail, false
}

// significance compares a and b, formatted by detail, and reports a tie
// when their absolute difference is under threshold of the higher value.
// cmp is 1 if a wins, -1 if b wins, 0 for a tie.
func significance(a, b int64, threshold float64, format func(a, b int64) string) (cmp int, detail string) {
	detail = format(a, b)
	higher := a
	if b > higher {
		higher = b
	}
	diff := a - b
	if diff < 0 {
		diff = -diff
	}
	if higher <= 0 || float64(diff) < threshold*float64(higher) {
		return 0, detail
	}
	if a > b {
		return 1, detail
	}
	return -1, detail
}

func formatMbps(a, b int64) string {
	return fmt.Sprintf("%.1f vs %.1f Mbps", float64(a)/1_000_000, float64(b)/1_000_000)
}

func formatBytes(a, b int64) string {
	return fmt.Sprintf("%s vs %s", confirm.HumanBytes(a), confirm.HumanBytes(b))
}

// compareCodec ranks by preference, lower rank = better; a codec absent
// from preference ranks below every listed one. Returns 1 if a wins, -1 if
// b wins, 0 tie.
func compareCodec(a, b string, preference []string) (cmp int, detail string) {
	rank := buildCodecRank(preference)
	ra, aOK := rank[normalizeCodec(a)]
	if !aOK {
		ra = len(preference)
	}
	rb, bOK := rank[normalizeCodec(b)]
	if !bOK {
		rb = len(preference)
	}
	detail = fmt.Sprintf("%s vs %s", codecOrUnknown(a), codecOrUnknown(b))
	switch {
	case ra == rb:
		return 0, detail
	case ra < rb:
		return 1, detail
	default:
		return -1, detail
	}
}

func codecOrUnknown(c string) string {
	if c == "" {
		return "unknown"
	}
	return c
}

// buildCodecRank maps each normalized codec in preference to its rank
// (0 = best); any codec not listed ranks len(preference).
func buildCodecRank(preference []string) map[string]int {
	out := make(map[string]int, len(preference))
	for i, c := range preference {
		out[normalizeCodec(c)] = i
	}
	return out
}

// normalizeCodec mirrors the old internal/decide/scorer.go's normalizeCodec:
// lower-cases, strips '.'/'-', and maps Stash's "h265" alias to "hevc".
func normalizeCodec(c string) string {
	c = strings.ToLower(c)
	c = strings.ReplaceAll(c, ".", "")
	c = strings.ReplaceAll(c, "-", "")
	if c == "h265" {
		return "hevc"
	}
	return c
}

// compareFiled prefers a filed path (organize's already_correct) over an
// unfiled one, whatever r.Filed considers "filed" to mean.
func compareFiled(aID, bID, aPath, bPath string, filed func(string) bool) (winner, detail string, tie bool) {
	fa, fb := filed(aPath), filed(bPath)
	switch {
	case fa == fb && fa:
		return "", "both filed", true
	case fa == fb:
		return "", "both not filed", true
	case fa:
		return aID, "filed vs not filed", false
	default:
		return bID, "not filed vs filed", false
	}
}

// olderSceneID picks the numerically lower scene id — final, always
// decides, so a `certain` group never falls into review over a tie.
func olderSceneID(a, b string) (winner, detail string) {
	detail = fmt.Sprintf("%s vs %s", a, b)
	ai, aerr := strconv.ParseInt(a, 10, 64)
	bi, berr := strconv.ParseInt(b, 10, 64)
	if aerr == nil && berr == nil {
		if ai <= bi {
			return a, detail
		}
		return b, detail
	}
	if a <= b {
		return a, detail
	}
	return b, detail
}

func pct(f float64) string {
	return strconv.FormatFloat(f*100, 'g', -1, 64) + "%"
}

// pick returns aID if cmp is positive (a wins), else bID.
func pick(aID, bID string, cmp int) string {
	if cmp > 0 {
		return aID
	}
	return bID
}

// Short reports whether d falls short of than at the trimmed line, min(5%, 90 s).
func Short(d, than float64) bool { return d < than-math.Min(0.05*than, 90) }

// Whole is the one rule for a copy of duration d: within the trimmed line of
// every runtime on file it is whole, whatever the other copies run; with no
// runtime on file, or its runtime check lifted (complete), it must not be
// short of any other copy (others, durations ≤ 0 ignored).
func Whole(d float64, runtimes []float64, complete bool, others []float64) bool {
	if len(runtimes) > 0 && !complete {
		for _, rt := range runtimes {
			if Short(d, rt) {
				return false
			}
		}
		return true
	}
	if len(runtimes) > 0 {
		vouched := true
		for _, rt := range runtimes {
			vouched = vouched && !Short(d, rt)
		}
		if vouched {
			return true
		}
	}
	for _, o := range others {
		if o > 0 && Short(d, o) {
			return false
		}
	}
	return true
}

// LargestFirst orders groups for Overlaps: the larger of two overlapping
// groups decides their shared copies.
func LargestFirst(groups []ledger.Group) []int {
	order := make([]int, len(groups))
	for i := range order {
		order[i] = i
	}
	sort.SliceStable(order, func(a, b int) bool { return len(groups[order[a]].SceneIDs) > len(groups[order[b]].SceneIDs) })
	return order
}

// Overlaps chooses groups in LargestFirst order. A group sharing two or more
// scenes with one already given a keeper decides the same copies: it gets
// none, or apply would find each group's keeper among the other's losers.
type Overlaps struct{ decided []ledger.Group }

// Decided counts an applied group as deciding its copies: a group planned
// later that shares two of them waits for it.
func (o *Overlaps) Decided(g ledger.Group) { o.decided = append(o.decided, g) }

// Choose is Choose, with the overlap rule.
func (o *Overlaps) Choose(g ledger.Group, files map[string]ledger.PrimaryFile, r Rules) Choice {
	for _, d := range o.decided {
		var shared []string
		for _, id := range g.SceneIDs {
			if slices.Contains(d.SceneIDs, id) {
				shared = append(shared, id)
			}
		}
		if len(shared) >= 2 {
			return Choice{Steps: []Step{{Rule: "overlap", Outcome: "no keeper",
				Detail: fmt.Sprintf("scenes %s are also in group %s, which decides them", strings.Join(shared, ", "), d.Signature)}}}
		}
	}
	c := Choose(g, files, r)
	if c.Keeper != "" {
		o.decided = append(o.decided, g)
	}
	return c
}
