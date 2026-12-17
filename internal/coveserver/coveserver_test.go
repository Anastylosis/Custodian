package coveserver

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Anastylosis/Custodian/internal/server"
	stash "github.com/Anastylosis/stash-go"
)

// A video as GET /api/videos/{id} gives it on Cove 1.8.0: the primary (7) is
// not files[0], and only this call fills fingerprints and captions.
const video5 = `{
  "id": 5, "title": "Keeper", "code": "AB-1", "date": "2024-03-01",
  "details": "d", "director": null, "organized": true,
  "studioId": 3, "studioName": "Studio Three",
  "urls": ["https://example.test/5"],
  "tags": [{"id": 2, "name": "tagged", "aliases": []}], "tagIds": null,
  "performers": [{"id": 4, "name": "Ann", "disambiguation": "II"}],
  "remoteIds": [{"endpoint": "https://stashdb.org/graphql", "remoteId": "abc-123"}],
  "primaryFileId": 7,
  "files": [
    {"id": 5, "path": "/media/a/orig.mp4", "basename": "orig.mp4", "format": "mp4",
     "width": 1280, "height": 720, "duration": 20.015, "videoCodec": "h264", "audioCodec": "aac",
     "frameRate": 25, "bitRate": 900000, "size": 2250000,
     "fingerprints": [{"type": "oshash", "value": "AAAA000011112222"}, {"type": "phash", "value": "8aba5f5f05a0a5a5"}],
     "captions": [], "sourceUnreadableReason": null},
    {"id": 7, "path": "/media/b/orig.mp4", "basename": "orig.mp4", "format": "mp4",
     "width": 1920, "height": 1080, "duration": 20, "videoCodec": "h264", "audioCodec": "aac",
     "frameRate": 25, "bitRate": 2000000, "size": 5000000,
     "fingerprints": [{"type": "oshash", "value": "bbbb000011112222"}, {"type": "md5", "value": "0123456789abcdef0123456789abcdef"},
                      {"type": "phash", "value": "8aba5f5f05a0a5a4"}, {"type": "phash2", "value": ""}],
     "captions": [{"id": 1, "languageCode": "en", "captionType": "srt", "filename": "orig.en.srt"}]}
  ]
}`

type fakeCove struct {
	t  *testing.T
	mu sync.Mutex
	// videos by id, as GET by id returns them; order is creation order.
	videos map[int]json.RawMessage
	order  []int
	// failGet makes GET of that id answer 500.
	failGet  map[int]bool
	getDelay func(id int) time.Duration
	inFlight atomic.Int32
	maxIn    atomic.Int32
	finds    []string
	searches []string
	deleted  []string
	groups   [][]int
	jobPolls int
	jobFails bool
}

func newFake(t *testing.T) (*fakeCove, *Server) {
	f := &fakeCove{t: t, videos: map[int]json.RawMessage{}, failGet: map[int]bool{}}
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	s := New(Options{URL: srv.URL, APIToken: "tok"})
	s.poll = time.Millisecond
	return f, s
}

func (f *fakeCove) add(id int, body string) {
	f.videos[id] = json.RawMessage(body)
	f.order = append(f.order, id)
}

func (f *fakeCove) addPlain(n int) {
	for i := 1; i <= n; i++ {
		f.add(i, fmt.Sprintf(`{"id":%d,"title":"v%d","primaryFileId":%d,"files":[{"id":%d,"path":"/m/%d.mp4","basename":"%d.mp4","duration":10,"size":100,"fingerprints":[{"type":"oshash","value":"%016x"}]}]}`, i, i, 1000+i, 1000+i, i, i, i))
	}
}

func problem(w http.ResponseWriter, status int, title string) {
	w.Header().Set("Content-Type", "application/problem+json")
	w.WriteHeader(status)
	_, _ = fmt.Fprintf(w, `{"title":%q,"status":%d}`, title, status)
}

func (f *fakeCove) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get("Authorization") != "Bearer tok" {
		w.WriteHeader(401)
		_, _ = w.Write([]byte(`{"code":"UNAUTHORIZED","message":"Authentication required."}`))
		return
	}
	body, _ := io.ReadAll(r.Body)
	p := r.URL.Path
	switch {
	case p == "/api/system/status":
		_, _ = w.Write([]byte(`{"version":"1.8.0","authEnabled":true,"migrationRequired":false}`))
	case p == "/api/system/stats":
		_, _ = w.Write([]byte(`{"videoCount":3,"textCount":1,"performerCount":4,"studioCount":5,"tagCount":6,"videoFileSize":7000,"totalFileSize":8000,"videoDuration":60.5}`))
	case p == "/api/system/config":
		_, _ = w.Write([]byte(`{"scraping":{"metadataServers":[{"endpoint":"https://stashdb.org/graphql","name":"StashDB","apiKey":"secret"}]}}`))
	case p == "/api/videos/find" && r.Method == http.MethodPost:
		f.find(w, body)
	case p == "/api/videos/duplicate-searches" && r.Method == http.MethodPost:
		f.mu.Lock()
		f.searches = append(f.searches, string(body))
		f.mu.Unlock()
		_, _ = w.Write([]byte(`{"searchId":"5d1c0c9e-0000-4000-8000-000000000001","jobId":"job-1","candidateCount":0}`))
	case strings.HasPrefix(p, "/api/jobs/"):
		f.mu.Lock()
		f.jobPolls++
		polls := f.jobPolls
		f.mu.Unlock()
		switch {
		case polls < 3:
			_, _ = w.Write([]byte(`{"id":"job-1","type":"duplicate-search","status":"running","progress":0.5}`))
		case f.jobFails:
			_, _ = w.Write([]byte(`{"id":"job-1","type":"duplicate-search","status":"failed","error":"boom"}`))
		default:
			_, _ = w.Write([]byte(`{"id":"job-1","type":"duplicate-search","status":"completed","progress":1}`))
		}
	case strings.HasSuffix(p, "/groups"):
		f.writeGroups(w)
	case strings.HasPrefix(p, "/api/videos/duplicate-searches/") && r.Method == http.MethodDelete:
		f.mu.Lock()
		f.deleted = append(f.deleted, strings.TrimPrefix(p, "/api/videos/duplicate-searches/"))
		f.mu.Unlock()
		w.WriteHeader(204)
	case strings.HasPrefix(p, "/api/videos/") && r.Method == http.MethodGet:
		id, err := strconv.Atoi(strings.TrimPrefix(p, "/api/videos/"))
		if err != nil {
			problem(w, 400, "Bad Request")
			return
		}
		f.get(w, id)
	default:
		f.t.Errorf("unexpected %s %s", r.Method, p)
		w.WriteHeader(404)
	}
}

func (f *fakeCove) get(w http.ResponseWriter, id int) {
	n := f.inFlight.Add(1)
	defer f.inFlight.Add(-1)
	for {
		m := f.maxIn.Load()
		if n <= m || f.maxIn.CompareAndSwap(m, n) {
			break
		}
	}
	if f.getDelay != nil {
		time.Sleep(f.getDelay(id))
	}
	if f.failGet[id] {
		w.WriteHeader(500)
		_, _ = w.Write([]byte(`{"message":"database on fire"}`))
		return
	}
	f.mu.Lock()
	v, ok := f.videos[id]
	f.mu.Unlock()
	if !ok {
		problem(w, 404, "Not Found")
		return
	}
	_, _ = w.Write(v)
}

// listed is a video as a list carries it: no fingerprints.
func listed(raw json.RawMessage) map[string]any {
	var v map[string]any
	_ = json.Unmarshal(raw, &v)
	if files, ok := v["files"].([]any); ok {
		for _, f := range files {
			f.(map[string]any)["fingerprints"] = []any{}
		}
	}
	return v
}

func (f *fakeCove) find(w http.ResponseWriter, body []byte) {
	f.mu.Lock()
	f.finds = append(f.finds, string(body))
	f.mu.Unlock()
	var q struct {
		FindFilter struct{ Page, PerPage int } `json:"findFilter"`
	}
	_ = json.Unmarshal(body, &q)
	from := (q.FindFilter.Page - 1) * q.FindFilter.PerPage
	items := []any{}
	for i := from; i < len(f.order) && i < from+q.FindFilter.PerPage; i++ {
		items = append(items, listed(f.videos[f.order[i]]))
	}
	_ = json.NewEncoder(w).Encode(map[string]any{"items": items, "totalCount": len(f.order), "page": q.FindFilter.Page, "perPage": q.FindFilter.PerPage})
}

func (f *fakeCove) writeGroups(w http.ResponseWriter) {
	items := []any{}
	for i, g := range f.groups {
		vs := []any{}
		for _, id := range g {
			if raw, ok := f.videos[id]; ok {
				vs = append(vs, listed(raw))
			} else {
				vs = append(vs, map[string]any{"id": id, "files": []any{}})
			}
		}
		items = append(items, map[string]any{"id": i + 1, "position": i, "status": "pending", "videos": vs, "keepVideoIds": []int{g[0]}})
	}
	_ = json.NewEncoder(w).Encode(map[string]any{"items": items, "totalCount": len(items)})
}

func TestItIsAServerThatOnlySyncsInFull(t *testing.T) {
	var s server.Server = New(Options{URL: "http://cove.invalid"})
	fo, ok := s.(server.FullSyncOnly)
	if !ok || !strings.Contains(fo.FullSyncOnly(), "file move") {
		t.Fatalf("FullSyncOnly = %v", ok)
	}
}

func TestFindSceneMapsAVideoPrimaryFirst(t *testing.T) {
	f, s := newFake(t)
	f.add(5, video5)
	sc, found, err := s.FindScene(context.Background(), "5")
	if err != nil || !found {
		t.Fatalf("FindScene: %v %v", found, err)
	}
	if got := []string{sc.Files[0].ID, sc.Files[1].ID}; !reflect.DeepEqual(got, []string{"7", "5"}) {
		t.Errorf("file order = %v, want the primary (7) first", got)
	}
	want := stash.Scene{
		ID: "5", Title: "Keeper", Code: "AB-1", Date: "2024-03-01", Details: "d",
		URLs: []string{"https://example.test/5"}, Organized: true,
		Studio:     &stash.Studio{ID: "3", Name: "Studio Three"},
		Tags:       []stash.Tag{{ID: "2", Name: "tagged"}},
		Performers: []stash.Performer{{ID: "4", Name: "Ann", Disambiguation: "II"}},
		StashIDs:   []stash.StashID{{Endpoint: "https://stashdb.org/graphql", ID: "abc-123"}},
		Captions:   []stash.Caption{{LanguageCode: "en", CaptionType: "srt"}},
		Files: []stash.File{
			{ID: "7", Basename: "orig.mp4", Path: "/media/b/orig.mp4", Size: 5000000, Format: "mp4",
				Width: 1920, Height: 1080, Duration: 20, VideoCodec: "h264", AudioCodec: "aac", FrameRate: 25, BitRate: 2000000,
				Fingerprints: []stash.Fingerprint{{Type: "oshash", Value: "bbbb000011112222"}, {Type: "md5", Value: "0123456789abcdef0123456789abcdef"}, {Type: "phash", Value: "8aba5f5f05a0a5a4"}}},
			{ID: "5", Basename: "orig.mp4", Path: "/media/a/orig.mp4", Size: 2250000, Format: "mp4",
				Width: 1280, Height: 720, Duration: 20.015, VideoCodec: "h264", AudioCodec: "aac", FrameRate: 25, BitRate: 900000,
				Fingerprints: []stash.Fingerprint{{Type: "oshash", Value: "aaaa000011112222"}, {Type: "phash", Value: "8aba5f5f05a0a5a5"}}},
		},
	}
	if !reflect.DeepEqual(*sc, want) {
		t.Errorf("scene =\n%+v\nwant\n%+v", *sc, want)
	}
	if _, ok := sc.Files[1].Fingerprint("md5"); ok {
		t.Error("a file Cove gave no md5 must have none, not an empty one")
	}
}

func TestFindSceneNotFound(t *testing.T) {
	_, s := newFake(t)
	for _, id := range []string{"99", "not-a-number"} {
		sc, found, err := s.FindScene(context.Background(), id)
		if err != nil || found || sc != nil {
			t.Errorf("FindScene(%q) = %v %v %v, want not found", id, sc, found, err)
		}
	}
}

func TestFindScenesReadsEachVideoInOrderAndBounded(t *testing.T) {
	f, s := newFake(t)
	f.addPlain(60)
	f.getDelay = func(id int) time.Duration { return time.Duration((id*7)%5) * time.Millisecond }
	scenes, total, err := s.FindScenes(context.Background(), stash.SceneFilter{}, 2, 25)
	if err != nil {
		t.Fatal(err)
	}
	if total != 60 || len(scenes) != 25 {
		t.Fatalf("total %d, %d scenes", total, len(scenes))
	}
	for i, sc := range scenes {
		if want := strconv.Itoa(26 + i); sc.ID != want {
			t.Fatalf("scene %d is %s, want %s", i, sc.ID, want)
		}
		if _, ok := sc.Files[0].Fingerprint("oshash"); !ok {
			t.Fatalf("scene %s has no fingerprint: it was not read by id", sc.ID)
		}
	}
	if m := f.maxIn.Load(); m > 8 || m < 2 {
		t.Errorf("max concurrent GETs = %d, want 2..8", m)
	}
}

func TestFindScenesSurfacesAFailedRead(t *testing.T) {
	f, s := newFake(t)
	f.addPlain(30)
	f.failGet[17] = true
	_, _, err := s.FindScenes(context.Background(), stash.SceneFilter{}, 1, 30)
	if err == nil || !strings.Contains(err.Error(), "video 17") || !strings.Contains(err.Error(), "database on fire") {
		t.Errorf("err = %v, want video 17's failure", err)
	}
}

func TestFindScenesSkipsAVideoDeletedSinceTheList(t *testing.T) {
	f, s := newFake(t)
	f.addPlain(3)
	f.order = append(f.order, 77) // listed, then gone
	f.videos[77] = json.RawMessage(`{"id":77}`)
	f.getDelay = func(id int) time.Duration {
		if id == 77 {
			f.mu.Lock()
			delete(f.videos, 77)
			f.mu.Unlock()
		}
		return 0
	}
	scenes, total, err := s.FindScenes(context.Background(), stash.SceneFilter{}, 1, 10)
	if err != nil || total != 4 || len(scenes) != 3 {
		t.Errorf("got %d scenes of %d, err %v; want 3 of 4", len(scenes), total, err)
	}
}

func TestFindScenesSplitsAPageCoveWillNotServeWhole(t *testing.T) {
	f, s := newFake(t)
	f.addPlain(1600)
	scenes, total, err := s.FindScenes(context.Background(), stash.SceneFilter{}, 2, 1500)
	if err != nil {
		t.Fatal(err)
	}
	if total != 1600 || len(scenes) != 100 || scenes[0].ID != "1501" {
		t.Fatalf("got %d scenes from %s of %d", len(scenes), scenes[0].ID, total)
	}
	if len(f.finds) != 1 || !strings.Contains(f.finds[0], `"page":3,"perPage":750`) {
		t.Errorf("finds = %v, want page 3 of 750", f.finds)
	}

	f.finds = nil
	scenes, _, err = s.FindScenes(context.Background(), stash.SceneFilter{}, 1, 1500)
	if err != nil || len(scenes) != 1500 || scenes[1499].ID != "1500" {
		t.Fatalf("first page: %d scenes, err %v", len(scenes), err)
	}
	if len(f.finds) != 2 {
		t.Errorf("finds = %d, want two sub-pages", len(f.finds))
	}
}

func TestFindScenesRefusesAPageThatSplitsBadly(t *testing.T) {
	f, s := newFake(t)
	f.addPlain(1)
	if _, _, err := s.FindScenes(context.Background(), stash.SceneFilter{}, 1, 1999); err == nil {
		t.Error("per-page 1999 would be read one video per list call")
	}
	if len(f.finds) != 0 {
		t.Errorf("finds = %d", len(f.finds))
	}
}

func TestFindTag(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if r.URL.Path != "/api/tags/find" {
			w.WriteHeader(404)
			return
		}
		switch {
		case strings.Contains(string(body), `"name":"Quarantine"`):
			_, _ = w.Write([]byte(`{"totalCount":2,"items":[{"id":3,"name":"quarantine old"},{"id":9,"name":"quarantine","aliases":[]}]}`))
		case strings.Contains(string(body), `"aliasesCriterion"`):
			_, _ = w.Write([]byte(`{"totalCount":1,"items":[{"id":4,"name":"x","aliases":["Old Name"]}]}`))
		default:
			_, _ = w.Write([]byte(`{"totalCount":0,"items":[]}`))
		}
	}))
	defer srv.Close()
	s := New(Options{URL: srv.URL})
	ctx := context.Background()
	if id, ok, err := s.FindTag(ctx, "Quarantine"); err != nil || !ok || id != "9" {
		t.Errorf("FindTag = %q %v %v, want 9 (case-insensitive exact)", id, ok, err)
	}
	if id, ok, err := s.FindTag(ctx, "missing"); err != nil || ok || id != "" {
		t.Errorf("FindTag(missing) = %q %v %v", id, ok, err)
	}
	if id, ok, err := s.FindTagByAlias(ctx, "old name"); err != nil || !ok || id != "4" {
		t.Errorf("FindTagByAlias = %q %v %v", id, ok, err)
	}
}

func TestFindScenesFilters(t *testing.T) {
	f, s := newFake(t)
	f.addPlain(1)
	yes := true
	if _, _, err := s.FindScenes(context.Background(), stash.SceneFilter{PathContains: "/m/1", HasStashID: &yes}, 1, 10); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(f.finds[0], `"pathCriterion":{"value":"/m/1","modifier":"includes"}`) ||
		!strings.Contains(f.finds[0], `"remoteIdCountCriterion":{"value":0,"modifier":"greaterThan"}`) {
		t.Errorf("find body = %s", f.finds[0])
	}
	for _, bad := range []stash.SceneFilter{
		{UpdatedAfter: "2026-01-01T00:00:00Z"},
		{TagNames: []string{"x"}},
		{MultiFile: &yes},
		{PerformerName: "Ann"},
	} {
		if _, _, err := s.FindScenes(context.Background(), bad, 1, 10); err == nil {
			t.Errorf("filter %+v was accepted; an ignored filter would match everything", bad)
		}
	}
	if len(f.finds) != 1 {
		t.Errorf("a refused filter still asked Cove: %d finds", len(f.finds))
	}
}

func TestFindDuplicateScenes(t *testing.T) {
	f, s := newFake(t)
	f.addPlain(4)
	f.add(5, video5)
	f.groups = [][]int{{1, 5}, {3, 404}, {2, 4}}
	groups, err := s.FindDuplicateScenes(context.Background(), 4, 1)
	if err != nil {
		t.Fatal(err)
	}
	var got [][]string
	for _, g := range groups {
		var ids []string
		for _, sc := range g {
			ids = append(ids, sc.ID)
		}
		got = append(got, ids)
	}
	if want := [][]string{{"1", "5"}, {"2", "4"}}; !reflect.DeepEqual(got, want) {
		t.Errorf("groups = %v, want %v (a group left with one live video is dropped)", got, want)
	}
	if groups[0][1].Files[0].ID != "7" {
		t.Error("duplicate scenes are not read in full")
	}
	if len(f.searches) != 1 || f.searches[0] != `{"matchType":"phash","distance":4,"durationDiff":1}` {
		t.Errorf("search = %v", f.searches)
	}
	if _, err := s.FindDuplicateScenes(context.Background(), 0, 0); err != nil {
		t.Fatal(err)
	}
	if f.searches[1] != `{"matchType":"phash","distance":0,"durationDiff":1e-9}` {
		t.Errorf("a strict duration was sent as %s; cove-go drops a zero", f.searches[1])
	}
	if f.jobPolls < 3 {
		t.Errorf("job polled %d times, want it waited for", f.jobPolls)
	}
	if len(f.deleted) != 2 {
		t.Errorf("searches not deleted: %v", f.deleted)
	}
}

func TestFindDuplicateScenesDeletesAFailedSearch(t *testing.T) {
	f, s := newFake(t)
	f.jobFails = true
	_, err := s.FindDuplicateScenes(context.Background(), 4, 1)
	if err == nil || !strings.Contains(err.Error(), "boom") {
		t.Errorf("err = %v", err)
	}
	if len(f.deleted) != 1 {
		t.Errorf("search not deleted after a failure: %v", f.deleted)
	}
}

func TestFindDuplicateScenesRefusesDistancesCoveCaps(t *testing.T) {
	f, s := newFake(t)
	for _, d := range []int{17, -1} {
		_, err := s.FindDuplicateScenes(context.Background(), d, 1)
		if err == nil || !strings.Contains(err.Error(), "16") {
			t.Errorf("distance %d: err = %v", d, err)
		}
	}
	if len(f.searches) != 0 {
		t.Error("a refused distance still started a search")
	}
}

func TestVersionStatsAndBoxes(t *testing.T) {
	_, s := newFake(t)
	ctx := context.Background()
	if v, err := s.Version(ctx); err != nil || v != "cove 1.8.0" {
		t.Errorf("Version = %q %v", v, err)
	}
	st, err := s.LibraryStats(ctx)
	want := stash.LibraryStats{SceneCount: 3, ScenesSize: 7000, ScenesDuration: 60.5, PerformerCount: 4, StudioCount: 5, TagCount: 6}
	if err != nil || st != want {
		t.Errorf("LibraryStats = %+v %v", st, err)
	}
	boxes, err := s.StashBoxes(ctx)
	if err != nil || !reflect.DeepEqual(boxes, []stash.StashBox{{Endpoint: "https://stashdb.org/graphql", Name: "StashDB"}}) {
		t.Errorf("StashBoxes = %v %v", boxes, err)
	}
}

func TestWritesAreNotSupportedYet(t *testing.T) {
	s := New(Options{URL: "http://cove.invalid"})
	ctx := context.Background()
	errs := []error{
		s.MoveFiles(ctx, []string{"1"}, stash.MoveTarget{}),
		s.DeleteFiles(ctx, "1"),
		s.MergeScenes(ctx, "1", []string{"2"}, nil, stash.MergeOptions{}),
		s.SetPrimaryFile(ctx, "1", "2"),
		s.UpdateScene(ctx, stash.SceneUpdate{}),
		s.ClearSceneFields(ctx, "1"),
		s.AddSceneTags(ctx, []string{"1"}, "1"),
		s.RemoveSceneTags(ctx, []string{"1"}, "1"),
	}
	_, err := s.EnsureTag(ctx, "x")
	errs = append(errs, err)
	_, err = s.ScrapeMultiScenes(ctx, "e", nil)
	errs = append(errs, err)
	_, _, err = s.ScrapeSceneURL(ctx, "u")
	errs = append(errs, err)
	_, err = s.MetadataIdentify(ctx, stash.IdentifyOptions{})
	errs = append(errs, err)
	_, err = s.MetadataGenerate(ctx, stash.GenerateOptions{})
	errs = append(errs, err)
	_, _, err = s.FindJob(ctx, "1")
	errs = append(errs, err)
	_, err = s.DownloadVerifiedBackup(ctx, stash.BackupOptions{}, t.TempDir())
	errs = append(errs, err)
	_, err = s.RunPluginOperation(ctx, "p", nil)
	errs = append(errs, err)
	_, _, err = s.FindPerformers(ctx, stash.PerformerFilter{}, 1, 10)
	errs = append(errs, err)
	_, _, err = s.Studios(ctx, 1, 10)
	errs = append(errs, err)
	for i, err := range errs {
		if !errors.Is(err, ErrNotSupported) || !strings.HasPrefix(err.Error(), "cove: ") || !strings.HasSuffix(err.Error(), " is not supported yet") {
			t.Errorf("call %d: err = %v", i, err)
		}
	}
}

func TestLoginIsUsedWhenAUsernameIsSet(t *testing.T) {
	var logins atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/auth/login" {
			logins.Add(1)
			_, _ = w.Write([]byte(`{"token":"session"}`))
			return
		}
		if r.Header.Get("Authorization") != "Bearer session" {
			w.WriteHeader(401)
			return
		}
		_, _ = w.Write([]byte(`{"videoCount":1}`))
	}))
	defer srv.Close()
	s := New(Options{URL: srv.URL, Username: "admin", Password: "pw", APIToken: "ignored", Timeout: 5 * time.Second})
	if _, err := s.LibraryStats(context.Background()); err != nil || logins.Load() == 0 {
		t.Errorf("stats: %v, logins %d", err, logins.Load())
	}
}
