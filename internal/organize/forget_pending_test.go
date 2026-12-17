package organize

import (
	"context"
	"strings"
	"testing"

	"github.com/Anastylosis/Custodian/internal/vfs"
	stash "github.com/Anastylosis/stash-go"
)

func TestTheDryRunSaysAPinnedSubtitleWaits(t *testing.T) {
	ctx := context.Background()
	l := newTestLedger(t)
	seedScan(t, l, []stash.Scene{{ID: "1", Files: []stash.File{file("f1", "/data/B/1.mp4", "1.mp4", 1080)}}})
	pendSidecar(t, l, "f1", "/incoming/S/1.en.srt", ".en.srt")
	fs := vfs.NewMem("/data/B/1.mp4", "/incoming/other.mp4") // /incoming/S emptied
	mv := testMover(t, fs)
	for i := 0; i < 2; i++ {
		rep, err := RetryPending(ctx, l, mv, true, 0)
		if err != nil {
			t.Fatal(err)
		}
		t.Logf("commit %d: failed=%d notes=%q", i, rep.SidecarsFailed, rep.SidecarNotes)
	}
	dry, _ := RetryPending(ctx, l, mv, false, 0)
	p, _ := l.PendingSidecars(ctx)
	t.Logf("dry: moved=%d notes=%q; pending=%v", dry.SidecarsMoved, dry.SidecarNotes, p)
	j := strings.Join(dry.SidecarNotes, " ")
	if strings.Contains(j, "would bring") && !strings.Contains(j, "forget-pending") {
		t.Errorf("dry run says %q for a subtitle --commit keeps pending for good", j)
	}
}

func TestForgetPendingTakesOnlyTheNamedRow(t *testing.T) {
	ctx := context.Background()
	l := newTestLedger(t)
	seedScan(t, l, []stash.Scene{{ID: "1", Files: []stash.File{
		file("f1", "/data/B/1.mp4", "1.mp4", 1080), file("f2", "/data/B/2.mp4", "2.mp4", 1080)}}})
	pendSidecar(t, l, "f1", "/incoming/S/1.en.srt", ".en.srt") // folder emptied for good
	pendSidecar(t, l, "f2", "/nas2/T/2.en.srt", ".en.srt")     // share down for now
	all, _, err := ForgetPending(ctx, l, []string{"/incoming/S/1.en.srt"}, true)
	p, _ := l.PendingSidecars(ctx)
	t.Logf("forgot %d, err=%v, left=%v", len(all), err, p)
	if len(p) == 0 {
		t.Errorf("clearing the pinned row also stopped tracking a subtitle waiting on a share")
	}
}
