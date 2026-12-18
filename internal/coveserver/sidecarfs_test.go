package coveserver

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"path"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/Anastylosis/Custodian/internal/vfs"
	cove "github.com/Anastylosis/cove-go"
)

// textCove is a Cove holding one video, its scanned sidecar (a text) and a
// caption no scan has seen, enough for the sidecar backend.
type textCove struct {
	mu       sync.Mutex
	video    string // the video file's path
	text     string // the text file's path
	caption  string // a caption's file name, with no text
	rescans  []string
	deletes  int
	textMove []string
}

func newTextCove(t *testing.T) (*textCove, *Server) {
	tc := &textCove{video: "/media/a/clip.mp4", text: "/media/a/clip.en.srt", caption: "clip.de.srt"}
	srv := httptest.NewServer(tc)
	t.Cleanup(srv.Close)
	s := New(Options{URL: srv.URL, APIToken: "tok"})
	s.poll = 0
	return tc, s
}

func (tc *textCove) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	tc.mu.Lock()
	defer tc.mu.Unlock()
	body, _ := io.ReadAll(r.Body)
	jsonOut := func(v any) { _ = json.NewEncoder(w).Encode(v) }
	file := cove.VideoFile{ID: 11, Path: tc.video, Basename: path.Base(tc.video), Size: 100}
	switch p := r.URL.Path; {
	case p == "/api/metadata/library-folders":
		if r.URL.Query().Get("path") == "" {
			jsonOut([]cove.LibraryFolder{{Name: "media", Path: "/media"}})
			return
		}
		jsonOut([]cove.LibraryFolder{{Name: "a", Path: "/media/a"}, {Name: "q", Path: "/media/q"}})
	case p == "/api/videos/find":
		var items []cove.Video
		if strings.Contains(string(body), path.Dir(tc.video)+"/") {
			items = append(items, cove.Video{ID: 1, Files: []cove.VideoFile{file}})
		}
		jsonOut(map[string]any{"totalCount": len(items), "items": items})
	case p == "/api/videos/1" && r.Method == http.MethodGet:
		file.Captions = []cove.Caption{{ID: 1, Filename: path.Base(tc.text)}, {ID: 2, Filename: tc.caption}}
		primary := 11
		jsonOut(cove.Video{ID: 1, Files: []cove.VideoFile{file}, PrimaryFileID: &primary})
	case p == "/api/texts/find":
		var items []cove.Text
		if tc.text != "" && strings.Contains(string(body), path.Dir(tc.text)+"/") {
			items = append(items, cove.Text{ID: 5, Files: []cove.TextFile{{ID: 21, Path: tc.text, Basename: path.Base(tc.text)}}})
		}
		jsonOut(map[string]any{"totalCount": len(items), "items": items})
	case p == "/api/files/move":
		var in struct {
			FileIDs         []int  `json:"fileIds"`
			DestinationPath string `json:"destinationPath"`
		}
		_ = json.Unmarshal(body, &in)
		if slices.Equal(in.FileIDs, []int{21}) {
			tc.text = path.Join(in.DestinationPath, path.Base(tc.text))
			tc.textMove = append(tc.textMove, in.DestinationPath)
		}
		jsonOut(map[string]int{"moved": 1, "total": 1})
	case p == "/api/texts/5/file":
		_, _ = io.WriteString(w, "1\n00:00:01,000 --> 00:00:02,000\nhello\n")
	case p == "/api/files/delete":
		tc.deletes++
		tc.text = ""
		jsonOut(map[string]int{"deleted": 1})
	case strings.HasSuffix(p, "/rescan"):
		tc.rescans = append(tc.rescans, p)
		jsonOut(map[string]string{"jobId": "j"})
	case strings.HasPrefix(p, "/api/jobs/"):
		jsonOut(map[string]any{"id": "j", "status": "completed"})
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

func TestSidecarFSListsVideosTextsAndUnscannedCaptions(t *testing.T) {
	_, s := newTextCove(t)
	es, err := s.SidecarFS().ReadDir(context.Background(), "/media/a")
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, e := range es {
		names = append(names, e.Name)
	}
	slices.Sort(names)
	if want := []string{"clip.de.srt", "clip.en.srt", "clip.mp4"}; !slices.Equal(names, want) {
		t.Errorf("names = %v, want %v", names, want)
	}
}

func TestSidecarFSMovesATextAndRescans(t *testing.T) {
	tc, s := newTextCove(t)
	fs := s.SidecarFS()
	ctx := context.Background()
	tc.video = "/media/q/clip.mp4" // the video went first, as apply moves it
	if err := fs.Rename(ctx, "/media/a/clip.en.srt", "/media/q/clip.en.srt"); err != nil {
		t.Fatal(err)
	}
	if tc.text != "/media/q/clip.en.srt" || len(tc.rescans) != 1 {
		t.Errorf("text at %s, rescans %v", tc.text, tc.rescans)
	}
	if err := fs.Rename(ctx, "/media/q/clip.en.srt", "/media/q/other.en.srt"); err == nil || !strings.Contains(err.Error(), "cannot rename") {
		t.Errorf("rename: %v", err)
	}
	if err := fs.Rename(ctx, "/media/q/clip.en.srt", "/tmp/clip.en.srt"); err == nil || !strings.Contains(err.Error(), "outside Cove's library") {
		t.Errorf("outside: %v", err)
	}
}

func TestSidecarFSLeavesACaptionItDoesNotKnowAsAText(t *testing.T) {
	tc, s := newTextCove(t)
	fs := s.SidecarFS()
	ctx := context.Background()
	err := fs.Rename(ctx, "/media/a/clip.de.srt", "/media/q/clip.de.srt")
	if !errors.Is(err, errNotText) || !strings.Contains(err.Error(), "scan its folder in Cove") {
		t.Errorf("rename = %v", err)
	}
	if err := fs.Remove(ctx, "/media/a/clip.de.srt"); !errors.Is(err, errNotText) {
		t.Errorf("remove = %v", err)
	}
	if err := fs.Remove(ctx, "/media/a/gone.srt"); !errors.Is(err, vfs.ErrNotExist) {
		t.Errorf("remove of nothing = %v", err)
	}
	if len(tc.textMove) != 0 || tc.deletes != 0 {
		t.Errorf("moves %v deletes %d", tc.textMove, tc.deletes)
	}
	if err := fs.Remove(ctx, "/media/a/clip.en.srt"); err != nil || tc.deletes != 1 {
		t.Errorf("remove of a text = %v, deletes %d", err, tc.deletes)
	}
}

func TestSidecarFSReadsATextThroughCove(t *testing.T) {
	_, s := newTextCove(t)
	fs := s.SidecarFS()
	ctx := context.Background()
	rc, err := fs.Open(ctx, "/media/a/clip.en.srt")
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(rc)
	_ = rc.Close()
	if !strings.Contains(string(b), "hello") {
		t.Errorf("read %q", b)
	}
	if _, err := fs.Open(ctx, "/media/a/clip.de.srt"); !errors.Is(err, errNotText) {
		t.Errorf("a caption with no text item: %v", err)
	}
	es, err := fs.ReadDir(ctx, "/media")
	if err != nil {
		t.Fatal(err)
	}
	var dirs []string
	for _, e := range es {
		if e.IsDir {
			dirs = append(dirs, e.Name)
		}
	}
	if !slices.Equal(dirs, []string{"a", "q"}) {
		t.Errorf("subfolders of /media = %v", dirs)
	}
}
