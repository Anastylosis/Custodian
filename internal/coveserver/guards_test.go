package coveserver

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/Anastylosis/Custodian/internal/pathmap"
	"github.com/Anastylosis/Custodian/internal/sidecar"
	cove "github.com/Anastylosis/cove-go"
	stash "github.com/Anastylosis/stash-go"
)

func stashMergeOptions() stash.MergeOptions {
	return stash.MergeOptions{PlayHistory: true, OHistory: true}
}

// guardCove: keeper /media/a/clip.mp4 (no subtitle), quarantine /media/q
// holding the loser's clip.en.srt as a text, and nVideos videos in /media/q,
// the first with an unscanned caption. moved answers every files/move.
type guardCove struct {
	mu      sync.Mutex
	moved   int
	nVideos int
	gets    int
	deletes [][]int
}

func (rc *guardCove) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	rc.mu.Lock()
	defer rc.mu.Unlock()
	body, _ := io.ReadAll(r.Body)
	out := func(v any) { _ = json.NewEncoder(w).Encode(v) }
	qVideo := func(i int) cove.Video {
		return cove.Video{ID: 100 + i, Files: []cove.VideoFile{{ID: 1000 + i, Path: fmt.Sprintf("/media/q/v%03d.mp4", i), Basename: fmt.Sprintf("v%03d.mp4", i)}}}
	}
	switch p := r.URL.Path; {
	case p == "/api/metadata/library-folders":
		if r.URL.Query().Get("path") == "" {
			out([]cove.LibraryFolder{{Name: "media", Path: "/media"}})
			return
		}
		out([]cove.LibraryFolder{{Name: "a", Path: "/media/a"}, {Name: "q", Path: "/media/q"}})
	case p == "/api/videos/find":
		var items []cove.Video
		if strings.Contains(string(body), "/media/a/") {
			items = append(items, cove.Video{ID: 1, Files: []cove.VideoFile{{ID: 11, Path: "/media/a/clip.mp4", Basename: "clip.mp4"}}})
		}
		if strings.Contains(string(body), "/media/q/") {
			for i := range rc.nVideos {
				items = append(items, qVideo(i))
			}
		}
		out(map[string]any{"totalCount": len(items), "items": items})
	case strings.HasPrefix(p, "/api/videos/") && r.Method == http.MethodGet:
		rc.gets++
		var id int
		_, _ = fmt.Sscanf(strings.TrimPrefix(p, "/api/videos/"), "%d", &id)
		v := qVideo(id - 100)
		if id == 100 {
			v.Files[0].Captions = []cove.Caption{{ID: 1, Filename: "v000.en.srt"}}
		}
		pf := v.Files[0].ID
		v.PrimaryFileID = &pf
		out(v)
	case p == "/api/texts/find":
		var items []cove.Text
		if strings.Contains(string(body), "/media/q/") {
			items = append(items, cove.Text{ID: 5, Files: []cove.TextFile{{ID: 21, Path: "/media/q/clip.en.srt", Basename: "clip.en.srt"}}})
		}
		out(map[string]any{"totalCount": len(items), "items": items})
	case p == "/api/files/move":
		out(map[string]int{"moved": rc.moved, "total": 1})
	case p == "/api/files/delete":
		var in struct {
			FileIDs []int `json:"fileIds"`
		}
		_ = json.Unmarshal(body, &in)
		rc.deletes = append(rc.deletes, in.FileIDs)
		out(map[string]int{"deleted": len(in.FileIDs)})
	case strings.HasSuffix(p, "/rescan"):
		out(map[string]string{"jobId": "j"})
	case strings.HasPrefix(p, "/api/jobs/"):
		out(map[string]any{"id": "j", "status": "completed"})
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

func newGuardCove(t *testing.T, rc *guardCove) *Server {
	srv := httptest.NewServer(rc)
	t.Cleanup(srv.Close)
	s := New(Options{URL: srv.URL, APIToken: "tok"})
	s.poll = 0
	return s
}

// Cove's moved:0 is not taken for "the keeper has it" unless the keeper's
// folder shows the name: Retire must not delete the loser's only subtitle.
func TestRetireKeepsASubtitleCoveDidNotMove(t *testing.T) {
	rc := &guardCove{moved: 0}
	s := newGuardCove(t, rc)
	mp, err := pathmap.New(nil)
	if err != nil {
		t.Fatal(err)
	}
	mv, err := sidecar.NewMover(s.SidecarFS(), mp, nil)
	if err != nil {
		t.Fatal(err)
	}
	m := sidecar.PlannedMove{
		SrcStash: "/media/q/clip.en.srt", DstStash: "/media/a/clip.en.srt",
		SrcLocal: "/media/q/clip.en.srt", DstLocal: "/media/a/clip.en.srt", Suffix: ".en.srt",
	}
	if ok, _ := s.SidecarFS().Exists(context.Background(), m.DstLocal); ok {
		t.Fatal("setup: the keeper must not have the subtitle")
	}
	r := mv.Retire(context.Background(), []sidecar.PlannedMove{m})
	if len(rc.deletes) > 0 {
		t.Errorf("subtitle deleted (files/delete %v, Retire.Deleted %d) although Cove moved nothing and the keeper has no copy", rc.deletes, len(r.Deleted))
	}
}

// A caption-only subtitle is listed however many videos share its folder,
// and each video is read for its captions once.
func TestUnscannedCaptionIsListedInABigFolder(t *testing.T) {
	for _, n := range []int{200, 450} {
		rc := &guardCove{nVideos: n}
		s := newGuardCove(t, rc)
		es, err := s.SidecarFS().ReadDir(context.Background(), "/media/q")
		if err != nil {
			t.Fatal(err)
		}
		found := false
		for _, e := range es {
			found = found || e.Name == "v000.en.srt"
		}
		if !found {
			t.Errorf("%d videos in the folder: caption v000.en.srt not listed", n)
		}
		before := rc.gets
		if _, err := s.SidecarFS().ReadDir(context.Background(), "/media/q"); err != nil {
			t.Fatal(err)
		}
		if rc.gets != before {
			t.Errorf("a second listing read %d videos again", rc.gets-before)
		}
		s.Refresh()
		if _, err := s.SidecarFS().ReadDir(context.Background(), "/media/q"); err != nil {
			t.Fatal(err)
		}
		if rc.gets != before+n {
			t.Errorf("after Refresh %d of %d videos were read again", rc.gets-before, n)
		}
	}
}

// A backup Cove reports as one byte does not pass the gate.
func TestServerBackupRefusesATinyDump(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, `{"backupPath":"/backups/cove_backup_x_manual.sql","sizeBytes":1,"timestamp":"2026-12-17T18:50:21Z"}`)
	}))
	t.Cleanup(srv.Close)
	s := New(Options{URL: srv.URL, APIToken: "tok"})
	if _, err := s.ServerBackup(context.Background()); err == nil {
		t.Error("a 1-byte pg_dump was accepted as the backup that gates --commit")
	}
}

// A keeper with no tags (performers, urls, remote ids) is pinned to none, so
// Cove's merge does not union the losers' (quarantine tag included) onto it.
func TestMergePinsAKeepersEmptyLists(t *testing.T) {
	var mergeBody string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		pf := 11
		keeper := cove.Video{ID: 1, PrimaryFileID: &pf, URLs: []string{}, Files: []cove.VideoFile{{ID: 11, Path: "/media/a/clip.mp4", Basename: "clip.mp4"}}}
		switch r.URL.Path {
		case "/api/videos/merge":
			mergeBody = string(b)
			_ = json.NewEncoder(w).Encode(keeper)
		case "/api/videos/1":
			_ = json.NewEncoder(w).Encode(keeper)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)
	s := New(Options{URL: srv.URL, APIToken: "tok"})
	if err := s.MergeScenes(context.Background(), "1", []string{"2"}, nil, stashMergeOptions()); err != nil {
		t.Fatal(err)
	}
	for _, k := range []string{`"tagIds":[]`, `"performerIds":[]`, `"urls":[]`, `"remoteIds":[]`} {
		if !strings.Contains(mergeBody, k) {
			t.Errorf("merge request lacks %s, so Cove unions the losers' values onto the keeper: %s", k, mergeBody)
		}
	}
}
