package keeper

import (
	"reflect"
	"strings"
	"testing"

	"github.com/Anastylosis/Custodian/internal/ledger"
)

func group(ids ...string) ledger.Group {
	return ledger.Group{Signature: "sig", SceneIDs: ids, Verdict: ledger.VerdictCertain}
}

func TestChooseTierDecides(t *testing.T) {
	files := map[string]ledger.PrimaryFile{
		"9904": {Width: 1920, Height: 1080, BitRate: 5_000_000, VideoCodec: "hevc", Size: 1_000_000},
		"9905": {Width: 1280, Height: 720, BitRate: 5_000_000, VideoCodec: "hevc", Size: 1_000_000},
	}
	got := Choose(group("9904", "9905"), files, DefaultRules())
	if got.Keeper != "9904" {
		t.Fatalf("Keeper = %q, want 9904", got.Keeper)
	}
	if !reflect.DeepEqual(got.Losers, []string{"9905"}) {
		t.Fatalf("Losers = %v, want [9905]", got.Losers)
	}
	want := []Step{{Rule: "tier", Detail: "1080p vs 720p", Outcome: "9904 wins"}}
	if !reflect.DeepEqual(got.Steps, want) {
		t.Fatalf("Steps = %+v, want %+v", got.Steps, want)
	}
}

// TestChooseBitrateTieFallsThroughToCodec pins Steps for a case where tier
// and bitrate tie and codec preference decides — REBUILD.md §4.3's example
// trail.
func TestChooseBitrateTieFallsThroughToCodec(t *testing.T) {
	files := map[string]ledger.PrimaryFile{
		"9904": {Width: 1920, Height: 1080, BitRate: 14_500_000, VideoCodec: "hevc", Size: 1_000_000},
		"9905": {Width: 1920, Height: 1080, BitRate: 14_400_000, VideoCodec: "h264", Size: 1_000_000},
	}
	got := Choose(group("9904", "9905"), files, DefaultRules())
	if got.Keeper != "9904" {
		t.Fatalf("Keeper = %q, want 9904", got.Keeper)
	}
	want := []Step{
		{Rule: "tier", Detail: "1080p vs 1080p", Outcome: "tie"},
		{Rule: "bitrate", Detail: "14.5 vs 14.4 Mbps", Outcome: "tie under 10%"},
		{Rule: "codec", Detail: "hevc vs h264", Outcome: "9904 wins"},
	}
	if !reflect.DeepEqual(got.Steps, want) {
		t.Fatalf("Steps =\n%+v\nwant\n%+v", got.Steps, want)
	}
}

func TestChooseBitrateDecidesAboveSignificance(t *testing.T) {
	files := map[string]ledger.PrimaryFile{
		"1": {Width: 1920, Height: 1080, BitRate: 16_000_000, VideoCodec: "hevc", Size: 1_000_000},
		"2": {Width: 1920, Height: 1080, BitRate: 10_000_000, VideoCodec: "hevc", Size: 1_000_000},
	}
	got := Choose(group("1", "2"), files, DefaultRules())
	if got.Keeper != "1" {
		t.Fatalf("Keeper = %q, want 1 (higher bitrate)", got.Keeper)
	}
	last := got.Steps[len(got.Steps)-1]
	if last.Rule != "bitrate" || last.Outcome != "1 wins" {
		t.Errorf("deciding step = %+v, want bitrate/1 wins", last)
	}
}

func TestChooseSizeDecides(t *testing.T) {
	files := map[string]ledger.PrimaryFile{
		"1": {Width: 1920, Height: 1080, BitRate: 5_000_000, VideoCodec: "hevc", Size: 2_000_000_000},
		"2": {Width: 1920, Height: 1080, BitRate: 5_000_000, VideoCodec: "hevc", Size: 1_000_000_000},
	}
	got := Choose(group("1", "2"), files, DefaultRules())
	if got.Keeper != "1" {
		t.Fatalf("Keeper = %q, want 1 (larger file)", got.Keeper)
	}
	last := got.Steps[len(got.Steps)-1]
	if last.Rule != "size" || last.Outcome != "1 wins" {
		t.Errorf("deciding step = %+v, want size/1 wins", last)
	}
}

func TestChooseSizeTiesUnderSignificance(t *testing.T) {
	files := map[string]ledger.PrimaryFile{
		"1": {Width: 1920, Height: 1080, BitRate: 5_000_000, VideoCodec: "hevc", Size: 1_000_000_000, Path: "/data/organized/a.mp4"},
		"2": {Width: 1920, Height: 1080, BitRate: 5_000_000, VideoCodec: "hevc", Size: 1_050_000_000, Path: "/data/tmp/b.mp4"},
	}
	got := Choose(group("1", "2"), files, DefaultRules())
	// Size ties (5% apart, under the 10% significance); location decides:
	// scene 1 is filed, scene 2 is staging.
	if got.Keeper != "1" {
		t.Fatalf("Keeper = %q, want 1 (filed beats staging once size ties)", got.Keeper)
	}
	last := got.Steps[len(got.Steps)-1]
	if last.Rule != "location" || last.Outcome != "1 wins" {
		t.Errorf("deciding step = %+v, want location/1 wins", last)
	}
}

func TestChooseFiledBeatsStaging(t *testing.T) {
	files := map[string]ledger.PrimaryFile{
		"1": {Width: 1920, Height: 1080, BitRate: 5_000_000, VideoCodec: "hevc", Size: 1_000_000, Path: "/data/organized/a.mp4"},
		"2": {Width: 1920, Height: 1080, BitRate: 5_000_000, VideoCodec: "hevc", Size: 1_000_000, Path: "/data/tmp3/b.mp4"},
	}
	got := Choose(group("1", "2"), files, DefaultRules())
	if got.Keeper != "1" {
		t.Fatalf("Keeper = %q, want 1 (filed)", got.Keeper)
	}
	last := got.Steps[len(got.Steps)-1]
	if last.Rule != "location" || last.Detail != "filed vs not filed" || last.Outcome != "1 wins" {
		t.Errorf("deciding step = %+v, want location/filed vs not filed/1 wins", last)
	}
}

// TestChooseCustomFiledPredicateDecidesLocation shows a caller-supplied Filed
// predicate — not the StagingPrefixes heuristic — deciding the location
// step, as plan wires organize.Filed in.
func TestChooseCustomFiledPredicateDecidesLocation(t *testing.T) {
	files := map[string]ledger.PrimaryFile{
		"1": {Width: 1920, Height: 1080, BitRate: 5_000_000, VideoCodec: "hevc", Size: 1_000_000, Path: "/library/a.mp4"},
		"2": {Width: 1920, Height: 1080, BitRate: 5_000_000, VideoCodec: "hevc", Size: 1_000_000, Path: "/library/b.mp4"},
	}
	rules := DefaultRules()
	// Neither path has a StagingPrefixes prefix, so the default heuristic
	// would call both filed and tie through to scene_id. This predicate
	// disagrees, so it must be the one Choose actually consults.
	rules.Filed = func(p string) bool { return strings.HasSuffix(p, "a.mp4") }

	got := Choose(group("1", "2"), files, rules)
	if got.Keeper != "1" {
		t.Fatalf("Keeper = %q, want 1 (custom Filed predicate)", got.Keeper)
	}
	last := got.Steps[len(got.Steps)-1]
	if last.Rule != "location" || last.Detail != "filed vs not filed" || last.Outcome != "1 wins" {
		t.Errorf("deciding step = %+v, want location/filed vs not filed/1 wins", last)
	}
}

func TestChooseOlderSceneIDIsFinal(t *testing.T) {
	files := map[string]ledger.PrimaryFile{
		"200": {Width: 1920, Height: 1080, BitRate: 5_000_000, VideoCodec: "hevc", Size: 1_000_000, Path: "/data/organized/a.mp4"},
		"100": {Width: 1920, Height: 1080, BitRate: 5_000_000, VideoCodec: "hevc", Size: 1_000_000, Path: "/data/organized/b.mp4"},
	}
	got := Choose(group("100", "200"), files, DefaultRules())
	if got.Keeper != "100" {
		t.Fatalf("Keeper = %q, want 100 (older, lower id)", got.Keeper)
	}
	last := got.Steps[len(got.Steps)-1]
	if last.Rule != "scene_id" || last.Outcome != "100 wins (final)" {
		t.Errorf("deciding step = %+v, want scene_id/100 wins (final)", last)
	}
}

func TestChooseThreeSceneGroup(t *testing.T) {
	files := map[string]ledger.PrimaryFile{
		// 1080p, best.
		"1": {Width: 1920, Height: 1080, BitRate: 14_000_000, VideoCodec: "hevc", Size: 3_000_000_000},
		// 720p, loses on tier.
		"2": {Width: 1280, Height: 720, BitRate: 14_000_000, VideoCodec: "hevc", Size: 3_000_000_000},
		// 1080p but lower bitrate, loses to scene 1.
		"3": {Width: 1920, Height: 1080, BitRate: 8_000_000, VideoCodec: "hevc", Size: 3_000_000_000},
	}
	got := Choose(group("1", "2", "3"), files, DefaultRules())
	if got.Keeper != "1" {
		t.Fatalf("Keeper = %q, want 1", got.Keeper)
	}
	if len(got.Losers) != 2 {
		t.Fatalf("Losers = %v, want 2 entries", got.Losers)
	}
	for _, want := range []string{"2", "3"} {
		found := false
		for _, l := range got.Losers {
			if l == want {
				found = true
			}
		}
		if !found {
			t.Errorf("Losers %v missing %q", got.Losers, want)
		}
	}
}

func TestChooseSingleSceneGroup(t *testing.T) {
	got := Choose(group("42"), map[string]ledger.PrimaryFile{"42": {}}, DefaultRules())
	if got.Keeper != "42" {
		t.Fatalf("Keeper = %q, want 42", got.Keeper)
	}
	if len(got.Losers) != 0 {
		t.Errorf("Losers = %v, want none", got.Losers)
	}
}

func TestChooseEmptyGroup(t *testing.T) {
	got := Choose(group(), nil, DefaultRules())
	if got.Keeper != "" || got.Losers != nil || got.Steps != nil {
		t.Errorf("Choose(empty) = %+v, want zero value", got)
	}
}

func TestChooseUsesCustomStagingPrefixesWithoutFiled(t *testing.T) {
	files := map[string]ledger.PrimaryFile{
		"1": {Width: 1920, Height: 1080, BitRate: 5_000_000, VideoCodec: "hevc", Size: 1_000_000, Path: "/mnt/library/a.mp4"},
		"2": {Width: 1920, Height: 1080, BitRate: 5_000_000, VideoCodec: "hevc", Size: 1_000_000, Path: "/mnt/incoming/b.mp4"},
	}
	rules := DefaultRules()
	rules.Filed = nil
	rules.StagingPrefixes = []string{"/mnt/incoming"}
	got := Choose(group("1", "2"), files, rules)
	if got.Keeper != "1" {
		t.Fatalf("Keeper = %q, want 1 (custom staging prefix honoured)", got.Keeper)
	}
}

func TestChooseUnknownCodecRanksWorst(t *testing.T) {
	files := map[string]ledger.PrimaryFile{
		"1": {Width: 1920, Height: 1080, BitRate: 5_000_000, VideoCodec: "hevc", Size: 1_000_000},
		"2": {Width: 1920, Height: 1080, BitRate: 5_000_000, VideoCodec: "", Size: 1_000_000},
	}
	got := Choose(group("1", "2"), files, DefaultRules())
	if got.Keeper != "1" {
		t.Fatalf("Keeper = %q, want 1 (known codec beats unknown)", got.Keeper)
	}
	last := got.Steps[len(got.Steps)-1]
	if last.Rule != "codec" || last.Detail != "hevc vs unknown" {
		t.Errorf("deciding step = %+v, want codec/hevc vs unknown", last)
	}
}

func TestChooseBothStagingFallsThroughToSceneID(t *testing.T) {
	files := map[string]ledger.PrimaryFile{
		"200": {Width: 1920, Height: 1080, BitRate: 5_000_000, VideoCodec: "hevc", Size: 1_000_000, Path: "/data/tmp/a.mp4"},
		"100": {Width: 1920, Height: 1080, BitRate: 5_000_000, VideoCodec: "hevc", Size: 1_000_000, Path: "/data/nosort/b.mp4"},
	}
	got := Choose(group("100", "200"), files, DefaultRules())
	if got.Keeper != "100" {
		t.Fatalf("Keeper = %q, want 100", got.Keeper)
	}
	last := got.Steps[len(got.Steps)-1]
	if last.Rule != "scene_id" {
		t.Errorf("deciding step = %+v, want scene_id (both staging tied)", last)
	}
	// The location rule before it should record the tie.
	loc := got.Steps[len(got.Steps)-3]
	if loc.Rule != "location" || loc.Detail != "both not filed" || loc.Outcome != "tie" {
		t.Errorf("location step = %+v, want both not filed/tie", loc)
	}
}

func TestOlderSceneIDNonNumericFallback(t *testing.T) {
	winner, _ := olderSceneID("abc", "abd")
	if winner != "abc" {
		t.Errorf("olderSceneID(abc, abd) = %q, want abc", winner)
	}
}

func TestNormalizeCodecMapsH265ToHEVC(t *testing.T) {
	if got := normalizeCodec("H.265"); got != "hevc" {
		t.Errorf("normalizeCodec(H.265) = %q, want hevc", got)
	}
	if got := normalizeCodec("HEVC"); got != "hevc" {
		t.Errorf("normalizeCodec(HEVC) = %q, want hevc", got)
	}
}

// TestChooseEligibleSingleScenePicksItDirectly is the `partial` group case
// where exactly one scene matched its canonical duration: Choose must pick
// it without running the quality chain against the shorter loser.
func TestChooseEligibleSingleScenePicksItDirectly(t *testing.T) {
	files := map[string]ledger.PrimaryFile{
		"complete": {Width: 1280, Height: 720, BitRate: 2_000_000, VideoCodec: "h264", Size: 500_000},
		"clip":     {Width: 1920, Height: 1080, BitRate: 20_000_000, VideoCodec: "hevc", Size: 5_000_000},
	}
	rules := DefaultRules()
	rules.Eligible = []string{"complete"}

	got := Choose(group("complete", "clip"), files, rules)
	if got.Keeper != "complete" {
		t.Fatalf("Keeper = %q, want complete (the only eligible scene, despite lower quality)", got.Keeper)
	}
	if !reflect.DeepEqual(got.Losers, []string{"clip"}) {
		t.Fatalf("Losers = %v, want [clip]", got.Losers)
	}
	if len(got.Steps) != 1 || got.Steps[0].Rule != "completeness" {
		t.Fatalf("Steps = %+v, want a single completeness step", got.Steps)
	}
}

// TestChooseEligibleRestrictsQualityChainToTheCompleteCopies covers several
// scenes matching canonical: Choose still runs tier/bitrate/... but only
// among the eligible pool, and the completeness step leads.
func TestChooseEligibleRestrictsQualityChainToTheCompleteCopies(t *testing.T) {
	files := map[string]ledger.PrimaryFile{
		"a":       {Width: 1920, Height: 1080, BitRate: 5_000_000, VideoCodec: "hevc", Size: 1_000_000},
		"b":       {Width: 1280, Height: 720, BitRate: 5_000_000, VideoCodec: "hevc", Size: 1_000_000},
		"partial": {Width: 3840, Height: 2160, BitRate: 50_000_000, VideoCodec: "av1", Size: 9_000_000},
	}
	rules := DefaultRules()
	rules.Eligible = []string{"a", "b"}

	got := Choose(group("a", "b", "partial"), files, rules)
	if got.Keeper != "a" {
		t.Fatalf("Keeper = %q, want a (best tier among the eligible pair)", got.Keeper)
	}
	if !reflect.DeepEqual(got.Losers, []string{"b", "partial"}) {
		t.Fatalf("Losers = %v, want [b partial] — the incomplete scene is still a loser", got.Losers)
	}
	if got.Steps[0].Rule != "completeness" {
		t.Fatalf("Steps[0] = %+v, want the completeness step first", got.Steps[0])
	}
	last := got.Steps[len(got.Steps)-1]
	if last.Rule != "tier" || last.Outcome != "a wins" {
		t.Errorf("deciding step = %+v, want tier/a wins", last)
	}
}

// TestChooseEmptyEligibleFallsBackToWholeGroup guards the defensive branch:
// an Eligible list that matches nothing in the group (a bug upstream, not a
// case Rejudge should ever produce) must not leave Choose with no pool to
// pick from.
func TestChooseEmptyEligibleFallsBackToWholeGroup(t *testing.T) {
	files := map[string]ledger.PrimaryFile{
		"9904": {Width: 1920, Height: 1080, BitRate: 5_000_000, VideoCodec: "hevc", Size: 1_000_000},
		"9905": {Width: 1280, Height: 720, BitRate: 5_000_000, VideoCodec: "hevc", Size: 1_000_000},
	}
	rules := DefaultRules()
	rules.Eligible = []string{"not-in-group"}

	got := Choose(group("9904", "9905"), files, rules)
	if got.Keeper != "9904" {
		t.Fatalf("Keeper = %q, want 9904 (fell back to the whole group)", got.Keeper)
	}
}

// sameExceptCodec builds a two-scene group whose files differ only in video
// codec, so tier, bitrate and size all tie and the codec rule decides.
func sameExceptCodec(aCodec, bCodec string) map[string]ledger.PrimaryFile {
	return map[string]ledger.PrimaryFile{
		"1": {Width: 1920, Height: 1080, BitRate: 5_000_000, VideoCodec: aCodec, Size: 1_000_000},
		"2": {Width: 1920, Height: 1080, BitRate: 5_000_000, VideoCodec: bCodec, Size: 1_000_000},
	}
}

func TestDefaultCodecPreferenceRanksTheWholeLadder(t *testing.T) {
	// Every adjacent pair in the default ladder, best first: the earlier
	// codec must win on the codec rule alone.
	for i := 0; i < len(defaultCodecPreference)-1; i++ {
		better, worse := defaultCodecPreference[i], defaultCodecPreference[i+1]
		got := Choose(group("1", "2"), sameExceptCodec(better, worse), DefaultRules())
		if got.Keeper != "1" {
			t.Errorf("Keeper = %q for %s vs %s, want 1 (%s ranks better)", got.Keeper, better, worse, better)
			continue
		}
		last := got.Steps[len(got.Steps)-1]
		if last.Rule != "codec" {
			t.Errorf("deciding rule for %s vs %s = %q, want codec", better, worse, last.Rule)
		}
	}
}

func TestChooseLegacyCodecsNoLongerTie(t *testing.T) {
	// Before the ladder ran past vp9 these all ranked equal-last and tied,
	// falling through to size and then scene_id.
	for _, tc := range []struct{ better, worse string }{
		{"vc1", "mpeg4"},
		{"wmv3", "msmpeg4v3"},
		{"mpeg4", "wmv2"},
		{"wmv1", "flv1"},
		{"h263", "mpeg2video"},
		{"mpeg2video", "mpeg1video"},
	} {
		got := Choose(group("1", "2"), sameExceptCodec(tc.better, tc.worse), DefaultRules())
		if got.Keeper != "1" {
			t.Errorf("Keeper = %q for %s vs %s, want 1", got.Keeper, tc.better, tc.worse)
			continue
		}
		last := got.Steps[len(got.Steps)-1]
		if last.Rule != "codec" || last.Detail != tc.better+" vs "+tc.worse {
			t.Errorf("deciding step for %s vs %s = %+v, want codec/%s vs %s",
				tc.better, tc.worse, last, tc.better, tc.worse)
		}
	}
}

func TestChooseUnrecognisedCodecLosesToTheWorstRanked(t *testing.T) {
	worst := defaultCodecPreference[len(defaultCodecPreference)-1]
	got := Choose(group("1", "2"), sameExceptCodec(worst, "cinepak"), DefaultRules())
	if got.Keeper != "1" {
		t.Fatalf("Keeper = %q, want 1 (%s outranks an unlisted codec)", got.Keeper, worst)
	}
	last := got.Steps[len(got.Steps)-1]
	if last.Rule != "codec" {
		t.Errorf("deciding rule = %q, want codec", last.Rule)
	}
}

func TestChooseBitrateStillOutranksCodec(t *testing.T) {
	// The ladder must not change where codec sits in the chain: a modern
	// codec at a materially lower bitrate still loses on bitrate, because
	// in this library those are re-encodes of the file beside them.
	files := map[string]ledger.PrimaryFile{
		"1": {Width: 1920, Height: 1080, BitRate: 7_810_000, VideoCodec: "h264", Size: 2_555_000_000},
		"2": {Width: 1920, Height: 1080, BitRate: 2_630_000, VideoCodec: "av1", Size: 859_000_000},
	}
	got := Choose(group("1", "2"), files, DefaultRules())
	if got.Keeper != "1" {
		t.Fatalf("Keeper = %q, want 1 (bitrate decides before codec)", got.Keeper)
	}
	last := got.Steps[len(got.Steps)-1]
	if last.Rule != "bitrate" {
		t.Errorf("deciding rule = %q, want bitrate", last.Rule)
	}
}

func TestChooseStagingNeverCountsAsFiledUnderACustomFiled(t *testing.T) {
	// organize.Filed's shape: everything under the library root is "filed".
	// The staging directories live inside that root, so without the
	// composition in FiledPredicate this pair tied on location and fell
	// through to the older-scene-id backstop.
	underLibrary := func(p string) bool { return strings.HasPrefix(p, "/data/") }
	files := map[string]ledger.PrimaryFile{
		"200": {Width: 1920, Height: 1080, BitRate: 5_000_000, VideoCodec: "h264", Size: 1_000_000,
			Path: "/data/Bettie Bondage/2022-01-07_Bettie.Bondage-Mom.Fucks.Daughter's.Ex_4k.mp4"},
		"100": {Width: 1920, Height: 1080, BitRate: 5_000_000, VideoCodec: "h264", Size: 1_000_000,
			Path: "/data/tmp4/2022-01-07_Bettie.Bondage-Mom.Fucks.Daughter's.Ex_4k.mp4"},
	}
	rules := DefaultRules()
	rules.Filed = underLibrary

	// 100 is the older scene id, so the scene_id backstop would pick the
	// staging copy: only the location rule keeps the filed one.
	got := Choose(group("100", "200"), files, rules)
	if got.Keeper != "200" {
		t.Fatalf("Keeper = %q, want 200 (the filed copy, not the one in /data/tmp4)", got.Keeper)
	}
	last := got.Steps[len(got.Steps)-1]
	if last.Rule != "location" || last.Detail != "not filed vs filed" {
		t.Errorf("deciding step = %+v, want location/not filed vs filed", last)
	}
}

func TestChooseEmptyStagingPrefixesTrustsFiledAlone(t *testing.T) {
	// An explicitly empty (non-nil) StagingPrefixes opts out of the staging
	// disqualification, rather than falling back to the defaults.
	files := map[string]ledger.PrimaryFile{
		"1": {Width: 1920, Height: 1080, BitRate: 5_000_000, VideoCodec: "h264", Size: 1_000_000, Path: "/data/tmp4/a.mp4"},
		"2": {Width: 1920, Height: 1080, BitRate: 5_000_000, VideoCodec: "h264", Size: 1_000_000, Path: "/elsewhere/b.mp4"},
	}
	rules := DefaultRules()
	rules.StagingPrefixes = []string{}
	rules.Filed = func(p string) bool { return strings.HasPrefix(p, "/data/") }
	got := Choose(group("1", "2"), files, rules)
	if got.Keeper != "1" {
		t.Fatalf("Keeper = %q, want 1 (staging disqualification opted out)", got.Keeper)
	}
}

// A scene absent from files has no live primary file — ledger.PrimaryFiles
// leaves out a tombstoned one. Scored as the zero value it would lose every
// rule and be quarantined on the strength of a file nobody looked at, or,
// were it the only eligible copy, win with nothing behind it.
func TestChooseRefusesAGroupWithASceneMissingItsPrimaryFile(t *testing.T) {
	present := ledger.PrimaryFile{Width: 1280, Height: 720, BitRate: 2_000_000, VideoCodec: "h264", Size: 500_000, Path: "/lib/a.mp4"}
	cases := []struct {
		name     string
		ids      []string
		files    map[string]ledger.PrimaryFile
		eligible []string
		missing  string
	}{
		{"challenger missing", []string{"1", "2"}, map[string]ledger.PrimaryFile{"1": present}, nil, "2"},
		{"incumbent missing", []string{"1", "2"}, map[string]ledger.PrimaryFile{"2": present}, nil, "1"},
		{"nil map", []string{"1", "2"}, nil, nil, "1"},
		{"missing scene outside the eligible pool", []string{"1", "2", "3"},
			map[string]ledger.PrimaryFile{"1": present, "2": present}, []string{"1", "2"}, "3"},
		{"single scene", []string{"42"}, map[string]ledger.PrimaryFile{}, nil, "42"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := DefaultRules()
			r.Eligible = tc.eligible
			got := Choose(group(tc.ids...), tc.files, r)
			if got.Keeper != "" || got.Losers != nil {
				t.Fatalf("Choose = keeper %q losers %v, want neither: a scene with no file cannot be judged", got.Keeper, got.Losers)
			}
			want := []Step{{Rule: "primary_file", Outcome: "no keeper", Detail: "scene " + tc.missing + " has no live primary file"}}
			if !reflect.DeepEqual(got.Steps, want) {
				t.Fatalf("Steps = %+v, want %+v", got.Steps, want)
			}
		})
	}
}

// The quarantine directory sits inside the library root, so organize.Filed —
// "is it under the base dir?" — calls a file parked there filed. It is the
// one place a file is put to be deleted, and must never win a location
// tiebreak against a copy in the library proper.
func TestFiledPredicateNeverCallsTheQuarantineDirectoryFiled(t *testing.T) {
	cases := []struct {
		name       string
		quarantine string
		path       string
		want       bool
	}{
		{"inside", "/data/_quarantine", "/data/_quarantine/clip.mp4", false},
		{"nested inside", "/data/_quarantine", "/data/_quarantine/sub/clip.mp4", false},
		{"trailing slash on the setting", "/data/_quarantine/", "/data/_quarantine/clip.mp4", false},
		{"a sibling sharing the prefix", "/data/_quarantine", "/data/_quarantine2/clip.mp4", true},
		{"the library proper", "/data/_quarantine", "/data/Some Performer/clip.mp4", true},
		{"windows server notation", `D:\lib\_quarantine`, `D:\lib\_quarantine\clip.mp4`, false},
		{"unset means nothing is quarantine", "", "/data/_quarantine/clip.mp4", true},
		{"staging still is not filed", "/data/_quarantine", "/data/tmp3/clip.mp4", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := DefaultRules()
			r.Filed = func(string) bool { return true } // organize.Filed's answer for anything in the library
			r.QuarantineDir = tc.quarantine
			if got := r.FiledPredicate()(tc.path); got != tc.want {
				t.Errorf("FiledPredicate()(%q) = %v, want %v", tc.path, got, tc.want)
			}
		})
	}
}

func TestChooseNeverKeepsAQuarantinedCopy(t *testing.T) {
	parked := ledger.PrimaryFile{Width: 3840, Height: 2160, BitRate: 20_000_000, VideoCodec: "hevc", Size: 9_000_000,
		Path: "/data/_quarantine/clip.mp4"}
	kept := ledger.PrimaryFile{Width: 1920, Height: 1080, BitRate: 5_000_000, VideoCodec: "h264", Size: 1_000_000,
		Path: "/data/Some Performer/clip.mp4"}
	r := DefaultRules()
	r.QuarantineDir = "/data/_quarantine"

	got := Choose(group("1", "2"), map[string]ledger.PrimaryFile{"1": parked, "2": kept}, r)
	if got.Keeper != "2" || len(got.Losers) != 1 || got.Losers[0] != "1" {
		t.Fatalf("choice = %+v, want 2 kept over the better copy in quarantine", got)
	}
	if got.Steps[0].Rule != "location" || got.Steps[0].Outcome != "excluded: 1" {
		t.Errorf("first step = %+v, want scene 1 excluded by location", got.Steps[0])
	}

	got = Choose(group("1", "2"), map[string]ledger.PrimaryFile{"1": parked, "2": parked}, r)
	if got.Keeper != "" {
		t.Errorf("Keeper = %q with every copy in quarantine, want none", got.Keeper)
	}
}

func TestChooseKeepsNoCutWhenTheCompleteCopyIsInQuarantine(t *testing.T) {
	complete := ledger.PrimaryFile{Width: 1920, Height: 1080, BitRate: 5_000_000, Size: 1_000_000, Path: "/data/_quarantine/full.mp4"}
	cut := ledger.PrimaryFile{Width: 1920, Height: 1080, BitRate: 5_000_000, Size: 900_000, Path: "/data/lib/cut.mp4"}
	r := DefaultRules()
	r.QuarantineDir = "/data/_quarantine"
	r.Eligible = []string{"1"}
	got := Choose(group("1", "2"), map[string]ledger.PrimaryFile{"1": complete, "2": cut}, r)
	if got.Keeper != "" {
		t.Errorf("Keeper = %q, want none: the cut must not stand in for the complete copy", got.Keeper)
	}
}

// A partial group's completeness step stays first when a quarantined copy is
// excluded: undo reads the steps to restore the group as partial.
func TestChooseKeepsCompletenessFirstBesideAnExclusion(t *testing.T) {
	f := ledger.PrimaryFile{Width: 1920, Height: 1080, BitRate: 5_000_000, Size: 1_000_000}
	in, out := f, f
	in.Path, out.Path = "/data/_quarantine/a.mp4", "/data/lib/b.mp4"
	r := DefaultRules()
	r.QuarantineDir = "/data/_quarantine"
	r.Eligible = []string{"1", "2"}
	got := Choose(group("1", "2", "3"), map[string]ledger.PrimaryFile{"1": out, "2": in, "3": out}, r)
	if len(got.Steps) == 0 || got.Steps[0].Rule != "completeness" {
		t.Errorf("steps = %+v, want completeness first", got.Steps)
	}
}

// Between equal copies the matched one stays, not the one with the lower id.
func TestChooseKeepsTheIdentifiedCopyOnATie(t *testing.T) {
	same := ledger.PrimaryFile{Path: "/data/a/x.mp4", Width: 3840, Height: 2160, BitRate: 33_000_000, Size: 5 << 30, VideoCodec: "h264", Duration: 1260}
	matched := same
	matched.Identified = true
	files := map[string]ledger.PrimaryFile{"100": same, "200": matched}
	got := Choose(group("100", "200"), files, DefaultRules())
	if last := got.Steps[len(got.Steps)-1]; got.Keeper != "200" || last.Rule != "identified" {
		t.Errorf("keeper %s by %+v, want 200 by identified", got.Keeper, last)
	}

	better := same
	better.BitRate *= 2
	files["100"] = better
	if got := Choose(group("100", "200"), files, DefaultRules()); got.Keeper != "100" {
		t.Errorf("keeper %s, want the better picture (100) whatever is identified", got.Keeper)
	}
}

func TestChooseKeepsTheCopyTheOperatorNamed(t *testing.T) {
	good := ledger.PrimaryFile{Path: "/data/a/x.mp4", Width: 3840, Height: 2160, BitRate: 33_000_000, Size: 5 << 30, VideoCodec: "h264", Duration: 1260}
	poor := ledger.PrimaryFile{Path: "/data/b/y.mp4", Width: 1280, Height: 720, BitRate: 2_000_000, Size: 1 << 30, VideoCodec: "mpeg4", Duration: 1260}
	short, aside := poor, poor
	short.Duration = 300
	aside.Path = "/data/_quarantine/y.mp4"

	r := DefaultRules()
	r.QuarantineDir, r.Chosen = "/data/_quarantine", "200"
	got := Choose(group("100", "200"), map[string]ledger.PrimaryFile{"100": good, "200": poor}, r)
	if got.Keeper != "200" || len(got.Losers) != 1 || got.Losers[0] != "100" || got.Steps[len(got.Steps)-1].Rule != "chosen" {
		t.Errorf("Choose = %+v, want 200 by the operator's choice", got)
	}
	for name, f := range map[string]ledger.PrimaryFile{"shorter": short, "in quarantine": aside} {
		got := Choose(group("100", "200"), map[string]ledger.PrimaryFile{"100": good, "200": f}, r)
		if got.Keeper != "" || len(got.Losers) != 0 || got.Steps[0].Rule != "chosen" {
			t.Errorf("%s: Choose = %+v, want no keeper", name, got)
		}
	}
}
