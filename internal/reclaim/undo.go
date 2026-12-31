package reclaim

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"sort"
	"strconv"
	"strings"

	"github.com/Anastylosis/Custodian/internal/ledger"
	"github.com/Anastylosis/Custodian/internal/pathmap"
	"github.com/Anastylosis/Custodian/internal/server"
	"github.com/Anastylosis/Custodian/internal/sidecar"
	stash "github.com/Anastylosis/stash-go"
)

// UndoOptions configures Undo. Exactly one of Signature or RunID selects
// what to undo. The zero value (plus one of those two) is a dry run.
type UndoOptions struct {
	// Signature undoes the one group with this signature.
	Signature string
	// RunID undoes every group `apply` quarantined under this run id —
	// everything `custodian apply` did in one invocation.
	RunID int64
	// Commit sends the mutations. Without it nothing is written anywhere.
	Commit bool
	// QuarantineDir is the directory apply moved the files into, in the
	// server's path notation. Undo restores nothing INTO it, and it is how a
	// quarantine move is told from any other in the mutation log.
	QuarantineDir string
	// Sidecars moves subtitles back beside a restored video; nil skips them
	// and says so per loser.
	Sidecars *sidecar.Mover
	// Approved limits the run to groups a person has seen in a dry run, each
	// only if undo would still do exactly what the dry run showed: the group's
	// Plan there, by signature. nil limits nothing.
	Approved map[string]string
	// Each is called after every group the run looked at.
	Each func()
}

func (o UndoOptions) withDefaults() UndoOptions {
	if o.QuarantineDir == "" {
		o.QuarantineDir = DefaultQuarantineDir
	}
	return o
}

// UndoReport is what one Undo run did, or would have done.
type UndoReport struct {
	DryRun        bool
	RunID         int64
	QuarantineDir string
	Groups        []UndoGroupReport
	Multifiles    []MultifileUndoReport
}

// UndoGroupReport is one group's reversal: the keeper fields restored, each
// loser untagged and moved back, and the verdict it returned to.
type UndoGroupReport struct {
	Signature string
	Keeper    string
	Skipped   bool
	Reason    string
	// Notes are about the group as a whole — that it was never on record as
	// quarantined, say.
	Notes           []string
	KeeperFields    []string
	KeeperNotes     []string
	Losers          []UndoLoserReport
	RestoredVerdict string
	Errs            []string
	Done            bool
	// KeeperEdits is KeeperFields with the values, in words.
	KeeperEdits []FieldEdit
	// Plan is a digest of everything undo does to the group in a dry run, for
	// UndoOptions.Approved. Empty when it would do nothing.
	Plan string
}

// UndoLoserReport is one loser scene undone: the tag removed, its file and
// sidecars moved back to where they started.
type UndoLoserReport struct {
	SceneID   string
	FileID    string
	Untagged  bool
	MovedBack bool
	// From is where the file sits now (in quarantine); To is where it is
	// restored to (its recorded original path).
	From     string
	To       string
	Sidecars []SidecarMove
	Notes    []string
	Errs     []string
}

// MultifileUndoReport is one multifile group's reversal (REBUILD.md's Phase
// 5b): every moved file back at its recorded path, and the scene's primary
// file restored if apply changed it. No tag to remove and no union to
// undo — multifile carries no metadata onto anything.
type MultifileUndoReport struct {
	Signature       string
	SceneID         string
	Skipped         bool
	Reason          string
	Moved           []UndoMovedFile
	PrimaryRestored bool
	Notes           []string
	RestoredVerdict string
	Errs            []string
	Done            bool
	// Primary is the file made primary again, "" when that stays as it is.
	Primary string
	// Plan is UndoGroupReport.Plan for the multifile shape.
	Plan string
}

// UndoMovedFile is one multifile file moved back out of quarantine.
type UndoMovedFile struct {
	FileID    string
	MovedBack bool
	// From is where the file sits now (in quarantine); To is where it is
	// restored to (its recorded original path).
	From     string
	To       string
	Sidecars []SidecarMove
	Notes    []string
	Errs     []string
}

// Counts summarises an UndoReport: groups restored, skipped, and failed —
// tallying both the tag-and-union groups and the multifile ones together.
func (r UndoReport) Counts() (done, skipped, failed int) {
	tally := func(skip bool, errs []string) {
		switch {
		case skip:
			skipped++
		case len(errs) > 0:
			failed++
		default:
			done++
		}
	}
	for _, g := range r.Groups {
		tally(g.Skipped, g.Errs)
	}
	for _, g := range r.Multifiles {
		tally(g.Skipped, g.Errs)
	}
	return done, skipped, failed
}

// Summary is the one-line form recorded as the undo run's notes.
func (r UndoReport) Summary() string {
	done, skipped, failed := r.Counts()
	s := fmt.Sprintf("restored %d, skipped %d, failed %d", done, skipped, failed)
	if sdone, sfailed := r.SidecarCounts(); sfailed > 0 {
		s += fmt.Sprintf("; sidecars failed %d of %d", sfailed, sdone+sfailed)
	}
	return s
}

// SidecarCounts counts the subtitle moves of the undo: done and failed.
func (r UndoReport) SidecarCounts() (done, failed int) {
	for _, g := range r.Groups {
		for _, l := range g.Losers {
			sidecarTally(l.Sidecars, &done, &failed)
		}
	}
	for _, g := range r.Multifiles {
		for _, m := range g.Moved {
			sidecarTally(m.Sidecars, &done, &failed)
		}
	}
	return done, failed
}

// sidecarsLeft counts the subtitles a commit left in place on purpose.
func (r UndoReport) sidecarsLeft() (n int) {
	if r.DryRun {
		return 0
	}
	count := func(moves []SidecarMove) {
		for _, s := range moves {
			if !s.Done && !s.Failed {
				n++
			}
		}
	}
	for _, g := range r.Groups {
		for _, l := range g.Losers {
			count(l.Sidecars)
		}
	}
	for _, g := range r.Multifiles {
		for _, m := range g.Moved {
			count(m.Sidecars)
		}
	}
	return n
}

// String renders the report as the plain text `custodian undo` prints.
func (r UndoReport) String() string {
	var b strings.Builder
	fmt.Fprintf(&b, "=== custodian undo (%s) ===\n", mode(r.DryRun))
	fmt.Fprintf(&b, "quarantine: %s\n\n", r.QuarantineDir)

	for _, g := range r.Groups {
		writeUndoGroup(&b, g, r.DryRun)
	}
	for _, g := range r.Multifiles {
		writeMultifileUndo(&b, g, r.DryRun)
	}

	done, skipped, failed := r.Counts()
	verb := "restored"
	if r.DryRun {
		verb = "would restore"
	}
	fmt.Fprintf(&b, "%s: %d groups\n", verb, done)
	fmt.Fprintf(&b, "skipped:  %d groups\n", skipped)
	fmt.Fprintf(&b, "failed:   %d groups\n", failed)
	if sdone, sfailed := r.SidecarCounts(); sfailed > 0 {
		writeSidecarFailures(&b, sdone, sfailed, "in "+r.QuarantineDir+" — move them back beside their videos by hand, or undo again")
	}
	if n := r.sidecarsLeft(); n > 0 {
		fmt.Fprintf(&b, "subtitles left where they were: %d (the reason is on each line above)\n", n)
	}
	if r.DryRun {
		b.WriteString("\nDRY RUN — nothing was sent to Stash, nothing moved on disk, and the\n")
		b.WriteString("mutation log is untouched. Re-run with --commit to act on this plan.\n")
	}
	return b.String()
}

func writeUndoGroup(b *strings.Builder, g UndoGroupReport, dryRun bool) {
	fmt.Fprintf(b, "group %s keeper %s\n", shortSignature(g.Signature), g.Keeper)
	if g.Skipped {
		fmt.Fprintf(b, "  SKIPPED: %s\n\n", g.Reason)
		return
	}
	for _, n := range g.Notes {
		fmt.Fprintf(b, "  note:    %s\n", n)
	}
	for _, l := range g.Losers {
		fmt.Fprintf(b, "  loser %s\n", l.SceneID)
		if l.Untagged {
			fmt.Fprintf(b, "    untag:   %s\n", verb(dryRun, "removed", "would remove"))
		}
		if l.To != "" {
			fmt.Fprintf(b, "    move:    %s → %s\n", l.From, l.To)
		}
		for _, s := range l.Sidecars {
			fmt.Fprintf(b, "    %s\n", sidecarLine(s))
		}
		for _, n := range l.Notes {
			fmt.Fprintf(b, "    note:    %s\n", n)
		}
		for _, e := range l.Errs {
			fmt.Fprintf(b, "    ERROR:   %s\n", e)
		}
	}
	if len(g.KeeperFields) > 0 {
		fmt.Fprintf(b, "  keeper:  %s %s\n", verb(dryRun, "restored", "would restore"), strings.Join(g.KeeperFields, ", "))
	}
	for _, n := range g.KeeperNotes {
		fmt.Fprintf(b, "  note:    %s\n", n)
	}
	if g.RestoredVerdict != "" {
		fmt.Fprintf(b, "  verdict: %s %s\n", verb(dryRun, "restored to", "would restore to"), g.RestoredVerdict)
	}
	for _, e := range g.Errs {
		fmt.Fprintf(b, "  ERROR: %s\n", e)
	}
	b.WriteString("\n")
}

// writeMultifileUndo renders one multifile group's reversal: each file back
// at its recorded path, and whether the scene's primary was restored.
func writeMultifileUndo(b *strings.Builder, g MultifileUndoReport, dryRun bool) {
	fmt.Fprintf(b, "group %s scene %s\n", shortSignature(g.Signature), g.SceneID)
	if g.Skipped {
		fmt.Fprintf(b, "  SKIPPED: %s\n\n", g.Reason)
		return
	}
	for _, m := range g.Moved {
		fmt.Fprintf(b, "  file %s\n", m.FileID)
		if m.To != "" {
			fmt.Fprintf(b, "    move:    %s → %s\n", m.From, m.To)
		}
		for _, s := range m.Sidecars {
			fmt.Fprintf(b, "    %s\n", sidecarLine(s))
		}
		for _, n := range m.Notes {
			fmt.Fprintf(b, "    note:    %s\n", n)
		}
		for _, e := range m.Errs {
			fmt.Fprintf(b, "    ERROR:   %s\n", e)
		}
	}
	if g.PrimaryRestored {
		fmt.Fprintf(b, "  primary: %s\n", verb(dryRun, "restored", "would restore"))
	}
	for _, n := range g.Notes {
		fmt.Fprintf(b, "  note:    %s\n", n)
	}
	if g.RestoredVerdict != "" {
		fmt.Fprintf(b, "  verdict: %s %s\n", verb(dryRun, "restored to", "would restore to"), g.RestoredVerdict)
	}
	for _, e := range g.Errs {
		fmt.Fprintf(b, "  ERROR: %s\n", e)
	}
	b.WriteString("\n")
}

// Undo reverses what apply did to a group: untags each loser, moves its file
// and sidecars back, and restores the keeper's recorded pre-union values —
// read from the mutation log, never from Stash's current state, and from the
// rows the log actually holds rather than the ones a finished apply would have
// left: a group apply broke off part-way is undone as far as it was done.
// Dry-run default.
func Undo(ctx context.Context, client server.Server, l *ledger.Ledger, opts UndoOptions) (UndoReport, error) {
	if client == nil || l == nil {
		return UndoReport{}, errors.New("reclaim: a Stash client and a ledger are both required")
	}
	if (opts.Signature == "") == (opts.RunID == 0) {
		return UndoReport{}, errors.New("reclaim: Undo needs exactly one of Signature or RunID")
	}
	opts = opts.withDefaults()

	rep := UndoReport{DryRun: !opts.Commit, QuarantineDir: opts.QuarantineDir}

	groups, err := undoGroups(ctx, l, opts)
	if err != nil {
		return rep, err
	}
	if len(groups) == 0 {
		return rep, fmt.Errorf("reclaim: no quarantined group found for %s", undoTarget(opts))
	}

	u := &undoer{client: client, l: l, opts: opts, claimed: map[string]map[int64]string{}}
	if u.log, err = mutationHistory(ctx, l); err != nil {
		return rep, err
	}
	for _, v := range []string{ledger.VerdictQuarantined, ledger.VerdictReclaimed} {
		applied, err := l.Groups(ctx, ledger.GroupFilter{Verdict: v})
		if err != nil {
			return rep, err
		}
		for _, ag := range applied {
			for _, id := range loserIDsOf(ag) {
				if ag.AppliedRun == 0 {
					continue
				}
				if u.claimed[id] == nil {
					u.claimed[id] = map[int64]string{}
				}
				u.claimed[id][ag.AppliedRun] = ag.Signature
			}
		}
	}
	if opts.Commit {
		runID, err := l.BeginRun(ctx, "undo", "")
		if err != nil {
			return rep, fmt.Errorf("reclaim: beginning undo run: %w", err)
		}
		u.runID, rep.RunID = runID, runID
	}

	for _, g := range groups {
		// Asked before every group: once the library backend is gone, or
		// plainly not there, the next video must not move. Nor is a group
		// started once the run has been interrupted.
		if u.watch.Stopped() != nil || ctx.Err() != nil {
			break
		}
		approved, ok := opts.Approved[g.Signature]
		if opts.Approved != nil && !ok {
			continue
		}
		// Asked again right before the group is touched, not only in the preview.
		asked := opts.Commit && opts.Approved != nil
		if IsMultifileGroup(g) {
			if asked && (approved == "" || u.dry().multifileGroup(ctx, g).Plan != approved) {
				rep.Multifiles = append(rep.Multifiles, MultifileUndoReport{Signature: g.Signature, Skipped: true, Reason: ChangedReason})
			} else {
				rep.Multifiles = append(rep.Multifiles, u.multifileGroup(ctx, g))
			}
		} else {
			if asked && (approved == "" || u.dry().group(ctx, g).Plan != approved) {
				rep.Groups = append(rep.Groups, UndoGroupReport{Signature: g.Signature, Keeper: g.Keeper, Skipped: true, Reason: ChangedReason})
			} else {
				rep.Groups = append(rep.Groups, u.group(ctx, g))
			}
		}
		if opts.Each != nil {
			opts.Each()
		}
	}
	if u.runID != 0 {
		_ = l.FinishRun(context.WithoutCancel(ctx), u.runID, ledger.RunSummary{Notes: rep.Summary()})
	}
	if stop := u.watch.Stopped(); stop != nil {
		return rep, fmt.Errorf("reclaim: undo stopped early: %w", stop)
	}
	return rep, interruptedRun(ctx, "undo")
}

// dry is this run asking what it would do, having done what it has so far.
func (u *undoer) dry() *undoer {
	d := *u
	d.opts.Commit = false
	return &d
}

func undoGroups(ctx context.Context, l *ledger.Ledger, opts UndoOptions) ([]ledger.Group, error) {
	if opts.Signature != "" {
		g, found, err := l.GroupBySignature(ctx, opts.Signature)
		if err != nil || !found {
			return nil, err
		}
		return []ledger.Group{g}, nil
	}
	return l.GroupsByAppliedRun(ctx, opts.RunID)
}

func undoTarget(opts UndoOptions) string {
	if opts.Signature != "" {
		return "signature " + opts.Signature
	}
	return fmt.Sprintf("run %d", opts.RunID)
}

// mutationHistory is the whole mutation log, oldest first.
func mutationHistory(ctx context.Context, l *ledger.Ledger) ([]ledger.Mutation, error) {
	log, err := l.Mutations(ctx, 0)
	if err != nil {
		return nil, fmt.Errorf("reclaim: reading the mutation log: %w", err)
	}
	slices.Reverse(log)
	return log, nil
}

// undoer carries the state one Undo run accumulates: the run it logs under
// and the quarantine tag id it has already resolved.
type undoer struct {
	client server.Server
	l      *ledger.Ledger
	opts   UndoOptions
	runID  int64
	tagID  string
	// log is the whole mutation log, oldest first. Undo used to read only the
	// rows of a group's applying run, which is the last run to have finished
	// the group and not always the one that moved its files: a ledger from
	// before apply recorded part-way groups can hold a second apply's move,
	// which starts inside quarantine, as the only one in that run.
	log []ledger.Mutation
	// watch reads the sidecar plans' errors across the run, as Apply's does.
	watch sidecar.Watch
	// claimed is, per scene, the runs that applied another group holding it
	// as a loser: those rows are that group's, never a broken-off apply's.
	claimed map[string]map[int64]string
}

// pending returns the rows of kind logged against target that nothing has
// reversed yet: those after the target's last "undo:<kind>" row that succeeded.
// A scene quarantined, undone, re-filed and quarantined again has two lives in
// the log, and only the current one says where its file belongs.
func (u *undoer) pending(kind, target string) []ledger.Mutation {
	var out []ledger.Mutation
	for _, m := range u.log {
		if m.Target != target {
			continue
		}
		switch m.Kind {
		case kind:
			out = append(out, m)
		case "undo:" + kind:
			if m.OK != nil && *m.OK {
				out = nil
			}
		}
	}
	return out
}

// quarantineMoves is pending("move") narrowed to moves INTO quarantine.
// `custodian file` logs the same kind against the same target for an ordinary
// rename, so the destination is what tells them apart — except in the group's
// own applying run, which logs nothing else and may have run under another
// --quarantine-dir than this undo was given.
func (u *undoer) quarantineMoves(g ledger.Group, fileID string) []ledger.Mutation {
	var out []ledger.Mutation
	owners, _ := u.l.AppliedBy(context.Background(), fileID)
	if len(owners) > 0 && !slices.Contains(owners, g.Signature) {
		return nil // another group's apply moved it, and its undo returns it
	}
	for _, m := range u.pending("move", "file "+fileID) {
		if (g.AppliedRun != 0 && m.RunID == g.AppliedRun) || insideDir(m.To, u.opts.QuarantineDir) {
			out = append(out, m)
		}
	}
	return out
}

// origin is where a file was before apply first moved it: the From of the
// EARLIEST pending quarantine move that does not itself start inside
// quarantine. A later row's From is only where an earlier one left the file.
// No such row means the log does not know where the file belongs, and the
// caller refuses — a restore never lands inside the quarantine directory.
func (u *undoer) origin(moves []ledger.Mutation) (string, bool) {
	for _, m := range moves {
		if m.From != "" && !insideDir(m.From, u.opts.QuarantineDir) {
			return m.From, true
		}
	}
	return "", false
}

// originFor is origin for the file now at current. A server that cannot
// rename takes it back to the earliest origin that carries its present name:
// one renamed by hand between two applies goes back to where the later one
// found it, not to a name it can no longer take.
func (u *undoer) originFor(moves []ledger.Mutation, current string) (string, bool) {
	if _, fixed := u.client.(server.NoRename); fixed {
		for _, m := range moves {
			if m.From != "" && !insideDir(m.From, u.opts.QuarantineDir) && pathmap.Base(m.From) == pathmap.Base(current) {
				return m.From, true
			}
		}
	}
	return u.origin(moves)
}

// neverMoved reports that the file is not in quarantine and no pending move
// for it is known to have succeeded: the move apply logged failed, and there is
// nothing to bring back.
func (u *undoer) neverMoved(filePath string, moves []ledger.Mutation) bool {
	if insideDir(filePath, u.opts.QuarantineDir) {
		return false
	}
	for _, m := range moves {
		if m.OK != nil && *m.OK {
			return false
		}
	}
	return true
}

// rowsIn returns the rows of kind against target logged under any of runs,
// NEWEST first — the order to reverse them in.
func (u *undoer) rowsIn(runs map[int64]bool, kind, target string) []ledger.Mutation {
	var out []ledger.Mutation
	for i := len(u.log) - 1; i >= 0; i-- {
		if m := u.log[i]; m.Kind == kind && m.Target == target && runs[m.RunID] {
			out = append(out, m)
		}
	}
	return out
}

// notRecordedNote is said of a group undo reverses although the ledger never
// put it on record as quarantined.
const notRecordedNote = "this group was never put on record as quarantined — an apply was broken off part-way through it; undoing what the mutation log shows it did"

// group reverses one candidate group, in the order REBUILD.md §4.4's
// Reversal paragraph lists: untag, move, sidecars — then, last, the keeper's
// fields, since union ran first in apply and so undoes last.
func (u *undoer) group(ctx context.Context, g ledger.Group) (gr UndoGroupReport) {
	gr = UndoGroupReport{Signature: g.Signature, Keeper: g.Keeper}
	defer func() {
		if gr.Done {
			gr.Plan = planDigest(gr)
		}
	}()

	stranded := u.strandedScenes(g)
	switch {
	case stranded:
		gr.Notes = append(gr.Notes, notRecordedNote)
	case g.Verdict != ledger.VerdictQuarantined:
		gr.Skipped, gr.Reason = true, fmt.Sprintf("verdict is %q, not quarantined — refusing to undo", g.Verdict)
		return gr
	case g.AppliedRun == 0:
		gr.Skipped, gr.Reason = true, "no applying run is recorded for this group"
		return gr
	}

	// The runs that wrote to this group: the one on record, and any other a
	// loser's pending rows turn out to belong to.
	runs := map[int64]bool{}
	if g.AppliedRun != 0 {
		runs[g.AppliedRun] = true
	}

	for _, id := range loserIDsOf(g) {
		if u.watch.Stopped() != nil || ctx.Err() != nil {
			break
		}
		gr.Losers = append(gr.Losers, u.loser(ctx, g, id, runs))
	}
	for _, lr := range gr.Losers {
		gr.Errs = append(gr.Errs, lr.Errs...)
	}
	if u.watch.Stopped() != nil {
		// The run is over; the keeper is not restored around losers that are
		// still in quarantine.
		return gr
	}
	if ctx.Err() != nil {
		gr.Errs = append(gr.Errs, "interrupted before the keeper was restored — the group is still on record; run the undo again to finish it")
		return gr
	}
	if len(gr.Errs) > 0 {
		// Nor around a loser that would not go home. The group stays
		// `quarantined`, prune will one day merge that loser into the keeper,
		// and sceneMerge carries no metadata: what the union put on the keeper
		// is then the only copy of it. Undoing the group again restores it.
		gr.KeeperNotes = append(gr.KeeperNotes,
			"the keeper was left as the union left it, because a loser or its subtitles could not be restored — run the undo again once that is fixed")
		return gr
	}

	unions := u.rowsIn(runs, "union", "scene "+g.Keeper)
	if len(unions) == 0 {
		gr.KeeperNotes = append(gr.KeeperNotes, "no union mutation was logged — the keeper needed nothing restored")
	}
	for _, unionRow := range unions {
		restored, edits, notes, err := u.restoreKeeper(ctx, g.Keeper, unionRow)
		gr.KeeperFields = append(gr.KeeperFields, restored...)
		gr.KeeperEdits = append(gr.KeeperEdits, edits...)
		gr.KeeperNotes = append(gr.KeeperNotes, notes...)
		if err != nil {
			gr.Errs = append(gr.Errs, err.Error())
			break
		}
	}

	if len(gr.Errs) > 0 {
		return gr
	}

	gr.RestoredVerdict = restoredVerdict(g.Steps)
	if stranded {
		// It never left the verdict it was planned under.
		gr.RestoredVerdict = g.Verdict
	}
	if u.opts.Commit {
		if err := u.l.SetOutcome(context.WithoutCancel(ctx), g.Signature, gr.RestoredVerdict, 0); err != nil {
			gr.Errs = append(gr.Errs, err.Error())
			return gr
		}
		// What that apply quarantined is undone: a later apply records its own.
		if err := u.l.ForgetApplied(context.WithoutCancel(ctx), g.Signature); err != nil {
			gr.Errs = append(gr.Errs, err.Error())
			return gr
		}
	}
	gr.Done = true
	return gr
}

// strandedScenes reports the state an older custodian could leave behind: a
// group still `certain` or `partial`, with no applying run, one of whose losers
// the log shows tagged for quarantine and never untagged. Apply refuses such a
// group (its file is already in quarantine) and prune never sees it, so undo —
// asked for it by signature — is the way out, and works from the log as it does
// for any other group.
func (u *undoer) strandedScenes(g ledger.Group) bool {
	if !plannedVerdict(g) {
		return false
	}
	for _, id := range loserIDsOf(g) {
		for _, m := range u.pending("tag", "scene "+id) {
			if sig, ok := u.claimed[id][m.RunID]; !ok || sig == g.Signature {
				return true
			}
		}
	}
	return false
}

// plannedVerdict reports a group apply could have been working on when it was
// broken off without a record: planned, never applied as far as the ledger says.
func plannedVerdict(g ledger.Group) bool {
	return g.AppliedRun == 0 && (g.Verdict == ledger.VerdictCertain || g.Verdict == ledger.VerdictPartial)
}

// loser reverses one loser scene as far as the log shows apply got with it:
// remove its tag if one was logged, move its file back to where the log says it
// came from if a move was, and move its sidecars with it. The move is found by
// file id, which moveFiles never changes — only path and basename do. runs
// collects the runs whose rows were used, for the keeper's union.
func (u *undoer) loser(ctx context.Context, g ledger.Group, sceneID string, runs map[int64]bool) UndoLoserReport {
	lr := UndoLoserReport{SceneID: sceneID}

	sc, found, err := u.client.FindScene(ctx, sceneID)
	switch {
	case err != nil:
		lr.Errs = append(lr.Errs, err.Error())
		return lr
	case !found:
		u.goneLoser(ctx, g, sceneID, &lr)
		return lr
	}
	pf := sc.PrimaryFile()
	if pf == nil {
		lr.Errs = append(lr.Errs, "scene has no file")
		return lr
	}

	// Apply moves a loser's primary file. If that is no longer the file the
	// log knows, another file of the scene may be.
	moves := u.quarantineMoves(g, pf.ID)
	for i := 0; len(moves) == 0 && i < len(sc.Files); i++ {
		if other := u.quarantineMoves(g, sc.Files[i].ID); len(other) > 0 {
			pf, moves = &sc.Files[i], other
		}
	}
	lr.FileID = pf.ID
	tags := u.pending("tag", "scene "+sceneID)
	for _, m := range append(append([]ledger.Mutation(nil), tags...), moves...) {
		runs[m.RunID] = true
	}

	inQuarantine := insideDir(pf.Path, u.opts.QuarantineDir)
	switch {
	case len(moves) == 0 && inQuarantine && len(tags) == 0:
		lr.Errs = append(lr.Errs, fmt.Sprintf(
			"no tag mutation and no move mutation is logged for this loser, yet its file %s is inside %s — left where it is", pf.Path, u.opts.QuarantineDir))
		return lr
	case len(moves) == 0 && inQuarantine:
		lr.Errs = append(lr.Errs, fmt.Sprintf(
			"no move mutation logged for this loser's current file %s, which is inside %s — the log does not say where it belongs, so it is left there, still tagged", pf.Path, u.opts.QuarantineDir))
		return lr
	case len(moves) == 0 && len(tags) == 0:
		for _, f := range sc.Files {
			if back, ok := u.returned(g, f.ID); ok {
				lr.FileID = f.ID
				lr.Notes = append(lr.Notes, fmt.Sprintf("an earlier undo already brought its file back to %s", back.To))
				u.fetchSubtitles(ctx, g, back.From, f.Path, &lr.Sidecars, &lr.Errs, &lr.Notes)
				return lr
			}
		}
		lr.Notes = append(lr.Notes, "nothing is logged that is still to undo — apply never reached this loser, or an earlier undo already brought it home")
		return lr
	}

	// Where the file goes is settled before the first write, the tag included:
	// a restore that has to be refused leaves the loser exactly as it was.
	// home: the file is out of quarantine already, so only subtitles left
	// there by it have still to follow.
	target, move, home := "", false, false
	if len(moves) > 0 {
		origin, ok := u.originFor(moves, pf.Path)
		switch {
		case !ok:
			lr.Errs = append(lr.Errs, fmt.Sprintf(
				"refusing to restore file %s: every origin the log holds for it is inside %s, and a restore never lands in quarantine — left where it is, still tagged",
				pf.ID, u.opts.QuarantineDir))
			return lr
		case pf.Path == origin:
			lr.Notes = append(lr.Notes, fmt.Sprintf("file already sits at %s, where it came from — not moved", origin))
			home = true
		case u.neverMoved(pf.Path, moves):
			lr.Notes = append(lr.Notes, fmt.Sprintf("the move apply logged failed and the file is not in quarantine (%s) — not moved", pf.Path))
		case u.renamedOutside(pf.Path, origin):
			lr.Notes = append(lr.Notes, renamedOutsideNote(pf.Path, origin, u.opts.QuarantineDir))
			home = true
		default:
			target, move = origin, true
		}
	} else {
		lr.Notes = append(lr.Notes, "apply tagged this loser and never moved its file — only the tag comes off")
	}

	var planned []sidecar.PlannedMove
	var planErr, strayErr error
	if move {
		if why := u.cannotReturn(ctx, pf.Path, target); why != "" {
			lr.Errs = append(lr.Errs, "left in quarantine, still tagged: "+why)
			return lr
		}
		if err := u.checkFree(ctx, target, sceneID); err != nil {
			lr.Errs = append(lr.Errs, fmt.Sprintf("left in quarantine, still tagged: %v", err))
			return lr
		}
		lr.From, lr.To = pf.Path, target
		if last := moves[len(moves)-1]; pf.Path != last.To {
			lr.Notes = append(lr.Notes, fmt.Sprintf(
				"file sits at %s, not where quarantine left it (%s) — restoring it anyway", pf.Path, last.To))
		}

		// Planned BEFORE the video moves back, mirroring Apply: afterwards the
		// quarantine directory no longer holds the context to tell competing
		// videos' sidecars apart. And before the tag comes off, because the plan
		// is also the check that this machine can see the loser: one it cannot
		// see stays in quarantine as it was, rather than going home without the
		// subtitles that were quarantined with it.
		planned, planErr = u.opts.Sidecars.Plan(ctx, pf.Path, target)
		if u.watch.Observe(planErr) {
			lr.Errs = append(lr.Errs, fmt.Sprintf("left in quarantine, still tagged: %v", planErr))
			return lr
		}
		var strayed []sidecar.PlannedMove
		strayed, strayErr = u.strayedSidecars(ctx, moves[len(moves)-1].To, pf.Path, target, planned)
		planned = append(planned, strayed...)
		u.noteAlreadyHome(ctx, target, &lr.Notes)
	}

	// The tag comes off first, and the file goes nowhere until it has. Moved
	// home with the tag still on, the loser would sit in the library marked as
	// something to review and delete, under a group still `quarantined`; left
	// here it is exactly as apply left it, and the undo can be run again.
	if len(tags) > 0 {
		if err := u.untag(ctx, sceneID, tags[len(tags)-1].To); err != nil {
			lr.Errs = append(lr.Errs, fmt.Sprintf("left in quarantine, still tagged: %v", err))
			return lr
		}
		lr.Untagged = true
	}
	if home {
		u.fetchSubtitles(ctx, g, moves[len(moves)-1].To, pf.Path, &lr.Sidecars, &lr.Errs, &lr.Notes)
	}
	if !move {
		return lr
	}

	if u.opts.Sidecars == nil {
		lr.Notes = append(lr.Notes, "sidecars: no library access configured, so subtitles beside this file stay where they are")
	}

	if err := u.do(ctx, ledger.Mutation{
		Kind: "undo:move", Target: "file " + pf.ID, From: pf.Path, To: target, Note: "moveFiles",
	}, func(ctx context.Context) error {
		return u.client.MoveFiles(ctx, []string{pf.ID},
			stash.MoveTarget{Folder: pathmap.Dir(target), Basename: pathmap.Base(target)})
	}); err != nil {
		lr.Errs = append(lr.Errs, err.Error())
		return lr
	}
	lr.MovedBack = true

	u.settleSubtitles(ctx, g, planned, errors.Join(planErr, strayErr), &lr.Sidecars, &lr.Errs, &lr.Notes)
	return lr
}

// returned is the undo:move that brought a file of this group home in an
// earlier undo, which left the group on record: a subtitle would not follow,
// or the run ended first. False for a file apply never moved for this group,
// or one that has been quarantined again since.
func (u *undoer) returned(g ledger.Group, fileID string) (ledger.Mutation, bool) {
	target := "file " + fileID
	if len(u.pending("move", target)) > 0 {
		return ledger.Mutation{}, false
	}
	owners, _ := u.l.AppliedBy(context.Background(), fileID)
	ours := slices.Contains(owners, g.Signature)
	var back ledger.Mutation
	found := false
	for _, m := range u.log {
		if m.Target != target {
			continue
		}
		switch {
		case m.Kind == "move" && g.AppliedRun != 0 && m.RunID == g.AppliedRun:
			ours = true
		case m.Kind == "undo:move" && m.OK != nil && *m.OK:
			back, found = m, true
		}
	}
	return back, ours && found
}

// fetchSubtitles brings a video that is home already the subtitles it left at
// left, in quarantine.
func (u *undoer) fetchSubtitles(ctx context.Context, g ledger.Group, left, at string, moves *[]SidecarMove, errs, notes *[]string) {
	planned, err := u.strayedSidecars(ctx, left, at, at, nil)
	u.settleSubtitles(ctx, g, planned, err, moves, errs, notes)
}

// settleSubtitles moves the planned subtitles after their video. One that
// would not move, or a folder that could not be looked at, is an error: the
// group then stays on record and the same undo, run again, fetches it. A dry
// run only notes it, and so does the undo of a group that was never on record,
// which could not be found a second time.
func (u *undoer) settleSubtitles(ctx context.Context, g ledger.Group, planned []sidecar.PlannedMove, lookErr error, moves *[]SidecarMove, errs, notes *[]string) {
	*moves = append(*moves, u.resolveSidecars(ctx, planned)...)
	var open []string
	if lookErr != nil {
		open = append(open, fmt.Sprintf("could not inspect sidecars: %v", lookErr))
	}
	var done, failed int
	sidecarTally(*moves, &done, &failed)
	if failed > 0 {
		open = append(open, fmt.Sprintf("%d of %d subtitles could not be moved back", failed, done+failed))
	}
	if !u.opts.Commit || plannedVerdict(g) {
		*notes = append(*notes, open...)
		return
	}
	for _, o := range open {
		*errs = append(*errs, o+" — the group stays on record; run the undo again once that is fixed")
	}
}

// strayedSidecars plans the subtitles that belong with a loser but are not
// beside its file as it sits now: still at left, where the video was in
// quarantine, after the video was moved on from there (by hand, or within
// quarantine). Nothing is taken from a place another video now occupies, and
// a subtitle already planned is not planned twice.
func (u *undoer) strayedSidecars(ctx context.Context, left, at, dst string, planned []sidecar.PlannedMove) ([]sidecar.PlannedMove, error) {
	if u.opts.Sidecars == nil || left == "" || left == at || !insideDir(left, u.opts.QuarantineDir) {
		return nil, nil
	}
	state, err := u.opts.Sidecars.Find(ctx, left, 0)
	if err == nil && state != sidecar.FileAbsent {
		return nil, nil // another video sits there now, and those subtitles are its own
	}
	var found []sidecar.PlannedMove
	if err == nil {
		found, err = u.opts.Sidecars.PlanLeftBehind(ctx, left, dst)
	}
	if err != nil {
		return nil, fmt.Errorf("looking for subtitles left at %s: %w", left, err)
	}
	var out []sidecar.PlannedMove
	for _, m := range found {
		if !slices.ContainsFunc(planned, func(p sidecar.PlannedMove) bool { return p.SrcStash == m.SrcStash }) {
			out = append(out, m)
		}
	}
	return out, nil
}

// noteAlreadyHome names the subtitles already beside where the video goes
// back: a move into quarantine that failed, or one brought back by hand.
// They stay where they are.
func (u *undoer) noteAlreadyHome(ctx context.Context, target string, notes *[]string) {
	if u.opts.Sidecars == nil {
		return
	}
	there, err := u.opts.Sidecars.PlanLeftBehind(ctx, target, target)
	if err != nil {
		return
	}
	for _, m := range there {
		*notes = append(*notes, fmt.Sprintf("subtitle %s is already beside where the video goes back — left there", m.SrcStash))
	}
}

// renamedOutside: the file is out of quarantine already, under another name
// than it came from, and the server cannot rename it back. Brought out by
// hand, it is home enough.
func (u *undoer) renamedOutside(at, origin string) bool {
	_, fixed := u.client.(server.NoRename)
	return fixed && pathmap.Base(at) != pathmap.Base(origin) && !insideDir(at, u.opts.QuarantineDir)
}

func renamedOutsideNote(at, origin, dir string) string {
	return fmt.Sprintf("file sits outside %s at %s; going back to %s would rename it, which this server cannot do — left where it is", dir, at, origin)
}

// cannotReturn says why a file at from cannot be moved back to target on a
// server that cannot rename and does not create folders, or "". Asked before
// the first write, the tag included, so a refused restore leaves the loser
// exactly as it was.
func (u *undoer) cannotReturn(ctx context.Context, from, target string) string {
	nr, ok := u.client.(server.NoRename)
	if !ok {
		return ""
	}
	if pathmap.Base(from) != pathmap.Base(target) {
		return fmt.Sprintf("it is named %s now and was %s, and this server cannot rename a file as it moves it — rename it by hand, sync, and undo again",
			pathmap.Base(from), pathmap.Base(target))
	}
	why, err := nr.UsableFolder(ctx, pathmap.Dir(target))
	if err != nil {
		return err.Error()
	}
	if why != "" {
		return "the folder it came from cannot take it back: " + why
	}
	return ""
}

// checkFree refuses the restore when a different file already occupies the
// loser's original path — REBUILD.md §4.4's Reversal paragraph. Best-effort:
// a lookup failure does not block the restore, since it would otherwise turn
// a transient Stash error into data left stranded in quarantine.
func (u *undoer) checkFree(ctx context.Context, originalPath, sceneID string) error {
	scenes, _, err := u.client.FindScenes(ctx, stash.SceneFilter{PathContains: originalPath}, 1, 50)
	if err != nil {
		return nil
	}
	for _, sc := range scenes {
		if sc.ID == sceneID {
			continue
		}
		for _, f := range sc.Files {
			if f.Path == originalPath {
				return fmt.Errorf("refusing to move: scene %s already has a file at %s", sc.ID, originalPath)
			}
		}
	}
	return nil
}

func (u *undoer) untag(ctx context.Context, sceneID, tagName string) error {
	return u.do(ctx, ledger.Mutation{
		Kind: "undo:tag", Target: "scene " + sceneID, From: tagName, Note: "bulkSceneUpdate REMOVE",
	}, func(ctx context.Context) error {
		tagID, err := u.ensureTag(ctx, tagName)
		if err != nil {
			return err
		}
		return u.client.RemoveSceneTags(ctx, []string{tagID}, sceneID)
	})
}

func (u *undoer) ensureTag(ctx context.Context, name string) (string, error) {
	if u.tagID != "" {
		return u.tagID, nil
	}
	id, err := u.client.EnsureTag(ctx, name)
	if err != nil {
		return "", fmt.Errorf("reclaim: resolving tag %s: %w", name, err)
	}
	u.tagID = id
	return id, nil
}

// resolveSidecars applies the planned companion-file moves after the
// video's own move-back succeeded, and logs each one — a dry run only
// records the plan. Shared by a loser scene's restore (loser) and a
// multifile file's restore (movedFileBack).
func (u *undoer) resolveSidecars(ctx context.Context, planned []sidecar.PlannedMove) []SidecarMove {
	out := make([]SidecarMove, len(planned))
	for i, m := range planned {
		out[i] = SidecarMove{From: m.SrcStash, To: m.DstStash}
	}
	if !u.opts.Commit || len(planned) == 0 {
		return out
	}
	// As in apply: a video and its subtitles are one step to an interrupt.
	ctx = context.WithoutCancel(ctx)

	res := u.opts.Sidecars.Apply(ctx, planned)
	outcome := make(map[string]SidecarMove, len(planned))
	for _, m := range res.Moved {
		outcome[m.SrcStash] = SidecarMove{From: m.SrcStash, To: m.DstStash, Done: true}
	}
	for _, s := range res.Skipped {
		outcome[s.Move.SrcStash] = SidecarMove{From: s.Move.SrcStash, To: s.Move.DstStash, Note: s.Reason}
	}
	for _, f := range res.Failed {
		outcome[f.Move.SrcStash] = SidecarMove{From: f.Move.SrcStash, To: f.Move.DstStash, Note: f.Err.Error(), Failed: true}
	}

	for i, m := range out {
		if got, ok := outcome[m.From]; ok {
			out[i] = got
		}
		u.logSidecar(ctx, out[i])
	}
	return out
}

// multifileGroup reverses the multifile shape of apply (REBUILD.md's Phase
// 5b): every moved file comes back to its recorded path, then the scene's
// primary file is restored to whatever the applying run's "primary"
// mutation recorded as From — the primary before that run touched it.
// There is no tag to remove and no union to undo: multifile carries no
// metadata onto anything, and the group's only scene is the one it acts on.
func (u *undoer) multifileGroup(ctx context.Context, g ledger.Group) (gr MultifileUndoReport) {
	gr = MultifileUndoReport{Signature: g.Signature}
	defer func() {
		if gr.Done {
			gr.Plan = planDigest(gr)
		}
	}()
	if len(g.SceneIDs) != 1 {
		gr.Skipped, gr.Reason = true, fmt.Sprintf("multifile group has %d scenes, want 1", len(g.SceneIDs))
		return gr
	}
	sceneID := g.SceneIDs[0]
	gr.SceneID = sceneID

	notQuarantined := fmt.Sprintf("verdict is %q, not quarantined — refusing to undo", g.Verdict)
	switch {
	case plannedVerdict(g):
		// Possibly the stranded state (strandedScenes); only the scene's files
		// can say, since the multifile shape logs no tag.
	case g.Verdict != ledger.VerdictQuarantined:
		gr.Skipped, gr.Reason = true, notQuarantined
		return gr
	case g.AppliedRun == 0:
		gr.Skipped, gr.Reason = true, "no applying run is recorded for this group"
		return gr
	}

	sc, found, err := u.client.FindScene(ctx, sceneID)
	switch {
	case err != nil:
		gr.Errs = append(gr.Errs, err.Error())
		return gr
	case !found:
		gr.Skipped, gr.Reason = true, "scene is gone from Stash since it was quarantined"
		return gr
	}

	runs := map[int64]bool{}
	if g.AppliedRun != 0 {
		runs[g.AppliedRun] = true
	}
	moves := make(map[string][]ledger.Mutation, len(sc.Files))
	for _, f := range sc.Files {
		if m := u.quarantineMoves(g, f.ID); len(m) > 0 {
			moves[f.ID] = m
			for _, row := range m {
				runs[row.RunID] = true
			}
		}
	}
	stranded := g.Verdict != ledger.VerdictQuarantined
	if stranded {
		if len(moves) == 0 {
			gr.Skipped, gr.Reason = true, notQuarantined
			return gr
		}
		gr.Notes = append(gr.Notes, notRecordedNote)
	}

	for _, f := range sc.Files {
		if u.watch.Stopped() != nil || ctx.Err() != nil {
			break
		}
		if len(moves[f.ID]) == 0 {
			// Brought home by an earlier undo, or the file this group kept as
			// primary, which never moved.
			if back, ok := u.returned(g, f.ID); ok {
				mv := UndoMovedFile{FileID: f.ID, Notes: []string{fmt.Sprintf("an earlier undo already brought this file back to %s", back.To)}}
				u.fetchSubtitles(ctx, g, back.From, f.Path, &mv.Sidecars, &mv.Errs, &mv.Notes)
				gr.Moved = append(gr.Moved, mv)
			}
			continue
		}
		gr.Moved = append(gr.Moved, u.movedFileBack(ctx, g, sceneID, f, moves[f.ID]))
	}
	for _, m := range gr.Moved {
		gr.Errs = append(gr.Errs, m.Errs...)
	}
	if u.watch.Stopped() != nil {
		// The run is over; the primary is not restored around files that are
		// still in quarantine.
		return gr
	}
	if ctx.Err() != nil {
		gr.Errs = append(gr.Errs, "interrupted before the scene's primary file was restored — the group is still on record; run the undo again to finish it")
		return gr
	}
	// A group apply broke off right after switching the primary has no move to
	// show and still has that to put back.
	primaries := u.rowsIn(runs, "primary", "scene "+sceneID)
	if len(gr.Moved) == 0 && len(primaries) == 0 {
		gr.Skipped, gr.Reason = true, "no move mutation logged for this group's files"
		return gr
	}
	if len(gr.Errs) > 0 {
		// As for a group of scenes: the primary is not handed back to a file
		// that is still in quarantine, where prune will one day delete it.
		gr.Notes = append(gr.Notes,
			"the scene's primary file was left as apply set it, because a file or its subtitles could not be restored — run the undo again once that is fixed")
		return gr
	}

	if len(primaries) == 0 {
		gr.Notes = append(gr.Notes, "no primary mutation was logged — the scene's primary file needed no restoring")
	}
	for _, primaryRow := range primaries {
		if err := u.restorePrimary(ctx, sceneID, primaryRow.To, primaryRow.From); err != nil {
			gr.Errs = append(gr.Errs, err.Error())
			break
		}
		gr.PrimaryRestored = true
		if primaryRow.From != "" {
			gr.Primary = primaryRow.From
		}
	}

	if len(gr.Errs) > 0 {
		return gr
	}

	gr.RestoredVerdict = restoredVerdict(g.Steps)
	if stranded {
		gr.RestoredVerdict = g.Verdict
	}
	if u.opts.Commit {
		if err := u.l.SetOutcome(context.WithoutCancel(ctx), g.Signature, gr.RestoredVerdict, 0); err != nil {
			gr.Errs = append(gr.Errs, err.Error())
			return gr
		}
		if err := u.l.ForgetApplied(context.WithoutCancel(ctx), g.Signature); err != nil {
			gr.Errs = append(gr.Errs, err.Error())
			return gr
		}
	}
	gr.Done = true
	return gr
}

// movedFileBack reverses one multifile file's quarantine move: no tag to
// remove — multifile never tags — just the file and its sidecars back to
// where the move mutation recorded them.
func (u *undoer) movedFileBack(ctx context.Context, g ledger.Group, sceneID string, f stash.File, moves []ledger.Mutation) UndoMovedFile {
	mv := UndoMovedFile{FileID: f.ID}

	// As for a loser scene (loser): where the file goes is the earliest origin
	// the log holds outside quarantine, and a file that never got there is left.
	target, ok := u.originFor(moves, f.Path)
	switch {
	case !ok:
		mv.Errs = append(mv.Errs, fmt.Sprintf(
			"refusing to restore file %s: every origin the log holds for it is inside %s, and a restore never lands in quarantine — left where it is",
			f.ID, u.opts.QuarantineDir))
		return mv
	case f.Path == target:
		mv.Notes = append(mv.Notes, fmt.Sprintf("file already sits at %s, where it came from — not moved", target))
		u.fetchSubtitles(ctx, g, moves[len(moves)-1].To, f.Path, &mv.Sidecars, &mv.Errs, &mv.Notes)
		return mv
	case u.neverMoved(f.Path, moves):
		mv.Notes = append(mv.Notes, fmt.Sprintf("the move apply logged failed and the file is not in quarantine (%s) — not moved", f.Path))
		return mv
	case u.renamedOutside(f.Path, target):
		mv.Notes = append(mv.Notes, renamedOutsideNote(f.Path, target, u.opts.QuarantineDir))
		u.fetchSubtitles(ctx, g, moves[len(moves)-1].To, f.Path, &mv.Sidecars, &mv.Errs, &mv.Notes)
		return mv
	}
	if why := u.cannotReturn(ctx, f.Path, target); why != "" {
		mv.Errs = append(mv.Errs, "left in quarantine: "+why)
		return mv
	}
	mv.From, mv.To = f.Path, target
	if last := moves[len(moves)-1]; f.Path != last.To {
		mv.Notes = append(mv.Notes, fmt.Sprintf(
			"file sits at %s, not where quarantine left it (%s) — restoring it anyway", f.Path, last.To))
	}

	if err := u.checkFree(ctx, target, sceneID); err != nil {
		mv.Errs = append(mv.Errs, err.Error())
		return mv
	}

	// Planned BEFORE the video moves back, mirroring Apply: afterwards the
	// quarantine directory no longer holds the context to tell competing
	// videos' sidecars apart.
	planned, planErr := u.opts.Sidecars.Plan(ctx, f.Path, target)
	if u.watch.Observe(planErr) {
		mv.Errs = append(mv.Errs, fmt.Sprintf("left in quarantine: %v", planErr))
		return mv
	}
	strayed, strayErr := u.strayedSidecars(ctx, moves[len(moves)-1].To, f.Path, target, planned)
	planned = append(planned, strayed...)
	u.noteAlreadyHome(ctx, target, &mv.Notes)
	if u.opts.Sidecars == nil {
		mv.Notes = append(mv.Notes, "sidecars: no library access configured, so subtitles beside this file stay where they are")
	}

	if err := u.do(ctx, ledger.Mutation{
		Kind: "undo:move", Target: "file " + f.ID, From: f.Path, To: target, Note: "moveFiles",
	}, func(ctx context.Context) error {
		return u.client.MoveFiles(ctx, []string{f.ID},
			stash.MoveTarget{Folder: pathmap.Dir(target), Basename: pathmap.Base(target)})
	}); err != nil {
		mv.Errs = append(mv.Errs, err.Error())
		return mv
	}
	mv.MovedBack = true

	u.settleSubtitles(ctx, g, planned, errors.Join(planErr, strayErr), &mv.Sidecars, &mv.Errs, &mv.Notes)
	return mv
}

// restorePrimary sets the scene's primary file back to what it was before
// apply changed it — the "primary" mutation's From value (REBUILD.md's
// task: "record it in the mutation log from_value"). current is that same
// mutation's To value, i.e. what is primary right now; an empty previous
// means apply never changed the primary, so there is nothing to send.
func (u *undoer) restorePrimary(ctx context.Context, sceneID, current, previous string) error {
	if previous == "" {
		return nil
	}
	return u.do(ctx, ledger.Mutation{
		Kind: "undo:primary", Target: "scene " + sceneID, From: current, To: previous, Note: "SetPrimaryFile",
	}, func(ctx context.Context) error { return u.client.SetPrimaryFile(ctx, sceneID, previous) })
}

func (u *undoer) logSidecar(ctx context.Context, m SidecarMove) {
	ctx = context.WithoutCancel(ctx)
	id, err := u.l.AppendMutation(ctx, ledger.Mutation{
		RunID: u.runID, Kind: "undo:sidecar", Target: pathmap.Base(m.From), From: m.From, To: m.To,
	})
	if err != nil {
		return
	}
	_ = u.l.MarkMutation(ctx, id, m.Done, m.Note)
}

// restoreKeeper decodes the union mutation's before/after JSON and writes
// back only the fields whose current value still matches what the union
// left (§4.4's Reversal paragraph); anything edited since is skipped with a
// note, never overwritten.
func (u *undoer) restoreKeeper(ctx context.Context, keeperID string, unionRow ledger.Mutation) ([]string, []FieldEdit, []string, error) {
	var before, after fieldSnapshot
	if err := json.Unmarshal([]byte(unionRow.From), &before); err != nil {
		return nil, nil, nil, fmt.Errorf("reclaim: decoding union before-state: %w", err)
	}
	if err := json.Unmarshal([]byte(unionRow.To), &after); err != nil {
		return nil, nil, nil, fmt.Errorf("reclaim: decoding union after-state: %w", err)
	}

	sc, found, err := u.client.FindScene(ctx, keeperID)
	if err != nil {
		return nil, nil, nil, err
	}
	if !found {
		// Merged away or deleted by hand: there is no keeper left to restore,
		// and the losers are already home.
		return nil, nil, []string{fmt.Sprintf("keeper %s is gone from Stash — its fields are not restored", keeperID)}, nil
	}

	update, clearFields, restored, notes := diffRestore(sc, before, after)
	edits := labelsOf(sc).edits(restored, stillSet(after, update), before)

	if len(restored) > len(clearFields) {
		update.ID = keeperID
		if err := u.do(ctx, ledger.Mutation{
			Kind: "undo:union", Target: "scene " + keeperID,
			To: strings.Join(restored, ", "), Note: "sceneUpdate",
		}, func(ctx context.Context) error { return u.client.UpdateScene(ctx, update) }); err != nil {
			return restored, edits, notes, err
		}
	}
	if len(clearFields) > 0 {
		if err := u.do(ctx, ledger.Mutation{
			Kind: "undo:union", Target: "scene " + keeperID,
			To: strings.Join(clearFields, ", "), Note: "clearSceneFields",
		}, func(ctx context.Context) error { return u.client.ClearSceneFields(ctx, keeperID, clearFields...) }); err != nil {
			return restored, edits, notes, err
		}
	}

	return restored, edits, notes, nil
}

// stillSet is after without the custom fields an undo leaves alone.
func stillSet(after fieldSnapshot, update stash.SceneUpdate) fieldSnapshot {
	if update.CustomFields != nil {
		kept := map[string]any{}
		for _, k := range update.CustomFields.Remove {
			kept[k] = after.CustomFields[k]
		}
		after.CustomFields = kept
	}
	return after
}

// diffRestore compares the keeper's current values against what the union
// left (after) and builds the SceneUpdate that puts back what it found
// (before). A list field whose recorded before-value is empty cannot be
// expressed through SceneUpdate — it omits empty fields so a partial update
// stays non-destructive — so its name goes in clearFields for
// ClearSceneFields instead, which always sends the field.
func diffRestore(cur *stash.Scene, before, after fieldSnapshot) (u stash.SceneUpdate, clearFields, restored, notes []string) {
	str := func(name, curVal string, afterVal, beforeVal *string, set func(*string)) {
		if afterVal == nil {
			return
		}
		if curVal != *afterVal {
			notes = append(notes, fmt.Sprintf("%s: edited since apply — left alone", name))
			return
		}
		set(beforeVal)
		restored = append(restored, name)
	}

	curStudio := ""
	if cur.Studio != nil {
		curStudio = cur.Studio.ID
	}

	str("title", cur.Title, after.Title, before.Title, func(v *string) { u.Title = v })
	str("code", cur.Code, after.Code, before.Code, func(v *string) { u.Code = v })
	str("date", cur.Date, after.Date, before.Date, func(v *string) { u.Date = v })
	str("details", cur.Details, after.Details, before.Details, func(v *string) { u.Details = v })
	str("director", cur.Director, after.Director, before.Director, func(v *string) { u.Director = v })
	str("production_date", cur.ProductionDate, after.ProductionDate, before.ProductionDate, func(v *string) { u.ProductionDate = v })
	str("studio_id", curStudio, after.StudioID, before.StudioID, func(v *string) { u.StudioID = v })

	if after.Rating100 != nil {
		switch {
		case !equalIntPtr(cur.Rating100, after.Rating100):
			notes = append(notes, "rating100: edited since apply — left alone")
		case before.Rating100 == nil:
			clearFields = append(clearFields, "rating100")
			restored = append(restored, "rating100")
		default:
			u.Rating100 = before.Rating100
			restored = append(restored, "rating100")
		}
	}

	if after.Organized != nil {
		if cur.Organized != *after.Organized {
			notes = append(notes, "organized: edited since apply — left alone")
		} else {
			u.Organized = before.Organized
			restored = append(restored, "organized")
		}
	}

	list := func(name string, curVal, afterVal, beforeVal []string, set func([]string)) {
		if afterVal == nil {
			return
		}
		if !sameSet(curVal, afterVal) {
			notes = append(notes, fmt.Sprintf("%s: edited since apply — left alone", name))
			return
		}
		if len(beforeVal) == 0 {
			clearFields = append(clearFields, name)
		} else {
			set(beforeVal)
		}
		restored = append(restored, name)
	}
	list("urls", cur.URLs, after.URLs, before.URLs, func(v []string) { u.URLs = v })
	list("tag_ids", tagIDsOf(cur.Tags), after.TagIDs, before.TagIDs, func(v []string) { u.TagIDs = v })
	list("performer_ids", performerIDsOf(cur.Performers), after.PerformerIDs, before.PerformerIDs, func(v []string) { u.PerformerIDs = v })
	list("gallery_ids", galleryIDsOf(cur.Galleries), after.GalleryIDs, before.GalleryIDs, func(v []string) { u.GalleryIDs = v })

	if after.StashIDs != nil {
		if !sameStashIDs(cur.StashIDs, after.StashIDs) {
			notes = append(notes, "stash_ids: edited since apply — left alone")
		} else {
			if len(before.StashIDs) == 0 {
				clearFields = append(clearFields, "stash_ids")
			} else {
				u.StashIDs = before.StashIDs
			}
			restored = append(restored, "stash_ids")
		}
	}

	if after.Groups != nil {
		switch {
		case !sameGroups(groupsOf(cur.Groups), after.Groups):
			notes = append(notes, "groups: edited since apply — left alone")
		case len(before.Groups) == 0:
			clearFields = append(clearFields, "groups")
			restored = append(restored, "groups")
		default:
			u.Groups = before.Groups
			restored = append(restored, "groups")
		}
	}

	var added []string
	for _, k := range slices.Sorted(maps.Keys(after.CustomFields)) {
		if v, ok := cur.CustomFields[k]; ok && sameJSON(v, after.CustomFields[k]) {
			added = append(added, k)
		} else {
			notes = append(notes, fmt.Sprintf("custom field %q: edited since apply — left alone", k))
		}
	}
	if len(added) > 0 {
		u.CustomFields = &stash.CustomFieldsUpdate{Remove: added}
		restored = append(restored, "custom_fields")
	}

	return u, clearFields, restored, notes
}

// sameJSON compares two custom field values as Stash would send them: one
// has been through the ledger, the other has not.
func sameJSON(a, b any) bool {
	ja, errA := json.Marshal(a)
	jb, errB := json.Marshal(b)
	return errA == nil && errB == nil && bytes.Equal(ja, jb)
}

func sameGroups(a, b []stash.SceneGroupInput) bool {
	keys := func(gs []stash.SceneGroupInput) []string {
		out := make([]string, len(gs))
		for i, g := range gs {
			out[i] = g.GroupID + "\x00"
			if g.SceneIndex != nil {
				out[i] += strconv.Itoa(*g.SceneIndex)
			}
		}
		return out
	}
	return sameSet(keys(a), keys(b))
}

func equalIntPtr(a, b *int) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}

// sameSet compares two string slices as sets: order does not survive a round
// trip through Stash, so restoring must not treat a reorder as an edit.
func sameSet(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	sa, sb := append([]string(nil), a...), append([]string(nil), b...)
	sort.Strings(sa)
	sort.Strings(sb)
	return slices.Equal(sa, sb)
}

func sameStashIDs(a, b []stash.StashID) bool {
	if len(a) != len(b) {
		return false
	}
	key := func(s stash.StashID) string { return s.Endpoint + "\x00" + s.ID }
	sa := make([]string, len(a))
	for i, s := range a {
		sa[i] = key(s)
	}
	sb := make([]string, len(b))
	for i, s := range b {
		sb[i] = key(s)
	}
	sort.Strings(sa)
	sort.Strings(sb)
	return slices.Equal(sa, sb)
}

// findRow returns the first row of kind whose Target matches, in the order
// MutationsByRun returned them.
func findRow(rows []ledger.Mutation, kind, target string) (ledger.Mutation, bool) {
	for _, m := range rows {
		if m.Kind == kind && m.Target == target {
			return m, true
		}
	}
	return ledger.Mutation{}, false
}

func loserIDsOf(g ledger.Group) []string {
	out := make([]string, 0, len(g.SceneIDs))
	for _, id := range g.SceneIDs {
		if id != g.Keeper {
			out = append(out, id)
		}
	}
	return out
}

// restoredVerdict infers the verdict a group had before apply quarantined
// it. A "completeness" step (internal/keeper.Rules.Eligible) means
// plan restricted the keeper pool to canonical-matching copies, which only
// happens for a `partial` group; anything else was `certain`. The verdict
// itself is not recoverable — SetOutcome overwrites it — so this is a
// best-effort inference, not a stored fact.
func restoredVerdict(steps []ledger.Step) string {
	for _, s := range steps {
		if s.Rule == "completeness" {
			return ledger.VerdictPartial
		}
	}
	return ledger.VerdictCertain
}

// do sends one write (sendLogged), unless the run was interrupted before it.
// A dry run sends nothing and logs nothing.
func (u *undoer) do(ctx context.Context, m ledger.Mutation, send func(context.Context) error) error {
	if !u.opts.Commit {
		return nil
	}
	if err := interruptedBefore(ctx, m); err != nil {
		return err
	}
	m.RunID = u.runID
	return sendLogged(ctx, u.l, m, send)
}

// goneLoser is a loser scene gone from Stash: nothing to reverse when apply
// never reached it, or when its file lives on under another scene; otherwise
// an error.
func (u *undoer) goneLoser(ctx context.Context, g ledger.Group, sceneID string, lr *UndoLoserReport) {
	// Gone before apply did anything to it (deleted by hand): nothing to
	// reverse, and the group can still be released.
	applied, err := u.l.AppliedFiles(ctx, g.Signature)
	if err != nil {
		lr.Errs = append(lr.Errs, err.Error())
		return
	}
	var mine []ledger.AppliedFile
	for _, f := range applied {
		if f.SceneID == sceneID {
			mine = append(mine, f)
		}
	}
	touched := len(mine) > 0 || len(u.pending("tag", "scene "+sceneID)) > 0
	if !touched {
		lr.Notes = append(lr.Notes, "scene is gone from Stash; apply had not reached it, so there is nothing to reverse")
		return
	}
	// Its file kept under another scene: nothing to bring back, and the
	// group can be released.
	for _, f := range mine {
		if back, ok := u.returned(g, f.FileID); ok {
			scenes, _, err := u.client.FindScenes(ctx, stash.SceneFilter{PathContains: back.To}, 1, 50)
			if err != nil {
				lr.Errs = append(lr.Errs, err.Error())
				return
			}
			for _, sc := range scenes {
				for _, sf := range sc.Files {
					if sf.ID == f.FileID {
						lr.FileID = sf.ID
						lr.Notes = append(lr.Notes, fmt.Sprintf("scene was merged away; an earlier undo already brought its file back to %s, on scene %s", sf.Path, sc.ID))
						u.fetchSubtitles(ctx, g, back.From, sf.Path, &lr.Sidecars, &lr.Errs, &lr.Notes)
						return
					}
				}
			}
		}
		if other, path, err := u.l.FileLivesOn(ctx, f.FileID, sceneID); err == nil && other != "" {
			if insideDir(path, u.opts.QuarantineDir) {
				u.leftoverBack(ctx, g, f.FileID, path, lr)
				return
			}
			lr.Notes = append(lr.Notes, fmt.Sprintf("scene is gone from Stash; its file lives on under scene %s at %s, left as it is", other, path))
			return
		}
		scenes, _, err := u.client.FindScenes(ctx, stash.SceneFilter{PathContains: f.Path}, 1, 50)
		if err != nil {
			lr.Errs = append(lr.Errs, err.Error())
			return
		}
		for _, sc := range scenes {
			for _, sf := range sc.Files {
				if sf.ID == f.FileID {
					if insideDir(sf.Path, u.opts.QuarantineDir) {
						u.leftoverBack(ctx, g, sf.ID, sf.Path, lr)
						return
					}
					lr.Notes = append(lr.Notes, fmt.Sprintf("scene is gone from Stash; its file lives on under scene %s at %s, left as it is", sc.ID, sf.Path))
					return
				}
			}
		}
	}
	// Its files are gone too (deleted from quarantine by hand): nothing to
	// bring back. The keeper stays held to the copy, and the group is released.
	last, err := u.l.LastFiles(ctx, []string{sceneID})
	if err != nil {
		lr.Errs = append(lr.Errs, err.Error())
		return
	}
	durations := comparedLengths(mine, last[sceneID])
	if len(durations) == 0 {
		lr.Errs = append(lr.Errs, "scene is gone from Stash since it was quarantined, and its length was never seen")
		return
	}
	if u.opts.Commit && g.Keeper != "" {
		if err := u.l.RecordMergedFor(context.WithoutCancel(ctx), g.Keeper, g.SceneIDs, durations, nil, u.runID); err != nil {
			lr.Errs = append(lr.Errs, err.Error())
			return
		}
	}
	lr.Notes = append(lr.Notes, "scene is gone from Stash with its file; nothing to bring back — the keeper stays held to its length")
}

// leftoverBack brings home a loser's file that lives on, merged into another
// scene (an interrupted prune, or by hand), inside quarantine: the merge
// cannot be undone, but the file can leave quarantine, where nothing would
// ever take it out again.
func (u *undoer) leftoverBack(ctx context.Context, g ledger.Group, fileID, path string, lr *UndoLoserReport) {
	moves := u.quarantineMoves(g, fileID)
	origin, ok := u.originFor(moves, path)
	if len(moves) == 0 || !ok {
		lr.Errs = append(lr.Errs, fmt.Sprintf("file %s hangs off keeper %s inside %s and the log does not say where it came from — move it out by hand", fileID, g.Keeper, u.opts.QuarantineDir))
		return
	}
	if why := u.cannotReturn(ctx, path, origin); why != "" {
		lr.Errs = append(lr.Errs, fmt.Sprintf("file %s stays inside %s: %s", fileID, u.opts.QuarantineDir, why))
		return
	}
	planned, planErr := u.opts.Sidecars.Plan(ctx, path, origin)
	if u.watch.Observe(planErr) {
		lr.Errs = append(lr.Errs, fmt.Sprintf("file %s stays inside %s: %v", fileID, u.opts.QuarantineDir, planErr))
		return
	}
	strayed, strayErr := u.strayedSidecars(ctx, moves[len(moves)-1].To, path, origin, planned)
	planned = append(planned, strayed...)
	if err := u.do(ctx, ledger.Mutation{
		Kind: "undo:move", Target: "file " + fileID, From: path, To: origin, Note: "moveFiles",
	}, func(ctx context.Context) error {
		return u.client.MoveFiles(ctx, []string{fileID}, stash.MoveTarget{Folder: pathmap.Dir(origin), Basename: pathmap.Base(origin)})
	}); err != nil {
		lr.Errs = append(lr.Errs, err.Error())
		return
	}
	lr.MovedBack = true
	lr.FileID, lr.From, lr.To = fileID, path, origin
	lr.Notes = append(lr.Notes, fmt.Sprintf("scene was merged away; its file left quarantine for %s and stays on the scene now holding it", origin))
	u.settleSubtitles(ctx, g, planned, errors.Join(planErr, strayErr), &lr.Sidecars, &lr.Errs, &lr.Notes)
}
