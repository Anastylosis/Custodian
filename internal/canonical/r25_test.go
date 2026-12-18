package canonical

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/Anastylosis/Custodian/internal/ledger"
	stash "github.com/Anastylosis/stash-go"
)

// The db stores UTC; a JSON export keeps the scraper's offset.
func TestR25FSSDedupeAcrossDateNotation(t *testing.T) {
	l := newTestLedger(t)
	ctx := context.Background()
	a := fixtureScene("1", "Alpha", "2024-01-01")
	b := fixtureScene("2", "Beta", "2024-01-01")
	seedConflictedGroup(t, l, "sig", a, b)
	db := newFSSDB(t, fssRow{Title: "Alpha", Date: "2024-01-01T08:00:00Z", Duration: 600, HasDuration: true})
	dir := newFSSJSONDir(t, fssJSONScene{Title: "Alpha", Date: "2024-01-01T10:00:00+02:00", Duration: intp(600)})
	src := &FSSSource{DBPath: db, JSONDir: dir}
	if _, err := Fetch(ctx, l, []Source{src}, Options{}); err != nil {
		t.Fatal(err)
	}
	if got, _ := l.Canonicals(ctx, []string{"1"}); len(got["1"]) == 0 {
		t.Errorf("one scene in db and export (same instant, two notations) is ambiguous: %d", src.Ambiguous())
	}
}

// A scene Stash no longer has is not reported as unmatched.
func TestR25GoneSceneNotCountedUnmatched(t *testing.T) {
	const ep = "https://sb.test/graphql"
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
		ids := req.Variables.Input.SceneIDs
		for _, id := range ids {
			if id == "2" {
				fmt.Fprint(w, `{"errors":[{"message":"scene with id 2 not found"}]}`)
				return
			}
		}
		out := make([][]stash.ScrapedScene, len(ids))
		for i := range ids {
			out[i] = []stash.ScrapedScene{{RemoteSiteID: "s" + ids[i], Duration: 600}}
		}
		bs, _ := json.Marshal(map[string]any{"data": map[string]any{"scrapeMultiScenes": out}})
		_, _ = w.Write(bs)
	}))
	t.Cleanup(srv.Close)
	l := newTestLedger(t)
	ctx := context.Background()
	a := fixtureScene("1", "A", "2024-01-01", stash.StashID{Endpoint: ep, ID: "s1"})
	b := fixtureScene("2", "B", "2024-01-01", stash.StashID{Endpoint: ep, ID: "s2"})
	seedConflictedGroup(t, l, "sig", a, b)
	if err := l.PutCanonical(ctx, ledger.Canonical{SceneID: "2", Source: "stash-box", Origin: ep, Duration: 3600, LookupKey: "s2"}); err != nil {
		t.Fatal(err)
	}
	rep, err := Fetch(ctx, l, []Source{StashBoxSource{Client: stash.NewClient(srv.URL), Endpoint: ep, Delay: -1}}, Options{Refresh: true})
	if err != nil {
		t.Fatal(err)
	}
	if u := rep.Sources[0].Unmatched; u != 0 {
		t.Errorf("scene 2 was never asked, yet reported unmatched (%s)", rep.Summary())
	}
}
