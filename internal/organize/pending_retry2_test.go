package organize

import (
	"context"
	"strings"
	"testing"

	"github.com/Anastylosis/Custodian/internal/vfs"
	stash "github.com/Anastylosis/stash-go"
)

func TestSameRunRetryKeepsATimedOutMovesRows(t *testing.T) {
	f, client := newFakeStash(t)
	f.failOn["moveFiles"] = "context deadline exceeded"
	l := newTestLedger(t)
	seedScan(t, l, []stash.Scene{{ID: "1", Files: []stash.File{file("f1", "/incoming/a.mp4", "a.mp4", 1080)}}})
	fs := vfs.NewMem("/incoming/a.mp4", "/incoming/a.en.srt")
	mv := testMover(t, fs)
	target := "/data/P/2024-01-01_P-T_1080p.mp4"
	rep, _ := Execute(context.Background(), client, l, manyPlan("/incoming/a.mp4"), mv, Options{Commit: true})
	// Stash finished the move the client gave up on.
	delete(fs.Files, "/incoming/a.mp4")
	fs.Files[target] = true
	before, _ := l.PendingSidecars(context.Background())
	// cli/file.go: retryPending(ctx, out, l, mover, report.RunID)
	if _, err := RetryPending(context.Background(), l, mv, true, rep.RunID); err != nil {
		t.Fatal(err)
	}
	after, _ := l.PendingSidecars(context.Background())
	// The user follows up with sync, which records the new path.
	seedScan(t, l, []stash.Scene{{ID: "1", Files: []stash.File{file("f1", target, "2024-01-01_P-T_1080p.mp4", 1080)}}})
	final, _ := l.PendingSidecars(context.Background())
	t.Logf("pending after Execute=%d, after same-run retry=%d, after sync=%d; files=%v", len(before), len(after), len(final), fs.Sorted())
	if len(before) == 1 && len(final) == 0 && fs.Files["/incoming/a.en.srt"] {
		t.Errorf("row kept by Execute was dropped by the same run's RetryPending; subtitle stranded untracked")
	}
}

func TestForgetPendingClearsARowWhileTheShareIsDown(t *testing.T) {
	l := newTestLedger(t)
	seedScan(t, l, []stash.Scene{{ID: "1", Files: []stash.File{file("f1", "/data/B/1.mp4", "1.mp4", 1080)}}})
	pendSidecar(t, l, "f1", "/incoming/S/1.en.srt", ".en.srt")
	fs := vfs.NewMem("/data/B/1.mp4") // /incoming lists nothing: not mounted
	rep, err := RetryPending(context.Background(), l, testMover(t, fs), true, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(rep.SidecarNotes) != 1 || !strings.Contains(rep.SidecarNotes[0], "--forget-pending") {
		t.Errorf("notes %q do not name the way out", rep.SidecarNotes)
	}
	if !strings.Contains(rep.SidecarNotes[0], `--forget-pending "/incoming/S/1.en.srt"`) {
		t.Errorf("note %q does not name the exact subtitle", rep.SidecarNotes[0])
	}
	pendSidecar(t, l, "f1", "/incoming/T/1.fr.srt", ".fr.srt")
	if found, unknown, err := ForgetPending(context.Background(), l, []string{"/incoming/S/1.en.srt", "/nope.srt"}, true); err != nil || len(found) != 1 || len(unknown) != 1 {
		t.Fatalf("ForgetPending = %v, %v, %v", found, unknown, err)
	}
	if p, _ := l.PendingSidecars(context.Background()); len(p) != 1 || p[0].Src != "/incoming/T/1.fr.srt" {
		t.Fatalf("pending %v; want only the subtitle not named left", p)
	}
	_, _, _ = ForgetPending(context.Background(), l, []string{"/incoming/T/1.fr.srt"}, true)
	if p, _ := l.PendingSidecars(context.Background()); len(p) != 0 {
		t.Errorf("still pending after --forget-pending: %v", p)
	}
}

func TestRetryGivesASubtitleItsVideosCase(t *testing.T) {
	f, client := newFakeStash(t)
	f.failOn["moveFiles"] = "disk full"
	l := newTestLedger(t)
	seedScan(t, l, []stash.Scene{{ID: "1", Files: []stash.File{file("f1", "/incoming/a.mp4", "a.mp4", 1080)}}})
	fs := vfs.NewMem("/incoming/a.mp4", "/incoming/A.en.srt")
	mv := testMover(t, fs)
	rep, _ := Execute(context.Background(), client, l, manyPlan("/incoming/a.mp4"), mv, Options{Commit: true})
	if _, err := RetryPending(context.Background(), l, mv, true, rep.RunID); err != nil {
		t.Fatal(err)
	}
	// Find tells case apart, so the subtitle takes its video's exact name.
	pending, _ := l.PendingSidecars(context.Background())
	if !fs.Files["/incoming/a.en.srt"] || len(pending) != 0 {
		t.Errorf("files=%v pending=%v; want a.en.srt beside a.mp4 and nothing pending", fs.Sorted(), pending)
	}
}
