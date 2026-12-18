package canonical

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/Anastylosis/Custodian/internal/coveserver"
)

// coveBox is a Cove server with a stash-box configured as a metadata server:
// videos by id with their remote ids, and the box's entries by id.
type coveBox struct {
	mu      sync.Mutex
	servers []string
	videos  map[int][]string // video id → remote ids on testBox
	entries map[string]boxEntry
	// boxDown makes every lookup through the box fail, as Cove does when the
	// box cannot be reached.
	boxDown  bool
	searches int
}

func (cb *coveBox) serve(w http.ResponseWriter, r *http.Request) {
	cb.mu.Lock()
	defer cb.mu.Unlock()
	out := func(v any) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(v)
	}
	p := r.URL.Path
	switch {
	case p == "/api/system/config":
		var ms []map[string]string
		for _, s := range cb.servers {
			ms = append(ms, map[string]string{"endpoint": s, "name": "box"})
		}
		out(map[string]any{"scraping": map[string]any{"metadataServers": ms}})
	case p == "/api/videos/metadata-server/find-by-ids":
		if cb.boxDown {
			http.Error(w, "box unreachable", http.StatusInternalServerError)
			return
		}
		var in struct {
			Endpoint string   `json:"endpoint"`
			IDs      []string `json:"ids"`
		}
		_ = json.NewDecoder(r.Body).Decode(&in)
		var res []map[string]any
		for _, id := range in.IDs {
			if e, ok := cb.entries[id]; ok {
				res = append(res, map[string]any{"endpoint": in.Endpoint, "id": id, "title": e.title, "duration": e.duration, "date": "2024-01-01"})
			}
		}
		out(res)
	case strings.HasSuffix(p, "/metadata-server/search"):
		cb.searches++
		if cb.boxDown {
			http.Error(w, "box unreachable", http.StatusInternalServerError)
			return
		}
		out([]any{})
	case strings.HasPrefix(p, "/api/videos/"):
		id, _ := strconv.Atoi(strings.TrimPrefix(p, "/api/videos/"))
		rids, ok := cb.videos[id]
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"title":"Not Found","status":404}`))
			return
		}
		var remote []map[string]string
		for _, rid := range rids {
			remote = append(remote, map[string]string{"endpoint": testBox, "remoteId": rid})
		}
		out(map[string]any{"id": id, "primaryFileId": id * 10, "remoteIds": remote,
			"files": []map[string]any{{"id": id * 10, "path": fmt.Sprintf("/m/%d.mp4", id), "basename": fmt.Sprintf("%d.mp4", id)}}})
	default:
		http.NotFound(w, r)
	}
}

func newCoveBox(t *testing.T, cb *coveBox) *coveserver.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(cb.serve))
	t.Cleanup(srv.Close)
	return coveserver.New(coveserver.Options{URL: srv.URL, APIToken: "tok"})
}

// seedCoveCanon stores a runtime for both scenes of a conflicted group, so a
// lookup that wrongly reads as "no match" would show as a deleted row.
func seedCoveCanon(t *testing.T, cb *coveBox) (*coveserver.Server, func() map[string]int) {
	t.Helper()
	ctx := context.Background()
	l := newTestLedger(t)
	seedConflictedGroup(t, l, "sig-1",
		fixtureScene("1", "One", "2024-01-01", boxLink("sid-1")),
		fixtureScene("2", "Two", "2024-01-02", boxLink("sid-2")))
	s := newCoveBox(t, cb)
	src := StashBoxSource{Client: s, Endpoint: testBox, Delay: -1}
	if _, err := Fetch(ctx, l, []Source{src}, Options{}); err != nil {
		t.Fatalf("first Fetch: %v", err)
	}
	durations := func() map[string]int {
		cs, err := l.Canonicals(ctx, []string{"1", "2"})
		if err != nil {
			t.Fatal(err)
		}
		out := map[string]int{}
		for id, rows := range cs {
			for _, c := range rows {
				out[id] = int(c.Duration)
			}
		}
		return out
	}
	if got := durations(); got["1"] != 1800 || got["2"] != 1700 {
		t.Fatalf("first fetch stored %v", got)
	}
	refetch := func() map[string]int {
		_, _ = Fetch(ctx, l, []Source{src}, Options{Refresh: true})
		return durations()
	}
	return s, refetch
}

func newBox() *coveBox {
	return &coveBox{
		servers: []string{testBox},
		videos:  map[int][]string{1: {"sid-1"}, 2: {"sid-2"}},
		entries: map[string]boxEntry{"sid-1": {"One", 1800}, "sid-2": {"Two", 1700}},
	}
}

func TestCanonOnCoveReadsTheLinkedEntriesThroughCove(t *testing.T) {
	cb := newBox()
	_, refetch := seedCoveCanon(t, cb)
	if cb.searches != 0 {
		t.Errorf("linked videos were searched by fingerprint %d times", cb.searches)
	}
	// An entry the box no longer has is an answer: its row goes, as on Stash.
	delete(cb.entries, "sid-2")
	if got := refetch(); got["1"] != 1800 || got["2"] != 0 {
		t.Errorf("after the entry went: %v, want scene 2's row removed", got)
	}
}

func TestCanonOnCoveKeepsRuntimesWhenTheBoxIsDown(t *testing.T) {
	cb := newBox()
	_, refetch := seedCoveCanon(t, cb)
	cb.mu.Lock()
	cb.boxDown = true
	cb.mu.Unlock()
	if got := refetch(); got["1"] != 1800 || got["2"] != 1700 {
		t.Errorf("box down: %v, want both rows kept", got)
	}
}

func TestCanonOnCoveKeepsRuntimesWithoutAMetadataServer(t *testing.T) {
	for name, servers := range map[string][]string{"none": nil, "another": {"https://other/graphql"}} {
		cb := newBox()
		s, refetch := seedCoveCanon(t, cb)
		cb.mu.Lock()
		cb.servers = servers
		cb.mu.Unlock()
		if got := refetch(); got["1"] != 1800 || got["2"] != 1700 {
			t.Errorf("%s: %v, want both rows kept", name, got)
		}
		if _, err := s.ScrapeMultiScenes(context.Background(), testBox, []string{"1"}); err == nil {
			t.Errorf("%s: a scrape through no metadata server is not an error", name)
		}
	}
}

func TestCanonOnCoveKeepsTheRuntimeOfAVideoGoneFromCove(t *testing.T) {
	cb := newBox()
	_, refetch := seedCoveCanon(t, cb)
	cb.mu.Lock()
	delete(cb.videos, 2)
	cb.entries["sid-1"] = boxEntry{"One", 1801}
	cb.mu.Unlock()
	if got := refetch(); got["1"] != 1801 || got["2"] != 1700 {
		t.Errorf("video 2 gone: %v, want scene 1 refreshed and scene 2's row kept", got)
	}
}

func TestCoveScrapeOfAGoneVideoIsSceneGone(t *testing.T) {
	cb := newBox()
	s := newCoveBox(t, cb)
	_, err := s.ScrapeMultiScenes(context.Background(), testBox, []string{"1", "9"})
	if !sceneNotFound(err) {
		t.Errorf("err = %v, want one canon reads as a scene gone", err)
	}
	if _, err := s.ScrapeMultiScenes(context.Background(), testBox, []string{"1"}); err != nil {
		t.Fatal(err)
	}
}
