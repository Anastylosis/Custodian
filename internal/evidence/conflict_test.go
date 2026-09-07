package evidence

import (
	"testing"

	"github.com/Anastylosis/Custodian/internal/ledger"
)

const testEndpoint = "https://stashdb.org/graphql"

// conflictCase is one group's worth of input to resolveConflict: two scenes,
// each with its own stash_id and the endpoint's answer about that entry.
type conflictCase struct {
	sceneID     string
	stashID     string
	duration    float64
	title       string
	releaseDate string
	richness    int
}

func buildConflict(cs ...conflictCase) (ledger.Group, map[string]string, map[string][]ledger.Canonical) {
	g := ledger.Group{Verdict: Rejected}
	ids := map[string]string{}
	canons := map[string][]ledger.Canonical{}
	for _, c := range cs {
		g.SceneIDs = append(g.SceneIDs, c.sceneID)
		ids[c.sceneID] = c.stashID
		canons[c.sceneID] = []ledger.Canonical{{
			SceneID: c.sceneID, Source: "stash-box", Origin: testEndpoint,
			Duration: c.duration, Title: c.title, ReleaseDate: c.releaseDate,
			Richness: c.richness,
		}}
	}
	return g, ids, canons
}

// The re-release case: one scene, two studios, two years apart. The earlier
// release date is the original and wins.
func TestResolveConflictEarliestReleaseWins(t *testing.T) {
	g, ids, canons := buildConflict(
		conflictCase{"25178", "3b0d16cf", 1672, "As Good As it Looks", "2022-09-24", 18},
		conflictCase{"86890", "05a43e02", 1672, "Guidance & Training", "2024-10-05", 16},
	)

	res, ok := resolveConflict(g, testEndpoint, ids, canons, DefaultTolerance)
	if !ok {
		t.Fatal("resolveConflict said no; the two entries are one scene")
	}
	if res.Winner != "3b0d16cf" {
		t.Errorf("winner = %q, want the 2022 entry 3b0d16cf", res.Winner)
	}
	if len(res.Losers) != 1 || res.Losers[0] != "05a43e02" {
		t.Errorf("losers = %v, want [05a43e02]", res.Losers)
	}
	if res.Why != "earliest release 2022-09-24" {
		t.Errorf("why = %q, want the earliest release date", res.Why)
	}
}

// Both entries carry the same release date — the shape of every re-titled
// and re-cut duplicate — so the richer entry decides.
func TestResolveConflictRicherEntryBreaksDateTie(t *testing.T) {
	g, ids, canons := buildConflict(
		conflictCase{"18367", "c6cffb54", 1052, "…Skype Sex Show FULL VERSION", "2014-06-03", 8},
		conflictCase{"84615", "335478cc", 1055, "…Skype Sex Show", "2014-06-03", 22},
	)

	res, ok := resolveConflict(g, testEndpoint, ids, canons, DefaultTolerance)
	if !ok {
		t.Fatal("resolveConflict said no; the two entries are one scene")
	}
	if res.Winner != "335478cc" {
		t.Errorf("winner = %q, want the richer entry 335478cc", res.Winner)
	}
	if res.Why != "same release date 2014-06-03, richer entry (22)" {
		t.Errorf("why = %q, want the tie explained", res.Why)
	}
}

// A stash-box that merged one entry into another returns the merged-away one
// stripped of performers, tags and urls, so richness alone sinks it.
func TestResolveConflictMergedAwayEntryLoses(t *testing.T) {
	g, ids, canons := buildConflict(
		conflictCase{"23535", "be9303e4", 3172, "Free Use Step Mom - Vol 1 - Moving In", "2022-06-11", 30},
		conflictCase{"23554", "6ed4122e", 3192, "Free Use Step Mom - Vol 1 - Moving In", "2022-06-11", 0},
	)

	res, ok := resolveConflict(g, testEndpoint, ids, canons, DefaultTolerance)
	if !ok {
		t.Fatal("resolveConflict said no; the two entries are one scene")
	}
	if res.Winner != "be9303e4" {
		t.Errorf("winner = %q, want the entry that still carries metadata", res.Winner)
	}
}

// Two scenes of one release, near-identical runtimes, same studio, same day.
// Only the numbering says they are different scenes — and it must, because
// resolving this group would delete one of them.
func TestResolveConflictDifferentSceneNumbersStayRejected(t *testing.T) {
	g, ids, canons := buildConflict(
		conflictCase{"39356", "7ea61a78", 2016, "Forsaken, Scene #03", "2013-02-10", 20},
		conflictCase{"39358", "788c0fae", 2023, "Forsaken, Scene #04", "2013-02-10", 19},
	)

	if _, ok := resolveConflict(g, testEndpoint, ids, canons, DefaultTolerance); ok {
		t.Error("resolveConflict merged two numbered scenes of one release")
	}
}

// The same numbering on both sides is not a difference: these really are two
// entries for one scene.
func TestResolveConflictSameSceneNumberResolves(t *testing.T) {
	g, ids, canons := buildConflict(
		conflictCase{"65037", "cb275912", 1052, "My Stepmom, Scene #03", "2018-05-23", 16},
		conflictCase{"7476", "08542ff3", 1052, "My Stepmom, Scene #03", "2018-05-23", 0},
	)

	res, ok := resolveConflict(g, testEndpoint, ids, canons, DefaultTolerance)
	if !ok {
		t.Fatal("resolveConflict said no; both entries are scene #03 of one release")
	}
	if res.Winner != "cb275912" {
		t.Errorf("winner = %q, want cb275912", res.Winner)
	}
}

// A number on one side only says nothing — a stash-box routinely omits it.
func TestResolveConflictNumberOnOneSideOnlyResolves(t *testing.T) {
	g, ids, canons := buildConflict(
		conflictCase{"1", "aaa", 1800, "Forsaken", "2013-02-10", 12},
		conflictCase{"2", "bbb", 1800, "Forsaken, Scene #03", "2013-02-10", 20},
	)

	if _, ok := resolveConflict(g, testEndpoint, ids, canons, DefaultTolerance); !ok {
		t.Error("resolveConflict rejected a group over a number only one title carries")
	}
}

// Runtimes that disagree beyond the tolerance are different cuts, whatever
// the titles say.
func TestResolveConflictDifferentRuntimesStayRejected(t *testing.T) {
	g, ids, canons := buildConflict(
		conflictCase{"77498", "9c133265", 1682, "Gina", "2012-01-01", 20},
		conflictCase{"78558", "0517c05a", 1741, "Gina", "2012-01-01", 22},
	)

	if _, ok := resolveConflict(g, testEndpoint, ids, canons, DefaultTolerance); ok {
		t.Error("resolveConflict merged two cuts 59s apart")
	}
}

// A runtime the endpoint does not know cannot be compared, so the rejection
// stands.
func TestResolveConflictMissingRuntimeStaysRejected(t *testing.T) {
	g, ids, canons := buildConflict(
		conflictCase{"5983", "182428e7", 1317, "Cumming Straight From The Underground", "2011-09-08", 14},
		conflictCase{"5993", "766ec375", 0, "Cumming Straight From The Underground", "2011-09-08", 12},
	)

	if _, ok := resolveConflict(g, testEndpoint, ids, canons, DefaultTolerance); ok {
		t.Error("resolveConflict judged a group against a runtime the endpoint lacks")
	}
}

// A canonical from another endpoint is not an answer about this conflict.
func TestResolveConflictOtherEndpointIgnored(t *testing.T) {
	g, ids, canons := buildConflict(
		conflictCase{"1", "aaa", 1800, "A", "2020-01-01", 10},
		conflictCase{"2", "bbb", 1800, "A", "2020-01-01", 10},
	)
	canons["2"][0].Origin = "https://theporndb.net/graphql"

	if _, ok := resolveConflict(g, testEndpoint, ids, canons, DefaultTolerance); ok {
		t.Error("resolveConflict used another endpoint's canonical")
	}
}

// A scene carrying no stash_id for the endpoint leaves the conflict
// unanswerable.
func TestResolveConflictMissingStashIDStaysRejected(t *testing.T) {
	g, ids, canons := buildConflict(
		conflictCase{"1", "aaa", 1800, "A", "2020-01-01", 10},
		conflictCase{"2", "bbb", 1800, "A", "2020-01-01", 10},
	)
	delete(ids, "2")

	if _, ok := resolveConflict(g, testEndpoint, ids, canons, DefaultTolerance); ok {
		t.Error("resolveConflict resolved a group with a scene it has no id for")
	}
}

// Two scenes that turn out to carry the same id are not a conflict at all.
func TestResolveConflictSingleEntryStaysRejected(t *testing.T) {
	g, ids, canons := buildConflict(
		conflictCase{"1", "aaa", 1800, "A", "2020-01-01", 10},
		conflictCase{"2", "aaa", 1800, "A", "2020-01-01", 10},
	)

	if _, ok := resolveConflict(g, testEndpoint, ids, canons, DefaultTolerance); ok {
		t.Error("resolveConflict resolved a group holding only one entry")
	}
}

// Where nothing separates two entries, the answer still has to be the same
// on every run.
func TestResolveConflictTotalTieIsDeterministic(t *testing.T) {
	g, ids, canons := buildConflict(
		conflictCase{"1", "bbb", 1800, "A", "2020-01-01", 10},
		conflictCase{"2", "aaa", 1800, "A", "2020-01-01", 10},
	)

	for i := 0; i < 20; i++ {
		res, ok := resolveConflict(g, testEndpoint, ids, canons, DefaultTolerance)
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
		Endpoint: testEndpoint, Winner: "3b0d16cf", Losers: []string{"05a43e02"},
		Why: "earliest release 2022-09-24",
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
	want := testEndpoint + " 3b0d16cf over 05a43e02 — earliest release 2022-09-24"
	if ev.Detail != want {
		t.Errorf("detail = %q, want %q", ev.Detail, want)
	}
	// CompleteSceneIDs reads canonical_duration rows ending in "(match)";
	// this row must not look like one.
	if got := CompleteSceneIDs(ledger.Group{Evidence: []Evidence{ev}}); len(got) != 0 {
		t.Errorf("CompleteSceneIDs picked up the resolution row: %v", got)
	}
}

func TestLastSceneNumber(t *testing.T) {
	cases := []struct {
		title string
		want  int
		ok    bool
	}{
		{"Forsaken, Scene #03", 3, true},
		{"Forsaken, Scene 4", 4, true},
		{"My Stepmom, Scene #03", 3, true},
		{"Free Use Step Mom - Vol 1 - Moving In", 1, true},
		{"Free Use Step Mom - Vol 1, Scene #2", 2, true},
		{"Part 2: The Reckoning", 2, true},
		{"Episode 12", 12, true},
		{"As Good As it Looks", 0, false},
		{"Dreaming of Mommy", 0, false},
		{"At Your Wife's Request", 0, false},
	}
	for _, c := range cases {
		got, ok := lastSceneNumber(c.title)
		if ok != c.ok || got != c.want {
			t.Errorf("lastSceneNumber(%q) = %d, %v; want %d, %v", c.title, got, ok, c.want, c.ok)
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
