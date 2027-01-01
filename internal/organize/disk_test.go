package organize

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/Anastylosis/Custodian/internal/config"
	"github.com/Anastylosis/Custodian/internal/server"
	"github.com/Anastylosis/Custodian/internal/sidecar"
	"github.com/Anastylosis/Custodian/internal/vfs"
	stash "github.com/Anastylosis/stash-go"
)

// fakeDisk is a server that follows renames on disk, as Cove does.
type fakeDisk struct {
	disk       *vfs.Mem
	followed   []string
	recaptions []string
	fail       map[string]error
}

func (f *fakeDisk) FollowsInto(_ context.Context, dir string) (string, error) {
	if strings.HasPrefix(dir, "/media") {
		return "", nil
	}
	return dir + " is outside the library", nil
}
func (f *fakeDisk) SmallestFollowed() int64 { return 1000 }
func (f *fakeDisk) Follow(_ context.Context, id, to string) error {
	if err := f.fail[id]; err != nil {
		return err
	}
	if !f.disk.Files[to] {
		return errors.New("nothing at " + to)
	}
	f.followed = append(f.followed, id+" "+to)
	return nil
}
func (f *fakeDisk) Recaption(_ context.Context, id string) error {
	f.recaptions = append(f.recaptions, id)
	return nil
}

func diskScene(id, p, title string, size int64) stash.Scene {
	return stash.Scene{ID: id, Title: title, Files: []stash.File{{ID: "f" + id, Path: p, Basename: p[strings.LastIndex(p, "/")+1:], Size: size}}}
}

func diskRig(t *testing.T, tmpl string, scenes ...stash.Scene) (*fakeDisk, *config.Config, func(commit bool) (*ScanResult, *ApplyReport, error)) {
	t.Helper()
	l := newTestLedger(t)
	seedScan(t, l, scenes)
	disk := vfs.NewMem()
	for _, sc := range scenes {
		disk.Files[sc.Files[0].Path] = true
	}
	f := &fakeDisk{disk: disk, fail: map[string]error{}}
	cfg := &config.Config{Organize: config.OrganizeConfig{BaseDir: "/media", PathTemplate: tmpl, SpaceChar: " ", FolderSpaceChar: " ", RenameInPlace: true}}
	mover, err := sidecar.NewMover(disk, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	mover = mover.WithRecaption(f.Recaption)
	stashd, client := newFakeStash(t)
	return f, cfg, func(commit bool) (*ScanResult, *ApplyReport, error) {
		res, err := Scan(context.Background(), l, cfg, ScanOptions{Disk: f, ServerName: "Cove"})
		if err != nil {
			t.Fatal(err)
		}
		rep, err := Execute(context.Background(), client, l, BuildApplyPlan(res.Entries), mover, Options{Commit: commit, Disk: f})
		if len(stashd.moves) != 0 {
			t.Errorf("the server was asked to move files: %v", stashd.moves)
		}
		return res, rep, err
	}
}

var _ server.FollowsDisk = (*fakeDisk)(nil)

func TestFilesAreRenamedOnDisk(t *testing.T) {
	f, _, run := diskRig(t, "New/{title}.{ext}", diskScene("1", "/media/in/a.mp4", "One", 5000), diskScene("2", "/media/in/tiny.mp4", "Tiny", 999))
	f.disk.Files["/media/in/a.en.srt"] = true
	res, _, err := run(false)
	if err != nil || len(f.disk.Renames) != 0 || len(f.followed) != 0 {
		t.Fatalf("the dry run touched something: %v %v %v", f.disk.Renames, f.followed, err)
	}
	if res.Moves != 1 || res.NotPossible != 1 || !strings.Contains(res.Entries[1].Reason, "does not recognise a file under") {
		t.Errorf("scan %+v", res)
	}
	_, rep, err := run(true)
	if err != nil || rep.Succeeded != 1 || rep.Failed != 0 || rep.SidecarsMoved != 1 {
		t.Fatalf("%+v %v", rep, err)
	}
	if got := f.disk.Sorted(); strings.Join(got, " ") != "/media/New/One.en.srt /media/New/One.mp4 /media/in/tiny.mp4" {
		t.Errorf("on disk: %v", got)
	}
	if strings.Join(f.followed, ",") != "f1 /media/New/One.mp4" || strings.Join(f.recaptions, ",") != "f1" {
		t.Errorf("followed %v, recaptioned %v", f.followed, f.recaptions)
	}
	if res, _, err = run(true); err != nil || res.AlreadyCorrect != 1 || res.Moves != 0 {
		t.Errorf("a second run: %+v %v", res, err)
	}
}

func TestAFileTheServerDoesNotFollowGoesBack(t *testing.T) {
	f, _, run := diskRig(t, "New/{title}.{ext}", diskScene("1", "/media/in/a.mp4", "One", 5000), diskScene("2", "/media/in/b.mp4", "Two", 5000))
	f.disk.Files["/media/in/a.en.srt"] = true
	f.fail["f1"] = errors.New("not recognised")
	_, rep, err := run(true)
	if err != nil || rep.Succeeded != 1 || rep.Failed != 1 || !strings.Contains(rep.Failures[0], "the file was put back") {
		t.Fatalf("%+v %v", rep, err)
	}
	if got := f.disk.Sorted(); strings.Join(got, " ") != "/media/New/Two.mp4 /media/in/a.en.srt /media/in/a.mp4" {
		t.Errorf("on disk: %v", got)
	}
	delete(f.fail, "f1")
	if _, rep, err = run(true); err != nil || rep.Succeeded != 1 || rep.SidecarsMoved != 1 {
		t.Errorf("the next run: %+v %v", rep, err)
	}
}

func TestABusyServerStopsTheRun(t *testing.T) {
	f, _, run := diskRig(t, "New/{title}.{ext}", diskScene("1", "/media/in/a.mp4", "One", 5000), diskScene("2", "/media/in/b.mp4", "Two", 5000))
	f.fail["f1"] = server.ErrBusy
	_, rep, err := run(true)
	if !errors.Is(err, server.ErrBusy) || !strings.Contains(rep.Stopped, "1 of 2") {
		t.Fatalf("%+v %v", rep, err)
	}
	if got := f.disk.Sorted(); strings.Join(got, " ") != "/media/in/a.mp4 /media/in/b.mp4" {
		t.Errorf("on disk: %v", got)
	}
}

// A run cut between the rename and the server's look: the next one has the
// server look, and brings the subtitles.
func TestARenameTheServerMissedIsFollowedNextTime(t *testing.T) {
	f, _, run := diskRig(t, "New/{title}.{ext}", diskScene("1", "/media/in/a.mp4", "One", 5000))
	delete(f.disk.Files, "/media/in/a.mp4")
	f.disk.Files["/media/New/One.mp4"], f.disk.Files["/media/in/a.en.srt"] = true, true
	f.fail["f1"] = errors.New("not recognised")
	if _, rep, err := run(true); err != nil || rep.Failed != 1 || rep.AlreadyThere != 0 {
		t.Fatalf("not followed: %+v %v", rep, err)
	}
	delete(f.fail, "f1")
	_, rep, err := run(true)
	if err != nil || rep.AlreadyThere != 1 || rep.SidecarsMoved != 1 || len(f.followed) != 1 {
		t.Fatalf("%+v %v, followed %v", rep, err, f.followed)
	}
}

func TestOutsideTheLibraryIsNotPossible(t *testing.T) {
	_, cfg, run := diskRig(t, "{title}.{ext}", diskScene("1", "/media/in/a.mp4", "One", 5000))
	cfg.Organize.BaseDir = "/elsewhere"
	if res, _, err := run(false); err != nil || res.NotPossible != 1 || !strings.Contains(res.Entries[0].Reason, "outside the library") {
		t.Errorf("%+v %v", res, err)
	}
}
