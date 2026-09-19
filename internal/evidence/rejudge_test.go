package evidence

import (
	"context"
	"strings"
	"testing"

	"github.com/Anastylosis/Custodian/internal/ledger"
	stash "github.com/Anastylosis/stash-go"
)

// seedGroup writes the given scenes and one candidate_group holding them
// under verdict, in a single run.
func seedGroup(t *testing.T, l *ledger.Ledger, signature, verdict string, scenes ...stash.Scene) {
	t.Helper()
	ctx := context.Background()
	runID, err := l.BeginRun(ctx, "scan", "")
	if err != nil {
		t.Fatalf("BeginRun: %v", err)
	}
	if err := l.UpsertScenes(ctx, runID, scenes); err != nil {
		t.Fatalf("UpsertScenes: %v", err)
	}
	ids := make([]string, len(scenes))
	for i, sc := range scenes {
		ids[i] = sc.ID
	}
	if err := l.ReplaceGroups(ctx, runID, []ledger.Group{
		{Signature: signature, SceneIDs: ids, Verdict: verdict, Reason: "seed"},
	}); err != nil {
		t.Fatalf("ReplaceGroups: %v", err)
	}
}

// putCanonical stores a canonical row the ledger will read back: Canonicals
// only returns a row still tied to its scene, so a stash-box row is keyed to
// the scene's stash_id on origin (the scene is linked to a made-up entry
// when the fixture gave it none) and an fss row to the fixture scenes' empty
// title and date.
func putCanonical(t *testing.T, l *ledger.Ledger, sceneID, source, origin string, duration float64) {
	t.Helper()
	ctx := context.Background()
	key := ledger.TitleDateKey("", "")
	if source == "stash-box" {
		refs, err := l.SceneStashIDs(ctx, []string{sceneID})
		if err != nil {
			t.Fatalf("SceneStashIDs: %v", err)
		}
		key = ""
		for _, r := range refs[sceneID] {
			if r.Endpoint == origin {
				key = r.StashID
			}
		}
		if key == "" {
			key = "sid-" + sceneID
			if _, err := l.DB().ExecContext(ctx,
				`INSERT INTO scene_stash_id(scene_id, endpoint, stash_id) VALUES(?, ?, ?)`, sceneID, origin, key); err != nil {
				t.Fatalf("linking scene %s to %s: %v", sceneID, origin, err)
			}
		}
	}
	if err := l.PutCanonical(ctx, ledger.Canonical{
		SceneID: sceneID, Source: source, Origin: origin, Duration: duration, LookupKey: key, FetchedRun: 1,
	}); err != nil {
		t.Fatalf("PutCanonical: %v", err)
	}
}

func TestRejudgeAllMatchMovesToCertain(t *testing.T) {
	l := newTestLedger(t)
	seedGroup(t, l, "sig-1", Conflicted,
		fixtureScene("1", 1000, 1_000_000, "h1"),
		fixtureScene("2", 1010, 900_000, "h2"))
	putCanonical(t, l, "1", "stash-box", "https://sb", 1005)
	putCanonical(t, l, "2", "stash-box", "https://sb", 1005)

	sum, err := Rejudge(context.Background(), l, DefaultTrimmed)
	if err != nil {
		t.Fatalf("Rejudge: %v", err)
	}
	if sum.ToCertain != 1 {
		t.Fatalf("ToCertain = %d, want 1: %+v", sum.ToCertain, sum)
	}

	groups, err := l.Groups(context.Background(), ledger.GroupFilter{})
	if err != nil {
		t.Fatalf("Groups: %v", err)
	}
	if len(groups) != 1 || groups[0].Verdict != Certain {
		t.Fatalf("group verdict = %+v, want certain", groups)
	}
}

func TestRejudgeOneMatchOthersShorterMovesToPartial(t *testing.T) {
	l := newTestLedger(t)
	seedGroup(t, l, "sig-1", Conflicted,
		fixtureScene("1", 1000, 1_000_000, "h1"), // matches canonical
		fixtureScene("2", 245, 900_000, "h2"))    // a clip
	putCanonical(t, l, "1", "stash-box", "https://sb", 1000)
	putCanonical(t, l, "2", "stash-box", "https://sb", 1000)

	sum, err := Rejudge(context.Background(), l, DefaultTrimmed)
	if err != nil {
		t.Fatalf("Rejudge: %v", err)
	}
	if sum.ToPartial != 1 {
		t.Fatalf("ToPartial = %d, want 1: %+v", sum.ToPartial, sum)
	}

	groups, err := l.Groups(context.Background(), ledger.GroupFilter{})
	if err != nil {
		t.Fatalf("Groups: %v", err)
	}
	g := groups[0]
	if g.Verdict != ledger.VerdictPartial {
		t.Fatalf("Verdict = %q, want partial", g.Verdict)
	}
	if got := CompleteSceneIDs(g); len(got) != 1 || got[0] != "1" {
		t.Errorf("CompleteSceneIDs = %v, want [1]", got)
	}
	if len(sum.Examples) != 1 || sum.Examples[0].From != Conflicted || sum.Examples[0].To != ledger.VerdictPartial {
		t.Errorf("Examples = %+v", sum.Examples)
	}
}

func TestRejudgeLongerScenesMovesToMistag(t *testing.T) {
	l := newTestLedger(t)
	seedGroup(t, l, "sig-1", Conflicted,
		fixtureScene("1", 1000, 1_000_000, "h1"),
		fixtureScene("2", 1400, 900_000, "h2")) // suspiciously long
	putCanonical(t, l, "1", "stash-box", "https://sb", 1000)
	putCanonical(t, l, "2", "stash-box", "https://sb", 1000)

	sum, err := Rejudge(context.Background(), l, DefaultTrimmed)
	if err != nil {
		t.Fatalf("Rejudge: %v", err)
	}
	if sum.ToMistag != 1 {
		t.Fatalf("ToMistag = %d, want 1: %+v", sum.ToMistag, sum)
	}
	groups, err := l.Groups(context.Background(), ledger.GroupFilter{})
	if err != nil {
		t.Fatalf("Groups: %v", err)
	}
	g := groups[0]
	if g.Verdict != ledger.VerdictMistag {
		t.Fatalf("Verdict = %q, want mistag", g.Verdict)
	}
	if !strings.Contains(g.Reason, "1400s vs canonical 1000s") {
		t.Errorf("Reason = %q, want it to quote the durations", g.Reason)
	}
}

func TestRejudgeDisagreeingSourcesMovesToMistag(t *testing.T) {
	l := newTestLedger(t)
	seedGroup(t, l, "sig-1", Conflicted,
		fixtureScene("1", 1000, 1_000_000, "h1"),
		fixtureScene("2", 600, 900_000, "h2"))
	putCanonical(t, l, "1", "stash-box", "https://sb", 1137)
	putCanonical(t, l, "1", "fss", "/path/to/fss.db", 600) // disagrees wildly with the stash-box row
	putCanonical(t, l, "2", "stash-box", "https://sb", 600)

	sum, err := Rejudge(context.Background(), l, DefaultTrimmed)
	if err != nil {
		t.Fatalf("Rejudge: %v", err)
	}
	if sum.ToMistag != 1 {
		t.Fatalf("ToMistag = %d, want 1: %+v", sum.ToMistag, sum)
	}
	groups, err := l.Groups(context.Background(), ledger.GroupFilter{})
	if err != nil {
		t.Fatalf("Groups: %v", err)
	}
	if groups[0].Reason != "sources disagree" {
		t.Errorf("Reason = %q, want %q", groups[0].Reason, "sources disagree")
	}
}

func TestRejudgeSkipsGroupsMissingAnyCanonical(t *testing.T) {
	l := newTestLedger(t)
	seedGroup(t, l, "sig-1", Conflicted,
		fixtureScene("1", 1000, 1_000_000, "h1"),
		fixtureScene("2", 1000, 900_000, "h2"))
	putCanonical(t, l, "1", "stash-box", "https://sb", 1000) // scene 2 has none

	sum, err := Rejudge(context.Background(), l, DefaultTrimmed)
	if err != nil {
		t.Fatalf("Rejudge: %v", err)
	}
	if sum.ToCertain != 0 || sum.ToPartial != 0 || sum.ToMistag != 0 {
		t.Errorf("summary = %+v, want no moves (scene 2 has no canonical)", sum)
	}
	groups, err := l.Groups(context.Background(), ledger.GroupFilter{})
	if err != nil {
		t.Fatalf("Groups: %v", err)
	}
	if groups[0].Verdict != Conflicted {
		t.Errorf("Verdict = %q, want it left as conflicted", groups[0].Verdict)
	}
}

func TestRejudgeNoOpWhenVerdictAlreadyMatches(t *testing.T) {
	l := newTestLedger(t)
	seedGroup(t, l, "sig-1", Certain,
		fixtureScene("1", 1000, 1_000_000, "h1"),
		fixtureScene("2", 1000, 900_000, "h2"))
	putCanonical(t, l, "1", "stash-box", "https://sb", 1000)
	putCanonical(t, l, "2", "stash-box", "https://sb", 1000)

	sum, err := Rejudge(context.Background(), l, DefaultTrimmed)
	if err != nil {
		t.Fatalf("Rejudge: %v", err)
	}
	if sum.ToCertain != 0 || len(sum.Examples) != 0 {
		t.Errorf("summary = %+v, want nothing counted (already certain)", sum)
	}
}

func TestCompleteSceneIDsParsesMatchingScenes(t *testing.T) {
	g := ledger.Group{Evidence: []ledger.Evidence{
		{Generator: "canonical_duration", Kind: "canonical_duration", Detail: "1: fss: 600s actual vs 601s canonical (match)"},
		{Generator: "canonical_duration", Kind: "canonical_duration", Detail: "2: fss: 245s actual vs 601s canonical (shorter)"},
		{Generator: "stash_id", Kind: "shared_stash_id", Detail: "irrelevant"},
	}}
	got := CompleteSceneIDs(g)
	if len(got) != 1 || got[0] != "1" {
		t.Errorf("CompleteSceneIDs = %v, want [1]", got)
	}
}

func TestClassifyBoundaryOfTrimmedThreshold(t *testing.T) {
	trimmed := Trimmed{Percent: 0.05, Seconds: 90}
	// canonical 1000s: limit = min(50, 90) = 50.
	if got := classify(950, 1000, trimmed); got != classMatch {
		t.Errorf("classify(950, 1000) = %v, want match (spread == limit)", got)
	}
	if got := classify(949.9, 1000, trimmed); got != classShorter {
		t.Errorf("classify(949.9, 1000) = %v, want shorter (just over limit)", got)
	}
	if got := classify(1050, 1000, trimmed); got != classMatch {
		t.Errorf("classify(1050, 1000) = %v, want match (spread == limit)", got)
	}
	if got := classify(1050.1, 1000, trimmed); got != classLonger {
		t.Errorf("classify(1050.1, 1000) = %v, want longer (just over limit)", got)
	}
}

func TestRejudgeSkipsGroupsWhoseCanonicalCarriesNoRuntime(t *testing.T) {
	// stash-box often has no duration for a scene, and `canon` stores the
	// row anyway. Judged against a canonical of 0 every real duration reads
	// as longer, which would force the group to mistag — the verdict that
	// says the metadata is wrong — on no evidence at all.
	l := newTestLedger(t)
	seedGroup(t, l, "sig-1", Conflicted,
		fixtureScene("1", 5618, 3_600_000, "h1"),
		fixtureScene("2", 4950, 2_300_000, "h2"))
	putCanonical(t, l, "1", "stash-box", "https://sb", 0)
	putCanonical(t, l, "2", "stash-box", "https://sb", 0)

	sum, err := Rejudge(context.Background(), l, DefaultTrimmed)
	if err != nil {
		t.Fatalf("Rejudge: %v", err)
	}
	if sum.ToMistag != 0 {
		t.Errorf("ToMistag = %d, want 0 (a canonical of 0s is no canonical)", sum.ToMistag)
	}
	groups, err := l.Groups(context.Background(), ledger.GroupFilter{})
	if err != nil {
		t.Fatalf("Groups: %v", err)
	}
	if groups[0].Verdict != Conflicted {
		t.Errorf("Verdict = %q, want it left as conflicted", groups[0].Verdict)
	}
}

func TestRejudgeIgnoresAZeroRowBesideARealOne(t *testing.T) {
	// A scene carrying both a runtime-less row and a real one is judged on
	// the real one, and the pair must not read as "sources disagree".
	l := newTestLedger(t)
	seedGroup(t, l, "sig-1", Conflicted,
		fixtureScene("1", 1000, 1_000_000, "h1"),
		fixtureScene("2", 1000, 900_000, "h2"))
	putCanonical(t, l, "1", "stash-box", "https://sb", 0)
	putCanonical(t, l, "1", "fss", "https://fss", 1000)
	putCanonical(t, l, "2", "fss", "https://fss", 1000)

	sum, err := Rejudge(context.Background(), l, DefaultTrimmed)
	if err != nil {
		t.Fatalf("Rejudge: %v", err)
	}
	if sum.ToCertain != 1 || sum.ToMistag != 0 {
		t.Errorf("summary = %+v, want 1 to certain and no mistag", sum)
	}
}

// seedRejectedConflict writes a two-scene group rejected for a stash_id
// conflict, with the endpoint's answer about each entry already stored —
// the state `scan` then `canon` leave behind.
func seedRejectedConflict(t *testing.T, l *ledger.Ledger, endpoint string, a, b conflictCase, actualA, actualB float64) {
	t.Helper()
	ctx := context.Background()
	runID, err := l.BeginRun(ctx, "scan", "")
	if err != nil {
		t.Fatalf("BeginRun: %v", err)
	}
	scenes := []stash.Scene{
		fixtureScene(a.sceneID, actualA, 2_000_000, "hash"+a.sceneID, stash.StashID{Endpoint: endpoint, ID: a.stashID}),
		fixtureScene(b.sceneID, actualB, 1_000_000, "hash"+b.sceneID, stash.StashID{Endpoint: endpoint, ID: b.stashID}),
	}
	if err := l.UpsertScenes(ctx, runID, scenes); err != nil {
		t.Fatalf("UpsertScenes: %v", err)
	}
	if err := l.ReplaceGroups(ctx, runID, []ledger.Group{{
		Signature: "sig-conflict",
		SceneIDs:  []string{a.sceneID, b.sceneID},
		Verdict:   Rejected,
		Reason:    endpoint + " " + a.stashID + " vs " + b.stashID,
		Evidence: []Evidence{{
			Generator: "stash_id", Kind: "stash_id_conflict",
			Detail: endpoint + " " + a.stashID + " vs " + b.stashID,
		}},
	}}); err != nil {
		t.Fatalf("ReplaceGroups: %v", err)
	}
	for _, c := range []conflictCase{a, b} {
		if err := l.PutCanonical(ctx, ledger.Canonical{
			SceneID: c.sceneID, Source: "stash-box", Origin: endpoint,
			Duration: c.duration, Title: c.title, ReleaseDate: c.releaseDate,
			Richness: c.richness, MatchedBy: "stash_id", LookupKey: c.stashID, FetchedRun: runID,
		}); err != nil {
			t.Fatalf("PutCanonical: %v", err)
		}
	}
}

// The whole point of the rule: a rejection the stash-box itself overturns
// rejoins the chain, and says on the group which entry it kept.
func TestRejudgeResolvesStashIDConflict(t *testing.T) {
	ctx := context.Background()
	l := newTestLedger(t)
	seedRejectedConflict(t, l, testEndpoint,
		conflictCase{"25178", "3b0d16cf", 1672, "As Good As it Looks", "2022-09-24", 18},
		conflictCase{"86890", "05a43e02", 1672, "Guidance & Training", "2024-10-05", 16},
		1672, 1672)

	sum, err := Rejudge(ctx, l, DefaultTrimmed)
	if err != nil {
		t.Fatalf("Rejudge: %v", err)
	}
	if sum.Resolved != 1 {
		t.Errorf("Resolved = %d, want 1", sum.Resolved)
	}
	if sum.ToCertain != 1 {
		t.Errorf("ToCertain = %d, want 1: %+v", sum.ToCertain, sum)
	}

	groups, err := l.Groups(ctx, ledger.GroupFilter{})
	if err != nil {
		t.Fatalf("Groups: %v", err)
	}
	if len(groups) != 1 || groups[0].Verdict != Certain {
		t.Fatalf("verdict = %+v, want certain", groups)
	}
	var resolved string
	for _, e := range groups[0].Evidence {
		if e.Kind == "stash_id_resolved" {
			resolved = e.Detail
		}
	}
	if !strings.Contains(resolved, "3b0d16cf over 05a43e02") {
		t.Errorf("resolution evidence = %q, want the 2022 entry kept", resolved)
	}
}

// Two numbered scenes of one release keep their rejection, and nothing about
// the group changes.
func TestRejudgeLeavesUnresolvableConflictRejected(t *testing.T) {
	ctx := context.Background()
	l := newTestLedger(t)
	seedRejectedConflict(t, l, testEndpoint,
		conflictCase{"39356", "7ea61a78", 2016, "Forsaken, Scene #03", "2013-02-10", 20},
		conflictCase{"39358", "788c0fae", 2023, "Forsaken, Scene #04", "2013-02-10", 19},
		2016, 2023)

	sum, err := Rejudge(ctx, l, DefaultTrimmed)
	if err != nil {
		t.Fatalf("Rejudge: %v", err)
	}
	if sum.Resolved != 0 || sum.ToCertain != 0 {
		t.Errorf("summary = %+v, want nothing moved", sum)
	}

	groups, err := l.Groups(ctx, ledger.GroupFilter{})
	if err != nil {
		t.Fatalf("Groups: %v", err)
	}
	if len(groups) != 1 || groups[0].Verdict != Rejected {
		t.Fatalf("verdict = %+v, want the rejection to stand", groups)
	}
}

// A rejection with no canonicals is left where it was: canon has not been
// run for it yet, and a rejection is not something to guess at.
func TestRejudgeLeavesRejectedWithoutCanonicalsAlone(t *testing.T) {
	ctx := context.Background()
	l := newTestLedger(t)
	seedGroup(t, l, "sig-1", Rejected,
		fixtureScene("1", 1000, 1_000_000, "h1", stash.StashID{Endpoint: testEndpoint, ID: "aaa"}),
		fixtureScene("2", 1000, 900_000, "h2", stash.StashID{Endpoint: testEndpoint, ID: "bbb"}))

	sum, err := Rejudge(ctx, l, DefaultTrimmed)
	if err != nil {
		t.Fatalf("Rejudge: %v", err)
	}
	if sum.Resolved != 0 {
		t.Errorf("Resolved = %d, want 0", sum.Resolved)
	}
	groups, err := l.Groups(ctx, ledger.GroupFilter{})
	if err != nil {
		t.Fatalf("Groups: %v", err)
	}
	if groups[0].Verdict != Rejected {
		t.Fatalf("verdict = %q, want rejected", groups[0].Verdict)
	}
}

// A group rejected for something other than a stash_id conflict has no
// endpoint to ask, so it is never reconsidered.
func TestRejudgeIgnoresRejectionWithoutConflictEvidence(t *testing.T) {
	ctx := context.Background()
	l := newTestLedger(t)
	seedGroup(t, l, "sig-1", Rejected,
		fixtureScene("1", 1000, 1_000_000, "h1"),
		fixtureScene("2", 1000, 900_000, "h2"))
	putCanonical(t, l, "1", "stash-box", testEndpoint, 1000)
	putCanonical(t, l, "2", "stash-box", testEndpoint, 1000)

	sum, err := Rejudge(ctx, l, DefaultTrimmed)
	if err != nil {
		t.Fatalf("Rejudge: %v", err)
	}
	if sum.Resolved != 0 || sum.ToCertain != 0 {
		t.Errorf("summary = %+v, want the rejection untouched", sum)
	}
}

// retireFile tombstones a file row the way UpsertScenes does when Stash stops
// listing it on its scene, which drops the scene out of ledger.PrimaryFiles.
func retireFile(t *testing.T, l *ledger.Ledger, fileID string) {
	t.Helper()
	if _, err := l.DB().ExecContext(context.Background(),
		`UPDATE file SET gone_run = seen_run, is_primary = 0 WHERE id = ?`, fileID); err != nil {
		t.Fatalf("retiring file %s: %v", fileID, err)
	}
}

// A scene whose primary file is gone is absent from ledger.PrimaryFiles.
// Read as a duration of zero it classified "shorter", which made a `partial`
// of the group with that scene the loser — a verdict about a file nobody
// measured.
func TestRejudgeSkipsAGroupWithASceneMissingItsPrimaryFile(t *testing.T) {
	ctx := context.Background()
	for _, verdict := range []string{Conflicted, Certain} {
		t.Run(verdict, func(t *testing.T) {
			l := newTestLedger(t)
			seedGroup(t, l, "sig-1", verdict,
				fixtureScene("1", 1000, 1_000_000, "h1"),
				fixtureScene("2", 1000, 900_000, "h2"))
			putCanonical(t, l, "1", "stash-box", "https://sb", 1000)
			putCanonical(t, l, "2", "stash-box", "https://sb", 1000)
			retireFile(t, l, "f2")

			sum, err := Rejudge(ctx, l, DefaultTrimmed)
			if err != nil {
				t.Fatalf("Rejudge: %v", err)
			}
			if sum.ToCertain+sum.ToPartial+sum.ToMistag != 0 {
				t.Errorf("summary = %+v, want nothing moved", sum)
			}
			if sum.Unjudged != 1 {
				t.Errorf("Unjudged = %d, want 1", sum.Unjudged)
			}

			groups, err := l.Groups(ctx, ledger.GroupFilter{})
			if err != nil {
				t.Fatalf("Groups: %v", err)
			}
			if len(groups) != 1 || groups[0].Verdict != verdict || groups[0].Reason != "seed" {
				t.Fatalf("group = %+v, want it left %s", groups, verdict)
			}
			if hasEvidenceKind(&groups[0], "canonical_duration") {
				t.Errorf("Evidence = %+v, want no canonical_duration row for a scene nobody measured", groups[0].Evidence)
			}
		})
	}
}

// A file Stash could not probe carries a duration of zero, which is no more
// a measurement than a missing row is.
func TestRejudgeSkipsAGroupWithAnUnmeasuredDuration(t *testing.T) {
	ctx := context.Background()
	l := newTestLedger(t)
	seedGroup(t, l, "sig-1", Conflicted,
		fixtureScene("1", 1000, 1_000_000, "h1"),
		fixtureScene("2", 0, 900_000, "h2"))
	putCanonical(t, l, "1", "stash-box", "https://sb", 1000)
	putCanonical(t, l, "2", "stash-box", "https://sb", 1000)

	sum, err := Rejudge(ctx, l, DefaultTrimmed)
	if err != nil {
		t.Fatalf("Rejudge: %v", err)
	}
	if sum.Unjudged != 1 || sum.ToPartial != 0 {
		t.Fatalf("summary = %+v, want the group unjudged, not partial", sum)
	}
	groups, err := l.Groups(ctx, ledger.GroupFilter{Verdict: Conflicted})
	if err != nil {
		t.Fatalf("Groups: %v", err)
	}
	if len(groups) != 1 {
		t.Fatalf("conflicted groups = %d, want the group left where it was", len(groups))
	}
}
