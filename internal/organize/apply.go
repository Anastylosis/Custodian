package organize

import (
	"context"
	"errors"
	"fmt"
	"io"
	"path"
	"runtime"
	"slices"
	"strings"

	"github.com/Anastylosis/Custodian/internal/confirm"
	"github.com/Anastylosis/Custodian/internal/ledger"
	"github.com/Anastylosis/Custodian/internal/server"
	"github.com/Anastylosis/Custodian/internal/sidecar"
	stash "github.com/Anastylosis/stash-go"
)

// ApplyPlan collects the actionable entries for the commit step.
type ApplyPlan struct {
	Moves   []Entry
	Renames []Entry
}

// BuildApplyPlan splits a scan's entries into the ones `file --commit` acts
// on. Pure: the ledger holds nothing between `custodian file` invocations,
// so there is no "already applied" state to filter out here — re-run the
// scan to see what is left.
func BuildApplyPlan(entries []Entry) *ApplyPlan {
	plan := &ApplyPlan{}
	for _, e := range entries {
		switch e.Status {
		case "move":
			plan.Moves = append(plan.Moves, e)
		case "rename":
			plan.Renames = append(plan.Renames, e)
		}
	}
	return plan
}

// PreviewSidecars resolves the sidecars a dry run would move, so `file`
// without --commit reports them rather than surprising the user at commit
// time. Errors are returned as notes instead of aborting: an unreachable
// library should not stop the caller previewing the video moves. It stops
// looking where Execute would stop moving, and says so — one note, not one per
// remaining file over a connection that is gone.
func PreviewSidecars(ctx context.Context, plan *ApplyPlan, mover *sidecar.Mover, l *ledger.Ledger) (int, []string) {
	if mover == nil || plan == nil {
		return 0, nil
	}
	var total int
	var notes []string
	var watch sidecar.Watch
	all := append(append([]Entry{}, plan.Moves...), plan.Renames...)
	for i, e := range all {
		// Asked before every entry, as Execute does.
		if stop := watch.Stopped(); stop != nil {
			notes = append(notes, fmt.Sprintf("--commit would stop here, with %d file(s) not attempted: %v", len(all)-i, stop))
			return total, notes
		}
		moves, err := mover.Plan(ctx, e.CurrentPath, e.TargetPath)
		if st := atTarget(ctx, mover, l, e, err); st == sidecar.FileOther {
			watch.Observe(nil) // the library answered
			notes = append(notes, fmt.Sprintf("%s: another file of that name is at %s", e.CurrentPath, e.TargetPath))
			continue
		} else if st == sidecar.FilePresent {
			left, lerr := mover.PlanLeftBehind(ctx, e.CurrentPath, e.TargetPath)
			if lerr != nil {
				notes = append(notes, fmt.Sprintf("%s: %v", e.CurrentPath, lerr))
				watch.Observe(lerr)
				continue
			}
			watch.Observe(nil)
			total += len(left)
			continue
		}
		if err != nil {
			notes = append(notes, fmt.Sprintf("%s: %v", e.CurrentPath, err))
			watch.Observe(err)
			continue
		}
		watch.Observe(nil)
		total += len(moves)
	}
	// The last entry can be the one that trips the watch, as in Execute.
	if stop := watch.Stopped(); stop != nil {
		notes = append(notes, fmt.Sprintf("--commit would stop here, with 0 file(s) not attempted: %v", stop))
	}
	return total, notes
}

// Options configures Execute.
type Options struct {
	// Commit sends the mutations. Without it Execute computes the same
	// report and sends nothing — the ledger's mutation log stays empty,
	// matching every other --commit-gated command's dry-run convention.
	Commit bool
	// Approved limits the run to files a person has seen in a Preview, each
	// only if it would still show the same: its Plan there, by file id. nil
	// limits nothing.
	Approved map[string]string
	// Disk is ScanOptions.Disk: files are renamed on the library's disk, and
	// the server follows. It needs a mover that reaches the videos.
	Disk server.FollowsDisk
	// Each is called after every file.
	Each func()
}

// ApplyReport summarizes one Execute call.
type ApplyReport struct {
	DryRun bool
	// OnDisk: files were renamed on the library's disk (Options.Disk).
	OnDisk    bool
	RunID     int64
	Succeeded int
	Failed    int
	Failures  []string

	// Sidecar totals across every file in the batch.
	SidecarsMoved   int
	SidecarsSkipped int
	SidecarsFailed  int
	// SidecarsVanished were gone from their folder, which still lists.
	SidecarsVanished int
	// SidecarsDropped are pending subtitles whose file has left the library.
	SidecarsDropped int
	// SidecarNotes carries the per-file detail worth surfacing: skips and
	// failures. Successful moves are counted, not listed, to keep the
	// report readable on large batches.
	SidecarNotes []string

	// AlreadyThere counts files found at their target, not where the ledger
	// had them: moved by an earlier run the ledger has not caught up with.
	AlreadyThere int

	// Files is what became of each file attempted.
	Files []FileResult

	// Stopped is why the run ended before every file was attempted, empty
	// when it ran to the end.
	Stopped string
}

// atTarget says what a video the backend cannot see where the ledger has it
// finds at its target: itself (moved before), another file of that name, or
// nothing.
func atTarget(ctx context.Context, mover *sidecar.Mover, l *ledger.Ledger, e Entry, planErr error) sidecar.FileState {
	if !errors.Is(planErr, sidecar.ErrVideoNotVisible) {
		return sidecar.FileAbsent
	}
	if l != nil {
		// Another file the ledger knows at the target is that file, not ours.
		if taken, err := l.OtherLiveFileAt(ctx, e.TargetPath, e.FileID); err != nil || taken {
			return sidecar.FileAbsent
		}
	}
	st, err := mover.Find(ctx, e.TargetPath, e.Size)
	if err != nil {
		return sidecar.FileAbsent
	}
	return st
}

// Execute runs the moveFiles mutation for each actionable entry, relocates
// its sidecars, and logs both to the ledger under one run of kind "file"
// (REBUILD.md §7 phase 5a).
//
// Ordering matters. The sidecar plan is computed BEFORE the video is moved,
// while the source directory is still intact — that is the only moment the
// competing-video check can be made correctly. The sidecars are then moved
// after Stash confirms the video move, so a failed moveFiles never leaves
// subtitles stranded in a directory their video never reached.
//
// A sidecar plan that fails for an ordinary reason is noted and the video
// still moves. Two failures are not ordinary (sidecar.Watch): a video this
// machine cannot see is left where it is, and once the library backend is
// gone — or three videos in a row were not visible, which is the same thing
// seen from a mount — Execute stops BEFORE the next moveFiles and returns the
// reason as its error. Going on would move every remaining video away from
// subtitles nothing could then follow.
//
// mover may be nil, which disables sidecar handling entirely.
func Execute(ctx context.Context, client server.Server, l *ledger.Ledger, plan *ApplyPlan, mover *sidecar.Mover, opts Options) (*ApplyReport, error) {
	if client == nil || l == nil || plan == nil {
		return nil, errors.New("organize.Execute: nil dependency")
	}
	if opts.Disk != nil && mover == nil {
		return nil, errors.New("organize.Execute: renaming on disk needs access to it")
	}
	report := &ApplyReport{DryRun: !opts.Commit, OnDisk: opts.Disk != nil}

	all := plan.all()
	if opts.Approved != nil {
		all = slices.DeleteFunc(all, func(e Entry) bool { return opts.Approved[e.FileID] == "" })
	}
	if len(all) == 0 {
		return report, nil
	}

	a := &applier{client: client, l: l, mover: mover, commit: opts.Commit, approved: opts.Approved, disk: opts.Disk}
	if opts.Commit {
		runID, err := l.BeginRun(ctx, "file", "")
		if err != nil {
			return report, fmt.Errorf("organize: beginning file run: %w", err)
		}
		a.runID, report.RunID = runID, runID
	}

	var stop error
	attempted := 0
	for _, e := range all {
		if stop = a.stopped(); stop != nil {
			break
		}
		if stop = ctx.Err(); stop != nil {
			break
		}
		// An interrupt stops between files: a video and its subtitles move
		// together, and the ledger hears of both.
		a.one(context.WithoutCancel(ctx), e, report)
		attempted++
		if opts.Each != nil {
			opts.Each()
		}
	}
	// The last entry can be the one that trips the watch.
	if stop == nil {
		stop = a.stopped()
	}

	notes := fmt.Sprintf("moved %d, failed %d", report.Succeeded, report.Failed)
	if stop != nil {
		report.Stopped = fmt.Sprintf("%d of %d file(s) not attempted: %v", len(all)-attempted, len(all), stop)
		notes += "; stopped early, " + report.Stopped
	}
	if a.runID != 0 {
		_ = l.FinishRun(context.WithoutCancel(ctx), a.runID, ledger.RunSummary{Notes: notes})
	}
	if stop != nil {
		return report, fmt.Errorf("organize: stopped with %d of %d file(s) not attempted: %w", len(all)-attempted, len(all), stop)
	}
	return report, nil
}

// applier carries the state one Execute call shares across entries.
type applier struct {
	client server.Server
	l      *ledger.Ledger
	mover  *sidecar.Mover
	commit bool
	runID  int64
	// watch reads the sidecar plans' errors across the run: it is what knows
	// one stale path from a library that is not there.
	watch sidecar.Watch
	// approved is Options.Approved.
	approved map[string]string
	// disk is Options.Disk.
	disk server.FollowsDisk
	// busy is set once the server did not get to look at a renamed file.
	busy error
}

// stopped is why no further file may be tried, or nil.
func (a *applier) stopped() error {
	if a.busy != nil {
		return a.busy
	}
	return a.watch.Stopped()
}

// follow has the server look for e at its target.
func (a *applier) follow(ctx context.Context, e Entry) error {
	err := a.disk.Follow(ctx, e.FileID, e.TargetPath)
	if errors.Is(err, server.ErrBusy) {
		a.busy = server.ErrBusy
	}
	return err
}

// one files e and notes in report.Files how that went.
func (a *applier) one(ctx context.Context, e Entry, report *ApplyReport) {
	moved, there, failed := report.Succeeded, report.AlreadyThere, len(report.Failures)
	res := FileResult{Entry: e}
	if err := a.stillApproved(ctx, e); err != nil {
		res.Outcome, res.Detail = "failed", err.Error()
		if errors.Is(err, errChanged) {
			res.Outcome = "changed"
		}
		report.Failed++
		report.Failures = append(report.Failures, fmt.Sprintf("file %s: %v", e.FileID, err))
		report.Files = append(report.Files, res)
		return
	}
	a.file(ctx, e, report)
	switch {
	case len(report.Failures) > failed:
		res.Outcome, res.Detail = "failed", report.Failures[failed]
	case report.Succeeded > moved:
		res.Outcome = "moved"
	case report.AlreadyThere > there:
		res.Outcome = "already_there"
	}
	report.Files = append(report.Files, res)
}

func (a *applier) file(ctx context.Context, e Entry, report *ApplyReport) {
	// e.TargetPath is a Stash path, always "/"-separated — split it with
	// "path", not "path/filepath", which would use "\" on Windows and send
	// moveFiles a folder Stash cannot resolve.
	targetDir := path.Dir(e.TargetPath)
	targetBase := path.Base(e.TargetPath)

	// Resolve sidecars first: the source directory is about to change.
	sideMoves, sideErr := a.mover.Plan(ctx, e.CurrentPath, e.TargetPath)
	st := atTarget(ctx, a.mover, a.l, e, sideErr)
	if st == sidecar.FileOther {
		a.watch.Observe(nil) // the library answered
		// Not this machine failing to see the library: something else is there.
		report.Failed++
		report.Failures = append(report.Failures,
			fmt.Sprintf("file %s: left where the ledger has it; another file of that name, another size, is at %s", e.FileID, e.TargetPath))
		return
	}
	if st == sidecar.FilePresent {
		// Moved before this run, outside custodian or by an older build.
		left, err := a.mover.PlanLeftBehind(ctx, e.CurrentPath, e.TargetPath)
		if err == nil {
			err = a.pend(ctx, e, left)
		}
		if err != nil {
			// Recording now would lose track of what is beside the old path.
			a.watch.Observe(err)
			report.Failed++
			report.Failures = append(report.Failures, fmt.Sprintf("file %s: left as the ledger has it — the folder it was in could not be looked at: %v", e.FileID, err))
			return
		}
		a.watch.Observe(nil)
		if a.commit && a.disk != nil {
			if err := a.follow(ctx, e); err != nil {
				report.Failed++
				report.Failures = append(report.Failures, fmt.Sprintf("file %s: it is at %s, but the server does not have it there: %v", e.FileID, e.TargetPath, err))
				return
			}
		}
		report.AlreadyThere++
		a.recordPath(ctx, e, report)
		a.moveSidecars(ctx, e, left, report)
		return
	}
	if a.watch.Observe(sideErr) {
		// Not an error to note and move past: this machine is not looking at
		// the file Stash would move, so whatever sits beside it would be left
		// behind. Nothing has been sent for it yet, and nothing is.
		report.Failed++
		report.Failures = append(report.Failures,
			fmt.Sprintf("file %s: left where it is, %s — %v", e.FileID, e.CurrentPath, sideErr))
		return
	}
	if sideErr != nil {
		report.SidecarNotes = append(report.SidecarNotes,
			fmt.Sprintf("%s: could not inspect sidecars: %v", e.CurrentPath, sideErr))
	}

	// Pending before the video moves: whatever stops this run after moveFiles,
	// the next one knows which subtitles are still to follow.
	if err := a.pend(ctx, e, sideMoves); err != nil {
		report.Failed++
		report.Failures = append(report.Failures, fmt.Sprintf("file %s: left where it is — %v", e.FileID, err))
		return
	}
	note := "moveFiles"
	if a.disk != nil {
		note = "renamed on disk"
	}
	err := a.do(ctx, ledger.Mutation{
		Kind: "move", Target: "file " + e.FileID, From: e.CurrentPath, To: e.TargetPath, Note: note,
	}, func() error {
		if a.disk != nil {
			return a.renameOnDisk(ctx, e)
		}
		return a.client.MoveFiles(ctx, []string{e.FileID}, stash.MoveTarget{Folder: targetDir, Basename: targetBase})
	})
	if err != nil {
		// Kept: Stash may have finished the move the client gave up on; a
		// subtitle whose video stayed settles next run where it is.
		report.Failed++
		report.Failures = append(report.Failures, fmt.Sprintf("file %s → %s: %v", e.FileID, e.TargetPath, err))
		return
	}
	report.Succeeded++
	a.recordPath(ctx, e, report)
	a.moveSidecars(ctx, e, sideMoves, report)
}

// renameOnDisk renames the file and has the server look for it at once. A
// file the server does not follow goes back where it was.
func (a *applier) renameOnDisk(ctx context.Context, e Entry) error {
	if err := a.mover.RenameVideo(ctx, e.CurrentPath, e.TargetPath); err != nil {
		return err
	}
	err := a.follow(ctx, e)
	if err == nil {
		return nil
	}
	if back := a.mover.RenameVideo(ctx, e.TargetPath, e.CurrentPath); back != nil {
		return fmt.Errorf("%w; and it could not be put back, so it is at %s: %w", err, e.TargetPath, back)
	}
	return fmt.Errorf("%w; the file was put back", err)
}

// recordPath writes a moved file's new path to the ledger as soon as Stash
// has moved it; subtitles still to follow are in pending_sidecar.
func (a *applier) recordPath(ctx context.Context, e Entry, report *ApplyReport) {
	if !a.commit {
		return
	}
	if err := a.l.SetFilePath(context.WithoutCancel(ctx), e.FileID, e.TargetPath); err != nil {
		report.SidecarNotes = append(report.SidecarNotes, fmt.Sprintf("file %s: moved, but the ledger still has the old path (%v) — run `custodian sync --full`", e.FileID, err))
	}
}

// pend records each planned subtitle move as pending before it is tried; an
// error means the file must not move, since its subtitles would go untracked.
func (a *applier) pend(ctx context.Context, e Entry, moves []sidecar.PlannedMove) error {
	if !a.commit {
		return nil
	}
	for _, m := range moves {
		if m.Shared != "" {
			continue
		}
		if err := a.l.AddPendingSidecar(context.WithoutCancel(ctx), ledger.PendingSidecar{FileID: e.FileID, Src: m.SrcStash, Suffix: m.Suffix}); err != nil {
			return err
		}
	}
	return nil
}

// moveSidecars moves the planned sidecars. Each one settled — moved, or
// left because its place is taken or it is gone — is cleared from pending; a
// failure stays pending, for the next run to bring beside the video.
func (a *applier) moveSidecars(ctx context.Context, e Entry, sideMoves []sidecar.PlannedMove, report *ApplyReport) {
	if len(sideMoves) == 0 {
		return
	}
	if !a.commit {
		report.SidecarsMoved += len(sideMoves) // dry-run preview only; nothing actually moved
		return
	}
	a.settle(ctx, e.FileID, a.mover.Apply(ctx, sideMoves), report)
}

// settle records what one Apply did with a file's subtitles.
func (a *applier) settle(ctx context.Context, fileID string, res sidecar.Result, report *ApplyReport) {
	logCtx := context.WithoutCancel(ctx)
	// "Vanished" from a folder that lists nothing is a share not mounted: the
	// subtitle stays pending.
	var skipped []sidecar.Skip
	for _, s := range res.Skipped {
		if strings.HasPrefix(s.Reason, "source vanished") && a.mover != nil {
			if seen, _ := a.mover.FolderListed(ctx, s.Move.SrcStash); !seen {
				report.SidecarsFailed++
				report.SidecarNotes = append(report.SidecarNotes, pinnedNote(s.Move.SrcStash))
				_ = a.l.NotePendingSidecar(logCtx, ledger.PendingSidecar{FileID: fileID, Src: s.Move.SrcStash, Suffix: s.Move.Suffix, Note: "its folder listed nothing"})
				continue
			}
		}
		skipped = append(skipped, s)
	}
	res.Skipped = skipped
	report.SidecarsMoved += len(res.Moved)
	for _, s := range res.Skipped {
		if strings.HasPrefix(s.Reason, "source vanished") {
			report.SidecarsVanished++
		} else {
			report.SidecarsSkipped++
		}
	}
	report.SidecarsFailed += len(res.Failed)
	if len(res.Moved) > 0 {
		if err := a.mover.Recaption(logCtx, fileID); err != nil {
			report.SidecarNotes = append(report.SidecarNotes, fmt.Sprintf("file %s: its subtitles moved, but the server could not be told: %v", fileID, err))
		}
	}
	for _, m := range res.Moved {
		a.logSidecar(ctx, m.SrcStash, m.DstStash, true, "")
		_ = a.l.DeletePendingSidecar(logCtx, fileID, m.SrcStash)
	}
	for _, s := range res.Skipped {
		report.SidecarNotes = append(report.SidecarNotes, fmt.Sprintf("skipped %s: %s", s.Move.SrcStash, s.Reason))
		a.logSidecar(ctx, s.Move.SrcStash, s.Move.DstStash, false, "skipped: "+s.Reason)
		_ = a.l.DeletePendingSidecar(logCtx, fileID, s.Move.SrcStash)
	}
	for _, f := range res.Failed {
		report.SidecarNotes = append(report.SidecarNotes, fmt.Sprintf("FAILED %s → %s: %v (kept pending; the next `custodian file` tries again)", f.Move.SrcStash, f.Move.DstStash, f.Err))
		a.logSidecar(ctx, f.Move.SrcStash, f.Move.DstStash, false, f.Err.Error())
		_ = a.l.NotePendingSidecar(logCtx, ledger.PendingSidecar{FileID: fileID, Src: f.Move.SrcStash, Suffix: f.Move.Suffix, Note: f.Err.Error()})
	}
}

func (a *applier) logSidecar(ctx context.Context, from, to string, ok bool, note string) {
	// The move has happened either way; its row must not be left unstamped.
	ctx = context.WithoutCancel(ctx)
	id, err := a.l.AppendMutation(ctx, ledger.Mutation{
		RunID: a.runID, Kind: "sidecar", Target: path.Base(from), From: from, To: to,
	})
	if err != nil {
		return
	}
	_ = a.l.MarkMutation(ctx, id, ok, note)
}

// do sends one write, recording it in the mutation log before it goes and
// stamping the outcome after (internal/reclaim's own convention). A dry run
// sends nothing and logs nothing: the report Execute builds is the whole of
// its output.
func (a *applier) do(ctx context.Context, m ledger.Mutation, send func() error) error {
	if !a.commit {
		return nil
	}
	m.RunID = a.runID
	id, err := a.l.AppendMutation(ctx, m)
	if err != nil {
		return err
	}
	if err := send(); err != nil {
		_ = a.l.MarkMutation(ctx, id, false, err.Error())
		return err
	}
	return a.l.MarkMutation(ctx, id, true, "")
}

// PrintReport renders the per-file plan and its counts — `custodian file`'s
// output before any --commit gate.
func PrintReport(w io.Writer, r *ScanResult) error {
	if r == nil || (len(r.Entries) == 0 && r.ScenesProcessed == 0 && r.SkippedDuplicate == 0) {
		_, err := io.WriteString(w, "(no live scenes to file)\n")
		return err
	}
	fmt.Fprintf(w, "=== custodian file ===\n")
	for _, e := range r.Entries {
		switch e.Status {
		case "move", "rename":
			fmt.Fprintf(w, "[%s] scene %s\n", e.Status, e.SceneID)
			fmt.Fprintf(w, "  from: %s\n", e.CurrentPath)
			fmt.Fprintf(w, "  to:   %s\n", e.TargetPath)
		case "conflict":
			fmt.Fprintf(w, "[CONFLICT] scene %s  file %s\n", e.SceneID, e.FileID)
			fmt.Fprintf(w, "  from: %s\n", e.CurrentPath)
			fmt.Fprintf(w, "  to:   %s\n", e.TargetPath)
			if e.Reason != "" {
				fmt.Fprintf(w, "  reason: %s\n", e.Reason)
			}
		case "skip_no_metadata":
			fmt.Fprintf(w, "[skip] scene %s  %s\n", e.SceneID, e.Reason)
			fmt.Fprintf(w, "  path: %s\n", e.CurrentPath)
		case "not_possible":
			fmt.Fprintf(w, "[NOT POSSIBLE] scene %s  file %s\n", e.SceneID, e.FileID)
			fmt.Fprintf(w, "  from: %s\n", e.CurrentPath)
			fmt.Fprintf(w, "  to:   %s\n", e.TargetPath)
			fmt.Fprintf(w, "  reason: %s\n", e.Reason)
		}
	}
	// already_correct entries aren't printed individually — too noisy on a
	// full library scan.

	fmt.Fprintf(w, "\nscenes considered: %d\n", r.ScenesProcessed)
	fmt.Fprintf(w, "  to move:       %d\n", r.Moves)
	fmt.Fprintf(w, "  to rename:     %d\n", r.Renames)
	fmt.Fprintf(w, "  already filed: %d\n", r.AlreadyCorrect)
	fmt.Fprintf(w, "  no metadata:   %d\n", r.SkipNoMetadata)
	fmt.Fprintf(w, "  conflicts:     %d\n", r.Conflicts)
	if r.NotPossible > 0 {
		fmt.Fprintf(w, "  not possible:  %d (left where they are)\n", r.NotPossible)
	}
	if r.SkippedDuplicate > 0 {
		fmt.Fprintf(w, "  skipped (duplicate, about to leave): %d\n", r.SkippedDuplicate)
	}
	if r.MultiFileWarning > 0 {
		fmt.Fprintf(w, "\n⚠ %d scenes have multiple files — only the primary file is moved.\n", r.MultiFileWarning)
		fmt.Fprintf(w, "  `custodian scan` reports them as multifile groups; plan and apply\n")
		fmt.Fprintf(w, "  them first so each scene holds one file.\n")
	}
	return nil
}

// PrintApplyReport writes the post-Execute summary.
func PrintApplyReport(w io.Writer, r *ApplyReport) error {
	verb, sidecarVerb := "moved", "moved"
	if r.DryRun {
		verb, sidecarVerb = "would move", "would move"
	}
	fmt.Fprintf(w, "\n=== file apply (%s) ===\n", mode(r.DryRun))
	fmt.Fprintf(w, "  %s:    %d\n", verb, r.Succeeded)
	fmt.Fprintf(w, "  failed:    %d\n", r.Failed)
	if r.AlreadyThere > 0 {
		fmt.Fprintf(w, "  already at target: %d — moved before; their ledger paths are updated on --commit\n", r.AlreadyThere)
	}
	if r.SidecarsMoved+r.SidecarsSkipped+r.SidecarsVanished+r.SidecarsFailed > 0 {
		fmt.Fprintf(w, "  sidecars %s: %d\n", sidecarVerb, r.SidecarsMoved)
		if r.SidecarsSkipped > 0 {
			fmt.Fprintf(w, "  sidecars skipped: %d\n", r.SidecarsSkipped)
		}
		if r.SidecarsVanished > 0 {
			fmt.Fprintf(w, "  sidecars gone:    %d\n", r.SidecarsVanished)
		}
		if r.SidecarsFailed > 0 {
			fmt.Fprintf(w, "  sidecars failed:  %d\n", r.SidecarsFailed)
		}
	}
	if r.Stopped != "" {
		fmt.Fprintf(w, "\nSTOPPED EARLY — %s\n", r.Stopped)
	}
	if r.Failed > 0 {
		fmt.Fprintln(w, "\nFailures:")
		for _, f := range r.Failures {
			fmt.Fprintf(w, "  %s\n", f)
		}
	}
	if len(r.SidecarNotes) > 0 {
		fmt.Fprintln(w, "\nSidecar notes:")
		for _, n := range r.SidecarNotes {
			fmt.Fprintf(w, "  %s\n", n)
		}
	}
	if r.SidecarsMoved > 0 && !r.DryRun && r.OnDisk {
		fmt.Fprintln(w, "\nA moved subtitle that Cove had as a text item is listed under its old")
		fmt.Fprintln(w, "name too, until Cove's next clean.")
	} else if r.SidecarsMoved > 0 && !r.DryRun {
		fmt.Fprintln(w, "\nSidecars moved. Run a Stash scan over the affected folders so the")
		fmt.Fprintln(w, "captions are re-attached to their scenes (Cove does this itself).")
	}
	return nil
}

func mode(dryRun bool) string {
	if dryRun {
		return "DRY RUN"
	}
	return "COMMIT"
}

// HumanBytes re-exports for use by the CLI.
var HumanBytes = confirm.HumanBytes

// RetryPending brings every subtitle an earlier run could not move to beside
// its video, wherever the ledger has the video now. One that is gone, or
// whose place beside the video is taken, is settled and reported; a failure
// stays pending. Without commit it only says what it would do.
func RetryPending(ctx context.Context, l *ledger.Ledger, mover *sidecar.Mover, commit bool, runID int64) (*ApplyReport, error) {
	return RetryNamed(ctx, l, mover, commit, runID, nil)
}

// RetryNamed is RetryPending for the subtitles whose source path is in named
// only; nil names them all.
func RetryNamed(ctx context.Context, l *ledger.Ledger, mover *sidecar.Mover, commit bool, runID int64, named map[string]bool) (*ApplyReport, error) {
	other := func(p ledger.PendingSidecar) bool { return named != nil && !named[p.Src] }
	report := &ApplyReport{DryRun: !commit, RunID: runID}
	if l == nil {
		return report, nil
	}
	var pending []ledger.PendingSidecar
	if mover != nil {
		var err error
		if pending, err = l.PendingSidecars(ctx); err != nil {
			return report, err
		}
	}
	a := &applier{l: l, mover: mover, commit: commit, runID: runID}
	for _, p := range slices.DeleteFunc(pending, other) {
		if err := ctx.Err(); err != nil {
			return report, err
		}
		stem := strings.TrimSuffix(path.Base(p.Path), path.Ext(p.Path))
		dst := path.Join(path.Dir(p.Path), stem+p.Suffix)
		// Only beside a video that is there: a share not mounted, or a ledger
		// path behind Stash (quarantined, moved outside custodian, a moveFiles
		// the client gave up on), keeps it pending.
		if st, err := mover.Find(ctx, p.Path, p.Size); err != nil || st != sidecar.FilePresent {
			report.SidecarsFailed++
			report.SidecarNotes = append(report.SidecarNotes, fmt.Sprintf("%s: kept pending — its video is not at %s (a share not mounted, or run `custodian sync`)", p.Src, p.Path))
			continue
		}
		if dst == p.Src {
			// The video never left: the subtitle is beside it already.
			report.SidecarsSkipped++
			if commit {
				_ = l.DeletePendingSidecar(context.WithoutCancel(ctx), p.FileID, p.Src)
			} else {
				report.SidecarNotes = append(report.SidecarNotes, fmt.Sprintf("%s: already beside its video — --commit stops tracking it", p.Src))
			}
			continue
		}
		if !commit {
			// What --commit would find: a subtitle gone from a folder that
			// still lists settles, one in a folder listing nothing waits.
			st, ferr := mover.Find(ctx, p.Src, 0)
			if ferr != nil {
				report.SidecarsFailed++
				report.SidecarNotes = append(report.SidecarNotes, fmt.Sprintf("%s: kept pending — %v", p.Src, ferr))
				continue
			}
			if st != sidecar.FilePresent {
				listed, lerr := mover.FolderListed(ctx, p.Src)
				if lerr != nil {
					report.SidecarsFailed++
					report.SidecarNotes = append(report.SidecarNotes, fmt.Sprintf("%s: kept pending — %v", p.Src, lerr))
					continue
				}
				if !listed {
					report.SidecarsFailed++
					report.SidecarNotes = append(report.SidecarNotes, pinnedNote(p.Src))
				} else {
					report.SidecarsVanished++
					report.SidecarNotes = append(report.SidecarNotes, fmt.Sprintf("%s: gone from its folder — --commit stops tracking it", p.Src))
				}
				continue
			}
			report.SidecarsMoved++
			report.SidecarNotes = append(report.SidecarNotes, fmt.Sprintf("would bring %s → %s (left behind by an earlier run)", p.Src, dst))
			continue
		}
		res, err := mover.MoveOne(context.WithoutCancel(ctx), p.Src, dst)
		if err != nil {
			report.SidecarsFailed++
			report.SidecarNotes = append(report.SidecarNotes, fmt.Sprintf("%s: %v (kept pending)", p.Src, err))
			continue
		}
		a.settle(context.WithoutCancel(ctx), p.FileID, res, report)
	}
	gone, err := l.PendingSidecarsOfGoneFiles(ctx)
	if err != nil {
		return report, err
	}
	for _, g := range slices.DeleteFunc(gone, other) {
		report.SidecarsDropped++
		report.SidecarNotes = append(report.SidecarNotes, fmt.Sprintf("%s: left where it is — its file is no longer in the library", g.Src))
		if commit {
			_ = l.DeletePendingSidecar(context.WithoutCancel(ctx), g.FileID, g.Src)
		}
	}
	return report, nil
}

// pinnedNote is said of a pending subtitle whose folder lists nothing.
func pinnedNote(src string) string {
	return fmt.Sprintf("%s: kept pending — its folder lists nothing (a share not mounted? if the folder is gone for good, `custodian file --forget-pending %s --commit`)", src, shellQuote(src))
}

// ForgetPending finds the pending subtitles named (their source paths), the
// gone files' too, and with commit stops tracking them: the way out for one
// whose folder is gone for good. Names matching no row are returned apart.
func ForgetPending(ctx context.Context, l *ledger.Ledger, srcs []string, commit bool) ([]ledger.PendingSidecar, []string, error) {
	live, err := l.PendingSidecars(ctx)
	if err != nil {
		return nil, nil, err
	}
	gone, err := l.PendingSidecarsOfGoneFiles(ctx)
	if err != nil {
		return nil, nil, err
	}
	var found []ledger.PendingSidecar
	var unknown []string
	for _, src := range srcs {
		hit := false
		for _, p := range append(slices.Clone(live), gone...) {
			if p.Src == src {
				found, hit = append(found, p), true
			}
		}
		if !hit {
			unknown = append(unknown, src)
		}
	}
	if commit {
		for _, p := range found {
			if err := l.DeletePendingSidecar(ctx, p.FileID, p.Src); err != nil {
				return found, unknown, err
			}
		}
	}
	return found, unknown, nil
}

// shellQuote quotes s so a pasted command takes it as is: single quotes, in
// which nothing expands, for a POSIX shell and for PowerShell (Windows'
// default, which would expand $(...) inside double quotes).
func shellQuote(s string) string {
	if runtime.GOOS == "windows" {
		return "'" + strings.ReplaceAll(s, "'", "''") + "'"
	}
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// Actionable counts the pending subtitles a dry RetryPending found something
// to do for: brought, settled in place, gone, or dropped.
func (r *ApplyReport) Actionable() int {
	return r.SidecarsMoved + r.SidecarsSkipped + r.SidecarsVanished + r.SidecarsDropped
}
