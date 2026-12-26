package mirror

import (
	"context"
	"fmt"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Anastylosis/Custodian/internal/ledger"
	stash "github.com/Anastylosis/stash-go"
)

// datedScene is one findScenes record with an explicit updated_at.
func datedScene(id, updatedAt string) string {
	return fmt.Sprintf(`{"id":%q,"title":"scene %s","updated_at":%q,"files":[]}`, id, id, updatedAt)
}

func pageOf(count int, scenes ...string) string {
	return fmt.Sprintf(`{"data":{"findScenes":{"count":%d,"scenes":[%s]}}}`, count, strings.Join(scenes, ","))
}

// updatedAfter is the updated_at filter value a findScenes call carried, or
// "" when it carried none.
func updatedAfter(t *testing.T, req gqlRequest) string {
	t.Helper()
	sceneFilter, ok := req.Variables["scene_filter"].(map[string]any)
	if !ok {
		return ""
	}
	updatedAt, ok := sceneFilter["updated_at"].(map[string]any)
	if !ok {
		return ""
	}
	if updatedAt["modifier"] != "GREATER_THAN" {
		t.Errorf("updated_at.modifier = %v, want GREATER_THAN", updatedAt["modifier"])
	}
	value, _ := updatedAt["value"].(string)
	return value
}

// seedCompleteSync records a finished, successful sync run that established
// mark and took took seconds by the workstation's clock.
func seedCompleteSync(t *testing.T, l *ledger.Ledger, mark string, took int) int64 {
	t.Helper()
	ctx := context.Background()
	runID, err := l.BeginRun(ctx, "full", "")
	if err != nil {
		t.Fatalf("BeginRun (seed): %v", err)
	}
	if err := l.FinishRun(ctx, runID, ledger.RunSummary{Complete: true, HighWater: mark}); err != nil {
		t.Fatalf("FinishRun (seed): %v", err)
	}
	// Pinned, so the margin under test does not depend on whether the two
	// calls above straddled a second.
	if _, err := l.DB().ExecContext(ctx,
		`UPDATE run SET started_at = '2024-07-01T00:00:00Z', finished_at = ? WHERE id = ?`,
		fmt.Sprintf("2024-07-01T00:00:%02dZ", took), runID); err != nil {
		t.Fatalf("pinning the seeded run's clock: %v", err)
	}
	return runID
}

// The audited failure: pages come sorted by path and commit one by one, so a
// sync that dies on page 2 has already stored page 1's scene — here the
// newest in the library. A mark read off the scene rows would make the next
// plain sync incremental from it and never ask for the unreached scene.
func TestSyncAfterAFailedFirstSyncIsFullAgain(t *testing.T) {
	f := &fakeStash{
		pages: []string{
			pageOf(2, datedScene("1", "2024-09-01T00:00:00Z")), // fills the page, so page 2 is fetched
			"", // call 2 fails
			pageOf(2, datedScene("1", "2024-09-01T00:00:00Z"), datedScene("2", "2024-03-01T00:00:00Z")),
		},
		failOnCall: 2,
	}
	srv := httptest.NewServer(f)
	defer srv.Close()

	l := newTestLedger(t)
	ctx := context.Background()
	client := stash.NewClient(srv.URL)

	if _, err := Sync(ctx, client, l, Options{PerPage: 1}); err == nil {
		t.Fatal("the first sync should fail on page 2")
	}

	report, err := Sync(ctx, client, l, Options{PerPage: 100})
	if err != nil {
		t.Fatalf("second Sync: %v", err)
	}
	if report.Kind != "full" {
		t.Errorf("Kind = %q, want full: no sync has completed yet", report.Kind)
	}
	if got := updatedAfter(t, f.calls[2]); got != "" {
		t.Errorf("updated_at filter = %q, want none: scene 2 is older than the scene the failed run stored", got)
	}
	if report.PreviousFailed == "" {
		t.Error("PreviousFailed is empty, want the failed run described")
	}

	var n int
	if err := l.DB().QueryRow(`SELECT COUNT(*) FROM scene WHERE id = '2'`).Scan(&n); err != nil || n != 1 {
		t.Errorf("scene 2 rows = %d (%v), want 1: the unreached scene must arrive", n, err)
	}
}

// A failed incremental sync stores newer scenes too; the next one must still
// start from the last sync that completed.
func TestSyncFailedRunDoesNotAdvanceTheMark(t *testing.T) {
	f := &fakeStash{
		pages: []string{
			pageOf(2, datedScene("1", "2024-09-01T00:00:00Z")),
			"",
			pageOf(0),
		},
		failOnCall: 2,
	}
	srv := httptest.NewServer(f)
	defer srv.Close()

	l := newTestLedger(t)
	ctx := context.Background()
	good := seedCompleteSync(t, l, "2024-06-15T10:00:00Z", 0)
	client := stash.NewClient(srv.URL)

	if _, err := Sync(ctx, client, l, Options{PerPage: 1}); err == nil {
		t.Fatal("the incremental sync should fail on page 2")
	}

	report, err := Sync(ctx, client, l, Options{PerPage: 100})
	if err != nil {
		t.Fatalf("Sync after the failure: %v", err)
	}
	if report.Kind != "incremental" {
		t.Fatalf("Kind = %q, want incremental", report.Kind)
	}
	// 10:00:00 less the seeded run's 0s (+1s, its clock is whole seconds)
	// and the one-minute overlap.
	if want := "2024-06-15T09:58:59Z"; report.Since != want || updatedAfter(t, f.calls[2]) != want {
		t.Errorf("Since = %q, filter = %q, want %q from run %d's mark", report.Since, updatedAfter(t, f.calls[2]), want, good)
	}
	if !strings.Contains(report.PreviousFailed, "boom") {
		t.Errorf("PreviousFailed = %q, want the failed run's error", report.PreviousFailed)
	}

	// Having seen nothing newer, this complete run carries the mark forward.
	last, err := l.LastCompleteSync(ctx)
	if err != nil {
		t.Fatalf("LastCompleteSync: %v", err)
	}
	if last == nil || last.ID == good || last.HighWater != "2024-06-15T10:00:00Z" {
		t.Errorf("LastCompleteSync = %+v, want this run carrying 2024-06-15T10:00:00Z", last)
	}
}

// The mark a complete run records is the newest updated_at it observed,
// compared as instants — "…T23:00:00-05:00" is later than "…T01:00:00Z" the
// next day only to a string comparison — and stored as Stash wrote it.
func TestSyncRecordsTheNewestObservedUpdatedAt(t *testing.T) {
	f := &fakeStash{pages: []string{pageOf(3,
		datedScene("1", "2024-05-01T23:00:00-05:00"), // 2024-05-02T04:00:00Z, the newest
		datedScene("2", "2024-05-02T01:00:00Z"),
		datedScene("3", "not a time"),
	)}}
	srv := httptest.NewServer(f)
	defer srv.Close()

	l := newTestLedger(t)
	ctx := context.Background()
	report, err := Sync(ctx, stash.NewClient(srv.URL), l, Options{Full: true, PerPage: 100})
	if err != nil {
		t.Fatalf("Sync: %v", err)
	}
	if report.FullReason != "" || report.PreviousFailed != "" {
		t.Errorf("FullReason, PreviousFailed = %q, %q, want both empty for a requested first sync", report.FullReason, report.PreviousFailed)
	}

	last, err := l.LastCompleteSync(ctx)
	if err != nil {
		t.Fatalf("LastCompleteSync: %v", err)
	}
	if last == nil || last.HighWater != "2024-05-01T23:00:00-05:00" {
		t.Errorf("LastCompleteSync = %+v, want the mark 2024-05-01T23:00:00-05:00", last)
	}
}

// Scenes written outside a sync — doctor re-reads the ones it generated
// phashes for — land with a fresh updated_at. They are not a sync of the
// library and must not move the mark.
func TestSyncIgnoresSceneRowsWrittenOutsideASync(t *testing.T) {
	f := &fakeStash{pages: []string{pageOf(0)}}
	srv := httptest.NewServer(f)
	defer srv.Close()

	l := newTestLedger(t)
	ctx := context.Background()
	seedCompleteSync(t, l, "2024-06-15T10:00:00Z", 0)

	other, err := l.BeginRun(ctx, "generate", "")
	if err != nil {
		t.Fatalf("BeginRun (generate): %v", err)
	}
	if err := l.UpsertScenes(ctx, other, []stash.Scene{{ID: "7", UpdatedAt: "2024-12-01T00:00:00Z"}}); err != nil {
		t.Fatalf("UpsertScenes: %v", err)
	}
	if err := l.FinishRun(ctx, other, ledger.RunSummary{ScenesSeen: 1}); err != nil {
		t.Fatalf("FinishRun (generate): %v", err)
	}

	report, err := Sync(ctx, stash.NewClient(srv.URL), l, Options{PerPage: 100})
	if err != nil {
		t.Fatalf("Sync: %v", err)
	}
	if want := "2024-06-15T09:58:59Z"; report.Since != want {
		t.Errorf("Since = %q, want %q", report.Since, want)
	}
	if report.PreviousFailed != "" {
		t.Errorf("PreviousFailed = %q, want empty: the generate run is not a sync", report.PreviousFailed)
	}
}

// Whenever the mark cannot be trusted, a plain sync is full and says why.
func TestSyncFallsBackToFullAndSaysWhy(t *testing.T) {
	tests := []struct {
		name       string
		seed       func(t *testing.T, l *ledger.Ledger)
		wantReason string
		wantFailed string
	}{
		{
			name:       "nothing has run",
			seed:       func(*testing.T, *ledger.Ledger) {},
			wantReason: "no sync has completed yet",
		},
		{
			name:       "the last complete sync saw an empty library",
			seed:       func(t *testing.T, l *ledger.Ledger) { seedCompleteSync(t, l, "", 0) },
			wantReason: "recorded no high-water mark",
		},
		{
			name:       "the mark is not a time",
			seed:       func(t *testing.T, l *ledger.Ledger) { seedCompleteSync(t, l, "yesterday", 0) },
			wantReason: "cannot be read",
		},
		{
			name: "the run's own times are not times",
			seed: func(t *testing.T, l *ledger.Ledger) {
				id := seedCompleteSync(t, l, "2024-06-15T10:00:00Z", 0)
				if _, err := l.DB().Exec(`UPDATE run SET started_at = 'garbage' WHERE id = ?`, id); err != nil {
					t.Fatalf("corrupting started_at: %v", err)
				}
			},
			wantReason: "cannot be read",
		},
		{
			name: "the run finished before it started",
			seed: func(t *testing.T, l *ledger.Ledger) {
				id := seedCompleteSync(t, l, "2024-06-15T10:00:00Z", 0)
				if _, err := l.DB().Exec(`UPDATE run SET finished_at = '2024-06-30T00:00:00Z' WHERE id = ?`, id); err != nil {
					t.Fatalf("rewinding finished_at: %v", err)
				}
			},
			wantReason: "cannot be read",
		},
		{
			name: "the only sync was interrupted",
			seed: func(t *testing.T, l *ledger.Ledger) {
				if _, err := l.BeginRun(context.Background(), "full", ""); err != nil {
					t.Fatalf("BeginRun: %v", err)
				}
			},
			wantReason: "no sync has completed yet",
			wantFailed: "was interrupted",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			f := &fakeStash{pages: []string{pageOf(0)}}
			srv := httptest.NewServer(f)
			defer srv.Close()

			l := newTestLedger(t)
			tc.seed(t, l)

			report, err := Sync(context.Background(), stash.NewClient(srv.URL), l, Options{PerPage: 100})
			if err != nil {
				t.Fatalf("Sync: %v", err)
			}
			if report.Kind != "full" || updatedAfter(t, f.calls[0]) != "" {
				t.Errorf("Kind = %q, filter = %q, want an unfiltered full sync", report.Kind, updatedAfter(t, f.calls[0]))
			}
			if !strings.Contains(report.FullReason, tc.wantReason) {
				t.Errorf("FullReason = %q, want it to mention %q", report.FullReason, tc.wantReason)
			}
			if !strings.Contains(report.PreviousFailed, tc.wantFailed) || (tc.wantFailed == "") != (report.PreviousFailed == "") {
				t.Errorf("PreviousFailed = %q, want it to mention %q", report.PreviousFailed, tc.wantFailed)
			}
		})
	}
}

// The since filter is the mark pulled back by the run's length and the
// overlap, written in the notation the mark came in.
func TestSinceFor(t *testing.T) {
	tests := []struct {
		name, mark, started, finished, want string
	}{
		{"instant run", "2024-06-15T10:00:00Z", "2024-07-01T00:00:00Z", "2024-07-01T00:00:00Z", "2024-06-15T09:58:59Z"},
		{"five-minute run", "2024-06-15T10:00:00Z", "2024-07-01T00:00:00Z", "2024-07-01T00:05:00Z", "2024-06-15T09:53:59Z"},
		{"offset kept", "2024-06-15T10:00:00+02:00", "2024-07-01T00:00:00Z", "2024-07-01T00:00:00Z", "2024-06-15T09:58:59+02:00"},
		{"fraction floored", "2024-06-15T10:00:00.75Z", "2024-07-01T00:00:00Z", "2024-07-01T00:00:00Z", "2024-06-15T09:58:59Z"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := sinceFor(&ledger.Run{HighWater: tc.mark, StartedAt: tc.started, FinishedAt: tc.finished})
			if !ok || got != tc.want {
				t.Errorf("sinceFor = %q, %v, want %q", got, ok, tc.want)
			}
		})
	}
}

// Stash compares updated_at as text, so a mark without a zone selects the
// wrong scenes: it is not sent, and the full sync replaces it.
func TestZoneLessMarkGivesAFullSyncOnce(t *testing.T) {
	f := &fakeStash{pages: []string{pageOf(1, datedScene("5", "2024-06-16T10:00:00Z"))}}
	srv := httptest.NewServer(f)
	defer srv.Close()
	l := newTestLedger(t)
	ctx := context.Background()
	seedCompleteSync(t, l, "2024-06-15 00:00:00", 9)

	for i, want := range []string{"full", "incremental"} {
		report, err := Sync(ctx, stash.NewClient(srv.URL), l, Options{PerPage: 100})
		if err != nil {
			t.Fatalf("Sync %d: %v", i+1, err)
		}
		if report.Kind != want {
			t.Errorf("sync %d is %q (%s), want %q", i+1, report.Kind, report.FullReason, want)
		}
	}
}
