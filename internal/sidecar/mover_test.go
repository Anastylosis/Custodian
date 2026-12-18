package sidecar

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/Anastylosis/Custodian/internal/pathmap"
	"github.com/Anastylosis/Custodian/internal/vfs"
)

func newTestMover(t *testing.T, fs vfs.FS, rules []pathmap.Rule) *Mover {
	t.Helper()
	mp, err := pathmap.New(rules)
	if err != nil {
		t.Fatalf("pathmap.New: %v", err)
	}
	mv, err := NewMover(fs, mp, nil)
	if err != nil {
		t.Fatalf("NewMover: %v", err)
	}
	return mv
}

// The end-to-end shape of the bug this feature fixes: organize moves a video
// out of tmp2/ into a performer folder, and the subtitle must follow.
func TestMover_MovesSidecarWithVideo(t *testing.T) {
	fs := vfs.NewMem(
		"/mnt/lib/tmp2/clip_1080p.mp4",
		"/mnt/lib/tmp2/clip_1080p.en.srt",
		"/mnt/lib/tmp2/clip_1080p.es.srt",
		"/mnt/lib/tmp2/unrelated.mp4",
	)
	mv := newTestMover(t, fs, []pathmap.Rule{{StashPrefix: "/data", LocalPrefix: "/mnt/lib"}})
	ctx := context.Background()

	moves, err := mv.Plan(ctx, "/data/tmp2/clip_1080p.mp4", "/data/River Stone/2024_Clip_4k.mp4")
	if err != nil {
		t.Fatalf("Plan: %v", err)
	}
	if len(moves) != 2 {
		t.Fatalf("Plan returned %d moves, want 2: %+v", len(moves), moves)
	}
	if moves[0].DstStash != "/data/River Stone/2024_Clip_4k.en.srt" {
		t.Errorf("unexpected destination: %q", moves[0].DstStash)
	}

	res := mv.Apply(ctx, moves)
	if len(res.Moved) != 2 || len(res.Failed) != 0 || len(res.Skipped) != 0 {
		t.Fatalf("Apply = moved:%d skipped:%d failed:%d",
			len(res.Moved), len(res.Skipped), len(res.Failed))
	}
	for _, want := range []string{
		"/mnt/lib/River Stone/2024_Clip_4k.en.srt",
		"/mnt/lib/River Stone/2024_Clip_4k.es.srt",
	} {
		if !fs.Files[want] {
			t.Errorf("expected %q to exist after apply. Have:\n%s", want, fs)
		}
	}
	if fs.Files["/mnt/lib/tmp2/clip_1080p.en.srt"] {
		t.Error("source sidecar still present after move")
	}
}

// A rename in place keeps the language suffix, which is what allows a scene to
// carry en + es tracks simultaneously.
func TestMover_RenameInPlacePreservesLanguages(t *testing.T) {
	fs := vfs.NewMem(
		"/lib/a/old.mp4",
		"/lib/a/old.en.srt",
		"/lib/a/old.zh.srt",
	)
	mv := newTestMover(t, fs, []pathmap.Rule{{StashPrefix: "/data", LocalPrefix: "/lib"}})
	ctx := context.Background()

	moves, err := mv.Plan(ctx, "/data/a/old.mp4", "/data/a/new.mp4")
	if err != nil {
		t.Fatalf("Plan: %v", err)
	}
	res := mv.Apply(ctx, moves)
	if len(res.Moved) != 2 {
		t.Fatalf("moved %d, want 2 (%+v)", len(res.Moved), res)
	}
	for _, want := range []string{"/lib/a/new.en.srt", "/lib/a/new.zh.srt"} {
		if !fs.Files[want] {
			t.Errorf("missing %q after rename. Have:\n%s", want, fs)
		}
	}
}

// Never clobber: an occupied destination is skipped, not overwritten.
func TestMover_SkipsRatherThanOverwrites(t *testing.T) {
	fs := vfs.NewMem(
		"/lib/a/old.mp4",
		"/lib/a/old.srt",
		"/lib/b/new.srt", // already occupied
	)
	mv := newTestMover(t, fs, []pathmap.Rule{{StashPrefix: "/data", LocalPrefix: "/lib"}})
	ctx := context.Background()

	moves, err := mv.Plan(ctx, "/data/a/old.mp4", "/data/b/new.mp4")
	if err != nil {
		t.Fatalf("Plan: %v", err)
	}
	res := mv.Apply(ctx, moves)
	if len(res.Skipped) != 1 || len(res.Moved) != 0 {
		t.Fatalf("want 1 skip and 0 moves, got %+v", res)
	}
	if !fs.Files["/lib/a/old.srt"] {
		t.Error("source should be left untouched when the destination is occupied")
	}
}

// A failing sidecar is reported, and does not prevent the others from moving.
func TestMover_FailureIsIsolated(t *testing.T) {
	fs := vfs.NewMem(
		"/lib/a/old.mp4",
		"/lib/a/old.en.srt",
		"/lib/a/old.es.srt",
	)
	boom := errors.New("permission denied")
	fs.FailRename["/lib/a/old.en.srt"] = boom

	mv := newTestMover(t, fs, []pathmap.Rule{{StashPrefix: "/data", LocalPrefix: "/lib"}})
	ctx := context.Background()

	moves, err := mv.Plan(ctx, "/data/a/old.mp4", "/data/a/new.mp4")
	if err != nil {
		t.Fatalf("Plan: %v", err)
	}
	res := mv.Apply(ctx, moves)
	if len(res.Failed) != 1 || len(res.Moved) != 1 {
		t.Fatalf("want 1 failure and 1 move, got %+v", res)
	}
	if !errors.Is(res.Failed[0].Err, boom) {
		t.Errorf("failure lost its cause: %v", res.Failed[0].Err)
	}
	if !fs.Files["/lib/a/new.es.srt"] {
		t.Error("the healthy sidecar should still have moved")
	}
}

// A nil Mover is the "sidecars disabled" configuration and must be inert.
func TestMover_NilIsInert(t *testing.T) {
	var mv *Mover
	moves, err := mv.Plan(context.Background(), "/data/a.mp4", "/data/b.mp4")
	if err != nil || moves != nil {
		t.Fatalf("nil Mover Plan = (%v, %v), want (nil, nil)", moves, err)
	}
	if res := mv.Apply(context.Background(), nil); res.Total() != 0 {
		t.Errorf("nil Mover Apply did something: %+v", res)
	}
	if mv.Describe() != "disabled" {
		t.Errorf("Describe = %q", mv.Describe())
	}
}

// Windows destinations must be built with backslashes even though Stash
// reports POSIX paths.
func TestMover_WindowsPaths(t *testing.T) {
	fs := vfs.NewMem(
		`Z:\Videos\a\old.mp4`,
		`Z:\Videos\a\old.en.srt`,
	)
	mv := newTestMover(t, fs, []pathmap.Rule{{StashPrefix: "/data", LocalPrefix: `Z:\Videos`}})
	ctx := context.Background()

	moves, err := mv.Plan(ctx, "/data/a/old.mp4", "/data/b/new.mp4")
	if err != nil {
		t.Fatalf("Plan: %v", err)
	}
	if len(moves) != 1 {
		t.Fatalf("want 1 move, got %+v", moves)
	}
	if got, want := moves[0].DstLocal, `Z:\Videos\b\new.en.srt`; got != want {
		t.Errorf("DstLocal = %q, want %q", got, want)
	}
	if got, want := moves[0].DstStash, "/data/b/new.en.srt"; got != want {
		t.Errorf("DstStash = %q, want %q", got, want)
	}
}

// An unmapped path must fail loudly rather than silently skipping sidecars.
func TestMover_UnmappedPathErrors(t *testing.T) {
	fs := vfs.NewMem()
	mv := newTestMover(t, fs, []pathmap.Rule{{StashPrefix: "/data", LocalPrefix: "/lib"}})
	if _, err := mv.Plan(context.Background(), "/other/a.mp4", "/other/b.mp4"); err == nil {
		t.Fatal("expected an error for an unmapped path")
	}
}

// The destination side of the mapping is checked independently of the source.
func TestMover_UnmappedDestinationErrors(t *testing.T) {
	fs := vfs.NewMem("/lib/a/old.mp4", "/lib/a/old.srt")
	mv := newTestMover(t, fs, []pathmap.Rule{{StashPrefix: "/data", LocalPrefix: "/lib"}})
	if _, err := mv.Plan(context.Background(), "/data/a/old.mp4", "/other/b.mp4"); err == nil {
		t.Fatal("expected an error for an unmapped destination path")
	}
}

// Sub-directories in the listing must not be treated as sidecar candidates.
func TestMover_PlanIgnoresSubdirectories(t *testing.T) {
	fs := vfs.NewMem(
		"/lib/a/old.mp4",
		"/lib/a/old.srt",
		"/lib/a/old.d/nested.srt",
	)
	mv := newTestMover(t, fs, []pathmap.Rule{{StashPrefix: "/data", LocalPrefix: "/lib"}})
	moves, err := mv.Plan(context.Background(), "/data/a/old.mp4", "/data/a/new.mp4")
	if err != nil {
		t.Fatalf("Plan: %v", err)
	}
	if len(moves) != 1 || moves[0].SrcStash != "/data/a/old.srt" {
		t.Fatalf("Plan returned %+v, want exactly the old.srt sidecar (subdirectory must be ignored)", moves)
	}
}

func TestNewMover_NilFS(t *testing.T) {
	mp, err := pathmap.New(nil)
	if err != nil {
		t.Fatalf("pathmap.New: %v", err)
	}
	if _, err := NewMover(nil, mp, nil); err == nil {
		t.Fatal("expected an error for a nil filesystem")
	}
}

func TestMover_WithSourceAndSourceFS(t *testing.T) {
	var nilMv *Mover
	if got := nilMv.WithSource(vfs.NewMem()); got != nilMv {
		t.Errorf("nil Mover.WithSource = %v, want the same nil Mover", got)
	}
	if got := nilMv.SourceFS(); got != nil {
		t.Errorf("nil Mover.SourceFS = %v, want nil", got)
	}

	libFS := vfs.NewMem("/lib/a/old.mp4")
	mv := newTestMover(t, libFS, nil)
	if mv.WithSource(nil) != mv {
		t.Error("WithSource(nil) should return the receiver unchanged")
	}
	if mv.SourceFS() != libFS {
		t.Error("SourceFS should default to the library filesystem")
	}

	srcFS := vfs.NewMem("/loose/old.srt")
	mv2 := mv.WithSource(srcFS)
	if mv2 == mv {
		t.Error("WithSource should return a copy, not mutate the receiver")
	}
	if mv2.SourceFS() != srcFS {
		t.Errorf("SourceFS() = %v, want %v", mv2.SourceFS(), srcFS)
	}
	if mv.SourceFS() != libFS {
		t.Error("the original Mover's source must be unaffected by WithSource")
	}
}

func TestMover_Describe(t *testing.T) {
	mv := newTestMover(t, vfs.NewMem(), nil)
	if got := mv.Describe(); got != "in-memory (test)" {
		t.Errorf("Describe() = %q, want %q", got, "in-memory (test)")
	}
}

// flakyFS wraps Mem so Exists can be made to fail for one path, exercising
// Apply's error-propagation branch that Mem alone can never trigger.
type flakyFS struct {
	*vfs.Mem
	failExists map[string]error
}

func (f *flakyFS) Exists(ctx context.Context, p string) (bool, error) {
	if err, ok := f.failExists[p]; ok {
		return false, err
	}
	return f.Mem.Exists(ctx, p)
}

func TestMover_ApplyExistsError(t *testing.T) {
	boom := errors.New("stat failed")
	fs := &flakyFS{
		Mem:        vfs.NewMem("/lib/a/old.mp4", "/lib/a/old.srt"),
		failExists: map[string]error{"/lib/a/new.srt": boom},
	}
	mv := newTestMover(t, fs, []pathmap.Rule{{StashPrefix: "/data", LocalPrefix: "/lib"}})
	ctx := context.Background()

	moves, err := mv.Plan(ctx, "/data/a/old.mp4", "/data/a/new.mp4")
	if err != nil {
		t.Fatalf("Plan: %v", err)
	}
	res := mv.Apply(ctx, moves)
	if len(res.Failed) != 1 {
		t.Fatalf("want 1 failure, got %+v", res)
	}
	if !errors.Is(res.Failed[0].Err, boom) {
		t.Errorf("failure lost its cause: %v", res.Failed[0].Err)
	}
}

// A source that disappears between Plan and Apply must be skipped, not
// reported as a hard failure — mirrors a genuine TOCTOU race.
func TestMover_ApplySourceVanished(t *testing.T) {
	fs := vfs.NewMem("/lib/a/old.mp4", "/lib/a/old.srt")
	mv := newTestMover(t, fs, []pathmap.Rule{{StashPrefix: "/data", LocalPrefix: "/lib"}})
	ctx := context.Background()

	moves, err := mv.Plan(ctx, "/data/a/old.mp4", "/data/a/new.mp4")
	if err != nil {
		t.Fatalf("Plan: %v", err)
	}
	delete(fs.Files, "/lib/a/old.srt")

	res := mv.Apply(ctx, moves)
	if len(res.Skipped) != 1 || res.Skipped[0].Reason != "source vanished before the move" {
		t.Fatalf("want 1 skip for vanished source, got %+v", res)
	}
}

// TestMover_RetireSplitsRescuesFromRedundant is the policy prune needs: the
// keeper already has an English caption, so the deleted video's copy goes with
// it, but the Spanish one is the only copy and must survive.
func TestMover_RetireSplitsRescuesFromRedundant(t *testing.T) {
	fs := vfs.NewMem(
		"/mnt/lib/_quarantine/loser_480p.mp4", // Plan runs while the video is still there
		"/mnt/lib/_quarantine/loser_480p.en.srt",
		"/mnt/lib/_quarantine/loser_480p.es.srt",
		"/mnt/lib/Keeper/keeper_4k.mp4",
		"/mnt/lib/Keeper/keeper_4k.en.srt", // the keeper already has English
	)
	mv := newTestMover(t, fs, []pathmap.Rule{{StashPrefix: "/data", LocalPrefix: "/mnt/lib"}})
	ctx := context.Background()

	moves, err := mv.Plan(ctx, "/data/_quarantine/loser_480p.mp4", "/data/Keeper/keeper_4k.mp4")
	if err != nil {
		t.Fatalf("Plan: %v", err)
	}
	if len(moves) != 2 {
		t.Fatalf("Plan returned %d moves, want 2: %+v", len(moves), moves)
	}

	r := mv.Retire(ctx, moves)
	if len(r.Rescued) != 1 || len(r.Deleted) != 1 || len(r.Failed) != 0 {
		t.Fatalf("Retire = rescued:%d deleted:%d failed:%d", len(r.Rescued), len(r.Deleted), len(r.Failed))
	}
	if r.Total() != 2 {
		t.Errorf("Total = %d, want 2", r.Total())
	}
	if !fs.Files["/mnt/lib/Keeper/keeper_4k.es.srt"] {
		t.Errorf("the only Spanish copy was not rescued. Have:\n%s", fs)
	}
	if fs.Files["/mnt/lib/_quarantine/loser_480p.es.srt"] {
		t.Error("rescued sidecar still in quarantine")
	}
	if fs.Files["/mnt/lib/_quarantine/loser_480p.en.srt"] {
		t.Error("redundant sidecar should have been deleted with its video")
	}
	if !fs.Files["/mnt/lib/Keeper/keeper_4k.en.srt"] {
		t.Error("the keeper's own English caption must never be touched")
	}
}

// A nil Mover is how prune runs when sidecar access is switched off: it must
// retire nothing rather than panic.
func TestMover_RetireNilIsANoOp(t *testing.T) {
	var mv *Mover
	if r := mv.Retire(context.Background(), []PlannedMove{{SrcLocal: "/a", DstLocal: "/b"}}); r.Total() != 0 {
		t.Errorf("Retire on a nil Mover = %d moves, want 0", r.Total())
	}
}

// Retire must not report a rescue for a sidecar that is already gone — a
// re-run of the same prune, or a file removed by hand in between.
func TestMover_RetireIgnoresAVanishedSource(t *testing.T) {
	fs := vfs.NewMem("/mnt/lib/Keeper/keeper_4k.mp4")
	mv := newTestMover(t, fs, []pathmap.Rule{{StashPrefix: "/data", LocalPrefix: "/mnt/lib"}})
	ctx := context.Background()

	r := mv.Retire(ctx, []PlannedMove{{
		SrcStash: "/data/_quarantine/loser_480p.en.srt",
		DstStash: "/data/Keeper/keeper_4k.en.srt",
		SrcLocal: "/mnt/lib/_quarantine/loser_480p.en.srt",
		DstLocal: "/mnt/lib/Keeper/keeper_4k.en.srt",
	}})
	if r.Total() != 0 {
		t.Errorf("Retire = rescued:%d deleted:%d failed:%d, want all zero",
			len(r.Rescued), len(r.Deleted), len(r.Failed))
	}
}

// Apply must never move a sidecar two same-stem videos both claim: the copy
// that stays needs it exactly where it is.
func TestMover_ApplyNeverMovesASharedSidecar(t *testing.T) {
	fs := vfs.NewMem(
		"/mnt/lib/Performer/video.mp4",
		"/mnt/lib/Performer/video.mkv",
		"/mnt/lib/Performer/video.en.srt",
	)
	mv := newTestMover(t, fs, []pathmap.Rule{{StashPrefix: "/data", LocalPrefix: "/mnt/lib"}})
	ctx := context.Background()

	// video.mp4 is being quarantined; video.mkv (the keeper) stays right
	// where it is, in the same directory, while Plan runs.
	moves, err := mv.Plan(ctx, "/data/Performer/video.mp4", "/data/_quarantine/video.mp4")
	if err != nil {
		t.Fatalf("Plan: %v", err)
	}
	if len(moves) != 1 || moves[0].Shared != "video.mkv" {
		t.Fatalf("Plan = %+v, want one move shared with video.mkv", moves)
	}

	res := mv.Apply(ctx, moves)
	if len(res.Moved) != 0 || len(res.Skipped) != 1 {
		t.Fatalf("Apply = moved:%d skipped:%d failed:%d, want 0 moved, 1 skipped",
			len(res.Moved), len(res.Skipped), len(res.Failed))
	}
	if !fs.Files["/mnt/lib/Performer/video.en.srt"] {
		t.Error("the shared caption was moved away from the video that stays")
	}
	if fs.Files["/mnt/lib/_quarantine/video.en.srt"] {
		t.Error("the shared caption followed the quarantined video")
	}
}

// The exact bug this fixes: prune settling a quarantined video's sidecars
// must not delete a caption a live sibling video still needs, just because
// checking "does the survivor already have this" is trivially true when the
// source and destination are the same file.
func TestMover_RetireNeverDeletesASharedSidecar(t *testing.T) {
	fs := vfs.NewMem(
		"/mnt/lib/Performer/video.mp4", // about to be deleted (prune)
		"/mnt/lib/Performer/video.mkv", // the keeper, still right there
		"/mnt/lib/Performer/video.en.srt",
	)
	mv := newTestMover(t, fs, []pathmap.Rule{{StashPrefix: "/data", LocalPrefix: "/mnt/lib"}})
	ctx := context.Background()

	// Plan while video.mp4 and its sidecar are still beside the keeper — the
	// only moment the co-owner is visible, per Plan's own contract.
	moves, err := mv.Plan(ctx, "/data/Performer/video.mp4", "/data/Performer/video.mkv")
	if err != nil {
		t.Fatalf("Plan: %v", err)
	}
	if len(moves) != 1 || moves[0].Shared != "video.mkv" {
		t.Fatalf("Plan = %+v, want one move shared with video.mkv", moves)
	}

	r := mv.Retire(ctx, moves)
	if len(r.Shared) != 1 || len(r.Rescued) != 0 || len(r.Deleted) != 0 || len(r.Failed) != 0 {
		t.Fatalf("Retire = rescued:%d deleted:%d shared:%d failed:%d, want 1 shared and nothing else",
			len(r.Rescued), len(r.Deleted), len(r.Shared), len(r.Failed))
	}
	if r.Total() != 1 {
		t.Errorf("Total() = %d, want 1", r.Total())
	}
	if !fs.Files["/mnt/lib/Performer/video.en.srt"] {
		t.Fatal("the caption was deleted, orphaning the video that stays")
	}
}

// countingFS wraps Mem and counts Exists calls, so a test can pin that the
// visibility check costs nothing when the listing already shows the video.
type countingFS struct {
	*vfs.Mem
	existsCalls int
}

func (c *countingFS) Exists(ctx context.Context, p string) (bool, error) {
	c.existsCalls++
	return c.Mem.Exists(ctx, p)
}

// A directory that does not exist on this machine lists as empty, which is
// exactly what a folder with no subtitles looks like. The video's own absence
// is what tells the two apart: nothing mounted, a path_map that points
// nowhere, or an SFTP root that is not the one the map assumes.
func TestMover_PlanRefusesAVideoItCannotSee(t *testing.T) {
	rules := []pathmap.Rule{{StashPrefix: "/data", LocalPrefix: "/mnt/lib"}}
	for _, tc := range []struct {
		name  string
		files []string
	}{
		{"nothing at the mapped path", nil},
		{"the directory is there but the video is not", []string{"/mnt/lib/a/other.mp4", "/mnt/lib/a/clip.en.srt"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mv := newTestMover(t, vfs.NewMem(tc.files...), rules)
			moves, err := mv.Plan(context.Background(), "/data/a/clip.mp4", "/data/b/clip.mp4")
			if !errors.Is(err, ErrVideoNotVisible) {
				t.Fatalf("Plan = (%+v, %v), want ErrVideoNotVisible", moves, err)
			}
			if moves != nil {
				t.Errorf("Plan returned moves for a video it cannot see: %+v", moves)
			}
			// The message is what `doctor` prints: it has to name the path
			// this machine looked for, and through what.
			for _, want := range []string{"/data/a/clip.mp4", "/mnt/lib/a/clip.mp4", "in-memory (test)"} {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("error %q does not mention %q", err, want)
				}
			}
		})
	}
}

// The check rides on the listing Plan already reads: a video that is in it
// costs no second round trip, which matters over SFTP on a large batch.
func TestMover_PlanVisibleVideoCostsNoExtraCall(t *testing.T) {
	fs := &countingFS{Mem: vfs.NewMem("/mnt/lib/a/clip.mp4", "/mnt/lib/a/clip.en.srt")}
	mv := newTestMover(t, fs, []pathmap.Rule{{StashPrefix: "/data", LocalPrefix: "/mnt/lib"}})
	moves, err := mv.Plan(context.Background(), "/data/a/clip.mp4", "/data/b/clip.mp4")
	if err != nil || len(moves) != 1 {
		t.Fatalf("Plan = (%+v, %v), want one move", moves, err)
	}
	if fs.existsCalls != 0 {
		t.Errorf("Plan made %d Exists calls for a video the listing already showed, want 0", fs.existsCalls)
	}
}

// A case-insensitive share lists CLIP.MP4 for what Stash calls clip.mp4; that
// is the same file, so the listing settles it without a second call.
func TestMover_PlanMatchesTheVideoCaseInsensitively(t *testing.T) {
	fs := &countingFS{Mem: vfs.NewMem("/mnt/lib/a/CLIP.MP4", "/mnt/lib/a/clip.srt")}
	mv := newTestMover(t, fs, []pathmap.Rule{{StashPrefix: "/data", LocalPrefix: "/mnt/lib"}})
	moves, err := mv.Plan(context.Background(), "/data/a/clip.mp4", "/data/b/clip.mp4")
	if err != nil || len(moves) != 1 {
		t.Fatalf("Plan = (%+v, %v), want one move", moves, err)
	}
	if fs.existsCalls != 0 {
		t.Errorf("Exists calls = %d, want 0", fs.existsCalls)
	}
}

// A listing can spell a name differently from Stash — a share that hands back
// decomposed Unicode for a composed name — so a miss in the listing is only a
// question, and the filesystem's own answer settles it.
func TestMover_PlanConfirmsAListingMissBeforeRefusing(t *testing.T) {
	composed, decomposed := "/mnt/lib/a/café.mp4", "/mnt/lib/a/café.mp4"
	fs := &normalisingFS{Mem: vfs.NewMem(decomposed), alias: map[string]string{composed: decomposed}}
	mv := newTestMover(t, fs, []pathmap.Rule{{StashPrefix: "/data", LocalPrefix: "/mnt/lib"}})
	if _, err := mv.Plan(context.Background(), "/data/a/café.mp4", "/data/b/clip.mp4"); err != nil {
		t.Fatalf("Plan: %v — the filesystem resolves the composed name, so the video is visible", err)
	}
}

// normalisingFS answers Exists the way a normalisation-insensitive filesystem
// does: either spelling of a name reaches the same file.
type normalisingFS struct {
	*vfs.Mem
	alias map[string]string
}

func (n *normalisingFS) Exists(ctx context.Context, p string) (bool, error) {
	if to, ok := n.alias[p]; ok {
		p = to
	}
	return n.Mem.Exists(ctx, p)
}

// A failing confirmation is not "the video is missing": it is an error, and it
// must not be reported as the library being unreachable.
func TestMover_PlanSurfacesAFailedConfirmation(t *testing.T) {
	boom := errors.New("stat failed")
	fs := &flakyFS{Mem: vfs.NewMem(), failExists: map[string]error{"/mnt/lib/a/clip.mp4": boom}}
	mv := newTestMover(t, fs, []pathmap.Rule{{StashPrefix: "/data", LocalPrefix: "/mnt/lib"}})
	_, err := mv.Plan(context.Background(), "/data/a/clip.mp4", "/data/b/clip.mp4")
	if !errors.Is(err, boom) || errors.Is(err, ErrVideoNotVisible) {
		t.Fatalf("Plan error = %v, want the stat failure and not ErrVideoNotVisible", err)
	}
}
