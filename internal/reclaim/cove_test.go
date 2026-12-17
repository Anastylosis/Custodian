package reclaim

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/Anastylosis/Custodian/internal/ledger"
	cove "github.com/Anastylosis/cove-go"
	stash "github.com/Anastylosis/stash-go"
)

// coveWorld is fakeStash's scenes served as Cove, and the product's client
// to it.
func coveWorld(t *testing.T, scenes ...stash.Scene) (*fakeStash, *fakeCove, *coveAdapter, *ledger.Ledger) {
	t.Helper()
	f, _ := newFakeStash(t, scenes...)
	fc := newFakeCove(t, f, 1)
	return f, fc, fc.client(), newLedger(t)
}

func tagNamesOf(sc stash.Scene, fc *fakeCove) []string {
	var out []string
	for _, t := range sc.Tags {
		n := fc.tagNames[t.ID]
		if n == "" {
			n = t.Name
		}
		out = append(out, n)
	}
	slices.Sort(out)
	return out
}

func TestCoveApplyThenPruneKeepsTheKeepersMetadata(t *testing.T) {
	for _, keeperTagged := range []bool{true, false} {
		t.Run(map[bool]string{true: "keeper tagged", false: "no tags"}[keeperTagged], func(t *testing.T) {
			keeper := scene("10", "/data/keep/better.mp4", 4<<30, withTitle("Keeper"))
			if keeperTagged {
				keeper.Tags = []stash.Tag{{ID: "tag-k", Name: "Kept"}}
			}
			loser := scene("11", "/data/keep/sub/worse.mp4", 2<<30, withTitle("Loser"), withDirector("D"))
			loser.StashIDs = []stash.StashID{{Endpoint: "https://sb", ID: "other"}}
			f, fc, c, l := coveWorld(t, keeper, loser)
			seedGroups(t, l, planned{sig1, "10", []stash.Scene{keeper, loser}})

			rep, err := Apply(t.Context(), c, l, Options{Commit: true, BackupDir: t.TempDir()})
			if err != nil || len(rep.Groups) != 1 || !rep.Groups[0].Done {
				t.Fatalf("Apply: %v %+v", err, rep.Groups)
			}
			if !rep.Backup.Taken || !rep.Backup.OnServer || !strings.HasPrefix(rep.Backup.ServerFile, "/backups/") {
				t.Errorf("backup = %+v", rep.Backup)
			}
			if _, err := os.Stat(rep.ChangesFile); err != nil || filepath.Dir(rep.ChangesFile) != rep.Backup.Dir {
				t.Errorf("changes file %q: %v", rep.ChangesFile, err)
			}
			moved, _ := f.scene("11")
			if moved.Files[0].Path != "/data/_quarantine/worse.mp4" || !slices.Contains(tagNamesOf(moved, fc), DefaultTag) {
				t.Fatalf("loser after apply: %+v", moved)
			}
			applied, _ := f.scene("10")
			if applied.Director != "D" || len(applied.StashIDs) != 1 {
				t.Errorf("keeper after apply: director %q stash ids %v", applied.Director, applied.StashIDs)
			}

			ageApplied(t, l)
			prep, err := Prune(t.Context(), c, l, PruneOptions{Commit: true, BackupDir: t.TempDir()})
			if err != nil || len(prep.Groups) != 1 || !prep.Groups[0].Done {
				t.Fatalf("Prune: %v %+v", err, prep.Groups)
			}
			if _, ok := f.scene("11"); ok {
				t.Error("loser scene survived the merge")
			}
			k, _ := f.scene("10")
			if len(k.Files) != 1 || k.Files[0].ID != "f10" {
				t.Errorf("keeper files after prune: %+v", k.Files)
			}
			if got, want := tagNamesOf(k, fc), tagNamesOf(applied, fc); !slices.Equal(got, want) {
				t.Errorf("keeper tags after prune = %v, want %v as apply left them", got, want)
			}
			if k.Title != "Keeper" || k.Director != "D" || len(k.StashIDs) != 1 {
				t.Errorf("keeper after prune: %+v", k)
			}
			assertVerdict(t, l, sig1, ledger.VerdictReclaimed)
		})
	}
}

func TestCoveApplyUndoApplyKeepsTheName(t *testing.T) {
	keeper := scene("10", "/data/keep/better.mp4", 4<<30)
	loser := scene("11", "/data/keep/sub/worse.mp4", 2<<30)
	f, _, c, l := coveWorld(t, keeper, loser)
	seedGroups(t, l, planned{sig1, "10", []stash.Scene{keeper, loser}})

	for round := range 2 {
		rep, err := Apply(t.Context(), c, l, Options{Commit: true, BackupDir: t.TempDir()})
		if err != nil || len(rep.Groups) != 1 || !rep.Groups[0].Done {
			t.Fatalf("round %d Apply: %v %+v", round, err, rep.Groups)
		}
		if sc, _ := f.scene("11"); sc.Files[0].Path != "/data/_quarantine/worse.mp4" {
			t.Fatalf("round %d: loser at %s", round, sc.Files[0].Path)
		}
		urep, err := Undo(t.Context(), c, l, UndoOptions{Signature: sig1, Commit: true})
		if err != nil || len(urep.Groups) != 1 || !urep.Groups[0].Done {
			t.Fatalf("round %d Undo: %v %+v", round, err, urep.Groups)
		}
		if sc, _ := f.scene("11"); sc.Files[0].Path != "/data/keep/sub/worse.mp4" || len(sc.Tags) != 0 {
			t.Fatalf("round %d: loser after undo %+v", round, sc)
		}
		syncAll(t, f, l)
		assertVerdict(t, l, sig1, ledger.VerdictCertain)
	}
}

// syncAll copies the fake's scenes into the ledger, as a full sync would.
func syncAll(t *testing.T, f *fakeStash, l *ledger.Ledger) {
	t.Helper()
	ctx := t.Context()
	run, _ := l.BeginRun(ctx, "full", "")
	f.mu.Lock()
	var all []stash.Scene
	for _, sc := range f.scenes {
		all = append(all, sc)
	}
	f.mu.Unlock()
	if err := l.UpsertScenes(ctx, run, all); err != nil {
		t.Fatal(err)
	}
	_, _, _ = l.TombstoneUnseen(ctx, run)
	_ = l.FinishRun(ctx, run, ledger.RunSummary{})
}

func TestCoveSkipsLosersThatShareAName(t *testing.T) {
	keeper := scene("10", "/data/keep/a/clip.mp4", 4<<30)
	l1 := scene("11", "/data/keep/b/clip.mp4", 2<<30)
	l2 := scene("12", "/data/keep/c/Clip.mkv", 2<<30)
	f, _, c, l := coveWorld(t, keeper, l1, l2)
	seedGroups(t, l, planned{"scene:10+scene:11+scene:12", "10", []stash.Scene{keeper, l1, l2}})

	rep, err := Apply(t.Context(), c, l, Options{Commit: true, BackupDir: t.TempDir()})
	if err != nil || len(rep.Groups) != 1 {
		t.Fatalf("Apply: %v %+v", err, rep.Groups)
	}
	g := rep.Groups[0]
	if !g.Skipped || !strings.Contains(g.Reason, "scene 11 and scene 12") || !strings.Contains(g.Reason, "cannot rename") {
		t.Errorf("group = %+v", g)
	}
	if got := f.writes(); !slices.Equal(got, []string{"backupDatabase"}) {
		t.Errorf("writes = %v, want only the backup", got)
	}
}

func TestCoveWaitsForANameTakenInQuarantine(t *testing.T) {
	keeper := scene("10", "/data/keep/a/clip.mp4", 4<<30)
	loser := scene("11", "/data/keep/b/clip.mp4", 2<<30)
	other := scene("20", "/data/_quarantine/clip.mp4", 1<<30)
	f, _, c, l := coveWorld(t, keeper, loser, other)
	seedGroups(t, l, planned{sig1, "10", []stash.Scene{keeper, loser}})

	rep, err := Apply(t.Context(), c, l, Options{Commit: true, BackupDir: t.TempDir()})
	if err != nil || len(rep.Groups) != 1 {
		t.Fatalf("Apply: %v %+v", err, rep.Groups)
	}
	if g := rep.Groups[0]; !g.Skipped || !strings.Contains(g.Reason, "is there already") {
		t.Errorf("group = %+v", g)
	}

	// Once the name is free, the group goes.
	f.mu.Lock()
	delete(f.scenes, "20")
	f.mu.Unlock()
	syncAll(t, f, l)
	rep, err = Apply(t.Context(), c, l, Options{Commit: true, BackupDir: t.TempDir()})
	if err != nil || len(rep.Groups) != 1 || !rep.Groups[0].Done {
		t.Fatalf("second Apply: %v %+v", err, rep.Groups)
	}
}

func TestCoveRefusesAQuarantineDirThatIsNotThere(t *testing.T) {
	keeper := scene("10", "/data/keep/better.mp4", 4<<30)
	loser := scene("11", "/data/keep/worse.mp4", 2<<30)
	for _, dir := range []string{"/data/nowhere", "/tmp"} {
		f, _, c, l := coveWorld(t, keeper, loser)
		seedGroups(t, l, planned{sig1, "10", []stash.Scene{keeper, loser}})
		_, err := Apply(t.Context(), c, l, Options{Commit: true, BackupDir: t.TempDir(), QuarantineDir: dir})
		if err == nil || !strings.Contains(err.Error(), "nothing was changed") {
			t.Errorf("%s: err = %v", dir, err)
		}
		if got := f.writes(); len(got) != 0 {
			t.Errorf("%s: writes = %v", dir, got)
		}
	}
}

func TestCoveMovesNeitherOutsideTheLibraryNorRenames(t *testing.T) {
	sc := scene("10", "/data/keep/a.mp4", 1<<30)
	f, _, c, _ := coveWorld(t, sc)
	ctx := t.Context()
	// /tmp exists on the fake Cove, which would move a file there.
	if err := c.MoveFiles(ctx, []string{"f10"}, stash.MoveTarget{Folder: "/tmp", Basename: "a.mp4"}); err == nil || !strings.Contains(err.Error(), "outside Cove's library") {
		t.Errorf("outside the library: %v", err)
	}
	if err := c.MoveFiles(ctx, []string{"f10"}, stash.MoveTarget{Folder: DefaultQuarantineDir, Basename: "b.mp4"}); err == nil || !strings.Contains(err.Error(), "cannot rename") {
		t.Errorf("rename: %v", err)
	}
	if got := f.writes(); len(got) != 0 {
		t.Errorf("writes = %v", got)
	}
	if err := c.MoveFiles(ctx, []string{"f10"}, stash.MoveTarget{Folder: "/data/keep", Basename: "a.mp4"}); err != nil {
		t.Errorf("a file already there: %v", err)
	}
	if err := c.MoveFiles(ctx, []string{"f10"}, stash.MoveTarget{Folder: DefaultQuarantineDir, Basename: "a.mp4"}); err != nil {
		t.Errorf("a plain move: %v", err)
	}
	if got, _ := f.scene("10"); got.Files[0].Path != "/data/_quarantine/a.mp4" {
		t.Errorf("file at %s", got.Files[0].Path)
	}
}

func TestCoveUndoLeavesALoserWhoseFolderIsGone(t *testing.T) {
	keeper := scene("10", "/data/keep/better.mp4", 4<<30)
	loser := scene("11", "/data/keep/sub/worse.mp4", 2<<30)
	f, fc, c, l := coveWorld(t, keeper, loser)
	seedGroups(t, l, planned{sig1, "10", []stash.Scene{keeper, loser}})
	if rep, err := Apply(t.Context(), c, l, Options{Commit: true, BackupDir: t.TempDir()}); err != nil || !rep.Groups[0].Done {
		t.Fatalf("Apply: %v %+v", err, rep.Groups)
	}
	f.mu.Lock()
	delete(fc.dirs, "/data/keep/sub") // the operator removed the emptied folder
	f.mu.Unlock()
	writes := len(f.writes())

	urep, err := Undo(t.Context(), c, l, UndoOptions{Signature: sig1, Commit: true})
	if err != nil || len(urep.Groups) != 1 || urep.Groups[0].Done {
		t.Fatalf("Undo: %v %+v", err, urep.Groups)
	}
	lr := urep.Groups[0].Losers
	if len(lr) != 1 || len(lr[0].Errs) == 0 || !strings.Contains(lr[0].Errs[0], "still tagged") || !strings.Contains(lr[0].Errs[0], "does not exist") {
		t.Errorf("loser = %+v", lr)
	}
	if sc, _ := f.scene("11"); sc.Files[0].Path != "/data/_quarantine/worse.mp4" || len(sc.Tags) == 0 {
		t.Errorf("loser moved or untagged: %+v", sc)
	}
	// The keeper's union is undone; nothing was sent for the loser.
	for _, op := range f.writes()[writes:] {
		if op == "moveFiles" || op == "bulkSceneUpdate" {
			t.Errorf("undo sent %s for a loser it could not bring back", op)
		}
	}
	assertVerdict(t, l, sig1, ledger.VerdictQuarantined)
}

func TestCoveBackupFailureStopsBeforeAnyWrite(t *testing.T) {
	keeper := scene("10", "/data/keep/better.mp4", 4<<30)
	loser := scene("11", "/data/keep/worse.mp4", 2<<30)
	f, _, c, l := coveWorld(t, keeper, loser)
	seedGroups(t, l, planned{sig1, "10", []stash.Scene{keeper, loser}})
	f.failOn["backupDatabase"] = "disk full"
	rep, err := Apply(t.Context(), c, l, Options{Commit: true, BackupDir: t.TempDir()})
	if err == nil || rep.Backup.Taken || !strings.Contains(rep.Backup.Err, "disk full") {
		t.Fatalf("err = %v backup = %+v", err, rep.Backup)
	}
	if got := f.writes(); !slices.Equal(got, []string{"backupDatabase"}) {
		t.Errorf("writes = %v", got)
	}
	if !strings.Contains(rep.String(), "FAILED") {
		t.Errorf("report:\n%s", rep.String())
	}
}

func TestCoveMultifileApplyPruneAndUndo(t *testing.T) {
	for _, then := range []string{"prune", "undo"} {
		t.Run(then, func(t *testing.T) {
			sc := multifileScene("10",
				sameBytes(stash.File{ID: "f10a", Basename: "take1.mp4", Path: "/data/keep/take1.mp4"}),
				sameBytes(stash.File{ID: "f10b", Basename: "take2.mp4", Path: "/data/keep/b/take2.mp4"}),
			)
			f, fc, c, l := coveWorld(t, sc)
			fc.stale = 1 // every first read after a write is stale
			seedMultifileGroup(t, l, sigMF, sc, "f10b")

			rep, err := Apply(t.Context(), c, l, Options{Commit: true, BackupDir: t.TempDir()})
			if err != nil || len(rep.Multifiles) != 1 || !rep.Multifiles[0].Done || !rep.Multifiles[0].PrimarySet {
				t.Fatalf("Apply: %v %+v", err, rep.Multifiles)
			}
			got, _ := f.scene("10")
			if got.Files[0].ID != "f10b" || got.Files[1].Path != "/data/_quarantine/take1.mp4" {
				t.Fatalf("after apply: %+v", got.Files)
			}
			if then == "prune" {
				ageApplied(t, l)
				prep, err := Prune(t.Context(), c, l, PruneOptions{Commit: true, BackupDir: t.TempDir()})
				if err != nil || len(prep.Groups) != 1 || !prep.Groups[0].Done {
					t.Fatalf("Prune: %v %+v", err, prep.Groups)
				}
				if got, _ := f.scene("10"); len(got.Files) != 1 || got.Files[0].ID != "f10b" {
					t.Errorf("after prune: %+v", got.Files)
				}
				return
			}
			urep, err := Undo(t.Context(), c, l, UndoOptions{Signature: sigMF, Commit: true})
			if err != nil || len(urep.Multifiles) != 1 || !urep.Multifiles[0].Done {
				t.Fatalf("Undo: %v %+v", err, urep.Multifiles)
			}
			got, _ = f.scene("10")
			if got.Files[0].ID != "f10a" || got.Files[0].Path != "/data/keep/take1.mp4" {
				t.Errorf("after undo: %+v", got.Files)
			}
		})
	}
}

func TestCoveReadsAfterItsOwnWritesAreFresh(t *testing.T) {
	sc := scene("10", "/data/keep/a.mp4", 1<<30)
	_, fc, c, _ := coveWorld(t, sc)
	fc.stale = 1
	ctx := t.Context()
	tag, err := c.EnsureTag(ctx, "x")
	if err != nil {
		t.Fatal(err)
	}
	if err := c.AddSceneTags(ctx, []string{tag}, "10"); err != nil {
		t.Fatal(err)
	}
	// Another client reading at once gets Cove's cached copy...
	raw := cove.NewClient(fc.srv.URL, cove.WithAPIToken("tok"))
	v, err := raw.GetVideo(ctx, 1)
	if err != nil || len(v.Tags) != 0 || fc.staleSeen != 1 {
		t.Fatalf("raw read: %+v %v, stale reads %d", v, err, fc.staleSeen)
	}
	// ...the one that wrote waits it out.
	got, _, err := c.FindScene(ctx, "10")
	if err != nil || len(got.Tags) != 1 {
		t.Errorf("FindScene after AddSceneTags: %+v %v", got, err)
	}
}

// TestSessionsOnCove runs every session generator, a few seeds each, with
// the product on the fake Cove. CUSTODIAN_SESSIONS_COVE=1 runs the
// generators' own tests on it at any length.
func TestSessionsOnCove(t *testing.T) {
	sessionsOnCove = true
	t.Cleanup(func() { sessionsOnCove = false })
	seeds := platformSeeds(15)
	t.Setenv("CUSTODIAN_GEN_SEEDS", strconv.Itoa(seeds))
	t.Setenv("CUSTODIAN_GEN_START", "1")
	t.Run("whole copies", TestRandomSessionsKeepWholeCopiesAndSettle)
	for _, ops := range []string{"", "1"} {
		t.Run("operator actions"+map[string]string{"": "", "1": " and r21 ops"}[ops], func(t *testing.T) {
			t.Setenv("CUSTODIAN_R21_OPS", ops)
			for seed := 1; seed <= seeds; seed++ {
				var v string
				t.Run(strconv.Itoa(seed), func(t *testing.T) {
					v, _, _ = r19Run(t, uint64(seed), 30, nil, false)
					if v == "" {
						v, _, _ = r20Run(t, uint64(seed), 60, nil, false)
					}
				})
				if v != "" {
					t.Errorf("seed %d: %s", seed, v)
				}
			}
		})
	}
}

// A subtitle prune left in quarantine would be taken up by a video of its
// owner's name moving in: such a loser waits too.
func TestCoveWaitsForASubtitleLeftInQuarantine(t *testing.T) {
	keeper := scene("10", "/data/keep/a/clip.mp4", 4<<30)
	loser := scene("11", "/data/keep/b/clip.mp4", 2<<30)
	f, fc, c, l := coveWorld(t, keeper, loser)
	fc.texts = []string{"/data/_quarantine/clip.en.srt"}
	seedGroups(t, l, planned{sig1, "10", []stash.Scene{keeper, loser}})
	rep, err := Apply(t.Context(), c, l, Options{Commit: true, BackupDir: t.TempDir()})
	if err != nil || len(rep.Groups) != 1 || !rep.Groups[0].Skipped || !strings.Contains(rep.Groups[0].Reason, "is there already") {
		t.Fatalf("Apply: %v %+v", err, rep.Groups)
	}
	if got := f.writes(); !slices.Equal(got, []string{"backupDatabase"}) {
		t.Errorf("writes = %v", got)
	}
}

func TestCoveAFailedMergeLeavesTheLosersTagged(t *testing.T) {
	keeper := scene("10", "/data/keep/better.mp4", 4<<30)
	loser := scene("11", "/data/keep/sub/worse.mp4", 2<<30, func(sc *stash.Scene) { sc.Tags = []stash.Tag{{ID: "tag-r", Name: "Real"}} })
	f, fc, c, l := coveWorld(t, keeper, loser)
	seedGroups(t, l, planned{sig1, "10", []stash.Scene{keeper, loser}})
	if rep, err := Apply(t.Context(), c, l, Options{Commit: true, BackupDir: t.TempDir()}); err != nil || !rep.Groups[0].Done {
		t.Fatalf("Apply: %v %+v", err, rep.Groups)
	}
	ageApplied(t, l)
	f.failOn["sceneMerge"] = "boom"
	prep, _ := Prune(t.Context(), c, l, PruneOptions{Commit: true, BackupDir: t.TempDir()})
	if len(prep.Groups) != 1 || prep.Groups[0].Done {
		t.Fatalf("Prune: %+v", prep.Groups)
	}
	sc, _ := f.scene("11")
	if got := tagNamesOf(sc, fc); !slices.Equal(got, []string{"Real", DefaultTag}) {
		t.Errorf("loser tags after a failed merge = %v", got)
	}
	assertVerdict(t, l, sig1, ledger.VerdictQuarantined)
}

// An interrupt landing between the merge and the keeper's restore does not
// leave the losers' tags, the quarantine tag among them, on the keeper.
func TestCoveAnInterruptAfterTheMergeStillRestoresTheKeeper(t *testing.T) {
	keeper := scene("10", "/data/keep/better.mp4", 4<<30)
	loser := scene("11", "/data/keep/sub/worse.mp4", 2<<30)
	f, fc, c, l := coveWorld(t, keeper, loser)
	seedGroups(t, l, planned{sig1, "10", []stash.Scene{keeper, loser}})
	if rep, err := Apply(t.Context(), c, l, Options{Commit: true, BackupDir: t.TempDir()}); err != nil || !rep.Groups[0].Done {
		t.Fatalf("Apply: %v %+v", err, rep.Groups)
	}
	ageApplied(t, l)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	merged := false
	f.onCall = func(op string, _ int) {
		if merged {
			cancel()
		}
		merged = merged || op == "sceneMerge"
	}
	_, _ = Prune(ctx, c, l, PruneOptions{Commit: true, BackupDir: t.TempDir()})
	f.onCall = nil
	if !merged || ctx.Err() == nil {
		t.Fatalf("the interrupt did not land after the merge (merged %v)", merged)
	}
	k, _ := f.scene("10")
	if got := tagNamesOf(k, fc); len(got) != 0 {
		t.Errorf("keeper tags = %v, want none", got)
	}
	if _, ok := f.scene("11"); ok {
		t.Error("the loser was not merged")
	}
}

// Cove keeps listing a keeper whose file went from its disk behind its back:
// prune must not delete the loser, the copy that is left.
func TestCovePruneKeepsTheLoserOfAKeeperGoneFromDisk(t *testing.T) {
	keeper := scene("10", "/data/keep/better.mp4", 4<<30)
	loser := scene("11", "/data/keep/sub/worse.mp4", 2<<30)
	f, fc, c, l := coveWorld(t, keeper, loser)
	seedGroups(t, l, planned{sig1, "10", []stash.Scene{keeper, loser}})
	if rep, err := Apply(t.Context(), c, l, Options{Commit: true, BackupDir: t.TempDir()}); err != nil || !rep.Groups[0].Done {
		t.Fatalf("Apply: %v %+v", err, rep.Groups)
	}
	ageApplied(t, l)
	fc.offDisk = map[string]bool{"/data/keep/better.mp4": true}
	prep, _ := Prune(t.Context(), c, l, PruneOptions{Commit: true, BackupDir: t.TempDir()})
	if len(prep.Groups) != 1 || prep.Groups[0].Done || !strings.Contains(strings.Join(prep.Groups[0].Errs, " "), "is not on the server's disk") {
		t.Fatalf("Prune: %+v", prep.Groups)
	}
	if _, ok := f.scenes["11"]; !ok || slices.Contains(f.writes(), "deleteFiles") || slices.Contains(f.writes(), "sceneMerge") {
		t.Errorf("the loser went: writes %v", f.writes())
	}
	fc.offDisk = nil
	prep, _ = Prune(t.Context(), c, l, PruneOptions{Commit: true, BackupDir: t.TempDir()})
	if len(prep.Groups) != 1 || !prep.Groups[0].Done {
		t.Errorf("Prune with the keeper back: %+v", prep.Groups)
	}
}
