package organize

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/Anastylosis/Custodian/internal/ledger"
	"github.com/Anastylosis/Custodian/internal/pathmap"
	"github.com/Anastylosis/Custodian/internal/sidecar"
	"github.com/Anastylosis/Custodian/internal/vfs"
	stash "github.com/Anastylosis/stash-go"
)

func TestAShareRootDownKeepsItsRow(t *testing.T) {
	l := newTestLedger(t)
	seedScan(t, l, []stash.Scene{{ID: "1", Files: []stash.File{file("f1", "/mnt/library/B/1.mp4", "1.mp4", 1080)}}})
	pendSidecar(t, l, "f1", "/mnt/incoming/1.en.srt", ".en.srt")
	fs := vfs.NewMem("/mnt/library/B/1.mp4") // /mnt/incoming lists nothing: not mounted
	rep, err := RetryPending(context.Background(), l, testMover(t, fs), true, 0)
	if err != nil {
		t.Fatal(err)
	}
	p, _ := l.PendingSidecars(context.Background())
	t.Logf("pending=%v notes=%q", p, rep.SidecarNotes)
	if len(p) == 0 {
		t.Errorf("DEFECT: row for a subtitle on an unmounted share root dropped as source vanished")
	}
}

func TestAShareRootDownKeepsItsRowLocal(t *testing.T) {
	root := t.TempDir()
	for _, d := range []string{"mnt/incoming", "mnt/library/B"} {
		if err := os.MkdirAll(filepath.Join(root, d), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	vid := filepath.Join(root, "mnt/library/B/1.mp4")
	if err := os.WriteFile(vid, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	l := newTestLedger(t)
	seedScan(t, l, []stash.Scene{{ID: "1", Files: []stash.File{file("f1", vid, "1.mp4", 1080)}}})
	src := filepath.Join(root, "mnt/incoming/1.en.srt")
	pendSidecar(t, l, "f1", src, ".en.srt")
	mp, _ := pathmap.New(nil)
	mv, err := sidecar.NewMover(vfs.NewLocal(), mp, nil)
	if err != nil {
		t.Fatal(err)
	}
	rep, err := RetryPending(context.Background(), l, mv, true, 0)
	if err != nil {
		t.Fatal(err)
	}
	p, _ := l.PendingSidecars(context.Background())
	t.Logf("pending=%v notes=%q", p, rep.SidecarNotes)
	if len(p) == 0 {
		t.Errorf("DEFECT: row dropped while /mnt/incoming is an empty mount point")
	}
}

func TestAFolderAboveOnAnotherShareProvesNothing(t *testing.T) {
	l := newTestLedger(t)
	seedScan(t, l, []stash.Scene{{ID: "1", Files: []stash.File{file("f1", "/data/B/1.mp4", "1.mp4", 1080)}}})
	pendSidecar(t, l, "f1", "/data/incoming/1.en.srt", ".en.srt")
	mp, err := pathmap.New([]pathmap.Rule{{StashPrefix: "/data", LocalPrefix: "/mnt/nas"}, {StashPrefix: "/data/incoming", LocalPrefix: "/mnt/inc"}})
	if err != nil {
		t.Fatal(err)
	}
	fs := vfs.NewMem("/mnt/nas/B/1.mp4") // /mnt/inc lists nothing
	mv, err := sidecar.NewMover(fs, mp, nil)
	if err != nil {
		t.Fatal(err)
	}
	rep, err := RetryPending(context.Background(), l, mv, true, 0)
	if err != nil {
		t.Fatal(err)
	}
	p, _ := l.PendingSidecars(context.Background())
	t.Logf("pending=%v notes=%q", p, rep.SidecarNotes)
	if len(p) == 0 {
		t.Errorf("DEFECT: row dropped though /mnt/inc (its share) lists nothing")
	}
}

var _ = ledger.PendingSidecar{}
