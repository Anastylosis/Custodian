package canonical

import (
	"context"
	"fmt"
	"reflect"
	"strings"
	"testing"

	"github.com/Anastylosis/Custodian/internal/ledger"
	stash "github.com/Anastylosis/stash-go"
)

const testBox = "https://sb.test/graphql"

// boxEntry is what the fake stash-box knows about one of its entries.
type boxEntry struct {
	title    string
	duration int
}

// boxClient is a stash-box that answers a scrape for each scene with the
// entry its CURRENT stash_id names, the way the real one does.
func boxClient(t *testing.T, stashIDOf map[string]string, entries map[string]boxEntry) *stash.Client {
	t.Helper()
	_, c := newFakeStashBox(t, func(ids []string) [][]stash.ScrapedScene {
		out := make([][]stash.ScrapedScene, len(ids))
		for i, id := range ids {
			if e, ok := entries[stashIDOf[id]]; ok {
				out[i] = []stash.ScrapedScene{{RemoteSiteID: stashIDOf[id], Title: e.title, Duration: e.duration}}
			}
		}
		return out
	})
	return c
}

func resyncScenes(t *testing.T, l *ledger.Ledger, scenes ...stash.Scene) {
	t.Helper()
	ctx := context.Background()
	runID, err := l.BeginRun(ctx, "incremental", "")
	if err != nil {
		t.Fatalf("BeginRun: %v", err)
	}
	if err := l.UpsertScenes(ctx, runID, scenes); err != nil {
		t.Fatalf("UpsertScenes: %v", err)
	}
}

func boxLink(id string) stash.StashID { return stash.StashID{Endpoint: testBox, ID: id} }

// The audited failure, end to end. A scene is linked to the wrong entry,
// `canon` stores that entry's runtime, the operator corrects the stash_id in
// Stash as the mistag report tells them to, and syncs. The old runtime must
// stop being evidence at once, and a plain `canon` — no --refresh — must
// fetch the right entry's.
func TestFetchLooksASceneUpAgainOnceItsStashIDIsCorrected(t *testing.T) {
	ctx := context.Background()
	l := newTestLedger(t)
	seedConflictedGroup(t, l, "sig-1",
		fixtureScene("1", "Scene One", "2024-01-01", boxLink("sid-wrong")),
		fixtureScene("2", "Scene Two", "2024-01-02", boxLink("sid-2")))

	entries := map[string]boxEntry{
		"sid-wrong": {"A Trailer", 95},
		"sid-right": {"Scene One", 1800},
		"sid-2":     {"Scene Two", 1800},
	}
	links := map[string]string{"1": "sid-wrong", "2": "sid-2"}
	src := StashBoxSource{Client: boxClient(t, links, entries), Endpoint: testBox, Delay: -1}

	if _, err := Fetch(ctx, l, []Source{src}, Options{}); err != nil {
		t.Fatalf("Fetch: %v", err)
	}
	canons, err := l.Canonicals(ctx, []string{"1"})
	if err != nil {
		t.Fatalf("Canonicals: %v", err)
	}
	if len(canons["1"]) != 1 || canons["1"][0].Duration != 95 || canons["1"][0].LookupKey != "sid-wrong" {
		t.Fatalf("canonical for scene 1 = %+v, want the wrong entry's 95s keyed to sid-wrong", canons["1"])
	}

	links["1"] = "sid-right"
	resyncScenes(t, l, fixtureScene("1", "Scene One", "2024-01-01", boxLink("sid-right")))

	canons, err = l.Canonicals(ctx, []string{"1"})
	if err != nil {
		t.Fatalf("Canonicals: %v", err)
	}
	if len(canons["1"]) != 0 {
		t.Fatalf("after the correction Canonicals[1] = %+v, want none until canon runs", canons["1"])
	}

	rep, err := Fetch(ctx, l, []Source{src}, Options{})
	if err != nil {
		t.Fatalf("Fetch after the correction: %v", err)
	}
	if rep.Sources[0].LookedUp != 1 || rep.Sources[0].Matched != 1 {
		t.Errorf("SourceReport = %+v, want scene 1 alone looked up and matched", rep.Sources[0])
	}
	canons, err = l.Canonicals(ctx, []string{"1"})
	if err != nil {
		t.Fatalf("Canonicals: %v", err)
	}
	if len(canons["1"]) != 1 || canons["1"][0].Duration != 1800 || canons["1"][0].LookupKey != "sid-right" {
		t.Errorf("canonical for scene 1 = %+v, want the right entry's 1800s keyed to sid-right", canons["1"])
	}
}

// A lookup that comes back empty is an answer too: the source no longer
// vouches for the row it gave before, so the row goes — under --refresh for
// a row that still looked fine, and under a plain canon for one that had
// already gone stale. Rows of other origins are not this source's to judge.
func TestFetchRemovesARowItsSourceNoLongerGives(t *testing.T) {
	tests := []struct {
		name    string
		refresh bool
		// retitle makes scene 1's stored row stale before the second Fetch.
		retitle     bool
		wantAsked   []string
		wantRemoved int
	}{
		{name: "refresh, row looked fine", refresh: true, wantAsked: []string{"1", "2"}, wantRemoved: 1},
		{name: "plain canon, row had gone stale", retitle: true, wantAsked: []string{"1"}, wantRemoved: 1},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			l := newTestLedger(t)
			seedConflictedGroup(t, l, "sig-1",
				fixtureScene("1", "Scene One", "2024-01-01"),
				fixtureScene("2", "Scene Two", "2024-01-02"))

			src := &fakeSource{name: "fss", canonical: map[string]ledger.Canonical{"1": {Duration: 600}, "2": {Duration: 600}}}
			elsewhere := &fakeSource{name: "fss", origin: "elsewhere", canonical: map[string]ledger.Canonical{"1": {Duration: 600}}}
			if _, err := Fetch(ctx, l, []Source{src, elsewhere}, Options{}); err != nil {
				t.Fatalf("Fetch: %v", err)
			}

			if tc.retitle {
				resyncScenes(t, l, fixtureScene("1", "Scene One Renamed", "2024-01-01"))
			}
			// The catalogue has dropped scene 1 in the meantime.
			delete(src.canonical, "1")
			src.asked = nil

			rep, err := Fetch(ctx, l, []Source{src}, Options{Refresh: tc.refresh})
			if err != nil {
				t.Fatalf("second Fetch: %v", err)
			}
			if len(src.asked) != 1 || !reflect.DeepEqual(src.asked[0], tc.wantAsked) {
				t.Errorf("asked about %v, want %v", src.asked, tc.wantAsked)
			}
			if rep.Sources[0].Removed != tc.wantRemoved {
				t.Errorf("Removed = %d, want %d", rep.Sources[0].Removed, tc.wantRemoved)
			}
			if !strings.Contains(rep.String(), "removed 1") {
				t.Errorf("String() = %q, want it to report the removal", rep.String())
			}

			var origins []string
			rows, err := l.DB().QueryContext(ctx, `SELECT origin FROM canonical WHERE scene_id = '1' ORDER BY origin`)
			if err != nil {
				t.Fatalf("reading scene 1's rows: %v", err)
			}
			defer func() { _ = rows.Close() }()
			for rows.Next() {
				var o string
				if err := rows.Scan(&o); err != nil {
					t.Fatalf("scanning: %v", err)
				}
				origins = append(origins, o)
			}
			if !reflect.DeepEqual(origins, []string{"elsewhere"}) {
				t.Errorf("scene 1's rows are filed under %v, want only [elsewhere]", origins)
			}
		})
	}
}

// A source that errors has said nothing about its scenes: no row may be
// removed on the strength of an answer that never came.
func TestFetchRemovesNothingWhenTheSourceFails(t *testing.T) {
	ctx := context.Background()
	l := newTestLedger(t)
	seedConflictedGroup(t, l, "sig-1", fixtureScene("1", "Scene One", "2024-01-01"))
	if err := l.PutCanonical(ctx, ledger.Canonical{
		SceneID: "1", Source: "fss", Origin: "failing", Duration: 600,
		LookupKey: ledger.TitleDateKey("Scene One", "2024-01-01"), FetchedRun: 1,
	}); err != nil {
		t.Fatalf("PutCanonical: %v", err)
	}

	if _, err := Fetch(ctx, l, []Source{failingSource{}}, Options{Refresh: true}); err == nil {
		t.Fatal("Fetch should propagate the source's error")
	}
	canons, err := l.Canonicals(ctx, []string{"1"})
	if err != nil {
		t.Fatalf("Canonicals: %v", err)
	}
	if len(canons["1"]) != 1 {
		t.Errorf("Canonicals[1] = %+v, want the row untouched", canons["1"])
	}
}

func TestSourcesStampTheLookupKeyTheLedgerVerifies(t *testing.T) {
	src := StashBoxSource{Client: boxClient(t, map[string]string{"1": "sid-1"}, map[string]boxEntry{"sid-1": {"Scene One", 600}}), Endpoint: testBox, Delay: -1}
	got, err := src.Lookup(context.Background(), []ledger.SceneRef{
		{ID: "1", StashIDs: []ledger.StashIDRef{{Endpoint: "https://other.test/graphql", StashID: "sid-other"}, {Endpoint: testBox, StashID: "sid-1"}}},
	})
	if err != nil {
		t.Fatalf("Lookup: %v", err)
	}
	if len(got) != 1 || got[0].LookupKey != "sid-1" {
		t.Errorf("stash-box canonical = %+v, want LookupKey sid-1 (this endpoint's id, not the other's)", got)
	}
	if source, origin := src.Identity(); source != got[0].Source || origin != got[0].Origin {
		t.Errorf("Identity = %s, %s, but the row is filed under %s, %s", source, origin, got[0].Source, got[0].Origin)
	}
}

// The FSS half of the same contract, through the ledger: a row an FSS
// catalogue gave for a title is read back for that title and no other.
func TestFSSRowsAreKeyedToTheScenesTitleAndDate(t *testing.T) {
	ctx := context.Background()
	db := newFSSDB(t, fssRow{Title: "A Unique Scene Title", Date: "2024-03-01T00:00:00Z", Duration: 612, HasDuration: true})
	src := &FSSSource{DBPath: db}

	l := newTestLedger(t)
	seedConflictedGroup(t, l, "sig-1", fixtureScene("1", "A Unique Scene Title", "2024-03-01"))
	if _, err := Fetch(ctx, l, []Source{src}, Options{}); err != nil {
		t.Fatalf("Fetch: %v", err)
	}

	canons, err := l.Canonicals(ctx, []string{"1"})
	if err != nil {
		t.Fatalf("Canonicals: %v", err)
	}
	if len(canons["1"]) != 1 || canons["1"][0].LookupKey != ledger.TitleDateKey("A Unique Scene Title", "2024-03-01") {
		t.Fatalf("Canonicals[1] = %+v, want one row keyed to the scene's title and date", canons["1"])
	}
	if source, origin := src.Identity(); source != canons["1"][0].Source || origin != canons["1"][0].Origin {
		t.Errorf("Identity = %s, %s, but the row is filed under %s, %s", source, origin, canons["1"][0].Source, canons["1"][0].Origin)
	}

	resyncScenes(t, l, fixtureScene("1", "Something Else Entirely", "2024-03-01"))
	rep, err := Fetch(ctx, l, []Source{src}, Options{})
	if err != nil {
		t.Fatalf("Fetch after the retitle: %v", err)
	}
	if rep.Sources[0].LookedUp != 1 || rep.Sources[0].Matched != 0 || rep.Sources[0].Removed != 1 {
		t.Errorf("SourceReport = %+v, want the retitled scene looked up, unmatched, and its old row removed", rep.Sources[0])
	}
}

func TestFetchAsksAgainForKeylessRowsAndRetiresUnconfiguredOnes(t *testing.T) {
	for _, complete := range []bool{false, true} {
		t.Run(fmt.Sprintf("complete %v", complete), func(t *testing.T) {
			ctx := context.Background()
			l := newTestLedger(t)
			seedConflictedGroup(t, l, "sig-1",
				fixtureScene("1", "Scene One", "2024-01-01"),
				fixtureScene("2", "Scene Two", "2024-01-02"))
			if _, err := l.DB().ExecContext(ctx, `UPDATE candidate_group SET verdict = 'partial'`); err != nil {
				t.Fatalf("marking the group partial: %v", err)
			}
			for _, id := range []string{"1", "2"} {
				if _, err := l.DB().ExecContext(ctx,
					`INSERT INTO canonical(scene_id, source, origin, duration, title, matched_by, lookup_key, fetched_run)
					 VALUES(?, 'fss', 'DIR', 600, '', 'title', '', 0)`, id); err != nil {
					t.Fatalf("seeding a keyless row: %v", err)
				}
			}

			src := &fakeSource{name: "fss", origin: "DB;DIR", canonical: map[string]ledger.Canonical{"1": {Duration: 600}, "2": {Duration: 600}}}
			for run := 1; run <= 2; run++ {
				src.asked = nil
				rep, err := Fetch(ctx, l, []Source{src}, Options{
					Verdicts: []string{ledger.VerdictConflicted, ledger.VerdictRejected},
					Complete: complete,
				})
				if err != nil {
					t.Fatalf("Fetch %d: %v", run, err)
				}
				wantAsked := run == 1 || !complete
				if got := len(src.asked) == 1; got != wantAsked {
					t.Errorf("run %d: asked = %v, want asked %v", run, src.asked, wantAsked)
				}
				if run == 1 && complete && rep.Retired != 2 {
					t.Errorf("run 1: Retired = %d, want 2", rep.Retired)
				}
			}

			var stale int
			if err := l.DB().QueryRowContext(ctx, `SELECT COUNT(*) FROM canonical WHERE origin = 'DIR'`).Scan(&stale); err != nil {
				t.Fatalf("counting stale rows: %v", err)
			}
			if want := map[bool]int{false: 2, true: 0}[complete]; stale != want {
				t.Errorf("rows under the old origin = %d, want %d", stale, want)
			}
		})
	}
}

// A complete run with no stash-box among its sources leaves stash-box rows
// alone: nobody asked a stash-box, so they still mark their scenes awaiting.
func TestFetchRetiresOnlyRowsOfTheKindsItAsked(t *testing.T) {
	ctx := context.Background()
	l := newTestLedger(t)
	seedConflictedGroup(t, l, "sig-1", fixtureScene("1", "Scene One", "2024-01-01"), fixtureScene("2", "Scene Two", "2024-01-02"))
	if _, err := l.DB().ExecContext(ctx,
		`INSERT INTO canonical(scene_id, source, origin, duration, title, matched_by, lookup_key, fetched_run)
		 VALUES('1', 'stash-box', 'https://sb', 600, '', 'stash_id', '', 0)`); err != nil {
		t.Fatal(err)
	}
	src := &fakeSource{name: "fss", canonical: map[string]ledger.Canonical{}}
	rep, err := Fetch(ctx, l, []Source{src}, Options{Complete: true})
	if err != nil {
		t.Fatalf("Fetch: %v", err)
	}
	var n int
	_ = l.DB().QueryRowContext(ctx, `SELECT COUNT(*) FROM canonical WHERE source = 'stash-box'`).Scan(&n)
	if n != 1 || rep.Retired != 0 {
		t.Errorf("stash-box rows left = %d, retired %d; want the row kept", n, rep.Retired)
	}
}
