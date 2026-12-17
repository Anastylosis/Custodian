package organize

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Anastylosis/Custodian/internal/ledger"
	"github.com/Anastylosis/Custodian/internal/vfs"
	stash "github.com/Anastylosis/stash-go"
)

// stashThatDoes answers moveFiles with success after running onMove.
func stashThatDoes(t *testing.T, onMove func(folder, base string)) *stash.Client {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Query     string         `json:"query"`
			Variables map[string]any `json:"variables"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		w.Header().Set("Content-Type", "application/json")
		if strings.Contains(req.Query, "moveFiles(input:") {
			in, _ := req.Variables["input"].(map[string]any)
			f, _ := in["destination_folder"].(string)
			b, _ := in["destination_basename"].(string)
			onMove(f, b)
			_, _ = io.WriteString(w, `{"data":{"moveFiles":true}}`)
			return
		}
		_, _ = io.WriteString(w, `{"data":{}}`)
	}))
	t.Cleanup(srv.Close)
	return stash.NewClient(srv.URL)
}

func TestExecuteKeepsARowWhoseFolderListsNothing(t *testing.T) {
	l := newTestLedger(t)
	seedScan(t, l, []stash.Scene{{ID: "1", Files: []stash.File{file("f1", "/incoming/a.mp4", "a.mp4", 1080)}}})
	fs := vfs.NewMem("/incoming/a.mp4", "/incoming/a.en.srt")
	client := stashThatDoes(t, func(_, _ string) {
		for p := range fs.Files { // share unmounted: mount point lists nothing
			delete(fs.Files, p)
		}
	})
	mv := testMover(t, fs)
	rep, err := Execute(context.Background(), client, l, manyPlan("/incoming/a.mp4"), mv, Options{Commit: true})
	if err != nil {
		t.Fatal(err)
	}
	all, _ := ForgetPending(context.Background(), l, false)
	t.Logf("moved=%d skipped=%d failed=%d notes=%q pending=%v", rep.SidecarsMoved, rep.SidecarsSkipped, rep.SidecarsFailed, rep.SidecarNotes, all)
	if len(all) == 0 {
		t.Errorf("row cleared although the subtitle's folder lists nothing (share not mounted)")
	}
}

func TestCaseOnlyRenameStillRenamesTheSubtitle(t *testing.T) {
	l := newTestLedger(t)
	seedScan(t, l, []stash.Scene{{ID: "1", Files: []stash.File{file("f1", "/d/a.mp4", "a.mp4", 1080)}}})
	fs := vfs.NewMem("/d/a.mp4", "/d/a.en.srt")
	fs.FailRename["/d/a.en.srt"] = errors.New("input/output error")
	client := stashThatDoes(t, func(folder, base string) {
		delete(fs.Files, "/d/a.mp4")
		fs.Files[folder+"/"+base] = true
	})
	mv := testMover(t, fs)
	plan := &ApplyPlan{Renames: []Entry{{SceneID: "1", FileID: "f1", CurrentPath: "/d/a.mp4", TargetPath: "/d/A.mp4", Status: "rename"}}}
	rep, err := Execute(context.Background(), client, l, plan, mv, Options{Commit: true})
	if err != nil {
		t.Fatal(err)
	}
	before, _ := l.PendingSidecars(context.Background())
	delete(fs.FailRename, "/d/a.en.srt") // the share recovers
	if _, err := RetryPending(context.Background(), l, mv, true, rep.RunID); err != nil {
		t.Fatal(err)
	}
	after, _ := l.PendingSidecars(context.Background())
	t.Logf("pending before retry=%d after=%d files=%v", len(before), len(after), fs.Sorted())
	if len(before) == 1 && len(after) == 0 && fs.Files["/d/a.en.srt"] && !fs.Files["/d/A.en.srt"] {
		t.Errorf("row dropped as 'beside the video' though the subtitle was never renamed to A.en.srt (case-sensitive share)")
	}
}

func TestAFailedSubtitleIsTrackedEvenIfItsRowWasDropped(t *testing.T) {
	ctx := context.Background()
	l := newTestLedger(t)
	seedScan(t, l, []stash.Scene{{ID: "1", Files: []stash.File{file("f1", "/incoming/a.mp4", "a.mp4", 1080)}}})
	fs := vfs.NewMem("/incoming/a.mp4", "/incoming/a.en.srt")
	mv := testMover(t, fs)
	// Run A: pend() before moveFiles.
	if err := l.AddPendingSidecar(ctx, ledger.PendingSidecar{FileID: "f1", Src: "/incoming/a.en.srt", Suffix: ".en.srt"}); err != nil {
		t.Fatal(err)
	}
	// Run B: RetryPending while A's moveFiles is in flight.
	if _, err := RetryPending(ctx, l, mv, true, 0); err != nil {
		t.Fatal(err)
	}
	// Run A: moveFiles lands, recordPath, subtitle move fails -> NotePendingSidecar.
	_ = l.SetFilePath(ctx, "f1", "/data/P/a.mp4")
	_ = l.NotePendingSidecar(ctx, ledger.PendingSidecar{FileID: "f1", Src: "/incoming/a.en.srt", Suffix: ".en.srt", Note: "input/output error"})
	p, _ := l.PendingSidecars(ctx)
	if len(p) == 0 {
		t.Errorf("failed subtitle untracked: B dropped A's in-flight row and NotePendingSidecar is UPDATE-only")
	}
}

func TestGoneRowsAreCounted(t *testing.T) {
	ctx := context.Background()
	l := newTestLedger(t)
	seedScan(t, l, []stash.Scene{{ID: "1", Files: []stash.File{file("f1", "/d/a.mp4", "a.mp4", 1080)}}})
	if err := l.AddPendingSidecar(ctx, ledger.PendingSidecar{FileID: "f-gone", Src: "/x/b.en.srt", Suffix: ".en.srt"}); err != nil {
		t.Fatal(err)
	}
	rep, err := RetryPending(ctx, l, testMover(t, vfs.NewMem("/d/a.mp4")), true, 0)
	if err != nil {
		t.Fatal(err)
	}
	left, _ := ForgetPending(ctx, l, false)
	n := rep.SidecarsMoved + rep.SidecarsSkipped + rep.SidecarsFailed + rep.SidecarsDropped
	t.Logf("n=%d notes=%q left=%d", n, rep.SidecarNotes, len(left))
	if len(left) == 0 && n == 0 && len(rep.SidecarNotes) > 0 {
		t.Errorf("row dropped, note produced, but counts are 0: the CLI prints nothing")
	}
}
