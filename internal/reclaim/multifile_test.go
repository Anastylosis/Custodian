package reclaim

import (
	"encoding/json"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Anastylosis/Custodian/internal/ledger"
	stash "github.com/Anastylosis/stash-go"
)

// multifileScene builds a scene holding several files — the shape
// evidence.MultifileGenerator groups (REBUILD.md §1.5): Stash attaches a
// re-detected file to an existing scene by oshash/md5, so within one scene
// the files are already byte-equivalent. The first file given is the
// scene's primary, matching how stash.Scene.PrimaryFile() reads Files[0].
func multifileScene(id string, files ...stash.File) stash.Scene {
	return stash.Scene{ID: id, Files: files}
}

// findFile returns the file with the given id, for asserting a scene's
// post-move state against the fake.
func findFile(files []stash.File, id string) *stash.File {
	for i := range files {
		if files[i].ID == id {
			return &files[i]
		}
	}
	return nil
}

// seedMultifileGroup writes one multi-file scene and its `certain`
// candidate_group carrying a file_choice step — what `scan` (evidence.Run
// with MultifileGenerator) leaves behind, without `plan` ever touching it:
// a multifile group has one scene, so plan has nothing to choose between.
func seedMultifileGroup(t *testing.T, l *ledger.Ledger, signature string, sc stash.Scene, chosenFileID string) {
	t.Helper()
	ctx := t.Context()
	runID, err := l.BeginRun(ctx, "full", "")
	if err != nil {
		t.Fatalf("BeginRun: %v", err)
	}
	if err := l.UpsertScenes(ctx, runID, []stash.Scene{sc}); err != nil {
		t.Fatalf("UpsertScenes: %v", err)
	}
	if err := l.ReplaceGroups(ctx, runID, []ledger.Group{{
		Signature: signature, SceneIDs: []string{sc.ID}, Verdict: ledger.VerdictCertain,
		Reason:   "byte-equivalent files attached to one scene",
		Evidence: []ledger.Evidence{{Generator: "multifile", Kind: "multifile", Detail: sc.ID}},
		Steps:    []ledger.Step{{Rule: "file_choice", Outcome: "filed", Detail: chosenFileID}},
	}}); err != nil {
		t.Fatalf("ReplaceGroups: %v", err)
	}
	if err := l.FinishRun(ctx, runID, ledger.RunSummary{}); err != nil {
		t.Fatalf("FinishRun: %v", err)
	}
}

// multifileApplied applies (commit) a multi-file scene's group and returns
// the fake, client, ledger and Apply's report, with the group quarantined
// for real — no `plan` step, since a multifile group has nothing for it to
// choose between scenes.
func multifileApplied(t *testing.T, sc stash.Scene, chosen string) (*fakeStash, *stash.Client, *ledger.Ledger, Report) {
	t.Helper()
	f, c := newFakeStash(t, sc)
	l := newLedger(t)
	seedMultifileGroup(t, l, sigMF, sc, chosen)

	rep, err := Apply(t.Context(), c, l, Options{Commit: true, BackupDir: t.TempDir()})
	if err != nil {
		t.Fatalf("Apply: %v", err)
	}
	if len(rep.Multifiles) != 1 || !rep.Multifiles[0].Done {
		t.Fatalf("Apply Multifiles = %+v, want one done", rep.Multifiles)
	}
	return f, c, l, rep
}

func twoFileScene() stash.Scene {
	return multifileScene("10",
		sameBytes(stash.File{ID: "f10a", Basename: "take1.mp4", Path: "/data/keep/take1.mp4"}),
		sameBytes(stash.File{ID: "f10b", Basename: "take2.mp4", Path: "/data/keep/take2.mp4"}),
	)
}

func TestMultifileApplyDryRunSendsNoMutations(t *testing.T) {
	sc := twoFileScene()
	f, c := newFakeStash(t, sc)
	l := newLedger(t)
	seedMultifileGroup(t, l, sigMF, sc, "f10b")

	rep, err := Apply(t.Context(), c, l, Options{})
	if err != nil {
		t.Fatalf("Apply: %v", err)
	}
	if got := f.writes(); len(got) != 0 {
		t.Errorf("a dry run sent mutations: %v", got)
	}
	if kinds := mutationKinds(t, l); len(kinds) != 0 {
		t.Errorf("a dry run wrote to the mutation log: %v", kinds)
	}
	if len(rep.Multifiles) != 1 || !rep.Multifiles[0].Done {
		t.Fatalf("Multifiles = %+v, want one done", rep.Multifiles)
	}

	mr := rep.Multifiles[0]
	if mr.Kept != "f10b" || !mr.PrimarySet {
		t.Errorf("MultifileReport = %+v, want f10b kept and PrimarySet", mr)
	}
	if len(mr.Moved) != 1 || mr.Moved[0].FileID != "f10a" || mr.Moved[0].To != "/data/_quarantine/take1.mp4" {
		t.Errorf("Moved = %+v", mr.Moved)
	}
	assertVerdict(t, l, sigMF, ledger.VerdictCertain)

	out := rep.String()
	for _, want := range []string{
		"multifile:", "group dddddddddddd… scene 10", "keep:    f10b",
		"would set file f10b", "take1.mp4", "would clean up: 1 scenes",
		"Re-run with --commit",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("report is missing %q:\n%s", want, out)
		}
	}
}

func TestMultifileApplyCommitSetsPrimaryAndMovesTheOthers(t *testing.T) {
	sc := twoFileScene()
	f, c := newFakeStash(t, sc)
	l := newLedger(t)
	seedMultifileGroup(t, l, sigMF, sc, "f10b")

	rep, err := Apply(t.Context(), c, l, Options{Commit: true, BackupDir: t.TempDir()})
	if err != nil {
		t.Fatalf("Apply: %v", err)
	}

	want := []string{"backupDatabase", "sceneUpdate", "moveFiles"}
	if got := f.writes(); !slices.Equal(got, want) {
		t.Fatalf("writes = %v, want %v (no tagCreate/bulkSceneUpdate — multifile never tags)", got, want)
	}

	update, _ := f.input(t, "sceneUpdate", 0)["input"].(map[string]any)
	if update["id"] != "10" || update["primary_file_id"] != "f10b" {
		t.Errorf("sceneUpdate input = %v, want primary_file_id f10b on scene 10", update)
	}
	move, _ := f.input(t, "moveFiles", 0)["input"].(map[string]any)
	if ids, _ := move["ids"].([]any); len(ids) != 1 || ids[0] != "f10a" {
		t.Errorf("moveFiles ids = %v, want the loser file f10a", move["ids"])
	}

	scene, _ := f.scene("10")
	if scene.PrimaryFile().ID != "f10b" {
		t.Errorf("primary after apply = %s, want f10b", scene.PrimaryFile().ID)
	}
	moved := findFile(scene.Files, "f10a")
	if moved == nil || moved.Path != "/data/_quarantine/take1.mp4" {
		t.Fatalf("f10a after apply = %+v, want it quarantined", moved)
	}

	if kinds := mutationKinds(t, l); !slices.Equal(kinds, []string{"backup", "primary", "move"}) {
		t.Errorf("mutation log = %v", kinds)
	}
	assertVerdict(t, l, sigMF, ledger.VerdictQuarantined)
	assertAllOK(t, l)

	if rep.ChangesFile == "" {
		t.Fatal("ChangesFile is empty")
	}
}

func TestMultifileApplyChosenAlreadyPrimarySkipsSetPrimaryFile(t *testing.T) {
	sc := twoFileScene()
	f, c := newFakeStash(t, sc)
	l := newLedger(t)
	seedMultifileGroup(t, l, sigMF, sc, "f10a") // f10a is already Files[0] — the primary

	rep, err := Apply(t.Context(), c, l, Options{Commit: true, BackupDir: t.TempDir()})
	if err != nil {
		t.Fatalf("Apply: %v", err)
	}
	if slices.Contains(f.writes(), "sceneUpdate") {
		t.Errorf("SetPrimaryFile was sent when the chosen file was already primary: %v", f.writes())
	}
	if rep.Multifiles[0].PrimarySet {
		t.Error("PrimarySet = true, want false — nothing needed setting")
	}
	if slices.Contains(mutationKinds(t, l), "primary") {
		t.Errorf("mutation log = %v, want no primary row", mutationKinds(t, l))
	}
}

func TestMultifileApplyBasenameCollisionGetsFileIDSuffix(t *testing.T) {
	sc := multifileScene("10",
		sameBytes(stash.File{ID: "f10a", Basename: "clip.mp4", Path: "/data/keep/clip.mp4"}),
		sameBytes(stash.File{ID: "f10b", Basename: "clip.mp4", Path: "/data/staging/clip.mp4"}),
		sameBytes(stash.File{ID: "f10c", Basename: "clip.mp4", Path: "/data/other/clip.mp4"}),
	)
	_, c := newFakeStash(t, sc)
	l := newLedger(t)
	seedMultifileGroup(t, l, sigMF, sc, "f10a")

	rep, err := Apply(t.Context(), c, l, Options{Commit: true, BackupDir: t.TempDir()})
	if err != nil {
		t.Fatalf("Apply: %v", err)
	}
	var tos []string
	for _, m := range rep.Multifiles[0].Moved {
		tos = append(tos, m.To)
	}
	want := []string{"/data/_quarantine/clip.mp4", "/data/_quarantine/clip_f10c.mp4"}
	if !slices.Equal(tos, want) {
		t.Errorf("quarantine paths = %v, want %v", tos, want)
	}
}

func TestMultifileApplyMissingFileChoiceStepIsSkipped(t *testing.T) {
	sc := twoFileScene()
	_, c := newFakeStash(t, sc)
	l := newLedger(t)
	ctx := t.Context()
	runID, err := l.BeginRun(ctx, "full", "")
	if err != nil {
		t.Fatalf("BeginRun: %v", err)
	}
	if err := l.UpsertScenes(ctx, runID, []stash.Scene{sc}); err != nil {
		t.Fatalf("UpsertScenes: %v", err)
	}
	if err := l.ReplaceGroups(ctx, runID, []ledger.Group{{
		Signature: sigMF, SceneIDs: []string{"10"}, Verdict: ledger.VerdictCertain,
		Evidence: []ledger.Evidence{{Generator: "multifile", Kind: "multifile"}},
		// No Steps — as if `plan` ran over it (a single-scene group) and
		// recomputed an empty Choice, wiping the file_choice step scan wrote.
	}}); err != nil {
		t.Fatalf("ReplaceGroups: %v", err)
	}

	rep, err := Apply(ctx, c, l, Options{})
	if err != nil {
		t.Fatalf("Apply: %v", err)
	}
	if len(rep.Multifiles) != 1 || !rep.Multifiles[0].Skipped || !strings.Contains(rep.Multifiles[0].Reason, "file_choice") {
		t.Errorf("Multifiles = %+v", rep.Multifiles)
	}
}

func TestMultifileApplySkipsAGoneScene(t *testing.T) {
	sc := twoFileScene()
	f, c := newFakeStash(t, sc)
	l := newLedger(t)
	seedMultifileGroup(t, l, sigMF, sc, "f10b")
	delete(f.scenes, "10")

	rep, err := Apply(t.Context(), c, l, Options{Commit: true, BackupDir: t.TempDir()})
	if err != nil {
		t.Fatalf("Apply: %v", err)
	}
	if !rep.Multifiles[0].Skipped || !strings.Contains(rep.Multifiles[0].Reason, "gone from Stash") {
		t.Errorf("Multifiles = %+v", rep.Multifiles)
	}
}

// The one token of a multifile signature is the primary file's oshash. A
// scene whose primary is now a different file is not the scene scan judged.
func TestMultifileApplySkipsASceneWhosePrimaryChanged(t *testing.T) {
	sc := twoFileScene()
	f, c := newFakeStash(t, sc)
	l := newLedger(t)
	seedMultifileGroup(t, l, sigMF, sc, "f10b")
	swapped := twoFileScene()
	swapped.Files[0].Fingerprints = []stash.Fingerprint{{Type: "oshash", Value: "eeeeeeeeeeeeeeee"}}
	f.scenes["10"] = swapped

	rep, err := Apply(t.Context(), c, l, Options{Commit: true, BackupDir: t.TempDir()})
	if err != nil {
		t.Fatalf("Apply: %v", err)
	}
	if !rep.Multifiles[0].Skipped || !strings.Contains(rep.Multifiles[0].Reason, "not the files this group was judged on") {
		t.Errorf("Multifiles = %+v", rep.Multifiles)
	}
	if got := f.writes(); !slices.Equal(got, []string{"backupDatabase"}) {
		t.Errorf("writes = %v, want the backup alone", got)
	}
}

func TestChangesJSONContentForMultifileApply(t *testing.T) {
	sc := twoFileScene()
	_, c := newFakeStash(t, sc)
	l := newLedger(t)
	seedMultifileGroup(t, l, sigMF, sc, "f10b")

	rep, err := Apply(t.Context(), c, l, Options{Commit: true, BackupDir: t.TempDir()})
	if err != nil {
		t.Fatalf("Apply: %v", err)
	}
	if rep.ChangesFile == "" {
		t.Fatal("ChangesFile is empty")
	}

	data, err := os.ReadFile(rep.ChangesFile)
	if err != nil {
		t.Fatalf("reading changes JSON: %v", err)
	}
	var entries []ChangeEntry
	if err := json.Unmarshal(data, &entries); err != nil {
		t.Fatalf("decoding changes JSON: %v", err)
	}
	if len(entries) != 1 {
		t.Fatalf("entries = %d, want 1", len(entries))
	}
	e := entries[0]
	if e.Signature != sigMF || e.Keeper != "10" || e.RunID != rep.RunID {
		t.Errorf("entry = %+v, want sig-mf/10/%d", e, rep.RunID)
	}
	if len(e.Files) != 1 || e.Files[0].ID != "f10a" ||
		e.Files[0].From != "/data/keep/take1.mp4" || e.Files[0].To != "/data/_quarantine/take1.mp4" {
		t.Errorf("Files = %+v", e.Files)
	}
	if len(e.Losers) != 0 || len(e.Union) != 0 {
		t.Errorf("a multifile entry should carry no losers/union: %+v", e)
	}
}

func TestMultifilePruneDryRunSendsNoMutations(t *testing.T) {
	sc := twoFileScene()
	f, c, l, applyRep := multifileApplied(t, sc, "f10b")
	ctx := t.Context()
	backdateRun(t, l, applyRep.RunID, 60*24*time.Hour)
	beforeWrites, beforeLog := f.writes(), mutationKinds(t, l)

	prep, err := Prune(ctx, c, l, PruneOptions{})
	if err != nil {
		t.Fatalf("Prune: %v", err)
	}
	if got := f.writes(); !slices.Equal(got, beforeWrites) {
		t.Errorf("a dry run sent mutations: %v", got)
	}
	if got := mutationKinds(t, l); !slices.Equal(got, beforeLog) {
		t.Errorf("a dry run wrote to the mutation log: %v", got)
	}
	if len(prep.Groups) != 1 || !prep.Groups[0].Multifile || prep.Groups[0].Skipped {
		t.Fatalf("PruneGroup = %+v, want one done multifile group", prep.Groups)
	}
	if !strings.Contains(prep.String(), "same scene, no merge needed") {
		t.Errorf("report does not explain the no-merge shape:\n%s", prep.String())
	}
	assertVerdict(t, l, sigMF, ledger.VerdictQuarantined)
}

func TestMultifilePruneDeletesWithoutMerging(t *testing.T) {
	sc := twoFileScene()
	f, c, l, applyRep := multifileApplied(t, sc, "f10b")
	ctx := t.Context()
	backdateRun(t, l, applyRep.RunID, 60*24*time.Hour)

	prep, err := Prune(ctx, c, l, PruneOptions{Commit: true, BackupDir: t.TempDir()})
	if err != nil {
		t.Fatalf("Prune: %v", err)
	}
	if slices.Contains(f.writes(), "sceneMerge") {
		t.Errorf("a multifile prune ran sceneMerge: %v", f.writes())
	}
	if !slices.Contains(f.writes(), "deleteFiles") {
		t.Fatalf("writes = %v, want deleteFiles", f.writes())
	}
	del := f.input(t, "deleteFiles", 0)
	if ids, _ := del["ids"].([]any); len(ids) != 1 || ids[0] != "f10a" {
		t.Errorf("deleteFiles ids = %v, want the moved-out file f10a", del["ids"])
	}
	if len(prep.Groups) != 1 || !prep.Groups[0].Multifile || !prep.Groups[0].Done {
		t.Fatalf("PruneGroup = %+v, want a done multifile group", prep.Groups)
	}
	assertVerdict(t, l, sigMF, ledger.VerdictReclaimed)
	assertAllOK(t, l)
}

func TestMultifileUndoDryRunSendsNothing(t *testing.T) {
	sc := twoFileScene()
	f, c, l, _ := multifileApplied(t, sc, "f10b")
	beforeLog := mutationKinds(t, l)

	rep, err := Undo(t.Context(), c, l, UndoOptions{Signature: sigMF})
	if err != nil {
		t.Fatalf("Undo: %v", err)
	}
	if !rep.DryRun {
		t.Error("Report.DryRun = false in a dry run")
	}

	scene, _ := f.scene("10")
	moved := findFile(scene.Files, "f10a")
	if moved == nil || moved.Path != "/data/_quarantine/take1.mp4" {
		t.Errorf("a dry run moved the file back: %+v", moved)
	}
	if scene.PrimaryFile().ID != "f10b" {
		t.Error("a dry run restored the primary")
	}
	if got := mutationKinds(t, l); !slices.Equal(got, beforeLog) {
		t.Errorf("a dry run wrote to the mutation log: %v", got)
	}
	assertVerdict(t, l, sigMF, ledger.VerdictQuarantined)
}

func TestMultifileUndoRestoresFileAndPrimary(t *testing.T) {
	sc := twoFileScene()
	f, c, l, _ := multifileApplied(t, sc, "f10b")

	// Sanity: the apply actually happened.
	scene, _ := f.scene("10")
	if scene.PrimaryFile().ID != "f10b" {
		t.Fatalf("primary after apply = %s, want f10b", scene.PrimaryFile().ID)
	}

	rep, err := Undo(t.Context(), c, l, UndoOptions{Signature: sigMF, Commit: true})
	if err != nil {
		t.Fatalf("Undo: %v", err)
	}
	if done, skipped, failed := rep.Counts(); done != 1 || skipped != 0 || failed != 0 {
		t.Fatalf("Undo Counts = %d/%d/%d, want 1/0/0:\n%s", done, skipped, failed, rep.String())
	}

	scene, _ = f.scene("10")
	restored := findFile(scene.Files, "f10a")
	if restored == nil || restored.Path != "/data/keep/take1.mp4" {
		t.Errorf("f10a after undo = %+v, want it back at /data/keep/take1.mp4", restored)
	}
	if scene.PrimaryFile().ID != "f10a" {
		t.Errorf("primary after undo = %s, want f10a restored", scene.PrimaryFile().ID)
	}
	assertVerdict(t, l, sigMF, ledger.VerdictCertain)

	kinds := mutationKinds(t, l)
	for _, want := range []string{"undo:move", "undo:primary"} {
		if !slices.Contains(kinds, want) {
			t.Errorf("mutation log = %v, missing %q", kinds, want)
		}
	}
	assertAllOK(t, l)

	if len(rep.Multifiles) != 1 || !rep.Multifiles[0].PrimaryRestored || !rep.Multifiles[0].Done {
		t.Errorf("Multifiles = %+v, want primary restored and done", rep.Multifiles)
	}
	if len(rep.Multifiles[0].Moved) != 1 || !rep.Multifiles[0].Moved[0].MovedBack {
		t.Errorf("Moved = %+v, want the file moved back", rep.Multifiles[0].Moved)
	}

	out := rep.String()
	for _, want := range []string{"group dddddddddddd… scene 10", "primary: restored", "restored to certain"} {
		if !strings.Contains(out, want) {
			t.Errorf("report is missing %q:\n%s", want, out)
		}
	}
}

func TestMultifileUndoWithNothingToRestorePrimarySaysSo(t *testing.T) {
	sc := twoFileScene()
	f, c, l, _ := multifileApplied(t, sc, "f10a") // already primary — no SetPrimaryFile sent
	_ = f

	rep, err := Undo(t.Context(), c, l, UndoOptions{Signature: sigMF, Commit: true})
	if err != nil {
		t.Fatalf("Undo: %v", err)
	}
	mr := rep.Multifiles[0]
	if mr.PrimaryRestored {
		t.Error("PrimaryRestored = true, want false — nothing was ever changed")
	}
	if !containsSubstring(mr.Notes, "no primary mutation was logged") {
		t.Errorf("Notes = %v", mr.Notes)
	}
}

func TestMultifileUndoRefusesAReclaimedGroup(t *testing.T) {
	sc := twoFileScene()
	_, c, l, _ := multifileApplied(t, sc, "f10b")
	if err := l.SetOutcome(t.Context(), sigMF, ledger.VerdictReclaimed, 999); err != nil {
		t.Fatalf("SetOutcome: %v", err)
	}

	rep, err := Undo(t.Context(), c, l, UndoOptions{Signature: sigMF, Commit: true})
	if err != nil {
		t.Fatalf("Undo: %v", err)
	}
	if len(rep.Multifiles) != 1 || !rep.Multifiles[0].Skipped {
		t.Fatalf("Multifiles = %+v, want it skipped", rep.Multifiles)
	}
	if !strings.Contains(rep.Multifiles[0].Reason, "not quarantined") {
		t.Errorf("reason = %q", rep.Multifiles[0].Reason)
	}
}

func TestMultifileReportRendersKeptMovedAndBytes(t *testing.T) {
	rep := Report{
		Multifiles: []MultifileReport{{
			Signature: "0123456789abcdef", SceneID: "10",
			Kept: "f10b", KeptPath: "/data/keep/take2.mp4", PrimarySet: true,
			Moved: []MovedFile{{
				FileID: "f10a", From: "/data/keep/take1.mp4", To: "/data/_quarantine/take1.mp4", Bytes: 4 << 30,
			}},
			Bytes: 4 << 30, Done: true,
		}},
	}
	out := rep.String()
	for _, want := range []string{
		"multifile:",
		"group 0123456789ab… scene 10",
		"keep:    f10b (/data/keep/take2.mp4)",
		"primary: set file f10b",
		"/data/keep/take1.mp4",
		"/data/_quarantine/take1.mp4",
		"reclaimable:",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("report is missing %q:\n%s", want, out)
		}
	}
}

func TestMultifileReportRendersSkippedNotesAndErrors(t *testing.T) {
	rep := Report{
		Multifiles: []MultifileReport{
			{Signature: "sig-skip", SceneID: "20", Skipped: true, Reason: "no file_choice step recorded"},
			{
				Signature: "sig-1", SceneID: "10", Kept: "f10b", KeptPath: "/data/keep/take2.mp4",
				Moved: []MovedFile{
					{
						FileID: "f10a", From: "/data/keep/take1.mp4", To: "/data/_quarantine/take1.mp4", Bytes: 1024,
						Sidecars: []SidecarMove{
							{From: "/data/keep/take1.en.srt", To: "/data/_quarantine/take1.en.srt", Done: true},
							{From: "/data/keep/take1.es.srt", To: "/data/_quarantine/take1.es.srt", Note: "destination already exists"},
							{From: "/data/keep/take1.fr.srt", To: "/data/_quarantine/take1.fr.srt"},
						},
						Notes: []string{"could not inspect sidecars: nope"},
					},
				},
				Notes: []string{"sidecars: no library access configured"},
				Errs:  []string{"moveFiles failed"},
				Bytes: 1024,
			},
		},
	}
	out := rep.String()
	for _, want := range []string{
		"SKIPPED: no file_choice step recorded",
		"group sig-1 scene 10",
		"take1.en.srt", "(destination already exists)", "(planned)",
		"note:    could not inspect sidecars: nope",
		"note: sidecars: no library access configured",
		"ERROR: moveFiles failed",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("report is missing %q:\n%s", want, out)
		}
	}
	if _, _, failed, _ := rep.MultifileCounts(); failed != 1 {
		t.Errorf("a failed multifile group did not count as failed")
	}
	if !strings.Contains(rep.Summary(), "multifile 0, skipped 1, failed 1") {
		t.Errorf("Summary() = %q", rep.Summary())
	}
}

func TestMultifileUndoReportStringCommitAndDryRun(t *testing.T) {
	rep := UndoReport{
		DryRun: true,
		Multifiles: []MultifileUndoReport{
			{Signature: "sig-skip", SceneID: "20", Skipped: true, Reason: "verdict is \"reclaimed\", not quarantined — refusing to undo"},
			{
				Signature: "sig-1", SceneID: "10",
				Moved: []UndoMovedFile{{
					FileID: "f10a", From: "/data/_quarantine/take1.mp4", To: "/data/keep/take1.mp4",
					Sidecars: []SidecarMove{{From: "/data/_quarantine/take1.en.srt", To: "/data/keep/take1.en.srt"}},
					Notes:    []string{"file sits somewhere unexpected"},
				}},
				PrimaryRestored: true,
				Notes:           []string{"no primary mutation was logged"},
				RestoredVerdict: ledger.VerdictCertain,
			},
		},
	}
	out := rep.String()
	for _, want := range []string{
		"SKIPPED", "refusing to undo",
		"group sig-1 scene 10", "file f10a",
		"/data/_quarantine/take1.mp4 → /data/keep/take1.mp4",
		"sidecar:", "note:    file sits somewhere unexpected",
		"primary: would restore", "note:    no primary mutation was logged",
		"would restore to certain",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("dry-run String() is missing %q:\n%s", want, out)
		}
	}

	rep.DryRun = false
	rep.Multifiles[1].Done = true
	rep.Multifiles[1].Moved[0].MovedBack = true
	rep.Multifiles[1].Moved[0].Errs = []string{"boom"}
	rep.Multifiles[1].Errs = []string{"boom"}
	out = rep.String()
	for _, want := range []string{"primary: restored", "restored to certain", "ERROR:   boom", "ERROR: boom"} {
		if !strings.Contains(out, want) {
			t.Errorf("commit String() is missing %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "DRY RUN") {
		t.Error("a committed report should not say DRY RUN")
	}
}

func TestMultifilePruneSettlesAGoneScene(t *testing.T) {
	sc := twoFileScene()
	f, c, l, applyRep := multifileApplied(t, sc, "f10b")
	delete(f.scenes, "10")
	backdateRun(t, l, applyRep.RunID, 60*24*time.Hour)

	prep, err := Prune(t.Context(), c, l, PruneOptions{})
	if err != nil {
		t.Fatalf("Prune: %v", err)
	}
	if g := prep.Groups[0]; g.Skipped || !strings.Contains(g.Settled, "gone from Stash") || slices.Contains(f.writes(), "deleteFiles") {
		t.Errorf("PruneGroup = %+v; want it settled with nothing sent", g)
	}
}

func TestMultifilePruneSettlesWhenItsQuarantineWasCleaned(t *testing.T) {
	sc := twoFileScene()
	f, c, l, applyRep := multifileApplied(t, sc, "f10b")
	backdateRun(t, l, applyRep.RunID, 60*24*time.Hour)

	// The loser was already reclaimed by hand: only the kept file remains.
	f.mu.Lock()
	kept := f.scenes["10"]
	kept.Files = []stash.File{*findFile(kept.Files, "f10b")}
	f.scenes["10"] = kept
	f.mu.Unlock()

	prep, err := Prune(t.Context(), c, l, PruneOptions{Commit: true, BackupDir: t.TempDir()})
	if err != nil {
		t.Fatalf("Prune: %v", err)
	}
	if g := prep.Groups[0]; g.Skipped || g.Settled == "" {
		t.Errorf("PruneGroup = %+v; want it settled", g)
	}
	if slices.Contains(f.writes(), "deleteFiles") {
		t.Error("deleteFiles ran with nothing left to reclaim")
	}
}

func TestMultifilePruneRecordsAFailedDelete(t *testing.T) {
	sc := twoFileScene()
	f, c, l, applyRep := multifileApplied(t, sc, "f10b")
	backdateRun(t, l, applyRep.RunID, 60*24*time.Hour)
	f.failOn["deleteFiles"] = "destination not found"

	prep, err := Prune(t.Context(), c, l, PruneOptions{Commit: true, BackupDir: t.TempDir()})
	if err != nil {
		t.Fatalf("Prune returned an error for a per-group failure: %v", err)
	}
	if len(prep.Groups[0].Errs) == 0 {
		t.Fatal("the failed delete was not reported")
	}
	assertVerdict(t, l, sigMF, ledger.VerdictQuarantined)
}

func TestMultifileUndoSkipsWhenNoMoveMutationIsLogged(t *testing.T) {
	// A quarantined multifile group whose applying run never logged a move
	// mutation for it — synthetic, since Apply always logs one, but Undo
	// must still refuse cleanly rather than restore nothing silently.
	sc := twoFileScene()
	f, c := newFakeStash(t, sc)
	l := newLedger(t)
	seedMultifileGroup(t, l, sigMF, sc, "f10b")
	ctx := t.Context()
	runID, err := l.BeginRun(ctx, "apply", "")
	if err != nil {
		t.Fatalf("BeginRun: %v", err)
	}
	if err := l.SetOutcome(ctx, sigMF, ledger.VerdictQuarantined, runID); err != nil {
		t.Fatalf("SetOutcome: %v", err)
	}
	_ = f

	rep, err := Undo(ctx, c, l, UndoOptions{Signature: sigMF, Commit: true})
	if err != nil {
		t.Fatalf("Undo: %v", err)
	}
	if !rep.Multifiles[0].Skipped || !strings.Contains(rep.Multifiles[0].Reason, "no move mutation logged") {
		t.Errorf("Multifiles = %+v", rep.Multifiles)
	}
}

func TestMultifileUndoSkipsAGoneScene(t *testing.T) {
	sc := twoFileScene()
	f, c, l, _ := multifileApplied(t, sc, "f10b")
	delete(f.scenes, "10")

	rep, err := Undo(t.Context(), c, l, UndoOptions{Signature: sigMF, Commit: true})
	if err != nil {
		t.Fatalf("Undo: %v", err)
	}
	if !rep.Multifiles[0].Skipped || !strings.Contains(rep.Multifiles[0].Reason, "gone from Stash") {
		t.Errorf("Multifiles = %+v", rep.Multifiles)
	}
}

func TestMultifileUndoRefusesWhenAnotherFileOccupiesTheOriginalPath(t *testing.T) {
	sc := twoFileScene()
	f, c, l, _ := multifileApplied(t, sc, "f10b")

	f.mu.Lock()
	f.scenes["99"] = scene("99", "/data/keep/take1.mp4", 1<<20)
	f.mu.Unlock()

	rep, err := Undo(t.Context(), c, l, UndoOptions{Signature: sigMF, Commit: true})
	if err != nil {
		t.Fatalf("Undo: %v", err)
	}
	mv := rep.Multifiles[0].Moved[0]
	if mv.MovedBack {
		t.Error("MovedBack = true, want the move refused")
	}
	if !containsSubstring(mv.Errs, "already has a file") {
		t.Errorf("Errs = %v, want a refusal about the occupied path", mv.Errs)
	}
}

// backdateRun sets runID's started_at into the past, so Prune's age filter
// (`AppliedBefore`) picks it up — the same trick prune_test.go's
// quarantinedGroup uses for the tag-and-union shape.
func backdateRun(t *testing.T, l *ledger.Ledger, runID int64, age time.Duration) {
	t.Helper()
	when := time.Now().UTC().Add(-age).Format(time.RFC3339)
	if _, err := l.DB().ExecContext(t.Context(), `UPDATE run SET started_at = ? WHERE id = ?`, when, runID); err != nil {
		t.Fatalf("backdating run %d: %v", runID, err)
	}
}

// sameBytes gives a file the fingerprints of twoFileScene's one video.
func sameBytes(f stash.File) stash.File {
	f.Size = 4 << 30
	f.Fingerprints = []stash.Fingerprint{{Type: "oshash", Value: sigMF}}
	return f
}

// A ledger written before scan compared fingerprints can hold a `certain`
// multifile group over files that differ — a merge's leftovers. Apply reads
// the files' fingerprints from Stash itself and takes nobody's word for it.
func TestMultifileApplyRefusesFilesThatAreNotTheSameBytes(t *testing.T) {
	for _, tc := range []struct {
		name   string
		loser  stash.File
		reason string
	}{
		{"a different oshash", stash.File{Size: 4 << 30,
			Fingerprints: []stash.Fingerprint{{Type: "oshash", Value: "eeeeeeeeeeeeeeee"}}}, "oshash"},
		{"the same oshash and a different md5", stash.File{Size: 4 << 30,
			Fingerprints: []stash.Fingerprint{{Type: "oshash", Value: sigMF}, {Type: "md5", Value: "0123"}}}, "md5"},
		{"a different size", stash.File{Size: 3 << 30,
			Fingerprints: []stash.Fingerprint{{Type: "oshash", Value: sigMF}}}, "size"},
		{"no fingerprint at all", stash.File{Size: 4 << 30}, "no fingerprint in common"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			kept := sameBytes(stash.File{ID: "f10a", Basename: "take1.mp4", Path: "/data/keep/take1.mp4"})
			kept.Fingerprints = append(kept.Fingerprints, stash.Fingerprint{Type: "md5", Value: "abcd"})
			loser := tc.loser
			loser.ID, loser.Basename, loser.Path = "f10b", "take2.mp4", "/data/keep/take2.mp4"
			sc := multifileScene("10", kept, loser)
			f, c := newFakeStash(t, sc)
			l := newLedger(t)
			seedMultifileGroup(t, l, sigMF, sc, "f10a")

			rep, err := Apply(t.Context(), c, l, Options{Commit: true, BackupDir: t.TempDir()})
			if err != nil {
				t.Fatalf("Apply: %v", err)
			}
			mr := rep.Multifiles[0]
			if !mr.Skipped || !strings.Contains(mr.Reason, "not known to be the same bytes") || !strings.Contains(mr.Reason, tc.reason) {
				t.Fatalf("Multifiles[0] = %+v, want it refused over %s", mr, tc.reason)
			}
			if got := f.writes(); !slices.Equal(got, []string{"backupDatabase"}) {
				t.Errorf("writes = %v, want the backup alone", got)
			}
			assertVerdict(t, l, sigMF, ledger.VerdictCertain)
		})
	}
}

// Prune is the delete, so it asks again — of the files as they are now.
func TestMultifilePruneRefusesFilesThatAreNotTheSameBytes(t *testing.T) {
	f, c, l, applyRep := multifileApplied(t, twoFileScene(), "f10b")
	backdateRun(t, l, applyRep.RunID, 60*24*time.Hour)
	f.mu.Lock()
	sc := f.scenes["10"]
	findFile(sc.Files, "f10a").Fingerprints = []stash.Fingerprint{{Type: "oshash", Value: "eeeeeeeeeeeeeeee"}}
	f.mu.Unlock()

	rep, err := Prune(t.Context(), c, l, PruneOptions{Commit: true, BackupDir: t.TempDir()})
	if err != nil {
		t.Fatalf("Prune: %v", err)
	}
	if slices.Contains(f.writes(), "deleteFiles") {
		t.Fatalf("writes = %v, want no deleteFiles", f.writes())
	}
	if g := rep.Groups[0]; !g.Skipped || !strings.Contains(g.Reason, "not known to be the same bytes") {
		t.Errorf("group = %+v, want it refused", g)
	}
	assertVerdict(t, l, sigMF, ledger.VerdictQuarantined)
}

// The move row says which file ids apply quarantined. It does not say the
// file is still there: one put back by hand, or by an undo that failed half
// way, sits in the library under a logged id.
func TestMultifilePruneDeletesOnlyWhatIsStillInQuarantine(t *testing.T) {
	f, c, l, applyRep := multifileApplied(t, twoFileScene(), "f10b")
	backdateRun(t, l, applyRep.RunID, 60*24*time.Hour)
	f.mu.Lock()
	sc := f.scenes["10"]
	back := findFile(sc.Files, "f10a")
	back.Path, back.Basename = "/data/keep/take1.mp4", "take1.mp4"
	f.mu.Unlock()

	rep, err := Prune(t.Context(), c, l, PruneOptions{Commit: true, BackupDir: t.TempDir()})
	if err != nil {
		t.Fatalf("Prune: %v", err)
	}
	if slices.Contains(f.writes(), "deleteFiles") {
		t.Fatalf("writes = %v, want no deleteFiles of a file outside quarantine", f.writes())
	}
	if g := rep.Groups[0]; !g.Skipped || !strings.Contains(g.Reason, "/data/keep/take1.mp4 is not inside /data/_quarantine") {
		t.Errorf("group = %+v, want it refused and the path named", g)
	}
	assertVerdict(t, l, sigMF, ledger.VerdictQuarantined)
}

func TestInsideDir(t *testing.T) {
	for _, tc := range []struct {
		p, dir string
		want   bool
	}{
		{"/data/_quarantine/clip.mp4", "/data/_quarantine", true},
		{"/data/_quarantine/clip.mp4", "/data/_quarantine/", true},
		{"/data/_quarantine/sub/clip.mp4", "/data/_quarantine", true},
		{"/data/_quarantine2/clip.mp4", "/data/_quarantine", false},
		{"/data/_quarantine", "/data/_quarantine", false},
		{"/data/_quarantine/../keep/clip.mp4", "/data/_quarantine", false},
		{"/data/keep/clip.mp4", "/data/_quarantine", false},
		{`Z:\lib\_quarantine\clip.mp4`, `Z:\lib\_quarantine`, true},
		{`Z:\lib\_quarantine2\clip.mp4`, `Z:\lib\_quarantine`, false},
		{`Z:/lib/_quarantine/clip.mp4`, `Z:\lib\_quarantine`, true},
		// On a POSIX server a backslash is part of a name, not a separator.
		{`/data/_quarantine\x/clip.mp4`, "/data/_quarantine", false},
		{"/data/clip.mp4", "", false},
		{"/data/clip.mp4", "/", false},
	} {
		if got := insideDir(tc.p, tc.dir); got != tc.want {
			t.Errorf("insideDir(%q, %q) = %v, want %v", tc.p, tc.dir, got, tc.want)
		}
	}
}

// The primary goes back to the file apply took it from only once that file is
// home: handed back while it sits in quarantine, it is the scene's primary
// that prune would be asked to delete.
func TestMultifileUndoKeepsThePrimaryWhenAFileWillNotMoveBack(t *testing.T) {
	f, c, l, _ := multifileApplied(t, twoFileScene(), "f10b")
	before := f.writes()
	f.mu.Lock()
	f.failOn["moveFiles"] = "destination is not inside a library path"
	f.mu.Unlock()

	rep, err := Undo(t.Context(), c, l, UndoOptions{Signature: sigMF, Commit: true})
	if err != nil {
		t.Fatalf("Undo: %v", err)
	}
	if after := f.writes()[len(before):]; slices.Contains(after, "sceneUpdate") {
		t.Fatalf("undo writes = %v, want no SetPrimaryFile", after)
	}
	g := rep.Multifiles[0]
	if g.Done || g.PrimaryRestored || !containsSubstring(g.Notes, "primary file was left as apply set it") {
		t.Errorf("group = %+v, want the primary left alone and the reason noted", g)
	}
	assertVerdict(t, l, sigMF, ledger.VerdictQuarantined)
}

// As for a loser scene: a file whose move failed is held for undo, even if
// Stash finished the move after the client gave up.
func TestMultifilePruneHoldsAFileWhoseMoveFailed(t *testing.T) {
	f, c, l, applyRep := multifileApplied(t, twoFileScene(), "f10b")
	backdateRun(t, l, applyRep.RunID, 60*24*time.Hour)
	if _, err := l.DB().Exec(`UPDATE mutation_log SET ok = 0 WHERE kind = 'move'`); err != nil {
		t.Fatal(err)
	}
	rep, err := Prune(t.Context(), c, l, PruneOptions{Commit: true, BackupDir: t.TempDir()})
	if err != nil {
		t.Fatalf("Prune: %v", err)
	}
	if g := rep.Groups[0]; !g.Skipped || !strings.Contains(g.Reason, "custodian undo") {
		t.Fatalf("group = %+v, want it held for undo", g)
	}
	if slices.Contains(f.writes(), "deleteFiles") {
		t.Errorf("writes = %v, want no delete", f.writes())
	}
}
