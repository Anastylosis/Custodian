package organize

import (
	"context"
	"errors"
	"fmt"
	"io"
	"path"
	"strings"

	"github.com/Anastylosis/Custodian/internal/confirm"
	"github.com/Anastylosis/Custodian/internal/ledger"
	"github.com/Anastylosis/Custodian/internal/sidecar"
	stash "github.com/Anastylosis/stash-go"
	"golang.org/x/text/unicode/norm"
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
			break
		}
		moves, err := mover.Plan(ctx, e.CurrentPath, e.TargetPath)
		var left []sidecar.PlannedMove
		if moved, ok := lastMoved(ctx, mover, l, e, err); ok {
			// The subtitles an earlier run failed to bring are still at the old path.
			var lerr error
			if left, lerr = mover.PlanLeftBehind(ctx, e.CurrentPath, e.TargetPath); lerr == nil {
				lerr = leftBehindUnseen(ctx, mover, l, e.CurrentPath, e.FileID, left)
			}
			if lerr != nil {
				notes = append(notes, fmt.Sprintf("%s: %v", e.CurrentPath, lerr))
				watch.Observe(lerr)
				continue
			}
			e = moved
			moves, err = mover.Plan(ctx, e.CurrentPath, e.TargetPath)
		}
		if st := atTarget(ctx, mover, l, e, err); st == sidecar.FileOther {
			watch.Observe(nil) // the library answered
			notes = append(notes, fmt.Sprintf("%s: another file of that name is at %s", e.CurrentPath, e.TargetPath))
			continue
		} else if st == sidecar.FilePresent {
			there, lerr := mover.PlanLeftBehind(ctx, e.CurrentPath, e.TargetPath)
			if lerr == nil {
				lerr = leftBehindUnseen(ctx, mover, l, e.CurrentPath, e.FileID, there)
			}
			if lerr != nil {
				notes = append(notes, fmt.Sprintf("%s: %v", e.CurrentPath, lerr))
				watch.Observe(lerr)
				continue
			}
			watch.Observe(nil)
			total += len(there)
			continue
		}
		if err != nil {
			notes = append(notes, fmt.Sprintf("%s: %v", e.CurrentPath, err))
			watch.Observe(err)
			continue
		}
		watch.Observe(nil)
		total += len(withoutClaimed(moves, left)) + len(left)
	}
	return total, notes
}

// Options configures Execute.
type Options struct {
	// Commit sends the mutations. Without it Execute computes the same
	// report and sends nothing — the ledger's mutation log stays empty,
	// matching every other --commit-gated command's dry-run convention.
	Commit bool
}

// ApplyReport summarizes one Execute call.
type ApplyReport struct {
	DryRun    bool
	RunID     int64
	Succeeded int
	Failed    int
	Failures  []string

	// Sidecar totals across every file in the batch.
	SidecarsMoved   int
	SidecarsSkipped int
	SidecarsFailed  int
	// SidecarNotes carries the per-file detail worth surfacing: skips and
	// failures. Successful moves are counted, not listed, to keep the
	// report readable on large batches.
	SidecarNotes []string

	// AlreadyThere counts files found at their target, not where the ledger
	// had them: moved by an earlier run the ledger has not caught up with.
	AlreadyThere int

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

// lastMoved points a stale entry at where an earlier `file` run moved its
// file, when the ledger still has the path before: a subtitle that kept
// failing held the record back, and the target has changed since.
func lastMoved(ctx context.Context, mover *sidecar.Mover, l *ledger.Ledger, e Entry, planErr error) (Entry, bool) {
	if l == nil || !errors.Is(planErr, sidecar.ErrVideoNotVisible) {
		return e, false
	}
	last, ok, err := l.LastFileMove(ctx, e.FileID)
	if err != nil || !ok || last == e.CurrentPath || last == e.TargetPath {
		return e, false
	}
	// Another file the ledger knows there is that file, as at the target.
	if taken, err := l.OtherLiveFileAt(ctx, last, e.FileID); err != nil || taken {
		return e, false
	}
	if st, err := mover.Find(ctx, last, e.Size); err != nil || st != sidecar.FilePresent {
		return e, false
	}
	e.CurrentPath = last
	return e, true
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
func Execute(ctx context.Context, client *stash.Client, l *ledger.Ledger, plan *ApplyPlan, mover *sidecar.Mover, opts Options) (*ApplyReport, error) {
	if client == nil || l == nil || plan == nil {
		return nil, errors.New("organize.Execute: nil dependency")
	}
	report := &ApplyReport{DryRun: !opts.Commit}

	all := make([]Entry, 0, len(plan.Moves)+len(plan.Renames))
	all = append(all, plan.Moves...)
	all = append(all, plan.Renames...)
	if len(all) == 0 {
		return report, nil
	}

	a := &applier{client: client, l: l, mover: mover, commit: opts.Commit}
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
		if stop = a.watch.Stopped(); stop != nil {
			break
		}
		a.one(ctx, e, report)
		attempted++
	}
	// The last entry can be the one that trips the watch.
	if stop == nil {
		stop = a.watch.Stopped()
	}

	notes := fmt.Sprintf("moved %d, failed %d", report.Succeeded, report.Failed)
	if stop != nil {
		report.Stopped = fmt.Sprintf("%d of %d file(s) not attempted: %v", len(all)-attempted, len(all), stop)
		notes += "; stopped early, " + report.Stopped
	}
	if a.runID != 0 {
		_ = l.FinishRun(ctx, a.runID, ledger.RunSummary{Notes: notes})
	}
	if stop != nil {
		return report, fmt.Errorf("organize: stopped with %d of %d file(s) not attempted: %w", len(all)-attempted, len(all), stop)
	}
	return report, nil
}

// applier carries the state one Execute call shares across entries.
type applier struct {
	client *stash.Client
	l      *ledger.Ledger
	mover  *sidecar.Mover
	commit bool
	runID  int64
	// watch reads the sidecar plans' errors across the run: it is what knows
	// one stale path from a library that is not there.
	watch sidecar.Watch
}

func (a *applier) one(ctx context.Context, e Entry, report *ApplyReport) {
	// e.TargetPath is a Stash path, always "/"-separated — split it with
	// "path", not "path/filepath", which would use "\" on Windows and send
	// moveFiles a folder Stash cannot resolve.
	targetDir := path.Dir(e.TargetPath)
	targetBase := path.Base(e.TargetPath)

	// Resolve sidecars first: the source directory is about to change.
	sideMoves, sideErr := a.mover.Plan(ctx, e.CurrentPath, e.TargetPath)
	var leftBehind []sidecar.PlannedMove
	if moved, ok := lastMoved(ctx, a.mover, a.l, e, sideErr); ok {
		// The subtitles an earlier run failed to bring are still at the old
		// path; they go with this move, and the path is recorded only if they do.
		var err error
		if leftBehind, err = a.mover.PlanLeftBehind(ctx, e.CurrentPath, e.TargetPath); err == nil {
			err = leftBehindUnseen(ctx, a.mover, a.l, e.CurrentPath, e.FileID, leftBehind)
		}
		if err != nil {
			a.leftBehindFailed(e, err, report)
			return
		}
		e = moved
		sideMoves, sideErr = a.mover.Plan(ctx, e.CurrentPath, e.TargetPath)
	}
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
		// Moved before, by a run that may have stopped before its subtitles.
		left, err := a.mover.PlanLeftBehind(ctx, e.CurrentPath, e.TargetPath)
		if err == nil {
			err = leftBehindUnseen(ctx, a.mover, a.l, e.CurrentPath, e.FileID, left)
		}
		if err != nil {
			a.leftBehindFailed(e, err, report)
			return
		}
		a.watch.Observe(nil) // the library answered, at both ends
		report.AlreadyThere++
		if a.moveSidecars(ctx, left, report) {
			a.recordPath(ctx, e, report)
		}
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

	err := a.do(ctx, ledger.Mutation{
		Kind: "move", Target: "file " + e.FileID, From: e.CurrentPath, To: e.TargetPath, Note: "moveFiles",
	}, func() error {
		return a.client.MoveFiles(ctx, []string{e.FileID}, stash.MoveTarget{Folder: targetDir, Basename: targetBase})
	})
	if err != nil {
		report.Failed++
		report.Failures = append(report.Failures, fmt.Sprintf("file %s → %s: %v", e.FileID, e.TargetPath, err))
		return
	}
	report.Succeeded++
	// Recorded last: a run stopped among the subtitles leaves the old path,
	// so the next one finds the video moved and brings what is left behind.
	// Left-behind first: a subtitle both plans claim goes by the old stem.
	if a.moveSidecars(ctx, append(leftBehind, withoutClaimed(sideMoves, leftBehind)...), report) {
		a.recordPath(ctx, e, report)
	}
}

// recordPath writes a moved file's new path to the ledger, so the next plan
// does not start from the old one.
func (a *applier) recordPath(ctx context.Context, e Entry, report *ApplyReport) {
	if !a.commit {
		return
	}
	if err := a.l.SetFilePath(context.WithoutCancel(ctx), e.FileID, e.TargetPath); err != nil {
		report.SidecarNotes = append(report.SidecarNotes, fmt.Sprintf("file %s: moved, but the ledger still has the old path (%v) — run `custodian sync --full`", e.FileID, err))
	}
}

// moveSidecars moves the planned sidecars and reports whether every one was
// settled. A run interrupted or failing among them leaves the old path in the
// ledger, so the next run finds the video moved and brings the rest.
func (a *applier) moveSidecars(ctx context.Context, sideMoves []sidecar.PlannedMove, report *ApplyReport) bool {
	if len(sideMoves) == 0 {
		return ctx.Err() == nil
	}
	if !a.commit {
		report.SidecarsMoved += len(sideMoves) // dry-run preview only; nothing actually moved
		return true
	}

	res := a.mover.Apply(ctx, sideMoves)
	report.SidecarsMoved += len(res.Moved)
	report.SidecarsSkipped += len(res.Skipped)
	report.SidecarsFailed += len(res.Failed)
	for _, m := range res.Moved {
		a.logSidecar(ctx, m.SrcStash, m.DstStash, true, "")
	}
	for _, s := range res.Skipped {
		report.SidecarNotes = append(report.SidecarNotes, fmt.Sprintf("skipped %s: %s", s.Move.SrcStash, s.Reason))
		a.logSidecar(ctx, s.Move.SrcStash, s.Move.DstStash, false, "skipped: "+s.Reason)
	}
	for _, f := range res.Failed {
		report.SidecarNotes = append(report.SidecarNotes, fmt.Sprintf("FAILED %s → %s: %v", f.Move.SrcStash, f.Move.DstStash, f.Err))
		a.logSidecar(ctx, f.Move.SrcStash, f.Move.DstStash, false, f.Err.Error())
	}
	return len(res.Failed) == 0 && ctx.Err() == nil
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
	if r.SidecarsMoved+r.SidecarsSkipped+r.SidecarsFailed > 0 {
		fmt.Fprintf(w, "  sidecars %s: %d\n", sidecarVerb, r.SidecarsMoved)
		if r.SidecarsSkipped > 0 {
			fmt.Fprintf(w, "  sidecars skipped: %d\n", r.SidecarsSkipped)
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
	if r.SidecarsMoved > 0 && !r.DryRun {
		fmt.Fprintln(w, "\nSidecars moved. Run a Stash scan over the affected folders so the")
		fmt.Fprintln(w, "captions are re-attached to their scenes.")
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

// leftBehindUnseen is an error when a run is known to have left subtitles
// beside video but its folder now lists nothing: a share not mounted, so the
// path must not be recorded over them.
func leftBehindUnseen(ctx context.Context, mover *sidecar.Mover, l *ledger.Ledger, video, fileID string, left []sidecar.PlannedMove) error {
	if l == nil || len(left) > 0 {
		return nil
	}
	n, err := l.FailedSidecarsFrom(ctx, video, fileID)
	if err != nil || n == 0 {
		return err
	}
	if empty, err := mover.FolderEmpty(ctx, video); err != nil || !empty {
		return err
	}
	return fmt.Errorf("%w: %d subtitle(s) a run left beside %s are not there to see", sidecar.ErrVideoNotVisible, n, video)
}

// leftBehindFailed reports a file whose old folder could not be looked at:
// its path is not recorded, so a later run still brings what is there, and a
// folder that cannot be seen counts toward the stop like a video that cannot.
func (a *applier) leftBehindFailed(e Entry, err error, report *ApplyReport) {
	a.watch.Observe(err)
	report.Failed++
	report.Failures = append(report.Failures, fmt.Sprintf(
		"file %s: left as the ledger has it — %v (if those subtitles were moved or removed by hand, or the folder was, `custodian sync --full`)", e.FileID, err))
}

// withoutClaimed drops from moves any whose source another plan already claims.
func withoutClaimed(moves, claimed []sidecar.PlannedMove) []sidecar.PlannedMove {
	if len(claimed) == 0 {
		return moves
	}
	// Folded, so a case-insensitive share's two spellings of one folder match.
	key := func(p string) string { return strings.ToLower(norm.NFC.String(p)) }
	taken := map[string]bool{}
	for _, m := range claimed {
		taken[key(m.SrcLocal)] = true
	}
	var out []sidecar.PlannedMove
	for _, m := range moves {
		if !taken[key(m.SrcLocal)] {
			out = append(out, m)
		}
	}
	return out
}
