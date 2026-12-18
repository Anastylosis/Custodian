package evidence

import (
	"context"
	"sort"
	"strings"
	"testing"

	"github.com/Anastylosis/Custodian/internal/ledger"
	stash "github.com/Anastylosis/stash-go"
)

// seedGroup writes the given scenes and one candidate_group holding them
// under verdict, in a single run, found by a shared stash_id.
func seedGroup(t *testing.T, l *ledger.Ledger, signature, verdict string, scenes ...stash.Scene) {
	t.Helper()
	seedGroupWith(t, l, signature, verdict, []Evidence{{Generator: "stash_id", Kind: "shared_stash_id", Detail: "seed"}}, scenes...)
}

func seedGroupWith(t *testing.T, l *ledger.Ledger, signature, verdict string, evs []Evidence, scenes ...stash.Scene) {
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
		{Signature: signature, SceneIDs: ids, Verdict: verdict, Reason: "seed", Evidence: evs},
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
	for i, c := range []conflictCase{a, b} {
		if c.studio != "" {
			scenes[i].Studio = &stash.Studio{ID: "studio-" + c.studio, Name: c.studio}
		}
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
		conflictCase{"101", "aaaa1111", 1672, "Some Title", "2022-09-24", 18, ""},
		conflictCase{"102", "bbbb2222", 1672, "Some Title", "2024-10-05", 16, ""},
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
	if !strings.Contains(resolved, "aaaa1111 over bbbb2222 — titles match") {
		t.Errorf("resolution evidence = %q, want the 2022 entry kept and what tied the two together", resolved)
	}
}

// A conflict a resolution lifted is settled again on every rejudge: the
// resolution row survives an idle run, and a withdrawn identity rejects the
// group and drops its keeper.
func TestRejudgeSettlesALiftedConflictAgain(t *testing.T) {
	ctx := context.Background()
	l := newTestLedger(t)
	seedRejectedConflict(t, l, testEndpoint,
		conflictCase{"101", "aaaa1111", 1672, "Some Title", "2022-09-24", 18, ""},
		conflictCase{"102", "bbbb2222", 1672, "Some Title", "2024-10-05", 16, ""},
		1672, 1672)
	if _, err := Rejudge(ctx, l, DefaultTrimmed); err != nil {
		t.Fatalf("Rejudge: %v", err)
	}
	if err := l.SetChoice(ctx, "sig-conflict", "101", []string{"102"}, nil); err != nil {
		t.Fatalf("SetChoice: %v", err)
	}

	sum, err := Rejudge(ctx, l, DefaultTrimmed)
	if err != nil {
		t.Fatalf("idle Rejudge: %v", err)
	}
	if sum.ToCertain+sum.Reverted != 0 {
		t.Errorf("idle Rejudge moved something: %+v", sum)
	}
	g := onlyGroup(t, l)
	if g.Verdict != Certain || g.Keeper != "101" || !hasEvidenceKind(&g, "stash_id_resolved") {
		t.Fatalf("after idle Rejudge: verdict %s keeper %q evidence %+v, want certain, 101, resolution kept", g.Verdict, g.Keeper, g.Evidence)
	}

	if err := l.PutCanonical(ctx, ledger.Canonical{
		SceneID: "102", Source: "stash-box", Origin: testEndpoint, Duration: 1672,
		Title: "An Entirely Different Scene", ReleaseDate: "2024-10-05", Richness: 16,
		MatchedBy: "stash_id", LookupKey: "bbbb2222",
	}); err != nil {
		t.Fatalf("PutCanonical: %v", err)
	}
	if _, err := Rejudge(ctx, l, DefaultTrimmed); err != nil {
		t.Fatalf("Rejudge after withdrawal: %v", err)
	}
	g = onlyGroup(t, l)
	if g.Verdict != Rejected || g.Keeper != "" {
		t.Errorf("after withdrawal: verdict %s keeper %q, want rejected with no keeper", g.Verdict, g.Keeper)
	}
}

func onlyGroup(t *testing.T, l *ledger.Ledger) ledger.Group {
	t.Helper()
	groups, err := l.Groups(context.Background(), ledger.GroupFilter{})
	if err != nil || len(groups) != 1 {
		t.Fatalf("Groups = %+v, %v, want one", groups, err)
	}
	return groups[0]
}

// Two entries of one length, which is all a phash group's scenes ever are:
// nothing the endpoint says ties them together, so its "two scenes" stands.
func TestRejudgeLeavesAConflictRejectedOnRuntimeAgreementAlone(t *testing.T) {
	ctx := context.Background()
	l := newTestLedger(t)
	seedRejectedConflict(t, l, testEndpoint,
		conflictCase{"101", "aaaa1111", 1672, "Some Title", "2022-09-24", 18, "Some Studio"},
		conflictCase{"102", "bbbb2222", 1672, "Another Title", "2024-10-05", 16, "Some Studio"},
		1672, 1672)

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

// The studio half of the identity is the scene's own studio in Stash, read
// from the ledger: same day, same studio, and a title with words bolted on.
func TestRejudgeResolvesAConflictOnReleaseDateAndStudio(t *testing.T) {
	ctx := context.Background()
	l := newTestLedger(t)
	seedRejectedConflict(t, l, testEndpoint,
		conflictCase{"101", "aaaa1111", 1672, "Some Title FULL VERSION", "2022-09-24", 8, "Some Studio"},
		conflictCase{"102", "bbbb2222", 1672, "Some Title", "2022-09-24", 16, "Some Studio"},
		1672, 1672)

	sum, err := Rejudge(ctx, l, DefaultTrimmed)
	if err != nil {
		t.Fatalf("Rejudge: %v", err)
	}
	if sum.Resolved != 1 || sum.ToCertain != 1 {
		t.Errorf("summary = %+v, want the conflict settled", sum)
	}
	groups, err := l.Groups(ctx, ledger.GroupFilter{})
	if err != nil {
		t.Fatalf("Groups: %v", err)
	}
	var resolved string
	for _, e := range groups[0].Evidence {
		if e.Kind == "stash_id_resolved" {
			resolved = e.Detail
		}
	}
	if !strings.Contains(resolved, "bbbb2222 over aaaa1111 — same release date and studio") {
		t.Errorf("resolution evidence = %q, want the richer entry and the date-and-studio tie", resolved)
	}
}

// otherEndpoint is a second stash-box the scenes of a group can disagree on.
const otherEndpoint = "https://stashbox.example/graphql"

// seedSecondEndpoint gives the two scenes of seedRejectedConflict's group a
// stash_id each on otherEndpoint, and the canonical rows `canon` would have
// fetched for them. The group's evidence still names testEndpoint alone —
// what a ledger scanned before every endpoint was reported looks like.
func seedSecondEndpoint(t *testing.T, l *ledger.Ledger, a, b conflictCase) {
	t.Helper()
	ctx := context.Background()
	for _, c := range []conflictCase{a, b} {
		if _, err := l.DB().ExecContext(ctx,
			`INSERT INTO scene_stash_id(scene_id, endpoint, stash_id) VALUES(?, ?, ?)`,
			c.sceneID, otherEndpoint, c.stashID); err != nil {
			t.Fatalf("adding a second stash_id to scene %s: %v", c.sceneID, err)
		}
		if err := l.PutCanonical(ctx, ledger.Canonical{
			SceneID: c.sceneID, Source: "stash-box", Origin: otherEndpoint,
			Duration: c.duration, Title: c.title, ReleaseDate: c.releaseDate,
			Richness: c.richness, MatchedBy: "stash_id", LookupKey: c.stashID, FetchedRun: 1,
		}); err != nil {
			t.Fatalf("PutCanonical: %v", err)
		}
	}
}

// The scenes disagree on two endpoints. The first one's entries are one
// scene told twice; the second files them as two numbered scenes. Only the
// first endpoint was ever examined, so its answer alone lifted the rejection.
func TestRejudgeLeavesAConflictRejectedWhenASecondEndpointDoesNotSettle(t *testing.T) {
	ctx := context.Background()
	l := newTestLedger(t)
	seedRejectedConflict(t, l, testEndpoint,
		conflictCase{"101", "aaaa1111", 1672, "Some Title", "2022-09-24", 18, ""},
		conflictCase{"102", "bbbb2222", 1672, "Some Title", "2022-09-24", 16, ""},
		1672, 1672)
	seedSecondEndpoint(t, l,
		conflictCase{"101", "cccc3333", 1672, "Some Title, Scene #01", "2022-09-24", 18, ""},
		conflictCase{"102", "dddd4444", 1672, "Some Title, Scene #02", "2022-09-24", 16, ""})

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

// Both endpoints settle, and the group says so once per endpoint.
func TestRejudgeResolvesAConflictOnEveryEndpoint(t *testing.T) {
	ctx := context.Background()
	l := newTestLedger(t)
	seedRejectedConflict(t, l, testEndpoint,
		conflictCase{"101", "aaaa1111", 1672, "Some Title", "2022-09-24", 18, ""},
		conflictCase{"102", "bbbb2222", 1672, "Some Title", "2022-09-24", 16, ""},
		1672, 1672)
	seedSecondEndpoint(t, l,
		conflictCase{"101", "cccc3333", 1672, "Some Title", "2022-09-24", 4, ""},
		conflictCase{"102", "dddd4444", 1672, "Some Title", "2022-09-24", 9, ""})

	sum, err := Rejudge(ctx, l, DefaultTrimmed)
	if err != nil {
		t.Fatalf("Rejudge: %v", err)
	}
	if sum.Resolved != 1 || sum.ToCertain != 1 {
		t.Errorf("summary = %+v, want one group settled", sum)
	}
	groups, err := l.Groups(ctx, ledger.GroupFilter{})
	if err != nil {
		t.Fatalf("Groups: %v", err)
	}
	var resolved []string
	for _, e := range groups[0].Evidence {
		if e.Kind == "stash_id_resolved" {
			resolved = append(resolved, e.Detail)
		}
	}
	sort.Strings(resolved)
	if len(resolved) != 2 ||
		!strings.HasPrefix(resolved[0], otherEndpoint+" dddd4444 over cccc3333") ||
		!strings.HasPrefix(resolved[1], testEndpoint+" aaaa1111 over bbbb2222") {
		t.Errorf("resolution evidence = %q, want one row per endpoint", resolved)
	}

	// Idle: two resolution rows are still the same judgement.
	sum, err = Rejudge(ctx, l, DefaultTrimmed)
	if err != nil {
		t.Fatalf("Rejudge again: %v", err)
	}
	if sum.Resolved != 0 || sum.ToCertain != 0 || sum.Reverted != 0 {
		t.Errorf("idle summary = %+v, want nothing counted", sum)
	}
}

// A scene Stash links to two entries of the endpoint in conflict cannot be
// held to either.
func TestRejudgeLeavesAConflictRejectedWhenASceneCarriesTwoIDsForTheEndpoint(t *testing.T) {
	ctx := context.Background()
	l := newTestLedger(t)
	seedRejectedConflict(t, l, testEndpoint,
		conflictCase{"101", "aaaa1111", 1672, "Some Title", "2022-09-24", 18, ""},
		conflictCase{"102", "bbbb2222", 1672, "Some Title", "2022-09-24", 16, ""},
		1672, 1672)
	if _, err := l.DB().ExecContext(ctx,
		`INSERT INTO scene_stash_id(scene_id, endpoint, stash_id) VALUES('102', ?, 'eeee5555')`, testEndpoint); err != nil {
		t.Fatalf("adding a second stash_id: %v", err)
	}

	sum, err := Rejudge(ctx, l, DefaultTrimmed)
	if err != nil {
		t.Fatalf("Rejudge: %v", err)
	}
	if sum.Resolved != 0 || sum.ToCertain != 0 {
		t.Errorf("summary = %+v, want nothing moved", sum)
	}
}

// Two numbered scenes of one release keep their rejection, and nothing about
// the group changes.
func TestRejudgeLeavesUnresolvableConflictRejected(t *testing.T) {
	ctx := context.Background()
	l := newTestLedger(t)
	seedRejectedConflict(t, l, testEndpoint,
		conflictCase{"101", "aaaa1111", 2016, "Some Title, Scene #03", "2013-02-10", 20, "Some Studio"},
		conflictCase{"102", "bbbb2222", 2023, "Some Title, Scene #04", "2013-02-10", 19, "Some Studio"},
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

// seedDerived writes a group at a verdict only a canonical judgement
// reaches, carrying the canonical_duration rows that judgement stored.
func seedDerived(t *testing.T, l *ledger.Ledger, verdict string, evs []Evidence, scenes ...stash.Scene) {
	t.Helper()
	seedGroup(t, l, "sig-1", Conflicted, scenes...)
	if err := l.UpdateVerdict(context.Background(), "sig-1", verdict, "seeded by an earlier rejudge", evs); err != nil {
		t.Fatalf("UpdateVerdict: %v", err)
	}
}

func canonRow(sceneID string, actual, canon float64, c class) Evidence {
	return canonicalDurationEvidence(sceneJudgement{SceneID: sceneID, Actual: actual, Canon: canon, Source: "stash-box", Class: c})
}

// judgeGroup never reads the verdict a group already has, so a group rejudge
// moved must stay within its reach: a canonical corrected since, or a
// threshold changed on the command line, has to be able to move it again.
func TestRejudgeRereadsTheGroupsItMoved(t *testing.T) {
	ctx := context.Background()
	cases := []struct {
		name     string
		from     string
		a, b     float64 // actual durations
		canon    float64
		want     string
		complete []string
	}{
		{"partial whose canonical was corrected is certain", ledger.VerdictPartial, 1000, 990, 1000, Certain, []string{"1", "2"}},
		{"mistag whose canonical was corrected is partial", ledger.VerdictMistag, 1000, 245, 1000, ledger.VerdictPartial, []string{"1"}},
		{"partial that is now a mistag", ledger.VerdictPartial, 1400, 1000, 1000, ledger.VerdictMistag, nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			l := newTestLedger(t)
			seedDerived(t, l, tc.from,
				[]Evidence{canonRow("1", tc.a, 5000, classShorter), canonRow("2", tc.b, 5000, classShorter)},
				fixtureScene("1", tc.a, 1_000_000, "h1"),
				fixtureScene("2", tc.b, 900_000, "h2"))
			putCanonical(t, l, "1", "stash-box", "https://sb", tc.canon)
			putCanonical(t, l, "2", "stash-box", "https://sb", tc.canon)

			if _, err := Rejudge(ctx, l, DefaultTrimmed); err != nil {
				t.Fatalf("Rejudge: %v", err)
			}
			groups, err := l.Groups(ctx, ledger.GroupFilter{})
			if err != nil {
				t.Fatalf("Groups: %v", err)
			}
			if groups[0].Verdict != tc.want {
				t.Fatalf("Verdict = %q (%s), want %q", groups[0].Verdict, groups[0].Reason, tc.want)
			}
			if tc.want != ledger.VerdictMistag {
				if got := CompleteSceneIDs(groups[0]); strings.Join(got, ",") != strings.Join(tc.complete, ",") {
					t.Errorf("CompleteSceneIDs = %v, want %v", got, tc.complete)
				}
			}
		})
	}
}

// Staying `partial` is not the same as staying put: when the complete copy
// is now the other scene, the evidence `plan` reads must say so, and the
// keeper chosen on the old evidence must go.
func TestRejudgeRefreshesAPartialGroupsEvidenceUnderTheSameVerdict(t *testing.T) {
	ctx := context.Background()
	l := newTestLedger(t)
	seedDerived(t, l, ledger.VerdictPartial,
		[]Evidence{canonRow("1", 300, 300, classMatch), canonRow("2", 1000, 300, classShorter)},
		fixtureScene("1", 300, 1_000_000, "h1"),
		fixtureScene("2", 1000, 900_000, "h2"))
	if err := l.SetChoice(ctx, "sig-1", "1", []string{"2"}, []Step{{Rule: "completeness", Outcome: "eligible: 1"}}); err != nil {
		t.Fatalf("SetChoice: %v", err)
	}
	putCanonical(t, l, "1", "stash-box", "https://sb", 1000)
	putCanonical(t, l, "2", "stash-box", "https://sb", 1000)

	sum, err := Rejudge(ctx, l, DefaultTrimmed)
	if err != nil {
		t.Fatalf("Rejudge: %v", err)
	}
	if sum.ToPartial != 0 || len(sum.Examples) != 0 {
		t.Errorf("summary = %+v, want no move counted: the group was already partial", sum)
	}
	groups, err := l.Groups(ctx, ledger.GroupFilter{Verdict: ledger.VerdictPartial})
	if err != nil || len(groups) != 1 {
		t.Fatalf("partial groups = %v, %v, want one", groups, err)
	}
	if got := CompleteSceneIDs(groups[0]); len(got) != 1 || got[0] != "2" {
		t.Errorf("CompleteSceneIDs = %v, want [2]", got)
	}
	if groups[0].Keeper != "" {
		t.Errorf("Keeper = %q, want it cleared: scene 1 is the clip now", groups[0].Keeper)
	}

	// And a second run has nothing left to do.
	if err := l.SetChoice(ctx, "sig-1", "2", []string{"1"}, []Step{{Rule: "completeness", Outcome: "eligible: 2"}}); err != nil {
		t.Fatalf("SetChoice: %v", err)
	}
	if _, err := Rejudge(ctx, l, DefaultTrimmed); err != nil {
		t.Fatalf("Rejudge again: %v", err)
	}
	groups, _ = l.Groups(ctx, ledger.GroupFilter{Verdict: ledger.VerdictPartial})
	if len(groups) != 1 || groups[0].Keeper != "2" {
		t.Errorf("after an idle rejudge: %+v, want the plan kept", groups)
	}
}

// A `partial` or `mistag` rests on canonical runtimes. When one of them no
// longer counts — the scene's stash_id was corrected, so its row is not
// trusted any more — the verdict has nothing under it, and the group goes
// back to review rather than staying plannable on an answer custodian itself
// has stopped believing.
func TestRejudgeReturnsAGroupWhoseCanonicalsAreGoneToReview(t *testing.T) {
	ctx := context.Background()
	for _, from := range []string{ledger.VerdictPartial, ledger.VerdictMistag} {
		t.Run(from, func(t *testing.T) {
			l := newTestLedger(t)
			seedDerived(t, l, from,
				[]Evidence{canonRow("1", 1000, 1000, classMatch), canonRow("2", 245, 1000, classShorter)},
				fixtureScene("1", 1000, 1_000_000, "h1"),
				fixtureScene("2", 245, 900_000, "h2"))
			putCanonical(t, l, "1", "stash-box", "https://sb", 1000) // scene 2 has none left

			sum, err := Rejudge(ctx, l, DefaultTrimmed)
			if err != nil {
				t.Fatalf("Rejudge: %v", err)
			}
			if sum.Reverted != 1 {
				t.Errorf("Reverted = %d, want 1: %+v", sum.Reverted, sum)
			}
			groups, err := l.Groups(ctx, ledger.GroupFilter{})
			if err != nil {
				t.Fatalf("Groups: %v", err)
			}
			g := groups[0]
			if g.Verdict != Conflicted {
				t.Fatalf("Verdict = %q, want conflicted", g.Verdict)
			}
			if !strings.Contains(g.Reason, "canonical") {
				t.Errorf("Reason = %q, want it to say the canonical runtimes are gone", g.Reason)
			}
			if hasEvidenceKind(&g, "canonical_duration") {
				t.Errorf("Evidence = %+v, want the canonical_duration rows gone with the verdict", g.Evidence)
			}
		})
	}
}

// A settled stash_id conflict stays settled only while the endpoint's
// answers still settle it. Re-read as `certain`, the group must go through
// the same question again — and back to `rejected` when the answer changed.
func TestRejudgeRereadsASettledConflict(t *testing.T) {
	ctx := context.Background()
	l := newTestLedger(t)
	a := conflictCase{"101", "aaaa1111", 1672, "Some Title", "2022-09-24", 18, ""}
	b := conflictCase{"102", "bbbb2222", 1672, "Some Title", "2024-10-05", 16, ""}
	seedRejectedConflict(t, l, testEndpoint, a, b, 1672, 300)

	sum, err := Rejudge(ctx, l, DefaultTrimmed)
	if err != nil {
		t.Fatalf("Rejudge: %v", err)
	}
	if sum.Resolved != 1 || sum.ToPartial != 1 {
		t.Fatalf("summary = %+v, want the conflict settled and the group partial", sum)
	}

	// Idle: the same answers settle it the same way, and nothing is counted.
	sum, err = Rejudge(ctx, l, DefaultTrimmed)
	if err != nil {
		t.Fatalf("Rejudge again: %v", err)
	}
	if sum.Resolved != 0 || sum.ToPartial != 0 || sum.Reverted != 0 {
		t.Errorf("idle summary = %+v, want nothing counted", sum)
	}

	// The endpoint now gives the second entry another runtime: two cuts.
	if err := l.PutCanonical(ctx, ledger.Canonical{
		SceneID: b.sceneID, Source: "stash-box", Origin: testEndpoint, Duration: 300,
		Title: b.title, ReleaseDate: b.releaseDate, Richness: b.richness,
		MatchedBy: "stash_id", LookupKey: b.stashID, FetchedRun: 1,
	}); err != nil {
		t.Fatalf("PutCanonical: %v", err)
	}
	sum, err = Rejudge(ctx, l, DefaultTrimmed)
	if err != nil {
		t.Fatalf("Rejudge after the correction: %v", err)
	}
	if sum.Reverted != 1 {
		t.Errorf("Reverted = %d, want 1: %+v", sum.Reverted, sum)
	}
	groups, err := l.Groups(ctx, ledger.GroupFilter{})
	if err != nil {
		t.Fatalf("Groups: %v", err)
	}
	if groups[0].Verdict != Rejected {
		t.Fatalf("Verdict = %q (%s), want the rejection back", groups[0].Verdict, groups[0].Reason)
	}
	if !strings.Contains(groups[0].Reason, "aaaa1111 vs bbbb2222") {
		t.Errorf("Reason = %q, want the conflict scan reported", groups[0].Reason)
	}
}

// The operator confirmed a group scan had rejected, and a judgement then
// made it `partial`. Read back, it is the operator's `certain` underneath,
// not scan's `rejected`: the conflict needs no settling, and the group does
// not return to `rejected` because the endpoint would not settle it.
func TestRejudgeRereadsAConfirmedConflictWithoutSettlingItAgain(t *testing.T) {
	ctx := context.Background()
	l := newTestLedger(t)
	a := conflictCase{"101", "aaaa1111", 1672, "Some Title, Scene #01", "2022-09-24", 18, ""}
	b := conflictCase{"102", "bbbb2222", 1672, "Some Title, Scene #02", "2022-09-24", 16, ""}
	seedRejectedConflict(t, l, testEndpoint, a, b, 1672, 300)
	if err := l.PutDecision(ctx, ledger.Decision{
		Key: "sig-conflict", Kind: "duplicate", DecidedAt: "2024-01-01T00:00:00Z", Notes: "watched both",
	}); err != nil {
		t.Fatalf("PutDecision: %v", err)
	}
	if err := l.UpdateVerdict(ctx, "sig-conflict", ledger.VerdictMistag, "seeded by an earlier rejudge", nil); err != nil {
		t.Fatalf("UpdateVerdict: %v", err)
	}

	sum, err := Rejudge(ctx, l, DefaultTrimmed)
	if err != nil {
		t.Fatalf("Rejudge: %v", err)
	}
	if sum.ToPartial != 1 || sum.Reverted != 0 || sum.Resolved != 0 {
		t.Errorf("summary = %+v, want the group judged partial, nothing reverted or settled", sum)
	}
}

func TestRejudgeFailsWhenADecisionCannotBeRead(t *testing.T) {
	ctx := context.Background()
	l := newTestLedger(t)
	seedRejectedConflict(t, l, testEndpoint,
		conflictCase{"101", "aaaa1111", 1672, "Some Title", "2022-09-24", 18, ""},
		conflictCase{"102", "bbbb2222", 1672, "Another Title", "2024-10-05", 16, ""}, 1672, 300)
	if err := l.UpdateVerdict(ctx, "sig-conflict", ledger.VerdictPartial, "seeded", nil); err != nil {
		t.Fatalf("UpdateVerdict: %v", err)
	}
	if _, err := l.DB().ExecContext(ctx, `DROP TABLE decision`); err != nil {
		t.Fatalf("dropping decision: %v", err)
	}
	if _, err := Rejudge(ctx, l, DefaultTrimmed); err == nil {
		t.Fatal("Rejudge should fail when the decision table cannot be read")
	}
}

// Each scene was only ever measured against its own canonical. Two scenes
// that each match a different runtime are the strongest evidence there is
// that they are different scenes — and they came out `certain`, "matches
// canonical duration", with one of them headed for quarantine.
func TestRejudgeDoesNotCallScenesWithDifferentCanonicalsDuplicates(t *testing.T) {
	ctx := context.Background()
	cases := []struct {
		name           string
		actualA        float64
		actualB        float64
		canonA, canonB float64
		sourceB        string
	}{
		{"each matches its own runtime", 600, 1200, 600, 1200, "stash-box"},
		{"one matches, the other is short of an unrelated runtime", 600, 300, 600, 1200, "fss"},
		{"both short of different runtimes", 500, 900, 600, 1200, "stash-box"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			l := newTestLedger(t)
			seedGroup(t, l, "sig-1", Conflicted,
				fixtureScene("1", tc.actualA, 1_000_000, "h1"),
				fixtureScene("2", tc.actualB, 900_000, "h2"))
			putCanonical(t, l, "1", "stash-box", "https://sb", tc.canonA)
			putCanonical(t, l, "2", tc.sourceB, "https://other", tc.canonB)

			sum, err := Rejudge(ctx, l, DefaultTrimmed)
			if err != nil {
				t.Fatalf("Rejudge: %v", err)
			}
			if sum.ToCertain != 0 || sum.ToPartial != 0 || sum.ToMistag != 1 {
				t.Fatalf("summary = %+v, want the group a mistag, never certain or partial", sum)
			}
			groups, err := l.Groups(ctx, ledger.GroupFilter{})
			if err != nil {
				t.Fatalf("Groups: %v", err)
			}
			g := groups[0]
			if g.Verdict != ledger.VerdictMistag {
				t.Fatalf("Verdict = %q, want mistag", g.Verdict)
			}
			for _, want := range []string{"scene 1", "scene 2", "600s", "1200s"} {
				if !strings.Contains(g.Reason, want) {
					t.Errorf("Reason = %q, want it to name %q", g.Reason, want)
				}
			}
		})
	}
}

// One canonical, told twice — by two sources, or by two entries a second
// apart — is still one canonical: trimmed and partial copies of it are
// judged exactly as before.
func TestRejudgeStillJudgesCopiesOfOneCanonicalToldTwice(t *testing.T) {
	ctx := context.Background()
	cases := []struct {
		name             string
		actualA, actualB float64
		canonA, canonB   float64
		want             string
	}{
		{"partial", 1000, 245, 1000, 1010, ledger.VerdictPartial},
		{"trimmed copies compete on quality", 1000, 975, 1000, 1010, Certain},
		{"longer than canonical is still a mistag of the old kind", 1000, 1400, 1000, 1010, ledger.VerdictMistag},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			l := newTestLedger(t)
			seedGroup(t, l, "sig-1", Conflicted,
				fixtureScene("1", tc.actualA, 1_000_000, "h1"),
				fixtureScene("2", tc.actualB, 900_000, "h2"))
			putCanonical(t, l, "1", "stash-box", "https://sb", tc.canonA)
			putCanonical(t, l, "2", "fss", "catalogue", tc.canonB)

			if _, err := Rejudge(ctx, l, DefaultTrimmed); err != nil {
				t.Fatalf("Rejudge: %v", err)
			}
			groups, err := l.Groups(ctx, ledger.GroupFilter{})
			if err != nil {
				t.Fatalf("Groups: %v", err)
			}
			if groups[0].Verdict != tc.want {
				t.Fatalf("Verdict = %q (%s), want %q", groups[0].Verdict, groups[0].Reason, tc.want)
			}
			if strings.Contains(groups[0].Reason, "different runtimes") {
				t.Errorf("Reason = %q, want the canonicals treated as agreeing", groups[0].Reason)
			}
		})
	}
}

// The line between "one canonical told twice" and "two scenes" is the one
// resolveConflict draws between two stash-box entries: min(2%, 120s).
func TestJudgeGroupCanonicalAgreementBoundary(t *testing.T) {
	cases := []struct {
		name           string
		canonA, canonB float64
		want           string
	}{
		{"exactly 2% apart agrees", 1000, 980, Certain},
		{"just past 2% disagrees", 1000, 979, ledger.VerdictMistag},
		{"the 90s cap binds on a long scene", 7000, 7091, ledger.VerdictMistag},
		{"90s apart on a long scene agrees", 7000, 7090, Certain},
		{"120s apart is past the trimmed line", 7000, 7120, ledger.VerdictMistag},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			g := ledger.Group{SceneIDs: []string{"1", "2"}}
			files := map[string]ledger.PrimaryFile{"1": {Duration: tc.canonA}, "2": {Duration: tc.canonB}}
			canons := map[string][]ledger.Canonical{
				"1": {{SceneID: "1", Source: "stash-box", Duration: tc.canonA}},
				"2": {{SceneID: "2", Source: "stash-box", Duration: tc.canonB}},
			}
			verdict, reason, _ := judgeGroup(g, files, canons, DefaultTrimmed)
			if verdict != tc.want {
				t.Errorf("verdict = %q (%s), want %q", verdict, reason, tc.want)
			}
		})
	}
}

// With three scenes the reason quotes the pair furthest apart.
func TestJudgeGroupNamesTheWorstDisagreeingCanonicals(t *testing.T) {
	g := ledger.Group{SceneIDs: []string{"1", "2", "3"}}
	files := map[string]ledger.PrimaryFile{"1": {Duration: 600}, "2": {Duration: 700}, "3": {Duration: 1800}}
	canons := map[string][]ledger.Canonical{
		"1": {{Source: "stash-box", Duration: 600}},
		"2": {{Source: "fss", Duration: 700}},
		"3": {{Source: "stash-box", Duration: 1800}},
	}
	verdict, reason, judgements := judgeGroup(g, files, canons, DefaultTrimmed)
	if verdict != ledger.VerdictMistag {
		t.Fatalf("verdict = %q, want mistag", verdict)
	}
	if !strings.Contains(reason, "scene 1") || !strings.Contains(reason, "scene 3") || strings.Contains(reason, "scene 2") {
		t.Errorf("reason = %q, want scenes 1 and 3, the pair 1200s apart", reason)
	}
	if len(judgements) != 3 {
		t.Errorf("judgements = %d, want every scene's canonical still recorded as evidence", len(judgements))
	}
}
