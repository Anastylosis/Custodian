package organize

import (
	"context"
	"testing"

	"github.com/Anastylosis/Custodian/internal/vfs"
	stash "github.com/Anastylosis/stash-go"
)

func TestASubtitleGoneFromAnEmptiedFolderSettles(t *testing.T) {
	ctx := context.Background()
	l := newTestLedger(t)
	seedScan(t, l, []stash.Scene{{ID: "1", Files: []stash.File{file("f1", "/incoming/S/a.mp4", "a.mp4", 1080)}}})
	fs := vfs.NewMem("/incoming/S/a.mp4", "/incoming/S/a.en.srt", "/incoming/other.mp4")
	client := stashThatDoes(t, func(folder, base string) {
		delete(fs.Files, "/incoming/S/a.mp4")
		fs.Files[folder+"/"+base] = true
		delete(fs.Files, "/incoming/S/a.en.srt") // subtitle removed meanwhile
	})
	mv := testMover(t, fs)
	mv.SetRoots([]string{"/data", "/incoming"})
	rep, err := Execute(ctx, client, l, manyPlan("/incoming/S/a.mp4"), mv, Options{Commit: true})
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 3; i++ {
		if _, err := RetryPending(ctx, l, mv, true, rep.RunID); err != nil {
			t.Fatal(err)
		}
	}
	p, _ := l.PendingSidecars(ctx)
	t.Logf("files=%v pending=%v notes=%q", fs.Sorted(), p, rep.SidecarNotes)
	if len(p) > 0 {
		t.Errorf("DEFECT: subtitle gone for good stays pending after 3 retries while the share is mounted (other.mp4 lists)")
	}
}
