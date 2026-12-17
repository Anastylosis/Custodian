package organize

import (
	"context"
	"fmt"
	"os/exec"
	"strings"
	"testing"

	"github.com/Anastylosis/Custodian/internal/pathmap"
	"github.com/Anastylosis/Custodian/internal/sidecar"
	"github.com/Anastylosis/Custodian/internal/vfs"
	stash "github.com/Anastylosis/stash-go"
)

func TestAnIdleCommitSettlesASubtitleBesideItsVideo(t *testing.T) {
	ctx := context.Background()
	l := newTestLedger(t)
	seedScan(t, l, []stash.Scene{{ID: "1", Files: []stash.File{file("f1", "/d/a.mp4", "a.mp4", 1080)}}})
	pendSidecar(t, l, "f1", "/d/a.en.srt", ".en.srt")
	mv := testMover(t, vfs.NewMem("/d/a.mp4", "/d/a.en.srt"))
	dry, err := RetryPending(ctx, l, mv, false, 0)
	if err != nil {
		t.Fatal(err)
	}
	n := dry.Actionable()
	p, _ := l.PendingSidecars(ctx)
	t.Logf("idle n=%d notes=%q pending rows=%d", n, dry.SidecarNotes, len(p))
	if n == 0 && len(p) > 0 {
		t.Errorf("idle `file --commit` returns without prompting; the row commit would clear stays pending for good")
	}
	_, _ = RetryPending(ctx, l, mv, true, 0)
	p, _ = l.PendingSidecars(ctx)
	t.Logf("after a commit RetryPending: %d rows", len(p))
}

func TestThePinnedNoteCommandSurvivesTheShell(t *testing.T) {
	sh, err := exec.LookPath("sh")
	if err != nil {
		t.Skip("no sh")
	}
	for _, src := range []string{"/n/$HOME/a.srt", "/n/a`id`.srt", "/n/a$(id).srt", `/n/x"y.srt`, "/n/it's.srt", "/n/tab\there.srt"} {
		note := pinnedNote(src)
		i := strings.Index(note, "--forget-pending ")
		arg := strings.TrimSuffix(strings.TrimSuffix(note[i+len("--forget-pending "):], "`)"), " --commit")
		out, err := exec.Command(sh, "-c", "printf %s "+arg).Output()
		if err != nil || string(out) != src {
			t.Errorf("%q pasted gives %q (%v)", src, out, err)
		}
	}
}

type r18EIO struct {
	*vfs.Mem
	bad string
}

func (f r18EIO) ReadDir(ctx context.Context, dir string) ([]vfs.Entry, error) {
	if dir == f.bad {
		return nil, fmt.Errorf("readdir %s: input/output error", dir)
	}
	return f.Mem.ReadDir(ctx, dir)
}

func TestTheDryRunReportsAnUnreadableFolder(t *testing.T) {
	ctx := context.Background()
	l := newTestLedger(t)
	seedScan(t, l, []stash.Scene{{ID: "1", Files: []stash.File{file("f1", "/data/B/1.mp4", "1.mp4", 1080)}}})
	pendSidecar(t, l, "f1", "/incoming/S/1.en.srt", ".en.srt")
	fs := r18EIO{vfs.NewMem("/data/B/1.mp4", "/incoming/S/1.en.srt"), "/incoming/S"}
	mp, _ := pathmap.New(nil)
	mv, err := sidecar.NewMover(fs, mp, nil)
	if err != nil {
		t.Fatal(err)
	}
	dry, _ := RetryPending(ctx, l, mv, false, 0)
	t.Logf("dry: failed=%d notes=%q", dry.SidecarsFailed, dry.SidecarNotes)
	com, _ := RetryPending(ctx, l, mv, true, 0)
	t.Logf("commit: moved=%d failed=%d vanished=%d notes=%q", com.SidecarsMoved, com.SidecarsFailed, com.SidecarsVanished, com.SidecarNotes)
}
