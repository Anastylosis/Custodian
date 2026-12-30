package reclaim

import (
	"context"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/Anastylosis/Custodian/internal/ledger"
	"github.com/Anastylosis/Custodian/internal/pathmap"
	"github.com/Anastylosis/Custodian/internal/sidecar"
	"github.com/Anastylosis/Custodian/internal/vfs"
	stash "github.com/Anastylosis/stash-go"
)

// twoSceneGroup is the shape every apply test starts from: one keeper and
// one loser, both known to the ledger and to Stash.
func twoSceneGroup(t *testing.T) (*fakeStash, *stash.Client, *ledger.Ledger) {
	t.Helper()
	scenes := []stash.Scene{
		scene("10", "/data/keep/best.mp4", 4<<30),
		scene("11", "/data/tmp/worse.mp4", 2<<30, withTitle("The Real Title")),
	}
	f, c := newFakeStash(t, scenes...)
	l := newLedger(t)
	seedGroups(t, l, planned{sig1, "10", scenes})
	return f, c, l
}

func TestDryRunSendsNoMutationsAndPrintsThePlan(t *testing.T) {
	f, c, l := twoSceneGroup(t)

	rep, err := Apply(t.Context(), c, l, Options{})
	if err != nil {
		t.Fatalf("Apply: %v", err)
	}

	if got := f.writes(); len(got) != 0 {
		t.Errorf("a dry run sent mutations: %v", got)
	}
	if !rep.DryRun {
		t.Error("Report.DryRun = false in a dry run")
	}
	if done, _, _, bytes := rep.Counts(); done != 1 || bytes != 2<<30 {
		t.Errorf("Counts() = %d groups / %d bytes, want 1 / %d", done, bytes, int64(2)<<30)
	}

	out := rep.String()
	for _, want := range []string{
		"DRY RUN",
		"/data/_quarantine",
		"_custodian_quarantine",
		"would download a verified backup",
		"/data/tmp/worse.mp4 → /data/_quarantine/worse.mp4",
		"would sceneUpdate scene 10",
		"Re-run with --commit",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("plan is missing %q:\n%s", want, out)
		}
	}

	// The ledger is untouched too: no mutation rows, no verdict change.
	if kinds := mutationKinds(t, l); len(kinds) != 0 {
		t.Errorf("a dry run wrote to the mutation log: %v", kinds)
	}
	assertVerdict(t, l, sig1, ledger.VerdictCertain)
}

func TestCommitSendsBackupUnionTagMoveInOrder(t *testing.T) {
	f, c, l := twoSceneGroup(t)

	rep, err := Apply(t.Context(), c, l, Options{Commit: true, BackupDir: t.TempDir()})
	if err != nil {
		t.Fatalf("Apply: %v", err)
	}

	want := []string{"backupDatabase", "sceneUpdate", "tagCreate", "bulkSceneUpdate", "moveFiles"}
	if got := f.writes(); !slices.Equal(got, want) {
		t.Fatalf("writes = %v, want %v", got, want)
	}
	if !f.backupServed {
		t.Error("the backup was never downloaded")
	}
	if !rep.Backup.Taken || !strings.HasSuffix(rep.Backup.Manifest, stash.ManifestSuffix) {
		t.Errorf("Backup = %+v, want a taken backup with a manifest", rep.Backup)
	}

	update, _ := f.input(t, "sceneUpdate", 0)["input"].(map[string]any)
	if update["id"] != "10" {
		t.Errorf("sceneUpdate id = %v, want the keeper", update["id"])
	}
	if update["title"] != "The Real Title" {
		t.Errorf("sceneUpdate title = %v, want the loser's", update["title"])
	}

	move, _ := f.input(t, "moveFiles", 0)["input"].(map[string]any)
	if move["destination_folder"] != "/data/_quarantine" {
		t.Errorf("destination_folder = %v", move["destination_folder"])
	}
	if move["destination_basename"] != "worse.mp4" {
		t.Errorf("destination_basename = %v", move["destination_basename"])
	}
	if ids, _ := move["ids"].([]any); len(ids) != 1 || ids[0] != "f11" {
		t.Errorf("moveFiles ids = %v, want the loser's file", move["ids"])
	}

	if kinds := mutationKinds(t, l); !slices.Equal(kinds, []string{"backup", "union", "tag", "move"}) {
		t.Errorf("mutation log = %v", kinds)
	}
	assertVerdict(t, l, sig1, ledger.VerdictQuarantined)
	assertAllOK(t, l)
}

func TestCommitReusesAnExistingTag(t *testing.T) {
	f, c, l := twoSceneGroup(t)
	f.tagExists = true

	if _, err := Apply(t.Context(), c, l, Options{Commit: true, BackupDir: t.TempDir()}); err != nil {
		t.Fatalf("Apply: %v", err)
	}
	if slices.Contains(f.writes(), "tagCreate") {
		t.Errorf("an existing tag was created again: %v", f.writes())
	}
}

func TestStaleSceneIsSkippedAndNothingIsSent(t *testing.T) {
	f, c, l := twoSceneGroup(t)
	delete(f.scenes, "11") // the loser vanished from Stash since the sync

	rep, err := Apply(t.Context(), c, l, Options{Commit: true, BackupDir: t.TempDir()})
	if err != nil {
		t.Fatalf("Apply: %v", err)
	}
	if len(rep.Groups) != 1 || !rep.Groups[0].Skipped {
		t.Fatalf("group = %+v, want it skipped", rep.Groups[0])
	}
	if !strings.Contains(rep.Groups[0].Reason, "gone from Stash") {
		t.Errorf("reason = %q", rep.Groups[0].Reason)
	}
	// The backup still happened; nothing else did.
	if got := f.writes(); !slices.Equal(got, []string{"backupDatabase"}) {
		t.Errorf("writes = %v, want the backup alone", got)
	}
	assertVerdict(t, l, sig1, ledger.VerdictCertain)
}

func TestStalePathIsSkipped(t *testing.T) {
	f, c, l := twoSceneGroup(t)
	moved := f.scenes["11"]
	moved.Files[0].Path = "/data/somewhere/else.mp4"
	f.scenes["11"] = moved

	rep, err := Apply(t.Context(), c, l, Options{})
	if err != nil {
		t.Fatalf("Apply: %v", err)
	}
	if !rep.Groups[0].Skipped || !strings.Contains(rep.Groups[0].Reason, "moved since the last sync") {
		t.Errorf("group = %+v, want a stale-path skip", rep.Groups[0])
	}
}

// The ledger's PrimaryFiles leaves out a scene whose primary file row is
// tombstoned. With nothing recorded there is no path to hold the live scene
// against, so whatever file Stash shows on it now was never judged.
func TestSceneWithoutALivePrimaryInTheLedgerIsSkipped(t *testing.T) {
	f, c, l := twoSceneGroup(t)
	if _, err := l.DB().Exec(`UPDATE file SET gone_run = seen_run WHERE scene_id = '11'`); err != nil {
		t.Fatalf("tombstoning the loser's file: %v", err)
	}

	rep, err := Apply(t.Context(), c, l, Options{Commit: true, BackupDir: t.TempDir()})
	if err != nil {
		t.Fatalf("Apply: %v", err)
	}
	if len(rep.Groups) != 1 || !rep.Groups[0].Skipped ||
		!strings.Contains(rep.Groups[0].Reason, "no live primary file in the ledger") {
		t.Fatalf("group = %+v, want it skipped for the missing ledger file", rep.Groups[0])
	}
	if got := f.writes(); !slices.Equal(got, []string{"backupDatabase"}) {
		t.Errorf("writes = %v, want the backup alone", got)
	}
	assertVerdict(t, l, sig1, ledger.VerdictCertain)
}

func TestSceneWithNoFileIsSkipped(t *testing.T) {
	f, c, l := twoSceneGroup(t)
	empty := f.scenes["11"]
	empty.Files = nil
	f.scenes["11"] = empty

	rep, err := Apply(t.Context(), c, l, Options{})
	if err != nil {
		t.Fatalf("Apply: %v", err)
	}
	if !strings.Contains(rep.Groups[0].Reason, "has no file") {
		t.Errorf("reason = %q", rep.Groups[0].Reason)
	}
}

func TestBasenameCollisionGetsTheSceneIDSuffix(t *testing.T) {
	// Two groups whose losers share a basename — routine when the same scene
	// was filed under two performers.
	scenes := []stash.Scene{
		scene("10", "/data/a/keep.mp4", 4<<30),
		scene("11", "/data/a/clip.mp4", 2<<30),
		scene("20", "/data/b/keep2.mp4", 4<<30),
		scene("21", "/data/b/clip.mp4", 1<<30),
	}
	f, c := newFakeStash(t, scenes...)
	l := newLedger(t)
	seedGroups(t, l, planned{sigA, "10", scenes[:2]}, planned{sigB, "20", scenes[2:]})

	rep, err := Apply(t.Context(), c, l, Options{Commit: true, BackupDir: t.TempDir()})
	if err != nil {
		t.Fatalf("Apply: %v", err)
	}
	_ = f

	var tos []string
	for _, g := range rep.Groups {
		for _, l := range g.Losers {
			tos = append(tos, l.To)
		}
	}
	want := []string{"/data/_quarantine/clip.mp4", "/data/_quarantine/clip_21.mp4"}
	if !slices.Equal(tos, want) {
		t.Errorf("quarantine paths = %v, want %v", tos, want)
	}
}

func TestSidecarsAreMovedAfterTheVideo(t *testing.T) {
	f, c, l := twoSceneGroup(t)
	_ = f

	mem := vfs.NewMem("/data/tmp/worse.mp4", "/data/tmp/worse.en.srt", "/data/tmp/other.mp4")
	mover := memMover(t, mem)

	rep, err := Apply(t.Context(), c, l, Options{Commit: true, BackupDir: t.TempDir(), Sidecars: mover})
	if err != nil {
		t.Fatalf("Apply: %v", err)
	}

	side := rep.Groups[0].Losers[0].Sidecars
	if len(side) != 1 || !side[0].Done {
		t.Fatalf("sidecars = %+v, want one moved", side)
	}
	if side[0].To != "/data/_quarantine/worse.en.srt" {
		t.Errorf("sidecar destination = %q", side[0].To)
	}
	if !slices.Contains(mem.Renames, "/data/tmp/worse.en.srt -> /data/_quarantine/worse.en.srt") {
		t.Errorf("renames = %v", mem.Renames)
	}
	if kinds := mutationKinds(t, l); !slices.Contains(kinds, "sidecar") {
		t.Errorf("mutation log = %v, want a sidecar row", kinds)
	}
}

func TestSidecarsPlannedButNotMovedInADryRun(t *testing.T) {
	_, c, l := twoSceneGroup(t)
	mem := vfs.NewMem("/data/tmp/worse.mp4", "/data/tmp/worse.en.srt")

	rep, err := Apply(t.Context(), c, l, Options{Sidecars: memMover(t, mem)})
	if err != nil {
		t.Fatalf("Apply: %v", err)
	}
	side := rep.Groups[0].Losers[0].Sidecars
	if len(side) != 1 || side[0].Done {
		t.Fatalf("sidecars = %+v, want one planned and not moved", side)
	}
	if len(mem.Renames) != 0 {
		t.Errorf("a dry run renamed files: %v", mem.Renames)
	}
}

func TestNoSidecarMoverSaysSoPerGroup(t *testing.T) {
	_, c, l := twoSceneGroup(t)

	rep, err := Apply(t.Context(), c, l, Options{})
	if err != nil {
		t.Fatalf("Apply: %v", err)
	}
	if len(rep.Groups[0].Notes) == 0 || !strings.Contains(rep.Groups[0].Notes[0], "no library access") {
		t.Errorf("notes = %v, want one about sidecars being off", rep.Groups[0].Notes)
	}
}

func TestAMidGroupErrorStopsThatGroupAndContinues(t *testing.T) {
	scenes := []stash.Scene{
		scene("10", "/data/a/keep.mp4", 4<<30),
		scene("11", "/data/a/clip.mp4", 2<<30),
		scene("20", "/data/b/keep2.mp4", 4<<30),
		scene("21", "/data/b/other.mp4", 1<<30),
	}
	f, c := newFakeStash(t, scenes...)
	l := newLedger(t)
	seedGroups(t, l, planned{sigA, "10", scenes[:2]}, planned{sigB, "20", scenes[2:]})
	f.failOn["moveFiles"] = "destination is not inside a library path"

	rep, err := Apply(t.Context(), c, l, Options{Commit: true, BackupDir: t.TempDir()})
	if err != nil {
		t.Fatalf("Apply returned an error for a per-group failure: %v", err)
	}
	if _, _, failed, _ := rep.Counts(); failed != 2 {
		t.Errorf("failed groups = %d, want 2", failed)
	}
	// It got as far as the second group rather than stopping at the first.
	if len(rep.Groups) != 2 {
		t.Fatalf("groups = %d, want 2", len(rep.Groups))
	}
	for _, g := range rep.Groups {
		if len(g.Errs) == 0 || !strings.Contains(g.Errs[0], "not inside a library path") {
			t.Errorf("group %s errs = %v", g.Signature, g.Errs)
		}
	}

	// The failed attempt is on record, stamped as a failure.
	entries, err := l.Mutations(t.Context(), 0)
	if err != nil {
		t.Fatalf("Mutations: %v", err)
	}
	var failures int
	for _, m := range entries {
		if m.Kind == "move" && m.OK != nil && !*m.OK {
			failures++
			if !strings.Contains(m.Note, "not inside a library path") {
				t.Errorf("failed move note = %q", m.Note)
			}
		}
	}
	if failures != 2 {
		t.Errorf("failed move rows = %d, want 2", failures)
	}
	// Tagged, and so written to: both groups are on record for undo to find.
	assertVerdict(t, l, sigA, ledger.VerdictQuarantined)
	assertVerdict(t, l, sigB, ledger.VerdictQuarantined)
}

func TestBackupFailureAbortsBeforeAnyMutation(t *testing.T) {
	f, c, l := twoSceneGroup(t)
	f.failOn["backupDatabase"] = "no space left on device"

	rep, err := Apply(t.Context(), c, l, Options{Commit: true, BackupDir: t.TempDir()})
	if err == nil {
		t.Fatal("Apply succeeded without a backup")
	}
	if !strings.Contains(err.Error(), "no verified backup") {
		t.Errorf("err = %v", err)
	}
	if got := f.writes(); !slices.Equal(got, []string{"backupDatabase"}) {
		t.Errorf("writes after a failed backup = %v", got)
	}
	if len(rep.Groups) != 0 {
		t.Errorf("groups = %d, want none touched", len(rep.Groups))
	}
	if kinds := mutationKinds(t, l); !slices.Equal(kinds, []string{"backup"}) {
		t.Errorf("mutation log = %v, want the failed backup attempt alone", kinds)
	}
	if !strings.Contains(rep.String(), "backup:     FAILED") {
		t.Errorf("report does not show the failure:\n%s", rep.String())
	}
}

func TestLimitCapsTheGroupsActedOn(t *testing.T) {
	scenes := []stash.Scene{
		scene("10", "/data/a/keep.mp4", 4<<30),
		scene("11", "/data/a/clip.mp4", 2<<30),
		scene("20", "/data/b/keep2.mp4", 4<<30),
		scene("21", "/data/b/other.mp4", 1<<30),
	}
	_, c := newFakeStash(t, scenes...)
	l := newLedger(t)
	seedGroups(t, l, planned{sigA, "10", scenes[:2]}, planned{sigB, "20", scenes[2:]})

	rep, err := Apply(t.Context(), c, l, Options{Limit: 1})
	if err != nil {
		t.Fatalf("Apply: %v", err)
	}
	if len(rep.Groups) != 1 {
		t.Errorf("groups = %d, want 1", len(rep.Groups))
	}
}

func TestGroupWithoutAKeeperIsNotActedOn(t *testing.T) {
	scenes := []stash.Scene{
		scene("10", "/data/a/keep.mp4", 4<<30),
		scene("11", "/data/a/clip.mp4", 2<<30),
	}
	_, c := newFakeStash(t, scenes...)
	l := newLedger(t)
	ctx := t.Context()
	runID, err := l.BeginRun(ctx, "full", "")
	if err != nil {
		t.Fatalf("BeginRun: %v", err)
	}
	if err := l.ReplaceGroups(ctx, runID, []ledger.Group{{
		Signature: "unplanned", SceneIDs: []string{"10", "11"}, Verdict: ledger.VerdictCertain,
	}}); err != nil {
		t.Fatalf("ReplaceGroups: %v", err)
	}

	rep, err := Apply(ctx, c, l, Options{})
	if err != nil {
		t.Fatalf("Apply: %v", err)
	}
	if len(rep.Groups) != 0 {
		t.Errorf("groups = %+v, want none — plan has not run", rep.Groups)
	}
}

func TestMultiFileKeeperIsReportedNotActedOn(t *testing.T) {
	keeper := scene("10", "/data/keep/best.mp4", 4<<30)
	keeper.Files = append(keeper.Files, stash.File{ID: "f10b", Path: "/data/keep/best.dup.mp4", Basename: "best.dup.mp4"})
	scenes := []stash.Scene{keeper, scene("11", "/data/tmp/worse.mp4", 2<<30)}
	_, c := newFakeStash(t, scenes...)
	l := newLedger(t)
	seedGroups(t, l, planned{sig1, "10", scenes})

	rep, err := Apply(t.Context(), c, l, Options{})
	if err != nil {
		t.Fatalf("Apply: %v", err)
	}
	if !containsSubstring(rep.Groups[0].Notes, "holds 2 files") {
		t.Errorf("notes = %v", rep.Groups[0].Notes)
	}
}

func TestUnionCarriesWhatTheKeeperLacksAndReportsConflicts(t *testing.T) {
	keeper := scene("10", "/data/keep/best.mp4", 4<<30)
	keeper.StashIDs = []stash.StashID{{Endpoint: "https://sb", ID: "uuid-a"}}
	loser := scene("11", "/data/tmp/worse.mp4", 2<<30, withTitle("The Real Title"))
	loser.StashIDs = []stash.StashID{{Endpoint: "https://sb", ID: "uuid-b"}}
	loser.Performers = []stash.Performer{{ID: "p1", Name: "Alice"}}
	scenes := []stash.Scene{keeper, loser}

	_, c := newFakeStash(t, scenes...)
	l := newLedger(t)
	seedGroups(t, l, planned{sig1, "10", scenes})

	rep, err := Apply(t.Context(), c, l, Options{})
	if err != nil {
		t.Fatalf("Apply: %v", err)
	}
	u := rep.Groups[0].Union
	if u == nil {
		t.Fatal("no union step reported")
	}
	if !slices.Contains(u.Fields, "title") || !slices.Contains(u.Fields, "performer_ids") {
		t.Errorf("union fields = %v", u.Fields)
	}
	if len(u.Conflicts) != 1 || !strings.Contains(u.Conflicts[0], "dropped uuid-b") {
		t.Errorf("conflicts = %v", u.Conflicts)
	}
	if d := rep.StashIDDrops(); len(d) != 1 || d[0] != (StashIDDrop{Signature: sig1, Endpoint: "https://sb", Kept: "uuid-a", Dropped: "uuid-b"}) {
		t.Errorf("StashIDDrops = %+v", d)
	}
	if !strings.Contains(rep.String(), "stash_ids:  would drop 1") {
		t.Errorf("report does not lead with the drop:\n%s", rep.String())
	}
}

func TestUnionWithNothingToCarrySendsNoUpdate(t *testing.T) {
	scenes := []stash.Scene{
		scene("10", "/data/keep/best.mp4", 4<<30, withTitle("same")),
		scene("11", "/data/tmp/worse.mp4", 2<<30, withTitle("same")),
	}
	f, c := newFakeStash(t, scenes...)
	l := newLedger(t)
	seedGroups(t, l, planned{sig1, "10", scenes})

	rep, err := Apply(t.Context(), c, l, Options{Commit: true, BackupDir: t.TempDir()})
	if err != nil {
		t.Fatalf("Apply: %v", err)
	}
	if slices.Contains(f.writes(), "sceneUpdate") {
		t.Errorf("an empty union was still sent: %v", f.writes())
	}
	if !strings.Contains(rep.String(), "nothing to carry over") {
		t.Errorf("report does not say the union was empty:\n%s", rep.String())
	}
}

func TestApplyRejectsMissingDependencies(t *testing.T) {
	if _, err := Apply(context.Background(), nil, nil, Options{}); err == nil {
		t.Error("Apply with no client or ledger should fail")
	}
}

func TestDefaultBackupDirIsUnderTheDataHome(t *testing.T) {
	// BackupDir is a host path, so the expected values are built with
	// filepath.Join too — comparing against a literal "/"-joined string
	// would fail on Windows even when DefaultBackupDir is correct.
	t.Setenv("XDG_DATA_HOME", filepath.FromSlash("/tmp/data"))
	want := filepath.Join(filepath.FromSlash("/tmp/data"), "custodian", "backups")
	if got := DefaultBackupDir(); got != want {
		t.Errorf("DefaultBackupDir() = %q, want %q", got, want)
	}

	t.Setenv("XDG_DATA_HOME", "")
	got := DefaultBackupDir()
	switch runtime.GOOS {
	case "windows", "darwin":
		// No separate data root: falls back to the OS config root
		// (%AppData% on Windows, Application Support on macOS).
		if !strings.HasSuffix(got, filepath.Join("custodian", "backups")) {
			t.Errorf("DefaultBackupDir() = %q", got)
		}
	default:
		if !strings.HasSuffix(got, filepath.Join(".local", "share", "custodian", "backups")) {
			t.Errorf("DefaultBackupDir() = %q", got)
		}
	}
}

// memMover builds a sidecar.Mover over an in-memory FS with an identity path
// map, so the Stash-space paths in these tests are the local ones too.
func memMover(t *testing.T, mem *vfs.Mem) *sidecar.Mover {
	t.Helper()
	mp, err := pathmap.New(nil)
	if err != nil {
		t.Fatalf("pathmap.New: %v", err)
	}
	mv, err := sidecar.NewMover(mem, mp, nil)
	if err != nil {
		t.Fatalf("sidecar.NewMover: %v", err)
	}
	return mv
}

func assertVerdict(t *testing.T, l *ledger.Ledger, signature, want string) {
	t.Helper()
	groups, err := l.Groups(t.Context(), ledger.GroupFilter{})
	if err != nil {
		t.Fatalf("Groups: %v", err)
	}
	for _, g := range groups {
		if g.Signature == signature {
			if g.Verdict != want {
				t.Errorf("verdict of %s = %q, want %q", signature, g.Verdict, want)
			}
			return
		}
	}
	t.Fatalf("group %s not found", signature)
}

func assertAllOK(t *testing.T, l *ledger.Ledger) {
	t.Helper()
	entries, err := l.Mutations(t.Context(), 0)
	if err != nil {
		t.Fatalf("Mutations: %v", err)
	}
	for _, m := range entries {
		if m.OK == nil || !*m.OK {
			t.Errorf("mutation %s %s is not marked ok: %+v", m.Kind, m.Target, m)
		}
	}
}

func containsSubstring(haystack []string, needle string) bool {
	for _, s := range haystack {
		if strings.Contains(s, needle) {
			return true
		}
	}
	return false
}

// seedMistagGroup writes the given scenes and one `mistag` candidate_group
// holding them — no keeper, since apply's mistag path tags every scene
// rather than choosing one.
func seedMistagGroup(t *testing.T, l *ledger.Ledger, signature, reason string, scenes ...stash.Scene) {
	t.Helper()
	ctx := t.Context()
	runID, err := l.BeginRun(ctx, "full", "")
	if err != nil {
		t.Fatalf("BeginRun: %v", err)
	}
	if err := l.UpsertScenes(ctx, runID, scenes); err != nil {
		t.Fatalf("UpsertScenes: %v", err)
	}
	ids := make([]string, len(scenes))
	for i, sc := range scenes {
		ids[i] = sc.ID
	}
	if err := l.ReplaceGroups(ctx, runID, []ledger.Group{
		{Signature: signature, SceneIDs: ids, Verdict: ledger.VerdictMistag, Reason: reason},
	}); err != nil {
		t.Fatalf("ReplaceGroups: %v", err)
	}
}

func TestMistagDryRunSendsNoMutationsAndShowsThePlan(t *testing.T) {
	scenes := []stash.Scene{scene("20", "/data/a.mp4", 1<<30), scene("21", "/data/b.mp4", 1<<30)}
	f, c := newFakeStash(t, scenes...)
	l := newLedger(t)
	seedMistagGroup(t, l, "sig-mistag", "20: 1400s vs canonical 1000s", scenes...)

	rep, err := Apply(t.Context(), c, l, Options{})
	if err != nil {
		t.Fatalf("Apply: %v", err)
	}
	if got := f.writes(); len(got) != 0 {
		t.Errorf("a dry run sent mutations: %v", got)
	}
	if len(rep.Mistags) != 1 {
		t.Fatalf("Mistags = %+v, want 1 entry", rep.Mistags)
	}
	m := rep.Mistags[0]
	if len(m.SceneIDs) != 2 {
		t.Errorf("SceneIDs = %v, want both scenes", m.SceneIDs)
	}

	out := rep.String()
	for _, want := range []string{"mistags:", "would add", "_custodian_mistag", "20: 1400s vs canonical 1000s"} {
		if !strings.Contains(out, want) {
			t.Errorf("plan is missing %q:\n%s", want, out)
		}
	}
	assertVerdict(t, l, "sig-mistag", ledger.VerdictMistag)
}

func TestMistagCommitTagsEveryScene(t *testing.T) {
	scenes := []stash.Scene{scene("20", "/data/a.mp4", 1<<30), scene("21", "/data/b.mp4", 1<<30)}
	f, c := newFakeStash(t, scenes...)
	l := newLedger(t)
	seedMistagGroup(t, l, "sig-mistag", "sources disagree", scenes...)

	rep, err := Apply(t.Context(), c, l, Options{Commit: true, BackupDir: t.TempDir()})
	if err != nil {
		t.Fatalf("Apply: %v", err)
	}
	if len(rep.Mistags) != 1 || !rep.Mistags[0].Tagged {
		t.Fatalf("Mistags = %+v, want it tagged", rep.Mistags)
	}

	want := []string{"backupDatabase", "tagCreate", "bulkSceneUpdate"}
	if got := f.writes(); !slices.Equal(got, want) {
		t.Fatalf("writes = %v, want %v (no moveFiles or sceneUpdate — mistag never moves)", got, want)
	}

	bulk, _ := f.input(t, "bulkSceneUpdate", 0)["input"].(map[string]any)
	ids, _ := bulk["ids"].([]any)
	if len(ids) != 2 {
		t.Errorf("bulkSceneUpdate ids = %v, want both scenes", bulk["ids"])
	}

	if kinds := mutationKinds(t, l); !slices.Equal(kinds, []string{"backup", "tag"}) {
		t.Errorf("mutation log = %v", kinds)
	}
	// A mistag group's verdict is not moved by apply — the fix is metadata,
	// not a state transition.
	assertVerdict(t, l, "sig-mistag", ledger.VerdictMistag)
	assertAllOK(t, l)
}

func TestMistagCommitReusesAnExistingTag(t *testing.T) {
	scenes := []stash.Scene{scene("20", "/data/a.mp4", 1<<30)}
	f, c := newFakeStash(t, scenes...)
	f.tagExists = true
	l := newLedger(t)
	seedMistagGroup(t, l, "sig-mistag", "x", scenes...)

	if _, err := Apply(t.Context(), c, l, Options{Commit: true, BackupDir: t.TempDir()}); err != nil {
		t.Fatalf("Apply: %v", err)
	}
	if slices.Contains(f.writes(), "tagCreate") {
		t.Errorf("an existing tag was created again: %v", f.writes())
	}
}

func TestMistagCommitFailureIsReportedNotFatal(t *testing.T) {
	scenes := []stash.Scene{scene("20", "/data/a.mp4", 1<<30)}
	f, c := newFakeStash(t, scenes...)
	f.failOn["bulkSceneUpdate"] = "boom"
	l := newLedger(t)
	seedMistagGroup(t, l, "sig-mistag", "x", scenes...)

	rep, err := Apply(t.Context(), c, l, Options{Commit: true, BackupDir: t.TempDir()})
	if err != nil {
		t.Fatalf("Apply should not fail the whole run over one mistag group: %v", err)
	}
	if len(rep.Mistags) != 1 || rep.Mistags[0].Err == "" {
		t.Fatalf("Mistags = %+v, want an error recorded", rep.Mistags)
	}
	tagged, failed := rep.MistagCounts()
	if tagged != 0 || failed != 1 {
		t.Errorf("MistagCounts() = %d, %d, want 0, 1", tagged, failed)
	}
}

func TestPlannedGroupsIncludesPartialAlongsideCertain(t *testing.T) {
	certainScenes := []stash.Scene{scene("10", "/data/keep/best.mp4", 4<<30), scene("11", "/data/tmp/worse.mp4", 2<<30)}
	partialScenes := []stash.Scene{scene("30", "/data/keep/complete.mp4", 3<<30), scene("31", "/data/tmp/clip.mp4", 1<<30)}
	all := append(append([]stash.Scene{}, certainScenes...), partialScenes...)
	_, c := newFakeStash(t, all...)
	l := newLedger(t)

	// Both groups have to arrive in the same ReplaceGroups call: it
	// tombstones any candidate_group an earlier run left out.
	ctx := t.Context()
	runID, err := l.BeginRun(ctx, "full", "")
	if err != nil {
		t.Fatalf("BeginRun: %v", err)
	}
	if err := l.UpsertScenes(ctx, runID, all); err != nil {
		t.Fatalf("UpsertScenes: %v", err)
	}
	if err := l.ReplaceGroups(ctx, runID, []ledger.Group{
		{Signature: sig1, SceneIDs: []string{"10", "11"}, Verdict: ledger.VerdictCertain, Reason: "x"},
		{Signature: sigPartial, SceneIDs: []string{"30", "31"}, Verdict: ledger.VerdictPartial, Reason: "x",
			Evidence: []ledger.Evidence{{Generator: "canonical_duration", Kind: "canonical_duration",
				Detail: "30: stash-box: 1800s actual vs 1800s canonical (match)"}}},
	}); err != nil {
		t.Fatalf("ReplaceGroups: %v", err)
	}
	if err := l.SetChoice(ctx, sig1, "10", []string{"11"}, nil); err != nil {
		t.Fatalf("SetChoice (certain): %v", err)
	}
	if err := l.SetChoice(ctx, sigPartial, "30", []string{"31"}, nil); err != nil {
		t.Fatalf("SetChoice (partial): %v", err)
	}

	rep, err := Apply(t.Context(), c, l, Options{Commit: true, BackupDir: t.TempDir()})
	if err != nil {
		t.Fatalf("Apply: %v", err)
	}
	if len(rep.Groups) != 2 {
		t.Fatalf("Groups = %+v, want both the certain and the partial group processed", rep.Groups)
	}
	assertVerdict(t, l, sig1, ledger.VerdictQuarantined)
	assertVerdict(t, l, sigPartial, ledger.VerdictQuarantined)
}

// withOshash gives the scene's one file an oshash, the way a scanned file
// carries one — what the group's signature is built from.
func withOshash(h string) func(*stash.Scene) {
	return func(sc *stash.Scene) {
		sc.Files[0].Fingerprints = append(sc.Files[0].Fingerprints, stash.Fingerprint{Type: "oshash", Value: h})
	}
}

// A file replaced in place keeps its path, so the path check passes — but it
// is not the file the group was judged on, and the signature says so.
func TestAFileReplacedInPlaceIsSkipped(t *testing.T) {
	scenes := []stash.Scene{
		scene("10", "/data/keep/best.mp4", 4<<30, withOshash("aaaaaaaaaaaaaaaa")),
		scene("11", "/data/tmp/clip.mp4", 2<<30, withOshash("bbbbbbbbbbbbbbbb")),
	}
	f, c := newFakeStash(t, scenes...)
	l := newLedger(t)
	const sig = "aaaaaaaaaaaaaaaa+bbbbbbbbbbbbbbbb"
	seedGroups(t, l, planned{sig, "10", scenes})

	replaced := scene("11", "/data/tmp/clip.mp4", 3<<30, withOshash("cccccccccccccccc"))
	f.scenes["11"] = replaced

	rep, err := Apply(t.Context(), c, l, Options{Commit: true, BackupDir: t.TempDir()})
	if err != nil {
		t.Fatalf("Apply: %v", err)
	}
	if len(rep.Groups) != 1 || !rep.Groups[0].Skipped ||
		!strings.Contains(rep.Groups[0].Reason, "not the files this group was judged on") {
		t.Fatalf("group = %+v, want it skipped for the changed fingerprint", rep.Groups)
	}
	if got := f.writes(); !slices.Equal(got, []string{"backupDatabase"}) {
		t.Errorf("writes = %v, want the backup alone", got)
	}
	assertVerdict(t, l, sig, ledger.VerdictCertain)
}

func TestFreshSignature(t *testing.T) {
	a := scene("10", "/data/a/clip.mp4", 1, withOshash("bbbb"))
	b := scene("11", "/data/b/clip.mp4", 1, withOshash("aaaa"))
	bare := scene("9", "/data/c/clip.mp4", 1)
	for _, tc := range []struct {
		name   string
		scenes []*stash.Scene
		stored string
		want   bool
	}{
		{"sorted oshashes", []*stash.Scene{&a, &b}, "aaaa+bbbb", true},
		{"a file without an oshash is named by its scene", []*stash.Scene{&a, &bare}, "bbbb+scene:9", true},
		{"identical files repeat the token", []*stash.Scene{&a, &a}, "bbbb+bbbb", true},
		{"a different file", []*stash.Scene{&a, &b}, "aaaa+cccc", false},
		{"a member missing", []*stash.Scene{&a}, "aaaa+bbbb", false},
	} {
		if got := signatureMatches(tc.stored, tc.scenes); got != tc.want {
			t.Errorf("%s: signatureMatches(%q) = %v, want %v", tc.name, tc.stored, got, tc.want)
		}
	}
}

// A stored keeper that is not one of the group's scenes makes every member a
// loser. When that scene is known to the ledger through another group, the
// fetch passes — and the group's own best copy is quarantined with the rest.
func TestAKeeperFromOutsideTheGroupIsRefused(t *testing.T) {
	scenes := []stash.Scene{
		scene("10", "/data/a/keep.mp4", 4<<30),
		scene("11", "/data/a/clip.mp4", 2<<30),
		scene("20", "/data/b/keep2.mp4", 4<<30),
		scene("21", "/data/b/other.mp4", 1<<30),
	}
	f, c := newFakeStash(t, scenes...)
	l := newLedger(t)
	seedGroups(t, l, planned{sigA, "10", scenes[:2]}, planned{sigB, "20", scenes[2:]})
	if err := l.SetChoice(t.Context(), sigB, "10", []string{"20", "21"}, nil); err != nil {
		t.Fatalf("SetChoice: %v", err)
	}

	rep, err := Apply(t.Context(), c, l, Options{Commit: true, BackupDir: t.TempDir()})
	if err != nil {
		t.Fatalf("Apply: %v", err)
	}
	if len(rep.Groups) != 2 || !rep.Groups[0].Done {
		t.Fatalf("groups = %+v, want the sound group applied", rep.Groups)
	}
	if g := rep.Groups[1]; !g.Skipped || !strings.Contains(g.Reason, "keeper 10 is not one of this group's scenes") {
		t.Fatalf("group = %+v, want it refused for its foreign keeper", g)
	}
	for _, id := range []string{"20", "21"} {
		if sc, _ := f.scene(id); strings.HasPrefix(sc.Files[0].Path, DefaultQuarantineDir) || len(sc.Tags) != 0 {
			t.Errorf("scene %s was touched: %+v", id, sc)
		}
	}
	assertVerdict(t, l, sigB, ledger.VerdictCertain)
}

// seedPartialGroup writes a `partial` group the way rejudge leaves one: a
// canonical_duration row per scene, ending in the class it was given.
func seedPartialGroup(t *testing.T, l *ledger.Ledger, keeper string, scenes []stash.Scene, details ...string) {
	t.Helper()
	ctx := t.Context()
	runID, err := l.BeginRun(ctx, "full", "")
	if err != nil {
		t.Fatalf("BeginRun: %v", err)
	}
	if err := l.UpsertScenes(ctx, runID, scenes); err != nil {
		t.Fatalf("UpsertScenes: %v", err)
	}
	g := ledger.Group{Signature: sigPartial, Verdict: ledger.VerdictPartial, Reason: "one copy is shorter than canonical"}
	for _, sc := range scenes {
		g.SceneIDs = append(g.SceneIDs, sc.ID)
	}
	for _, d := range details {
		g.Evidence = append(g.Evidence, ledger.Evidence{Generator: "canonical_duration", Kind: "canonical_duration", Detail: d})
	}
	if err := l.ReplaceGroups(ctx, runID, []ledger.Group{g}); err != nil {
		t.Fatalf("ReplaceGroups: %v", err)
	}
	var losers []string
	for _, id := range g.SceneIDs {
		if id != keeper {
			losers = append(losers, id)
		}
	}
	if err := l.SetChoice(ctx, sigPartial, keeper, losers, nil); err != nil {
		t.Fatalf("SetChoice: %v", err)
	}
}

// In a `partial` group only a copy that matches the canonical runtime may be
// kept. Plan restricts its choice to those; apply does not take its word.
func TestAPartialGroupKeepsOnlyACompleteCopy(t *testing.T) {
	details := []string{
		"30: stash-box: 1800s actual vs 1800s canonical (match)",
		"31: stash-box: 600s actual vs 1800s canonical (shorter)",
	}
	for _, tc := range []struct {
		name    string
		keeper  string
		details []string
		reason  string
	}{
		{"the complete copy", "30", details, ""},
		{"the clip", "31", details, "keeper 31 is not a complete copy"},
		{"no complete copy recorded", "30", nil, "no scene in it is recorded as a complete copy"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// The clip is the bigger file: quality rules alone would keep it.
			scenes := []stash.Scene{
				scene("30", "/data/keep/complete.mp4", 1<<30),
				scene("31", "/data/tmp/clip.mp4", 3<<30),
			}
			f, c := newFakeStash(t, scenes...)
			l := newLedger(t)
			seedPartialGroup(t, l, tc.keeper, scenes, tc.details...)

			rep, err := Apply(t.Context(), c, l, Options{Commit: true, BackupDir: t.TempDir()})
			if err != nil {
				t.Fatalf("Apply: %v", err)
			}
			g := rep.Groups[0]
			if tc.reason == "" {
				if !g.Done {
					t.Fatalf("group = %+v, want it applied", g)
				}
				return
			}
			if !g.Skipped || !strings.Contains(g.Reason, tc.reason) {
				t.Fatalf("group = %+v, want it refused: %s", g, tc.reason)
			}
			if got := f.writes(); !slices.Equal(got, []string{"backupDatabase"}) {
				t.Errorf("writes = %v, want the backup alone", got)
			}
			assertVerdict(t, l, sigPartial, ledger.VerdictPartial)
		})
	}
}

func tagIDsOn(sc stash.Scene) []string {
	ids := make([]string, 0, len(sc.Tags))
	for _, t := range sc.Tags {
		ids = append(ids, t.ID)
	}
	return ids
}

// tag() runs before MoveFiles, so a group whose move failed is retried with
// its loser already tagged — and the union used to carry every loser tag onto
// the keeper, the quarantine tag included: the very tag searched for in Stash
// to find what may be deleted.
func TestARetriedGroupDoesNotTagItsKeeper(t *testing.T) {
	keeper := scene("10", "/data/keep/best.mp4", 4<<30)
	loser := scene("11", "/data/tmp/worse.mp4", 2<<30)
	loser.Tags = []stash.Tag{{ID: "genre-1", Name: "Some Genre"}}
	scenes := []stash.Scene{keeper, loser}
	f, c := newFakeStash(t, scenes...)
	l := newLedger(t)
	seedGroups(t, l, planned{sig1, "10", scenes})

	f.failOn["moveFiles"] = "destination is not inside a library path"
	if _, err := Apply(t.Context(), c, l, Options{Commit: true, BackupDir: t.TempDir()}); err != nil {
		t.Fatalf("first Apply: %v", err)
	}
	if stuck, _ := f.scene("11"); !slices.Contains(tagIDsOn(stuck), "tag-1") {
		t.Fatalf("fixture: the loser should be tagged and unmoved after the failed move: %+v", stuck)
	}
	f.mu.Lock()
	delete(f.failOn, "moveFiles")
	f.mu.Unlock()
	// Apply now puts such a group on record, and it is retried after an undo,
	// which takes the tag off. A ledger written before that still holds it as
	// `certain`, tag and all, which is the state this test is about.
	if err := l.SetOutcome(t.Context(), sig1, ledger.VerdictCertain, 0); err != nil {
		t.Fatalf("SetOutcome: %v", err)
	}

	rep, err := Apply(t.Context(), c, l, Options{Commit: true, BackupDir: t.TempDir()})
	if err != nil {
		t.Fatalf("second Apply: %v", err)
	}
	if !rep.Groups[0].Done {
		t.Fatalf("group = %+v, want the retry to go through", rep.Groups[0])
	}
	kept, _ := f.scene("10")
	if got := tagIDsOn(kept); !slices.Equal(got, []string{"genre-1"}) {
		t.Errorf("keeper tags = %v, want the loser's genre tag and never the quarantine tag", got)
	}
	if got := rep.Groups[0].Union.After.TagIDs; slices.Contains(got, "tag-1") {
		t.Errorf("the union's logged after-state holds the quarantine tag: %v", got)
	}
}

// Neither of custodian's own tags travels: a loser that sat in a `mistag`
// group says nothing about the keeper's metadata.
func TestTheUnionCarriesNeitherOfCustodiansTags(t *testing.T) {
	keeper := scene("10", "/data/keep/best.mp4", 4<<30)
	loser := scene("11", "/data/tmp/worse.mp4", 2<<30)
	loser.Tags = []stash.Tag{
		{ID: "q-1", Name: "_Custodian_Quarantine"}, // Stash tag names are case-insensitive
		{ID: "m-1", Name: DefaultMistagTag},
	}
	scenes := []stash.Scene{keeper, loser}
	f, c := newFakeStash(t, scenes...)
	l := newLedger(t)
	seedGroups(t, l, planned{sig1, "10", scenes})

	rep, err := Apply(t.Context(), c, l, Options{Commit: true, BackupDir: t.TempDir()})
	if err != nil {
		t.Fatalf("Apply: %v", err)
	}
	if slices.Contains(f.writes(), "sceneUpdate") {
		t.Errorf("writes = %v, want no union at all — the loser had nothing else to give", f.writes())
	}
	if kept, _ := f.scene("10"); len(kept.Tags) != 0 {
		t.Errorf("keeper tags = %+v, want none", kept.Tags)
	}
	if !rep.Groups[0].Done {
		t.Errorf("group = %+v", rep.Groups[0])
	}
}

// A keeper that already carries the quarantine tag — an earlier run leaked it,
// or the scene is a loser of another group — has it taken off, before the
// union so the logged before-state does not hold it, and undo cannot put it
// back.
func TestAKeeperCarryingTheQuarantineTagHasItRemoved(t *testing.T) {
	for _, commit := range []bool{true, false} {
		keeper := scene("10", "/data/keep/best.mp4", 4<<30)
		keeper.Tags = []stash.Tag{{ID: "genre-1", Name: "Some Genre"}, {ID: "tag-1", Name: DefaultTag}}
		loser := scene("11", "/data/tmp/worse.mp4", 2<<30)
		loser.Tags = []stash.Tag{{ID: "genre-2", Name: "Another Genre"}}
		scenes := []stash.Scene{keeper, loser}
		f, c := newFakeStash(t, scenes...)
		l := newLedger(t)
		seedGroups(t, l, planned{sig1, "10", scenes})

		rep, err := Apply(t.Context(), c, l, Options{Commit: commit, BackupDir: t.TempDir()})
		if err != nil {
			t.Fatalf("commit=%v: Apply: %v", commit, err)
		}
		g := rep.Groups[0]
		if !g.Done || !containsSubstring(g.Notes, "keeper 10 carries "+DefaultTag) {
			t.Fatalf("commit=%v: group = %+v, want it done and the removal noted", commit, g)
		}
		if got := g.Union.Before.TagIDs; !slices.Equal(got, []string{"genre-1"}) {
			t.Errorf("commit=%v: union before-state tags = %v, want the quarantine tag left out so undo never restores it", commit, got)
		}
		if !commit {
			if len(f.writes()) != 0 {
				t.Errorf("a dry run wrote: %v", f.writes())
			}
			continue
		}
		rm := f.input(t, "bulkSceneUpdate", 0)["input"].(map[string]any)
		if ids := toStrings(rm["ids"]); !slices.Equal(ids, []string{"10"}) || rm["tag_ids"].(map[string]any)["mode"] != "REMOVE" {
			t.Errorf("first bulkSceneUpdate = %v, want the tag REMOVEd from the keeper", rm)
		}
		kept, _ := f.scene("10")
		if got := tagIDsOn(kept); !slices.Equal(got, []string{"genre-1", "genre-2"}) {
			t.Errorf("keeper tags = %v, want its own and the loser's, without the quarantine tag", got)
		}
		if kinds := mutationKinds(t, l); !slices.Equal(kinds, []string{"backup", "untag", "union", "tag", "move"}) {
			t.Errorf("mutation log = %v", kinds)
		}

		if _, err := Undo(t.Context(), c, l, UndoOptions{Signature: sig1, Commit: true}); err != nil {
			t.Fatalf("Undo: %v", err)
		}
		if kept, _ := f.scene("10"); !slices.Equal(tagIDsOn(kept), []string{"genre-1"}) {
			t.Errorf("keeper tags after undo = %v, want its own genre tag only", tagIDsOn(kept))
		}
	}
}

// losersTo lists where every loser of a report was sent, in order.
func losersTo(rep Report) []string {
	var tos []string
	for _, g := range rep.Groups {
		for _, l := range g.Losers {
			tos = append(tos, l.To)
		}
	}
	return tos
}

// The quarantine directory is flat and sidecars are matched by stem, so
// clip.mp4 and clip.mkv side by side would each read the other's captions as
// its own. Unique per basename was not unique enough.
func TestQuarantineNamesAreUniquePerStem(t *testing.T) {
	scenes := []stash.Scene{
		scene("10", "/data/a/keep.mp4", 4<<30),
		scene("11", "/data/a/clip.mp4", 2<<30),
		scene("20", "/data/b/keep2.mp4", 4<<30),
		scene("21", "/data/b/Clip.MKV", 1<<30),
	}
	_, c := newFakeStash(t, scenes...)
	l := newLedger(t)
	seedGroups(t, l, planned{sigA, "10", scenes[:2]}, planned{sigB, "20", scenes[2:]})

	rep, err := Apply(t.Context(), c, l, Options{Commit: true, BackupDir: t.TempDir()})
	if err != nil {
		t.Fatalf("Apply: %v", err)
	}
	want := []string{"/data/_quarantine/clip.mp4", "/data/_quarantine/Clip_21.MKV"}
	if got := losersTo(rep); !slices.Equal(got, want) {
		t.Errorf("quarantine paths = %v, want %v", got, want)
	}
}

// What an earlier run put in quarantine is still there when the next one
// names its files. The names it had claimed used to be forgotten with it.
func TestQuarantineNamesAvoidWhatEarlierRunsUsed(t *testing.T) {
	scenes := []stash.Scene{
		scene("10", "/data/a/keep.mp4", 4<<30),
		scene("11", "/data/a/clip.mp4", 2<<30),
		scene("20", "/data/b/keep2.mp4", 4<<30),
		scene("21", "/data/b/clip.mkv", 1<<30),
	}
	_, c := newFakeStash(t, scenes...)
	l := newLedger(t)
	seedGroups(t, l, planned{sigA, "10", scenes[:2]}, planned{sigB, "20", scenes[2:]})

	first, err := Apply(t.Context(), c, l, Options{Commit: true, BackupDir: t.TempDir(), Limit: 1})
	if err != nil {
		t.Fatalf("first Apply: %v", err)
	}
	if got := losersTo(first); !slices.Equal(got, []string{"/data/_quarantine/clip.mp4"}) {
		t.Fatalf("first run's quarantine paths = %v", got)
	}

	// A dry run has to give the same answer a commit would.
	for _, commit := range []bool{false, true} {
		second, err := Apply(t.Context(), c, l, Options{Commit: commit, BackupDir: t.TempDir()})
		if err != nil {
			t.Fatalf("second Apply (commit=%v): %v", commit, err)
		}
		if got := losersTo(second); !slices.Equal(got, []string{"/data/_quarantine/clip_21.mkv"}) {
			t.Errorf("commit=%v: second run's quarantine paths = %v, want the stem the first run took avoided", commit, got)
		}
	}
}

// A file the ledger shows inside the quarantine directory is in the way too,
// whoever put it there.
func TestQuarantineNamesAvoidFilesTheLedgerShowsInQuarantine(t *testing.T) {
	f, c, l := twoSceneGroup(t) // the loser is /data/tmp/worse.mp4
	ctx := t.Context()
	foreign := scene("30", "/data/_quarantine/WORSE.avi", 1<<20)
	f.mu.Lock()
	f.scenes["30"] = foreign
	f.mu.Unlock()
	runID, err := l.BeginRun(ctx, "incremental", "")
	if err != nil {
		t.Fatalf("BeginRun: %v", err)
	}
	if err := l.UpsertScenes(ctx, runID, []stash.Scene{foreign}); err != nil {
		t.Fatalf("UpsertScenes: %v", err)
	}

	rep, err := Apply(ctx, c, l, Options{})
	if err != nil {
		t.Fatalf("Apply: %v", err)
	}
	if got := losersTo(rep); !slices.Equal(got, []string{"/data/_quarantine/worse_11.mp4"}) {
		t.Errorf("quarantine paths = %v", got)
	}
}

func TestQuarantineNames(t *testing.T) {
	n := newQuarantineNames()
	n.claim("Taken.mp4")
	n.claim("twice.mp4")
	n.claim("twice_7.mp4")
	for _, tc := range []struct{ basename, id, want string }{
		{"free.mp4", "1", "free.mp4"},
		{"free.mp4", "2", "free_2.mp4"},
		{"FREE.mkv", "3", "FREE_3.mkv"},         // stems compare without case: SMB and macOS shares do
		{"taken.srt.mp4", "4", "taken.srt.mp4"}, // a longer stem is another stem
		{"taken.mkv", "5", "taken_5.mkv"},
		{"twice.mkv", "7", "twice_7_2.mkv"}, // the suffixed name is taken as well
		{"twice.avi", "7", "twice_7_3.avi"},
		{"noext", "8", "noext"},
		{"noext", "9", "noext_9"},
	} {
		if got := n.name(tc.basename, tc.id); got != tc.want {
			t.Errorf("name(%q, %q) = %q, want %q", tc.basename, tc.id, got, tc.want)
		}
	}
}

func TestOnlyAndNoMistagLimitTheTagging(t *testing.T) {
	_, c := newFakeStash(t, scene("1", "/data/a.mp4", 1), scene("2", "/data/b.mp4", 1), scene("3", "/data/c.mp4", 1), scene("4", "/data/d.mp4", 1))
	l := newLedger(t)
	run, err := l.BeginRun(t.Context(), "scan", "")
	if err != nil {
		t.Fatal(err)
	}
	if err := l.ReplaceGroups(t.Context(), run, []ledger.Group{
		{Signature: "a+b", SceneIDs: []string{"1", "2"}, Verdict: ledger.VerdictMistag},
		{Signature: "c+d", SceneIDs: []string{"3", "4"}, Verdict: ledger.VerdictMistag},
	}); err != nil {
		t.Fatal(err)
	}
	for name, tc := range map[string]struct {
		opts Options
		want int
	}{
		"all":                 {Options{}, 2},
		"none":                {Options{NoMistag: true}, 0},
		"one by name":         {Options{Only: map[string]bool{"c+d": true}}, 1},
		"one by name, capped": {Options{Only: map[string]bool{"c+d": true}, Limit: 1}, 1},
	} {
		rep, err := Apply(t.Context(), c, l, tc.opts)
		if err != nil || len(rep.Mistags) != tc.want {
			t.Errorf("%s: %d groups to tag, %v; want %d", name, len(rep.Mistags), err, tc.want)
		}
	}
}
