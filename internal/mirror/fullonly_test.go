package mirror

import (
	"context"
	"net/http/httptest"
	"testing"

	stash "github.com/Anastylosis/stash-go"
)

// fullOnly is a server that, like Cove, cannot be mirrored incrementally.
type fullOnly struct{ *stash.Client }

func (fullOnly) FullSyncOnly() string { return "moves are not updates" }

// Where a mark would make a plain sync incremental, a full-only server still
// gets a full one, which says why and tombstones.
func TestSyncIsFullOnAServerThatCannotDoIncremental(t *testing.T) {
	f := &fakeStash{pages: []string{scenePage(1, "5")}}
	srv := httptest.NewServer(f)
	defer srv.Close()

	l := newTestLedger(t)
	ctx := context.Background()
	seedCompleteSync(t, l, "2024-06-15T00:00:00Z", 9)
	seedScenes(t, l, "99")

	report, err := Sync(ctx, fullOnly{stash.NewClient(srv.URL)}, l, Options{PerPage: 100})
	if err != nil {
		t.Fatalf("Sync: %v", err)
	}
	if report.Kind != "full" || report.Since != "" || report.FullReason != "moves are not updates" {
		t.Errorf("report = %+v, want a full sync saying why", report)
	}
	if report.Gone != 1 {
		t.Errorf("Gone = %d, want the unseen scene tombstoned", report.Gone)
	}
	if _, ok := f.calls[0].Variables["scene_filter"]; ok {
		t.Errorf("a full sync sent a filter: %+v", f.calls[0].Variables)
	}

	report, err = Sync(ctx, fullOnly{stash.NewClient(srv.URL)}, l, Options{Full: true, PerPage: 100})
	if err != nil || report.FullReason != "" {
		t.Errorf("an asked-for full sync: reason %q, err %v", report.FullReason, err)
	}
}
