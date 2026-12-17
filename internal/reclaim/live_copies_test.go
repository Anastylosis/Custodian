package reclaim

import (
	"slices"
	"testing"
	"time"

	"github.com/Anastylosis/Custodian/internal/evidence"
	"github.com/Anastylosis/Custodian/internal/keeper"
	"github.com/Anastylosis/Custodian/internal/ledger"
	stash "github.com/Anastylosis/stash-go"
)

func r11Plan(t *testing.T, l *ledger.Ledger, sig string) string {
	t.Helper()
	if err := evidence.MarkScenes(t.Context(), l, 0); err != nil {
		t.Fatal(err)
	}
	gs, err := l.Groups(t.Context(), ledger.GroupFilter{Verdict: ledger.VerdictCertain})
	if err != nil || len(gs) != 1 {
		t.Fatalf("groups %v %v", gs, err)
	}
	files, _ := l.PrimaryFiles(t.Context(), gs[0].SceneIDs)
	r := keeper.DefaultRules()
	r.Cuts, _ = l.CutScenes(t.Context(), gs[0].SceneIDs)
	r.Runtimes, r.Complete, r.Merged, _ = l.Wholeness(t.Context(), gs[0].SceneIDs)
	c := keeper.Choose(gs[0], files, r)
	t.Logf("cuts %v; choice %+v", r.Cuts, c)
	if err := l.SetChoice(t.Context(), sig, c.Keeper, c.Losers, c.Steps); err != nil {
		t.Fatal(err)
	}
	return c.Keeper
}

func TestCompleteLetsTheKeeperPastTheLiveCheck(t *testing.T) {
	date := func(sc *stash.Scene) { sc.Date = "2020-01-01" }
	scenes := []stash.Scene{
		scene("10", "/data/keep/a.mp4", 4<<30, withOshash("aaaaaaaaaaaaaaaa"), withDur(1500), withTitle("T"), date),
		scene("11", "/data/keep/b.mp4", 2<<30, withOshash("bbbbbbbbbbbbbbbb"), withDur(1500)),
	}
	f, c := newFakeStash(t, scenes...)
	l := newLedger(t)
	sig := "aaaaaaaaaaaaaaaa+bbbbbbbbbbbbbbbb"
	seedGroups(t, l, planned{sig, "10", scenes})
	if err := l.PutCanonical(t.Context(), ledger.Canonical{SceneID: "10", Source: "fss", Origin: "cat", Duration: 1800,
		LookupKey: "T\x1f2020-01-01", FetchedRun: 1}); err != nil {
		t.Fatal(err)
	}
	if k := r11Plan(t, l, sig); k != "" {
		t.Fatalf("both 1500 s of 1800 s: keeper %q, want none", k)
	}
	for _, id := range []string{"10", "11"} {
		if err := l.MarkComplete(t.Context(), id, "runtime on file is wrong", "2026-12-17T00:00:00Z"); err != nil {
			t.Fatal(err)
		}
	}
	if k := r11Plan(t, l, sig); k != "10" {
		t.Fatalf("after complete: keeper %q, want 10", k)
	}
	if err := evidence.MarkScenes(t.Context(), l, 0); err != nil {
		t.Fatal(err)
	}
	rep, err := Apply(t.Context(), c, l, Options{Commit: true, BackupDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	g := rep.Groups[0]
	t.Logf("apply: skipped=%v reason=%q writes=%v", g.Skipped, g.Reason, f.writes())
	if g.Skipped {
		t.Errorf("operator recorded both files complete; plan keeps 10, apply refuses it with no way out: %s", g.Reason)
	}
}

func TestApplyHoldsTheKeeperToItsCopiesLive(t *testing.T) {
	scenes := []stash.Scene{
		scene("10", "/data/keep/a.mp4", 4<<30, withOshash("aaaaaaaaaaaaaaaa"), withDur(0)),
		scene("11", "/data/keep/b.mp4", 2<<30, withOshash("bbbbbbbbbbbbbbbb"), withDur(0)),
	}
	f, c := newFakeStash(t, scenes...)
	l := newLedger(t)
	sig := "aaaaaaaaaaaaaaaa+bbbbbbbbbbbbbbbb"
	seedGroups(t, l, planned{sig, "10", scenes})
	probed := []stash.Scene{scenes[0], scenes[1]}
	probed[0].Files = slices.Clone(probed[0].Files)
	probed[1].Files = slices.Clone(probed[1].Files)
	probed[0].Files[0].Duration = 1200
	probed[1].Files[0].Duration = 3600
	f.scenes["10"], f.scenes["11"] = probed[0], probed[1]
	run, _ := l.BeginRun(t.Context(), "full", "")
	if err := l.UpsertScenes(t.Context(), run, probed); err != nil {
		t.Fatal(err)
	}
	_ = l.FinishRun(t.Context(), run, ledger.RunSummary{})
	if k := r11Plan(t, l, sig); k != "11" {
		t.Errorf("plan kept %q, want the longer copy 11", k)
	}
	// A plan from before the probe: apply must refuse it.
	if err := l.SetChoice(t.Context(), sig, "10", []string{"11"}, nil); err != nil {
		t.Fatal(err)
	}
	if err := evidence.MarkScenes(t.Context(), l, 0); err != nil {
		t.Fatal(err)
	}
	rep, err := Apply(t.Context(), c, l, Options{Commit: true, BackupDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	g := rep.Groups[0]
	t.Logf("apply: done=%v skipped=%v reason=%q writes=%v", g.Done, g.Skipped, g.Reason, f.writes())
	if g.Done {
		t.Errorf("kept the 1200 s copy of 10 and quarantined the 3600 s copy of 11")
	}
}

func TestUnprobedGroupIsNotAppliedOrPruned(t *testing.T) {
	mk := func(dir string) []stash.Scene {
		return []stash.Scene{
			scene("10", "/data/keep/a.mp4", 4<<30, withOshash("aaaaaaaaaaaaaaaa"), withDur(0)),
			scene("11", dir+"/b.mp4", 2<<30, withOshash("bbbbbbbbbbbbbbbb"), withDur(0), withTag(DefaultTag)),
		}
	}
	sig := "aaaaaaaaaaaaaaaa+bbbbbbbbbbbbbbbb"
	probe := func(f *fakeStash) {
		for id, d := range map[string]float64{"10": 1200, "11": 3600} {
			sc := f.scenes[id]
			sc.Files = slices.Clone(sc.Files)
			sc.Files[0].Duration = d
			f.scenes[id] = sc
		}
	}

	scenes := mk("/data/keep")
	scenes[1].Tags = nil
	f, c := newFakeStash(t, scenes...)
	l := newLedger(t)
	seedGroups(t, l, planned{sig, "10", scenes})
	r11Plan(t, l, sig)
	probe(f)
	if err := evidence.MarkScenes(t.Context(), l, 0); err != nil {
		t.Fatal(err)
	}
	rep, err := Apply(t.Context(), c, l, Options{Commit: true, BackupDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("apply: done=%v reason=%q writes=%v", rep.Groups[0].Done, rep.Groups[0].Reason, f.writes())
	if rep.Groups[0].Done {
		t.Errorf("apply kept live 1200 s and quarantined live 3600 s")
	}

	scenes = mk("/data/_quarantine")
	pf, pc := newFakeStash(t, scenes...)
	pl := newLedger(t)
	quarantinedGroup(t, pl, sig, "10", scenes, 60*24*time.Hour)
	probe(pf)
	if err := evidence.MarkScenes(t.Context(), pl, 0); err != nil {
		t.Fatal(err)
	}
	prep, err := Prune(t.Context(), pc, pl, PruneOptions{Commit: true, BackupDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("prune: done=%v reason=%q writes=%v", prep.Groups[0].Done, prep.Groups[0].Reason, pf.writes())
	if slices.Contains(pf.writes(), "deleteFiles") {
		t.Errorf("prune deleted live 3600 s loser, keeping live 1200 s")
	}
}
