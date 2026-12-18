package reclaim

import (
	"context"
	"slices"
	"strings"
	"testing"

	"github.com/Anastylosis/Custodian/internal/ledger"
)

// A gone keeper's prune message names undo, the way out for its losers.
func TestR21AGoneKeepersMessageNamesUndo(t *testing.T) {
	v, trail, w := r20Run(t, 1, 0, r20Parse("new:1:2:60000 new:2:0:60100 cycle:31 rm:1"), false)
	if v != "" {
		t.Errorf("%s\ntrail %v", v, trail)
	}
	for _, g := range w.prune(false, 0) {
		if g.Skipped && strings.Contains(g.Reason, "is gone from Stash") && !strings.Contains(g.Reason, "custodian undo") {
			t.Errorf("prune: %q names no way out", g.Reason)
		}
	}
}

// After quarantine_dir changes, a loser held by a quarantined group is not kept elsewhere.
func TestR21AQuarantinedLoserIsNeverKeptAfterTheDirChanges(t *testing.T) {
	w := newR19World(t, 1)
	w.everSig = map[string]bool{}
	for _, o := range r20Parse("new:1:2:60000 new:2:0:60100 cycle:31 rm:1 qdir new:3:0:59150") {
		w.exec20(o)
	}
	w.settle()
	ctx := context.Background()
	gs, _ := w.l.Groups(ctx, ledger.GroupFilter{IncludeGone: true})
	held := false
	for _, g := range gs {
		if g.Verdict == ledger.VerdictQuarantined && g.Keeper != "2" && slices.Contains(g.SceneIDs, "2") {
			held = true
		}
	}
	for _, g := range gs {
		if held && g.Keeper == "2" && (g.Verdict == ledger.VerdictQuarantined || g.Verdict == ledger.VerdictReclaimed) {
			t.Errorf("group %v %s keeps scene 2, a loser another quarantined group still holds (file in %s)", g.SceneIDs, g.Verdict, DefaultQuarantineDir)
		}
	}
	if _, _, _, live, _ := w.snapshot(); !live["f3"] && w.copies["f3"] != nil && !w.handDel["f3"] {
		t.Logf("f3 deleted; what is left: %s", w.desc(0, live))
	}
}

// A gone loser holds the keeper to its compared primary, not a file merged onto it.
func TestR21AGoneLoserHoldsTheKeeperOnlyToWhatWasCompared(t *testing.T) {
	v, trail, w := r20Run(t, 1, 0, r20Parse("new:1:35:58800 new:7:118:60800 probe:f7 handmerge:7:1 new:18:74:58000 cycle:19 handdel:1 new:35:26:58000"), false)
	if v != "" {
		t.Errorf("%s\ntrail %v", v, trail)
	}
	if m, _ := w.l.MergedLengths(context.Background(), []string{"18"}); m["18"] > 5880 {
		t.Errorf("merged_length(18) = %.0f, want at most loser 1's primary, 5880", m["18"])
	}
}

// Canary: a gone loser's length still holds the keeper (round 18, W1).
func TestR21CanaryAGoneLosersLengthHoldsTheKeeper(t *testing.T) {
	if v, trail, _ := r20Run(t, 1, 0, r20Parse("new:10:2:60800 new:11:0:60000 new:12:0:61000 cycle:31 handdel:12 prune new:13:3:60000 cycle:31 prune"), false); v != "" {
		t.Errorf("%s\ntrail %v", v, trail)
	}
}

// After quarantine_dir changes and Stash re-creates a scene from the old one,
// a multifile group does not keep the copy there and delete the library's.
func TestR24AMultifileNeverKeepsAFileInAnOldQuarantine(t *testing.T) {
	if v, trail, _ := r20Run(t, 1, 0, r20Parse("new:1:101:1014650 new:10:28:61500 new:11:55:1014520 new:19:15:59300 new:20:88:1014520 new:21:42:59300 new:25:33:59900 dupfile:25:g194 cycle:17 qdir outage:2 back"), false); v != "" {
		t.Errorf("%s\ntrail %v", v, trail)
	}
}

// A longer file hand-merged onto the keeper holds it: a shorter group's copy
// is not deleted, nor that file as a leftover.
func TestR27AKeepersOtherFileHoldsIt(t *testing.T) {
	if v, trail, _ := r20Run(t, 1, 0, r20Parse("new:15:59:59150 new:18:48:58800 cycle:7 handmerge:18:15 reprobe:f18:1150 new:22:27:59900 sidedit:22 sidedit:22"), false); v != "" {
		t.Errorf("%s\ntrail %v", v, trail)
	}
}
