package evidence

import (
	"context"
	"math/rand/v2"
	"testing"
	"time"

	"github.com/Anastylosis/Custodian/internal/keeper"
	"github.com/Anastylosis/Custodian/internal/ledger"
	stash "github.com/Anastylosis/stash-go"
)

// Whatever happens to its group — rescans, rejudges, answers going stale or
// withdrawn, confirmations, dismissals, restores, a new copy joining — a file
// once found shorter than its canonical runtime is never the keeper plan
// chooses, while no answer ever shows it complete. Scene 2 is the cut: 105 s
// short of 6000 s, and the larger file, so quality alone would keep it.
func TestACutIsNeverKept(t *testing.T) {
	ops := []string{"scan", "rejudge", "stale", "drop", "refetch", "confirm", "dismiss", "restore", "third", "lenient", "zero", "disagree", "dropone"}
	for seed := uint64(1); seed <= uint64(platformSeeds(300)); seed++ {
		r := rand.New(rand.NewPCG(seed, seed*7))
		ctx := context.Background()
		l := newTestLedger(t)
		sid := stash.StashID{Endpoint: "https://sb", ID: "uuid-1"}
		seedScenes(t, l, []stash.Scene{fixtureScene("1", 6000, 1_000_000, "h1", sid), fixtureScene("2", 5895, 4_000_000, "h2", sid)})
		refetch := func(ids ...string) {
			for _, id := range ids {
				putCanonical(t, l, id, "stash-box", "https://sb", 6000)
			}
		}
		scenes := []string{"1", "2"}
		refetch(scenes...)
		runScan(t, l)
		var trail []string
		for step := 0; step < 15; step++ {
			op := ops[r.IntN(len(ops))]
			trail = append(trail, op)
			sig := currentSignature(t, l)
			switch op {
			case "scan":
				runScan(t, l)
			case "rejudge":
				runRejudge(t, l)
			case "stale":
				mustExec(t, l, `UPDATE canonical SET lookup_key = ''`)
			case "drop":
				mustExec(t, l, `DELETE FROM canonical`)
			case "refetch":
				refetch(scenes...)
			case "lenient":
				// A second source a trimmed line under the stash-box entry.
				for _, id := range scenes {
					putCanonical(t, l, id, "fss", "", 5960)
				}
			case "disagree":
				for _, id := range scenes {
					putCanonical(t, l, id, "fss", "", 5600)
				}
			case "dropone":
				mustExec(t, l, `DELETE FROM canonical WHERE scene_id = '1'`)
			case "zero":
				mustExec(t, l, `UPDATE canonical SET duration = 0 WHERE source = 'stash-box'`)
			case "confirm", "dismiss":
				if sig == "" {
					continue
				}
				kind, verdict := "duplicate", Certain
				if op == "dismiss" {
					kind, verdict = "not_duplicate", Dismissed
				}
				_ = l.PutDecision(ctx, ledger.Decision{Key: sig, Kind: kind, DecidedAt: time.Now().UTC().Format(time.RFC3339)})
				_ = l.UpdateVerdict(ctx, sig, verdict, op, nil)
			case "restore":
				if sig != "" {
					_ = l.DeleteDecision(ctx, sig)
				}
			case "third":
				if len(scenes) == 2 {
					seedScenes(t, l, []stash.Scene{fixtureScene("3", 5990, 2_000_000, "h3", sid)})
					scenes = append(scenes, "3")
				}
			}
			if k := keptBy(t, l); k == "2" {
				t.Fatalf("seed %d: the cut was kept after %v", seed, trail)
			}
		}
	}
}

func mustExec(t *testing.T, l *ledger.Ledger, q string) {
	t.Helper()
	if _, err := l.DB().Exec(q); err != nil {
		t.Fatal(err)
	}
}

func currentSignature(t *testing.T, l *ledger.Ledger) string {
	t.Helper()
	gs, err := l.Groups(context.Background(), ledger.GroupFilter{})
	if err != nil {
		t.Fatal(err)
	}
	for _, g := range gs {
		if g.Verdict != ledger.VerdictQuarantined {
			return g.Signature
		}
	}
	return ""
}

// keptBy is the keeper plan would choose for the live group apply acts on,
// if there is one: the rules plan.go builds, cut marks included.
func keptBy(t *testing.T, l *ledger.Ledger) string {
	t.Helper()
	ctx := context.Background()
	gs, err := l.Groups(ctx, ledger.GroupFilter{})
	if err != nil {
		t.Fatal(err)
	}
	for _, g := range gs {
		if g.Verdict != Certain && g.Verdict != ledger.VerdictPartial {
			continue
		}
		files, err := l.PrimaryFiles(ctx, g.SceneIDs)
		if err != nil {
			t.Fatal(err)
		}
		rules := keeper.DefaultRules()
		if rules.Runtimes, rules.Complete, rules.Merged, err = l.Wholeness(ctx, g.SceneIDs); err != nil {
			t.Fatal(err)
		}
		if rules.Cuts, err = l.CutScenes(ctx, g.SceneIDs); err != nil {
			t.Fatal(err)
		}
		if g.Verdict == ledger.VerdictPartial {
			rules.Eligible = CompleteSceneIDs(g)
		}
		if c := keeper.Choose(g, files, rules); c.Keeper != "" {
			return c.Keeper
		}
	}
	return ""
}
