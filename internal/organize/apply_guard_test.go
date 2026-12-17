package organize

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/Anastylosis/Custodian/internal/ledger"
	"github.com/Anastylosis/Custodian/internal/pathmap"
	"github.com/Anastylosis/Custodian/internal/sidecar"
	"github.com/Anastylosis/Custodian/internal/vfs"
	stash "github.com/Anastylosis/stash-go"
)

func manyPlan(froms ...string) *ApplyPlan {
	plan := &ApplyPlan{}
	for i, from := range froms {
		id := string(rune('1' + i))
		plan.Moves = append(plan.Moves, Entry{
			SceneID: id, FileID: "f" + id, CurrentPath: from,
			TargetPath: "/data/P/2024-01-0" + id + "_P-T_1080p.mp4", Status: "move",
		})
	}
	return plan
}

func movedIDs(f *fakeStash) string {
	var ids []string
	for _, c := range f.moveCalls() {
		ids = append(ids, c.FileID)
	}
	return strings.Join(ids, ",")
}

// A connection that drops mid-run fails every later listing the same way. The
// run has to stop there: moving on would send moveFiles for each remaining
// video and leave every one of their subtitles behind.
func TestExecuteStopsBeforeTheNextMoveWhenTheBackendGoesDown(t *testing.T) {
	f, client := newFakeStash(t)
	l := newTestLedger(t)
	fs := vfs.NewMem("/incoming/a.mp4", "/incoming/b.mp4", "/incoming/b.en.srt", "/incoming/c.mp4")
	fs.DownAfter = 1 // the first video's listing is answered, nothing after it

	report, err := Execute(context.Background(), client, l,
		manyPlan("/incoming/a.mp4", "/incoming/b.mp4", "/incoming/c.mp4"), testMover(t, fs), Options{Commit: true})
	if !errors.Is(err, vfs.ErrBackendDown) {
		t.Fatalf("Execute error = %v, want ErrBackendDown", err)
	}
	if got := movedIDs(f); got != "f1" {
		t.Fatalf("moveFiles was sent for %q, want only f1 — nothing after the backend went down", got)
	}
	if report.Succeeded != 1 || report.Failed != 1 || report.Stopped == "" {
		t.Errorf("report = %+v, want 1 moved, 1 left alone, and a stop reason", report)
	}
	if !fs.Files["/incoming/b.en.srt"] {
		t.Error("the subtitle of a video that was never moved must still be beside it")
	}
}

// One video this machine cannot see is a stale path: leave that video where it
// is, say so, and carry on with the rest.
func TestExecuteLeavesAVideoItCannotSeeWhereItIs(t *testing.T) {
	f, client := newFakeStash(t)
	l := newTestLedger(t)
	fs := vfs.NewMem("/incoming/a.mp4", "/incoming/c.mp4")

	report, err := Execute(context.Background(), client, l,
		manyPlan("/incoming/a.mp4", "/incoming/gone.mp4", "/incoming/c.mp4"), testMover(t, fs), Options{Commit: true})
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if got := movedIDs(f); got != "f1,f3" {
		t.Fatalf("moveFiles was sent for %q, want f1,f3", got)
	}
	if report.Succeeded != 2 || report.Failed != 1 || report.Stopped != "" {
		t.Errorf("report = %+v", report)
	}
	if len(report.Failures) != 1 || !strings.Contains(report.Failures[0], "/incoming/gone.mp4") ||
		!strings.Contains(report.Failures[0], "not visible") {
		t.Errorf("Failures = %v, want the skipped video named with the reason", report.Failures)
	}
}

// Several in a row is not stale paths, it is the library not being there. The
// fourth video is visible, and still must not be reached.
func TestExecuteStopsAfterThreeInvisibleVideosInARow(t *testing.T) {
	for _, commit := range []bool{true, false} {
		f, client := newFakeStash(t)
		l := newTestLedger(t)
		fs := vfs.NewMem("/incoming/d.mp4")

		report, err := Execute(context.Background(), client, l,
			manyPlan("/gone/a.mp4", "/gone/b.mp4", "/gone/c.mp4", "/incoming/d.mp4"), testMover(t, fs), Options{Commit: commit})
		if !errors.Is(err, sidecar.ErrVideoNotVisible) {
			t.Fatalf("commit=%v: Execute error = %v, want ErrVideoNotVisible", commit, err)
		}
		if got := movedIDs(f); got != "" {
			t.Fatalf("commit=%v: moveFiles was sent for %q, want none", commit, got)
		}
		if report.Succeeded != 0 || report.Failed != 3 || report.Stopped == "" {
			t.Errorf("commit=%v: report = %+v", commit, report)
		}
	}
}

// errDirFS fails the listing of one directory on an otherwise healthy backend.
type errDirFS struct {
	*vfs.Mem
	dir string
	err error
}

func (e *errDirFS) ReadDir(ctx context.Context, dir string) ([]vfs.Entry, error) {
	if dir == e.dir {
		return nil, e.err
	}
	return e.Mem.ReadDir(ctx, dir)
}

// The deliberate half of the old behaviour stays: one unreadable directory is
// noted, and its video is still moved.
func TestExecuteStillMovesAVideoWhoseFolderCannotBeRead(t *testing.T) {
	f, client := newFakeStash(t)
	l := newTestLedger(t)
	fs := &errDirFS{Mem: vfs.NewMem("/locked/a.mp4", "/incoming/b.mp4"), dir: "/locked", err: errors.New("permission denied")}
	mp, err := pathmap.New(nil) // identity mapping, as testMover uses
	if err != nil {
		t.Fatalf("pathmap.New: %v", err)
	}
	mover, err := sidecar.NewMover(fs, mp, nil)
	if err != nil {
		t.Fatalf("NewMover: %v", err)
	}

	report, err := Execute(context.Background(), client, l,
		manyPlan("/locked/a.mp4", "/incoming/b.mp4"), mover, Options{Commit: true})
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if got := movedIDs(f); got != "f1,f2" {
		t.Fatalf("moveFiles was sent for %q, want f1,f2", got)
	}
	if len(report.SidecarNotes) != 1 || !strings.Contains(report.SidecarNotes[0], "permission denied") {
		t.Errorf("SidecarNotes = %v", report.SidecarNotes)
	}
}

// Many videos in one unreadable folder are one failure, not a backend gone:
// the run must not stop there, or every rerun would stop at the same folder.
func TestExecuteKeepsGoingThroughOneUnreadableFolderOfManyVideos(t *testing.T) {
	f, client := newFakeStash(t)
	l := newTestLedger(t)
	fs := &errDirFS{Mem: vfs.NewMem("/locked/a.mp4", "/locked/b.mp4", "/locked/c.mp4", "/locked/d.mp4"),
		dir: "/locked", err: errors.New("permission denied")}
	mp, err := pathmap.New(nil)
	if err != nil {
		t.Fatalf("pathmap.New: %v", err)
	}
	mover, err := sidecar.NewMover(fs, mp, nil)
	if err != nil {
		t.Fatalf("NewMover: %v", err)
	}

	report, err := Execute(context.Background(), client, l,
		manyPlan("/locked/a.mp4", "/locked/b.mp4", "/locked/c.mp4", "/locked/d.mp4"), mover, Options{Commit: true})
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if got := movedIDs(f); got != "f1,f2,f3,f4" || report.Stopped != "" {
		t.Fatalf("moved %q, stopped %q; want all four moved and no stop", got, report.Stopped)
	}
}

// The dry-run preview walks the same paths; over a dead connection it must
// say so once, not once per file.
func TestPreviewSidecarsStopsAtADeadBackend(t *testing.T) {
	fs := vfs.NewMem("/incoming/a.mp4", "/incoming/a.en.srt", "/incoming/b.mp4", "/incoming/c.mp4", "/incoming/d.mp4")
	fs.DownAfter = 1
	n, notes := PreviewSidecars(context.Background(),
		manyPlan("/incoming/a.mp4", "/incoming/b.mp4", "/incoming/c.mp4", "/incoming/d.mp4"), testMover(t, fs), nil)
	if n != 1 {
		t.Errorf("sidecars = %d, want the 1 found before the backend went down", n)
	}
	if len(notes) != 2 || !strings.Contains(notes[1], "--commit would stop here") {
		t.Errorf("notes = %q, want the failing path and one stop note", notes)
	}
}

func TestPrintApplyReportSaysWhenTheRunStoppedEarly(t *testing.T) {
	var b strings.Builder
	if err := PrintApplyReport(&b, &ApplyReport{Succeeded: 1, Failed: 1, Stopped: "2 of 4 file(s) not attempted: the library backend went away"}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(b.String(), "STOPPED EARLY — 2 of 4 file(s) not attempted") {
		t.Errorf("report does not say the run stopped:\n%s", b.String())
	}
}

// Files an earlier run already moved, with the ledger still at the old path,
// are not missing videos: they are counted as already there, and the run goes
// on to the one still pending.
func TestExecuteCountsFilesAlreadyAtTheirTargetAndCarriesOn(t *testing.T) {
	f, client := newFakeStash(t)
	l := newTestLedger(t)
	fs := vfs.NewMem(
		"/data/P/2024-01-01_P-T_1080p.mp4", "/data/P/2024-01-02_P-T_1080p.mp4", "/data/P/2024-01-03_P-T_1080p.mp4",
		"/incoming/d.mp4", "/incoming/d.en.srt")

	report, err := Execute(context.Background(), client, l,
		manyPlan("/incoming/a.mp4", "/incoming/b.mp4", "/incoming/c.mp4", "/incoming/d.mp4"), testMover(t, fs), Options{Commit: true})
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if got := movedIDs(f); got != "f4" || report.AlreadyThere != 3 || report.Stopped != "" {
		t.Fatalf("moved %q, already there %d, stopped %q; want f4 moved, 3 already there, no stop", got, report.AlreadyThere, report.Stopped)
	}
}

// A run that stopped after moving the video but before its subtitles leaves
// them behind; the next run finds the video at its target and brings them.
func TestExecuteBringsSubtitlesLeftBehindByAnEarlierRun(t *testing.T) {
	_, client := newFakeStash(t)
	l := newTestLedger(t)
	fs := vfs.NewMem("/data/P/2024-01-01_P-T_1080p.mp4", "/incoming/a.en.srt")
	report, err := Execute(context.Background(), client, l, manyPlan("/incoming/a.mp4"), testMover(t, fs), Options{Commit: true})
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if report.AlreadyThere != 1 || fs.Files["/incoming/a.en.srt"] || !fs.Files["/data/P/2024-01-01_P-T_1080p.en.srt"] {
		t.Errorf("already there %d, files %v; want the subtitle moved beside the video", report.AlreadyThere, fs.Files)
	}
}

// Only the file itself counts as already moved: a name differing in case, or
// another file the ledger knows, leaves a missing video missing (a size check
// is TestHasFileFindsTheExactNameBehindACaseVariant's).
func TestExecuteDoesNotTakeAnotherFileForTheMovedOne(t *testing.T) {
	_, client := newFakeStash(t)
	l := newTestLedger(t)
	fs := vfs.NewMem("/data/P/2024-01-01_p-t_1080P.MP4")
	report, err := Execute(context.Background(), client, l, manyPlan("/incoming/gone.mp4"), testMover(t, fs), Options{Commit: true})
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if report.AlreadyThere != 0 || report.Failed != 1 {
		t.Errorf("already there %d, failed %d; want the missing video reported as missing", report.AlreadyThere, report.Failed)
	}
}

// A file the ledger records at the target is that file: a missing video is
// not taken for moved because a scene's other copy already sits there.
func TestExecuteDoesNotTakeAFileTheLedgerKnowsForTheMovedOne(t *testing.T) {
	_, client := newFakeStash(t)
	l := newTestLedger(t)
	seedScan(t, l, []stash.Scene{{ID: "9", Files: []stash.File{file("f9", "/data/P/2024-01-01_P-T_1080p.mp4", "2024-01-01_P-T_1080p.mp4", 1080)}}})
	fs := vfs.NewMem("/data/P/2024-01-01_P-T_1080p.mp4")
	report, err := Execute(context.Background(), client, l, manyPlan("/incoming/gone.mp4"), testMover(t, fs), Options{Commit: true})
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if report.AlreadyThere != 0 || report.Failed != 1 {
		t.Errorf("already there %d, failed %d; want the missing video reported missing", report.AlreadyThere, report.Failed)
	}
}

// A run whose subtitle moves fail leaves the ledger's old path, so the next
// run finds the video moved and brings what is left.
func TestExecuteKeepsTheOldPathWhenASubtitleFails(t *testing.T) {
	_, client := newFakeStash(t)
	l := newTestLedger(t)
	seedScan(t, l, []stash.Scene{{ID: "1", Files: []stash.File{file("f1", "/incoming/a.mp4", "a.mp4", 1080)}}})
	fs := &errRenameFS{Mem: vfs.NewMem("/incoming/a.mp4", "/incoming/a.en.srt")}
	mp, err := pathmap.New(nil)
	if err != nil {
		t.Fatal(err)
	}
	mv, err := sidecar.NewMover(fs, mp, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Execute(context.Background(), client, l, manyPlan("/incoming/a.mp4"), mv, Options{Commit: true}); err != nil {
		t.Fatalf("Execute: %v", err)
	}
	var p string
	if err := l.DB().QueryRow(`SELECT path FROM file WHERE id = 'f1'`).Scan(&p); err != nil {
		t.Fatal(err)
	}
	if p != "/incoming/a.mp4" {
		t.Errorf("ledger path = %q, want the old one kept while a subtitle is left behind", p)
	}
}

type errRenameFS struct{ *vfs.Mem }

func (e *errRenameFS) Rename(context.Context, string, string) error {
	return errors.New("permission denied")
}

// The exact name is found even when a case variant is listed first, and a
// file of another size is told apart from a missing one.
func TestFindTellsTheExactFileFromItsNeighbours(t *testing.T) {
	fs := vfs.NewMem("/data/P/x_1080P.mp4", "/data/P/x_1080p.mp4")
	fs.Contents = map[string]string{"/data/P/x_1080p.mp4": "12345"}
	mv := testMover(t, fs)
	ctx := context.Background()
	if st, err := mv.Find(ctx, "/data/P/x_1080p.mp4", 5); err != nil || st != sidecar.FilePresent {
		t.Errorf("Find = %v, %v; want the exact file present", st, err)
	}
	if st, _ := mv.Find(ctx, "/data/P/x_1080p.mp4", 999); st != sidecar.FileOther {
		t.Errorf("Find = %v; want another file of that name", st)
	}
	if st, _ := mv.Find(ctx, "/data/P/X_1080P.MP4", 5); st != sidecar.FileAbsent {
		t.Errorf("Find = %v; want a case variant absent", st)
	}
}

// A subtitle that always fails holds back the ledger's record of the move;
// after the target changes, the next run moves the video on from where the
// earlier run put it rather than stopping on three "missing" videos.
func TestExecuteMovesOnFromWhereAnEarlierRunPutTheFile(t *testing.T) {
	_, client := newFakeStash(t)
	l := newTestLedger(t)
	var scenes []stash.Scene
	var paths []string
	for i := 1; i <= 3; i++ {
		n := string(rune('0' + i))
		scenes = append(scenes, stash.Scene{ID: n, Files: []stash.File{file("f"+n, "/incoming/"+n+".mp4", n+".mp4", 1080)}})
		paths = append(paths, "/incoming/"+n+".mp4", "/incoming/"+n+".en.srt")
	}
	seedScan(t, l, scenes)
	fs := &errRenameFS{Mem: vfs.NewMem(paths...)}
	mp, _ := pathmap.New(nil)
	mv, _ := sidecar.NewMover(fs, mp, nil)
	plan := &ApplyPlan{}
	for i := 1; i <= 3; i++ {
		n := string(rune('0' + i))
		plan.Moves = append(plan.Moves, Entry{SceneID: n, FileID: "f" + n, CurrentPath: "/incoming/" + n + ".mp4",
			TargetPath: "/data/A/" + n + ".mp4", Status: "move"})
	}
	if _, err := Execute(context.Background(), client, l, plan, mv, Options{Commit: true}); err != nil {
		t.Fatalf("run 1: %v", err)
	}
	// Stash moved the videos; their subtitles stayed behind.
	for i := 1; i <= 3; i++ {
		n := string(rune('0' + i))
		delete(fs.Files, "/incoming/"+n+".mp4")
		fs.Files["/data/A/"+n+".mp4"] = true
		plan.Moves[i-1].TargetPath = "/data/B/" + n + ".mp4"
	}
	report, err := Execute(context.Background(), client, l, plan, mv, Options{Commit: true})
	if err != nil {
		t.Fatalf("run 2: %v", err)
	}
	if report.Succeeded != 3 || report.Stopped != "" {
		t.Errorf("run 2 = %+v; want all three moved on from /data/A", report)
	}
}

// Another file of the same name at the target is reported, and does not
// count toward the stop for videos the library cannot see.
func TestExecuteReportsAnotherFileAtTheTargetWithoutStopping(t *testing.T) {
	f, client := newFakeStash(t)
	l := newTestLedger(t)
	fs := vfs.NewMem("/data/P/2024-01-01_P-T_1080p.mp4", "/data/P/2024-01-02_P-T_1080p.mp4", "/data/P/2024-01-03_P-T_1080p.mp4", "/incoming/d.mp4")
	fs.Contents = map[string]string{}
	for _, p := range []string{"/data/P/2024-01-01_P-T_1080p.mp4", "/data/P/2024-01-02_P-T_1080p.mp4", "/data/P/2024-01-03_P-T_1080p.mp4"} {
		fs.Contents[p] = "other"
	}
	plan := manyPlan("/incoming/a.mp4", "/incoming/b.mp4", "/incoming/c.mp4", "/incoming/d.mp4")
	for i := range plan.Moves {
		plan.Moves[i].Size = 999
	}
	report, err := Execute(context.Background(), client, l, plan, testMover(t, fs), Options{Commit: true})
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if report.Failed != 3 || report.Stopped != "" || movedIDs(f) != "f4" {
		t.Errorf("report = %+v, moved %q; want three reported and the fourth moved", report, movedIDs(f))
	}
}

// toggleRenameFS fails renames while failing is set.
type toggleRenameFS struct {
	*vfs.Mem
	failing bool
}

func (f *toggleRenameFS) Rename(ctx context.Context, src, dst string) error {
	if f.failing {
		return errors.New("permission denied")
	}
	return f.Mem.Rename(ctx, src, dst)
}

// The subtitle that held the record back goes with the move on, once it can.
func TestExecuteBringsTheSubtitleAnEarlierRunLeftBehind(t *testing.T) {
	_, client := newFakeStash(t)
	l := newTestLedger(t)
	seedScan(t, l, []stash.Scene{{ID: "1", Files: []stash.File{file("f1", "/incoming/1.mp4", "1.mp4", 1080)}}})
	fs := &toggleRenameFS{Mem: vfs.NewMem("/incoming/1.mp4", "/incoming/1.en.srt"), failing: true}
	mp, _ := pathmap.New(nil)
	mv, _ := sidecar.NewMover(fs, mp, nil)
	plan := &ApplyPlan{Moves: []Entry{{SceneID: "1", FileID: "f1", CurrentPath: "/incoming/1.mp4", TargetPath: "/data/A/1.mp4", Status: "move"}}}
	if _, err := Execute(context.Background(), client, l, plan, mv, Options{Commit: true}); err != nil {
		t.Fatal(err)
	}
	delete(fs.Files, "/incoming/1.mp4")
	fs.Files["/data/A/1.mp4"] = true
	fs.failing = false
	plan.Moves[0].TargetPath = "/data/B/1.mp4"
	if _, err := Execute(context.Background(), client, l, plan, mv, Options{Commit: true}); err != nil {
		t.Fatal(err)
	}
	if fs.Files["/incoming/1.en.srt"] || !fs.Files["/data/B/1.en.srt"] {
		t.Errorf("files = %v; want the subtitle brought to /data/B", fs.Files)
	}
}

// A file the ledger knows at the earlier run's destination is that file: the
// entry is not re-pointed there, and its subtitles stay.
func TestExecuteDoesNotMoveOnFromAnotherKnownFile(t *testing.T) {
	_, client := newFakeStash(t)
	l := newTestLedger(t)
	seedScan(t, l, []stash.Scene{
		{ID: "1", Files: []stash.File{file("f1", "/incoming/1.mp4", "1.mp4", 1080)}},
		{ID: "2", Files: []stash.File{file("f2", "/data/A/1.mp4", "1.mp4", 1080)}},
	})
	runID, _ := l.BeginRun(context.Background(), "file", "")
	id, _ := l.AppendMutation(context.Background(), ledger.Mutation{RunID: runID, Kind: "move", Target: "file f1", From: "/incoming/1.mp4", To: "/data/A/1.mp4"})
	_ = l.MarkMutation(context.Background(), id, true, "")
	fs := vfs.NewMem("/data/A/1.mp4", "/data/A/1.en.srt")
	plan := &ApplyPlan{Moves: []Entry{{SceneID: "1", FileID: "f1", CurrentPath: "/incoming/1.mp4", TargetPath: "/data/B/1.mp4", Status: "move"}}}
	if _, err := Execute(context.Background(), client, l, plan, testMover(t, fs), Options{Commit: true}); err != nil {
		t.Fatal(err)
	}
	if !fs.Files["/data/A/1.en.srt"] {
		t.Errorf("scene 2's subtitle was moved: %v", fs.Files)
	}
}

// Finding a file at a target shows the library is reachable: it resets the
// run's count of videos not seen.
func TestExecuteCountsAFoundTargetAsTheLibraryAnswering(t *testing.T) {
	_, client := newFakeStash(t)
	l := newTestLedger(t)
	fs := vfs.NewMem("/data/P/2024-01-02_P-T_1080p.mp4", "/data/P/2024-01-04_P-T_1080p.mp4", "/incoming/other.txt")
	report, err := Execute(context.Background(), client, l,
		manyPlan("/gone/a.mp4", "/incoming/b.mp4", "/gone/c.mp4", "/incoming/d.mp4", "/gone/e.mp4"), testMover(t, fs), Options{Commit: true})
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if report.Stopped != "" {
		t.Errorf("stopped: %s; want the found targets to break the streak", report.Stopped)
	}
}

// An earlier rename dropped a dotted part, and its subtitle failed: both the
// left-behind plan and the move's own plan see that subtitle. It goes once,
// by the old video's stem, and is counted once.
func TestExecuteMovesALeftBehindSubtitleOnceUnderItsOwnName(t *testing.T) {
	_, client := newFakeStash(t)
	l := newTestLedger(t)
	seedScan(t, l, []stash.Scene{{ID: "1", Files: []stash.File{file("f1", "/A/T.1080p.mp4", "T.1080p.mp4", 1080)}}})
	runID, _ := l.BeginRun(context.Background(), "file", "")
	id, _ := l.AppendMutation(context.Background(), ledger.Mutation{RunID: runID, Kind: "move", Target: "file f1", From: "/A/T.1080p.mp4", To: "/A/T.mp4"})
	_ = l.MarkMutation(context.Background(), id, true, "")
	fs := vfs.NewMem("/A/T.mp4", "/A/T.1080p.en.srt")
	plan := &ApplyPlan{Moves: []Entry{{SceneID: "1", FileID: "f1", CurrentPath: "/A/T.1080p.mp4", TargetPath: "/C/X.mp4", Status: "move"}}}
	if n, _ := PreviewSidecars(context.Background(), plan, testMover(t, fs), l); n != 1 {
		t.Errorf("preview counts %d sidecars, want 1", n)
	}
	if _, err := Execute(context.Background(), client, l, plan, testMover(t, fs), Options{Commit: true}); err != nil {
		t.Fatal(err)
	}
	if !fs.Files["/C/X.en.srt"] || fs.Files["/C/X.1080p.en.srt"] {
		t.Errorf("files = %v; want the subtitle as /C/X.en.srt", fs.Files)
	}
}

// Subtitles a run is known to have left behind, in a folder that now lists
// nothing (a share not mounted), keep the old path in the ledger and count
// as not seen.
func TestExecuteDoesNotRecordOverSubtitlesItCannotSee(t *testing.T) {
	_, client := newFakeStash(t)
	l := newTestLedger(t)
	seedScan(t, l, []stash.Scene{{ID: "1", Files: []stash.File{file("f1", "/incoming/1.mp4", "1.mp4", 1080)}}})
	runID, _ := l.BeginRun(context.Background(), "file", "")
	id, _ := l.AppendMutation(context.Background(), ledger.Mutation{RunID: runID, Kind: "move", Target: "file f1", From: "/incoming/1.mp4", To: "/data/A/1.mp4"})
	_ = l.MarkMutation(context.Background(), id, true, "")
	sid, _ := l.AppendMutation(context.Background(), ledger.Mutation{RunID: runID, Kind: "sidecar", Target: "1.en.srt", From: "/incoming/1.en.srt", To: "/data/A/1.en.srt"})
	_ = l.MarkMutation(context.Background(), sid, false, "permission denied")
	fs := vfs.NewMem("/data/A/1.mp4")
	plan := &ApplyPlan{Moves: []Entry{{SceneID: "1", FileID: "f1", CurrentPath: "/incoming/1.mp4", TargetPath: "/data/B/1.mp4", Status: "move"}}}
	report, err := Execute(context.Background(), client, l, plan, testMover(t, fs), Options{Commit: true})
	if err != nil {
		t.Fatal(err)
	}
	var p string
	_ = l.DB().QueryRow(`SELECT path FROM file WHERE id = 'f1'`).Scan(&p)
	if report.Failed != 1 || p != "/incoming/1.mp4" {
		t.Errorf("failed %d, ledger path %q; want it held at the old path", report.Failed, p)
	}
}

// The dry run stops where --commit would, refusals included.
func TestPreviewStopsWhereTheCommitWould(t *testing.T) {
	l := newTestLedger(t)
	var scenes []stash.Scene
	plan := &ApplyPlan{}
	runID, _ := l.BeginRun(context.Background(), "file", "")
	for i := 1; i <= 3; i++ {
		n := string(rune('0' + i))
		scenes = append(scenes, stash.Scene{ID: n, Files: []stash.File{file("f"+n, "/in"+n+"/v.mp4", "v.mp4", 1080)}})
		mid, _ := l.AppendMutation(context.Background(), ledger.Mutation{RunID: runID, Kind: "move", Target: "file f" + n, From: "/in" + n + "/v.mp4", To: "/A/v" + n + ".mp4"})
		_ = l.MarkMutation(context.Background(), mid, true, "")
		sid, _ := l.AppendMutation(context.Background(), ledger.Mutation{RunID: runID, Kind: "sidecar", Target: "v.en.srt", From: "/in" + n + "/v.en.srt"})
		_ = l.MarkMutation(context.Background(), sid, false, "permission denied")
		plan.Moves = append(plan.Moves, Entry{SceneID: n, FileID: "f" + n, CurrentPath: "/in" + n + "/v.mp4", TargetPath: "/B/v" + n + ".mp4", Status: "move"})
	}
	seedScan(t, l, scenes)
	plan.Moves = append(plan.Moves, Entry{SceneID: "9", FileID: "f9", CurrentPath: "/ok/w.mp4", TargetPath: "/B/w.mp4", Status: "move"})
	fs := vfs.NewMem("/A/v1.mp4", "/A/v2.mp4", "/A/v3.mp4", "/ok/w.mp4", "/ok/w.en.srt")
	n, notes := PreviewSidecars(context.Background(), plan, testMover(t, fs), l)
	if n != 0 || len(notes) == 0 || !strings.Contains(notes[len(notes)-1], "--commit would stop here") {
		t.Errorf("preview = %d sidecars, notes %q; want it to stop before the fourth", n, notes)
	}
}
