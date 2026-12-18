package reclaim

import (
	"context"
	"encoding/json"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Anastylosis/Custodian/internal/ledger"
	stash "github.com/Anastylosis/stash-go"
)

// sig3 is threeScenes' signature: keeper 10, losers 11 and 12.
const sig3 = "scene:10+scene:11+scene:12"

// threeScenes is a group with two losers, so that one of them can be
// quarantined and the other not: the shape a group is left in when apply
// breaks, or is interrupted, part-way through.
func threeScenes() []stash.Scene {
	return []stash.Scene{
		scene("10", "/data/keep/best.mp4", 4<<30),
		scene("11", "/data/tmp/worse.mp4", 2<<30, withTitle("Some Title")),
		scene("12", "/data/other/worst.mp4", 1<<30),
	}
}

func groupOf(t *testing.T, l *ledger.Ledger, signature string) ledger.Group {
	t.Helper()
	g, found, err := l.GroupBySignature(t.Context(), signature)
	if err != nil || !found {
		t.Fatalf("GroupBySignature(%s) = found %v, err %v", signature, found, err)
	}
	return g
}

func pathOf(t *testing.T, f *fakeStash, sceneID string) string {
	t.Helper()
	sc, ok := f.scene(sceneID)
	if !ok || len(sc.Files) == 0 {
		t.Fatalf("scene %s has no file in the fake", sceneID)
	}
	return sc.Files[0].Path
}

// logRows appends mutation rows under one run, all stamped ok — the log an
// earlier apply left behind.
func logRows(t *testing.T, l *ledger.Ledger, runID int64, rows ...ledger.Mutation) {
	t.Helper()
	for _, m := range rows {
		m.RunID = runID
		id, err := l.AppendMutation(t.Context(), m)
		if err != nil {
			t.Fatalf("AppendMutation: %v", err)
		}
		if err := l.MarkMutation(t.Context(), id, true, ""); err != nil {
			t.Fatalf("MarkMutation: %v", err)
		}
	}
}

func applyRun(t *testing.T, l *ledger.Ledger) int64 {
	t.Helper()
	runID, err := l.BeginRun(t.Context(), "apply", "")
	if err != nil {
		t.Fatalf("BeginRun: %v", err)
	}
	return runID
}

// A group whose second loser will not move has had its keeper unioned and its
// first loser tagged and moved. It used to stay `certain` with no applying
// run: undo refused it, `undo --run` did not find it, prune did not look at
// it, and the moved loser sat in quarantine with nothing able to bring it back.
func TestAGroupThatFailsPartWayIsRecordedAndCanBeUndone(t *testing.T) {
	scenes := threeScenes()
	f, c := newFakeStash(t, scenes...)
	l := newLedger(t)
	seedGroups(t, l, planned{sig3, "10", scenes})
	f.failNth["moveFiles"] = 2

	rep, err := Apply(t.Context(), c, l, Options{Commit: true, BackupDir: t.TempDir()})
	if err != nil {
		t.Fatalf("Apply: %v", err)
	}
	gr := rep.Groups[0]
	if gr.Done || len(gr.Errs) == 0 {
		t.Fatalf("group = %+v, want it failed part-way", gr)
	}
	if got := pathOf(t, f, "11"); got != "/data/_quarantine/worse.mp4" {
		t.Fatalf("fixture: loser 11 sits at %s, want it quarantined before the failure", got)
	}

	g := groupOf(t, l, sig3)
	if g.Verdict != ledger.VerdictQuarantined || g.AppliedRun != rep.RunID || g.Keeper != "10" {
		t.Fatalf("group after the failed apply = verdict %q run %d keeper %q, want quarantined under run %d with its keeper",
			g.Verdict, g.AppliedRun, g.Keeper, rep.RunID)
	}
	if !gr.Recorded || !containsSubstring(gr.Notes, "custodian undo") {
		t.Errorf("group report = recorded %v notes %v, want it to say how to reverse what was done", gr.Recorded, gr.Notes)
	}
	if out := rep.String(); !strings.Contains(out, "custodian undo") {
		t.Errorf("report does not tell the operator what to do:\n%s", out)
	}
	if rep.ChangesFile == "" {
		t.Errorf("no changes JSON was written for a run that quarantined a file")
	} else {
		var entries []ChangeEntry
		data, err := os.ReadFile(rep.ChangesFile)
		if err != nil {
			t.Fatalf("reading the changes JSON: %v", err)
		}
		if err := json.Unmarshal(data, &entries); err != nil {
			t.Fatalf("decoding the changes JSON: %v", err)
		}
		if len(entries) != 1 || !entries[0].Incomplete || len(entries[0].Losers) != 2 {
			t.Errorf("changes = %+v, want one incomplete entry naming both losers apply touched", entries)
		}
	}

	// Prune holds it: one loser never reached quarantine.
	backdateRun(t, l, rep.RunID, 60*24*time.Hour)
	prep, err := Prune(t.Context(), c, l, PruneOptions{Commit: true, BackupDir: t.TempDir()})
	if err != nil {
		t.Fatalf("Prune: %v", err)
	}
	if len(prep.Groups) != 1 || !prep.Groups[0].Skipped || !strings.Contains(prep.Groups[0].Reason, "apply did not finish this group") {
		t.Fatalf("prune groups = %+v, want the partly applied group skipped as unfinished, not as rescued", prep.Groups)
	}
	if w := f.writes(); slices.Contains(w, "sceneMerge") || slices.Contains(w, "deleteFiles") {
		t.Fatalf("prune wrote to a partly applied group: %v", w)
	}

	// `undo --run N` finds it, and reverses exactly what the log shows.
	urep, err := Undo(t.Context(), c, l, UndoOptions{RunID: rep.RunID, Commit: true})
	if err != nil {
		t.Fatalf("Undo: %v", err)
	}
	if done, skipped, failed := urep.Counts(); done != 1 || skipped != 0 || failed != 0 {
		t.Fatalf("Undo Counts = %d/%d/%d, want 1/0/0:\n%s", done, skipped, failed, urep.String())
	}
	for id, want := range map[string]string{"11": "/data/tmp/worse.mp4", "12": "/data/other/worst.mp4"} {
		if got := pathOf(t, f, id); got != want {
			t.Errorf("loser %s sits at %s, want %s", id, got, want)
		}
		if sc, _ := f.scene(id); hasTagID(sc.Tags, "tag-1") {
			t.Errorf("loser %s still carries the quarantine tag", id)
		}
	}
	if kept, _ := f.scene("10"); kept.Title != "" {
		t.Errorf("keeper title = %q, want the union reversed", kept.Title)
	}
	assertVerdict(t, l, sig3, ledger.VerdictCertain)

	// And the group can then be applied again, whole.
	f.mu.Lock()
	delete(f.failNth, "moveFiles")
	f.mu.Unlock()
	rep, err = Apply(t.Context(), c, l, Options{Commit: true, BackupDir: t.TempDir()})
	if err != nil {
		t.Fatalf("second Apply: %v", err)
	}
	if !rep.Groups[0].Done {
		t.Fatalf("second apply = %+v, want the group quarantined", rep.Groups[0])
	}
	for _, id := range []string{"11", "12"} {
		if got := pathOf(t, f, id); !strings.HasPrefix(got, "/data/_quarantine/") {
			t.Errorf("loser %s sits at %s after the second apply, want it in quarantine", id, got)
		}
	}
}

// The multifile shape breaks the same way: the primary switched, one file
// moved, the next refused.
func TestAMultifileGroupThatFailsPartWayIsRecordedAndCanBeUndone(t *testing.T) {
	sc := multifileScene("10",
		sameBytes(stash.File{ID: "f10a", Basename: "take1.mp4", Path: "/data/keep/take1.mp4"}),
		sameBytes(stash.File{ID: "f10b", Basename: "take2.mp4", Path: "/data/keep/take2.mp4"}),
		sameBytes(stash.File{ID: "f10c", Basename: "take3.mp4", Path: "/data/keep/take3.mp4"}),
	)
	f, c := newFakeStash(t, sc)
	l := newLedger(t)
	seedMultifileGroup(t, l, sigMF, sc, "f10b")
	f.failNth["moveFiles"] = 2

	rep, err := Apply(t.Context(), c, l, Options{Commit: true, BackupDir: t.TempDir()})
	if err != nil {
		t.Fatalf("Apply: %v", err)
	}
	mr := rep.Multifiles[0]
	if mr.Done || len(mr.Errs) == 0 || !mr.Recorded {
		t.Fatalf("multifile = %+v, want it failed part-way and recorded", mr)
	}
	if g := groupOf(t, l, sigMF); g.Verdict != ledger.VerdictQuarantined || g.AppliedRun != rep.RunID {
		t.Fatalf("group = verdict %q run %d, want quarantined under run %d", g.Verdict, g.AppliedRun, rep.RunID)
	}

	urep, err := Undo(t.Context(), c, l, UndoOptions{Signature: sigMF, Commit: true})
	if err != nil {
		t.Fatalf("Undo: %v", err)
	}
	if done, _, failed := urep.Counts(); done != 1 || failed != 0 {
		t.Fatalf("Undo Counts = %d done %d failed:\n%s", done, failed, urep.String())
	}
	got, _ := f.scene("10")
	for id, want := range map[string]string{
		"f10a": "/data/keep/take1.mp4", "f10b": "/data/keep/take2.mp4", "f10c": "/data/keep/take3.mp4",
	} {
		if file := findFile(got.Files, id); file == nil || file.Path != want {
			t.Errorf("file %s = %+v, want it at %s", id, file, want)
		}
	}
	if got.PrimaryFile().ID != "f10a" {
		t.Errorf("primary = %s, want f10a restored", got.PrimaryFile().ID)
	}
	assertVerdict(t, l, sigMF, ledger.VerdictCertain)
}

// A loser already inside quarantine is what an interrupted apply left behind
// on a ledger that never recorded it. Moving it again logs a row whose origin
// is the quarantine path, which is where undo would then "restore" it to.
func TestApplyNeverMovesAFileAlreadyInsideQuarantine(t *testing.T) {
	scenes := []stash.Scene{
		scene("10", "/data/keep/best.mp4", 4<<30),
		scene("11", "/data/_quarantine/worse.mp4", 2<<30, withTag(DefaultTag)),
	}
	f, c := newFakeStash(t, scenes...)
	l := newLedger(t)
	seedGroups(t, l, planned{sig1, "10", scenes})

	rep, err := Apply(t.Context(), c, l, Options{Commit: true, BackupDir: t.TempDir()})
	if err != nil {
		t.Fatalf("Apply: %v", err)
	}
	gr := rep.Groups[0]
	if !gr.Skipped || !strings.Contains(gr.Reason, "already inside /data/_quarantine") || !strings.Contains(gr.Reason, "custodian undo") {
		t.Fatalf("group = %+v, want it skipped for a loser already in quarantine, naming undo", gr)
	}
	if got := f.writes(); !slices.Equal(got, []string{"backupDatabase"}) {
		t.Errorf("writes = %v, want the backup and nothing else", got)
	}
	if kinds := mutationKinds(t, l); !slices.Equal(kinds, []string{"backup"}) {
		t.Errorf("mutation log = %v, want no row for the refused group", kinds)
	}
	assertVerdict(t, l, sig1, ledger.VerdictCertain)
}

// A keeper parked in quarantine by hand, or as another group's loser, is
// refused before anything is tagged, untagged or moved.
func TestApplyRefusesAKeeperInsideQuarantine(t *testing.T) {
	scenes := []stash.Scene{
		scene("10", "/data/_quarantine/best.mp4", 4<<30, withTag(DefaultTag)),
		scene("11", "/data/keep/worse.mp4", 2<<30),
	}
	f, c := newFakeStash(t, scenes...)
	l := newLedger(t)
	seedGroups(t, l, planned{sig1, "10", scenes})

	rep, err := Apply(t.Context(), c, l, Options{Commit: true, BackupDir: t.TempDir()})
	if err != nil {
		t.Fatalf("Apply: %v", err)
	}
	if gr := rep.Groups[0]; !gr.Skipped || !strings.Contains(gr.Reason, "keeper 10's file /data/_quarantine/best.mp4 is inside") {
		t.Fatalf("group = %+v, want it skipped for its keeper in quarantine", gr)
	}
	if got := f.writes(); !slices.Equal(got, []string{"backupDatabase"}) {
		t.Errorf("writes = %v, want the backup and nothing else", got)
	}
	assertVerdict(t, l, sig1, ledger.VerdictCertain)
}

func TestMultifileApplyNeverMovesAFileAlreadyInsideQuarantine(t *testing.T) {
	sc := multifileScene("10",
		sameBytes(stash.File{ID: "f10a", Basename: "take1.mp4", Path: "/data/keep/take1.mp4"}),
		sameBytes(stash.File{ID: "f10b", Basename: "take2.mp4", Path: "/data/_quarantine/take2.mp4"}),
	)
	f, c := newFakeStash(t, sc)
	l := newLedger(t)
	seedMultifileGroup(t, l, sigMF, sc, "f10a")

	rep, err := Apply(t.Context(), c, l, Options{Commit: true, BackupDir: t.TempDir()})
	if err != nil {
		t.Fatalf("Apply: %v", err)
	}
	mr := rep.Multifiles[0]
	if !mr.Skipped || !strings.Contains(mr.Reason, "already inside /data/_quarantine") {
		t.Fatalf("multifile = %+v, want it skipped for a file already in quarantine", mr)
	}
	if got := f.writes(); !slices.Equal(got, []string{"backupDatabase"}) {
		t.Errorf("writes = %v, want the backup and nothing else", got)
	}
}

// doubleApplied is the state an older custodian reached: run one tagged and
// moved the loser and then broke, run two took the group again from inside
// quarantine and finished. The group's applying run is the second, whose move
// row starts at the quarantine path.
func doubleApplied(t *testing.T, firstRunLogged bool) (*fakeStash, *stash.Client, *ledger.Ledger) {
	t.Helper()
	scenes := []stash.Scene{
		scene("10", "/data/keep/best.mp4", 4<<30),
		scene("11", "/data/_quarantine/worse_11.mp4", 2<<30, withTag(DefaultTag)),
	}
	f, c := newFakeStash(t, scenes...)
	f.tagExists = true
	l := newLedger(t)
	seedGroups(t, l, planned{sig1, "10", scenes})

	if firstRunLogged {
		logRows(t, l, applyRun(t, l),
			ledger.Mutation{Kind: "tag", Target: "scene 11", To: DefaultTag},
			ledger.Mutation{Kind: "move", Target: "file f11", From: "/data/tmp/worse.mp4", To: "/data/_quarantine/worse.mp4"})
	}
	second := applyRun(t, l)
	logRows(t, l, second,
		ledger.Mutation{Kind: "tag", Target: "scene 11", To: DefaultTag},
		ledger.Mutation{Kind: "move", Target: "file f11", From: "/data/_quarantine/worse.mp4", To: "/data/_quarantine/worse_11.mp4"})
	if err := l.SetOutcome(t.Context(), sig1, ledger.VerdictQuarantined, second); err != nil {
		t.Fatalf("SetOutcome: %v", err)
	}
	return f, c, l
}

func TestUndoRestoresAFileToTheEarliestOriginTheLogHolds(t *testing.T) {
	f, c, l := doubleApplied(t, true)

	rep, err := Undo(t.Context(), c, l, UndoOptions{Signature: sig1, Commit: true})
	if err != nil {
		t.Fatalf("Undo: %v", err)
	}
	if done, _, failed := rep.Counts(); done != 1 || failed != 0 {
		t.Fatalf("Undo Counts = %d done %d failed:\n%s", done, failed, rep.String())
	}
	if got := pathOf(t, f, "11"); got != "/data/tmp/worse.mp4" {
		t.Errorf("loser sits at %s, want /data/tmp/worse.mp4 — the first logged origin, not the quarantine path", got)
	}
	assertVerdict(t, l, sig1, ledger.VerdictCertain)
}

// With only the second run's row to go by there is no origin outside
// quarantine: the restore is refused, before the tag comes off, and the group
// stays quarantined rather than being reported as undone.
func TestUndoRefusesARestoreTargetInsideQuarantine(t *testing.T) {
	f, c, l := doubleApplied(t, false)

	rep, err := Undo(t.Context(), c, l, UndoOptions{Signature: sig1, Commit: true})
	if err != nil {
		t.Fatalf("Undo: %v", err)
	}
	if _, _, failed := rep.Counts(); failed != 1 {
		t.Fatalf("Undo = %s\nwant the group failed", rep.String())
	}
	if !containsSubstring(rep.Groups[0].Errs, "inside /data/_quarantine") {
		t.Errorf("Errs = %v, want the refusal to name the quarantine directory", rep.Groups[0].Errs)
	}
	if got := f.writes(); len(got) != 0 {
		t.Errorf("writes = %v, want nothing sent for a refused restore", got)
	}
	if got := pathOf(t, f, "11"); got != "/data/_quarantine/worse_11.mp4" {
		t.Errorf("loser sits at %s, want it left where it was", got)
	}
	assertVerdict(t, l, sig1, ledger.VerdictQuarantined)
}

// A ledger written before apply recorded partial groups can hold the stranded
// state itself: the group still `certain`, no applying run, a loser tagged and
// moved. Apply now refuses it; undo, asked for it by signature, reverses what
// the log shows and leaves the verdict alone.
func TestUndoReversesAnApplyTheGroupNeverRecorded(t *testing.T) {
	scenes := []stash.Scene{
		scene("10", "/data/keep/best.mp4", 4<<30),
		scene("11", "/data/_quarantine/worse.mp4", 2<<30, withTag(DefaultTag)),
	}
	f, c := newFakeStash(t, scenes...)
	f.tagExists = true
	l := newLedger(t)
	seedGroups(t, l, planned{sig1, "10", scenes})
	logRows(t, l, applyRun(t, l),
		ledger.Mutation{Kind: "tag", Target: "scene 11", To: DefaultTag},
		ledger.Mutation{Kind: "move", Target: "file f11", From: "/data/tmp/worse.mp4", To: "/data/_quarantine/worse.mp4"})

	rep, err := Undo(t.Context(), c, l, UndoOptions{Signature: sig1, Commit: true})
	if err != nil {
		t.Fatalf("Undo: %v", err)
	}
	if done, _, failed := rep.Counts(); done != 1 || failed != 0 {
		t.Fatalf("Undo = %s\nwant the stranded group reversed", rep.String())
	}
	if got := pathOf(t, f, "11"); got != "/data/tmp/worse.mp4" {
		t.Errorf("loser sits at %s, want it home", got)
	}
	if sc, _ := f.scene("11"); hasTagID(sc.Tags, "tag-1") {
		t.Errorf("loser still carries the quarantine tag")
	}
	assertVerdict(t, l, sig1, ledger.VerdictCertain)
}

// A `certain` group the log says nothing about was never applied, and is
// still refused.
func TestUndoRefusesAGroupThatWasNeverApplied(t *testing.T) {
	f, c, l := twoSceneGroup(t)

	rep, err := Undo(t.Context(), c, l, UndoOptions{Signature: sig1, Commit: true})
	if err != nil {
		t.Fatalf("Undo: %v", err)
	}
	if len(rep.Groups) != 1 || !rep.Groups[0].Skipped || !strings.Contains(rep.Groups[0].Reason, "not quarantined") {
		t.Fatalf("groups = %+v, want the group skipped as not quarantined", rep.Groups)
	}
	if got := f.writes(); len(got) != 0 {
		t.Errorf("writes = %v, want none", got)
	}
}

// Ctrl-C while a move is in flight: the move finishes and is logged as done,
// nothing is sent after it, the group is on record for undo, the next group is
// not started, and the run says it was interrupted.
func TestApplyStopsBetweenMutationsWhenInterrupted(t *testing.T) {
	scenes := append(threeScenes(),
		scene("20", "/data/b/keep2.mp4", 4<<30),
		scene("21", "/data/b/other.mp4", 1<<30))
	f, c := newFakeStash(t, scenes...)
	l := newLedger(t)
	seedGroups(t, l, planned{sig3, "10", scenes[:3]}, planned{sigB, "20", scenes[3:]})

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	f.onCall = func(op string, n int) {
		if op == "moveFiles" && n == 1 {
			cancel()
		}
	}

	rep, err := Apply(ctx, c, l, Options{Commit: true, BackupDir: t.TempDir()})
	if err == nil || !strings.Contains(err.Error(), "interrupted") {
		t.Fatalf("Apply err = %v, want it to say the run was interrupted", err)
	}
	want := []string{"backupDatabase", "sceneUpdate", "tagCreate", "bulkSceneUpdate", "moveFiles"}
	if got := f.writes(); !slices.Equal(got, want) {
		t.Errorf("writes = %v, want %v — the move in flight and nothing after it", got, want)
	}
	if got := pathOf(t, f, "11"); got != "/data/_quarantine/worse.mp4" {
		t.Errorf("loser 11 sits at %s, want the move in flight finished", got)
	}
	assertAllOK(t, l)

	if len(rep.Groups) != 1 || rep.Groups[0].Done || !containsSubstring(rep.Groups[0].Errs, "interrupted") {
		t.Fatalf("groups = %+v, want the one group, stopped by the interrupt", rep.Groups)
	}
	if g := groupOf(t, l, sig3); g.Verdict != ledger.VerdictQuarantined || g.AppliedRun != rep.RunID {
		t.Errorf("interrupted group = verdict %q run %d, want quarantined under run %d", g.Verdict, g.AppliedRun, rep.RunID)
	}
	assertVerdict(t, l, sigB, ledger.VerdictCertain)

	run, err := l.LastRunOfKind(t.Context(), "apply")
	if err != nil || run == nil || run.FinishedAt == "" {
		t.Errorf("apply run = %+v, err %v — want it finished and summarised despite the interrupt", run, err)
	}
	if rep.ChangesFile == "" {
		t.Errorf("no changes JSON was written for the interrupted run")
	}

	// Loser 12 was never tagged. To prune that is an apply that did not finish,
	// not a loser somebody rescued.
	backdateRun(t, l, rep.RunID, 60*24*time.Hour)
	prep, err := Prune(t.Context(), c, l, PruneOptions{Commit: true, BackupDir: t.TempDir()})
	if err != nil {
		t.Fatalf("Prune: %v", err)
	}
	if len(prep.Groups) != 1 || !prep.Groups[0].Skipped || !strings.Contains(prep.Groups[0].Reason, "apply did not finish this group") {
		t.Errorf("prune groups = %+v, want the interrupted group skipped as unfinished", prep.Groups)
	}
	if w := f.writes(); slices.Contains(w, "sceneMerge") || slices.Contains(w, "deleteFiles") {
		t.Errorf("prune wrote to an interrupted group: %v", w)
	}
}

// An interrupt that arrives before a group's first write leaves the group
// exactly as it was, and not on record.
func TestApplyInterruptedBeforeAGroupsFirstWriteLeavesItAlone(t *testing.T) {
	f, c, l := twoSceneGroup(t)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	f.onCall = func(op string, _ int) {
		if op == "findTags" { // the last read before the union
			cancel()
		}
	}

	rep, err := Apply(ctx, c, l, Options{Commit: true, BackupDir: t.TempDir()})
	if err == nil || !strings.Contains(err.Error(), "interrupted") {
		t.Fatalf("Apply err = %v, want interrupted", err)
	}
	for _, g := range rep.Groups {
		if g.Done || g.Recorded {
			t.Errorf("group = %+v, want it neither done nor on record", g)
		}
	}
	if got := f.writes(); !slices.Equal(got, []string{"backupDatabase"}) {
		t.Errorf("writes = %v, want nothing but the backup", got)
	}
	assertVerdict(t, l, sig1, ledger.VerdictCertain)
}

// Prune's merge and delete are one step as far as an interrupt goes: a merge
// with no delete after it is the state prune has the hardest time with.
func TestPruneFinishesTheGroupInFlightWhenInterrupted(t *testing.T) {
	f, c, l, _ := pruneGroups(t, 2)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	f.onCall = func(op string, n int) {
		if op == "sceneMerge" && n == 1 {
			cancel()
		}
	}

	rep, err := Prune(ctx, c, l, PruneOptions{Commit: true, BackupDir: t.TempDir()})
	if err == nil || !strings.Contains(err.Error(), "interrupted") {
		t.Fatalf("Prune err = %v, want interrupted", err)
	}
	if got := f.writes(); countOf(got, "sceneMerge") != 1 || countOf(got, "deleteFiles") != 1 {
		t.Errorf("writes = %v, want one merge and the delete that belongs to it", got)
	}
	if len(rep.Groups) != 1 || !rep.Groups[0].Done {
		t.Fatalf("groups = %+v, want the group in flight finished and no other started", rep.Groups)
	}
	assertVerdict(t, l, sigN(1), ledger.VerdictReclaimed)
	assertVerdict(t, l, sigN(2), ledger.VerdictQuarantined)
	assertAllOK(t, l)
}

func TestUndoStopsBetweenMutationsWhenInterrupted(t *testing.T) {
	f, c, l, _ := appliedGroup(t)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	f.onCall = func(op string, n int) {
		if op == "moveFiles" && n == 2 { // the first was apply's
			cancel()
		}
	}

	rep, err := Undo(ctx, c, l, UndoOptions{Signature: sig1, Commit: true})
	if err == nil || !strings.Contains(err.Error(), "interrupted") {
		t.Fatalf("Undo err = %v, want interrupted", err)
	}
	if got := pathOf(t, f, "11"); got != "/data/tmp/worse.mp4" {
		t.Errorf("loser sits at %s, want the move in flight finished", got)
	}
	if len(rep.Groups) != 1 || rep.Groups[0].Done {
		t.Fatalf("groups = %+v, want the group left unfinished", rep.Groups)
	}
	// The keeper's fields were not restored, so the group is still on record
	// and the same undo finishes the job.
	assertVerdict(t, l, sig1, ledger.VerdictQuarantined)
	assertAllOK(t, l)

	rep, err = Undo(t.Context(), c, l, UndoOptions{Signature: sig1, Commit: true})
	if err != nil {
		t.Fatalf("second Undo: %v", err)
	}
	if done, _, failed := rep.Counts(); done != 1 || failed != 0 {
		t.Fatalf("second Undo = %s", rep.String())
	}
	if kept, _ := f.scene("10"); kept.Title != "" {
		t.Errorf("keeper title = %q, want it restored by the second undo", kept.Title)
	}
	assertVerdict(t, l, sig1, ledger.VerdictCertain)
}

// A loser whose logged move failed, and whose file has since been renamed
// somewhere else in the library, was never in quarantine: undo takes the tag
// off and moves nothing.
func TestUndoLeavesAFileTheFailedMoveNeverTook(t *testing.T) {
	scenes := []stash.Scene{
		scene("10", "/data/keep/best.mp4", 4<<30),
		scene("11", "/data/filed/worse.mp4", 2<<30, withTag(DefaultTag)),
	}
	f, c := newFakeStash(t, scenes...)
	f.tagExists = true
	l := newLedger(t)
	seedGroups(t, l, planned{sig1, "10", scenes})
	run := applyRun(t, l)
	logRows(t, l, run, ledger.Mutation{Kind: "tag", Target: "scene 11", To: DefaultTag})
	id, err := l.AppendMutation(t.Context(), ledger.Mutation{
		RunID: run, Kind: "move", Target: "file f11", From: "/data/tmp/worse.mp4", To: "/data/_quarantine/worse.mp4"})
	if err != nil {
		t.Fatalf("AppendMutation: %v", err)
	}
	if err := l.MarkMutation(t.Context(), id, false, "destination is not inside a library path"); err != nil {
		t.Fatalf("MarkMutation: %v", err)
	}
	if err := l.SetOutcome(t.Context(), sig1, ledger.VerdictQuarantined, run); err != nil {
		t.Fatalf("SetOutcome: %v", err)
	}

	rep, err := Undo(t.Context(), c, l, UndoOptions{Signature: sig1, Commit: true})
	if err != nil {
		t.Fatalf("Undo: %v", err)
	}
	if done, _, failed := rep.Counts(); done != 1 || failed != 0 {
		t.Fatalf("Undo = %s", rep.String())
	}
	if got := f.writes(); !slices.Equal(got, []string{"bulkSceneUpdate"}) {
		t.Errorf("writes = %v, want the untag and no move", got)
	}
	if got := pathOf(t, f, "11"); got != "/data/filed/worse.mp4" {
		t.Errorf("loser sits at %s, want it left where it was filed", got)
	}
	if !containsSubstring(rep.Groups[0].Losers[0].Notes, "not moved") {
		t.Errorf("notes = %v, want the report to say the file was not moved", rep.Groups[0].Losers[0].Notes)
	}
	assertVerdict(t, l, sig1, ledger.VerdictCertain)
}

// strandedMultifile is TestUndoReversesAnApplyTheGroupNeverRecorded's state in
// the multifile shape: still `certain`, no applying run, the rows given logged.
func strandedMultifile(t *testing.T, sc stash.Scene, rows ...ledger.Mutation) (*fakeStash, *stash.Client, *ledger.Ledger) {
	t.Helper()
	f, c := newFakeStash(t, sc)
	l := newLedger(t)
	seedMultifileGroup(t, l, sigMF, sc, "f10b")
	if len(rows) > 0 {
		logRows(t, l, applyRun(t, l), rows...)
	}
	return f, c, l
}

func TestMultifileUndoReversesAnApplyTheGroupNeverRecorded(t *testing.T) {
	sc := multifileScene("10",
		sameBytes(stash.File{ID: "f10b", Basename: "take2.mp4", Path: "/data/keep/take2.mp4"}),
		sameBytes(stash.File{ID: "f10a", Basename: "take1.mp4", Path: "/data/_quarantine/take1.mp4"}),
	)
	f, c, l := strandedMultifile(t, sc,
		ledger.Mutation{Kind: "primary", Target: "scene 10", From: "f10a", To: "f10b"},
		ledger.Mutation{Kind: "move", Target: "file f10a", From: "/data/keep/take1.mp4", To: "/data/_quarantine/take1.mp4"})

	rep, err := Undo(t.Context(), c, l, UndoOptions{Signature: sigMF, Commit: true})
	if err != nil {
		t.Fatalf("Undo: %v", err)
	}
	if done, _, failed := rep.Counts(); done != 1 || failed != 0 {
		t.Fatalf("Undo = %s", rep.String())
	}
	got, _ := f.scene("10")
	if file := findFile(got.Files, "f10a"); file == nil || file.Path != "/data/keep/take1.mp4" {
		t.Errorf("file f10a = %+v, want it home", file)
	}
	if got.PrimaryFile().ID != "f10a" {
		t.Errorf("primary = %s, want f10a restored", got.PrimaryFile().ID)
	}
	if !containsSubstring(rep.Multifiles[0].Notes, "never put on record") {
		t.Errorf("notes = %v, want the report to say the group was never on record", rep.Multifiles[0].Notes)
	}
	assertVerdict(t, l, sigMF, ledger.VerdictCertain)
}

func TestMultifileUndoRefusesAGroupThatWasNeverApplied(t *testing.T) {
	f, c, l := strandedMultifile(t, twoFileScene())

	rep, err := Undo(t.Context(), c, l, UndoOptions{Signature: sigMF, Commit: true})
	if err != nil {
		t.Fatalf("Undo: %v", err)
	}
	if len(rep.Multifiles) != 1 || !rep.Multifiles[0].Skipped || !strings.Contains(rep.Multifiles[0].Reason, "not quarantined") {
		t.Fatalf("multifiles = %+v, want the group skipped as not quarantined", rep.Multifiles)
	}
	if got := f.writes(); len(got) != 0 {
		t.Errorf("writes = %v, want none", got)
	}
}

func TestMultifileUndoRefusesARestoreTargetInsideQuarantine(t *testing.T) {
	sc := multifileScene("10",
		sameBytes(stash.File{ID: "f10b", Basename: "take2.mp4", Path: "/data/keep/take2.mp4"}),
		sameBytes(stash.File{ID: "f10a", Basename: "take1_f10a.mp4", Path: "/data/_quarantine/take1_f10a.mp4"}),
	)
	f, c, l := strandedMultifile(t, sc, ledger.Mutation{
		Kind: "move", Target: "file f10a", From: "/data/_quarantine/take1.mp4", To: "/data/_quarantine/take1_f10a.mp4"})

	rep, err := Undo(t.Context(), c, l, UndoOptions{Signature: sigMF, Commit: true})
	if err != nil {
		t.Fatalf("Undo: %v", err)
	}
	if _, _, failed := rep.Counts(); failed != 1 || !containsSubstring(rep.Multifiles[0].Errs, "inside /data/_quarantine") {
		t.Fatalf("Undo = %s\nwant the restore refused", rep.String())
	}
	if got := f.writes(); len(got) != 0 {
		t.Errorf("writes = %v, want none", got)
	}
}

// Broken off right after the primary was switched, a multifile group has no
// move to show and still has the primary to put back.
func TestMultifileUndoRestoresThePrimaryWhenNoFileEverMoved(t *testing.T) {
	sc := twoFileScene()
	f, c := newFakeStash(t, sc)
	l := newLedger(t)
	seedMultifileGroup(t, l, sigMF, sc, "f10b")
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	f.onCall = func(op string, _ int) {
		if op == "sceneUpdate" { // SetPrimaryFile
			cancel()
		}
	}
	rep, err := Apply(ctx, c, l, Options{Commit: true, BackupDir: t.TempDir()})
	if err == nil || !strings.Contains(err.Error(), "interrupted") {
		t.Fatalf("Apply err = %v, want interrupted", err)
	}
	if mr := rep.Multifiles[0]; !mr.Recorded || !mr.PrimarySet || mr.Done {
		t.Fatalf("multifile = %+v, want the primary set and nothing more", mr)
	}
	if got, _ := f.scene("10"); got.PrimaryFile().ID != "f10b" {
		t.Fatalf("fixture: primary = %s, want f10b after the interrupted apply", got.PrimaryFile().ID)
	}

	urep, err := Undo(t.Context(), c, l, UndoOptions{Signature: sigMF, Commit: true})
	if err != nil {
		t.Fatalf("Undo: %v", err)
	}
	if done, _, failed := urep.Counts(); done != 1 || failed != 0 {
		t.Fatalf("Undo = %s", urep.String())
	}
	if got, _ := f.scene("10"); got.PrimaryFile().ID != "f10a" {
		t.Errorf("primary = %s, want f10a restored", got.PrimaryFile().ID)
	}
	assertVerdict(t, l, sigMF, ledger.VerdictCertain)
}

func TestApplyLimitCountsOnlyGroupsActedOn(t *testing.T) {
	held := []stash.Scene{
		scene("10", "/data/_quarantine/best.mp4", 4<<30),
		scene("11", "/data/keep/worse.mp4", 2<<30),
	}
	next := []stash.Scene{
		scene("20", "/data/keep/best2.mp4", 4<<30),
		scene("21", "/data/tmp/worse2.mp4", 2<<30),
	}
	f, c := newFakeStash(t, append(held, next...)...)
	l := newLedger(t)
	seedGroups(t, l, planned{sig1, "10", held}, planned{sigB, "20", next})

	rep, err := Apply(t.Context(), c, l, Options{Commit: true, BackupDir: t.TempDir(), Limit: 1})
	if err != nil {
		t.Fatalf("Apply: %v", err)
	}
	if len(rep.Groups) != 2 || !rep.Groups[0].Skipped || rep.Groups[1].Skipped {
		t.Fatalf("groups = %+v, want the held one skipped and the next one applied", rep.Groups)
	}
	if !slices.Contains(f.writes(), "moveFiles") {
		t.Errorf("writes = %v, want the second group's move", f.writes())
	}
}

// A plan made while a copy sat in quarantine left it out of the keeper choice;
// once it is back in the library that plan is refused, not applied.
func TestApplyRefusesAPlanThatLeftOutACopyNowBackInTheLibrary(t *testing.T) {
	scenes := []stash.Scene{
		scene("10", "/data/keep/best.mp4", 2<<30),
		scene("11", "/data/keep/worse.mp4", 4<<30),
	}
	f, c := newFakeStash(t, scenes...)
	l := newLedger(t)
	seedGroups(t, l, planned{sig1, "10", scenes})
	if err := l.SetChoice(t.Context(), sig1, "10", []string{"11"}, []ledger.Step{{Rule: "location", Outcome: "excluded: 11", Detail: "file inside /data/_quarantine"}}); err != nil {
		t.Fatal(err)
	}
	rep, err := Apply(t.Context(), c, l, Options{Commit: true, BackupDir: t.TempDir()})
	if err != nil {
		t.Fatalf("Apply: %v", err)
	}
	if g := rep.Groups[0]; !g.Skipped || !strings.Contains(g.Reason, "run `custodian plan` again") {
		t.Fatalf("group = %+v, want it refused for re-planning", g)
	}
	if slices.Contains(f.writes(), "moveFiles") {
		t.Errorf("writes = %v, want no move", f.writes())
	}
}

// A keeper found shorter after the plan was made is refused at apply and at
// prune: the plan would keep a cut.
func TestApplyAndPruneRefuseAKeeperMarkedACut(t *testing.T) {
	scenes := []stash.Scene{scene("10", "/data/keep/best.mp4", 4<<30), scene("11", "/data/tmp/worse.mp4", 2<<30)}
	f, c := newFakeStash(t, scenes...)
	l := newLedger(t)
	seedGroups(t, l, planned{sig1, "10", scenes})
	if err := l.MarkCut(t.Context(), "10", ledger.CutMark{Detail: "found shorter"}, 0); err != nil {
		t.Fatal(err)
	}
	rep, err := Apply(t.Context(), c, l, Options{Commit: true, BackupDir: t.TempDir()})
	if err != nil {
		t.Fatalf("Apply: %v", err)
	}
	if g := rep.Groups[0]; !g.Skipped || !strings.Contains(g.Reason, "shorter than its canonical") {
		t.Fatalf("apply group = %+v, want it refused", g)
	}
	if slices.Contains(f.writes(), "moveFiles") {
		t.Errorf("writes = %v", f.writes())
	}

	pf, pc, pl := oldQuarantine(t)
	if err := pl.MarkCut(t.Context(), "10", ledger.CutMark{Detail: "found shorter"}, 0); err != nil {
		t.Fatal(err)
	}
	prep, err := Prune(t.Context(), pc, pl, PruneOptions{Commit: true, BackupDir: t.TempDir()})
	if err != nil {
		t.Fatalf("Prune: %v", err)
	}
	if !prep.Groups[0].Skipped || slices.Contains(pf.writes(), "deleteFiles") {
		t.Errorf("prune group = %+v, writes %v; want it held", prep.Groups[0], pf.writes())
	}
}
