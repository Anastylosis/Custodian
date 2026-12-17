package reclaim

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/Anastylosis/Custodian/internal/ledger"
)

func r25Ledger(t *testing.T) *ledger.Ledger {
	t.Helper()
	l, err := ledger.Open(filepath.Join(t.TempDir(), "l.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = l.Close() })
	return l
}

func r25Log(t *testing.T, l *ledger.Ledger, kind string, ms ...ledger.Mutation) {
	t.Helper()
	ctx := context.Background()
	run, err := l.BeginRun(ctx, kind, "")
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range ms {
		m.RunID = run
		id, err := l.AppendMutation(ctx, m)
		if err != nil {
			t.Fatal(err)
		}
		if m.OK != nil {
			if err := l.MarkMutation(ctx, id, *m.OK, ""); err != nil {
				t.Fatal(err)
			}
		}
	}
}

func r25Applier(t *testing.T, l *ledger.Ledger, qdir string) *applier {
	t.Helper()
	dirs, err := l.QuarantineDirs(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return &applier{opts: Options{QuarantineDir: qdir}, oldDirs: dirs}
}

var r25True, r25False = true, false

// A Windows Stash's old quarantine dir is still recognised.
func TestR25WindowsOldQuarantineDir(t *testing.T) {
	l := r25Ledger(t)
	r25Log(t, l, "apply", ledger.Mutation{Kind: "move", Target: "file 1", From: `D:\lib\a.mp4`, To: `D:\_q\a.mp4`, OK: &r25True})
	a := r25Applier(t, l, `D:\_q2`)
	if got := a.quarantineOf(`D:\_q\b.mp4`); got == "" {
		t.Errorf("keeper in old quarantine D:\\_q accepted; QuarantineDirs = %q", a.oldDirs)
	}
}

// A wrong --quarantine-dir, fully undone, does not fence the library forever.
func TestR25UndoneQuarantineDirStillRefusesKeepers(t *testing.T) {
	l := r25Ledger(t)
	r25Log(t, l, "apply", ledger.Mutation{Kind: "move", Target: "file 1", From: "/data/new/a.mp4", To: "/data/videos/a.mp4", OK: &r25True})
	r25Log(t, l, "undo", ledger.Mutation{Kind: "undo:move", Target: "file 1", From: "/data/videos/a.mp4", To: "/data/new/a.mp4", OK: &r25True})
	a := r25Applier(t, l, "/data/_quarantine")
	if got := a.quarantineOf("/data/videos/studio/k.mp4"); got != "" {
		t.Errorf("after undo, every keeper under %s is still refused (oldDirs %q)", got, a.oldDirs)
	}
}

// A move Stash refused never made its folder a quarantine.
func TestR25FailedMoveMakesNoQuarantine(t *testing.T) {
	l := r25Ledger(t)
	r25Log(t, l, "apply", ledger.Mutation{Kind: "move", Target: "file 1", From: "/data/new/a.mp4", To: "/data/videos/a.mp4", OK: &r25False})
	a := r25Applier(t, l, "/data/_quarantine")
	if got := a.quarantineOf("/data/videos/studio/k.mp4"); got != "" {
		t.Errorf("failed move: every keeper under %s refused (oldDirs %q)", got, a.oldDirs)
	}
}
