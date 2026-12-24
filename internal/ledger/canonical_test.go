package ledger

import (
	"context"
	"reflect"
	"sort"
	"strings"
	"testing"
)

// syncTwoScenes stores twoScenes(): scene 1 ("First", 2024-01-01) carries
// uuid-1 on https://sb, which is what its canonical rows below are keyed to.
func syncTwoScenes(t *testing.T, l *Ledger) {
	t.Helper()
	ctx := context.Background()
	runID, err := l.BeginRun(ctx, "full", "")
	if err != nil {
		t.Fatalf("BeginRun: %v", err)
	}
	if err := l.UpsertScenes(ctx, runID, twoScenes()); err != nil {
		t.Fatalf("UpsertScenes: %v", err)
	}
}

func TestPutCanonicalRoundTrip(t *testing.T) {
	ctx := context.Background()
	l := newTestLedger(t)
	syncTwoScenes(t, l)

	c := Canonical{SceneID: "1", Source: "stash-box", Origin: "https://sb", Duration: 1137, Title: "Real Title", MatchedBy: "stash_id", LookupKey: "uuid-1", FetchedRun: 3}
	if err := l.PutCanonical(ctx, c); err != nil {
		t.Fatalf("PutCanonical: %v", err)
	}

	got, err := l.Canonicals(ctx, []string{"1"})
	if err != nil {
		t.Fatalf("Canonicals: %v", err)
	}
	if len(got["1"]) != 1 || !reflect.DeepEqual(got["1"][0], c) {
		t.Fatalf("Canonicals[1] = %+v, want [%+v]", got["1"], c)
	}
}

func TestPutCanonicalUpsertsOnConflict(t *testing.T) {
	ctx := context.Background()
	l := newTestLedger(t)
	syncTwoScenes(t, l)
	key := TitleDateKey("First", "2024-01-01")

	// The first row is keyed to something the scene is not, so the second
	// also shows that an upsert replaces the key.
	if err := l.PutCanonical(ctx, Canonical{SceneID: "1", Source: "fss", Origin: "/data/fss.db", Duration: 500, LookupKey: TitleDateKey("Earlier Title", ""), FetchedRun: 1}); err != nil {
		t.Fatalf("PutCanonical: %v", err)
	}
	if err := l.PutCanonical(ctx, Canonical{SceneID: "1", Source: "fss", Origin: "/data/fss.db", Duration: 501, Title: "Updated", LookupKey: key, FetchedRun: 2}); err != nil {
		t.Fatalf("PutCanonical (update): %v", err)
	}

	got, err := l.Canonicals(ctx, []string{"1"})
	if err != nil {
		t.Fatalf("Canonicals: %v", err)
	}
	if len(got["1"]) != 1 {
		t.Fatalf("Canonicals[1] = %+v, want exactly 1 row (same source+origin upserts)", got["1"])
	}
	if got["1"][0].Duration != 501 || got["1"][0].Title != "Updated" {
		t.Errorf("row = %+v, want the updated values", got["1"][0])
	}
}

func TestCanonicalsKeepsSourcesSeparate(t *testing.T) {
	ctx := context.Background()
	l := newTestLedger(t)
	syncTwoScenes(t, l)

	if err := l.PutCanonical(ctx, Canonical{SceneID: "1", Source: "stash-box", Origin: "https://sb", Duration: 1137, LookupKey: "uuid-1", FetchedRun: 1}); err != nil {
		t.Fatalf("PutCanonical: %v", err)
	}
	if err := l.PutCanonical(ctx, Canonical{SceneID: "1", Source: "fss", Origin: "/data/fss.db", Duration: 600, LookupKey: TitleDateKey("First", "2024-01-01"), FetchedRun: 1}); err != nil {
		t.Fatalf("PutCanonical: %v", err)
	}

	got, err := l.Canonicals(ctx, []string{"1"})
	if err != nil {
		t.Fatalf("Canonicals: %v", err)
	}
	if len(got["1"]) != 2 {
		t.Fatalf("Canonicals[1] = %+v, want 2 rows (one per source)", got["1"])
	}
}

func TestCanonicalsEmptyInputReturnsEmptyMap(t *testing.T) {
	l := newTestLedger(t)
	got, err := l.Canonicals(context.Background(), nil)
	if err != nil {
		t.Fatalf("Canonicals: %v", err)
	}
	if len(got) != 0 {
		t.Errorf("Canonicals(nil) = %+v, want empty", got)
	}
}

func TestScenesNeedingCanonicalFiltersAlreadyFetchedAndOtherVerdicts(t *testing.T) {
	ctx := context.Background()
	l := newTestLedger(t)

	runID, err := l.BeginRun(ctx, "full", "")
	if err != nil {
		t.Fatalf("BeginRun: %v", err)
	}
	if err := l.UpsertScenes(ctx, runID, twoScenes()); err != nil {
		t.Fatalf("UpsertScenes: %v", err)
	}
	scanRun, err := l.BeginRun(ctx, "scan", "")
	if err != nil {
		t.Fatalf("BeginRun (scan): %v", err)
	}
	if err := l.ReplaceGroups(ctx, scanRun, []Group{
		{Signature: "sig-conflicted", SceneIDs: []string{"1", "2"}, Verdict: VerdictConflicted, Reason: "x"},
	}); err != nil {
		t.Fatalf("ReplaceGroups: %v", err)
	}

	// Scene 1 already has a canonical row; scene 2 does not.
	if err := l.PutCanonical(ctx, Canonical{SceneID: "1", Source: "stash-box", Origin: "https://sb", Duration: 100, LookupKey: "uuid-1", FetchedRun: scanRun}); err != nil {
		t.Fatalf("PutCanonical: %v", err)
	}

	got, err := l.ScenesNeedingCanonical(ctx, VerdictConflicted)
	if err != nil {
		t.Fatalf("ScenesNeedingCanonical: %v", err)
	}
	if !reflect.DeepEqual(got, []string{"2"}) {
		t.Errorf("ScenesNeedingCanonical(conflicted) = %v, want [2]", got)
	}

	// A verdict with no live groups returns nothing.
	got, err = l.ScenesNeedingCanonical(ctx, VerdictCertain)
	if err != nil {
		t.Fatalf("ScenesNeedingCanonical: %v", err)
	}
	if len(got) != 0 {
		t.Errorf("ScenesNeedingCanonical(certain) = %v, want none", got)
	}
}

func TestScenesNeedingCanonicalIgnoresGoneGroups(t *testing.T) {
	ctx := context.Background()
	l := newTestLedger(t)

	runID, err := l.BeginRun(ctx, "full", "")
	if err != nil {
		t.Fatalf("BeginRun: %v", err)
	}
	if err := l.UpsertScenes(ctx, runID, twoScenes()); err != nil {
		t.Fatalf("UpsertScenes: %v", err)
	}
	scanRun, err := l.BeginRun(ctx, "scan", "")
	if err != nil {
		t.Fatalf("BeginRun (scan): %v", err)
	}
	if err := l.ReplaceGroups(ctx, scanRun, []Group{
		{Signature: "sig-1", SceneIDs: []string{"1", "2"}, Verdict: VerdictConflicted, Reason: "x"},
	}); err != nil {
		t.Fatalf("ReplaceGroups: %v", err)
	}
	// A second scan run that sees nothing tombstones sig-1.
	nextRun, err := l.BeginRun(ctx, "scan", "")
	if err != nil {
		t.Fatalf("BeginRun (scan 2): %v", err)
	}
	if err := l.ReplaceGroups(ctx, nextRun, nil); err != nil {
		t.Fatalf("ReplaceGroups (empty): %v", err)
	}

	got, err := l.ScenesNeedingCanonical(ctx, VerdictConflicted)
	if err != nil {
		t.Fatalf("ScenesNeedingCanonical: %v", err)
	}
	if len(got) != 0 {
		t.Errorf("ScenesNeedingCanonical = %v, want none (the group is gone)", got)
	}
}

func TestSceneRefsPopulatesIdentityAndStashIDs(t *testing.T) {
	ctx := context.Background()
	l := newTestLedger(t)

	runID, err := l.BeginRun(ctx, "full", "")
	if err != nil {
		t.Fatalf("BeginRun: %v", err)
	}
	if err := l.UpsertScenes(ctx, runID, twoScenes()); err != nil {
		t.Fatalf("UpsertScenes: %v", err)
	}

	refs, err := l.SceneRefs(ctx, []string{"1", "2"})
	if err != nil {
		t.Fatalf("SceneRefs: %v", err)
	}
	if len(refs) != 2 {
		t.Fatalf("SceneRefs returned %d refs, want 2", len(refs))
	}
	byID := map[string]SceneRef{}
	for _, r := range refs {
		byID[r.ID] = r
	}

	one := byID["1"]
	if one.Title != "First" || one.Date != "2024-01-01" || one.Studio != "Studio One" {
		t.Errorf("scene 1 ref = %+v", one)
	}
	if strings.Join(one.Performers, ",") != "Alice,Bob" {
		t.Errorf("scene 1 Performers = %v, want Alice,Bob", one.Performers)
	}
	names, err := l.SceneNames(ctx)
	if err != nil {
		t.Fatalf("SceneNames: %v", err)
	}
	if got := names["1"]; len(got) != 3 || got[0] != "Studio One" {
		t.Errorf("SceneNames[1] = %v, want the studio then both performers", got)
	}
	if len(one.StashIDs) != 1 || one.StashIDs[0].Endpoint != "https://sb" || one.StashIDs[0].StashID != "uuid-1" {
		t.Errorf("scene 1 StashIDs = %+v", one.StashIDs)
	}
	// twoScenes' scene 1 has two files; f1 (size 100) is primary (index 0).
	if one.Duration != 0 {
		t.Errorf("scene 1 Duration = %v, want 0 (twoScenes sets no duration)", one.Duration)
	}

	two := byID["2"]
	if len(two.StashIDs) != 0 {
		t.Errorf("scene 2 StashIDs = %+v, want none", two.StashIDs)
	}
}

func TestSceneRefsEmptyInputReturnsNil(t *testing.T) {
	l := newTestLedger(t)
	got, err := l.SceneRefs(context.Background(), nil)
	if err != nil {
		t.Fatalf("SceneRefs: %v", err)
	}
	if got != nil {
		t.Errorf("SceneRefs(nil) = %+v, want nil", got)
	}
}

func TestSceneRefsSkipsUnknownSceneIDs(t *testing.T) {
	ctx := context.Background()
	l := newTestLedger(t)
	runID, err := l.BeginRun(ctx, "full", "")
	if err != nil {
		t.Fatalf("BeginRun: %v", err)
	}
	if err := l.UpsertScenes(ctx, runID, twoScenes()); err != nil {
		t.Fatalf("UpsertScenes: %v", err)
	}

	refs, err := l.SceneRefs(ctx, []string{"1", "does-not-exist"})
	if err != nil {
		t.Fatalf("SceneRefs: %v", err)
	}
	if len(refs) != 1 || refs[0].ID != "1" {
		t.Fatalf("SceneRefs = %+v, want just scene 1", refs)
	}
}

func TestUpdateVerdictReplacesVerdictReasonAndCanonicalEvidenceOnly(t *testing.T) {
	ctx := context.Background()
	l := newTestLedger(t)

	runID, err := l.BeginRun(ctx, "scan", "")
	if err != nil {
		t.Fatalf("BeginRun: %v", err)
	}
	g := Group{
		Signature: "sig-1", SceneIDs: []string{"1", "2"},
		Evidence: []Evidence{
			{Generator: "stash_id", Kind: "shared_stash_id", Detail: "https://sb uuid-1"},
		},
		Verdict: VerdictConflicted, Reason: "durations disagree",
	}
	if err := l.ReplaceGroups(ctx, runID, []Group{g}); err != nil {
		t.Fatalf("ReplaceGroups: %v", err)
	}

	newEvidence := []Evidence{
		{Generator: "canonical_duration", Kind: "canonical_duration", Detail: "1: fss: 600s actual vs 601s canonical (match)"},
	}
	if err := l.UpdateVerdict(ctx, "sig-1", VerdictPartial, "scene 1 matches canonical; other(s) shorter", newEvidence); err != nil {
		t.Fatalf("UpdateVerdict: %v", err)
	}

	got, err := l.Groups(ctx, GroupFilter{})
	if err != nil {
		t.Fatalf("Groups: %v", err)
	}
	if len(got) != 1 {
		t.Fatalf("Groups = %d, want 1", len(got))
	}
	gg := got[0]
	if gg.Verdict != VerdictPartial {
		t.Errorf("Verdict = %q, want partial", gg.Verdict)
	}
	if gg.Reason != "scene 1 matches canonical; other(s) shorter" {
		t.Errorf("Reason = %q", gg.Reason)
	}
	// Scene membership is untouched.
	if !reflect.DeepEqual(gg.SceneIDs, []string{"1", "2"}) {
		t.Errorf("SceneIDs = %v, want [1 2] (unchanged)", gg.SceneIDs)
	}
	// The original stash_id evidence survives; the canonical_duration row
	// was added.
	var kinds []string
	for _, e := range gg.Evidence {
		kinds = append(kinds, e.Generator+":"+e.Kind)
	}
	sort.Strings(kinds)
	want := []string{"canonical_duration:canonical_duration", "stash_id:shared_stash_id"}
	if !reflect.DeepEqual(kinds, want) {
		t.Errorf("evidence generators = %v, want %v", kinds, want)
	}
}

func TestUpdateVerdictReplacesCanonicalEvidenceWholesaleOnRepeatedCalls(t *testing.T) {
	ctx := context.Background()
	l := newTestLedger(t)
	runID, err := l.BeginRun(ctx, "scan", "")
	if err != nil {
		t.Fatalf("BeginRun: %v", err)
	}
	if err := l.ReplaceGroups(ctx, runID, []Group{
		{Signature: "sig-1", SceneIDs: []string{"1"}, Verdict: VerdictConflicted, Reason: "x"},
	}); err != nil {
		t.Fatalf("ReplaceGroups: %v", err)
	}

	first := []Evidence{{Generator: "canonical_duration", Kind: "canonical_duration", Detail: "first"}}
	if err := l.UpdateVerdict(ctx, "sig-1", VerdictMistag, "r1", first); err != nil {
		t.Fatalf("UpdateVerdict (1): %v", err)
	}
	second := []Evidence{{Generator: "canonical_duration", Kind: "canonical_duration", Detail: "second"}}
	if err := l.UpdateVerdict(ctx, "sig-1", VerdictMistag, "r2", second); err != nil {
		t.Fatalf("UpdateVerdict (2): %v", err)
	}

	got, err := l.Groups(ctx, GroupFilter{})
	if err != nil {
		t.Fatalf("Groups: %v", err)
	}
	if len(got[0].Evidence) != 1 || got[0].Evidence[0].Detail != "second" {
		t.Fatalf("Evidence = %+v, want just the second call's row", got[0].Evidence)
	}
}

// The conflict rule reads release_date and richness back out of the ledger,
// so they have to survive the round trip like every other column.
func TestPutCanonicalRoundTripsReleaseDateAndRichness(t *testing.T) {
	ctx := context.Background()
	l := newTestLedger(t)
	syncTwoScenes(t, l)
	want := Canonical{
		SceneID: "1", Source: "stash-box", Origin: "https://sb", Duration: 1672,
		Title: "Some Title", MatchedBy: "stash_id",
		ReleaseDate: "2022-09-24", Richness: 9, LookupKey: "uuid-1", FetchedRun: 1,
	}
	if err := l.PutCanonical(ctx, want); err != nil {
		t.Fatalf("PutCanonical: %v", err)
	}

	got, err := l.Canonicals(ctx, []string{"1"})
	if err != nil {
		t.Fatalf("Canonicals: %v", err)
	}
	if len(got["1"]) != 1 {
		t.Fatalf("got %d rows, want 1", len(got["1"]))
	}
	if got["1"][0] != want {
		t.Errorf("canonical = %+v, want %+v", got["1"][0], want)
	}
}

// An older ledger has none of the later columns; opening it must add them
// rather than fail. The row written before the migration keeps its values
// and gets an EMPTY lookup_key — never one guessed from the scene's current
// stash_id, which is the assumption the key exists to check — so it is no
// longer read back, and its scene is listed for `canon` to fetch again.
func TestOpenMigratesCanonicalToItsLaterColumns(t *testing.T) {
	ctx := context.Background()
	l := newTestLedger(t)
	seedConflictedPair(t, l,
		linkedScene("1", "Some Title", "2024-01-01", "uuid-1"),
		linkedScene("2", "Other", "2024-01-01", "uuid-2"))
	if _, err := l.DB().ExecContext(ctx, `DROP TABLE canonical`); err != nil {
		t.Fatalf("dropping canonical: %v", err)
	}
	if _, err := l.DB().ExecContext(ctx, `
		CREATE TABLE canonical (
		  scene_id TEXT NOT NULL, source TEXT NOT NULL, origin TEXT NOT NULL,
		  duration REAL NOT NULL, title TEXT NOT NULL DEFAULT '',
		  matched_by TEXT NOT NULL DEFAULT '', fetched_run INTEGER NOT NULL,
		  PRIMARY KEY(scene_id, source, origin))`); err != nil {
		t.Fatalf("creating the old canonical table: %v", err)
	}
	if _, err := l.DB().ExecContext(ctx,
		`INSERT INTO canonical(scene_id, source, origin, duration, title, matched_by, fetched_run)
		 VALUES('1', 'stash-box', 'https://sb', 1672, 'Old Row', 'stash_id', 1)`); err != nil {
		t.Fatalf("seeding the old row: %v", err)
	}
	if _, err := l.DB().ExecContext(ctx, `DELETE FROM schema_version`); err != nil {
		t.Fatalf("clearing schema_version: %v", err)
	}

	if err := l.applySchema(ctx); err != nil {
		t.Fatalf("applySchema on an old ledger: %v", err)
	}

	var title, releaseDate, lookupKey string
	var richness int
	if err := l.DB().QueryRowContext(ctx,
		`SELECT title, release_date, richness, lookup_key FROM canonical WHERE scene_id = '1'`).
		Scan(&title, &releaseDate, &richness, &lookupKey); err != nil {
		t.Fatalf("reading the migrated row: %v", err)
	}
	if title != "Old Row" || releaseDate != "" || richness != 0 || lookupKey != "" {
		t.Errorf("migrated row = %q, %q, %d, %q, want the old values with empty new columns", title, releaseDate, richness, lookupKey)
	}

	got, err := l.Canonicals(ctx, []string{"1"})
	if err != nil {
		t.Fatalf("Canonicals after migration: %v", err)
	}
	if len(got["1"]) != 0 {
		t.Errorf("Canonicals[1] = %+v, want none: nothing says which stash_id the old row was fetched for", got["1"])
	}
	need, err := l.ScenesNeedingCanonical(ctx, VerdictConflicted)
	if err != nil {
		t.Fatalf("ScenesNeedingCanonical after migration: %v", err)
	}
	if !reflect.DeepEqual(need, []string{"1", "2"}) {
		t.Errorf("ScenesNeedingCanonical = %v, want [1 2]", need)
	}
}

// seedRejectedGroup writes twoScenes() and one live rejected group holding
// them, the state `canon --verdict rejected` looks at.
func seedRejectedGroup(t *testing.T, l *Ledger) int64 {
	t.Helper()
	ctx := context.Background()
	runID, err := l.BeginRun(ctx, "full", "")
	if err != nil {
		t.Fatalf("BeginRun: %v", err)
	}
	if err := l.UpsertScenes(ctx, runID, twoScenes()); err != nil {
		t.Fatalf("UpsertScenes: %v", err)
	}
	scanRun, err := l.BeginRun(ctx, "scan", "")
	if err != nil {
		t.Fatalf("BeginRun (scan): %v", err)
	}
	if err := l.ReplaceGroups(ctx, scanRun, []Group{
		{Signature: "sig-1", SceneIDs: []string{"1", "2"}, Verdict: VerdictRejected, Reason: "x"},
	}); err != nil {
		t.Fatalf("ReplaceGroups: %v", err)
	}
	return scanRun
}

// --refresh has to offer up scenes that already have a canonical, which is
// the one thing ScenesNeedingCanonical deliberately does not do.
func TestScenesInLiveGroupsIncludesScenesThatAlreadyHaveACanonical(t *testing.T) {
	ctx := context.Background()
	l := newTestLedger(t)
	run := seedRejectedGroup(t, l)
	if err := l.PutCanonical(ctx, Canonical{
		SceneID: "1", Source: "stash-box", Origin: "https://sb", Duration: 100, LookupKey: "uuid-1", FetchedRun: run,
	}); err != nil {
		t.Fatalf("PutCanonical: %v", err)
	}

	need, err := l.ScenesNeedingCanonical(ctx, VerdictRejected)
	if err != nil {
		t.Fatalf("ScenesNeedingCanonical: %v", err)
	}
	if len(need) != 1 || need[0] != "2" {
		t.Errorf("ScenesNeedingCanonical = %v, want only the scene without a row", need)
	}

	all, err := l.ScenesInLiveGroups(ctx, VerdictRejected)
	if err != nil {
		t.Fatalf("ScenesInLiveGroups: %v", err)
	}
	if len(all) != 2 || all[0] != "1" || all[1] != "2" {
		t.Errorf("ScenesInLiveGroups = %v, want both scenes", all)
	}
}

// A group the last scan dropped is not something to look up again.
func TestScenesInLiveGroupsIgnoresGoneGroups(t *testing.T) {
	ctx := context.Background()
	l := newTestLedger(t)
	seedRejectedGroup(t, l)
	if _, err := l.DB().ExecContext(ctx,
		`UPDATE candidate_group SET gone_run = 99 WHERE signature = 'sig-1'`); err != nil {
		t.Fatalf("marking the group gone: %v", err)
	}

	all, err := l.ScenesInLiveGroups(ctx, VerdictRejected)
	if err != nil {
		t.Fatalf("ScenesInLiveGroups: %v", err)
	}
	if len(all) != 0 {
		t.Errorf("ScenesInLiveGroups = %v, want nothing from a gone group", all)
	}
}
