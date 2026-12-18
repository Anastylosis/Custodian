package organize

import (
	"context"
	"strings"
	"testing"

	"github.com/Anastylosis/Custodian/internal/ledger"
	"github.com/Anastylosis/Custodian/internal/pathmap"
	"github.com/Anastylosis/Custodian/internal/sidecar"
	"github.com/Anastylosis/Custodian/internal/vfs"
	stash "github.com/Anastylosis/stash-go"
)

func pendSidecar(t *testing.T, l *ledger.Ledger, fileID, src, suffix string) {
	t.Helper()
	if err := l.AddPendingSidecar(context.Background(), ledger.PendingSidecar{FileID: fileID, Src: src, Suffix: suffix}); err != nil {
		t.Fatal(err)
	}
}

func TestRetryPendingKeepsRowsWhileTheShareIsDown(t *testing.T) {
	l := newTestLedger(t)
	seedScan(t, l, []stash.Scene{{ID: "1", Files: []stash.File{file("f1", "/data/B/1.mp4", "1.mp4", 1080)}}})
	pendSidecar(t, l, "f1", "/incoming/1.en.srt", ".en.srt")
	fs := vfs.NewMem() // mount point present, share not mounted
	rep, err := RetryPending(context.Background(), l, testMover(t, fs), true, 0)
	if err != nil {
		t.Fatal(err)
	}
	pending, _ := l.PendingSidecars(context.Background())
	t.Logf("skipped=%d failed=%d notes=%q pending=%v", rep.SidecarsSkipped, rep.SidecarsFailed, rep.SidecarNotes, pending)
	if len(pending) == 0 {
		t.Errorf("pending row cleared while the library was not mounted")
	}
}

func TestRetryPendingWaitsForTheVideoAtItsPath(t *testing.T) {
	l := newTestLedger(t)
	seedScan(t, l, []stash.Scene{{ID: "1", Files: []stash.File{file("f1", "/data/B/1.mp4", "1.mp4", 1080)}}})
	pendSidecar(t, l, "f1", "/incoming/1.en.srt", ".en.srt")
	fs := vfs.NewMem("/quarantine/1.mp4", "/incoming/1.en.srt")
	if _, err := RetryPending(context.Background(), l, testMover(t, fs), true, 0); err != nil {
		t.Fatal(err)
	}
	pending, _ := l.PendingSidecars(context.Background())
	t.Logf("files=%v pending=%v", fs.Sorted(), pending)
	if fs.Files["/data/B/1.en.srt"] && !fs.Files["/data/B/1.mp4"] && len(pending) == 0 {
		t.Errorf("subtitle moved to /data/B beside no video and no longer tracked")
	}
}

func TestRetryPendingDoesNotCaptionAnotherVideo(t *testing.T) {
	l := newTestLedger(t)
	f1 := file("f1", "/data/B/1.mp4", "1.mp4", 1080)
	f1.Size = 4
	seedScan(t, l, []stash.Scene{{ID: "1", Files: []stash.File{f1}}})
	pendSidecar(t, l, "f1", "/incoming/1.en.srt", ".en.srt")
	fs := vfs.NewMem("/data/C/1.mp4", "/data/B/1.mp4", "/incoming/1.en.srt")
	fs.Contents = map[string]string{"/data/C/1.mp4": "f1f1", "/data/B/1.mp4": "another video"}
	if _, err := RetryPending(context.Background(), l, testMover(t, fs), true, 0); err != nil {
		t.Fatal(err)
	}
	if fs.Files["/data/B/1.en.srt"] {
		t.Error("f1's subtitle captioned the video now at its stale path")
	}
}

func TestFailedMoveFilesKeepsSubtitlesPending(t *testing.T) {
	f, client := newFakeStash(t)
	f.failOn["moveFiles"] = "context deadline exceeded"
	l := newTestLedger(t)
	seedScan(t, l, []stash.Scene{{ID: "1", Files: []stash.File{file("f1", "/incoming/a.mp4", "a.mp4", 1080)}}})
	fs := vfs.NewMem("/incoming/a.mp4", "/incoming/a.en.srt")
	mv := testMover(t, fs)
	target := "/data/P/2024-01-01_P-T_1080p.mp4"
	rep, _ := Execute(context.Background(), client, l, manyPlan("/incoming/a.mp4"), mv, Options{Commit: true})
	t.Logf("first run: failed=%d", rep.Failed)
	// Stash did move it; the user runs sync --full, which records the new path.
	delete(fs.Files, "/incoming/a.mp4")
	fs.Files[target] = true
	seedScan(t, l, []stash.Scene{{ID: "1", Files: []stash.File{file("f1", target, "2024-01-01_P-T_1080p.mp4", 1080)}}})
	if _, err := RetryPending(context.Background(), l, mv, true, 0); err != nil {
		t.Fatal(err)
	}
	pending, _ := l.PendingSidecars(context.Background())
	t.Logf("files=%v pending=%v", fs.Sorted(), pending)
	if fs.Files["/incoming/a.en.srt"] && len(pending) == 0 {
		t.Errorf("subtitle stranded in /incoming with no pending row")
	}
}

func TestPendingOfAGoneFileIsReportedAndDropped(t *testing.T) {
	l := newTestLedger(t)
	seedScan(t, l, []stash.Scene{{ID: "1", Files: []stash.File{file("f1", "/data/B/1.mp4", "1.mp4", 1080)}}})
	pendSidecar(t, l, "f1", "/incoming/1.en.srt", ".en.srt")
	// f1 pruned (or re-added by Stash under a new id) and retired by sync.
	if _, err := l.DB().Exec(`UPDATE file SET gone_run = 99 WHERE id = 'f1'`); err != nil {
		t.Fatal(err)
	}
	rep, err := RetryPending(context.Background(), l, testMover(t, vfs.NewMem("/incoming/1.en.srt")), true, 0)
	if err != nil {
		t.Fatal(err)
	}
	var n int
	_ = l.DB().QueryRow(`SELECT COUNT(*) FROM pending_sidecar`).Scan(&n)
	if n != 0 || len(rep.SidecarNotes) != 1 || !strings.Contains(rep.SidecarNotes[0], "no longer in the library") {
		t.Errorf("rows=%d notes=%q; want the row reported once and dropped", n, rep.SidecarNotes)
	}
}

func TestAlreadyThereWithUnreadableOldFolderIsNotRecorded(t *testing.T) {
	_, client := newFakeStash(t)
	l := newTestLedger(t)
	seedScan(t, l, []stash.Scene{{ID: "1", Files: []stash.File{file("f1", "/incoming/a.mp4", "a.mp4", 1080)}}})
	target := "/data/P/2024-01-01_P-T_1080p.mp4"
	mem := vfs.NewMem(target, "/incoming/a.en.srt")
	fs := &flakyDirFS{Mem: mem, dir: "/incoming", okFor: 1}
	mp, _ := pathmap.New(nil)
	mv, _ := sidecar.NewMover(fs, mp, nil)
	rep, err := Execute(context.Background(), client, l, manyPlan("/incoming/a.mp4"), mv, Options{Commit: true})
	t.Logf("err=%v rep=%+v", err, rep)
	var p string
	_ = l.DB().QueryRow(`SELECT path FROM file WHERE id = 'f1'`).Scan(&p)
	pending, _ := l.PendingSidecars(context.Background())
	if p == target && len(pending) == 0 && mem.Files["/incoming/a.en.srt"] {
		t.Errorf("path recorded, nothing pending, /incoming/a.en.srt untracked (path %s, failed %d)", p, rep.Failed)
	}
}

type errBoom struct{}

func (errBoom) Error() string { return "input/output error" }

// flakyDirFS answers the first okFor listings of dir, then fails them.
type flakyDirFS struct {
	*vfs.Mem
	dir   string
	okFor int
}

func (f *flakyDirFS) ReadDir(ctx context.Context, dir string) ([]vfs.Entry, error) {
	if dir == f.dir {
		if f.okFor == 0 {
			return nil, errBoom{}
		}
		f.okFor--
	}
	return f.Mem.ReadDir(ctx, dir)
}

func TestStaleLedgerStopNamesSyncFull(t *testing.T) {
	f, client := newFakeStash(t)
	l := newTestLedger(t)
	// The older build moved f1..f3 to /data/OLD/*.mp4 and kept /incoming/* in the ledger.
	fs := vfs.NewMem("/data/OLD/a.mp4", "/data/OLD/b.mp4", "/data/OLD/c.mp4",
		"/incoming/a.en.srt", "/incoming/b.en.srt", "/incoming/c.en.srt", "/incoming/d.mp4")
	report, err := Execute(context.Background(), client, l,
		manyPlan("/incoming/a.mp4", "/incoming/b.mp4", "/incoming/c.mp4", "/incoming/d.mp4"), testMover(t, fs), Options{Commit: true})
	t.Logf("err=%v moved=%q failed=%d stopped=%q", err, movedIDs(f), report.Failed, report.Stopped)
	if !strings.Contains(report.Stopped, "custodian sync --full") {
		t.Errorf("stop %q does not name sync --full, the way out", report.Stopped)
	}
}
