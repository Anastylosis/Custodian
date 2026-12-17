package ledger

import (
	"context"
	"testing"

	stash "github.com/Anastylosis/stash-go"
)

func r27Move(t *testing.T, l *Ledger, runKind, kind, file, from, to string, ok bool) {
	t.Helper()
	ctx := context.Background()
	run, err := l.BeginRun(ctx, runKind, "")
	if err != nil {
		t.Fatal(err)
	}
	id, err := l.AppendMutation(ctx, Mutation{RunID: run, Kind: kind, Target: "file " + file, From: from, To: to})
	if err != nil {
		t.Fatal(err)
	}
	if err := l.MarkMutation(ctx, id, ok, ""); err != nil {
		t.Fatal(err)
	}
}

func r27Sync(t *testing.T, l *Ledger, files map[string]string) {
	t.Helper()
	ctx := context.Background()
	run, err := l.BeginRun(ctx, "full", "")
	if err != nil {
		t.Fatal(err)
	}
	var scenes []stash.Scene
	for id, p := range files {
		scenes = append(scenes, stash.Scene{ID: "s" + id, Files: []stash.File{fileWithPhash(id, p, 1, "")}})
	}
	if err := l.UpsertScenes(ctx, run, scenes); err != nil {
		t.Fatal(err)
	}
}

// F1a: a mistaken --quarantine-dir that holds the loser's own folder. Undo
// puts the file back where it was, still inside that folder: fenced for good.
func TestR27UndoneMistakenDirAboveOriginStaysFenced(t *testing.T) {
	l := newTestLedger(t)
	r27Move(t, l, "apply", "move", "1", "/data/videos/studio/a.mp4", "/data/videos/a.mp4", true)
	r27Move(t, l, "undo", "undo:move", "1", "/data/videos/a.mp4", "/data/videos/studio/a.mp4", true)
	r27Sync(t, l, map[string]string{"1": "/data/videos/studio/a.mp4", "2": "/data/videos/studio/b.mp4"})

	dirs, err := l.QuarantineDirs(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(dirs) != 0 {
		t.Errorf("after a full undo QuarantineDirs = %q: the library folder stays quarantine", dirs)
	}
	gap, err := l.QuarantineGap(context.Background(), "/data/_quarantine")
	if err != nil {
		t.Fatal(err)
	}
	if gap.Count != 0 {
		t.Errorf("doctor reports library files as foreign quarantine: %q", gap.Paths)
	}
}

// F1b: undone from a staging dir, then filed by the operator into the folder
// the mistaken quarantine named, under the same name: fenced again.
func TestR27UndoneThenFiledIntoMistakenDirFences(t *testing.T) {
	l := newTestLedger(t)
	r27Move(t, l, "apply", "move", "1", "/data/tmp/a.mp4", "/data/videos/a.mp4", true)
	r27Move(t, l, "undo", "undo:move", "1", "/data/videos/a.mp4", "/data/tmp/a.mp4", true)
	r27Sync(t, l, map[string]string{"1": "/data/videos/a.mp4", "2": "/data/videos/b.mp4"})

	dirs, err := l.QuarantineDirs(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(dirs) != 0 {
		t.Errorf("undone, then filed by hand: QuarantineDirs = %q", dirs)
	}
}

// F1c: a move Stash refused (ok=0) fences its folder once any file later sits
// at the name it was refused at.
func TestR27RefusedMoveFencesOnceNameTaken(t *testing.T) {
	l := newTestLedger(t)
	r27Move(t, l, "apply", "move", "1", "/data/tmp/a.mp4", "/data/videos/a.mp4", false)
	r27Sync(t, l, map[string]string{"1": "/data/tmp/a.mp4", "7": "/data/videos/a.mp4"})
	dirs, err := l.QuarantineDirs(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(dirs) != 0 {
		t.Errorf("refused move: QuarantineDirs = %q", dirs)
	}
}

// F1d: undone back to staging, later filed by organize anywhere under the
// folder the mistaken quarantine named: the whole folder is fenced again.
func TestR27UndoneThenFiledUnderMistakenDirFences(t *testing.T) {
	l := newTestLedger(t)
	r27Move(t, l, "apply", "move", "1", "/data/tmp/a.mp4", "/data/a.mp4", true)
	r27Move(t, l, "undo", "undo:move", "1", "/data/a.mp4", "/data/tmp/a.mp4", true)
	r27Sync(t, l, map[string]string{"1": "/data/Studio/a.mp4", "2": "/data/Other/b.mp4"})
	dirs, err := l.QuarantineDirs(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(dirs) != 0 {
		t.Errorf("undone, then filed: QuarantineDirs = %q (library root fenced)", dirs)
	}
}

// F2b: prune merged and deleted, no sync yet: doctor lists the deleted files.
func TestR27DoctorAfterPruneBeforeSync(t *testing.T) {
	ctx := context.Background()
	l := newTestLedger(t)
	r27Sync(t, l, map[string]string{"f1": "/data/lib/a.mp4", "f2": "/data/_q/b.mp4"})
	run, err := l.BeginRun(ctx, "full", "")
	if err != nil {
		t.Fatal(err)
	}
	if err := l.ReplaceGroups(ctx, run, []Group{{Signature: "g", SceneIDs: []string{"sf1", "sf2"}, Verdict: VerdictQuarantined}}); err != nil {
		t.Fatal(err)
	}
	if err := l.RecordApplied(ctx, "g", AppliedFile{SceneID: "sf2", FileID: "f2", Path: "/data/_q/b.mp4"}); err != nil {
		t.Fatal(err)
	}
	r27Move(t, l, "apply", "move", "f2", "/data/lib/b.mp4", "/data/_q/b.mp4", true)
	r27Move(t, l, "prune", "delete", "f2", "/data/_q/b.mp4", "", true)
	if err := l.SetOutcome(ctx, "g", VerdictReclaimed, 0); err != nil {
		t.Fatal(err)
	}
	gap, err := l.QuarantineGap(ctx, "/data/_q")
	if err != nil {
		t.Fatal(err)
	}
	if gap.Count != 0 {
		t.Errorf("right after prune doctor says %d foreign: %q (already deleted)", gap.Count, gap.Paths)
	}
}

// F4: a group quarantined by a build that kept no applied_file rows: its
// losers, still in quarantine and still held by the group, read as foreign.
func TestR27DoctorOlderBuildGroup(t *testing.T) {
	ctx := context.Background()
	l := newTestLedger(t)
	r27Sync(t, l, map[string]string{"f1": "/data/lib/a.mp4", "f2": "/data/_q/b.mp4"})
	run, err := l.BeginRun(ctx, "full", "")
	if err != nil {
		t.Fatal(err)
	}
	if err := l.ReplaceGroups(ctx, run, []Group{{Signature: "g", SceneIDs: []string{"sf1", "sf2"}, Verdict: VerdictQuarantined}}); err != nil {
		t.Fatal(err)
	}
	r27Move(t, l, "apply", "move", "f2", "/data/lib/b.mp4", "/data/_q/b.mp4", true)
	gap, err := l.QuarantineGap(ctx, "/data/_q")
	if err != nil {
		t.Fatal(err)
	}
	if gap.Count != 0 {
		t.Errorf("older-build quarantined group: doctor says foreign %q", gap.Paths)
	}
}

// F2: undo (or prune) ran, sync not yet: the files are home (or deleted), the
// ledger still has them in quarantine, and doctor calls each one foreign.
func TestR27DoctorAfterUndoBeforeSync(t *testing.T) {
	ctx := context.Background()
	l := newTestLedger(t)
	r27Sync(t, l, map[string]string{"f1": "/data/lib/a.mp4", "f2": "/data/lib/b.mp4"})
	run, err := l.BeginRun(ctx, "full", "")
	if err != nil {
		t.Fatal(err)
	}
	if err := l.ReplaceGroups(ctx, run, []Group{{Signature: "g", SceneIDs: []string{"sf1", "sf2"}, Verdict: VerdictQuarantined}}); err != nil {
		t.Fatal(err)
	}
	if err := l.RecordApplied(ctx, "g", AppliedFile{SceneID: "sf2", FileID: "f2", Path: "/data/_q/b.mp4"}); err != nil {
		t.Fatal(err)
	}
	r27Move(t, l, "apply", "move", "f2", "/data/lib/b.mp4", "/data/_q/b.mp4", true)
	r27Sync(t, l, map[string]string{"f1": "/data/lib/a.mp4", "f2": "/data/_q/b.mp4"})

	// undo: file goes home, group released; no sync yet.
	r27Move(t, l, "undo", "undo:move", "f2", "/data/_q/b.mp4", "/data/lib/b.mp4", true)
	if err := l.SetOutcome(ctx, "g", VerdictCertain, 0); err != nil {
		t.Fatal(err)
	}
	if err := l.ForgetApplied(ctx, "g"); err != nil {
		t.Fatal(err)
	}
	gap, err := l.QuarantineGap(ctx, "/data/_q")
	if err != nil {
		t.Fatal(err)
	}
	if gap.Count != 0 {
		t.Errorf("right after undo doctor says %d foreign: %q (the file is back in the library)", gap.Count, gap.Paths)
	}
}
