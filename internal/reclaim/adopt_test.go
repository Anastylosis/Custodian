package reclaim

import (
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Anastylosis/Custodian/internal/ledger"
	stash "github.com/Anastylosis/stash-go"
)

const (
	adoptKeep = "aaaaaaaaaaaaaaaa"
	adoptLose = "bbbbbbbbbbbbbbbb"
	adoptSig  = adoptKeep + "+" + adoptLose
	inQ       = "/data/_quarantine/worse.mp4"
)

// movedLibrary is a group quarantined by an earlier ledger, and the same files
// on a new server under other ids, in a ledger that has only synced.
func movedLibrary(t *testing.T, now ...stash.Scene) (*fakeStash, *stash.Client, *ledger.Ledger, *ledger.Ledger) {
	t.Helper()
	old := newLedger(t)
	quarantinedGroup(t, old, adoptSig, "10", []stash.Scene{
		scene("10", "/data/keep/best.mp4", 4<<30, withOshash(adoptKeep)),
		scene("11", inQ, 2<<30, withOshash(adoptLose), withTag(DefaultTag)),
	}, 60*24*time.Hour)
	if now == nil {
		now = []stash.Scene{adoptedKeeper(), adoptedLoser(inQ, withTag(DefaultTag))}
	}
	f, c := newFakeStash(t, now...)
	l := newLedger(t)
	run, err := l.BeginRun(t.Context(), "full", "")
	if err != nil {
		t.Fatal(err)
	}
	if err := l.UpsertScenes(t.Context(), run, now); err != nil {
		t.Fatal(err)
	}
	return f, c, l, old
}

func adoptedKeeper(opts ...func(*stash.Scene)) stash.Scene {
	return scene("710", "/data/keep/best.mp4", 4<<30, append(opts, withOshash(adoptKeep))...)
}

func adoptedLoser(path string, opts ...func(*stash.Scene)) stash.Scene {
	return scene("711", path, 2<<30, append(opts, withOshash(adoptLose))...)
}

func adopt(t *testing.T, l, old *ledger.Ledger, commit bool) ledger.AdoptedGroup {
	t.Helper()
	got, err := l.Adopt(t.Context(), old, DefaultQuarantineDir, DefaultTag, commit)
	if err != nil {
		t.Fatalf("Adopt: %v", err)
	}
	if len(got) != 1 {
		t.Fatalf("Adopt = %d groups, want 1", len(got))
	}
	return got[0]
}

func TestAdoptThenPruneDeletesByTheNewIDs(t *testing.T) {
	f, c, l, old := movedLibrary(t)

	if g := adopt(t, l, old, false); g.Reason != "" || g.Keeper != "710" || g.Bytes != 2<<30 {
		t.Fatalf("dry run = %+v", g)
	}
	if kinds := mutationKinds(t, l); len(kinds) != 0 {
		t.Fatalf("the dry run wrote %v", kinds)
	}
	adopt(t, l, old, true)
	assertVerdict(t, l, adoptSig, ledger.VerdictQuarantined)

	// The waiting time counts from the first move, not from the takeover.
	rep, err := Prune(t.Context(), c, l, PruneOptions{Age: 61 * 24 * time.Hour})
	if err != nil || len(rep.Groups) != 0 {
		t.Fatalf("Prune at 61 days = %d groups, %v", len(rep.Groups), err)
	}
	if _, err := Prune(t.Context(), c, l, PruneOptions{Commit: true, BackupDir: t.TempDir()}); err != nil {
		t.Fatal(err)
	}
	if ids, _ := f.input(t, "deleteFiles", 0)["ids"].([]any); len(ids) != 1 || ids[0] != "f711" {
		t.Errorf("deleteFiles ids = %v, want f711", ids)
	}
	assertVerdict(t, l, adoptSig, ledger.VerdictReclaimed)

	if g := adopt(t, l, old, true); !g.Known {
		t.Errorf("a second takeover = %+v, want it known", g)
	}
	assertVerdict(t, l, adoptSig, ledger.VerdictReclaimed)
}

func TestAdoptThenUndoPutsTheFileBack(t *testing.T) {
	f, c, l, old := movedLibrary(t)
	adopt(t, l, old, true)

	rep, err := Undo(t.Context(), c, l, UndoOptions{Signature: adoptSig, Commit: true})
	if err != nil {
		t.Fatal(err)
	}
	if done, _, failed := rep.Counts(); done != 1 || failed != 0 {
		t.Fatalf("Undo:\n%s", rep.String())
	}
	sc, _ := f.scene("711")
	if sc.Files[0].Path != "/data/tmp/worse.mp4" || hasTag(&sc, DefaultTag, "tag-1") {
		t.Errorf("after undo = %s, tags %v", sc.Files[0].Path, sc.Tags)
	}
}

func TestAdoptLeavesOutWhatItCannotAccountFor(t *testing.T) {
	tag := withTag(DefaultTag)
	bigger := adoptedLoser(inQ, tag)
	bigger.Files[0].Size++
	twin := adoptedLoser("/data/_quarantine/worse_2.mp4", tag)
	twin.ID, twin.Files[0].ID = "712", "f712"
	keptAside := adoptedKeeper()
	keptAside.Files[0].Path = "/data/_quarantine/best.mp4"

	for name, tc := range map[string]struct {
		now  []stash.Scene
		want string
	}{
		"rescued":              {[]stash.Scene{adoptedKeeper(), adoptedLoser(inQ)}, "does not carry"},
		"moved back":           {[]stash.Scene{adoptedKeeper(), adoptedLoser("/data/tmp/worse.mp4", tag)}, "is not in"},
		"another size":         {[]stash.Scene{adoptedKeeper(), bigger}, "is not in"},
		"two alike":            {[]stash.Scene{adoptedKeeper(), adoptedLoser(inQ, tag), twin}, "matches 2 files"},
		"keeper gone":          {[]stash.Scene{adoptedLoser(inQ, tag)}, "last copies"},
		"keeper in quarantine": {[]stash.Scene{keptAside, adoptedLoser(inQ, tag)}, "last copies"},
	} {
		t.Run(name, func(t *testing.T) {
			_, _, l, old := movedLibrary(t, tc.now...)
			g := adopt(t, l, old, true)
			if !strings.Contains(g.Reason, tc.want) || len(g.Files) != 0 {
				t.Errorf("got %+v, want a reason with %q and no files", g, tc.want)
			}
			if kinds := mutationKinds(t, l); len(kinds) != 0 {
				t.Errorf("a group left out was written: %v", kinds)
			}
		})
	}
}

func TestAdoptLeavesOutAnUnfinishedMove(t *testing.T) {
	_, _, l, old := movedLibrary(t)
	if _, err := old.DB().Exec(`UPDATE mutation_log SET ok = 0 WHERE kind = 'move'`); err != nil {
		t.Fatal(err)
	}
	if g := adopt(t, l, old, true); !strings.Contains(g.Reason, "no finished move") {
		t.Errorf("reason = %q", g.Reason)
	}
}

// A later scan sees the same files; the group stays what it is.
func TestAdoptedGroupSurvivesReplaceGroups(t *testing.T) {
	_, _, l, old := movedLibrary(t)
	adopt(t, l, old, true)
	run, err := l.BeginRun(t.Context(), "scan", "")
	if err != nil {
		t.Fatal(err)
	}
	if err := l.ReplaceGroups(t.Context(), run, []ledger.Group{{
		Signature: adoptSig, SceneIDs: []string{"710", "711"}, Verdict: ledger.VerdictCertain,
	}}); err != nil {
		t.Fatal(err)
	}
	assertVerdict(t, l, adoptSig, ledger.VerdictQuarantined)
	gap, err := l.QuarantineGap(t.Context(), DefaultQuarantineDir)
	if err != nil || gap.Count != 0 || slices.Contains(gap.Paths, inQ) {
		t.Errorf("gap = %+v, %v; want the file accounted for", gap, err)
	}
}
