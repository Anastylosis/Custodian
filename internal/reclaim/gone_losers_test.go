package reclaim

import (
	"testing"
	"time"

	"github.com/Anastylosis/Custodian/internal/ledger"
	stash "github.com/Anastylosis/stash-go"
)

func ageApplied(t *testing.T, l *ledger.Ledger) {
	if _, err := l.DB().Exec(`UPDATE run SET started_at = ?`, time.Now().UTC().Add(-90*24*time.Hour).Format(time.RFC3339)); err != nil {
		t.Fatal(err)
	}
}

func TestAGroupWhoseApplyMovedNothingCanBeReleased(t *testing.T) {
	scenes := []stash.Scene{
		scene("10", "/data/keep/a.mp4", 8<<30, withOshash("aaaaaaaaaaaaaaaa"), withDur(3600)),
		scene("11", "/data/keep/b.mp4", 4<<30, withOshash("bbbbbbbbbbbbbbbb"), withDur(3600), withTag("fav")),
		scene("12", "/data/keep/c.mp4", 2<<30, withOshash("cccccccccccccccc"), withDur(3600)),
	}
	f, c := newFakeStash(t, scenes...)
	l := newLedger(t)
	ab, ac := "aaaaaaaaaaaaaaaa+bbbbbbbbbbbbbbbb", "aaaaaaaaaaaaaaaa+cccccccccccccccc"
	seedGroups(t, l, planned{ab, "10", scenes[:2]})
	f.failOn["sceneUpdate"] = "boom"
	rep, err := Apply(t.Context(), c, l, Options{Commit: true, BackupDir: t.TempDir()})
	for _, g := range rep.Groups {
		t.Logf("apply %s done=%v recorded=%v errs=%v notes=%v err=%v", g.Signature, g.Done, g.Recorded, g.Errs, g.Notes, err)
	}
	delete(f.failOn, "sceneUpdate")
	files, _ := l.AppliedFiles(t.Context(), ab)
	t.Logf("verdict=%s applied_file rows=%d", verdictOf(t, l, ab), len(files))
	// operator removes loser 11 in Stash by hand (merge into 10)
	f.mu.Lock()
	k := f.scenes["10"]
	k.Files = append(k.Files, f.scenes["11"].Files...)
	delete(f.scenes, "11")
	k.Files = k.Files[:1] // and deletes its file
	f.scenes["10"] = k
	f.mu.Unlock()
	ageApplied(t, l)
	stuck := true
	for i := 0; i < 2; i++ {
		prep, err := Prune(t.Context(), c, l, PruneOptions{Commit: true, BackupDir: t.TempDir()})
		for _, g := range prep.Groups {
			t.Logf("prune%d %s done=%v reason=%q err=%v", i, g.Signature, g.Done, g.Reason, err)
		}
		urep, _ := Undo(t.Context(), c, l, UndoOptions{Signature: ab, Commit: true})
		for _, g := range urep.Groups {
			t.Logf("undo%d done=%v skipped=%q errs=%v", i, g.Done, g.Reason, g.Errs)
		}
		if v := verdictOf(t, l, ab); v != ledger.VerdictQuarantined {
			stuck = false
		}
	}
	// the stuck keeper pins any group that would quarantine it
	seed := func() {
		rid, _ := l.BeginRun(t.Context(), "full", "")
		_ = l.UpsertScenes(t.Context(), rid, []stash.Scene{f.scenes["10"], f.scenes["12"]})
		if err := l.ReplaceGroups(t.Context(), rid, []ledger.Group{{Signature: ac, SceneIDs: []string{"10", "12"}, Verdict: ledger.VerdictCertain, Reason: "x"}}); err != nil {
			t.Fatal(err)
		}
		_ = l.SetChoice(t.Context(), ac, "12", []string{"10"}, nil)
		_ = l.FinishRun(t.Context(), rid, ledger.RunSummary{})
	}
	seed()
	rep, _ = Apply(t.Context(), c, l, Options{Commit: true, BackupDir: t.TempDir()})
	for _, g := range rep.Groups {
		t.Logf("apply ac %s done=%v reason=%q", g.Signature, g.Done, g.Reason)
	}
	if stuck {
		t.Errorf("group %s stuck quarantined: prune refuses, undo errors, no command named clears it", ab)
	}
}

func TestARevivedGroupLosesItsStaleKeeper(t *testing.T) {
	scenes := []stash.Scene{
		scene("10", "/data/keep/a.mp4", 8<<30, withOshash("aaaaaaaaaaaaaaaa"), withDur(3600), func(sc *stash.Scene) { withRes(sc, 3840, 2160) }),
		scene("11", "/data/keep/b.mp4", 4<<30, withOshash("bbbbbbbbbbbbbbbb"), withDur(3620)),
		scene("12", "/data/keep/c.mp4", 1<<30, withOshash("0000000000000000"), withDur(3700), func(sc *stash.Scene) { withRes(sc, 1280, 720) }),
	}
	_, c := newFakeStash(t, scenes...)
	l := newLedger(t)
	ab, abc := "aaaaaaaaaaaaaaaa+bbbbbbbbbbbbbbbb", "0000000000000000+aaaaaaaaaaaaaaaa+bbbbbbbbbbbbbbbb"
	big := ledger.Group{Signature: abc, SceneIDs: []string{"10", "11", "12"}, Verdict: ledger.VerdictCertain, Reason: "x"}
	small := ledger.Group{Signature: ab, SceneIDs: []string{"10", "11"}, Verdict: ledger.VerdictCertain, Reason: "x"}
	scan := func(gs ...ledger.Group) {
		rid, _ := l.BeginRun(t.Context(), "full", "")
		_ = l.UpsertScenes(t.Context(), rid, scenes)
		if err := l.ReplaceGroups(t.Context(), rid, gs); err != nil {
			t.Fatal(err)
		}
		_ = l.FinishRun(t.Context(), rid, ledger.RunSummary{})
	}
	scan(big, small)
	t.Logf("plan1 %v", planAll(t, l))
	scan(small) // scan --generators <small's>
	t.Logf("plan2 %v", planAll(t, l))
	scan(big, small)
	gb, _, _ := l.GroupBySignature(t.Context(), abc)
	gs, _, _ := l.GroupBySignature(t.Context(), ab)
	t.Logf("after full scan: abc keeper=%q ab keeper=%q", gb.Keeper, gs.Keeper)
	done := false
	for i := 0; i < 2; i++ { // follow "apply and prune that group first"
		rep, err := Apply(t.Context(), c, l, Options{Commit: true, BackupDir: t.TempDir()})
		for _, g := range rep.Groups {
			t.Logf("apply%d %s done=%v reason=%q err=%v", i, g.Signature, g.Done, g.Reason, err)
			done = done || g.Done
		}
	}
	if !done && gb.Keeper != "" && gs.Keeper != "" {
		t.Errorf("revived %s and %s both hold keepers and refuse each other; the named next step (apply that group) is refused", abc, ab)
	}
	t.Logf("then plan: %v", planAll(t, l))
	rep, _ := Apply(t.Context(), c, l, Options{Commit: true, BackupDir: t.TempDir()})
	for _, g := range rep.Groups {
		t.Logf("apply-after-plan %s done=%v reason=%q", g.Signature, g.Done, g.Reason)
	}
}

func TestPruneHoldsAFileTheLedgerSeesRehomed(t *testing.T) {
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
	sc.Files[0].Path = "/data/keep/b-rescued.mp4" // moved out of quarantine by hand, same file id
	f.scenes["99"] = sc
	f.mu.Unlock()
	run, _ := l.BeginRun(t.Context(), "full", "")
	if err := l.UpsertScenes(t.Context(), run, []stash.Scene{sc}); err != nil { // the sync since
		t.Fatal(err)
	}
	ageApplied(t, l)
	prep, err := Prune(t.Context(), c, l, PruneOptions{Commit: true, BackupDir: t.TempDir()})
	for _, g := range prep.Groups {
		t.Logf("prune %s done=%v reason=%q settled=%q err=%v", g.Signature, g.Done, g.Reason, g.Settled, err)
	}
	if verdictOf(t, l, ab) == ledger.VerdictReclaimed {
		t.Errorf("settled reclaimed while file f11 lives on under scene 99 at %s", sc.Files[0].Path)
	}
}

func TestAPartWayApplyKeepsEveryLosersLength(t *testing.T) {
	scenes := []stash.Scene{
		scene("10", "/data/keep/a.mp4", 8<<30, withOshash("aaaaaaaaaaaaaaaa"), withDur(3570)),
		scene("11", "/data/keep/b.mp4", 4<<30, withOshash("bbbbbbbbbbbbbbbb"), withDur(3570)),
		scene("12", "/data/keep/c.mp4", 2<<30, withOshash("cccccccccccccccc"), withDur(3640)),
		scene("13", "/data/keep/x.mp4", 9<<30, withOshash("dddddddddddddddd"), withDur(3500), func(sc *stash.Scene) { withRes(sc, 3840, 2160) }),
	}
	f, c := newFakeStash(t, scenes[:3]...)
	l := newLedger(t)
	abc := "aaaaaaaaaaaaaaaa+bbbbbbbbbbbbbbbb+cccccccccccccccc"
	seedGroups(t, l, planned{abc, "10", scenes[:3]})
	f.failNth["moveFiles"] = 1
	rep, _ := Apply(t.Context(), c, l, Options{Commit: true, BackupDir: t.TempDir()})
	for _, g := range rep.Groups {
		t.Logf("apply %s done=%v errs=%v", g.Signature, g.Done, g.Errs)
	}
	rows, _ := l.AppliedFiles(t.Context(), abc)
	t.Logf("applied_file rows=%+v", rows)
	f.mu.Lock()
	delete(f.scenes, "11")
	delete(f.scenes, "12") // the operator deletes both losers in Stash
	f.scenes["13"] = scenes[3]
	f.mu.Unlock()
	ageApplied(t, l)
	prep, err := Prune(t.Context(), c, l, PruneOptions{Commit: true, BackupDir: t.TempDir()})
	for _, g := range prep.Groups {
		t.Logf("prune %s done=%v reason=%q settled=%q err=%v", g.Signature, g.Done, g.Reason, g.Settled, err)
	}
	m, _ := l.MergedLengths(t.Context(), []string{"10"})
	t.Logf("verdict=%s merged_length(10)=%v", verdictOf(t, l, abc), m)
	// the next scan pairs the keeper with a 4K copy X at 3500
	ax := "aaaaaaaaaaaaaaaa+dddddddddddddddd"
	rid, _ := l.BeginRun(t.Context(), "full", "")
	f.mu.Lock()
	live := []stash.Scene{f.scenes["10"], f.scenes["13"]}
	f.mu.Unlock()
	_ = l.UpsertScenes(t.Context(), rid, live)
	if err := l.ReplaceGroups(t.Context(), rid, []ledger.Group{{Signature: ax, SceneIDs: []string{"10", "13"}, Verdict: ledger.VerdictCertain, Reason: "x"}}); err != nil {
		t.Fatal(err)
	}
	_ = l.FinishRun(t.Context(), rid, ledger.RunSummary{})
	k := planAll(t, l)[ax]
	rep, _ = Apply(t.Context(), c, l, Options{Commit: true, BackupDir: t.TempDir()})
	for _, g := range rep.Groups {
		t.Logf("apply ax keeper=%s done=%v reason=%q", g.Keeper, g.Done, g.Reason)
	}
	if verdictOf(t, l, abc) == ledger.VerdictReclaimed && m["10"] < 3640 && k == "13" {
		t.Errorf("settled without 12's 3640 s; X (3500) kept over the 3570 keeper that was within the line of 3640")
	}
}
