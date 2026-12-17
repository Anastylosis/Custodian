package canonical

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/Anastylosis/Custodian/internal/ledger"
	stash "github.com/Anastylosis/stash-go"
)

func TestALoneFSSTitleMatchNeedsItsDate(t *testing.T) {
	db := newFSSDB(t, fssRow{Title: "Pool Day", Date: "2015-06-01T00:00:00Z", Duration: 600, HasDuration: true})
	src := &FSSSource{DBPath: db}
	got, err := src.Lookup(context.Background(), []ledger.SceneRef{{ID: "1", Title: "Pool Day", Date: "2024-01-01", Studio: "Other"}})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) == 1 {
		t.Errorf("a 2015 row gave a 2024 scene its runtime: %+v", got[0])
	}
}

func TestAMissingFSSDBIsNotCreated(t *testing.T) {
	p := filepath.Join(t.TempDir(), "typo.db")
	src := &FSSSource{DBPath: p}
	_, err := src.Lookup(context.Background(), []ledger.SceneRef{{ID: "1", Title: "x"}})
	if _, statErr := os.Stat(p); statErr == nil {
		t.Errorf("Lookup on a missing fss db created %s (err %v)", p, err)
	}
}

func TestOneGoneSceneDoesNotDiscardTheRest(t *testing.T) {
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
			if id == "29" {
				fmt.Fprintf(w, `{"errors":[{"message":"scene with id 29 not found"}]}`)
				return
			}
		}
		out := make([][]stash.ScrapedScene, len(ids))
		for i := range ids {
			out[i] = []stash.ScrapedScene{{RemoteSiteID: "sid", Duration: 600}}
		}
		b, _ := json.Marshal(map[string]any{"data": map[string]any{"scrapeMultiScenes": out}})
		_, _ = w.Write(b)
	}))
	t.Cleanup(srv.Close)
	l := newTestLedger(t)
	var scenes []stash.Scene
	for i := 0; i < 30; i++ {
		scenes = append(scenes, fixtureScene(fmt.Sprintf("%02d", i), "T", "2024-01-01", stash.StashID{Endpoint: ep, ID: "sid"}))
	}
	scenes[29].ID = "29"
	seedConflictedGroup(t, l, "sig", scenes...)
	ctx := context.Background()
	_, err := Fetch(ctx, l, []Source{StashBoxSource{Client: stash.NewClient(srv.URL), Endpoint: ep, Delay: -1}}, Options{})
	left, _ := l.ScenesNeedingCanonical(ctx, ledger.VerdictConflicted)
	if err != nil && len(left) == 30 {
		t.Errorf("one stale scene: %v; all 25 answers already fetched were dropped (%d scenes still need one)", err, len(left))
	}
}
