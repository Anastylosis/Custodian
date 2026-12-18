package mirror

import (
	"context"
	"errors"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Anastylosis/Custodian/internal/ledger"
	stash "github.com/Anastylosis/stash-go"
)

// seedScenes writes live scene rows under a finished earlier run, the state
// a previous sync would have left.
func seedScenes(t *testing.T, l *ledger.Ledger, ids ...string) {
	t.Helper()
	ctx := context.Background()
	runID, err := l.BeginRun(ctx, "full", "")
	if err != nil {
		t.Fatalf("BeginRun (seed): %v", err)
	}
	var scenes []stash.Scene
	for _, id := range ids {
		scenes = append(scenes, stash.Scene{ID: id, UpdatedAt: "2023-01-01T00:00:00Z"})
	}
	if err := l.UpsertScenes(ctx, runID, scenes); err != nil {
		t.Fatalf("seeding scenes: %v", err)
	}
	if err := l.FinishRun(ctx, runID, ledger.RunSummary{Complete: true, HighWater: "2023-01-01T00:00:00Z"}); err != nil {
		t.Fatalf("FinishRun (seed): %v", err)
	}
}

func liveScenes(t *testing.T, l *ledger.Ledger) int {
	t.Helper()
	var n int
	if err := l.DB().QueryRow(`SELECT COUNT(*) FROM scene WHERE gone_run IS NULL`).Scan(&n); err != nil {
		t.Fatalf("counting live scenes: %v", err)
	}
	return n
}

// Pages are fetched sorted by path over minutes while Stash may be scanning
// or cleaning, so rows shift between pages and a scene can fall through the
// gap. A full sync that cannot account for every scene Stash reported must
// not read "not seen" as "gone".
func TestSyncFullDoesNotTombstoneWhenItCannotAccountForTheTotal(t *testing.T) {
	tests := []struct {
		name     string
		pages    []string
		perPage  int
		wantNote string
	}{
		{
			name: "fewer scenes arrived than Stash reported",
			// A row deleted ahead of the cursor pulled scene 3 back onto
			// page 1's range, so page 2 starts after it.
			pages:    []string{scenePage(4, "1", "2"), scenePage(4, "4")},
			perPage:  2,
			wantNote: "reported 4 scenes but 3 arrived",
		},
		{
			name:     "the total moved while paging",
			pages:    []string{scenePage(4, "1", "2"), scenePage(3, "3")},
			perPage:  2,
			wantNote: "went from 4 to 3",
		},
		{
			name: "more distinct scenes than the total",
			// One seen scene was deleted and another inserted mid-run: the
			// total is back where it started, the rows are not.
			pages:    []string{scenePage(3, "1", "2"), scenePage(3, "3", "4"), scenePage(3)},
			perPage:  2,
			wantNote: "reported 3 scenes but 4 arrived",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			f := &fakeStash{pages: append(tc.pages, scenePage(0))}
			srv := httptest.NewServer(f)
			defer srv.Close()

			l := newTestLedger(t)
			ctx := context.Background()
			seedScenes(t, l, "3", "99")

			report, err := Sync(ctx, stash.NewClient(srv.URL), l, Options{Full: true, PerPage: tc.perPage})
			if !errors.Is(err, ErrLibraryMoved) {
				t.Fatalf("Sync error = %v, want ErrLibraryMoved", err)
			}
			if !strings.Contains(err.Error(), tc.wantNote) || !strings.Contains(err.Error(), "idle") {
				t.Errorf("error = %q, want it to say %q and to re-run when Stash is idle", err, tc.wantNote)
			}
			if report.Gone != 0 {
				t.Errorf("Gone = %d, want 0", report.Gone)
			}

			var gone int
			if err := l.DB().QueryRow(`SELECT COUNT(*) FROM scene WHERE gone_run IS NOT NULL`).Scan(&gone); err != nil {
				t.Fatalf("counting tombstones: %v", err)
			}
			if gone != 0 {
				t.Errorf("%d scenes tombstoned, want none", gone)
			}
			// The upserts still landed: only the tombstoning is withheld.
			var fetched int
			if err := l.DB().QueryRow(`SELECT COUNT(*) FROM scene WHERE id IN ('1', '2')`).Scan(&fetched); err != nil || fetched != 2 {
				t.Errorf("fetched scenes stored = %d (%v), want 2", fetched, err)
			}

			run, err := l.LastRun(ctx)
			if err != nil {
				t.Fatalf("LastRun: %v", err)
			}
			if run.Complete {
				t.Error("the run reads as complete, so it would move the high-water mark")
			}
			if !strings.Contains(run.Notes, tc.wantNote) {
				t.Errorf("run.Notes = %q, want it to record %q", run.Notes, tc.wantNote)
			}
		})
	}
}

// A row that shifted the other way shows up twice. Every scene Stash
// reported still arrived, so the run is whole — and counts each scene once.
func TestSyncFullCountsARepeatedSceneOnceAndStillTombstones(t *testing.T) {
	f := &fakeStash{pages: []string{scenePage(3, "1", "2"), scenePage(3, "2", "3"), scenePage(3)}}
	srv := httptest.NewServer(f)
	defer srv.Close()

	l := newTestLedger(t)
	seedScenes(t, l, "99")

	report, err := Sync(context.Background(), stash.NewClient(srv.URL), l, Options{Full: true, PerPage: 2})
	if err != nil {
		t.Fatalf("Sync: %v", err)
	}
	if report.Scenes != 3 || report.Gone != 1 {
		t.Errorf("Scenes, Gone = %d, %d, want 3, 1", report.Scenes, report.Gone)
	}
	if live := liveScenes(t, l); live != 3 {
		t.Errorf("live scenes = %d, want 3", live)
	}
}

// An incremental sync never tombstones, but a scene that fell between its
// pages is newer than the old mark and older than the new one: moving the
// mark would hide it.
func TestSyncIncrementalDoesNotMoveTheMarkWhenItCannotAccountForTheTotal(t *testing.T) {
	f := &fakeStash{pages: []string{
		pageOf(3, datedScene("1", "2024-08-01T00:00:00Z"), datedScene("2", "2024-09-01T00:00:00Z")),
		pageOf(3),
	}}
	srv := httptest.NewServer(f)
	defer srv.Close()

	l := newTestLedger(t)
	ctx := context.Background()
	good := seedCompleteSync(t, l, "2024-06-15T10:00:00Z", 0)

	if _, err := Sync(ctx, stash.NewClient(srv.URL), l, Options{PerPage: 2}); !errors.Is(err, ErrLibraryMoved) {
		t.Fatalf("Sync error = %v, want ErrLibraryMoved", err)
	}
	last, err := l.LastCompleteSync(ctx)
	if err != nil {
		t.Fatalf("LastCompleteSync: %v", err)
	}
	if last == nil || last.ID != good {
		t.Errorf("LastCompleteSync = %+v, want the seeded run %d still", last, good)
	}
}

// One request for the whole library is one response Stash has to build and
// one transaction the ledger has to hold; a page size with no ceiling turns
// a typo into that.
func TestSyncRefusesAnOversizedPage(t *testing.T) {
	f := &fakeStash{pages: []string{scenePage(0)}}
	srv := httptest.NewServer(f)
	defer srv.Close()

	l := newTestLedger(t)
	ctx := context.Background()
	_, err := Sync(ctx, stash.NewClient(srv.URL), l, Options{PerPage: MaxPerPage + 1})
	if err == nil || !strings.Contains(err.Error(), "per-page") {
		t.Fatalf("Sync error = %v, want the per-page limit", err)
	}
	if len(f.calls) != 0 {
		t.Errorf("findScenes was called %d times, want 0", len(f.calls))
	}
	if run, _ := l.LastRun(ctx); run != nil {
		t.Errorf("a run was recorded: %+v", run)
	}

	if _, err := Sync(ctx, stash.NewClient(srv.URL), l, Options{PerPage: MaxPerPage}); err != nil {
		t.Errorf("Sync at the limit: %v", err)
	}
}
