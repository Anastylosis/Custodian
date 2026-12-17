package reclaim

import (
	"strings"
	"testing"
	"time"

	"github.com/Anastylosis/Custodian/internal/ledger"
	stash "github.com/Anastylosis/stash-go"
)

func setVerdict(t *testing.T, l *ledger.Ledger, sig, v string) {
	t.Helper()
	if _, err := l.DB().Exec(`UPDATE candidate_group SET verdict = ? WHERE signature = ?`, v, sig); err != nil {
		t.Fatal(err)
	}
}

func overlapScenes() []stash.Scene {
	return []stash.Scene{
		scene("10", "/data/keep/a.mp4", 8<<30, withOshash("aaaaaaaaaaaaaaaa"), withDur(3500), func(sc *stash.Scene) { withRes(sc, 3840, 2160) }),
		scene("11", "/data/keep/b.mp4", 4<<30, withOshash("bbbbbbbbbbbbbbbb"), withDur(3570)),
		scene("12", "/data/keep/c.mp4", 1<<30, withOshash("0000000000000000"), withDur(3640), func(sc *stash.Scene) { withRes(sc, 1280, 720) }),
	}
}

func TestCertainAndPartialOverlapsDecideOnce(t *testing.T) {
	scenes := overlapScenes()
	_, c := newFakeStash(t, scenes...)
	l := newLedger(t)
	ab, abc := "aaaaaaaaaaaaaaaa+bbbbbbbbbbbbbbbb", "0000000000000000+aaaaaaaaaaaaaaaa+bbbbbbbbbbbbbbbb"
	runID, _ := l.BeginRun(t.Context(), "full", "")
	if err := l.UpsertScenes(t.Context(), runID, scenes); err != nil {
		t.Fatal(err)
	}
	ev := func(id string) ledger.Evidence {
		return ledger.Evidence{Generator: "canonical_duration", Kind: "canonical_duration", Detail: id + ": stash-box: 3500s actual vs 3500s canonical (match)"}
	}
	if err := l.ReplaceGroups(t.Context(), runID, []ledger.Group{
		{Signature: abc, SceneIDs: []string{"10", "11", "12"}, Verdict: ledger.VerdictCertain, Reason: "x"},
		{Signature: ab, SceneIDs: []string{"10", "11"}, Verdict: ledger.VerdictPartial, Reason: "x", Evidence: []ledger.Evidence{ev("10"), ev("11")}},
	}); err != nil {
		t.Fatal(err)
	}
	_ = l.FinishRun(t.Context(), runID, ledger.RunSummary{})
	kc := planVerdict(t, l, ledger.VerdictCertain)
	kp := planVerdict(t, l, ledger.VerdictPartial)
	t.Logf("plan certain %v; plan --verdict partial %v", kc, kp)
	for round := 0; round < 3; round++ {
		rep, err := Apply(t.Context(), c, l, Options{Commit: true, BackupDir: t.TempDir()})
		if err != nil {
			t.Fatal(err)
		}
		for _, g := range rep.Groups {
			t.Logf("apply%d %s done=%v reason=%q", round, g.Signature, g.Done, g.Reason)
			if g.Done {
				return
			}
		}
		// the named way out: plan again (both verdicts)
		planVerdict(t, l, ledger.VerdictCertain)
		planVerdict(t, l, ledger.VerdictPartial)
	}
	t.Errorf("certain %s and partial %s block each other for good", abc, ab)
}

func TestAConflictedGroupDoesNotBlockACertainOne(t *testing.T) {
	scenes := overlapScenes()
	_, c := newFakeStash(t, scenes...)
	l := newLedger(t)
	ab, abc := "aaaaaaaaaaaaaaaa+bbbbbbbbbbbbbbbb", "0000000000000000+aaaaaaaaaaaaaaaa+bbbbbbbbbbbbbbbb"
	seedGroups(t, l, planned{ab, "10", scenes[:2]}, planned{abc, "11", scenes})
	setVerdict(t, l, abc, ledger.VerdictConflicted)
	t.Logf("plan --verdict conflicted %v", planVerdict(t, l, ledger.VerdictConflicted))
	t.Logf("plan %v", planVerdict(t, l, ledger.VerdictCertain))
	for round := 0; round < 2; round++ {
		rep, err := Apply(t.Context(), c, l, Options{Commit: true, BackupDir: t.TempDir()})
		if err != nil {
			t.Fatal(err)
		}
		for _, g := range rep.Groups {
			t.Logf("apply%d %s done=%v reason=%q", round, g.Signature, g.Done, g.Reason)
			if g.Done {
				return
			}
			if strings.Contains(g.Reason, abc) {
				// following the message: apply that group — apply never picks a conflicted group
				t.Logf("apply only reads certain/partial; %s is %s", abc, verdictOf(t, l, abc))
			}
		}
		planVerdict(t, l, ledger.VerdictCertain)
	}
	dismissForTest(t, l, abc)
	t.Logf("after dismiss: ab=%s abc=%s", verdictOf(t, l, ab), verdictOf(t, l, abc))
	rep, _ := Apply(t.Context(), c, l, Options{Commit: true, BackupDir: t.TempDir()})
	for _, g := range rep.Groups {
		t.Logf("after dismissing conflicted: apply %s done=%v reason=%q", g.Signature, g.Done, g.Reason)
	}
	t.Errorf("certain %s blocked for good by conflicted %s's keeper", ab, abc)
}

func TestASubsetAfterItsSupersetNamesThatGroup(t *testing.T) {
	scenes := overlapScenes()
	f, c := newFakeStash(t, scenes...)
	l := newLedger(t)
	ab, abc := "aaaaaaaaaaaaaaaa+bbbbbbbbbbbbbbbb", "0000000000000000+aaaaaaaaaaaaaaaa+bbbbbbbbbbbbbbbb"
	seedGroups(t, l, planned{ab, "10", scenes[:2]}, planned{abc, "11", scenes})
	t.Logf("plan %v", planVerdict(t, l, ledger.VerdictCertain))
	rep, err := Apply(t.Context(), c, l, Options{Commit: true, BackupDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	for _, g := range rep.Groups {
		t.Logf("apply0 %s done=%v reason=%q", g.Signature, g.Done, g.Reason)
	}
	f.mu.Lock()
	for _, id := range []string{"10", "11", "12"} {
		t.Logf("scene %s path=%s", id, f.scenes[id].Files[0].Path)
	}
	var live []stash.Scene
	for _, id := range []string{"10", "11", "12"} {
		live = append(live, f.scenes[id])
	}
	f.mu.Unlock()
	rid, _ := l.BeginRun(t.Context(), "sync", "")
	if err := l.UpsertScenes(t.Context(), rid, live); err != nil {
		t.Fatal(err)
	}
	_ = l.FinishRun(t.Context(), rid, ledger.RunSummary{})
	t.Logf("plan2 %v", planVerdict(t, l, ledger.VerdictCertain))
	g, _, _ := l.GroupBySignature(t.Context(), ab)
	t.Logf("ab steps %+v", g.Steps)
	rep, _ = Apply(t.Context(), c, l, Options{Commit: true, BackupDir: t.TempDir()})
	for _, g := range rep.Groups {
		t.Logf("apply1 %s done=%v reason=%q", g.Signature, g.Done, g.Reason)
	}
	urep, err := Undo(t.Context(), c, l, UndoOptions{Signature: ab, Commit: true})
	t.Logf("undo %s err=%v rep=%+v", ab, err, urep)
	t.Logf("verdicts ab=%s abc=%s", verdictOf(t, l, ab), verdictOf(t, l, abc))
	sync := func() {
		f.mu.Lock()
		var live []stash.Scene
		for _, id := range []string{"10", "11", "12"} {
			if sc, ok := f.scenes[id]; ok {
				live = append(live, sc)
			}
		}
		f.mu.Unlock()
		rid, _ := l.BeginRun(t.Context(), "sync", "")
		if err := l.UpsertScenes(t.Context(), rid, live); err != nil {
			t.Fatal(err)
		}
		_ = l.FinishRun(t.Context(), rid, ledger.RunSummary{})
	}
	back := func() {
		if _, err := l.DB().Exec(`UPDATE run SET started_at = ?`, time.Now().UTC().Add(-90*24*time.Hour).Format(time.RFC3339)); err != nil {
			t.Fatal(err)
		}
	}
	for i := 0; i < 3; i++ {
		sync()
		back()
		prep, err := Prune(t.Context(), c, l, PruneOptions{Commit: true, BackupDir: t.TempDir()})
		for _, g := range prep.Groups {
			t.Logf("prune%d %s done=%v reason=%q settled=%q errs=%v err=%v", i, g.Signature, g.Done, g.Reason, g.Settled, g.Errs, err)
		}
		t.Logf("plan%d %v", i, planVerdict(t, l, ledger.VerdictCertain))
		rep, _ = Apply(t.Context(), c, l, Options{Commit: true, BackupDir: t.TempDir()})
		for _, g := range rep.Groups {
			t.Logf("apply%d %s done=%v reason=%q", i+2, g.Signature, g.Done, g.Reason)
		}
	}
	urep, err = Undo(t.Context(), c, l, UndoOptions{Signature: abc, Commit: true})
	t.Logf("undo %s err=%v rep=%+v", abc, err, urep)
	sync()
	t.Logf("plan-after-undo %v", planVerdict(t, l, ledger.VerdictCertain))
	rep, _ = Apply(t.Context(), c, l, Options{Commit: true, BackupDir: t.TempDir()})
	for _, g := range rep.Groups {
		t.Logf("apply-after-undo %s done=%v reason=%q", g.Signature, g.Done, g.Reason)
	}
	f.mu.Lock()
	for _, id := range []string{"10", "11", "12"} {
		sc, ok := f.scenes[id]
		t.Logf("final scene %s present=%v files=%+v tags=%v", id, ok, sc.Files, sc.Tags)
	}
	f.mu.Unlock()
}

func TestPruneDoesNotSettleARehomedLoserFile(t *testing.T) {
	scenes := overlapScenes()
	f, c := newFakeStash(t, scenes...)
	l := newLedger(t)
	ab, bc := "aaaaaaaaaaaaaaaa+bbbbbbbbbbbbbbbb", "0000000000000000+bbbbbbbbbbbbbbbb"
	seedGroups(t, l, planned{bc, "11", scenes[1:]})
	rep, err := Apply(t.Context(), c, l, Options{Commit: true, BackupDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	for _, g := range rep.Groups {
		t.Logf("apply %s done=%v reason=%q", g.Signature, g.Done, g.Reason)
	}
	f.mu.Lock()
	sc := f.scenes["12"]
	delete(f.scenes, "12")
	sc.ID, sc.Tags = "99", nil
	f.scenes["99"] = sc
	live := []stash.Scene{f.scenes["10"], f.scenes["11"], sc}
	f.mu.Unlock()
	rid, _ := l.BeginRun(t.Context(), "sync", "")
	if err := l.UpsertScenes(t.Context(), rid, live); err != nil {
		t.Fatal(err)
	}
	_ = l.FinishRun(t.Context(), rid, ledger.RunSummary{})
	if _, err := l.DB().Exec(`UPDATE run SET started_at = ?`, time.Now().UTC().Add(-90*24*time.Hour).Format(time.RFC3339)); err != nil {
		t.Fatal(err)
	}
	prep, err := Prune(t.Context(), c, l, PruneOptions{Commit: true, BackupDir: t.TempDir()})
	for _, g := range prep.Groups {
		t.Logf("prune %s done=%v reason=%q settled=%q errs=%v err=%v", g.Signature, g.Done, g.Reason, g.Settled, g.Errs, err)
	}
	m, _ := l.MergedLengths(t.Context(), []string{"11"})
	t.Logf("bc=%s merged_length(11)=%v", verdictOf(t, l, bc), m)
	// the scan then finds {A,B}
	seedGroups(t, l, planned{ab, "10", []stash.Scene{f.scenes["10"], f.scenes["11"]}})
	t.Logf("plan %v", planVerdict(t, l, ledger.VerdictCertain))
	rep, _ = Apply(t.Context(), c, l, Options{Commit: true, BackupDir: t.TempDir()})
	for _, g := range rep.Groups {
		t.Logf("apply2 %s done=%v reason=%q", g.Signature, g.Done, g.Reason)
	}
	urep, err := Undo(t.Context(), c, l, UndoOptions{Signature: bc, Commit: true})
	t.Logf("undo bc err=%v rep=%+v", err, urep)
	if len(m) == 0 && verdictOf(t, l, bc) == ledger.VerdictReclaimed {
		t.Errorf("bc settled reclaimed with no merged_length; C (3640) sits in quarantine as scene 99")
	}
}
