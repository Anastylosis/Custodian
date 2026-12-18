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

func r24CanonCount(t *testing.T, l *ledger.Ledger, source string) int {
	t.Helper()
	var n int
	if err := l.DB().QueryRow(`SELECT COUNT(*) FROM canonical WHERE source = ?`, source).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// Stash answering "not found" for every scene (a restored Stash, another
// library's ledger) keeps the stored stash-box runtimes.
func TestR24StashNotFoundForAllKeepsStashBoxRuntimes(t *testing.T) {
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
		fmt.Fprintf(w, `{"errors":[{"message":"scene with id %s not found"}]}`, req.Variables.Input.SceneIDs[0])
	}))
	t.Cleanup(srv.Close)
	l := newTestLedger(t)
	ctx := context.Background()
	a := fixtureScene("1", "A", "2024-01-01", stash.StashID{Endpoint: ep, ID: "sa"})
	b := fixtureScene("2", "B", "2024-01-01", stash.StashID{Endpoint: ep, ID: "sb"})
	seedConflictedGroup(t, l, "sig", a, b)
	for id, key := range map[string]string{"1": "sa", "2": "sb"} {
		if err := l.PutCanonical(ctx, ledger.Canonical{SceneID: id, Source: "stash-box", Origin: ep, Duration: 600, LookupKey: key}); err != nil {
			t.Fatal(err)
		}
	}
	rep, err := Fetch(ctx, l, []Source{StashBoxSource{Client: stash.NewClient(srv.URL), Endpoint: ep, Delay: -1}}, Options{Refresh: true})
	if n := r24CanonCount(t, l, "stash-box"); err == nil && n < 2 {
		t.Errorf("Stash knew none of the scenes, canon succeeded and removed %d of 2 stash-box runtimes (%s)", 2-n, rep.Summary())
	}
}

// A scene deleted from Stash keeps its stored stash-box runtime.
func TestR24GoneSceneKeepsItsStashBoxRuntime(t *testing.T) {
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
	if _, err := Fetch(ctx, l, []Source{StashBoxSource{Client: stash.NewClient(srv.URL), Endpoint: ep, Delay: -1}}, Options{Refresh: true}); err != nil {
		t.Fatal(err)
	}
	got, _ := l.Canonicals(ctx, []string{"2"})
	if len(got["2"]) == 0 {
		t.Error("scene 2 was not asked of the stash-box (Stash did not have it), yet its 3600s runtime was removed")
	}
}

// An empty FSS JSON dir (a share not mounted) fails canon, removing nothing.
func TestR24EmptyFSSJSONDirFailsCanon(t *testing.T) {
	l := newTestLedger(t)
	ctx := context.Background()
	dir := t.TempDir()
	a := fixtureScene("1", "Alpha", "2024-01-01")
	b := fixtureScene("2", "Beta", "2024-01-01")
	seedConflictedGroup(t, l, "sig", a, b)
	for _, sc := range []stash.Scene{a, b} {
		if err := l.PutCanonical(ctx, ledger.Canonical{SceneID: sc.ID, Source: "fss", Origin: dir, Duration: 600,
			LookupKey: ledger.TitleDateKey(sc.Title, sc.Date)}); err != nil {
			t.Fatal(err)
		}
	}
	rep, err := Fetch(ctx, l, []Source{&FSSSource{JSONDir: dir}}, Options{Refresh: true})
	if n := r24CanonCount(t, l, "fss"); err == nil && n < 2 {
		t.Errorf("empty FSS json dir: canon succeeded and removed %d of 2 FSS runtimes (%s)", 2-n, rep.Summary())
	}
}

// Same without --refresh, for a scene listed because another source went stale.
func TestR24EmptyFSSJSONDirFailsPlainCanon(t *testing.T) {
	const ep = "https://sb.test/graphql"
	l := newTestLedger(t)
	ctx := context.Background()
	dir := t.TempDir()
	a := fixtureScene("1", "Alpha", "2024-01-01", stash.StashID{Endpoint: ep, ID: "new"})
	b := fixtureScene("2", "Beta", "2024-01-01")
	seedConflictedGroup(t, l, "sig", a, b)
	if err := l.PutCanonical(ctx, ledger.Canonical{SceneID: "1", Source: "fss", Origin: dir, Duration: 600,
		LookupKey: ledger.TitleDateKey(a.Title, a.Date)}); err != nil {
		t.Fatal(err)
	}
	// Fetched for a stash_id since corrected: untrusted, so scene 1 is listed.
	if err := l.PutCanonical(ctx, ledger.Canonical{SceneID: "1", Source: "stash-box", Origin: ep, Duration: 600, LookupKey: "old"}); err != nil {
		t.Fatal(err)
	}
	if _, err := Fetch(ctx, l, []Source{&FSSSource{JSONDir: dir}}, Options{}); err != nil {
		return
	}
	got, _ := l.Canonicals(ctx, []string{"1"})
	if len(got["1"]) == 0 {
		t.Error("empty FSS json dir removed scene 1's trusted FSS runtime on a plain canon")
	}
}

// An FSS db and its own JSON export together still match each scene once.
func TestR24FSSDBAndJSONBothConfiguredMatch(t *testing.T) {
	l := newTestLedger(t)
	ctx := context.Background()
	a := fixtureScene("1", "Alpha", "2024-01-01")
	b := fixtureScene("2", "Beta", "2024-01-01")
	seedConflictedGroup(t, l, "sig", a, b)
	row := fssRow{Title: "Alpha", Date: "2024-01-01T00:00:00Z", Duration: 600, HasDuration: true}
	db := newFSSDB(t, row, fssRow{Title: "Beta", Date: "2024-01-01T00:00:00Z", Duration: 600, HasDuration: true})
	dir := newFSSJSONDir(t,
		fssJSONScene{Title: "Alpha", Date: "2024-01-01T00:00:00Z", Duration: intp(600)},
		fssJSONScene{Title: "Beta", Date: "2024-01-01T00:00:00Z", Duration: intp(600)})
	src := &FSSSource{DBPath: db, JSONDir: dir}
	rep, err := Fetch(ctx, l, []Source{src}, Options{})
	if err != nil {
		t.Fatal(err)
	}
	if got, _ := l.Canonicals(ctx, []string{"1", "2"}); len(got) != 2 {
		t.Errorf("same scene in FSS db and its JSON export: %d of 2 scenes matched (%s, ambiguous %d)", len(got), rep.Summary(), src.Ambiguous())
	}
}
