package canonical

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"

	"github.com/Anastylosis/Custodian/internal/ledger"
	stash "github.com/Anastylosis/stash-go"
)

// An endpoint Stash no longer has configured is an error, not "no scene matched".
func TestR22AnUnconfiguredEndpointDoesNotWipeItsCanonicals(t *testing.T) {
	const ep = "https://sb.test/graphql"
	var gone atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Variables struct {
				Input struct {
					SceneIDs []string `json:"scene_ids"`
				} `json:"input"`
			} `json:"variables"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		w.Header().Set("Content-Type", "application/json")
		if gone.Load() {
			// Stash's resolveStashBox for an endpoint it does not have.
			fmt.Fprint(w, `{"errors":[{"message":"stash box not found"}]}`)
			return
		}
		ids := req.Variables.Input.SceneIDs
		out := make([][]stash.ScrapedScene, len(ids))
		for i := range ids {
			out[i] = []stash.ScrapedScene{{RemoteSiteID: "sid", Duration: 600}}
		}
		b, _ := json.Marshal(map[string]any{"data": map[string]any{"scrapeMultiScenes": out}})
		_, _ = w.Write(b)
	}))
	t.Cleanup(srv.Close)
	l := newTestLedger(t)
	a := fixtureScene("1", "T", "2024-01-01", stash.StashID{Endpoint: ep, ID: "sid"})
	b := fixtureScene("2", "T", "2024-01-01", stash.StashID{Endpoint: ep, ID: "sid"})
	seedConflictedGroup(t, l, "sig", a, b)
	ctx := context.Background()
	src := []Source{StashBoxSource{Client: stash.NewClient(srv.URL), Endpoint: ep, Delay: -1}}
	if _, err := Fetch(ctx, l, src, Options{}); err != nil {
		t.Fatal(err)
	}
	before, _ := l.Canonicals(ctx, []string{"1", "2"})
	gone.Store(true)
	_, err := Fetch(ctx, l, src, Options{Refresh: true})
	after, _ := l.Canonicals(ctx, []string{"1", "2"})
	if err == nil || len(after["1"])+len(after["2"]) < len(before["1"])+len(before["2"]) {
		t.Errorf("endpoint unknown to Stash: err=%v, canonicals %d -> %d", err, len(before["1"])+len(before["2"]), len(after["1"])+len(after["2"]))
	}
}

// A db path with a URI-special character still opens.
func TestR22AnFSSDBPathWithAHashOpens(t *testing.T) {
	src := newFSSDB(t, fssRow{Title: "Pool Day", Date: "2024-01-01T00:00:00Z", Duration: 600, HasDuration: true})
	dir := filepath.Join(t.TempDir(), "fss #2")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(dir, "fss.db")
	b, _ := os.ReadFile(src)
	if err := os.WriteFile(p, b, 0o600); err != nil {
		t.Fatal(err)
	}
	got, err := (&FSSSource{DBPath: p}).Lookup(context.Background(), []ledger.SceneRef{{ID: "1", Title: "Pool Day", Date: "2024-01-01"}})
	if err != nil || len(got) != 1 {
		t.Errorf("db at %s: %d matches, err %v", p, len(got), err)
	}
}
