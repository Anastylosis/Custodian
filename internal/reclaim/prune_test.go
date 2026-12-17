package reclaim

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Anastylosis/Custodian/internal/ledger"
	"github.com/Anastylosis/Custodian/internal/pathmap"
	"github.com/Anastylosis/Custodian/internal/sidecar"
	"github.com/Anastylosis/Custodian/internal/vfs"
	stash "github.com/Anastylosis/stash-go"
)

// quarantined seeds a group `apply` has already acted on, with the applying
// run backdated by age so the retention window can be exercised.
func quarantinedGroup(t *testing.T, l *ledger.Ledger, signature, keeper string, scenes []stash.Scene, age time.Duration) {
	t.Helper()
	ctx := t.Context()
	seedGroups(t, l, planned{signature, keeper, scenes})

	runID, err := l.BeginRun(ctx, "apply", "")
	if err != nil {
		t.Fatalf("BeginRun: %v", err)
	}
	when := time.Now().UTC().Add(-age).Format(time.RFC3339)
	if _, err := l.DB().ExecContext(ctx, `UPDATE run SET started_at = ? WHERE id = ?`, when, runID); err != nil {
		t.Fatalf("backdating the apply run: %v", err)
	}
	if err := l.SetOutcome(ctx, signature, ledger.VerdictQuarantined, runID); err != nil {
		t.Fatalf("SetOutcome: %v", err)
	}
	logQuarantine(t, l, runID, keeper, scenes)
	for _, sc := range scenes {
		if pf := sc.PrimaryFile(); sc.ID != keeper && pf != nil {
			if err := l.RecordApplied(ctx, signature, ledger.AppliedFile{SceneID: sc.ID, FileID: pf.ID, Path: pf.Path, Duration: pf.Duration}); err != nil {
				t.Fatalf("RecordApplied: %v", err)
			}
		}
	}
}

// logQuarantine writes the rows apply logs for every loser it quarantines — the
// tag, and the move of its primary file from the library to where the fixture
// has it now. Prune deletes only what such a row names.
func logQuarantine(t *testing.T, l *ledger.Ledger, runID int64, keeper string, scenes []stash.Scene) {
	t.Helper()
	ctx := t.Context()
	for _, sc := range scenes {
		if sc.ID == keeper {
			continue
		}
		pf := sc.PrimaryFile()
		for _, m := range []ledger.Mutation{
			{RunID: runID, Kind: "tag", Target: "scene " + sc.ID, To: DefaultTag},
			{RunID: runID, Kind: "move", Target: "file " + pf.ID, From: "/data/tmp/" + pf.Basename, To: pf.Path},
		} {
			id, err := l.AppendMutation(ctx, m)
			if err != nil {
				t.Fatalf("AppendMutation: %v", err)
			}
			if err := l.MarkMutation(ctx, id, true, ""); err != nil {
				t.Fatalf("MarkMutation: %v", err)
			}
		}
	}
}

// oldQuarantine is the shape every prune test starts from: a group
// quarantined 60 days ago whose loser still carries the tag.
func oldQuarantine(t *testing.T) (*fakeStash, *stash.Client, *ledger.Ledger) {
	t.Helper()
	scenes := []stash.Scene{
		scene("10", "/data/keep/best.mp4", 4<<30),
		scene("11", "/data/_quarantine/worse.mp4", 2<<30, withTag(DefaultTag)),
	}
	f, c := newFakeStash(t, scenes...)
	l := newLedger(t)
	quarantinedGroup(t, l, sig1, "10", scenes, 60*24*time.Hour)
	return f, c, l
}

func TestPruneDryRunSendsNoMutations(t *testing.T) {
	f, c, l := oldQuarantine(t)

	rep, err := Prune(t.Context(), c, l, PruneOptions{})
	if err != nil {
		t.Fatalf("Prune: %v", err)
	}
	if got := f.writes(); len(got) != 0 {
		t.Errorf("a dry run sent mutations: %v", got)
	}
	// The fixture's apply logged a tag and a move; the dry run adds nothing.
	if kinds := mutationKinds(t, l); !slices.Equal(kinds, []string{"tag", "move"}) {
		t.Errorf("a dry run wrote to the mutation log: %v", kinds)
	}
	if done, _, _, bytes := rep.Counts(); done != 1 || bytes != 2<<30 {
		t.Errorf("Counts() = %d / %d bytes", done, bytes)
	}
	out := rep.String()
	for _, want := range []string{"DRY RUN", "would sceneMerge 11 → 10", "delete:  /data/_quarantine/worse.mp4"} {
		if !strings.Contains(out, want) {
			t.Errorf("report is missing %q:\n%s", want, out)
		}
	}
	assertVerdict(t, l, sig1, ledger.VerdictQuarantined)
}

func TestPruneMergesThenDeletes(t *testing.T) {
	f, c, l := oldQuarantine(t)

	if _, err := Prune(t.Context(), c, l, PruneOptions{Commit: true, BackupDir: t.TempDir()}); err != nil {
		t.Fatalf("Prune: %v", err)
	}

	want := []string{"backupDatabase", "sceneMerge", "deleteFiles"}
	if got := f.writes(); !slices.Equal(got, want) {
		t.Fatalf("writes = %v, want %v", got, want)
	}

	merge, _ := f.input(t, "sceneMerge", 0)["input"].(map[string]any)
	if merge["destination"] != "10" {
		t.Errorf("merge destination = %v", merge["destination"])
	}
	if src, _ := merge["source"].([]any); len(src) != 1 || src[0] != "11" {
		t.Errorf("merge source = %v", merge["source"])
	}
	// The whole point of merging before deleting is that play history follows.
	if merge["play_history"] != true || merge["o_history"] != true {
		t.Errorf("merge history flags = %v / %v", merge["play_history"], merge["o_history"])
	}

	del := f.input(t, "deleteFiles", 0)
	if ids, _ := del["ids"].([]any); len(ids) != 1 || ids[0] != "f11" {
		t.Errorf("deleteFiles ids = %v", del["ids"])
	}

	if kinds := mutationKinds(t, l); !slices.Equal(kinds, []string{"tag", "move", "backup", "merge", "delete"}) {
		t.Errorf("mutation log = %v", kinds)
	}
	assertVerdict(t, l, sig1, ledger.VerdictReclaimed)
	assertAllOK(t, l)
}

func TestPruneLeavesAYoungQuarantineAlone(t *testing.T) {
	scenes := []stash.Scene{
		scene("10", "/data/keep/best.mp4", 4<<30),
		scene("11", "/data/_quarantine/worse.mp4", 2<<30, withTag(DefaultTag)),
	}
	f, c := newFakeStash(t, scenes...)
	l := newLedger(t)
	quarantinedGroup(t, l, sig1, "10", scenes, 24*time.Hour)

	rep, err := Prune(t.Context(), c, l, PruneOptions{Commit: true, BackupDir: t.TempDir()})
	if err != nil {
		t.Fatalf("Prune: %v", err)
	}
	if len(rep.Groups) != 0 {
		t.Errorf("groups = %+v, want none — it is only a day old", rep.Groups)
	}
	if slices.Contains(f.writes(), "sceneMerge") {
		t.Errorf("a one-day-old quarantine was pruned: %v", f.writes())
	}
	assertVerdict(t, l, sig1, ledger.VerdictQuarantined)
}

func TestPruneAgeIsConfigurable(t *testing.T) {
	scenes := []stash.Scene{
		scene("10", "/data/keep/best.mp4", 4<<30),
		scene("11", "/data/_quarantine/worse.mp4", 2<<30, withTag(DefaultTag)),
	}
	_, c := newFakeStash(t, scenes...)
	l := newLedger(t)
	quarantinedGroup(t, l, sig1, "10", scenes, 48*time.Hour)

	rep, err := Prune(t.Context(), c, l, PruneOptions{Age: 24 * time.Hour})
	if err != nil {
		t.Fatalf("Prune: %v", err)
	}
	if len(rep.Groups) != 1 {
		t.Errorf("groups = %d, want 1 at --age 24h", len(rep.Groups))
	}
}

func TestPruneSkipsARescuedLoser(t *testing.T) {
	scenes := []stash.Scene{
		scene("10", "/data/keep/best.mp4", 4<<30),
		scene("11", "/data/_quarantine/worse.mp4", 2<<30), // the tag was removed by hand
	}
	f, c := newFakeStash(t, scenes...)
	l := newLedger(t)
	quarantinedGroup(t, l, sig1, "10", scenes, 60*24*time.Hour)

	rep, err := Prune(t.Context(), c, l, PruneOptions{Commit: true, BackupDir: t.TempDir()})
	if err != nil {
		t.Fatalf("Prune: %v", err)
	}
	g := rep.Groups[0]
	if !g.Skipped || !strings.Contains(g.Reason, "rescued") {
		t.Fatalf("group = %+v, want a rescue skip", g)
	}
	if !slices.Contains(g.Rescued, "11") {
		t.Errorf("Rescued = %v", g.Rescued)
	}
	if slices.Contains(f.writes(), "deleteFiles") {
		t.Errorf("a rescued loser's file was deleted: %v", f.writes())
	}
	assertVerdict(t, l, sig1, ledger.VerdictQuarantined)
	if !strings.Contains(rep.String(), "SKIPPED") {
		t.Errorf("report does not show the skip:\n%s", rep.String())
	}
}

func TestPruneSkipsAGoneKeeper(t *testing.T) {
	f, c, l := oldQuarantine(t)
	delete(f.scenes, "10")

	rep, err := Prune(t.Context(), c, l, PruneOptions{})
	if err != nil {
		t.Fatalf("Prune: %v", err)
	}
	if !rep.Groups[0].Skipped || !strings.Contains(rep.Groups[0].Reason, "keeper 10 is gone") {
		t.Errorf("group = %+v", rep.Groups[0])
	}
}

func TestPruneSettlesAGroupWhoseLosersAreAlreadyGone(t *testing.T) {
	f, c, l := oldQuarantine(t)
	delete(f.scenes, "11")

	rep, err := Prune(t.Context(), c, l, PruneOptions{Commit: true, BackupDir: t.TempDir()})
	if err != nil {
		t.Fatalf("Prune: %v", err)
	}
	g := rep.Groups[0]
	if g.Skipped || g.Settled == "" || slices.Contains(f.writes(), "deleteFiles") || slices.Contains(f.writes(), "sceneMerge") {
		t.Errorf("group = %+v, writes %v; want it settled with nothing sent", g, f.writes())
	}
	gs, _ := l.Groups(t.Context(), ledger.GroupFilter{Verdict: ledger.VerdictReclaimed})
	merged, _ := l.MergedLengths(t.Context(), []string{"10"})
	if len(gs) != 1 || merged["10"] <= 0 {
		t.Errorf("reclaimed groups %d, merged %v; want the group settled and the keeper held to the gone copy", len(gs), merged)
	}
}

func TestPruneBackupFailureAbortsBeforeAnyDelete(t *testing.T) {
	f, c, l := oldQuarantine(t)
	f.failOn["backupDatabase"] = "server is unreachable"

	rep, err := Prune(t.Context(), c, l, PruneOptions{Commit: true, BackupDir: t.TempDir()})
	if err == nil {
		t.Fatal("Prune deleted without a backup")
	}
	if got := f.writes(); !slices.Equal(got, []string{"backupDatabase"}) {
		t.Errorf("writes = %v", got)
	}
	if len(rep.Groups) != 0 {
		t.Errorf("groups = %d, want none", len(rep.Groups))
	}
}

func TestPruneRecordsAFailedMerge(t *testing.T) {
	f, c, l := oldQuarantine(t)
	f.failOn["sceneMerge"] = "destination not found"

	rep, err := Prune(t.Context(), c, l, PruneOptions{Commit: true, BackupDir: t.TempDir()})
	if err != nil {
		t.Fatalf("Prune returned an error for a per-group failure: %v", err)
	}
	if len(rep.Groups[0].Errs) == 0 {
		t.Fatal("the failed merge was not reported")
	}
	if slices.Contains(f.writes(), "deleteFiles") {
		t.Error("files were deleted after the merge failed")
	}
	if kinds := mutationKinds(t, l); !slices.Equal(kinds, []string{"tag", "move", "backup", "merge"}) {
		t.Errorf("mutation log = %v, want the merge attempt and no delete", kinds)
	}
	assertVerdict(t, l, sig1, ledger.VerdictQuarantined)
}

func TestPruneLimit(t *testing.T) {
	scenes := []stash.Scene{
		scene("10", "/data/keep/a.mp4", 4<<30),
		scene("11", "/data/_quarantine/a.mp4", 2<<30, withTag(DefaultTag)),
		scene("20", "/data/keep/b.mp4", 4<<30),
		scene("21", "/data/_quarantine/b.mp4", 1<<30, withTag(DefaultTag)),
	}
	_, c := newFakeStash(t, scenes...)
	l := newLedger(t)
	ctx := t.Context()
	seedGroups(t, l, planned{sigA, "10", scenes[:2]}, planned{sigB, "20", scenes[2:]})
	runID, err := l.BeginRun(ctx, "apply", "")
	if err != nil {
		t.Fatalf("BeginRun: %v", err)
	}
	when := time.Now().UTC().Add(-60 * 24 * time.Hour).Format(time.RFC3339)
	if _, err := l.DB().ExecContext(ctx, `UPDATE run SET started_at = ? WHERE id = ?`, when, runID); err != nil {
		t.Fatalf("backdating: %v", err)
	}
	for _, sig := range []string{sigA, sigB} {
		if err := l.SetOutcome(ctx, sig, ledger.VerdictQuarantined, runID); err != nil {
			t.Fatalf("SetOutcome: %v", err)
		}
	}
	logQuarantine(t, l, runID, "10", scenes[:2])
	logQuarantine(t, l, runID, "20", scenes[2:])

	rep, err := Prune(ctx, c, l, PruneOptions{Limit: 1})
	if err != nil {
		t.Fatalf("Prune: %v", err)
	}
	if len(rep.Groups) != 1 {
		t.Errorf("groups = %d, want 1", len(rep.Groups))
	}
}

func TestPruneRejectsMissingDependencies(t *testing.T) {
	if _, err := Prune(context.Background(), nil, nil, PruneOptions{}); err == nil {
		t.Error("Prune with no client or ledger should fail")
	}
}

func TestPruneSummaryAndEmptyReport(t *testing.T) {
	_, c := newFakeStash(t)
	l := newLedger(t)

	rep, err := Prune(t.Context(), c, l, PruneOptions{})
	if err != nil {
		t.Fatalf("Prune: %v", err)
	}
	if !strings.Contains(rep.String(), "would reclaim: 0 groups") {
		t.Errorf("empty report:\n%s", rep.String())
	}
	if !strings.Contains(rep.Summary(), "reclaimed 0") {
		t.Errorf("Summary() = %q", rep.Summary())
	}
}

func TestFormatAge(t *testing.T) {
	for _, tc := range []struct{ in, want string }{
		{"720h", "30d"},
		{"36h", "36h0m0s"},
		{"1h", "1h0m0s"},
	} {
		d, err := time.ParseDuration(tc.in)
		if err != nil {
			t.Fatal(err)
		}
		if got := formatAge(d); got != tc.want {
			t.Errorf("formatAge(%s) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

// newRetiringMover builds a Mover over an in-memory library, mapping the
// Stash-space /data onto /mnt/lib.
func newRetiringMover(t *testing.T, files ...string) (*sidecar.Mover, *vfs.Mem) {
	t.Helper()
	fs := vfs.NewMem(files...)
	mp, err := pathmap.New([]pathmap.Rule{{StashPrefix: "/data", LocalPrefix: "/mnt/lib"}})
	if err != nil {
		t.Fatalf("pathmap.New: %v", err)
	}
	mv, err := sidecar.NewMover(fs, mp, nil)
	if err != nil {
		t.Fatalf("NewMover: %v", err)
	}
	return mv, fs
}

// TestPruneRetiresSidecarsOfTheDeletedVideo is the gap this closes: prune
// deletes a video through Stash, which does not index subtitles, so without
// this the loser's captions were left orphaned in quarantine forever.
func TestPruneRetiresSidecarsOfTheDeletedVideo(t *testing.T) {
	f, c, l := oldQuarantine(t)
	mv, fs := newRetiringMover(t,
		"/mnt/lib/keep/best.mp4",
		"/mnt/lib/keep/best.en.srt", // the keeper already has English
		"/mnt/lib/_quarantine/worse.mp4",
		"/mnt/lib/_quarantine/worse.en.srt",
		"/mnt/lib/_quarantine/worse.es.srt", // the only Spanish copy
	)

	rep, err := Prune(t.Context(), c, l, PruneOptions{Commit: true, BackupDir: t.TempDir(), Sidecars: mv})
	if err != nil {
		t.Fatalf("Prune: %v", err)
	}
	if got := f.writes(); !slices.Equal(got, []string{"backupDatabase", "sceneMerge", "deleteFiles"}) {
		t.Fatalf("writes = %v", got)
	}

	g := rep.Groups[0]
	if len(g.SidecarsRescued) != 1 || len(g.SidecarsDeleted) != 1 {
		t.Fatalf("rescued %d / deleted %d sidecars, want 1 / 1: %+v", len(g.SidecarsRescued), len(g.SidecarsDeleted), g)
	}
	if !fs.Files["/mnt/lib/keep/best.es.srt"] {
		t.Errorf("the only Spanish caption was not rescued. Have:\n%s", fs)
	}
	if fs.Files["/mnt/lib/_quarantine/worse.es.srt"] || fs.Files["/mnt/lib/_quarantine/worse.en.srt"] {
		t.Errorf("quarantine still holds sidecars after prune. Have:\n%s", fs)
	}
	if !fs.Files["/mnt/lib/keep/best.en.srt"] {
		t.Error("the keeper's own caption must never be touched")
	}
	if out := rep.String(); !strings.Contains(out, "the keeper had none") ||
		!strings.Contains(out, "the keeper already has it") {
		t.Errorf("report does not explain both sidecar outcomes:\n%s", out)
	}
}

// A dry run must show the same split it would act on, and move nothing.
func TestPruneDryRunReportsSidecarsWithoutMovingThem(t *testing.T) {
	_, c, l := oldQuarantine(t)
	mv, fs := newRetiringMover(t,
		"/mnt/lib/keep/best.mp4",
		"/mnt/lib/keep/best.en.srt",
		"/mnt/lib/_quarantine/worse.mp4",
		"/mnt/lib/_quarantine/worse.en.srt",
		"/mnt/lib/_quarantine/worse.es.srt",
	)

	rep, err := Prune(t.Context(), c, l, PruneOptions{Sidecars: mv})
	if err != nil {
		t.Fatalf("Prune: %v", err)
	}
	g := rep.Groups[0]
	if len(g.SidecarsRescued) != 1 || len(g.SidecarsDeleted) != 1 {
		t.Fatalf("rescued %d / deleted %d, want 1 / 1", len(g.SidecarsRescued), len(g.SidecarsDeleted))
	}
	if !fs.Files["/mnt/lib/_quarantine/worse.es.srt"] || !fs.Files["/mnt/lib/_quarantine/worse.en.srt"] {
		t.Errorf("a dry run moved or deleted sidecars. Have:\n%s", fs)
	}
	if out := rep.String(); !strings.Contains(out, "would move") || !strings.Contains(out, "would delete") {
		t.Errorf("dry run report should be in the conditional:\n%s", out)
	}
}

// Prune must still work with sidecar access switched off.
func TestPruneWithoutASidecarMoverStillDeletes(t *testing.T) {
	f, c, l := oldQuarantine(t)
	rep, err := Prune(t.Context(), c, l, PruneOptions{Commit: true, BackupDir: t.TempDir()})
	if err != nil {
		t.Fatalf("Prune: %v", err)
	}
	if got := f.writes(); !slices.Equal(got, []string{"backupDatabase", "sceneMerge", "deleteFiles"}) {
		t.Fatalf("writes = %v", got)
	}
	if g := rep.Groups[0]; len(g.SidecarsRescued) != 0 || len(g.SidecarsDeleted) != 0 {
		t.Errorf("a nil Sidecars mover reported moves: %+v", g)
	}
}

// REBUILD.md §4.4: prune "runs on nothing that was not first logged". The tag
// alone used to be the whole check, and whatever file the loser held was
// deleted — here one sitting in the library, at the path it was quarantined
// from, which is where an undo that failed half way used to leave it.
func TestPruneDeletesOnlyTheLoggedFileStillInQuarantine(t *testing.T) {
	inQuarantine := func() stash.Scene {
		return scene("11", "/data/_quarantine/worse.mp4", 2<<30, withTag(DefaultTag))
	}
	for _, tc := range []struct {
		name   string
		loser  func() stash.Scene
		dir    string
		reason string
	}{
		{"moved back to the library", func() stash.Scene {
			sc := inQuarantine()
			sc.Files[0].Path = "/data/tmp/worse.mp4"
			return sc
		}, "", "/data/tmp/worse.mp4 is not inside /data/_quarantine"},
		{"a sibling directory that shares the prefix", func() stash.Scene {
			sc := inQuarantine()
			sc.Files[0].Path = "/data/_quarantine2/worse.mp4"
			return sc
		}, "", "is not inside /data/_quarantine"},
		{"a different file is the primary now", func() stash.Scene {
			sc := inQuarantine()
			sc.Files[0].ID = "f99"
			return sc
		}, "", "file f99 is not one the applying run quarantined"},
		{"another quarantine directory is configured", inQuarantine, "/data/_elsewhere", "is not inside /data/_elsewhere"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, c, l := oldQuarantine(t)
			f.mu.Lock()
			f.scenes["11"] = tc.loser()
			f.mu.Unlock()

			rep, err := Prune(t.Context(), c, l, PruneOptions{Commit: true, BackupDir: t.TempDir(), QuarantineDir: tc.dir})
			if err != nil {
				t.Fatalf("Prune: %v", err)
			}
			if got := f.writes(); !slices.Equal(got, []string{"backupDatabase"}) {
				t.Fatalf("writes = %v, want the backup only — no merge, no delete", got)
			}
			if g := rep.Groups[0]; !g.Skipped || !strings.Contains(g.Reason, tc.reason) {
				t.Errorf("group = %+v, want it skipped: %s", g, tc.reason)
			}
			assertVerdict(t, l, sig1, ledger.VerdictQuarantined)
		})
	}
}

// A group with no applying run has no log to hold its files to.
func TestPruneSkipsAGroupWithNoApplyingRun(t *testing.T) {
	f, c, l := oldQuarantine(t)
	if _, err := l.DB().Exec(`UPDATE mutation_log SET run_id = run_id + 100`); err != nil {
		t.Fatalf("detaching the log: %v", err)
	}

	rep, err := Prune(t.Context(), c, l, PruneOptions{Commit: true, BackupDir: t.TempDir()})
	if err != nil {
		t.Fatalf("Prune: %v", err)
	}
	if got := f.writes(); !slices.Equal(got, []string{"backupDatabase"}) {
		t.Fatalf("writes = %v, want the backup only", got)
	}
	if g := rep.Groups[0]; !g.Skipped || !strings.Contains(g.Reason, "is not one the applying run quarantined") {
		t.Errorf("group = %+v", g)
	}
}

// Stash can list a keeper whose file is gone from disk; its losers are then
// the last copies and are not deleted.
func TestPruneDeletesNothingWhenTheKeeperIsNotOnDisk(t *testing.T) {
	f, c, l := oldQuarantine(t)
	mv, _ := newRetiringMover(t, "/mnt/lib/_quarantine/worse.mp4")

	rep, err := Prune(t.Context(), c, l, PruneOptions{Commit: true, BackupDir: t.TempDir(), Sidecars: mv})
	if err != nil {
		t.Fatalf("Prune: %v", err)
	}
	if g := rep.Groups[0]; g.Done || !strings.Contains(strings.Join(append([]string{g.Reason}, g.Errs...), " "), "keeper's file could not be confirmed") {
		t.Fatalf("group = %+v, want it held for its keeper missing on disk", g)
	}
	if w := f.writes(); slices.Contains(w, "sceneMerge") || slices.Contains(w, "deleteFiles") {
		t.Errorf("writes = %v, want neither a merge nor a delete", w)
	}
}

// A move the client gave up on may still have finished in Stash; apply
// stopped before the subtitles, so the group is held for undo.
func TestPruneHoldsALoserWhoseMoveFailedEvenInsideQuarantine(t *testing.T) {
	f, c, l := oldQuarantine(t)
	if _, err := l.DB().Exec(`UPDATE mutation_log SET ok = 0 WHERE kind = 'move'`); err != nil {
		t.Fatalf("failing the move row: %v", err)
	}

	rep, err := Prune(t.Context(), c, l, PruneOptions{Commit: true, BackupDir: t.TempDir()})
	if err != nil {
		t.Fatalf("Prune: %v", err)
	}
	if g := rep.Groups[0]; !g.Skipped || !strings.Contains(g.Reason, "custodian undo") {
		t.Fatalf("group = %+v, want it held for undo", g)
	}
	if w := f.writes(); slices.Contains(w, "sceneMerge") || slices.Contains(w, "deleteFiles") {
		t.Errorf("writes = %v, want neither a merge nor a delete", w)
	}
}

// A quarantine tag renamed in Stash, its old name kept as an alias, is still
// the tag apply put on the losers.
func TestPruneMatchesARenamedQuarantineTagByID(t *testing.T) {
	f, c, l := oldQuarantine(t)
	f.mu.Lock()
	f.tagExists, f.tagID = true, "tag-1"
	loser := f.scenes["11"]
	loser.Tags = []stash.Tag{{ID: "tag-1", Name: "Renamed quarantine"}}
	f.scenes["11"] = loser
	f.mu.Unlock()

	rep, err := Prune(t.Context(), c, l, PruneOptions{})
	if err != nil {
		t.Fatalf("Prune: %v", err)
	}
	if g := rep.Groups[0]; g.Skipped || len(g.Rescued) != 0 {
		t.Fatalf("group = %+v, want it pruned, not read as rescued", g)
	}
}

// A held group does not use up --limit: the run goes on to one it can act on,
// and says how many it left unread.
func TestPruneLimitCountsOnlyGroupsActedOn(t *testing.T) {
	f, c, l, _ := pruneGroups(t, 3)
	f.mu.Lock()
	held := f.scenes["11"]
	held.Tags = nil // rescued by hand
	f.scenes["11"] = held
	f.mu.Unlock()

	rep, err := Prune(t.Context(), c, l, PruneOptions{Commit: true, BackupDir: t.TempDir(), Limit: 1})
	if err != nil {
		t.Fatalf("Prune: %v", err)
	}
	if len(rep.Groups) != 2 || !rep.Groups[0].Skipped || !rep.Groups[1].Done {
		t.Fatalf("groups = %+v, want the held one skipped and the next one pruned", rep.Groups)
	}
	if rep.BeyondLimit != 1 || !strings.Contains(rep.String(), "--limit reached: 1 more") {
		t.Errorf("BeyondLimit = %d, report:\n%s", rep.BeyondLimit, rep.String())
	}
}

// A group held while planning, before anything is sent, does not use up
// --limit either.
func TestPruneLimitSkipsPastAGroupHeldWhilePlanning(t *testing.T) {
	f, c, l, _ := pruneGroups(t, 2)
	// Group 1's keeper is not on disk; group 2's is.
	mv, _ := newRetiringMover(t, "/mnt/lib/_quarantine/worse1.mp4",
		"/mnt/lib/_quarantine/worse2.mp4", "/mnt/lib/keep2/best.mp4")

	rep, err := Prune(t.Context(), c, l, PruneOptions{Commit: true, BackupDir: t.TempDir(), Sidecars: mv, Limit: 1})
	if err != nil {
		t.Fatalf("Prune: %v", err)
	}
	if len(rep.Groups) != 2 || rep.Groups[0].Done || !rep.Groups[1].Done {
		t.Fatalf("groups = %+v, want the first held and the second pruned", rep.Groups)
	}
	if !slices.Contains(f.writes(), "deleteFiles") {
		t.Errorf("writes = %v, want the second group's delete", f.writes())
	}
}
