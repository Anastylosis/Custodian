package organize

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path"
	"strings"
	"sync"
	"testing"

	"github.com/Anastylosis/Custodian/internal/ledger"
	"github.com/Anastylosis/Custodian/internal/vfs"
	stash "github.com/Anastylosis/stash-go"
)

// liveStash answers findScene and moveFiles, and moves the videos on disk too.
type liveStash struct {
	mu     sync.Mutex
	scenes map[string]stash.Scene
	disk   *vfs.Mem
	moves  int
}

func newLiveStash(t *testing.T, disk *vfs.Mem, scenes ...stash.Scene) (*liveStash, *stash.Client) {
	t.Helper()
	f := &liveStash{scenes: map[string]stash.Scene{}, disk: disk}
	for _, sc := range scenes {
		f.scenes[sc.ID] = sc
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Query     string         `json:"query"`
			Variables map[string]any `json:"variables"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		f.mu.Lock()
		defer f.mu.Unlock()
		var data any
		if strings.Contains(req.Query, "moveFiles(input:") {
			f.moves++
			in, _ := req.Variables["input"].(map[string]any)
			ids, _ := in["ids"].([]any)
			folder, _ := in["destination_folder"].(string)
			base, _ := in["destination_basename"].(string)
			for id, sc := range f.scenes {
				for i := range sc.Files {
					if len(ids) == 1 && sc.Files[i].ID == ids[0] {
						to := path.Join(folder, base)
						_ = disk.Rename(r.Context(), sc.Files[i].Path, to)
						sc.Files[i].Path, sc.Files[i].Basename = to, base
						f.scenes[id] = sc
					}
				}
			}
			data = map[string]any{"moveFiles": true}
		} else {
			id, _ := req.Variables["id"].(string)
			var one any
			if sc, ok := f.scenes[id]; ok {
				one = sc
			}
			data = map[string]any{"findScene": one}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"data": data})
	}))
	t.Cleanup(srv.Close)
	return f, stash.NewClient(srv.URL)
}

func fileWorld(t *testing.T) (*liveStash, *stash.Client, *ledger.Ledger, *vfs.Mem, *ApplyPlan) {
	t.Helper()
	disk := vfs.NewMem("/in/a.mp4", "/in/a.en.srt", "/in/b.mp4", "/in/c.mp4")
	var scenes []stash.Scene
	plan := &ApplyPlan{}
	for i, n := range []string{"a", "b", "c"} {
		id := string(rune('1' + i))
		scenes = append(scenes, stash.Scene{ID: id, Title: "Market Day " + n,
			Files: []stash.File{{ID: "f" + id, Path: "/in/" + n + ".mp4", Basename: n + ".mp4", Size: 10}}})
		plan.Moves = append(plan.Moves, Entry{SceneID: id, FileID: "f" + id, CurrentPath: "/in/" + n + ".mp4", TargetPath: "/data/Market " + n + ".mp4", Size: 10, Status: "move"})
	}
	f, c := newLiveStash(t, disk, scenes...)
	return f, c, newTestLedger(t), disk, plan
}

func TestFileDoesWhatWasApproved(t *testing.T) {
	f, c, l, disk, plan := fileWorld(t)
	ctx := context.Background()
	previews, err := Preview(ctx, c, l, plan, testMover(t, disk))
	if err != nil || len(previews) != 3 || len(previews[0].Sidecars) != 1 || f.moves != 0 {
		t.Fatalf("%v %+v", err, previews)
	}
	approved := map[string]string{}
	for _, p := range previews[:2] {
		approved[p.FileID] = p.Plan
	}
	// b got another title since.
	f.mu.Lock()
	b := f.scenes["2"]
	b.Title = "Night Market"
	f.scenes["2"] = b
	f.mu.Unlock()

	n := 0
	rep, err := Execute(ctx, c, l, plan, testMover(t, disk), Options{Commit: true, Approved: approved, Each: func() { n++ }})
	if err != nil {
		t.Fatal(err)
	}
	if n != 2 || len(rep.Files) != 2 || rep.Files[0].Outcome != "moved" || rep.Files[1].Outcome != "changed" || f.moves != 1 || rep.SidecarsMoved != 1 {
		t.Errorf("%d %+v", f.moves, rep)
	}
	for p, want := range map[string]bool{"/data/Market a.mp4": true, "/data/Market a.en.srt": true, "/in/b.mp4": true, "/in/c.mp4": true} {
		if ok, _ := disk.Exists(ctx, p); ok != want {
			t.Errorf("%s: %v", p, ok)
		}
	}
}

func TestFilePreviewSaysWhatIsInTheWay(t *testing.T) {
	f, c, l, disk, plan := fileWorld(t)
	f.mu.Lock()
	a, b := f.scenes["1"], f.scenes["2"]
	a.Files = []stash.File{{ID: "f1", Path: "/else/a.mp4", Size: 10}}
	b.Files = []stash.File{{ID: "f9", Path: "/in/b.mp4", Size: 10}}
	f.scenes["1"], f.scenes["2"] = a, b
	delete(f.scenes, "3")
	f.mu.Unlock()
	previews, err := Preview(context.Background(), c, l, plan, testMover(t, disk))
	if err != nil {
		t.Fatal(err)
	}
	for i, want := range []string{"moved since the last sync, to /else/a.mp4", "another file", "gone from the server"} {
		if previews[i].Plan != "" || !strings.Contains(previews[i].Blocked, want) {
			t.Errorf("%+v, want %q", previews[i], want)
		}
	}
}
