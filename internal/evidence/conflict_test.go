package evidence

import (
	"testing"

	"github.com/Anastylosis/Custodian/internal/ledger"
)

const testEndpoint = "https://stashdb.org/graphql"

// conflictCase is one group's worth of input to resolveConflict: a scene
// with its own stash_id, the endpoint's answer about that entry, and the
// studio Stash files the scene under.
type conflictCase struct {
	sceneID     string
	stashID     string
	duration    float64
	title       string
	releaseDate string
	richness    int
	studio      string
}

// conflictInput is what buildConflict hands resolveConflict.
type conflictInput struct {
	group   ledger.Group
	ids     map[string]string
	studios map[string]string
	canons  map[string][]ledger.Canonical
}

func buildConflict(cs ...conflictCase) conflictInput {
	in := conflictInput{
		group:   ledger.Group{Verdict: Rejected},
		ids:     map[string]string{},
		studios: map[string]string{},
		canons:  map[string][]ledger.Canonical{},
	}
	for _, c := range cs {
		in.group.SceneIDs = append(in.group.SceneIDs, c.sceneID)
		in.ids[c.sceneID] = c.stashID
		in.studios[c.sceneID] = c.studio
		in.canons[c.sceneID] = []ledger.Canonical{{
			SceneID: c.sceneID, Source: "stash-box", Origin: testEndpoint,
			Duration: c.duration, Title: c.title, ReleaseDate: c.releaseDate,
			Richness: c.richness,
		}}
	}
	return in
}

func (in conflictInput) resolve() (conflictResolution, bool) {
	return resolveConflict(in.group, testEndpoint, in.ids, in.studios, in.canons, DefaultTolerance)
}

// Two entries of one length and nothing else in common. A phash group's
// files already run within a second of each other, so agreeing runtimes are
// true of every such group — resolving on them alone made `certain` of any
// two scenes the stash-box files separately.
func TestResolveConflictRuntimeAgreementAloneStaysRejected(t *testing.T) {
	cases := map[string][2]conflictCase{
		"different titles, dates and studios": {
			{"1", "aaa", 1672, "Some Title", "2022-09-24", 18, "Some Studio"},
			{"2", "bbb", 1672, "Another Title", "2024-10-05", 16, "Another Studio"},
		},
		"same studio, different day": {
			{"1", "aaa", 1672, "Some Title", "2022-09-24", 18, "Some Studio"},
			{"2", "bbb", 1672, "Another Title", "2022-09-25", 16, "Some Studio"},
		},
		"same day, different studio": {
			{"1", "aaa", 1672, "Some Title", "2022-09-24", 18, "Some Studio"},
			{"2", "bbb", 1672, "Another Title", "2022-09-24", 16, "Another Studio"},
		},
		"same day, no studio on either scene": {
			{"1", "aaa", 1672, "Some Title", "2022-09-24", 18, ""},
			{"2", "bbb", 1672, "Another Title", "2022-09-24", 16, ""},
		},
		"same studio, the same year and nothing finer": {
			{"1", "aaa", 1672, "Some Title", "2022", 18, "Some Studio"},
			{"2", "bbb", 1672, "Another Title", "2022", 16, "Some Studio"},
		},
		"same studio, no release dates": {
			{"1", "aaa", 1672, "Some Title", "", 18, "Some Studio"},
			{"2", "bbb", 1672, "Another Title", "", 16, "Some Studio"},
		},
		"no titles at all": {
			{"1", "aaa", 1672, "", "2022-09-24", 18, ""},
			{"2", "bbb", 1672, "", "2024-10-05", 16, ""},
		},
		"titles that are only punctuation": {
			{"1", "aaa", 1672, "...", "2022-09-24", 18, ""},
			{"2", "bbb", 1672, "—", "2024-10-05", 16, ""},
		},
		"one empty title is a prefix of anything": {
			{"1", "aaa", 1672, "", "2022-09-24", 18, ""},
			{"2", "bbb", 1672, "Ab", "2024-10-05", 16, ""},
		},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			if res, ok := buildConflict(c[0], c[1]).resolve(); ok {
				t.Errorf("resolveConflict lifted the rejection (%+v) with nothing tying the entries together", res)
			}
		})
	}
}

// The re-release case: one scene entered twice, years apart, under a title
// textmatch can prove is the same. The earlier release date is the original
// and wins.
func TestResolveConflictEarliestReleaseWins(t *testing.T) {
	res, ok := buildConflict(
		conflictCase{"1", "bbb", 1672, "Some Title: Mom's Day", "2024-10-05", 16, "Another Studio"},
		conflictCase{"2", "aaa", 1672, "Some Title - Step-Moms Day", "2022-09-24", 18, "Some Studio"},
	).resolve()
	if !ok {
		t.Fatal("resolveConflict said no; the two entries are one scene")
	}
	if res.Winner != "aaa" {
		t.Errorf("winner = %q, want the 2022 entry aaa", res.Winner)
	}
	if len(res.Losers) != 1 || res.Losers[0] != "bbb" {
		t.Errorf("losers = %v, want [bbb]", res.Losers)
	}
	if res.Why != "earliest release 2022-09-24" {
		t.Errorf("why = %q, want the earliest release date", res.Why)
	}
	if res.Identity != identityTitles {
		t.Errorf("identity = %q, want %q", res.Identity, identityTitles)
	}
}

// Both entries carry the same release date and their scenes the same studio
// — the shape of a re-upload with words bolted on to the title — so the two
// are identified without the titles, and the richer entry decides.
func TestResolveConflictRicherEntryBreaksDateTie(t *testing.T) {
	res, ok := buildConflict(
		conflictCase{"1", "aaa", 1052, "Some Title FULL VERSION", "2014-06-03", 8, "Some Studio"},
		conflictCase{"2", "bbb", 1055, "Some Title", "2014-06-03", 22, "some studio "},
	).resolve()
	if !ok {
		t.Fatal("resolveConflict said no; the two entries are one scene")
	}
	if res.Winner != "bbb" {
		t.Errorf("winner = %q, want the richer entry bbb", res.Winner)
	}
	if res.Identity != identityDateStudio {
		t.Errorf("identity = %q, want %q", res.Identity, identityDateStudio)
	}
}

func TestResolveConflictSameDateExplainsTheTie(t *testing.T) {
	res, ok := buildConflict(
		conflictCase{"1", "aaa", 1052, "Some Title", "2014-06-03", 8, ""},
		conflictCase{"2", "bbb", 1055, "Some Title", "2014-06-03", 22, ""},
	).resolve()
	if !ok {
		t.Fatal("resolveConflict said no; the two entries are one scene")
	}
	if res.Why != "same release date 2014-06-03, richer entry (22)" {
		t.Errorf("why = %q, want the tie explained", res.Why)
	}
}

// A stash-box that merged one entry into another returns the merged-away one
// stripped of performers, tags and urls, so richness alone sinks it.
func TestResolveConflictMergedAwayEntryLoses(t *testing.T) {
	res, ok := buildConflict(
		conflictCase{"1", "aaa", 3172, "Some Title - Vol 1 - Moving In", "2022-06-11", 30, ""},
		conflictCase{"2", "bbb", 3192, "Some Title - Vol 1 - Moving In", "2022-06-11", 0, ""},
	).resolve()
	if !ok {
		t.Fatal("resolveConflict said no; the two entries are one scene")
	}
	if res.Winner != "aaa" {
		t.Errorf("winner = %q, want the entry that still carries metadata", res.Winner)
	}
}

// Two scenes of one release, near-identical runtimes, same studio, same day.
// Only the numbering says they are different scenes — and it must, because
// resolving this group would delete one of them.
func TestResolveConflictDifferentSceneNumbersStayRejected(t *testing.T) {
	for _, titles := range [][2]string{
		{"Some Title, Scene #03", "Some Title, Scene #04"},
		{"Some Title Pt. 2", "Some Title Pt. 3"},
		{"Some Title Part II", "Some Title Part III"},
		{"Some Title S01E02", "Some Title S01E03"},
		{"Some Title Vol. 3", "Some Title Vol. 4"},
		{"Some Title 2", "Some Title 3"},
		{"Some Title", "Some Title II"},
	} {
		in := buildConflict(
			conflictCase{"1", "aaa", 2016, titles[0], "2013-02-10", 20, "Some Studio"},
			conflictCase{"2", "bbb", 2023, titles[1], "2013-02-10", 19, "Some Studio"},
		)
		if titles[0] == "Some Title" {
			// A number on one side only is no difference — but it is no
			// identity either, so take the date and studio away.
			in.studios["2"] = ""
		}
		if _, ok := in.resolve(); ok {
			t.Errorf("resolveConflict merged %q and %q", titles[0], titles[1])
		}
	}
}

// The same numbering on both sides is not a difference: these really are two
// entries for one scene.
func TestResolveConflictSameSceneNumberResolves(t *testing.T) {
	res, ok := buildConflict(
		conflictCase{"1", "aaa", 1052, "Some Title, Scene #03", "2018-05-23", 16, ""},
		conflictCase{"2", "bbb", 1052, "Some Title, Scene #03", "2018-05-23", 0, ""},
	).resolve()
	if !ok {
		t.Fatal("resolveConflict said no; both entries are scene #03 of one release")
	}
	if res.Winner != "aaa" {
		t.Errorf("winner = %q, want aaa", res.Winner)
	}
}

// A number on one side only says nothing — a stash-box routinely omits it —
// and the release date and studio tie the two together.
func TestResolveConflictNumberOnOneSideOnlyResolves(t *testing.T) {
	if _, ok := buildConflict(
		conflictCase{"1", "aaa", 1800, "Some Title", "2013-02-10", 12, "Some Studio"},
		conflictCase{"2", "bbb", 1800, "Some Title, Scene #03", "2013-02-10", 20, "Some Studio"},
	).resolve(); !ok {
		t.Error("resolveConflict rejected a group over a number only one title carries")
	}
}

// Runtimes that disagree beyond the tolerance are different cuts, whatever
// the titles say.
func TestResolveConflictDifferentRuntimesStayRejected(t *testing.T) {
	if _, ok := buildConflict(
		conflictCase{"1", "aaa", 1682, "Some Title", "2012-01-01", 20, "Some Studio"},
		conflictCase{"2", "bbb", 1741, "Some Title", "2012-01-01", 22, "Some Studio"},
	).resolve(); ok {
		t.Error("resolveConflict merged two cuts 59s apart")
	}
}

// A runtime the endpoint does not know cannot be compared, so the rejection
// stands.
func TestResolveConflictMissingRuntimeStaysRejected(t *testing.T) {
	if _, ok := buildConflict(
		conflictCase{"1", "aaa", 1317, "Some Title", "2011-09-08", 14, "Some Studio"},
		conflictCase{"2", "bbb", 0, "Some Title", "2011-09-08", 12, "Some Studio"},
	).resolve(); ok {
		t.Error("resolveConflict judged a group against a runtime the endpoint lacks")
	}
}

// A canonical from another endpoint is not an answer about this conflict.
func TestResolveConflictOtherEndpointIgnored(t *testing.T) {
	in := buildConflict(
		conflictCase{"1", "aaa", 1800, "Some Title", "2020-01-01", 10, ""},
		conflictCase{"2", "bbb", 1800, "Some Title", "2020-01-01", 10, ""},
	)
	in.canons["2"][0].Origin = "https://theporndb.net/graphql"

	if _, ok := in.resolve(); ok {
		t.Error("resolveConflict used another endpoint's canonical")
	}
}

// A scene carrying no stash_id for the endpoint leaves the conflict
// unanswerable.
func TestResolveConflictMissingStashIDStaysRejected(t *testing.T) {
	in := buildConflict(
		conflictCase{"1", "aaa", 1800, "Some Title", "2020-01-01", 10, ""},
		conflictCase{"2", "bbb", 1800, "Some Title", "2020-01-01", 10, ""},
	)
	delete(in.ids, "2")

	if _, ok := in.resolve(); ok {
		t.Error("resolveConflict resolved a group with a scene it has no id for")
	}
}

// Two scenes that turn out to carry the same id are not a conflict at all.
func TestResolveConflictSingleEntryStaysRejected(t *testing.T) {
	if _, ok := buildConflict(
		conflictCase{"1", "aaa", 1800, "Some Title", "2020-01-01", 10, ""},
		conflictCase{"2", "aaa", 1800, "Some Title", "2020-01-01", 10, ""},
	).resolve(); ok {
		t.Error("resolveConflict resolved a group holding only one entry")
	}
}

// Three scenes, two entries: the entry two scenes share has one studio only
// when Stash files both of them under it.
func TestResolveConflictEntrySharedByScenesOfTwoStudiosHasNoStudio(t *testing.T) {
	shared := []conflictCase{
		{"1", "aaa", 1800, "Some Title FULL VERSION", "2020-01-01", 10, "Some Studio"},
		{"2", "aaa", 1800, "Some Title FULL VERSION", "2020-01-01", 10, "Some Studio"},
		{"3", "bbb", 1800, "Some Title", "2020-01-01", 10, "Some Studio"},
	}
	if _, ok := buildConflict(shared...).resolve(); !ok {
		t.Fatal("resolveConflict said no with every scene under one studio")
	}

	shared[1].studio = "Another Studio"
	if _, ok := buildConflict(shared...).resolve(); ok {
		t.Error("resolveConflict compared studios for an entry whose scenes sit under two")
	}
}

// Every pair of entries has to be tied together, not just a chain of them.
func TestResolveConflictEveryPairMustBeIdentified(t *testing.T) {
	if _, ok := buildConflict(
		conflictCase{"1", "aaa", 1800, "Some Title", "2020-01-01", 10, "Some Studio"},
		conflictCase{"2", "bbb", 1800, "Some Title", "2021-01-01", 10, "Another Studio"},
		conflictCase{"3", "ccc", 1800, "Another Title", "2021-01-01", 10, "Another Studio"},
	).resolve(); ok {
		t.Error("resolveConflict tied entry aaa to ccc through bbb")
	}

	res, ok := buildConflict(
		conflictCase{"1", "aaa", 1800, "Some Title", "2021-01-01", 10, "Another Studio"},
		conflictCase{"2", "bbb", 1800, "Some Title", "2021-01-01", 10, "Another Studio"},
		conflictCase{"3", "ccc", 1800, "Some Title (Remastered)", "2021-01-01", 10, "Another Studio"},
	).resolve()
	if !ok {
		t.Fatal("resolveConflict said no to three entries of one release")
	}
	if res.Identity != identityDateStudio {
		t.Errorf("identity = %q, want the weaker of the ties named: %q", res.Identity, identityDateStudio)
	}
}

// Where nothing separates two entries, the answer still has to be the same
// on every run.
func TestResolveConflictTotalTieIsDeterministic(t *testing.T) {
	in := buildConflict(
		conflictCase{"1", "bbb", 1800, "Some Title", "2020-01-01", 10, ""},
		conflictCase{"2", "aaa", 1800, "Some Title", "2020-01-01", 10, ""},
	)

	for i := 0; i < 20; i++ {
		res, ok := in.resolve()
		if !ok {
			t.Fatal("resolveConflict said no")
		}
		if res.Winner != "aaa" {
			t.Fatalf("winner = %q on run %d, want the lower id every time", res.Winner, i)
		}
	}
}

func TestResolutionEvidence(t *testing.T) {
	res := conflictResolution{
		Endpoint: testEndpoint, Winner: "aaa", Losers: []string{"bbb"},
		Why: "earliest release 2022-09-24", Identity: identityTitles,
	}

	ev := res.evidence()
	if ev.Kind != "stash_id_resolved" {
		t.Errorf("kind = %q, want stash_id_resolved", ev.Kind)
	}
	// UpdateVerdict clears exactly this generator, so a re-run replaces the
	// row instead of stacking another one.
	if ev.Generator != "canonical_duration" {
		t.Errorf("generator = %q, want canonical_duration", ev.Generator)
	}
	want := testEndpoint + " aaa over bbb — titles match; earliest release 2022-09-24"
	if ev.Detail != want {
		t.Errorf("detail = %q, want %q", ev.Detail, want)
	}
	// CompleteSceneIDs reads canonical_duration rows ending in "(match)";
	// this row must not look like one.
	if got := CompleteSceneIDs(ledger.Group{Evidence: []Evidence{ev}}); len(got) != 0 {
		t.Errorf("CompleteSceneIDs picked up the resolution row: %v", got)
	}
}

func TestReleaseDay(t *testing.T) {
	for date, want := range map[string]string{
		"2014-06-03":           "2014-06-03",
		"2014-06-03T00:00:00Z": "2014-06-03",
		"2014-06":              "",
		"2014":                 "",
		"":                     "",
	} {
		if got := releaseDay(date); got != want {
			t.Errorf("releaseDay(%q) = %q, want %q", date, got, want)
		}
	}
}

func TestSceneNumbers(t *testing.T) {
	cases := []struct {
		title string
		want  []int
	}{
		{"Some Title, Scene #03", []int{3}},
		{"Some Title, Scene 4", []int{4}},
		{"Some Title - Vol 1 - Moving In", []int{1}},
		{"Some Title - Vol 1, Scene #2", []int{1, 2}},
		{"Part 2: Some Title", []int{2}},
		{"Episode 12", []int{12}},
		{"Some Title Pt. 2", []int{2}},
		{"Some Title pt2", []int{2}},
		{"Some Title Part II", []int{2}},
		{"Some Title, Part IV (Remastered)", []int{4}},
		{"Some Title Vol. XIV", []int{14}},
		{"Some Title Chapter IX", []int{9}},
		{"Some Title S01E02", []int{1002}},
		{"Some Title s2 e10 - Another Title", []int{2010}},
		{"Some Title #7 - Another Title", []int{7}},
		{"Some Title 2", []int{2}},
		{"Some Title 2!", []int{2}},
		{"Some Title (3)", []int{3}},
		{"Some Title III", []int{3}},
		{"2 Some Titles", nil},
		{"Some Title 2019", nil},
		{"Some Title (2019)", nil},
		{"Some Title Part IIX", nil},
		{"Some Title Remix", nil},
		{"Some Title", nil},
		{"Another Title's Request", nil},
		{"", nil},
	}
	for _, c := range cases {
		got := sceneNumbers(c.title)
		if len(got) != len(c.want) {
			t.Errorf("sceneNumbers(%q) = %v, want %v", c.title, got, c.want)
			continue
		}
		for i := range got {
			if got[i] != c.want[i] {
				t.Errorf("sceneNumbers(%q) = %v, want %v", c.title, got, c.want)
				break
			}
		}
	}
}

func TestDifferentSceneNumbers(t *testing.T) {
	cases := []struct {
		a, b string
		want bool
	}{
		{"Some Title, Scene #03", "Some Title, Scene #04", true},
		{"Some Title, Scene #03", "Some Title - Scene 3", false},
		{"Some Title Part II", "Some Title Part 2", false},
		{"Some Title Part II", "Some Title Part 3", true},
		{"Some Title", "Some Title, Scene #03", false},
		{"Some Title Vol 1, Scene #2", "Some Title Vol 2, Scene #2", true},
		{"Some Title Vol 1", "Some Title Vol 1, Scene #2", true},
		{"Some Title S01E02", "Some Title S02E02", true},
		{"Some Title 2", "Some Title 3", true},
		{"Some Title", "Another Title", false},
	}
	for _, c := range cases {
		if got := differentSceneNumbers(c.a, c.b); got != c.want {
			t.Errorf("differentSceneNumbers(%q, %q) = %v, want %v", c.a, c.b, got, c.want)
		}
	}
}

func TestDurationsAgree(t *testing.T) {
	cases := []struct {
		a, b float64
		want bool
	}{
		{1378, 1406, true},  // 28s apart on a 23-minute scene
		{1682, 1741, false}, // 59s apart: a different cut
		{2016, 2023, true},
		{4257, 3876, false},
		{2728, 6496, false},
		{7000, 7100, true}, // 100s, under the flat 120s cap
		{7000, 7200, false},
	}
	for _, c := range cases {
		if got := durationsAgree(c.a, c.b, DefaultTolerance); got != c.want {
			t.Errorf("durationsAgree(%v, %v) = %v, want %v", c.a, c.b, got, c.want)
		}
	}
}
