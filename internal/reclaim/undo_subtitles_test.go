package reclaim

import (
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/Anastylosis/Custodian/internal/ledger"
	"github.com/Anastylosis/Custodian/internal/pathmap"
	"github.com/Anastylosis/Custodian/internal/sidecar"
)

const (
	quarantinedSub = "/data/_quarantine/worse.en.srt"
	homeSub        = "/data/tmp/worse.en.srt"
)

// A subtitle that will not come back keeps the group on record, and the same
// undo, run again, fetches it and then restores the keeper.
func TestUndoIsNotDoneWhileASubtitleIsStillInQuarantine(t *testing.T) {
	f, c, l, mem := approvalWorld(t)
	mover := memMover(t, mem)
	applied, err := Apply(t.Context(), c, l, Options{Commit: true, BackupDir: t.TempDir(), Sidecars: mover})
	if err != nil {
		t.Fatal(err)
	}
	mem.FailRename[quarantinedSub] = errors.New("permission denied")

	rep, err := Undo(t.Context(), c, l, UndoOptions{Signature: sig1, Commit: true, Sidecars: mover})
	if err != nil {
		t.Fatal(err)
	}
	if done, _, failed := rep.Counts(); done != 0 || failed != 1 {
		t.Fatalf("Counts = %d done, %d failed, want 0, 1:\n%s", done, failed, rep)
	}
	if got := pathOf(t, f, "11"); got != "/data/tmp/worse.mp4" {
		t.Errorf("loser sits at %s, want it home", got)
	}
	if !containsSubstring(rep.Groups[0].Errs, "1 of 1 subtitles could not be moved back") {
		t.Errorf("Errs = %v", rep.Groups[0].Errs)
	}
	assertVerdict(t, l, sig1, ledger.VerdictQuarantined)

	// Half undone is nothing for prune.
	backdateRun(t, l, applied.RunID, 2*DefaultAge)
	pruned, err := Prune(t.Context(), c, l, PruneOptions{Sidecars: mover})
	if err != nil {
		t.Fatal(err)
	}
	for _, g := range pruned.Groups {
		if g.Signature == sig1 && !g.Skipped {
			t.Errorf("prune would act on it: %+v", g)
		}
	}

	delete(mem.FailRename, quarantinedSub)
	dry, err := Undo(t.Context(), c, l, UndoOptions{Signature: sig1, Sidecars: mover})
	if err != nil || dry.Groups[0].Plan == "" || len(dry.Groups[0].Losers[0].Sidecars) != 1 {
		t.Fatalf("second dry run: %v\n%s", err, dry)
	}
	rep, err = Undo(t.Context(), c, l, UndoOptions{
		Signature: sig1, Commit: true, Sidecars: mover, Approved: map[string]string{sig1: dry.Groups[0].Plan},
	})
	if err != nil || !rep.Groups[0].Done {
		t.Fatalf("second undo: %v\n%s", err, rep)
	}
	if !mem.Files[homeSub] || mem.Files[quarantinedSub] {
		t.Errorf("the subtitle did not come back:\n%s", mem)
	}
	if keeper, _ := f.scene("10"); keeper.Title != "" {
		t.Errorf("keeper title = %q, want it restored", keeper.Title)
	}
	assertVerdict(t, l, sig1, ledger.VerdictCertain)
}

// A quarantine folder that cannot be read may hold subtitles: the video goes
// home, the group stays on record. Without sidecar access it is released.
func TestUndoIsNotDoneWhenQuarantineCannotBeRead(t *testing.T) {
	setup := func(t *testing.T) (UndoOptions, func(UndoOptions) UndoReport, *errDirFS, *ledger.Ledger) {
		_, c, l, mem := approvalWorld(t)
		if _, err := Apply(t.Context(), c, l, Options{Commit: true, BackupDir: t.TempDir(), Sidecars: memMover(t, mem)}); err != nil {
			t.Fatal(err)
		}
		fs := &errDirFS{Mem: mem, dir: "/data/_quarantine", err: errors.New("permission denied")}
		mp, err := pathmap.New(nil)
		if err != nil {
			t.Fatal(err)
		}
		mover, err := sidecar.NewMover(fs, mp, nil)
		if err != nil {
			t.Fatal(err)
		}
		opts := UndoOptions{Signature: sig1, Commit: true, Sidecars: mover}
		undo := func(o UndoOptions) UndoReport {
			rep, err := Undo(t.Context(), c, l, o)
			if err != nil {
				t.Fatal(err)
			}
			return rep
		}
		rep := undo(opts)
		if g := rep.Groups[0]; g.Done || !g.Losers[0].MovedBack || !containsSubstring(g.Errs, "permission denied") {
			t.Fatalf("group = %+v, want the video home and the group not done", g)
		}
		assertVerdict(t, l, sig1, ledger.VerdictQuarantined)
		if g := undo(opts).Groups[0]; g.Done {
			t.Fatalf("group = %+v, want it not done while the folder cannot be read", g)
		}
		return opts, undo, fs, l
	}
	t.Run("readable again", func(t *testing.T) {
		opts, undo, fs, l := setup(t)
		fs.dir = ""
		if rep := undo(opts); !rep.Groups[0].Done || !fs.Files[homeSub] {
			t.Fatalf("%s\n%s", rep, fs.Mem)
		}
		assertVerdict(t, l, sig1, ledger.VerdictCertain)
	})
	t.Run("sidecars off", func(t *testing.T) {
		opts, undo, _, l := setup(t)
		opts.Sidecars = nil
		if rep := undo(opts); !rep.Groups[0].Done {
			t.Fatalf("%s", rep)
		}
		assertVerdict(t, l, sig1, ledger.VerdictCertain)
	})
}

func TestMultifileUndoIsNotDoneWhileASubtitleIsStillInQuarantine(t *testing.T) {
	_, c, l, mem := approvalWorld(t)
	mem.Files["/data/keep/take1.en.srt"] = true
	mover := memMover(t, mem)
	if _, err := Apply(t.Context(), c, l, Options{Commit: true, BackupDir: t.TempDir(), Sidecars: mover}); err != nil {
		t.Fatal(err)
	}
	const sub = "/data/_quarantine/take1.en.srt"
	if !mem.Files[sub] {
		t.Fatalf("fixture: no subtitle in quarantine:\n%s", mem)
	}
	mem.FailRename[sub] = errors.New("permission denied")
	opts := UndoOptions{Signature: sigMF, Commit: true, Sidecars: mover}

	rep, err := Undo(t.Context(), c, l, opts)
	if err != nil || rep.Multifiles[0].Done || !rep.Multifiles[0].Moved[0].MovedBack {
		t.Fatalf("%v\n%s", err, rep)
	}
	assertVerdict(t, l, sigMF, ledger.VerdictQuarantined)

	delete(mem.FailRename, sub)
	rep, err = Undo(t.Context(), c, l, opts)
	if err != nil || !rep.Multifiles[0].Done || !rep.Multifiles[0].PrimaryRestored {
		t.Fatalf("second undo: %v\n%s", err, rep)
	}
	if !mem.Files["/data/keep/take1.en.srt"] || mem.Files[sub] {
		t.Errorf("the subtitle did not come back:\n%s", mem)
	}
	assertVerdict(t, l, sigMF, ledger.VerdictCertain)
}

// A loser an earlier prune merged and could not delete takes its subtitles
// home too.
func TestUndoBringsTheSubtitlesOfAMergedLoserBack(t *testing.T) {
	const from, to = "/mnt/lib/_quarantine/worse.en.srt", "/mnt/lib/tmp/worse.en.srt"
	mover, mem := newRetiringMover(t, "/mnt/lib/keep/best.mp4", "/mnt/lib/_quarantine/worse.mp4", from)
	f, c, l := mergedNotDeleted(t, PruneOptions{Sidecars: mover})
	mem.FailRename[from] = errors.New("permission denied")
	opts := UndoOptions{Signature: sig1, Commit: true, Sidecars: mover}

	rep, err := Undo(t.Context(), c, l, opts)
	if err != nil || rep.Groups[0].Done || !rep.Groups[0].Losers[0].MovedBack {
		t.Fatalf("%v\n%s", err, rep)
	}
	assertVerdict(t, l, sig1, ledger.VerdictQuarantined)
	delete(mem.Files, "/mnt/lib/_quarantine/worse.mp4")
	mem.Files["/mnt/lib/tmp/worse.mp4"] = true

	delete(mem.FailRename, from)
	moves := countOf(f.writes(), "moveFiles")
	rep, err = Undo(t.Context(), c, l, opts)
	if err != nil || !rep.Groups[0].Done {
		t.Fatalf("second undo: %v\n%s", err, rep)
	}
	if !mem.Files[to] || mem.Files[from] {
		t.Errorf("the subtitle did not come back:\n%s", mem)
	}
	if countOf(f.writes(), "moveFiles") != moves {
		t.Error("the video was moved twice")
	}
	assertVerdict(t, l, sig1, ledger.VerdictCertain)
}

// A subtitle whose place at home is taken is never written over. The group is
// released, and the total says that one stayed.
func TestUndoCountsASubtitleItLeavesOnPurpose(t *testing.T) {
	_, c, l, mem := approvalWorld(t)
	mover := memMover(t, mem)
	if _, err := Apply(t.Context(), c, l, Options{Commit: true, BackupDir: t.TempDir(), Sidecars: mover}); err != nil {
		t.Fatal(err)
	}
	mem.Files[homeSub] = true

	rep, err := Undo(t.Context(), c, l, UndoOptions{Signature: sig1, Commit: true, Sidecars: mover})
	if err != nil || !rep.Groups[0].Done {
		t.Fatalf("%v\n%s", err, rep)
	}
	if !mem.Files[quarantinedSub] || slices.Contains(mem.Renames, quarantinedSub+" -> "+homeSub) {
		t.Errorf("the subtitle moved over another:\n%s", mem)
	}
	if out := rep.String(); !strings.Contains(out, "destination already exists") || !strings.Contains(out, "subtitles left where they were: 1") {
		t.Errorf("report:\n%s", out)
	}
}
