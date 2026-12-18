package canonical

import (
	"context"
	"testing"

	"github.com/Anastylosis/Custodian/internal/ledger"
)

// db in UTC, export in the site's +02:00: one instant, two calendar days.
// Stash dates the scene by the site's day. Before 2dfcca7 the export row
// matched; dedupe now keeps only the db row, whose day disagrees.
func TestR26DedupeAcrossMidnightKeepsMatch(t *testing.T) {
	db := newFSSDB(t, fssRow{Title: "Alpha", Date: "2024-01-01T22:00:00Z", Duration: 600, HasDuration: true})
	dir := newFSSJSONDir(t, fssJSONScene{Title: "Alpha", Date: "2024-01-02T00:00:00+02:00", Duration: intp(600)})
	src := &FSSSource{DBPath: db, JSONDir: dir}
	got, err := src.Lookup(context.Background(), []ledger.SceneRef{{ID: "1", Title: "Alpha", Date: "2024-01-02"}})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 {
		t.Errorf("scene dated 2024-01-02 unmatched; catalogue has it at 2024-01-02T00:00:00+02:00")
	}
}
