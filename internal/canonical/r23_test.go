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

// A last chunk holding only a scene deleted since the sync does not fail canon.
func TestR23OneGoneSceneAloneInItsChunkDoesNotFailCanon(t *testing.T) {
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
			if id == "25" {
				fmt.Fprint(w, `{"errors":[{"message":"scene with id 25 not found"}]}`)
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
	for i := 0; i < 26; i++ {
		scenes = append(scenes, fixtureScene(fmt.Sprintf("%02d", i), "T", "2024-01-01", stash.StashID{Endpoint: ep, ID: "sid"}))
	}
	seedConflictedGroup(t, l, "sig", scenes...)
	ctx := context.Background()
	_, err := Fetch(ctx, l, []Source{StashBoxSource{Client: stash.NewClient(srv.URL), Endpoint: ep, Delay: -1}}, Options{})
	if err != nil {
		left, _ := l.ScenesNeedingCanonical(ctx, ledger.VerdictConflicted)
		t.Errorf("one scene deleted from Stash fails canon: %v (%d still need one)", err, len(left))
	}
}

// A scene tombstoned but still in a live group does not fail canon.
func TestR23TombstonedSceneDoesNotFailCanon(t *testing.T) {
	const ep = "https://sb.test/graphql"
	var asked [][]string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Variables struct {
				Input struct {
					SceneIDs []string `json:"scene_ids"`
				} `json:"input"`
			} `json:"variables"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		ids := req.Variables.Input.SceneIDs
		asked = append(asked, ids)
		w.Header().Set("Content-Type", "application/json")
		for _, id := range ids {
			if id == "2" {
				fmt.Fprint(w, `{"errors":[{"message":"scene with id 2 not found"}]}`)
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
	ctx := context.Background()
	a := fixtureScene("1", "T", "2024-01-01", stash.StashID{Endpoint: ep, ID: "sid"})
	b := fixtureScene("2", "T", "2024-01-01", stash.StashID{Endpoint: ep, ID: "sid"})
	seedConflictedGroup(t, l, "sig", a, b)
	run, _ := l.BeginRun(ctx, "full", "")
	_ = l.UpsertScenes(ctx, run, []stash.Scene{a})
	if _, _, err := l.TombstoneUnseen(ctx, run); err != nil {
		t.Fatal(err)
	}
	_ = l.FinishRun(ctx, run, ledger.RunSummary{Complete: true})
	// Scene 1 has its canonical already; only gone scene 2 is asked for.
	_ = l.PutCanonical(ctx, ledger.Canonical{SceneID: "1", Source: "stash-box", Origin: ep, Duration: 600, LookupKey: "sid"})
	_, err := Fetch(ctx, l, []Source{StashBoxSource{Client: stash.NewClient(srv.URL), Endpoint: ep, Delay: -1}}, Options{})
	if err != nil {
		t.Errorf("scene 2 tombstoned by sync, canon still fails: %v (asked %v)", err, asked)
	}
}
