package reclaim

import (
	"strings"
	"testing"
	"time"

	"github.com/Anastylosis/Custodian/internal/keeper"
	"github.com/Anastylosis/Custodian/internal/ledger"
	stash "github.com/Anastylosis/stash-go"
)

func withRes(sc *stash.Scene, w, h int) { sc.Files[0].Width, sc.Files[0].Height = w, h }

// planAll runs keeper.Choose the way cli.choose does and stores it.
func planAll(t *testing.T, l *ledger.Ledger) map[string]string {
	t.Helper()
	ctx := t.Context()
	groups, err := l.Groups(ctx, ledger.GroupFilter{})
	if err != nil {
		t.Fatal(err)
	}
	var ids []string
	for _, g := range groups {
		ids = append(ids, g.SceneIDs...)
	}
	files, err := l.PrimaryFiles(ctx, ids)
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]string{}
	var ov keeper.Overlaps
	for _, i := range keeper.LargestFirst(groups) {
		g := groups[i]
		if g.Verdict != ledger.VerdictCertain {
			continue
		}
		r := keeper.DefaultRules()
		if r.Cuts, err = l.CutScenes(ctx, g.SceneIDs); err != nil {
			t.Fatal(err)
		}
		if r.Runtimes, r.Complete, r.Merged, err = l.Wholeness(ctx, g.SceneIDs); err != nil {
			t.Fatal(err)
		}
		c := ov.Choose(g, files, r)
		if err := l.SetChoice(ctx, g.Signature, c.Keeper, c.Losers, c.Steps); err != nil {
			t.Fatal(err)
		}
		out[g.Signature] = c.Keeper
		t.Logf("plan %s keeper=%s steps=%+v", g.Signature, c.Keeper, c.Steps)
	}
	return out
}

// dismissForTest is cli.dismissGroup's ledger writes.
func dismissForTest(t *testing.T, l *ledger.Ledger, sig string) {
	t.Helper()
	ctx := t.Context()
	if err := l.PutDecision(ctx, ledger.Decision{Key: sig, Kind: "not_duplicate", DecidedAt: time.Now().UTC().Format(time.RFC3339), Notes: "x"}); err != nil {
		t.Fatal(err)
	}
	if err := l.UpdateVerdict(ctx, sig, ledger.VerdictDismissed, "x", nil); err != nil {
		t.Fatal(err)
	}
	if _, err := l.DismissVetoedGroups(ctx); err != nil {
		t.Fatal(err)
	}
}

func verdictOf(t *testing.T, l *ledger.Ledger, sig string) string {
	g, ok, err := l.GroupBySignature(t.Context(), sig)
	if err != nil || !ok {
		t.Fatalf("%s: %v %v", sig, ok, err)
	}
	return g.Verdict
}

func TestTheLargerOverlappingGroupDecides(t *testing.T) {
	scenes := []stash.Scene{
		scene("10", "/data/keep/a.mp4", 8<<30, withOshash("aaaaaaaaaaaaaaaa"), withDur(3500), func(sc *stash.Scene) { withRes(sc, 3840, 2160) }),
		scene("11", "/data/keep/b.mp4", 4<<30, withOshash("bbbbbbbbbbbbbbbb"), withDur(3570)),
		scene("12", "/data/keep/c.mp4", 1<<30, withOshash("0000000000000000"), withDur(3640), func(sc *stash.Scene) { withRes(sc, 1280, 720) }),
	}
	_, c := newFakeStash(t, scenes...)
	l := newLedger(t)
	ab, abc := "aaaaaaaaaaaaaaaa+bbbbbbbbbbbbbbbb", "0000000000000000+aaaaaaaaaaaaaaaa+bbbbbbbbbbbbbbbb"
	seedGroups(t, l, planned{ab, "10", scenes[:2]}, planned{abc, "11", scenes})
	k := planAll(t, l)
	if k[ab] != "" || k[abc] != "11" {
		t.Fatalf("plan keepers %v; want {A,B} left to {A,B,C}", k)
	}
	for round := 0; round < 2; round++ {
		rep, err := Apply(t.Context(), c, l, Options{Commit: true, BackupDir: t.TempDir()})
		if err != nil {
			t.Fatal(err)
		}
		for _, g := range rep.Groups {
			t.Logf("apply %s done=%v reason=%q", g.Signature, g.Done, g.Reason)
			if g.Done {
				return
			}
		}
	}
	t.Errorf("neither group applied")
}

func TestAGroupGoneFromTheScanDoesNotBlock(t *testing.T) {
	scenes := []stash.Scene{
		scene("10", "/data/keep/a.mp4", 4<<30, withOshash("aaaaaaaaaaaaaaaa"), withDur(3600)),
		scene("11", "/data/keep/b.mp4", 2<<30, withOshash("bbbbbbbbbbbbbbbb"), withDur(3600), func(sc *stash.Scene) { withRes(sc, 1280, 720) }),
		scene("12", "/data/keep/c.mp4", 9<<30, withOshash("0000000000000000"), withDur(3600), func(sc *stash.Scene) { withRes(sc, 3840, 2160) }),
	}
	_, c := newFakeStash(t, scenes...)
	l := newLedger(t)
	ab, abc := "aaaaaaaaaaaaaaaa+bbbbbbbbbbbbbbbb", "0000000000000000+aaaaaaaaaaaaaaaa+bbbbbbbbbbbbbbbb"
	seedGroups(t, l, planned{ab, "10", scenes[:2]})
	// A new 4K copy arrives; the next scan finds {A,B,C} and {A,B} is gone.
	seedGroups(t, l, planned{abc, "12", scenes})
	if gs, _ := l.Groups(t.Context(), ledger.GroupFilter{}); len(gs) != 1 {
		t.Fatalf("live groups %d", len(gs))
	}
	planAll(t, l)
	rep, err := Apply(t.Context(), c, l, Options{Commit: true, BackupDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	blocked := false
	for _, g := range rep.Groups {
		t.Logf("apply %s done=%v reason=%q", g.Signature, g.Done, g.Reason)
		blocked = blocked || strings.Contains(g.Reason, ab)
	}
	if !blocked {
		return
	}
	dismissForTest(t, l, ab)
	t.Logf("after dismissing the gone group: abc=%s", verdictOf(t, l, abc))
	t.Errorf("gone group %s blocks live %s; dismissing it (the named way out) leaves abc %s", ab, abc, verdictOf(t, l, abc))
}

func TestADeleteStashFinishedStillRecordsTheMergedLength(t *testing.T) {
	scenes := []stash.Scene{
		scene("10", "/data/keep/a.mp4", 8<<30, withOshash("aaaaaaaaaaaaaaaa"), withDur(3500), func(sc *stash.Scene) { withRes(sc, 3840, 2160) }),
		scene("11", "/data/keep/b.mp4", 4<<30, withOshash("bbbbbbbbbbbbbbbb"), withDur(3570)),
		scene("12", "/data/keep/c.mp4", 1<<30, withOshash("0000000000000000"), withDur(3640), func(sc *stash.Scene) { withRes(sc, 1280, 720) }),
	}
	f, c := newFakeStash(t, scenes...)
	l := newLedger(t)
	ab, bc := "aaaaaaaaaaaaaaaa+bbbbbbbbbbbbbbbb", "0000000000000000+bbbbbbbbbbbbbbbb"
	seedGroups(t, l, planned{ab, "10", scenes[:2]}, planned{bc, "11", scenes[1:]})
	back := func() {
		if _, err := l.DB().Exec(`UPDATE run SET started_at = ?`, time.Now().UTC().Add(-90*24*time.Hour).Format(time.RFC3339)); err != nil {
			t.Fatal(err)
		}
	}
	rep, err := Apply(t.Context(), c, l, Options{Commit: true, BackupDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	for _, g := range rep.Groups {
		t.Logf("apply1 %s done=%v reason=%q", g.Signature, g.Done, g.Reason)
	}
	f.failNth = map[string]int{"deleteFiles": 1}
	f.onCall = func(op string, n int) {
		if op == "deleteFiles" && n == 1 {
			f.applyDeleteFiles(map[string]any{"ids": []any{"f12"}})
		}
	}
	for i := 0; i < 2; i++ {
		back()
		prep, err := Prune(t.Context(), c, l, PruneOptions{Commit: true, BackupDir: t.TempDir()})
		t.Logf("prune%d err=%v", i, err)
		for _, g := range prep.Groups {
			t.Logf("prune%d %s done=%v reason=%q errs=%v", i, g.Signature, g.Done, g.Reason, g.Errs)
		}
	}
	m, _ := l.MergedLengths(t.Context(), []string{"11"})
	t.Logf("merged_length: %v; bc verdict %s", m, verdictOf(t, l, bc))
	rep, _ = Apply(t.Context(), c, l, Options{Commit: true, BackupDir: t.TempDir()})
	for _, g := range rep.Groups {
		t.Logf("apply2 %s done=%v reason=%q", g.Signature, g.Done, g.Reason)
	}
	urep, err := Undo(t.Context(), c, l, UndoOptions{Signature: bc, Commit: true})
	t.Logf("undo bc err=%v rep=%+v", err, urep)
	t.Logf("bc verdict after undo: %s", verdictOf(t, l, bc))
	planAll(t, l)
	rep, _ = Apply(t.Context(), c, l, Options{Commit: true, BackupDir: t.TempDir()})
	for _, g := range rep.Groups {
		t.Logf("apply3 %s done=%v reason=%q", g.Signature, g.Done, g.Reason)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, id := range []string{"10", "11", "12"} {
		sc, ok := f.scenes[id]
		t.Logf("scene %s present=%v files=%+v", id, ok, sc.Files)
	}
	if len(m) == 0 {
		t.Errorf("C (3640 s) deleted into B with no merged_length recorded")
	}
}
