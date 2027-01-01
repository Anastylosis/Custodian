package evidence

import (
	"fmt"
	"math"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"github.com/Anastylosis/Custodian/internal/ledger"
	"github.com/Anastylosis/Custodian/internal/textmatch"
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
// scenes of one release, entries nothing positively ties together — leaves
// the group rejected.
//
// Agreeing runtimes are necessary and prove nothing. A phash group only
// exists because its files already run within a second of each other
// (scan.duration_diff_seconds), so for the generator that produces most
// rejections the runtime test passes by construction; on its own it turned
// "the stash-box says these are two scenes" into "certain" for any two
// scenes of one length. The entries must also be identified with each other
// (identifiedAs), and that on every endpoint the scenes disagree on
// (resolveRejection).

// conflictResolution is resolveConflict's answer: the entry that reads as
// the original, why, and what ties the entries together. `apply` puts Winner
// on the keeper, whichever copy carried it (SettledLinks).
type conflictResolution struct {
	Endpoint string
	Winner   string
	Losers   []string
	Why      string
	// Identity is the positive evidence the entries are one scene — see
	// identifiedAs.
	Identity string
}

// evidence renders the resolution as the row stored on the group. The
// generator is canonical_duration because that is what UpdateVerdict
// clears before writing, which keeps a re-run from stacking duplicates.
func (r conflictResolution) evidence() Evidence {
	return Evidence{
		Generator: "canonical_duration",
		Kind:      "stash_id_resolved",
		Detail: fmt.Sprintf("%s %s over %s — %s; %s",
			r.Endpoint, r.Winner, strings.Join(r.Losers, ", "), r.Identity, r.Why),
	}
}

// SettledLinks reads back which stash_id won on each endpoint a group's
// scenes disagreed on.
func SettledLinks(evs []ledger.Evidence) map[string]string {
	out := map[string]string{}
	for _, e := range evs {
		if e.Kind != "stash_id_resolved" {
			continue
		}
		if f := strings.Fields(e.Detail); len(f) > 2 && f[2] == "over" {
			out[f[0]] = f[1]
		}
	}
	return out
}

// resolveConflict decides whether the scenes of a group rejected for a
// stash_id conflict are one scene under two of the endpoint's entries.
//
// ids maps scene id to the stash_id that scene carries for endpoint, studios
// maps scene id to the scene's own studio in Stash, and canons holds every
// canonical row `canon` stored. It reports ok=false — leave the group
// rejected — unless all of:
//
//   - every scene has a canonical from this endpoint carrying a runtime;
//   - those runtimes agree within t (a re-cut is a different scene);
//   - no two titles are numbered as different scenes of one release
//     ("Some Title, Scene #03" is not "Some Title, Scene #04");
//   - every two entries are positively identified with each other
//     (identifiedAs).
//
// The winner is the earliest release date — the original, not the
// re-release — and where the dates tie or are missing, the entry carrying
// more metadata, which also ranks a merged-away entry (returned stripped of
// performers, tags and urls) below the live one. A remaining tie falls to
// the lower stash_id so the answer never depends on map order.
func resolveConflict(g ledger.Group, endpoint string, ids, studios map[string]string, canons map[string][]ledger.Canonical, t Tolerance) (conflictResolution, bool) {
	var entries []*conflictEntry
	byStashID := map[string]*conflictEntry{}
	for _, sceneID := range g.SceneIDs {
		stashID := ids[sceneID]
		if stashID == "" {
			return conflictResolution{}, false
		}
		c, ok := canonicalFrom(canons[sceneID], endpoint)
		if !ok {
			return conflictResolution{}, false
		}
		studio := strings.TrimSpace(studios[sceneID])
		if e, seen := byStashID[stashID]; seen {
			// Two scenes under one entry that Stash files under different
			// studios: the entry has no one studio to compare.
			if !strings.EqualFold(e.studio, studio) {
				e.studio = ""
			}
			continue
		}
		e := &conflictEntry{stashID: stashID, canon: c, studio: studio}
		byStashID[stashID] = e
		entries = append(entries, e)
	}
	if len(entries) < 2 {
		return conflictResolution{}, false
	}

	identity := identityTitles
	for i := 0; i < len(entries); i++ {
		for j := i + 1; j < len(entries); j++ {
			a, b := entries[i], entries[j]
			if !durationsAgree(a.canon.Duration, b.canon.Duration, t) {
				return conflictResolution{}, false
			}
			if differentSceneNumbers(a.canon.Title, b.canon.Title) {
				return conflictResolution{}, false
			}
			how, ok := identifiedAs(*a, *b)
			if !ok {
				return conflictResolution{}, false
			}
			if how != identityTitles {
				identity = how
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

	res := conflictResolution{Endpoint: endpoint, Winner: best.stashID, Why: why, Identity: identity}
	for _, e := range entries {
		if e.stashID != best.stashID {
			res.Losers = append(res.Losers, e.stashID)
		}
	}
	return res, true
}

// conflictEntry is one of the endpoint's entries in a conflict: what the
// endpoint says about it, and the studio Stash files its scene under.
type conflictEntry struct {
	stashID string
	canon   ledger.Canonical
	studio  string
}

// The two ways identifiedAs ties entries together, as they read on the
// group's stash_id_resolved row.
const (
	identityTitles     = "titles match"
	identityDateStudio = "same release date and studio"
)

// identifiedAs is the positive half of resolveConflict: something that says
// two entries ARE one scene, where the runtime and numbering checks only
// fail to say they are not. Either
//
//   - the endpoint's titles are equivalent under textmatch — the apostrophe,
//     the "Step-" prefix, the plural: a provable class, never a character
//     ratio. An entry without a title is equivalent to nothing; or
//   - the endpoint gives both the same full release date AND Stash files
//     both scenes under the same studio — the re-upload with "FULL VERSION"
//     bolted on, the entry whose title lost its scene number. The studio is
//     the scene's own in Stash because a canonical row stores none; a scene
//     with no studio agrees with nobody.
//
// A re-release under another title and another date passes neither, and
// stays rejected: from here it cannot be told from a different scene of the
// same length, and `groups confirm` is one command for the operator who can.
func identifiedAs(a, b conflictEntry) (string, bool) {
	if textmatch.Key(a.canon.Title) != "" && textmatch.Key(b.canon.Title) != "" &&
		textmatch.Equivalent(a.canon.Title, b.canon.Title) {
		return identityTitles, true
	}
	da, db := releaseDay(a.canon.ReleaseDate), releaseDay(b.canon.ReleaseDate)
	if da != "" && da == db && a.studio != "" && strings.EqualFold(a.studio, b.studio) {
		return identityDateStudio, true
	}
	return "", false
}

// releaseDay is the YYYY-MM-DD of a release date, or "" when the source
// gave less than a day — two entries sharing "2014" share very little.
func releaseDay(date string) string {
	if len(date) < 10 {
		return ""
	}
	return date[:10]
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

// The numbering a stash-box puts on the scenes of one release. Arabic or
// roman, because "Part II" and "Part 2" are the same claim:
//
//   - labelledNumberRE: "Some Title, Scene #03", "Vol. 1", "Pt. 2",
//     "Part II", "Episode 4", "Chapter 3";
//   - seasonEpisodeRE: "S01E02", read as one number so S01E02 is not S02E02;
//   - hashNumberRE: a bare "#3";
//   - trailingNumberRE: a title that simply ends in one — "Some Title 2",
//     "Some Title II" — which is how a sequel is usually told from the
//     original. At most three digits, so a year is not a number.
var (
	labelledNumberRE = regexp.MustCompile(`(?i)\b(?:scene|part|pt|episode|ep|vol|volume|chapter|season)\.?\s*#?\s*(\d{1,3}|[ivx]+)\b`)
	seasonEpisodeRE  = regexp.MustCompile(`(?i)\bs(\d{1,2})\s*e(\d{1,3})\b`)
	hashNumberRE     = regexp.MustCompile(`#\s*(\d{1,3})\b`)
	trailingNumberRE = regexp.MustCompile(`(?i)(?:^|[^\pL\pN])(\d{1,3}|[ivx]+)[^\pL\pN]*$`)
	romanNumeralRE   = regexp.MustCompile(`^(x{0,3})(ix|iv|v?i{0,3})$`)
)

// differentSceneNumbers reports whether two titles are numbered as
// different scenes of one release. Both titles must carry a number — a
// stash-box routinely omits it on one entry, and a missing number is not
// evidence of anything. The whole sequence is compared, not the last number
// alone: "Vol 1, Scene #2" and "Vol 2, Scene #2" are different scenes. Equal
// numbering, or numbers on only one side, are left to the other checks.
func differentSceneNumbers(a, b string) bool {
	na, nb := sceneNumbers(a), sceneNumbers(b)
	if len(na) == 0 || len(nb) == 0 {
		return false
	}
	if len(na) != len(nb) {
		return true
	}
	for i := range na {
		if na[i] != nb[i] {
			return true
		}
	}
	return false
}

// sceneNumbers returns every number a title is numbered with, in the order
// they appear. A number two patterns both match ("Scene 4" at the end of a
// title) is keyed by where it starts, so it counts once.
func sceneNumbers(title string) []int {
	at := map[int]int{}
	for _, m := range labelledNumberRE.FindAllStringSubmatchIndex(title, -1) {
		if n, ok := parseSceneNumber(title[m[2]:m[3]]); ok {
			at[m[2]] = n
		}
	}
	for _, m := range seasonEpisodeRE.FindAllStringSubmatchIndex(title, -1) {
		season, _ := strconv.Atoi(title[m[2]:m[3]])
		episode, _ := strconv.Atoi(title[m[4]:m[5]])
		at[m[0]] = season*1000 + episode
	}
	for _, re := range []*regexp.Regexp{hashNumberRE, trailingNumberRE} {
		for _, m := range re.FindAllStringSubmatchIndex(title, -1) {
			if n, ok := parseSceneNumber(title[m[2]:m[3]]); ok {
				at[m[2]] = n
			}
		}
	}

	offsets := make([]int, 0, len(at))
	for off := range at {
		offsets = append(offsets, off)
	}
	sort.Ints(offsets)
	out := make([]int, 0, len(offsets))
	for _, off := range offsets {
		out = append(out, at[off])
	}
	return out
}

// parseSceneNumber reads an arabic number or a roman numeral up to XXXIX.
// A run of i, v and x that is not a numeral ("xiv" is, "iix" is not) is no
// number at all.
func parseSceneNumber(s string) (int, bool) {
	if n, err := strconv.Atoi(s); err == nil {
		return n, true
	}
	m := romanNumeralRE.FindStringSubmatch(strings.ToLower(s))
	if m == nil || m[0] == "" {
		return 0, false
	}
	n := 10 * len(m[1])
	switch units := m[2]; units {
	case "ix":
		n += 9
	case "iv":
		n += 4
	default:
		if strings.HasPrefix(units, "v") {
			n += 5
			units = units[1:]
		}
		n += len(units)
	}
	return n, true
}
