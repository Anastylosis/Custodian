package coveserver

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	stash "github.com/Anastylosis/stash-go"
)

// metaCove records requests and answers the metadata calls.
type metaCove struct {
	mu   sync.Mutex
	reqs []string
}

func (m *metaCove) serve(w http.ResponseWriter, r *http.Request) {
	b, _ := io.ReadAll(r.Body)
	m.mu.Lock()
	m.reqs = append(m.reqs, r.Method+" "+r.URL.Path+" "+string(b))
	m.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	p := r.URL.Path
	switch p {
	case "/api/performers/find":
		var items []string
		for i := 1; i <= 3; i++ {
			items = append(items, fmt.Sprintf(`{"id":%d,"name":"P%d","aliases":["alias%d",""]}`, i, i, i))
		}
		_, _ = fmt.Fprintf(w, `{"totalCount":3,"items":[%s]}`, strings.Join(items, ","))
	case "/api/studios/find":
		_, _ = w.Write([]byte(`{"totalCount":1,"items":[{"id":4,"name":"S","aliases":["T"]}]}`))
	case "/api/system/config":
		_, _ = w.Write([]byte(`{"scraping":{"metadataServers":[{"endpoint":"https://box/graphql","name":"Box"}]}}`))
	case "/api/videos/7":
		_, _ = w.Write([]byte(`{"id":7,"primaryFileId":70,"files":[{"id":70,"path":"/m/a.mp4","basename":"a.mp4"}],"remoteIds":[]}`))
	case "/api/videos/7/metadata-server/search":
		_, _ = w.Write([]byte(`[{"id":"e1","title":"T1","duration":600,"studioName":"S","studioCandidate":{"remoteId":"st1","name":"S"},"performerNames":["A"],"performerCandidates":[{"remoteId":"pe1","name":"A","gender":"Female","localId":4,"aliases":["A1","A2"]}],"fingerprints":[{"algorithm":"OSHASH","hash":"h","duration":599,"submissions":3},{"algorithm":"PHASH","hash":"i"}],"tagNames":["t"],"urls":["u"],"details":"d"},{"id":"e2","duration":null}]`))
	case "/api/system/scrapers/scrape-url-auto":
		if strings.Contains(string(b), "nomatch") {
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"error":"No scraper matched this URL"}`))
			return
		}
		_, _ = w.Write([]byte(`{"scraperId":"x:video","result":{"Title":"T","Date":"2021-01-02","Studio":[{"Name":"S"}],"Performers":[{"Name":"A"}]}}`))
	case "/api/metadata/identify", "/api/metadata/generate":
		_, _ = w.Write([]byte(`{"jobId":"j1"}`))
	case "/api/jobs/j1":
		_, _ = w.Write([]byte(`{"id":"j1","type":"identify","description":"Identifying videos","status":"completed","progress":1,"subTask":"Identified 0 of 1 videos, 1 unmatched."}`))
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

func newMetaCove(t *testing.T) (*metaCove, *Server) {
	t.Helper()
	m := &metaCove{}
	srv := httptest.NewServer(http.HandlerFunc(m.serve))
	t.Cleanup(srv.Close)
	return m, New(Options{URL: srv.URL, APIToken: "tok"})
}

func (m *metaCove) count(prefix string) int {
	m.mu.Lock()
	defer m.mu.Unlock()
	n := 0
	for _, r := range m.reqs {
		if strings.HasPrefix(r, prefix) {
			n++
		}
	}
	return n
}

func TestPerformersAndStudiosPageThroughOneRead(t *testing.T) {
	m, s := newMetaCove(t)
	ctx := context.Background()
	p1, total, err := s.FindPerformers(ctx, stash.PerformerFilter{}, 1, 2)
	if err != nil || total != 3 || len(p1) != 2 || p1[0].Name != "P1" || p1[0].Aliases[0] != "alias1" {
		t.Fatalf("page 1 = %+v, %d, %v", p1, total, err)
	}
	p2, _, err := s.FindPerformers(ctx, stash.PerformerFilter{}, 2, 2)
	if err != nil || len(p2) != 1 || p2[0].ID != "3" {
		t.Fatalf("page 2 = %+v, %v", p2, err)
	}
	if p3, _, _ := s.FindPerformers(ctx, stash.PerformerFilter{}, 3, 2); len(p3) != 0 {
		t.Errorf("page 3 = %+v", p3)
	}
	if n := m.count("POST /api/performers/find"); n != 1 {
		t.Errorf("performers read %d times, want once for the walk", n)
	}
	if _, _, err := s.FindPerformers(ctx, stash.PerformerFilter{NameContains: "x"}, 1, 2); err == nil {
		t.Error("a performer filter was dropped silently")
	}
	ss, total, err := s.FindStudios(ctx, stash.StudioFilter{}, 1, 1000)
	if err != nil || total != 1 || ss[0].Name != "S" || ss[0].Aliases[0] != "T" {
		t.Errorf("studios = %+v, %d, %v", ss, total, err)
	}
}

func TestScrapeOfAnUnlinkedVideoSearchesByFingerprint(t *testing.T) {
	m, s := newMetaCove(t)
	res, err := s.ScrapeMultiScenes(context.Background(), "https://box/graphql", []string{"7"})
	if err != nil {
		t.Fatal(err)
	}
	if len(res) != 1 || len(res[0]) != 2 {
		t.Fatalf("results = %+v", res)
	}
	c := res[0][0]
	if c.RemoteSiteID != "e1" || c.Duration != 600 || c.Title != "T1" || c.Studio.Name != "S" || c.Performers[0].Name != "A" ||
		c.Tags[0].Name != "t" || c.URLs[0] != "u" || c.Details != "d" || res[0][1].Duration != 0 {
		t.Errorf("candidate = %+v", c)
	}
	// What an audit compares people, studios and lengths by.
	if p := c.Performers[0]; p.RemoteSiteID != "pe1" || p.StoredID != "4" || p.Gender != "Female" || p.Aliases != "A1, A2" ||
		c.Studio.RemoteSiteID != "st1" || c.Studio.StoredID != "" || len(c.Fingerprints) != 1 || c.Fingerprints[0].Duration != 599 || c.Fingerprints[0].Submissions != 3 {
		t.Errorf("who and how long = %+v", c)
	}
	if m.count("POST /api/videos/metadata-server/find-by-ids") != 0 {
		t.Error("an unlinked video was looked up by id")
	}
}

func TestScrapeSceneURLThroughCovesScrapers(t *testing.T) {
	_, s := newMetaCove(t)
	ctx := context.Background()
	sc, ok, err := s.ScrapeSceneURL(ctx, "https://site/scene")
	if err != nil || !ok || sc.Title != "T" || sc.Date != "2021-01-02" || sc.Studio.Name != "S" || sc.Performers[0].Name != "A" {
		t.Errorf("scraped = %+v, %v, %v", sc, ok, err)
	}
	if _, ok, err := s.ScrapeSceneURL(ctx, "https://nomatch/x"); ok || err != nil {
		t.Errorf("no scraper: ok %v, err %v", ok, err)
	}
}

func TestIdentifyAndGenerateOnCove(t *testing.T) {
	m, s := newMetaCove(t)
	ctx := context.Background()
	if _, err := s.MetadataIdentify(ctx, stash.IdentifyOptions{SceneIDs: []string{"7"}}); err == nil {
		t.Error("identify with no source was sent")
	}
	if _, err := s.MetadataIdentify(ctx, stash.IdentifyOptions{SceneIDs: []string{"7"}, Sources: []string{"https://other/graphql"}}); err == nil {
		t.Error("identify against an unconfigured server was sent")
	}
	id, err := s.MetadataIdentify(ctx, stash.IdentifyOptions{SceneIDs: []string{"7"}, Sources: []string{"https://box/graphql"}})
	if err != nil || id != "j1" {
		t.Fatalf("identify = %q, %v", id, err)
	}
	if m.count(`POST /api/metadata/identify {"videoIds":[7],"sources":["https://box/graphql"],"fieldStrategies":{}}`) != 1 {
		t.Errorf("identify sent as %v", m.reqs)
	}
	if _, err := s.MetadataGenerate(ctx, stash.GenerateOptions{SceneIDs: []string{"7"}, Phashes: true, Covers: true}); err == nil {
		t.Error("covers were asked of Cove's generate")
	}
	if id, err := s.MetadataGenerate(ctx, stash.GenerateOptions{SceneIDs: []string{"7"}, Phashes: true}); err != nil || id != "j1" {
		t.Fatalf("generate = %q, %v", id, err)
	}
	if m.count(`POST /api/metadata/generate {"videoIds":[7],"thumbnails":false,"previews":false,"sprites":false,"vrStereo":false,"segmentCovers":false,"phashes":true,"md5":false,"imageThumbnails":false,"imagePhashes":false,"galleryThumbnails":false,"audioPhashes":false,"textPhashes":false,"overwrite":false}`) != 1 {
		t.Errorf("generate sent as %v", m.reqs)
	}
	j, ok, err := s.FindJob(ctx, "j1")
	if err != nil || !ok || j.Status != stash.JobFinished || j.Description != "Identifying videos: Identified 0 of 1 videos, 1 unmatched." {
		t.Errorf("job = %+v, %v, %v", j, ok, err)
	}
	if _, ok, err := s.FindJob(ctx, "gone"); ok || err != nil {
		t.Errorf("a forgotten job: ok %v, err %v", ok, err)
	}
}
