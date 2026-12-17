package sidecar

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/Anastylosis/Custodian/internal/pathmap"
	"github.com/Anastylosis/Custodian/internal/vfs"
)

func TestWatch(t *testing.T) {
	notVisible := fmt.Errorf("%w: /data/a/clip.mp4", ErrVideoNotVisible)
	down := fmt.Errorf("%w: connection lost", vfs.ErrBackendDown)
	ordinary := errors.New("list \"/lib/a\": permission denied")

	type step struct {
		err      error
		wantSkip bool
		wantStop bool
	}
	for _, tc := range []struct {
		name  string
		steps []step
	}{
		{"a clean run never stops", []step{{nil, false, false}, {nil, false, false}}},
		{"an ordinary error is noted, not acted on", []step{
			{ordinary, false, false}, {ordinary, false, false}, {nil, false, false}, {ordinary, false, false},
		}},
		{"one unreadable folder never stops the run", []step{
			{ordinary, false, false}, {ordinary, false, false}, {ordinary, false, false}, {ordinary, false, false},
		}},
		{"two unreadable folders taking turns never stop the run", []step{
			{errors.New("list /lib/a: permission denied"), false, false},
			{errors.New("list /lib/b: permission denied"), false, false},
			{errors.New("list /lib/a: permission denied"), false, false},
			{errors.New("list /lib/b: permission denied"), false, false},
		}},
		{"three folders failing in a row are a backend gone", []step{
			{errors.New("list /lib/a: input/output error"), false, false},
			{errors.New("list /lib/b: input/output error"), false, false},
			{errors.New("list /lib/c: input/output error"), true, true},
		}},
		{"a dead backend stops the run at once", []step{{nil, false, false}, {down, true, true}}},
		{"one stale path skips that video only", []step{{notVisible, true, false}, {nil, false, false}}},
		{"three in a row is the library, not the files", []step{
			{notVisible, true, false}, {notVisible, true, false}, {notVisible, true, true},
		}},
		{"a video that is seen breaks the streak", []step{
			{notVisible, true, false}, {notVisible, true, false}, {nil, false, false},
			{notVisible, true, false}, {notVisible, true, false}, {nil, false, false},
		}},
		{"an ordinary error does not break the streak", []step{
			{notVisible, true, false}, {notVisible, true, false}, {ordinary, false, false}, {notVisible, true, true},
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var w Watch
			for i, s := range tc.steps {
				if got := w.Observe(s.err); got != s.wantSkip {
					t.Errorf("step %d: Observe(%v) = %v, want %v", i, s.err, got, s.wantSkip)
				}
				if got := w.Stopped() != nil; got != s.wantStop {
					t.Errorf("step %d: Stopped() = %v, want stopped=%v", i, w.Stopped(), s.wantStop)
				}
			}
		})
	}
}

// The stop reason is what the user reads when a run ends early: it must keep
// the cause reachable and, once set, not be replaced by a later one.
func TestWatch_StoppedKeepsItsCause(t *testing.T) {
	var w Watch
	down := fmt.Errorf("%w: connection lost", vfs.ErrBackendDown)
	w.Observe(down)
	w.Observe(fmt.Errorf("%w: later", ErrVideoNotVisible))
	if !errors.Is(w.Stopped(), vfs.ErrBackendDown) {
		t.Fatalf("Stopped() = %v, want it to wrap ErrBackendDown", w.Stopped())
	}

	var v Watch
	for range MaxNotVisibleInARow {
		v.Observe(fmt.Errorf("%w: /data/a/clip.mp4", ErrVideoNotVisible))
	}
	if !errors.Is(v.Stopped(), ErrVideoNotVisible) {
		t.Fatalf("Stopped() = %v, want it to wrap ErrVideoNotVisible", v.Stopped())
	}
}

// A nil *Watch is what a caller with no run-wide state holds; it must behave
// like a fresh one that never stops rather than panic.
func TestWatch_NilNeverStops(t *testing.T) {
	var w *Watch
	if !w.Observe(fmt.Errorf("%w: x", ErrVideoNotVisible)) {
		t.Error("a nil Watch must still refuse a video that is not visible")
	}
	if w.Stopped() != nil {
		t.Errorf("nil Watch Stopped() = %v, want nil", w.Stopped())
	}
}

// A backend that fails every folder with the same text still stops the run:
// Plan names the folder.
func TestWatchStopsOnAnOutageThatNeverNamesTheFolder(t *testing.T) {
	mp, err := pathmap.New(nil)
	if err != nil {
		t.Fatal(err)
	}
	mv, err := NewMover(sameErrFS{vfs.NewMem()}, mp, nil)
	if err != nil {
		t.Fatal(err)
	}
	var w Watch
	for i, dir := range []string{"/a", "/b", "/c"} {
		_, err := mv.Plan(context.Background(), dir+"/clip.mp4", "/k/keep.mp4")
		w.Observe(err)
		if stopped := w.Stopped() != nil; stopped != (i == 2) {
			t.Fatalf("after folder %d: stopped = %v (%v)", i+1, stopped, err)
		}
	}
}

type sameErrFS struct{ *vfs.Mem }

func (sameErrFS) ReadDir(context.Context, string) ([]vfs.Entry, error) {
	return nil, errors.New("refused by the plugin: no message")
}

// A folder by the video's name is not the video.
func TestFindDoesNotTakeAFolderForTheVideo(t *testing.T) {
	mp, err := pathmap.New(nil)
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(t.TempDir(), "1.mp4")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	mv, err := NewMover(vfs.NewLocal(), mp, nil)
	if err != nil {
		t.Fatal(err)
	}
	if st, err := mv.Find(context.Background(), dir, 0); err != nil || st != FileAbsent {
		t.Errorf("Find = %v, %v; want absent", st, err)
	}
}

func TestFindHandlesFoldersAndNormalisations(t *testing.T) {
	mp, err := pathmap.New(nil)
	if err != nil {
		t.Fatal(err)
	}
	mv, err := NewMover(vfs.NewMem("/d/foo.mp4/x", "/d/Zoe\u0308.mp4/x", "/d/Zo\u00eb.mp4"), mp, nil)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if st, _ := mv.Find(ctx, "/d/Foo.mp4", 0); st != FileAbsent {
		t.Errorf("Find(Foo.mp4) = %v; a folder differing in case is not the video", st)
	}
	if st, _ := mv.Find(ctx, "/d/Zo\u00eb.mp4", 0); st != FilePresent {
		t.Errorf("Find(NFC Zoë.mp4) = %v; the file must win over an NFD folder", st)
	}
}
