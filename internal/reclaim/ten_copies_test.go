package reclaim

import (
	"fmt"
	"strings"
	"testing"

	"github.com/Anastylosis/Custodian/internal/evidence"
	"github.com/Anastylosis/Custodian/internal/ledger"
	stash "github.com/Anastylosis/stash-go"
)

// Ten copies: one round sets nine aside. Two more turn up before any prune, and
// the next round sets those aside too.
func TestOneRoundSetsAsideEveryExtraCopy(t *testing.T) {
	copyOf := func(i int) stash.Scene {
		return scene(fmt.Sprint(i), fmt.Sprintf("/data/tmp/copy%d.mp4", i), int64(40-i)<<28,
			withOshash(fmt.Sprintf("%016x", i)), func(sc *stash.Scene) {
				sc.StashIDs = []stash.StashID{{Endpoint: "https://box.test/graphql", ID: "one"}}
			})
	}
	var scenes []stash.Scene
	for i := 10; i < 20; i++ {
		scenes = append(scenes, copyOf(i))
	}
	f, c := newFakeStash(t, scenes...)
	l := newLedger(t)

	round := func(want int) {
		t.Helper()
		f.mu.Lock()
		var live []stash.Scene
		for _, sc := range f.scenes {
			live = append(live, sc)
		}
		f.mu.Unlock()
		run, err := l.BeginRun(t.Context(), "full", "")
		if err != nil {
			t.Fatal(err)
		}
		if err := l.UpsertScenes(t.Context(), run, live); err != nil {
			t.Fatal(err)
		}
		if _, err := evidence.Run(t.Context(), l, []evidence.Generator{evidence.StashIDGenerator{}},
			evidence.Policy{Tolerance: evidence.DefaultTolerance, QuarantineDir: DefaultQuarantineDir}); err != nil {
			t.Fatal(err)
		}
		planVerdict(t, l, ledger.VerdictCertain)
		rep, err := Apply(t.Context(), c, l, Options{Commit: true, BackupDir: t.TempDir()})
		if err != nil {
			t.Fatal(err)
		}
		if done, skipped, failed, _ := rep.Counts(); done != 1 || skipped != 0 || failed != 0 {
			t.Fatalf("apply:\n%s", rep.String())
		}
		f.mu.Lock()
		defer f.mu.Unlock()
		aside := 0
		for id, sc := range f.scenes {
			if strings.HasPrefix(sc.Files[0].Path, DefaultQuarantineDir+"/") {
				aside++
			} else if id != "10" {
				t.Errorf("scene %s stayed at %s", id, sc.Files[0].Path)
			}
		}
		if aside != want {
			t.Errorf("%d copies set aside, want %d", aside, want)
		}
	}
	round(9)
	f.mu.Lock()
	f.scenes["20"], f.scenes["21"] = copyOf(20), copyOf(21)
	f.mu.Unlock()
	round(11)
}
