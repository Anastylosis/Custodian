package sidecar

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/Anastylosis/Custodian/internal/pathmap"
	"github.com/Anastylosis/Custodian/internal/vfs"
	"golang.org/x/text/unicode/norm"
)

// ErrVideoNotVisible is returned by Plan when the video it was asked about is
// not where the path map says it is, as seen through the library backend.
//
// vfs reports a missing directory as an empty one, so without this a library
// that is not reachable at all — nothing mounted, a path_map that points
// nowhere, an SFTP server chrooted somewhere the map does not expect — reads
// exactly like a folder with no subtitles, and the video is moved or deleted
// with its captions left behind. Stash has just reported the video at this
// path, so the one file that must be there is the video itself.
var ErrVideoNotVisible = errors.New("sidecar: video not visible through the library backend")

// PlannedMove is one sidecar relocation, resolved in both path spaces.
// The Stash-space paths are what users recognise from reports and the Stash UI;
// the local ones are what actually gets renamed.
type PlannedMove struct {
	SrcStash string
	DstStash string
	SrcLocal string
	DstLocal string
	Suffix   string
	// Shared carries Move.Shared through: the co-owning video's basename when
	// one still shares this sidecar's stem, empty otherwise. Apply and Retire
	// check it before touching anything.
	Shared string
}

// Result records the outcome of applying a set of PlannedMoves.
type Result struct {
	Moved   []PlannedMove
	Skipped []Skip
	Failed  []Failure
}

// Skip is a sidecar deliberately left in place.
type Skip struct {
	Move   PlannedMove
	Reason string
}

// Failure is a sidecar whose move errored.
type Failure struct {
	Move PlannedMove
	Err  error
}

// Mover resolves and relocates the sidecars belonging to a video.
//
// It is safe for the FS to be nil-free but the Mover itself may be nil: callers
// that have sidecar support disabled pass a nil *Mover, and every method
// tolerates that by doing nothing. This keeps the call sites in organize free
// of feature-flag branching.
type Mover struct {
	// fs is the library filesystem: where videos live and sidecars must land.
	fs vfs.FS
	// src is where the files being moved are read from. It defaults to fs,
	// which is right for organize — a sidecar always starts beside its video.
	// `subs` overrides it, because loose subtitles routinely sit on a
	// different machine from the library.
	src  vfs.FS
	mp   *pathmap.Mapper
	exts []string
	// recaption, when set, is told of each video whose sidecars moved.
	recaption func(ctx context.Context, fileID string) error
}

// NewMover builds a Mover. exts may be nil to use DefaultExtensions.
func NewMover(fs vfs.FS, mp *pathmap.Mapper, exts []string) (*Mover, error) {
	if fs == nil {
		return nil, errors.New("sidecar: nil filesystem")
	}
	return &Mover{fs: fs, src: fs, mp: mp, exts: exts}, nil
}

// WithSource returns a copy that reads its source files from src instead of
// from the library filesystem. Moves then stream across the two backends.
func (mv *Mover) WithSource(src vfs.FS) *Mover {
	if mv == nil || src == nil {
		return mv
	}
	cp := *mv
	cp.src = src
	return &cp
}

// WithRecaption returns a copy that calls f after a video's sidecars moved on
// disk, for a server that has to be told.
func (mv *Mover) WithRecaption(f func(ctx context.Context, fileID string) error) *Mover {
	if mv == nil {
		return nil
	}
	cp := *mv
	cp.recaption = f
	return &cp
}

// Recaption tells the server that fileID's sidecars moved, if it wants to know.
func (mv *Mover) Recaption(ctx context.Context, fileID string) error {
	if mv == nil || mv.recaption == nil {
		return nil
	}
	return mv.recaption(ctx, fileID)
}

// RenameVideo renames a video on the library's disk, making the folders it
// needs. Both are Stash-space paths. It never replaces a file, and never
// copies one to another disk.
func (mv *Mover) RenameVideo(ctx context.Context, from, to string) error {
	if mv == nil {
		return errors.New("sidecar: no access to the library's files")
	}
	r, ok := mv.fs.(vfs.VideoRenamer)
	if !ok {
		return fmt.Errorf("%s cannot rename a video", mv.fs.Describe())
	}
	src, err := mv.mp.ToLocal(from)
	if err != nil {
		return err
	}
	dst, err := mv.mp.ToLocal(to)
	if err != nil {
		return err
	}
	return r.RenameOnly(ctx, src, dst)
}

// SourceFS reports where source files are read from.
func (mv *Mover) SourceFS() vfs.FS {
	if mv == nil {
		return nil
	}
	return mv.src
}

// Describe reports the backend in use, for diagnostics.
func (mv *Mover) Describe() string {
	if mv == nil {
		return "disabled"
	}
	return mv.fs.Describe()
}

// Plan lists the sidecars next to srcVideo and computes where each must land
// beside dstVideo. Both arguments are Stash-space paths (/data/...).
//
// Plan must be called BEFORE the video is moved: it inspects the source
// directory, and reading it afterwards would miss the context needed to tell
// competing videos apart. Computing it up front is also what lets a dry run
// report sidecars accurately.
//
// The video itself must be visible at srcVideo: if neither the listing nor the
// filesystem shows it, Plan returns ErrVideoNotVisible instead of "no
// sidecars", because it cannot tell an empty folder from a library it is not
// looking at.
//
// A nil Mover returns no moves and no error.
func (mv *Mover) Plan(ctx context.Context, srcVideo, dstVideo string) ([]PlannedMove, error) {
	return mv.plan(ctx, srcVideo, dstVideo, true)
}

// PlanLeftBehind is Plan for a video that has already moved: it plans what
// still sits beside where it was, with no check that the video is there.
func (mv *Mover) PlanLeftBehind(ctx context.Context, srcVideo, dstVideo string) ([]PlannedMove, error) {
	return mv.plan(ctx, srcVideo, dstVideo, false)
}

func (mv *Mover) plan(ctx context.Context, srcVideo, dstVideo string, requireVideo bool) ([]PlannedMove, error) {
	if mv == nil {
		return nil, nil
	}
	srcDir, srcBase := pathmap.Dir(srcVideo), pathmap.Base(srcVideo)
	dstDir, dstBase := pathmap.Dir(dstVideo), pathmap.Base(dstVideo)
	if srcBase == "" || dstBase == "" {
		return nil, fmt.Errorf("sidecar: cannot parse %q → %q", srcVideo, dstVideo)
	}

	srcDirLocal, err := mv.mp.ToLocal(srcDir)
	if err != nil {
		return nil, err
	}
	dstDirLocal, err := mv.mp.ToLocal(dstDir)
	if err != nil {
		return nil, err
	}

	entries, err := mv.fs.ReadDir(ctx, srcDirLocal)
	if err != nil {
		return nil, namingDir(err, srcDirLocal)
	}
	siblings := make([]string, 0, len(entries))
	listed := false
	for _, e := range entries {
		if !e.IsDir {
			siblings = append(siblings, e.Name)
			listed = listed || strings.EqualFold(e.Name, srcBase)
		}
	}
	if !listed && requireVideo {
		if err := mv.confirmVisible(ctx, srcVideo, pathmap.Join(srcDirLocal, srcBase)); err != nil {
			return nil, err
		}
	}
	moves := Plan(srcBase, dstBase, siblings, mv.exts)

	out := make([]PlannedMove, 0, len(moves))
	for _, m := range moves {
		out = append(out, PlannedMove{
			SrcStash: pathmap.Join(srcDir, m.SrcBasename),
			DstStash: pathmap.Join(dstDir, m.DstBasename),
			SrcLocal: pathmap.Join(srcDirLocal, m.SrcBasename),
			DstLocal: pathmap.Join(dstDirLocal, m.DstBasename),
			Suffix:   m.Suffix,
			Shared:   m.Shared,
		})
	}
	return out, nil
}

// Visible reports whether video (a Stash-space path) can be seen through the
// backend: nil if so, ErrVideoNotVisible if not. The listing is asked first,
// as in Plan, because the stash plugin refuses to stat anything but sidecars.
func (mv *Mover) Visible(ctx context.Context, video string) error {
	if mv == nil {
		return nil
	}
	dir, base := pathmap.Dir(video), pathmap.Base(video)
	dirLocal, err := mv.mp.ToLocal(dir)
	if err != nil {
		return err
	}
	entries, err := mv.fs.ReadDir(ctx, dirLocal)
	if err != nil {
		return namingDir(err, dirLocal)
	}
	for _, e := range entries {
		if !e.IsDir && strings.EqualFold(e.Name, base) {
			return nil
		}
	}
	return mv.confirmVisible(ctx, video, pathmap.Join(dirLocal, base))
}

// FileState is what Find found at a path.
type FileState int

const (
	FileAbsent  FileState = iota
	FilePresent           // the file, as far as name and size tell
	FileOther             // a file of that name but another size
)

// Find looks for video under exactly that name (a different Unicode
// normalisation counts as the same name, a different case does not), with the
// given size; a size of 0 on either side is unknown, and a symlink's listed
// size is its own, so neither is compared. A name only the filesystem finds is
// taken as present.
func (mv *Mover) Find(ctx context.Context, video string, size int64) (FileState, error) {
	if mv == nil {
		return FileAbsent, nil
	}
	dir, base := pathmap.Dir(video), pathmap.Base(video)
	dirLocal, err := mv.mp.ToLocal(dir)
	if err != nil {
		return FileAbsent, err
	}
	entries, err := mv.fs.ReadDir(ctx, dirLocal)
	if err != nil {
		return FileAbsent, namingDir(err, dirLocal)
	}
	sized := func(e vfs.Entry) FileState {
		if e.Link || size == 0 || e.Size == 0 || e.Size == size {
			return FilePresent
		}
		return FileOther
	}
	want := norm.NFC.String(base)
	for _, e := range entries {
		if !e.IsDir && e.Name == base {
			return sized(e), nil
		}
	}
	for _, e := range entries {
		if !e.IsDir && norm.NFC.String(e.Name) == want {
			return sized(e), nil
		}
	}
	// A folder by that name, or anything differing only in case, is not the
	// video; on a case-insensitive share Exists would answer for it.
	for _, e := range entries {
		if strings.EqualFold(norm.NFC.String(e.Name), want) {
			return FileAbsent, nil
		}
	}
	ok, err := mv.fs.Exists(ctx, pathmap.Join(dirLocal, base))
	if ok {
		return FilePresent, err
	}
	return FileAbsent, err
}

// confirmVisible settles a video the directory listing did not show. The
// listing is only a hint: a case-insensitive share is matched above, but one
// that hands names back in a different Unicode normalisation than Stash
// reported (decomposed for composed) spells the same file differently, and the
// filesystem resolving the path is the honest test of that. It costs a round
// trip, which is why it is asked only on a miss.
func (mv *Mover) confirmVisible(ctx context.Context, srcVideo, srcVideoLocal string) error {
	ok, err := mv.fs.Exists(ctx, srcVideoLocal)
	if err != nil {
		return err
	}
	if !ok {
		return fmt.Errorf("%w: %s should be at %s on %s", ErrVideoNotVisible, srcVideo, srcVideoLocal, mv.fs.Describe())
	}
	return nil
}

// CannotFollow reports that m would rename the sidecar and the backend
// cannot rename (vfs.NameKeeper): it stays where it is.
func (mv *Mover) CannotFollow(m PlannedMove) bool {
	if mv == nil {
		return false
	}
	k, ok := mv.fs.(vfs.NameKeeper)
	return ok && k.KeepsNames() && pathmap.Base(m.SrcLocal) != pathmap.Base(m.DstLocal)
}

func cannotFollowReason(m PlannedMove) string {
	return fmt.Sprintf("it would have to be renamed %s, which this library backend cannot do — it stays where it is", pathmap.Base(m.DstStash))
}

// Apply performs the planned moves.
//
// A sidecar whose destination already exists is skipped rather than
// overwritten: a clobbered subtitle cannot be recovered, while one left behind
// can be moved later. Failures are collected instead of aborting, so one
// unwritable file cannot strand the rest of a batch.
func (mv *Mover) Apply(ctx context.Context, moves []PlannedMove) Result {
	var res Result
	if mv == nil || len(moves) == 0 {
		return res
	}
	for _, m := range moves {
		if m.Shared != "" {
			// video.mp4 and video.mkv both suffix-match this sidecar; the
			// co-owner named here is still in the directory, so the file
			// stays where it is for whichever of them does not move.
			res.Skipped = append(res.Skipped, Skip{Move: m, Reason: fmt.Sprintf("shared with %s: stays with the copy that stays", m.Shared)})
			continue
		}
		if mv.CannotFollow(m) {
			res.Skipped = append(res.Skipped, Skip{Move: m, Reason: cannotFollowReason(m)})
			continue
		}
		exists, err := mv.fs.Exists(ctx, m.DstLocal)
		if err != nil {
			res.Failed = append(res.Failed, Failure{Move: m, Err: err})
			continue
		}
		if exists {
			res.Skipped = append(res.Skipped, Skip{Move: m, Reason: "destination already exists"})
			continue
		}
		if err := vfs.Move(ctx, mv.src, mv.fs, m.SrcLocal, m.DstLocal); err != nil {
			switch {
			case errors.Is(err, vfs.ErrExist):
				res.Skipped = append(res.Skipped, Skip{Move: m, Reason: "destination already exists"})
			case errors.Is(err, vfs.ErrNotExist):
				res.Skipped = append(res.Skipped, Skip{Move: m, Reason: "source vanished before the move"})
			default:
				res.Failed = append(res.Failed, Failure{Move: m, Err: err})
			}
			continue
		}
		res.Moved = append(res.Moved, m)
	}
	return res
}

// Total returns how many sidecars the result accounts for.
func (r Result) Total() int { return len(r.Moved) + len(r.Skipped) + len(r.Failed) }

// Retirement is what Retire settled for one video's companions: the ones that
// followed the survivor, the ones deleted alongside the video they belonged
// to, the ones left alone because a live sibling video still owns them, and
// the ones neither could be done for.
type Retirement struct {
	Rescued []PlannedMove
	Deleted []PlannedMove
	// Shared holds a sidecar Retire refused to touch: Move.Shared named a
	// co-owning video still in the directory, so this video being deleted is
	// not grounds to move or delete a file another live video still needs.
	Shared []PlannedMove
	// Left holds a sidecar the survivor lacks that could only follow it
	// renamed, on a backend that cannot rename (CannotFollow).
	Left   []PlannedMove
	Failed []Failure
}

// Total returns how many sidecars the retirement accounts for.
func (r Retirement) Total() int {
	return len(r.Rescued) + len(r.Deleted) + len(r.Shared) + len(r.Left) + len(r.Failed)
}

// DestinationExists reports whether the survivor already holds the caption a
// planned move would place. It is what lets a dry run show the same split
// Retire would act on, without touching anything.
func (mv *Mover) DestinationExists(ctx context.Context, m PlannedMove) (bool, error) {
	if mv == nil {
		return false, nil
	}
	return mv.fs.Exists(ctx, m.DstLocal)
}

// Retire settles the sidecars of a video that is being deleted, deciding each
// one separately: a companion the survivor does not already have is moved
// beside it, and one it does have is deleted with the video it belonged to.
//
// This is the shape `prune` needs and Apply deliberately does not have. Apply
// leaves a sidecar behind rather than overwrite, which is right while the
// video still exists — the file can be placed later. Once the video is gone
// that same sidecar is an orphan nothing will ever match again, so the choice
// has to be made now, at the only moment both paths are still known.
//
// Plan must have been called BEFORE the video was deleted, for the reason
// given on Plan: afterwards the source directory no longer distinguishes
// competing videos.
//
// A Shared move is never rescued or deleted here: the co-owning video Plan
// found is still alive, and "the survivor already has this file" would
// otherwise read as true for the trivial reason that the sidecar's source and
// destination are the same physical file. Deleting it would settle this
// video's departure by taking away the other one's caption.
//
// A nil Mover retires nothing and reports nothing.
func (mv *Mover) Retire(ctx context.Context, moves []PlannedMove) Retirement {
	var r Retirement
	if mv == nil || len(moves) == 0 {
		return r
	}
	for _, m := range moves {
		if m.Shared != "" {
			r.Shared = append(r.Shared, m)
			continue
		}
		exists, err := mv.fs.Exists(ctx, m.DstLocal)
		if err != nil {
			r.Failed = append(r.Failed, Failure{Move: m, Err: err})
			continue
		}
		if exists {
			r.Deleted = append(r.Deleted, m)
			if err := mv.src.Remove(ctx, m.SrcLocal); err != nil && !errors.Is(err, vfs.ErrNotExist) {
				r.Failed = append(r.Failed, Failure{Move: m, Err: err})
				r.Deleted = r.Deleted[:len(r.Deleted)-1]
			}
			continue
		}
		if mv.CannotFollow(m) {
			r.Left = append(r.Left, m)
			continue
		}
		switch err := vfs.Move(ctx, mv.src, mv.fs, m.SrcLocal, m.DstLocal); {
		case err == nil:
			r.Rescued = append(r.Rescued, m)
		case errors.Is(err, vfs.ErrNotExist):
			// Already gone: nothing to rescue and nothing to delete.
		case errors.Is(err, vfs.ErrExist):
			// It appeared between the check and the move — the survivor has
			// one after all, so this copy is redundant.
			r.Deleted = append(r.Deleted, m)
			if err := mv.src.Remove(ctx, m.SrcLocal); err != nil && !errors.Is(err, vfs.ErrNotExist) {
				r.Failed = append(r.Failed, Failure{Move: m, Err: err})
				r.Deleted = r.Deleted[:len(r.Deleted)-1]
			}
		default:
			r.Failed = append(r.Failed, Failure{Move: m, Err: err})
		}
	}
	return r
}

// namingDir puts the folder into an error that does not name it, so Watch
// counts the same failure in different folders as different failures.
func namingDir(err error, dir string) error {
	msg := err.Error()
	// The plugin quotes paths, doubling a Windows server's backslashes.
	if strings.Contains(msg, dir) || strings.Contains(msg, strings.Trim(strconv.Quote(dir), `"`)) {
		return err
	}
	return fmt.Errorf("list %s: %w", dir, err)
}

// MoveOne moves one subtitle, given by Stash paths, without overwriting:
// how a subtitle left behind by an earlier run is brought to its video.
func (mv *Mover) MoveOne(ctx context.Context, src, dst string) (Result, error) {
	if mv == nil {
		return Result{}, nil
	}
	srcLocal, err := mv.mp.ToLocal(src)
	if err != nil {
		return Result{}, err
	}
	dstLocal, err := mv.mp.ToLocal(dst)
	if err != nil {
		return Result{}, err
	}
	return mv.Apply(ctx, []PlannedMove{{SrcStash: src, DstStash: dst, SrcLocal: srcLocal, DstLocal: dstLocal}}), nil
}

// FolderListed reports whether the folder p is in lists anything at all — an
// unmounted share lists nothing.
func (mv *Mover) FolderListed(ctx context.Context, p string) (bool, error) {
	if mv == nil {
		return false, nil
	}
	dirLocal, err := mv.mp.ToLocal(pathmap.Dir(p))
	if err != nil {
		return false, err
	}
	entries, err := mv.fs.ReadDir(ctx, dirLocal)
	if err != nil {
		return false, namingDir(err, dirLocal)
	}
	// An empty folder cannot be told from a share not mounted: the subtitle
	// stays pending (`--forget-pending` drops it).
	return len(entries) > 0, nil
}
