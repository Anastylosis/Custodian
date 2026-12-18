package ledger

import (
	"context"
	"reflect"
	"testing"

	stash "github.com/Anastylosis/stash-go"
)

const testBox = "https://sb"

// linkedScene is a scene carrying stashID on testBox, or none when stashID
// is empty.
func linkedScene(id, title, date, stashID string) stash.Scene {
	sc := stash.Scene{ID: id, Title: title, Date: date, UpdatedAt: "2024-01-01 00:00:00"}
	if stashID != "" {
		sc.StashIDs = []stash.StashID{{Endpoint: testBox, ID: stashID}}
	}
	return sc
}

// seedConflictedPair syncs scenes and puts them in one live conflicted
// group, the state `canon` and `rejudge` look at.
func seedConflictedPair(t *testing.T, l *Ledger, scenes ...stash.Scene) int64 {
	t.Helper()
	ctx := context.Background()
	runID, err := l.BeginRun(ctx, "full", "")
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
	if err := l.ReplaceGroups(ctx, runID, []Group{
		{Signature: "sig", SceneIDs: ids, Verdict: VerdictConflicted, Reason: "durations disagree"},
	}); err != nil {
		t.Fatalf("ReplaceGroups: %v", err)
	}
	return runID
}

func resync(t *testing.T, l *Ledger, scenes ...stash.Scene) {
	t.Helper()
	ctx := context.Background()
	runID, err := l.BeginRun(ctx, "incremental", "")
	if err != nil {
		t.Fatalf("BeginRun: %v", err)
	}
	if err := l.UpsertScenes(ctx, runID, scenes); err != nil {
		t.Fatalf("UpsertScenes (resync): %v", err)
	}
}

func boxRow(sceneID, stashID string, duration float64) Canonical {
	return Canonical{
		SceneID: sceneID, Source: "stash-box", Origin: testBox, Duration: duration,
		MatchedBy: "stash_id", LookupKey: stashID, FetchedRun: 1,
	}
}

func fssRow(sceneID, title, date string, duration float64) Canonical {
	return Canonical{
		SceneID: sceneID, Source: "fss", Origin: "/data/fss.db", Duration: duration,
		MatchedBy: "title", LookupKey: TitleDateKey(title, date), FetchedRun: 1,
	}
}

// The mistag workflow tells the operator to correct the stash_id in Stash.
// That is exactly what makes the stored runtime someone else's: the row was
// fetched for the OLD id. It must stop being evidence the moment the scene's
// id on that endpoint is not the one it was fetched for, and the scene must
// be asked about again by a plain `canon`.
func TestCanonicalsDropsARowTheSceneNoLongerMatches(t *testing.T) {
	tests := []struct {
		name   string
		row    Canonical
		before stash.Scene
		after  stash.Scene
	}{
		{
			name:   "stash_id corrected",
			row:    boxRow("1", "uuid-old", 1500),
			before: linkedScene("1", "Some Title", "2024-01-01", "uuid-old"),
			after:  linkedScene("1", "Some Title", "2024-01-01", "uuid-new"),
		},
		{
			name:   "stash_id removed",
			row:    boxRow("1", "uuid-old", 1500),
			before: linkedScene("1", "Some Title", "2024-01-01", "uuid-old"),
			after:  linkedScene("1", "Some Title", "2024-01-01", ""),
		},
		{
			name:   "fss match retitled",
			row:    fssRow("1", "Some Title", "2024-01-01", 1500),
			before: linkedScene("1", "Some Title", "2024-01-01", ""),
			after:  linkedScene("1", "Another Title", "2024-01-01", ""),
		},
		{
			name:   "fss match redated",
			row:    fssRow("1", "Some Title", "2024-01-01", 1500),
			before: linkedScene("1", "Some Title", "2024-01-01", ""),
			after:  linkedScene("1", "Some Title", "2023-06-30", ""),
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			l := newTestLedger(t)
			other := linkedScene("2", "Other", "2024-01-01", "uuid-2")
			seedConflictedPair(t, l, tc.before, other)
			for _, c := range []Canonical{tc.row, boxRow("2", "uuid-2", 1500)} {
				if err := l.PutCanonical(ctx, c); err != nil {
					t.Fatalf("PutCanonical: %v", err)
				}
			}

			got, err := l.Canonicals(ctx, []string{"1", "2"})
			if err != nil {
				t.Fatalf("Canonicals: %v", err)
			}
			if len(got["1"]) != 1 || !reflect.DeepEqual(got["1"][0], tc.row) {
				t.Fatalf("before the change Canonicals[1] = %+v, want [%+v]", got["1"], tc.row)
			}
			if need, _ := l.ScenesNeedingCanonical(ctx, VerdictConflicted); len(need) != 0 {
				t.Fatalf("before the change ScenesNeedingCanonical = %v, want none", need)
			}

			resync(t, l, tc.after)

			got, err = l.Canonicals(ctx, []string{"1", "2"})
			if err != nil {
				t.Fatalf("Canonicals: %v", err)
			}
			if len(got["1"]) != 0 {
				t.Errorf("after the change Canonicals[1] = %+v, want none: the row was fetched for what the scene used to be", got["1"])
			}
			if len(got["2"]) != 1 {
				t.Errorf("Canonicals[2] = %+v, want the untouched scene's row", got["2"])
			}
			need, err := l.ScenesNeedingCanonical(ctx, VerdictConflicted)
			if err != nil {
				t.Fatalf("ScenesNeedingCanonical: %v", err)
			}
			if !reflect.DeepEqual(need, []string{"1"}) {
				t.Errorf("after the change ScenesNeedingCanonical = %v, want [1]", need)
			}
		})
	}
}

// A row that cannot be tied to anything — written before lookup_key
// existed, or under a source nobody can verify — is unknown, not trusted.
func TestCanonicalsTreatsAnUnverifiableRowAsUnknown(t *testing.T) {
	tests := []struct {
		name, source, origin, key string
	}{
		{"legacy stash-box row", "stash-box", testBox, ""},
		{"legacy fss row", "fss", "/data/fss.db", ""},
		{"key for another endpoint", "stash-box", "https://other-box", "uuid-1"},
		{"unknown source", "somewhere", "x", "uuid-1"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			l := newTestLedger(t)
			seedConflictedPair(t, l,
				linkedScene("1", "Some Title", "2024-01-01", "uuid-1"),
				linkedScene("2", "Other", "2024-01-01", "uuid-2"))
			if err := l.PutCanonical(ctx, boxRow("2", "uuid-2", 1500)); err != nil {
				t.Fatalf("PutCanonical: %v", err)
			}
			// Straight into the table: PutCanonical refuses a keyless row.
			if _, err := l.DB().ExecContext(ctx,
				`INSERT INTO canonical(scene_id, source, origin, duration, lookup_key, fetched_run)
				 VALUES('1', ?, ?, 1500, ?, 1)`, tc.source, tc.origin, tc.key); err != nil {
				t.Fatalf("seeding the row: %v", err)
			}

			got, err := l.Canonicals(ctx, []string{"1"})
			if err != nil {
				t.Fatalf("Canonicals: %v", err)
			}
			if len(got["1"]) != 0 {
				t.Errorf("Canonicals[1] = %+v, want none", got["1"])
			}
			need, err := l.ScenesNeedingCanonical(ctx, VerdictConflicted)
			if err != nil {
				t.Fatalf("ScenesNeedingCanonical: %v", err)
			}
			if !reflect.DeepEqual(need, []string{"1"}) {
				t.Errorf("ScenesNeedingCanonical = %v, want [1]", need)
			}
		})
	}
}

// One good row does not excuse a stale one: the operator who corrected the
// stash_id expects the stash-box to be asked again even though an FSS match
// still stands.
func TestScenesNeedingCanonicalIncludesASceneWithOneStaleRow(t *testing.T) {
	ctx := context.Background()
	l := newTestLedger(t)
	seedConflictedPair(t, l,
		linkedScene("1", "Some Title", "2024-01-01", "uuid-new"),
		linkedScene("2", "Other", "2024-01-01", "uuid-2"))
	for _, c := range []Canonical{
		boxRow("1", "uuid-old", 1500),
		fssRow("1", "Some Title", "2024-01-01", 1500),
		boxRow("2", "uuid-2", 1500),
	} {
		if err := l.PutCanonical(ctx, c); err != nil {
			t.Fatalf("PutCanonical: %v", err)
		}
	}

	got, err := l.Canonicals(ctx, []string{"1"})
	if err != nil {
		t.Fatalf("Canonicals: %v", err)
	}
	if len(got["1"]) != 1 || got["1"][0].Source != "fss" {
		t.Errorf("Canonicals[1] = %+v, want the fss row alone", got["1"])
	}
	need, err := l.ScenesNeedingCanonical(ctx, VerdictConflicted)
	if err != nil {
		t.Fatalf("ScenesNeedingCanonical: %v", err)
	}
	if !reflect.DeepEqual(need, []string{"1"}) {
		t.Errorf("ScenesNeedingCanonical = %v, want [1]", need)
	}
}

func TestPutCanonicalRefusesARowWithNoLookupKey(t *testing.T) {
	l := newTestLedger(t)
	err := l.PutCanonical(context.Background(), Canonical{SceneID: "1", Source: "stash-box", Origin: testBox, Duration: 100, FetchedRun: 1})
	if err == nil {
		t.Fatal("PutCanonical should refuse a row that can never be read back")
	}
}

func TestTitleDateKeyKeepsOnlyTheDatePortion(t *testing.T) {
	if got, want := TitleDateKey("Some Title", "2024-01-01T10:00:00Z"), TitleDateKey("Some Title", "2024-01-01"); got != want {
		t.Errorf("TitleDateKey with a timestamp = %q, want %q", got, want)
	}
	if TitleDateKey("Some Title", "") == TitleDateKey("Some Title", "2024-01-01") {
		t.Error("an undated scene and a dated one share a key")
	}
}

func TestDeleteCanonicalsRemovesOnlyTheNamedSourceOriginAndScenes(t *testing.T) {
	ctx := context.Background()
	l := newTestLedger(t)
	seedConflictedPair(t, l,
		linkedScene("1", "Some Title", "2024-01-01", "uuid-1"),
		linkedScene("2", "Other", "2024-01-01", "uuid-2"))
	for _, c := range []Canonical{
		boxRow("1", "uuid-1", 1500),
		fssRow("1", "Some Title", "2024-01-01", 1500),
		boxRow("2", "uuid-2", 1500),
	} {
		if err := l.PutCanonical(ctx, c); err != nil {
			t.Fatalf("PutCanonical: %v", err)
		}
	}

	if n, err := l.DeleteCanonicals(ctx, "stash-box", testBox, nil); err != nil || n != 0 {
		t.Fatalf("DeleteCanonicals(no scenes) = %d, %v, want 0, nil", n, err)
	}
	n, err := l.DeleteCanonicals(ctx, "stash-box", testBox, []string{"1", "404"})
	if err != nil {
		t.Fatalf("DeleteCanonicals: %v", err)
	}
	if n != 1 {
		t.Errorf("DeleteCanonicals removed %d rows, want 1", n)
	}

	got, err := l.Canonicals(ctx, []string{"1", "2"})
	if err != nil {
		t.Fatalf("Canonicals: %v", err)
	}
	if len(got["1"]) != 1 || got["1"][0].Source != "fss" || len(got["2"]) != 1 {
		t.Errorf("Canonicals = %+v, want scene 1's fss row and scene 2's row left", got)
	}

	if err := l.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if _, err := l.DeleteCanonicals(ctx, "stash-box", testBox, []string{"1"}); err == nil {
		t.Error("DeleteCanonicals on a closed ledger should fail")
	}
}
