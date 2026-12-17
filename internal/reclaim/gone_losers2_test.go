package reclaim

import (
	"testing"

	"github.com/Anastylosis/Custodian/internal/ledger"
	stash "github.com/Anastylosis/stash-go"
)

func TestAnotherFileAtALosersPathIsNotIt(t *testing.T) {
	scenes := []stash.Scene{
		scene("10", "/data/keep/other-name.mp4", 8<<30, withOshash("aaaaaaaaaaaaaaaa"), withDur(3600)),
		scene("11", "/data/keep/Studio - Title.mp4", 4<<30, withOshash("bbbbbbbbbbbbbbbb"), withDur(3600)),
	}
	f, c := newFakeStash(t, scenes...)
	l := newLedger(t)
	ab := "aaaaaaaaaaaaaaaa+bbbbbbbbbbbbbbbb"
	seedGroups(t, l, planned{ab, "10", scenes})
	if _, err := Apply(t.Context(), c, l, Options{Commit: true, BackupDir: t.TempDir()}); err != nil {
		t.Fatal(err)
	}
	last, _ := l.LastFiles(t.Context(), []string{"11"})
	t.Logf("ledger last files of 11 after apply: %+v", last["11"])
	// custodian file: keeper takes the canonical name the loser had
	f.mu.Lock()
	k := f.scenes["10"]
	k.Files[0].Path, k.Files[0].Basename = "/data/keep/Studio - Title.mp4", "Studio - Title.mp4"
	f.scenes["10"] = k
	delete(f.scenes, "11") // operator deletes the quarantined scene + file in Stash
	f.mu.Unlock()
	if err := l.SetFilePath(t.Context(), "f10", "/data/keep/Studio - Title.mp4"); err != nil {
		t.Fatal(err)
	}
	ageApplied(t, l)
	for i := 0; i < 2; i++ {
		if i == 1 { // a full sync in between
			r, _ := l.BeginRun(t.Context(), "full", "")
			f.mu.Lock()
			_ = l.UpsertScenes(t.Context(), r, []stash.Scene{f.scenes["10"]})
			f.mu.Unlock()
			_ = l.FinishRun(t.Context(), r, ledger.RunSummary{})
			lf, _ := l.LastFiles(t.Context(), []string{"11"})
			t.Logf("after sync, last files of 11: %+v", lf["11"])
		}
		prep, err := Prune(t.Context(), c, l, PruneOptions{Commit: true, BackupDir: t.TempDir()})
		for _, g := range prep.Groups {
			t.Logf("prune%d %s done=%v reason=%q err=%v", i, g.Signature, g.Done, g.Reason, err)
		}
		urep, _ := Undo(t.Context(), c, l, UndoOptions{Signature: ab, Commit: true})
		for _, g := range urep.Groups {
			t.Logf("undo%d done=%v skipped=%q errs=%v", i, g.Done, g.Reason, g.Errs)
		}
	}
	stuck := verdictOf(t, l, ab) == ledger.VerdictQuarantined
	// the only working exit: move the keeper's file off that path
	f.mu.Lock()
	k = f.scenes["10"]
	k.Files[0].Path = "/data/keep/elsewhere.mp4"
	f.scenes["10"] = k
	f.mu.Unlock()
	prep, _ := Prune(t.Context(), c, l, PruneOptions{Commit: true, BackupDir: t.TempDir()})
	for _, g := range prep.Groups {
		t.Logf("prune after moving keeper away: done=%v reason=%q", g.Done, g.Reason)
	}
	if v := verdictOf(t, l, ab); stuck {
		t.Errorf("prune named the keeper (scene 10) as holding the loser file and undo refused, until the keeper was moved off the path (no message names that); now %s", v)
	}
}

func TestAFileDroppedLongAgoIsNotACopy(t *testing.T) {
	old := scene("11", "/data/keep/b-extended.mp4", 4<<30, withOshash("eeeeeeeeeeeeeeee"), withDur(4000))
	old.Files[0].ID = "f11old"
	scenes := []stash.Scene{
		scene("10", "/data/keep/a.mp4", 8<<30, withOshash("aaaaaaaaaaaaaaaa"), withDur(3600)),
		scene("11", "/data/keep/b.mp4", 4<<30, withOshash("bbbbbbbbbbbbbbbb"), withDur(3600)),
	}
	// an earlier sync saw 11 holding the 4000 s file, later replaced
	f, c := newFakeStash(t, scenes...)
	l := newLedger(t)
	r0, _ := l.BeginRun(t.Context(), "full", "")
	if err := l.UpsertScenes(t.Context(), r0, []stash.Scene{old}); err != nil {
		t.Fatal(err)
	}
	_ = l.FinishRun(t.Context(), r0, ledger.RunSummary{})
	ab := "aaaaaaaaaaaaaaaa+bbbbbbbbbbbbbbbb"
	seedGroups(t, l, planned{ab, "10", scenes})
	if _, err := Apply(t.Context(), c, l, Options{Commit: true, BackupDir: t.TempDir()}); err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	delete(f.scenes, "11")
	f.mu.Unlock()
	ageApplied(t, l)
	prep, err := Prune(t.Context(), c, l, PruneOptions{Commit: true, BackupDir: t.TempDir()})
	for _, g := range prep.Groups {
		t.Logf("prune %s done=%v reason=%q settled=%q err=%v", g.Signature, g.Done, g.Reason, g.Settled, err)
	}
	m, _ := l.MergedLengths(t.Context(), []string{"10"})
	t.Logf("verdict=%s merged_length(10)=%v", verdictOf(t, l, ab), m)
	x := scene("13", "/data/keep/x.mp4", 9<<30, withOshash("dddddddddddddddd"), withDur(3590), func(sc *stash.Scene) { withRes(sc, 3840, 2160) })
	f.mu.Lock()
	f.scenes["13"] = x
	live := []stash.Scene{f.scenes["10"], x}
	f.mu.Unlock()
	ax := "aaaaaaaaaaaaaaaa+dddddddddddddddd"
	r2, _ := l.BeginRun(t.Context(), "full", "")
	_ = l.UpsertScenes(t.Context(), r2, live)
	_ = l.ReplaceGroups(t.Context(), r2, []ledger.Group{{Signature: ax, SceneIDs: []string{"10", "13"}, Verdict: ledger.VerdictCertain, Reason: "x"}})
	_ = l.FinishRun(t.Context(), r2, ledger.RunSummary{})
	t.Logf("plan ax: %v", planAll(t, l))
	g, _, _ := l.GroupBySignature(t.Context(), ax)
	for _, st := range g.Steps {
		t.Logf("  step %s: %s %s", st.Rule, st.Outcome, st.Detail)
	}
	for _, id := range []string{"10", "13"} { // follow the message: groups complete <id>
		if err := l.MarkComplete(t.Context(), id, "whole", "2026-12-17T00:00:00Z"); err != nil {
			t.Logf("complete %s: %v", id, err)
		}
	}
	t.Logf("plan ax after groups complete 10 and 13: %v", planAll(t, l))
	if m["10"] > 3600 {
		t.Errorf("keeper held to %v s, a file the loser dropped before the group was judged", m["10"])
	}
}

func TestKeepingARehomedFileCanBeReleased(t *testing.T) {
	scenes := []stash.Scene{
		scene("10", "/data/keep/a.mp4", 8<<30, withOshash("aaaaaaaaaaaaaaaa"), withDur(3600)),
		scene("11", "/data/keep/b.mp4", 4<<30, withOshash("bbbbbbbbbbbbbbbb"), withDur(3600)),
	}
	f, c := newFakeStash(t, scenes...)
	l := newLedger(t)
	ab := "aaaaaaaaaaaaaaaa+bbbbbbbbbbbbbbbb"
	seedGroups(t, l, planned{ab, "10", scenes})
	if _, err := Apply(t.Context(), c, l, Options{Commit: true, BackupDir: t.TempDir()}); err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	sc := f.scenes["11"]
	delete(f.scenes, "11")
	sc.ID, sc.Tags = "99", nil
	sc.Files[0].Path = "/data/keep/b-rescued.mp4"
	f.scenes["99"] = sc
	f.mu.Unlock()
	run, _ := l.BeginRun(t.Context(), "full", "")
	_ = l.UpsertScenes(t.Context(), run, []stash.Scene{f.scenes["10"], sc})
	_ = l.FinishRun(t.Context(), run, ledger.RunSummary{})
	ageApplied(t, l)
	for i := 0; i < 2; i++ { // keep it, prune again; try the undo
		prep, _ := Prune(t.Context(), c, l, PruneOptions{Commit: true, BackupDir: t.TempDir()})
		for _, g := range prep.Groups {
			t.Logf("prune%d done=%v reason=%q", i, g.Done, g.Reason)
		}
		urep, _ := Undo(t.Context(), c, l, UndoOptions{Signature: ab, Commit: true})
		for _, g := range urep.Groups {
			t.Logf("undo%d done=%v skipped=%q errs=%v", i, g.Done, g.Reason, g.Errs)
		}
	}
	if verdictOf(t, l, ab) == ledger.VerdictQuarantined {
		t.Errorf("kept the rescued file as told; group stays quarantined, prune and undo refuse")
	}
}

func TestAStrandedGoneLoserIsTouchedInAnyOrder(t *testing.T) {
	for _, order := range [][2]string{{"11", "12"}, {"12", "11"}} {
		gone, other := order[0], order[1]
		scenes := []stash.Scene{
			scene("10", "/data/keep/a.mp4", 8<<30, withOshash("aaaaaaaaaaaaaaaa"), withDur(3600)),
			scene("11", "/data/keep/b.mp4", 4<<30, withOshash("bbbbbbbbbbbbbbbb"), withDur(3600)),
			scene("12", "/data/keep/c.mp4", 2<<30, withOshash("cccccccccccccccc"), withDur(3600)),
		}
		f, c := newFakeStash(t, scenes...)
		l := newLedger(t)
		abc := "aaaaaaaaaaaaaaaa+bbbbbbbbbbbbbbbb+cccccccccccccccc"
		seedGroups(t, l, planned{abc, "10", scenes})
		run, _ := l.BeginRun(t.Context(), "apply", "")
		ok := true
		for _, id := range []string{"11", "12"} {
			for _, m := range []ledger.Mutation{
				{RunID: run, Kind: "tag", Target: "scene " + id, To: DefaultTag},
				{RunID: run, Kind: "move", Target: "file f" + id, From: f.scenes[id].Files[0].Path, To: "/data/_quarantine/" + baseOf(f.scenes[id].Files[0].Path)},
			} {
				mid, _ := l.AppendMutation(t.Context(), m)
				_ = l.MarkMutation(t.Context(), mid, ok, "")
			}
		}
		_ = l.FinishRun(t.Context(), run, ledger.RunSummary{})
		f.mu.Lock()
		o := f.scenes[other]
		o.Files[0].Path = "/data/_quarantine/" + baseOf(o.Files[0].Path)
		o.Tags = append(o.Tags, stash.Tag{ID: "tag-1", Name: DefaultTag})
		f.scenes[other] = o
		delete(f.scenes, gone)
		f.mu.Unlock()
		urep, _ := Undo(t.Context(), c, l, UndoOptions{Signature: abc, Commit: true})
		for _, g := range urep.Groups {
			for _, lr := range g.Losers {
				t.Logf("gone=%s loser %s notes=%v errs=%v", gone, lr.SceneID, lr.Notes, lr.Errs)
			}
			t.Logf("gone=%s undo done=%v reason=%q verdict after=%s", gone, g.Done, g.Reason, verdictOf(t, l, abc))
		}
	}
}
