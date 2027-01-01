package cli

import (
	"context"
	"fmt"
	"testing"

	"github.com/Anastylosis/Custodian/internal/config"
	"github.com/Anastylosis/Custodian/internal/ledger"
)

func compareLedger(t *testing.T) *ledger.Ledger {
	t.Helper()
	l := newPlanTestLedger(t)
	for i, dur := range []float64{360, 360, 360, 360} {
		id := fmt.Sprint(i + 1)
		insertSceneFile(t, l, id, "/data/"+id+".mp4", id+".mp4", 1<<30, 1920, 1080, 8_000_000, "h264")
		if _, err := l.DB().Exec(`UPDATE file SET duration = ?, oshash = ? WHERE scene_id = ?`, dur, "h"+id, id); err != nil {
			t.Fatal(err)
		}
	}
	run, err := l.BeginRun(t.Context(), "scan", "")
	if err != nil {
		t.Fatal(err)
	}
	if err := l.ReplaceGroups(t.Context(), run, []ledger.Group{
		{Signature: "h1+h2+h3+h4", SceneIDs: []string{"1", "2", "3", "4"}, Verdict: ledger.VerdictMistag, Reason: "x"},
	}); err != nil {
		t.Fatal(err)
	}
	return l
}

func TestConfirmPartAndKeep(t *testing.T) {
	ctx, l := context.Background(), compareLedger(t)
	g := mustGroup(t, l, "h1+h2+h3+h4")
	for name, p := range map[string]confirmPick{
		"a scene of no group": {only: []string{"1", "9"}}, "one scene": {only: []string{"1"}},
		"keeping what is left out": {only: []string{"1", "2"}, keep: "3"}, "keeping a stranger": {keep: "9"},
	} {
		if _, err := confirmGroup(ctx, l, g, "r", p); err == nil {
			t.Errorf("%s: confirmed", name)
		}
	}
	sig, err := confirmGroup(ctx, l, g, "seen", confirmPick{only: []string{"2", "1"}, keep: "2"})
	if err != nil || sig != "h1+h2" {
		t.Fatalf("confirmGroup = %q, %v", sig, err)
	}
	if v := mustGroup(t, l, g.Signature).Verdict; v != ledger.VerdictDismissed {
		t.Errorf("the whole group is %s: apply could still act on the copies left out", v)
	}

	// What the next scan lists.
	run, _ := l.BeginRun(ctx, "scan", "")
	if err := l.ReplaceGroups(ctx, run, []ledger.Group{{Signature: sig, SceneIDs: []string{"1", "2"}, Verdict: ledger.VerdictCertain}}); err != nil {
		t.Fatal(err)
	}
	planned := func() ledger.Group {
		t.Helper()
		if _, err := planGroups(ctx, l, &config.Config{}, ledger.VerdictCertain, 0, nil); err != nil {
			t.Fatal(err)
		}
		return mustGroup(t, l, sig)
	}
	if g := planned(); g.Keeper != "2" {
		t.Errorf("keeper = %q by %v, want the one named", g.Keeper, g.Steps)
	}

	if err := restoreGroup(ctx, l, mustGroup(t, l, sig)); err != nil {
		t.Fatal(err)
	}
	if g := mustGroup(t, l, sig); g.Keeper != "" || len(g.Steps) != 0 {
		t.Errorf("after restore the plan stands: keeper %q", g.Keeper)
	}

	if g := planned(); g.Keeper != "1" {
		t.Errorf("keeper = %q, want plan's own choice back", g.Keeper)
	}
}

func TestKeepTellsByteIdenticalCopiesApart(t *testing.T) {
	ctx, l := context.Background(), compareLedger(t)
	if _, err := l.DB().Exec(`UPDATE file SET oshash = 'h1' WHERE scene_id = '2'`); err != nil {
		t.Fatal(err)
	}
	run, _ := l.BeginRun(ctx, "scan", "")
	if err := l.ReplaceGroups(ctx, run, []ledger.Group{
		{Signature: "h1+h1", SceneIDs: []string{"1", "2"}, Verdict: ledger.VerdictCertain},
		{Signature: "h1+h1+h3", SceneIDs: []string{"1", "2", "3"}, Verdict: ledger.VerdictProbable},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := confirmGroup(ctx, l, mustGroup(t, l, "h1+h1+h3"), "r", confirmPick{only: []string{"1", "3"}}); err == nil {
		t.Error("left out a copy that is byte for byte one confirmed")
	}
	if _, err := confirmGroup(ctx, l, mustGroup(t, l, "h1+h1"), "r", confirmPick{keep: "2"}); err != nil {
		t.Fatal(err)
	}
	if _, err := planGroups(ctx, l, &config.Config{}, ledger.VerdictCertain, 0, nil); err != nil {
		t.Fatal(err)
	}
	if g := mustGroup(t, l, "h1+h1"); g.Keeper != "2" {
		t.Errorf("keeper = %q, want 2, told apart by its path", g.Keeper)
	}
}

func TestDismissSomeOfAGroup(t *testing.T) {
	ctx, l := context.Background(), compareLedger(t)
	g := mustGroup(t, l, "h1+h2+h3+h4")
	run, _ := l.BeginRun(ctx, "scan", "")
	if err := l.ReplaceGroups(ctx, run, []ledger.Group{
		g, {Signature: "h1+h2", SceneIDs: []string{"1", "2"}, Verdict: ledger.VerdictCertain},
		{Signature: "h3+h4", SceneIDs: []string{"3", "4"}, Verdict: ledger.VerdictCertain},
		{Signature: "h2+h3", SceneIDs: []string{"2", "3"}, Verdict: ledger.VerdictCertain},
	}); err != nil {
		t.Fatal(err)
	}
	for name, only := range map[string][]string{"a scene of no group": {"9"}, "every scene": {"1", "2", "3", "4"}} {
		if _, err := dismissGroup(ctx, l, g, "r", only...); err == nil {
			t.Errorf("%s: dismissed", name)
		}
	}
	also, err := dismissGroup(ctx, l, g, "other scenes", "3", "4")
	if err != nil || also != 1 {
		t.Fatalf("also %d, %v", also, err)
	}
	for sig, want := range map[string]string{
		g.Signature: ledger.VerdictDismissed, "h2+h3": ledger.VerdictDismissed,
		"h1+h2": ledger.VerdictCertain, "h3+h4": ledger.VerdictCertain,
	} {
		if got := mustGroup(t, l, sig).Verdict; got != want {
			t.Errorf("%s is %s, want %s", sig, got, want)
		}
	}
	if _, err := confirmGroup(ctx, l, mustGroup(t, l, "h1+h2"), "r", confirmPick{}); err != nil {
		t.Errorf("the copies left alone cannot be confirmed: %v", err)
	}
	if _, err := l.DB().Exec(`UPDATE file SET oshash = 'h1' WHERE scene_id = '3'`); err != nil {
		t.Fatal(err)
	}
	if _, err := dismissGroup(ctx, l, g, "r", "3"); err == nil {
		t.Error("dismissed a copy that is byte for byte one that stays")
	}
}
