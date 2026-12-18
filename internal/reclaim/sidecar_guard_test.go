package reclaim

import (
	"context"
	"errors"
	"fmt"
	"path"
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

// countOf counts one operation among the fake's writes.
func countOf(writes []string, op string) int {
	n := 0
	for _, w := range writes {
		if w == op {
			n++
		}
	}
	return n
}

// applyGroups seeds n planned two-scene groups — keeper 10k, loser 10k+1 in
// its own folder — and returns the loser paths in group order.
func applyGroups(t *testing.T, n int) (*fakeStash, *stash.Client, *ledger.Ledger, []string) {
	t.Helper()
	var all []stash.Scene
	var groups []planned
	var losers []string
	for i := 1; i <= n; i++ {
		keeper, loser := fmt.Sprint(i*10), fmt.Sprint(i*10+1)
		loserPath := fmt.Sprintf("/data/tmp%d/clip.mp4", i)
		scenes := []stash.Scene{
			scene(keeper, fmt.Sprintf("/data/keep%d/best.mp4", i), 4<<30),
			scene(loser, loserPath, 2<<30),
		}
		all = append(all, scenes...)
		groups = append(groups, planned{sigN(i), keeper, scenes})
		losers = append(losers, loserPath)
	}
	f, c := newFakeStash(t, all...)
	l := newLedger(t)
	seedGroups(t, l, groups...)
	return f, c, l, losers
}

// A connection that drops after the first group fails every later listing the
// same way. Apply used to note each one and quarantine the video regardless,
// stranding every subtitle for the rest of the run.
func TestApplyStopsBeforeTheNextMoveWhenTheBackendGoesDown(t *testing.T) {
	f, c, l, losers := applyGroups(t, 3)
	mem := vfs.NewMem(losers...)
	mem.DownAfter = 1 // the first loser's listing is answered, nothing after it

	rep, err := Apply(t.Context(), c, l, Options{Commit: true, BackupDir: t.TempDir(), Sidecars: memMover(t, mem)})
	if !errors.Is(err, vfs.ErrBackendDown) {
		t.Fatalf("Apply error = %v, want ErrBackendDown", err)
	}
	if n := countOf(f.writes(), "moveFiles"); n != 1 {
		t.Fatalf("moveFiles was sent %d times, want 1 — nothing after the backend went down: %v", n, f.writes())
	}
	if n := countOf(f.writes(), "bulkSceneUpdate"); n != 1 {
		t.Errorf("%d scenes were tagged, want 1 — a video left alone is not tagged either: %v", n, f.writes())
	}
	if len(rep.Groups) != 2 || !rep.Groups[0].Done || rep.Groups[1].Done || len(rep.Groups[1].Errs) == 0 {
		t.Fatalf("groups = %+v, want one done, one stopped with an error, and the third never started", rep.Groups)
	}
	if rep.ChangesFile == "" {
		t.Error("the group that did get quarantined must still reach the changes JSON, or undo cannot find it")
	}
}

// One loser this machine cannot see is left exactly where it is — not tagged,
// not moved — and the run carries on.
func TestApplyLeavesALoserItCannotSeeWhereItIs(t *testing.T) {
	f, c, l, losers := applyGroups(t, 2)
	mem := vfs.NewMem(losers[1]) // the first group's loser is not there

	rep, err := Apply(t.Context(), c, l, Options{Commit: true, BackupDir: t.TempDir(), Sidecars: memMover(t, mem)})
	if err != nil {
		t.Fatalf("Apply: %v", err)
	}
	if n := countOf(f.writes(), "moveFiles"); n != 1 {
		t.Fatalf("moveFiles was sent %d times, want 1: %v", n, f.writes())
	}
	stuck, _ := f.scene("11")
	if stuck.Files[0].Path != losers[0] || len(stuck.Tags) != 0 {
		t.Errorf("the invisible loser was touched: %+v", stuck)
	}
	g := rep.Groups[0]
	if g.Done || !containsSubstring(g.Errs, "not visible") {
		t.Errorf("group = %+v, want it reported, not done", g)
	}
	if !rep.Groups[1].Done {
		t.Errorf("the second group should still have been quarantined: %+v", rep.Groups[1])
	}
	assertVerdict(t, l, sig1, ledger.VerdictCertain)
}

// Three in a row is the library not being there. The fourth group is never
// started, in a dry run as much as in a commit: the dry run is where the user
// should find this out.
func TestApplyStopsAfterThreeInvisibleLosersInARow(t *testing.T) {
	for _, commit := range []bool{true, false} {
		f, c, l, _ := applyGroups(t, 4)
		mem := vfs.NewMem() // nothing mounted

		rep, err := Apply(t.Context(), c, l, Options{Commit: commit, BackupDir: t.TempDir(), Sidecars: memMover(t, mem)})
		if !errors.Is(err, sidecar.ErrVideoNotVisible) {
			t.Fatalf("commit=%v: Apply error = %v, want ErrVideoNotVisible", commit, err)
		}
		if n := countOf(f.writes(), "moveFiles") + countOf(f.writes(), "bulkSceneUpdate"); n != 0 {
			t.Fatalf("commit=%v: writes = %v, want no tag and no move", commit, f.writes())
		}
		if len(rep.Groups) != sidecar.MaxNotVisibleInARow {
			t.Errorf("commit=%v: %d groups were started, want %d", commit, len(rep.Groups), sidecar.MaxNotVisibleInARow)
		}
	}
}

// The multifile shape quarantines files of one scene; the same guard holds.
func TestMultifileApplyLeavesAFileItCannotSeeWhereItIs(t *testing.T) {
	sc := twoFileScene()
	f, c := newFakeStash(t, sc)
	l := newLedger(t)
	seedMultifileGroup(t, l, sigMF, sc, "f10b")

	rep, err := Apply(t.Context(), c, l, Options{Commit: true, BackupDir: t.TempDir(), Sidecars: memMover(t, vfs.NewMem())})
	if err != nil {
		t.Fatalf("Apply: %v", err)
	}
	// Nor SetPrimaryFile: it is the group's first write, and this group is
	// not going ahead.
	if got := f.writes(); !slices.Equal(got, []string{"backupDatabase"}) {
		t.Fatalf("writes = %v, want the backup alone for a file this machine cannot see", got)
	}
	if mr := rep.Multifiles[0]; mr.Done || !containsSubstring(mr.Errs, "not visible") {
		t.Errorf("multifile group = %+v, want it reported, not done", mr)
	}
}

func TestMultifileApplyStopsWhenTheBackendIsDown(t *testing.T) {
	sc := twoFileScene()
	f, c := newFakeStash(t, sc)
	l := newLedger(t)
	seedMultifileGroup(t, l, sigMF, sc, "f10b")
	mem := vfs.NewMem("/data/keep/take1.mp4")
	mem.DownAfter = 1
	_, _ = mem.ReadDir(t.Context(), "/") // the one call it will answer

	_, err := Apply(t.Context(), c, l, Options{Commit: true, BackupDir: t.TempDir(), Sidecars: memMover(t, mem)})
	if !errors.Is(err, vfs.ErrBackendDown) {
		t.Fatalf("Apply error = %v, want ErrBackendDown", err)
	}
	if slices.Contains(f.writes(), "moveFiles") {
		t.Fatalf("writes = %v, want no moveFiles", f.writes())
	}
}

// pruneGroups seeds n groups quarantined 60 days ago, the way oldQuarantine
// seeds one.
func pruneGroups(t *testing.T, n int) (*fakeStash, *stash.Client, *ledger.Ledger, []string) {
	t.Helper()
	var all []stash.Scene
	var losers []string
	groups := map[string][]stash.Scene{}
	for i := 1; i <= n; i++ {
		keeper, loser := fmt.Sprint(i*10), fmt.Sprint(i*10+1)
		scenes := []stash.Scene{
			scene(keeper, fmt.Sprintf("/data/keep%d/best.mp4", i), 4<<30),
			scene(loser, fmt.Sprintf("/data/_quarantine/worse%d.mp4", i), 2<<30, withTag(DefaultTag)),
		}
		all = append(all, scenes...)
		groups[keeper] = scenes
		losers = append(losers, fmt.Sprintf("/mnt/lib/_quarantine/worse%d.mp4", i), fmt.Sprintf("/mnt/lib/keep%d/best.mp4", i))
	}
	f, c := newFakeStash(t, all...)
	l := newLedger(t)
	for i := 1; i <= n; i++ {
		keeper := fmt.Sprint(i * 10)
		quarantinedGroup(t, l, sigN(i), keeper, groups[keeper], 60*24*time.Hour)
	}
	return f, c, l, losers
}

// The worst form of the bug: prune deletes. Over a dead connection it noted
// "could not inspect sidecars" and deleted the video anyway, for every group
// left in the run.
func TestPruneStopsBeforeTheNextDeleteWhenTheBackendGoesDown(t *testing.T) {
	f, c, l, losers := pruneGroups(t, 3)
	mv, mem := newRetiringMover(t, losers...)
	mem.DownAfter = 2 // the first group's keeper and loser listings

	rep, err := Prune(t.Context(), c, l, PruneOptions{Commit: true, BackupDir: t.TempDir(), Sidecars: mv})
	if !errors.Is(err, vfs.ErrBackendDown) {
		t.Fatalf("Prune error = %v, want ErrBackendDown", err)
	}
	if got := f.writes(); !slices.Equal(got, []string{"backupDatabase", "sceneMerge", "deleteFiles"}) {
		t.Fatalf("writes = %v, want one merge and one delete — nothing after the backend went down", got)
	}
	if len(rep.Groups) != 2 || !rep.Groups[0].Done || rep.Groups[1].Done {
		t.Fatalf("groups = %+v, want one reclaimed, one stopped, and the third never started", rep.Groups)
	}
}

// A loser prune cannot see is not merged and not deleted: a merge cannot be
// undone, and the delete is what would orphan its subtitles.
func TestPruneLeavesALoserItCannotSeeAlone(t *testing.T) {
	f, c, l := oldQuarantine(t)
	mv, _ := newRetiringMover(t, "/mnt/lib/keep/best.mp4") // quarantine is not there

	rep, err := Prune(t.Context(), c, l, PruneOptions{Commit: true, BackupDir: t.TempDir(), Sidecars: mv})
	if err != nil {
		t.Fatalf("Prune: %v", err)
	}
	if got := f.writes(); !slices.Equal(got, []string{"backupDatabase"}) {
		t.Fatalf("writes = %v, want the backup only", got)
	}
	if g := rep.Groups[0]; g.Done || !containsSubstring(g.Errs, "not visible") {
		t.Errorf("group = %+v, want it reported, not done", g)
	}
	assertVerdict(t, l, sig1, ledger.VerdictQuarantined)
}

func TestPruneStopsAfterThreeInvisibleLosersInARow(t *testing.T) {
	f, c, l, _ := pruneGroups(t, 4)
	mv, _ := newRetiringMover(t) // nothing mounted

	rep, err := Prune(t.Context(), c, l, PruneOptions{Commit: true, BackupDir: t.TempDir(), Sidecars: mv})
	if !errors.Is(err, sidecar.ErrVideoNotVisible) {
		t.Fatalf("Prune error = %v, want ErrVideoNotVisible", err)
	}
	if got := f.writes(); !slices.Equal(got, []string{"backupDatabase"}) {
		t.Fatalf("writes = %v, want the backup only", got)
	}
	if len(rep.Groups) != sidecar.MaxNotVisibleInARow {
		t.Errorf("%d groups were started, want %d", len(rep.Groups), sidecar.MaxNotVisibleInARow)
	}
}

func TestMultifilePruneLeavesAFileItCannotSeeAlone(t *testing.T) {
	sc := twoFileScene()
	f, c, l, applyRep := multifileApplied(t, sc, "f10b")
	backdateRun(t, l, applyRep.RunID, 60*24*time.Hour)
	mv, _ := newRetiringMover(t, "/mnt/lib/keep/take2.mp4") // quarantine is not there

	rep, err := Prune(t.Context(), c, l, PruneOptions{Commit: true, BackupDir: t.TempDir(), Sidecars: mv})
	if err != nil {
		t.Fatalf("Prune: %v", err)
	}
	if slices.Contains(f.writes(), "deleteFiles") {
		t.Fatalf("writes = %v, want no deleteFiles for a file this machine cannot see", f.writes())
	}
	if g := rep.Groups[0]; g.Done || !containsSubstring(g.Errs, "not visible") {
		t.Errorf("group = %+v, want it reported, not done", g)
	}
	assertVerdict(t, l, sigMF, ledger.VerdictQuarantined)
}

// errDirFS fails the listing of one directory on an otherwise healthy backend.
type errDirFS struct {
	*vfs.Mem
	dir string
	err error
}

func (e *errDirFS) ReadDir(ctx context.Context, dir string) ([]vfs.Entry, error) {
	if dir == e.dir {
		return nil, e.err
	}
	return e.Mem.ReadDir(ctx, dir)
}

// The deliberate half of the old behaviour stays: "a subtitle is never worth
// losing the reclaim over" — one unreadable directory is noted and the loser
// is still quarantined.
func TestApplyStillQuarantinesALoserWhoseFolderCannotBeRead(t *testing.T) {
	f, c, l := twoSceneGroup(t)
	fs := &errDirFS{Mem: vfs.NewMem("/data/tmp/worse.mp4"), dir: "/data/tmp", err: errors.New("permission denied")}
	mp, err := pathmap.New(nil)
	if err != nil {
		t.Fatalf("pathmap.New: %v", err)
	}
	mv, err := sidecar.NewMover(fs, mp, nil)
	if err != nil {
		t.Fatalf("NewMover: %v", err)
	}

	rep, err := Apply(t.Context(), c, l, Options{Commit: true, BackupDir: t.TempDir(), Sidecars: mv})
	if err != nil {
		t.Fatalf("Apply: %v", err)
	}
	if !slices.Contains(f.writes(), "moveFiles") || !rep.Groups[0].Done {
		t.Fatalf("writes = %v, group = %+v — want the loser quarantined", f.writes(), rep.Groups[0])
	}
	if notes := rep.Groups[0].Losers[0].Notes; !containsSubstring(notes, "permission denied") {
		t.Errorf("Notes = %v, want the unreadable folder noted", notes)
	}
}

// Undo plans from quarantine. A video it cannot see there stays there, tag and
// all: moving it back alone would leave its subtitles in a directory the user
// is told they may delete by hand.
func TestUndoLeavesALoserItCannotSeeInQuarantine(t *testing.T) {
	f, c, l := twoSceneGroup(t)
	if _, err := Apply(t.Context(), c, l, Options{Commit: true, BackupDir: t.TempDir()}); err != nil {
		t.Fatalf("Apply: %v", err)
	}
	before := f.writes()

	rep, err := Undo(t.Context(), c, l, UndoOptions{Signature: sig1, Commit: true, Sidecars: memMover(t, vfs.NewMem())})
	if err != nil {
		t.Fatalf("Undo: %v", err)
	}
	after := f.writes()[len(before):]
	if slices.Contains(after, "moveFiles") || slices.Contains(after, "bulkSceneUpdate") {
		t.Fatalf("undo writes = %v, want neither the tag removed nor the file moved", after)
	}
	lr := rep.Groups[0].Losers[0]
	if lr.MovedBack || lr.Untagged || !containsSubstring(lr.Errs, "not visible") {
		t.Errorf("loser = %+v, want it reported and left alone", lr)
	}
	assertVerdict(t, l, sig1, ledger.VerdictQuarantined)
	if !strings.Contains(rep.String(), "not visible") {
		t.Errorf("the report does not say why:\n%s", rep.String())
	}
}

func TestUndoStopsWhenTheBackendIsDown(t *testing.T) {
	f, c, l, _ := applyGroups(t, 2)
	applied, err := Apply(t.Context(), c, l, Options{Commit: true, BackupDir: t.TempDir()})
	if err != nil {
		t.Fatalf("Apply: %v", err)
	}
	before := f.writes()
	mem := vfs.NewMem()
	mem.DownAfter = 1
	_, _ = mem.ReadDir(t.Context(), "/") // the one call it will answer

	rep, err := Undo(t.Context(), c, l, UndoOptions{RunID: applied.RunID, Commit: true, Sidecars: memMover(t, mem)})
	if !errors.Is(err, vfs.ErrBackendDown) {
		t.Fatalf("Undo error = %v, want ErrBackendDown", err)
	}
	if after := f.writes()[len(before):]; slices.Contains(after, "moveFiles") {
		t.Fatalf("undo writes = %v, want no moveFiles", after)
	}
	if len(rep.Groups) != 1 {
		t.Errorf("%d groups were started, want 1 — the run stops at the first", len(rep.Groups))
	}
}

func TestMultifileUndoStopsWhenTheBackendIsDown(t *testing.T) {
	f, c, l, _ := multifileApplied(t, twoFileScene(), "f10b")
	before := f.writes()
	mem := vfs.NewMem()
	mem.DownAfter = 1
	_, _ = mem.ReadDir(t.Context(), "/") // the one call it will answer

	rep, err := Undo(t.Context(), c, l, UndoOptions{Signature: sigMF, Commit: true, Sidecars: memMover(t, mem)})
	if !errors.Is(err, vfs.ErrBackendDown) {
		t.Fatalf("Undo error = %v, want ErrBackendDown", err)
	}
	if after := f.writes()[len(before):]; len(after) != 0 {
		t.Fatalf("undo writes = %v, want none — neither the file nor the primary", after)
	}
	if g := rep.Multifiles[0]; g.Done || g.PrimaryRestored || !containsSubstring(g.Errs, "left in quarantine") {
		t.Errorf("group = %+v, want it reported and left alone", g)
	}
	assertVerdict(t, l, sigMF, ledger.VerdictQuarantined)
}

// The union is the group's first write, and it used to go out before any
// loser had been looked at: a loser that then turned out not to be visible
// was left alone, with its metadata already on the keeper.
func TestApplyLeavesTheKeeperAloneWhenALoserCannotBeSeen(t *testing.T) {
	f, c, l := twoSceneGroup(t) // the loser's title is what the union would carry
	mem := vfs.NewMem("/data/keep/best.mp4")

	rep, err := Apply(t.Context(), c, l, Options{Commit: true, BackupDir: t.TempDir(), Sidecars: memMover(t, mem)})
	if err != nil {
		t.Fatalf("Apply: %v", err)
	}
	if got := f.writes(); !slices.Equal(got, []string{"backupDatabase"}) {
		t.Fatalf("writes = %v, want the backup alone — no union for a group that is not going ahead", got)
	}
	if kept, _ := f.scene("10"); kept.Title != "" {
		t.Errorf("the keeper took the loser's title %q", kept.Title)
	}
	if g := rep.Groups[0]; g.Done || !containsSubstring(g.Errs, "not visible") {
		t.Errorf("group = %+v, want it reported, not done", g)
	}
	if kinds := mutationKinds(t, l); !slices.Equal(kinds, []string{"backup"}) {
		t.Errorf("mutation log = %v, want the backup alone", kinds)
	}
}

// Every loser is looked at before the first of them moves: a group is one
// decision, and half of it quarantined is not a state anybody planned.
func TestApplyLooksAtEveryLoserBeforeItMovesTheFirst(t *testing.T) {
	scenes := []stash.Scene{
		scene("10", "/data/keep/best.mp4", 4<<30),
		scene("11", "/data/tmp1/clip.mp4", 2<<30),
		scene("12", "/data/tmp2/clip.mp4", 1<<30),
	}
	f, c := newFakeStash(t, scenes...)
	l := newLedger(t)
	seedGroups(t, l, planned{"scene:10+scene:11+scene:12", "10", scenes})
	mem := vfs.NewMem("/data/tmp1/clip.mp4") // the second loser is not there

	rep, err := Apply(t.Context(), c, l, Options{Commit: true, BackupDir: t.TempDir(), Sidecars: memMover(t, mem)})
	if err != nil {
		t.Fatalf("Apply: %v", err)
	}
	if got := f.writes(); !slices.Equal(got, []string{"backupDatabase"}) {
		t.Fatalf("writes = %v, want the backup alone", got)
	}
	if g := rep.Groups[0]; g.Done || !containsSubstring(g.Errs, "scene 12") {
		t.Errorf("group = %+v, want it to name the loser it could not see", g)
	}
}

// A keeper with no file gave prune no path to plan the losers' subtitles
// against, and no plan used to mean no look at the library either: the merge
// and the delete went ahead unchecked — deleting, here, the only copies left.
func TestPruneRefusesAKeeperWithNoFile(t *testing.T) {
	f, c, l := oldQuarantine(t)
	f.mu.Lock()
	emptied := f.scenes["10"]
	emptied.Files = nil
	f.scenes["10"] = emptied
	f.mu.Unlock()
	mv, _ := newRetiringMover(t) // nothing mounted: the look, had it happened, fails

	rep, err := Prune(t.Context(), c, l, PruneOptions{Commit: true, BackupDir: t.TempDir(), Sidecars: mv})
	if err != nil {
		t.Fatalf("Prune: %v", err)
	}
	if got := f.writes(); !slices.Equal(got, []string{"backupDatabase"}) {
		t.Fatalf("writes = %v, want the backup only", got)
	}
	if g := rep.Groups[0]; !g.Skipped || !strings.Contains(g.Reason, "keeper 10 has no file") {
		t.Errorf("group = %+v, want it refused for the keeper's missing file", g)
	}
	assertVerdict(t, l, sig1, ledger.VerdictQuarantined)
}

// The multifile shape of the same hole: the file the scene kept is gone, so
// what sits in quarantine is the last copy.
func TestMultifilePruneRefusesWhenTheKeptFileIsGone(t *testing.T) {
	f, c, l, applyRep := multifileApplied(t, twoFileScene(), "f10b")
	backdateRun(t, l, applyRep.RunID, 60*24*time.Hour)
	f.mu.Lock()
	sc := f.scenes["10"]
	sc.Files = []stash.File{*findFile(sc.Files, "f10a")} // only the quarantined one
	f.scenes["10"] = sc
	f.mu.Unlock()
	mv, _ := newRetiringMover(t)

	rep, err := Prune(t.Context(), c, l, PruneOptions{Commit: true, BackupDir: t.TempDir(), Sidecars: mv})
	if err != nil {
		t.Fatalf("Prune: %v", err)
	}
	if slices.Contains(f.writes(), "deleteFiles") {
		t.Fatalf("writes = %v, want no deleteFiles of the scene's last file", f.writes())
	}
	if g := rep.Groups[0]; !g.Skipped || !strings.Contains(g.Reason, "no file of this scene is left outside quarantine") {
		t.Errorf("group = %+v, want it refused", g)
	}
	assertVerdict(t, l, sigMF, ledger.VerdictQuarantined)
}

func TestPlanSidecarsRefusesWithoutAKeeperPath(t *testing.T) {
	mv, _ := newRetiringMover(t)
	p := &pruner{opts: PruneOptions{Sidecars: mv}}
	pg := PruneGroup{Losers: []PruneLoser{{SceneID: "11", Path: "/data/_quarantine/clip.mp4"}}}
	if _, err := p.planSidecars(t.Context(), "", &pg); err == nil {
		t.Fatal("planSidecars with no keeper path returned no error: that reads as “nothing to settle”")
	}
}

// stashMovesFS is a library whose videos leave their folder once the fake
// Stash has moved them, as a real moveFiles does.
type stashMovesFS struct {
	*vfs.Mem
	f     *fakeStash
	order []string // the videos, in the order moveFiles takes them
}

func (s *stashMovesFS) ReadDir(ctx context.Context, dir string) ([]vfs.Entry, error) {
	entries, err := s.Mem.ReadDir(ctx, dir)
	s.f.mu.Lock()
	moved := s.f.seen["moveFiles"]
	s.f.mu.Unlock()
	gone := map[string]bool{}
	for _, v := range s.order[:min(moved, len(s.order))] {
		gone[path.Base(v)] = true
	}
	return slices.DeleteFunc(entries, func(e vfs.Entry) bool { return gone[e.Name] }), err
}

// Two losers with one stem in one folder share a subtitle while both are
// there; once the first has moved it is the second's, and goes with it.
func TestApplyMovesTheSubtitleOfTwoSameStemLosers(t *testing.T) {
	scenes := []stash.Scene{
		scene("10", "/data/keep/best.mp4", 4<<30),
		scene("11", "/data/tmp/Foo.mp4", 2<<30),
		scene("12", "/data/tmp/Foo.mkv", 1<<30),
	}
	f, c := newFakeStash(t, scenes...)
	l := newLedger(t)
	seedGroups(t, l, planned{"scene:10+scene:11+scene:12", "10", scenes})
	mem := vfs.NewMem("/data/keep/best.mp4", "/data/tmp/Foo.mp4", "/data/tmp/Foo.mkv", "/data/tmp/Foo.en.srt")
	fs := &stashMovesFS{Mem: mem, f: f, order: []string{"/data/tmp/Foo.mp4", "/data/tmp/Foo.mkv"}}
	mp, err := pathmap.New(nil)
	if err != nil {
		t.Fatal(err)
	}
	mv, err := sidecar.NewMover(fs, mp, nil)
	if err != nil {
		t.Fatal(err)
	}

	if _, err := Apply(t.Context(), c, l, Options{Commit: true, BackupDir: t.TempDir(), Sidecars: mv}); err != nil {
		t.Fatalf("Apply: %v", err)
	}
	if mem.Files["/data/tmp/Foo.en.srt"] {
		t.Errorf("the subtitle stayed behind in /data/tmp: %v", mem.Files)
	}
}

func TestApplyDryRunSaysWhereASubtitleSharedByTwoLosersGoes(t *testing.T) {
	scenes := []stash.Scene{
		scene("10", "/data/keep/best.mp4", 4<<30),
		scene("11", "/data/tmp/Foo.mp4", 2<<30),
		scene("12", "/data/tmp/Foo.mkv", 1<<30),
	}
	_, c := newFakeStash(t, scenes...)
	l := newLedger(t)
	seedGroups(t, l, planned{"scene:10+scene:11+scene:12", "10", scenes})
	mv := memMover(t, vfs.NewMem("/data/keep/best.mp4", "/data/tmp/Foo.mp4", "/data/tmp/Foo.mkv", "/data/tmp/Foo.en.srt"))
	rep, err := Apply(t.Context(), c, l, Options{Sidecars: mv})
	if err != nil {
		t.Fatalf("Apply: %v", err)
	}
	var notes []string
	for _, lr := range rep.Groups[0].Losers {
		notes = append(notes, lr.Notes...)
	}
	if !containsSubstring(notes, "moves with whichever of them goes last") {
		t.Errorf("notes = %v, want the shared subtitle explained", notes)
	}
}
