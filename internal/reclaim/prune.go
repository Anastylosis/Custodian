package reclaim

import (
	"context"
	"errors"
	"fmt"
	"path"
	"slices"
	"strings"
	"time"

	"github.com/Anastylosis/Custodian/internal/confirm"
	"github.com/Anastylosis/Custodian/internal/ledger"
	"github.com/Anastylosis/Custodian/internal/server"
	"github.com/Anastylosis/Custodian/internal/sidecar"
	stash "github.com/Anastylosis/stash-go"
)

// DefaultAge is how long a quarantined group waits before Prune will touch
// it (REBUILD.md §0: "prune merges and deletes after 30 days").
const DefaultAge = 30 * 24 * time.Hour

// PruneOptions configures Prune. The zero value is a dry run over anything
// quarantined more than DefaultAge ago.
type PruneOptions struct {
	Age time.Duration
	// QuarantineDir is the directory apply moved the files into, in the
	// server's path notation. Prune deletes nothing that is not inside it.
	QuarantineDir string
	BackupDir     string
	Tag           string
	Commit        bool
	Limit         int
	// Sidecars settles the subtitles of every video prune deletes: one the
	// keeper lacks follows it, one the keeper already has goes with the
	// video. nil leaves them in quarantine and says so in the report.
	Sidecars *sidecar.Mover
	// SubmitFingerprints tells the stash-boxes the keeper is linked on about
	// every copy, before the copies are deleted.
	SubmitFingerprints bool
}

func (o PruneOptions) withDefaults() PruneOptions {
	if o.Age == 0 {
		o.Age = DefaultAge
	}
	if o.QuarantineDir == "" {
		o.QuarantineDir = DefaultQuarantineDir
	}
	if o.Tag == "" {
		o.Tag = DefaultTag
	}
	if o.BackupDir == "" {
		o.BackupDir = DefaultBackupDir()
	}
	return o
}

// PruneReport is what one Prune run did, or would have done.
type PruneReport struct {
	DryRun bool
	// DiskUnchecked is a dry run that could not see the library: --commit
	// refuses (ErrNoDiskCheck).
	DiskUnchecked bool
	RunID         int64
	Age           time.Duration
	QuarantineDir string
	Tag           string
	Backup        BackupStep
	Groups        []PruneGroup
	// BeyondLimit counts groups not looked at because --limit was reached.
	BeyondLimit int
	// ChangesFile is where the append-only changes JSON landed, beside the
	// backup. Prune is not undoable — the verified backup is its reversal —
	// but the entry still records what was merged and deleted.
	ChangesFile string
	ChangesErr  string
}

// PruneGroup is one quarantined group's outcome: the merge that folded its
// losers into the keeper and the delete that freed their bytes.
type PruneGroup struct {
	Signature string
	Keeper    string
	AppliedAt string
	Skipped   bool
	Reason    string
	Rescued   []string
	Losers    []PruneLoser
	// Leftovers are files an earlier prune's sceneMerge left on the keeper when
	// the deleteFiles after it failed: their loser scenes no longer exist, so
	// they are deleted without a merge (collectLeftovers). SceneID is empty.
	Leftovers []PruneLoser
	// SidecarsRescued and SidecarsDeleted are the companions of the deleted
	// videos that followed the keeper, and those deleted with their video
	// because the keeper already had that caption.
	SidecarsRescued []sidecar.PlannedMove
	SidecarsDeleted []sidecar.PlannedMove
	// SidecarsLeft could follow the keeper only renamed, on a server that
	// cannot rename: they stay in quarantine.
	SidecarsLeft []sidecar.PlannedMove
	// Multifile marks a group whose losers are files of the SAME scene as
	// Keeper (REBUILD.md's Phase 5b) — no sceneMerge, just deleteFiles.
	Multifile bool
	// Submitted are the stash-boxes told about the copies, Unsubmitted why
	// one was not.
	Submitted   []string
	Unsubmitted []string
	Errs        []string
	Bytes       int64
	Done        bool
	// sent: a merge or delete went out for the group, so --limit counts it.
	sent bool
	// Settled says why a group with nothing left to delete was closed.
	Settled string
}

// PruneLoser is one loser scene about to be merged away and its file deleted.
type PruneLoser struct {
	SceneID string
	FileID  string
	Path    string
	Bytes   int64
	// Duration is the file's as Stash has it now.
	Duration float64
}

// Counts summarises a PruneReport: groups reclaimed, skipped, failed, and the
// bytes freed.
func (r PruneReport) Counts() (done, skipped, failed int, bytes int64) {
	for _, g := range r.Groups {
		switch {
		case g.Skipped:
			skipped++
		case len(g.Errs) > 0:
			failed++
		default:
			done++
			bytes += g.Bytes
		}
	}
	return done, skipped, failed, bytes
}

// Summary is the one-line form recorded as the prune run's notes.
func (r PruneReport) Summary() string {
	done, skipped, failed, bytes := r.Counts()
	return fmt.Sprintf("reclaimed %d, skipped %d, failed %d, %s",
		done, skipped, failed, confirm.HumanBytes(bytes))
}

// String renders the report as the plain text `custodian prune` prints.
func (r PruneReport) String() string {
	var b strings.Builder
	fmt.Fprintf(&b, "=== custodian prune (%s) ===\n", mode(r.DryRun))
	fmt.Fprintf(&b, "age:        older than %s\n", formatAge(r.Age))
	fmt.Fprintf(&b, "quarantine: %s\n", r.QuarantineDir)
	fmt.Fprintf(&b, "tag:        %s\n", r.Tag)
	writeBackup(&b, r.Backup, r.DryRun)
	if r.DiskUnchecked {
		fmt.Fprintf(&b, "disk:       not checked — %v\n", ErrNoDiskCheck)
	}
	b.WriteString("\n")

	for _, g := range r.Groups {
		writePruneGroup(&b, g, r.DryRun)
	}

	done, skipped, failed, bytes := r.Counts()
	verb := "reclaimed"
	if r.DryRun {
		verb = "would reclaim"
	}
	fmt.Fprintf(&b, "%s: %d groups, %s freed\n", verb, done, confirm.HumanBytes(bytes))
	fmt.Fprintf(&b, "skipped:   %d groups\n", skipped)
	fmt.Fprintf(&b, "failed:    %d groups\n", failed)
	switch {
	case r.ChangesErr != "":
		fmt.Fprintf(&b, "\nchanges JSON: FAILED — %s\n", r.ChangesErr)
	case r.ChangesFile != "":
		fmt.Fprintf(&b, "\nchanges JSON: %s\n", r.ChangesFile)
	}
	if r.BeyondLimit > 0 {
		fmt.Fprintf(&b, "\n--limit reached: %d more group(s) not looked at\n", r.BeyondLimit)
	}
	if r.DryRun {
		b.WriteString("\nDRY RUN — nothing was merged, nothing was deleted, and the mutation\n")
		b.WriteString("log is untouched. Re-run with --commit to act on this plan.\n")
	}
	return b.String()
}

// formatAge renders a retention window the way it is written on the command
// line: whole days as "30d", anything else as Go's own duration.
func formatAge(d time.Duration) string {
	const day = 24 * time.Hour
	if d >= day && d%day == 0 {
		return fmt.Sprintf("%dd", d/day)
	}
	return d.String()
}

func writePruneGroup(b *strings.Builder, g PruneGroup, dryRun bool) {
	fmt.Fprintf(b, "group %s keeper %s (quarantined %s)\n", shortSignature(g.Signature), g.Keeper, g.AppliedAt)
	if g.Skipped {
		fmt.Fprintf(b, "  SKIPPED: %s\n\n", g.Reason)
		return
	}
	if g.Settled != "" {
		fmt.Fprintf(b, "  %s\n\n", g.Settled)
		return
	}
	for _, id := range g.Rescued {
		fmt.Fprintf(b, "  rescued: scene %s no longer carries the tag\n", id)
	}
	ids := make([]string, 0, len(g.Losers))
	for _, l := range g.Losers {
		ids = append(ids, l.SceneID)
		fmt.Fprintf(b, "  delete:  %s (%s)\n", l.Path, confirm.HumanBytes(l.Bytes))
	}
	for _, l := range g.Leftovers {
		fmt.Fprintf(b, "  delete:  %s (%s) — left on the keeper by an earlier prune, whose merge went through and whose delete did not\n",
			l.Path, confirm.HumanBytes(l.Bytes))
	}
	switch {
	case g.Multifile && len(g.Losers) > 0:
		fmt.Fprintf(b, "  %s — same scene, no merge needed\n", verb(dryRun, "deleteFiles", "would deleteFiles"))
	case len(ids) > 0:
		fmt.Fprintf(b, "  merge:   %s %s → %s\n",
			verb(dryRun, "sceneMerge", "would sceneMerge"), strings.Join(ids, ", "), g.Keeper)
	case len(g.Leftovers) > 0:
		fmt.Fprintf(b, "  %s — the merge was already made\n", verb(dryRun, "deleteFiles", "would deleteFiles"))
	}
	for _, endpoint := range g.Submitted {
		fmt.Fprintf(b, "  fingerprints: %s to %s\n", verb(dryRun, "submitted", "would submit"), endpoint)
	}
	for _, why := range g.Unsubmitted {
		fmt.Fprintf(b, "  fingerprints: not submitted to %s\n", why)
	}
	for _, m := range g.SidecarsRescued {
		fmt.Fprintf(b, "  sidecar: %s → %s (%s — the keeper had none)\n",
			m.SrcStash, m.DstStash, verb(dryRun, "moved", "would move"))
	}
	for _, m := range g.SidecarsDeleted {
		fmt.Fprintf(b, "  sidecar: %s (%s — the keeper already has it)\n",
			m.SrcStash, verb(dryRun, "deleted", "would delete"))
	}
	for _, m := range g.SidecarsLeft {
		fmt.Fprintf(b, "  sidecar: %s stays — following the keeper would rename it %s, which the server cannot do; rename and move it by hand\n",
			m.SrcStash, path.Base(m.DstStash))
	}
	for _, e := range g.Errs {
		fmt.Fprintf(b, "  ERROR: %s\n", e)
	}
	fmt.Fprintf(b, "  freed:   %s\n\n", confirm.HumanBytes(g.Bytes))
}

// Prune is §4.4 step 5, the only irreversible one: for every quarantined
// group older than Age whose losers still carry the tag, merge them into the
// keeper — which carries their play history across — and delete their files.
// A loser someone un-tagged has been rescued, and its group is left alone.
// ErrNoDiskCheck refuses a prune that cannot see the library: a server keeps
// listing a file deleted behind its back, and a keeper gone from disk would
// leave its losers, about to be deleted, as the only copies.
var ErrNoDiskCheck = errors.New("prune --commit needs to see the library to confirm each keeper's file is on disk: set sidecars.access to local, ssh or stash (the custodian-fs plugin), or run prune on Cove")

// CanCheckDisk reports whether prune can confirm a keeper's file on disk:
// the server checks its own (Cove), or custodian sees the library.
func CanCheckDisk(client server.Server, sidecars *sidecar.Mover) bool {
	_, ok := client.(server.DiskCheck)
	return ok || sidecars != nil
}

func Prune(ctx context.Context, client server.Server, l *ledger.Ledger, opts PruneOptions) (PruneReport, error) {
	if client == nil || l == nil {
		return PruneReport{}, errors.New("reclaim: a Stash client and a ledger are both required")
	}
	opts = opts.withDefaults()

	rep := PruneReport{DryRun: !opts.Commit, Age: opts.Age, QuarantineDir: opts.QuarantineDir, Tag: opts.Tag}
	rep.DiskUnchecked = !CanCheckDisk(client, opts.Sidecars) && !opts.Commit
	rep.Backup.Dir = opts.BackupDir
	_, rep.Backup.OnServer = client.(server.ServerBackup)

	groups, err := l.Groups(ctx, ledger.GroupFilter{
		Verdict:       ledger.VerdictQuarantined,
		AppliedBefore: time.Now().Add(-opts.Age),
	})
	if err != nil {
		return rep, err
	}

	p := &pruner{client: client, l: l, opts: opts}
	if opts.Commit {
		runID, err := l.BeginRun(ctx, "prune", "")
		if err != nil {
			return rep, fmt.Errorf("reclaim: beginning prune run: %w", err)
		}
		p.runID, rep.RunID = runID, runID
	}

	err = p.run(ctx, &rep, groups)
	if p.runID != 0 {
		_ = l.FinishRun(context.WithoutCancel(ctx), p.runID, ledger.RunSummary{Notes: rep.Summary()})
	}
	return rep, err
}

type pruner struct {
	client server.Server
	l      *ledger.Ledger
	opts   PruneOptions
	runID  int64
	// submitFailed stops the run from merging more groups it could not finish.
	submitFailed bool
	// watch reads the sidecar plans' errors across the run. Prune is where it
	// matters most: the video a stranded subtitle belonged to is deleted.
	watch sidecar.Watch
	// tagID is the quarantine tag's id, so a renamed tag still matches.
	tagID string
}

func (p *pruner) run(ctx context.Context, rep *PruneReport, groups []ledger.Group) error {
	if err := p.backup(ctx, rep); err != nil {
		return err
	}
	id, err := tagID(ctx, p.client, p.opts.Tag)
	if err != nil {
		return err
	}
	p.tagID = id
	acted := 0
	for i, g := range groups {
		// Asked before every group: once the library backend is gone, or
		// plainly not there, the next video must not be deleted. Nor is a group
		// started once the run has been interrupted.
		if p.watch.Stopped() != nil || ctx.Err() != nil {
			break
		}
		// The limit counts groups acted on, so held ones cannot fill it.
		if p.opts.Limit > 0 && acted == p.opts.Limit {
			rep.BeyondLimit = len(groups) - i
			break
		}
		var pg PruneGroup
		if IsMultifileGroup(g) {
			pg = p.multifileGroup(ctx, g)
		} else {
			pg = p.group(ctx, g)
		}
		if pg.Done || pg.sent {
			acted++
		}
		rep.Groups = append(rep.Groups, pg)
	}
	p.writeChanges(rep)
	if stop := p.watch.Stopped(); stop != nil {
		return fmt.Errorf("reclaim: prune stopped early: %w", stop)
	}
	return interruptedRun(ctx, "prune")
}

// writeChanges appends this run's entries to <backup file>.changes.json, the
// same file Apply writes to. Prune is not undoable — the verified backup is
// its reversal — but the record still says what merged and what was deleted.
func (p *pruner) writeChanges(rep *PruneReport) {
	if !p.opts.Commit || !rep.Backup.Taken {
		return
	}
	path := rep.Backup.changesPath()
	entries := pruneChangeEntries(*rep, time.Now().UTC().Format(time.RFC3339))
	if err := writeChanges(path, entries); err != nil {
		rep.ChangesErr = err.Error()
		return
	}
	if len(entries) > 0 {
		rep.ChangesFile = path
	}
}

// backup is the same gate Apply has: a delete without a verified backup does
// not happen.
func (p *pruner) backup(ctx context.Context, rep *PruneReport) error {
	a := &applier{client: p.client, l: p.l, runID: p.runID,
		opts: Options{Commit: p.opts.Commit, BackupDir: p.opts.BackupDir}}
	inner := Report{}
	inner.Backup.Dir = p.opts.BackupDir
	inner.Backup.OnServer = rep.Backup.OnServer
	err := a.backup(ctx, &inner)
	rep.Backup = inner.Backup
	return err
}

func (p *pruner) group(ctx context.Context, g ledger.Group) PruneGroup {
	pg := PruneGroup{Signature: g.Signature, Keeper: g.Keeper, AppliedAt: g.AppliedAt}

	keeper, found, err := p.client.FindScene(ctx, g.Keeper)
	switch {
	case err != nil:
		pg.Skipped, pg.Reason = true, err.Error()
		return pg
	case !found:
		pg.Skipped, pg.Reason = true, fmt.Sprintf(
			"keeper %s is gone from Stash — its losers are not deleted; `custodian undo %s` brings them out of quarantine", g.Keeper, g.Signature)
		return pg
	}

	// Refused before the losers are even read: a keeper with no file has
	// nothing to be the better copy with, and the videos in quarantine may be
	// the only ones left of this scene.
	kf := keeper.PrimaryFile()
	if kf == nil || kf.Path == "" {
		pg.Skipped, pg.Reason = true, fmt.Sprintf(
			"keeper %s has no file in Stash — its losers' videos are not deleted while it has none", g.Keeper)
		return pg
	}
	keeperPath := kf.Path
	if insideDir(keeperPath, p.opts.QuarantineDir) {
		pg.Skipped, pg.Reason = true, fmt.Sprintf(
			"keeper %s's file %s is inside %s — its losers' videos are not deleted while the copy kept is in quarantine",
			g.Keeper, keeperPath, p.opts.QuarantineDir)
		return pg
	}
	if !slices.Contains(ledger.SignatureTokens(g.Signature), signatureToken(keeper)) {
		pg.Skipped, pg.Reason = true, fmt.Sprintf(
			"keeper %s's file has changed since apply (it is not one of the files this group was judged on) — its losers are not deleted; check the keeper, then `custodian undo %s` returns them", g.Keeper, g.Signature)
		return pg
	}
	if reason, err := cutKeeperReason(ctx, p.l, g.Keeper, g.SceneIDs); err != nil || reason != "" {
		pg.Skipped, pg.Reason = true, reason
		if err != nil {
			pg.Reason = err.Error()
		}
		if reason != "" {
			next := " — its losers are not deleted; `custodian undo " + g.Signature + "` returns them"
			if strings.Contains(reason, "shorter than its canonical runtime") {
				next += " (or `custodian groups complete " + g.Keeper + "` if the file is whole)"
			}
			pg.Reason = strings.Replace(reason, "; run `custodian plan` again", next, 1)
		}
		return pg
	}

	rows, err := p.l.MutationsByRun(ctx, g.AppliedRun)
	if err != nil {
		pg.Skipped, pg.Reason = true, err.Error()
		return pg
	}
	gone, reason := p.collectLosers(ctx, g, rows, &pg)
	if reason == "" {
		reason = p.collectLeftovers(ctx, g, keeper, gone, rows, &pg)
	}
	// Losers already gone (deleted by hand, or a merge Stash finished) are
	// accounted for on every prune, not only when all are: their lengths are
	// what the keeper is held to, and one living on holds the group.
	var goneDurations []float64
	if reason == "" && len(gone) > 0 {
		var err error
		if goneDurations, reason, err = p.goneFiles(ctx, g, gone); err != nil {
			reason = err.Error()
		}
	}
	if reason == "" {
		others := map[string]float64{}
		if len(pg.Losers) > 0 {
			for i, d := range goneDurations {
				others[fmt.Sprintf("a copy already gone (%d)", i+1)] = d
			}
		}
		for _, lo := range pg.Losers {
			others["scene "+lo.SceneID] = lo.Duration
		}
		for _, lo := range pg.Leftovers {
			others["file "+lo.FileID] = lo.Duration
		}
		var err error
		if reason, err = liveShortReason(ctx, p.l, keeper, g.SceneIDs, others, g.Signature); err != nil {
			reason = err.Error()
		} else if reason != "" && len(pg.Leftovers) > 0 {
			reason += " (a file left over from an earlier merge has no scene for undo to return it to: keep or delete it in Stash)"
		}
	}
	if reason != "" {
		pg.Skipped, pg.Reason = true, reason
		return pg
	}
	if len(pg.Losers)+len(pg.Leftovers) == 0 {
		// Every loser is gone and nothing hangs off the keeper: a delete Stash
		// finished though the client gave up, or a merge done by hand. Nothing
		// is left to delete; the group is settled, the keeper held to them.
		if len(gone) == 0 {
			pg.Skipped, pg.Reason = true, "nothing left to reclaim — the losers are already gone"
			return pg
		}
		pg.Settled = "the losers were already gone (merged earlier, or by hand); nothing to delete, the group is settled"
		if p.opts.Commit {
			err := p.recordMerged(ctx, g, goneDurations, gone)
			if err == nil {
				err = p.l.SetOutcome(context.WithoutCancel(ctx), g.Signature, ledger.VerdictReclaimed, p.runID)
			}
			if err != nil {
				pg.Errs = append(pg.Errs, err.Error())
				return pg
			}
		}
		pg.Done = true
		return pg
	}

	if !p.planSubmit(ctx, g, keeper, &pg) {
		return pg
	}
	if p.opts.Commit {
		// Before the merge: once it is sent the losers cannot be read back,
		// and the keeper stays held to the longest copy it absorbs.
		durations := slices.Clone(goneDurations)
		merged := slices.Clone(gone)
		for _, lo := range append(slices.Clone(pg.Losers), pg.Leftovers...) {
			durations = append(durations, lo.Duration)
			if lo.SceneID != "" {
				merged = append(merged, lo.SceneID)
			}
		}
		if err := p.recordMerged(ctx, g, durations, merged); err != nil {
			pg.Errs = append(pg.Errs, err.Error())
			return pg
		}
	}
	if err := p.mergeAndDelete(ctx, keeper.ID, keeperPath, &pg); err != nil {
		pg.Errs = append(pg.Errs, err.Error())
		return pg
	}

	if p.opts.Commit {
		// Detached: the files are gone, and the ledger has to say so whatever
		// became of the run.
		if err := p.l.SetOutcome(context.WithoutCancel(ctx), g.Signature, ledger.VerdictReclaimed, p.runID); err != nil {
			pg.Errs = append(pg.Errs, err.Error())
			return pg
		}
	}
	pg.Done = true
	return pg
}

// collectLosers re-reads every loser and decides, for each, whether its file
// is one prune may delete. A non-empty return holds the whole group: half a
// merge is not a state anybody asked for.
//
// The tag is the operator's say — a loser someone un-tagged has been rescued.
// It is not the whole check, because prune deletes by file id and the tag says
// nothing about files: REBUILD.md §4.4 has prune run "on nothing that was not
// first logged". So the file has to be the one the applying run logged a move
// for, and has to still sit inside the quarantine directory. A loser put back
// by hand, one that has taken on another primary file since, or one quarantined
// under a different configuration is none of prune's business, and says so.
//
// rows is the applying run's log. The loser scenes Stash no longer has come
// back as gone, for collectLeftovers to account for.
func (p *pruner) collectLosers(ctx context.Context, g ledger.Group, rows []ledger.Mutation, pg *PruneGroup) (gone []string, reason string) {
	var unfinished []string
	for _, id := range g.SceneIDs {
		if id == g.Keeper {
			continue
		}
		sc, found, err := p.client.FindScene(ctx, id)
		if err != nil {
			return nil, err.Error()
		}
		if !found {
			gone = append(gone, id) // merged by an earlier prune, or deleted by hand
			continue
		}
		if !hasTag(sc, p.opts.Tag, p.tagID) {
			// Un-tagged by someone, or never tagged at all: apply puts a group
			// on record with its first write, so one that broke or was
			// interrupted part-way is here too, and says so in the log.
			if row, logged := findRow(rows, "tag", "scene "+id); !logged || row.OK == nil || !*row.OK {
				unfinished = append(unfinished, id)
				continue
			}
			pg.Rescued = append(pg.Rescued, id)
			continue
		}
		pf := sc.PrimaryFile()
		if pf == nil {
			return nil, fmt.Sprintf("loser %s has no file left", id)
		}
		move, logged := findRow(rows, "move", "file "+pf.ID)
		if !logged {
			return nil, fmt.Sprintf("loser %s holds %s, and file %s is not one the applying run quarantined — prune deletes only what apply logged",
				id, pf.Path, pf.ID)
		}
		if move.OK == nil || !*move.OK {
			// Tagged, and the move failed: apply stopped before the subtitles,
			// even if Stash finished the move after the client gave up.
			unfinished = append(unfinished, id)
			continue
		}
		if !insideDir(pf.Path, p.opts.QuarantineDir) {
			return nil, fmt.Sprintf("loser %s still carries %s but its file %s is not inside %s — it has been moved since, and prune deletes nothing outside quarantine (`custodian undo` reverses the group; un-tagging the scene in Stash rescues it)",
				id, p.opts.Tag, pf.Path, p.opts.QuarantineDir)
		}
		pg.Losers = append(pg.Losers, PruneLoser{
			SceneID: id, FileID: pf.ID, Path: pf.Path, Bytes: pf.Size, Duration: pf.Duration,
		})
		pg.Bytes += pf.Size
	}
	if len(unfinished) > 0 {
		return nil, fmt.Sprintf("apply did not finish this group — scene(s) %s were not quarantined cleanly; `custodian undo %s` reverses what it did, after which the group can be applied whole",
			strings.Join(unfinished, ", "), g.Signature)
	}
	if len(pg.Rescued) > 0 {
		return nil, fmt.Sprintf("rescued: scene(s) %s no longer carry %s — nothing is deleted; `custodian undo %s` releases the group",
			strings.Join(pg.Rescued, ", "), p.opts.Tag, g.Signature)
	}
	return gone, ""
}

// collectLeftovers finds what an earlier prune left half done. sceneMerge
// cannot be taken back, so when the deleteFiles after it fails — a timeout,
// Stash refusing — the loser scenes are gone and their files hang off the
// keeper, still inside quarantine. collectLosers then finds no loser at all,
// and the group used to be skipped as "already gone" by every prune after: the
// bytes never freed, the keeper left holding videos that are not the same.
//
// A leftover is deleted only when all of it can be accounted for, and anything
// else is reported rather than guessed at: the file's id is one the applying
// run logged a move for; it hangs off the keeper; it is inside the quarantine
// directory; and the log holds custodian's own merge of every gone loser into
// this keeper. That merge row is what stands in for the tag, which went with
// the scene: prune only ever merges a loser it found still tagged. Scenes
// merged or deleted by hand carry no such proof, and are none of prune's
// business. The file the keeper keeps must be neither a leftover nor in
// quarantine itself.
func (p *pruner) collectLeftovers(ctx context.Context, g ledger.Group, keeper *stash.Scene, gone []string, rows []ledger.Mutation, pg *PruneGroup) string {
	var left []stash.File
	for _, f := range keeper.Files {
		if _, logged := findRow(rows, "move", "file "+f.ID); logged {
			left = append(left, f)
		}
	}
	if len(left) == 0 {
		return ""
	}
	ids := make([]string, 0, len(left))
	for _, f := range left {
		ids = append(ids, f.ID)
	}
	held := fmt.Sprintf("keeper %s holds file(s) %s, which apply quarantined from this group's losers", g.Keeper, strings.Join(ids, ", "))

	if len(gone) == 0 {
		return held + ", while every loser scene still exists — that is not something prune did, and nothing is deleted"
	}
	log, err := p.l.Mutations(ctx, 0)
	if err != nil {
		return err.Error()
	}
	for _, id := range gone {
		if !mergeLogged(log, g.Keeper, id) {
			return fmt.Sprintf("%s, but the log holds no merge of scene %s into it by custodian — the scene was merged or deleted by hand, and prune deletes only what it can account for (delete the file in Stash if it is not wanted)",
				held, id)
		}
	}

	kf := keeper.PrimaryFile()
	for _, f := range left {
		switch {
		case f.ID == kf.ID:
			return fmt.Sprintf("%s, and %s is now the keeper's primary file — nothing is deleted", held, f.ID)
		case !insideDir(f.Path, p.opts.QuarantineDir):
			return fmt.Sprintf("%s, but %s is not inside %s — it has been moved since, and prune deletes nothing outside quarantine",
				held, f.Path, p.opts.QuarantineDir)
		}
	}
	if insideDir(kf.Path, p.opts.QuarantineDir) {
		return fmt.Sprintf("the file this keeper keeps, %s, is itself inside %s — nothing is deleted", kf.Path, p.opts.QuarantineDir)
	}

	for _, f := range left {
		pg.Leftovers = append(pg.Leftovers, PruneLoser{FileID: f.ID, Path: f.Path, Bytes: f.Size, Duration: f.Duration})
		pg.Bytes += f.Size
	}
	return ""
}

// mergeLogged reports whether the log holds a sceneMerge of loser into keeper
// that custodian sent. A row marked failed counts: a merge that timed out and
// went through all the same is how the state collectLeftovers handles arises.
func mergeLogged(log []ledger.Mutation, keeper, loser string) bool {
	for _, m := range log {
		if m.Kind != "merge" || m.Target != "scene "+keeper {
			continue
		}
		if slices.Contains(strings.Split(m.From, ", "), loser) {
			return true
		}
	}
	return false
}

// mergeAndDelete folds the losers into the keeper and then deletes their
// files, in that order: merging first moves the files onto the keeper, so
// deleting them afterwards leaves no scene pointing at a missing video.
//
// Everything that can fail harmlessly — every check, and the look at the
// library for subtitles — comes BEFORE the merge, so that nothing but the
// delete sits after the step that cannot be taken back. Leftovers (an earlier
// run's merge, never followed by its delete) have no scene left to merge and
// join the delete.
func (p *pruner) mergeAndDelete(ctx context.Context, keeperID, keeperPath string, pg *PruneGroup) error {
	sceneIDs := make([]string, 0, len(pg.Losers))
	fileIDs := make([]string, 0, len(pg.Losers)+len(pg.Leftovers))
	for _, l := range pg.Losers {
		sceneIDs = append(sceneIDs, l.SceneID)
		fileIDs = append(fileIDs, l.FileID)
	}
	for _, l := range pg.Leftovers {
		fileIDs = append(fileIDs, l.FileID)
	}

	// Planned BEFORE the videos go: afterwards the quarantine directory no
	// longer holds the context that tells one deleted video's captions from
	// another's, and an orphaned subtitle is what nothing can match again.
	// And before the merge, which cannot be undone either: a group whose
	// videos this machine cannot see is left whole.
	planned, err := p.planSidecars(ctx, keeperPath, pg)
	if err != nil {
		return err
	}

	pg.sent = true
	a := &applier{l: p.l, runID: p.runID, opts: Options{Commit: p.opts.Commit}}
	if len(sceneIDs) > 0 {
		if err := a.do(ctx, ledger.Mutation{
			Kind: "merge", Target: "scene " + keeperID,
			From: strings.Join(sceneIDs, ", "), To: keeperID, Note: "sceneMerge, play+o history",
		}, func(ctx context.Context) error {
			return p.client.MergeScenes(ctx, keeperID, sceneIDs, nil,
				stash.MergeOptions{PlayHistory: true, OHistory: true})
		}); err != nil {
			return err
		}
	}

	// The merge cannot be taken back, so an interrupt no longer stops anything
	// in this group: a merge with no delete after it leaves the losers' files
	// hanging off the keeper inside quarantine.
	ctx = context.WithoutCancel(ctx)
	if err := p.submit(ctx, a, keeperID, pg); err != nil {
		return fmt.Errorf("the losers are merged into keeper %s and their files were NOT deleted, because their fingerprints could not be submitted — the files hang off the keeper inside %s, the group stays `quarantined`, and the next `custodian prune` finishes it, with --submit-fingerprints or without: %w",
			keeperID, p.opts.QuarantineDir, err)
	}
	if err := a.do(ctx, ledger.Mutation{
		Kind: "delete", Target: strings.Join(fileIDs, ", "),
		From: pathsOf(pg.Losers, pg.Leftovers), Note: "deleteFiles — removes the videos from disk",
	}, func(ctx context.Context) error { return p.client.DeleteFiles(ctx, fileIDs...) }); err != nil {
		return fmt.Errorf("the losers are merged into keeper %s and their files were NOT deleted — they hang off it inside %s, the group stays `quarantined`, and the next `custodian prune` deletes them: %w",
			keeperID, p.opts.QuarantineDir, err)
	}

	p.retireSidecars(ctx, planned, pg)
	return nil
}

// planSidecars works out where each loser's companions would go if the keeper
// needs them. For an ordinary failure it reports rather than fails: a subtitle
// is never worth losing the reclaim over, and a dry run wants the same answer
// without acting.
//
// It does fail for the two errors that are not ordinary (sidecar.Watch): a
// loser this machine cannot see, or a library backend that has gone away. The
// delete that follows is the irreversible step, and deleting a video whose
// folder could not even be looked at orphans whatever sat beside it. The
// group's losers are deleted in one call, so one such loser holds the group.
//
// A missing keeper path fails too. It used to mean "no plan", which skipped
// the look at the library along with it; the callers refuse such a group
// first, and this is what holds if one ever does not.
func (p *pruner) planSidecars(ctx context.Context, keeperPath string, pg *PruneGroup) ([]sidecar.PlannedMove, error) {
	if keeperPath == "" {
		return nil, errors.New("nothing merged or deleted: the keeper has no file path to settle the losers' subtitles against")
	}
	// A server that keeps listing a file gone from its disk (Cove) is asked
	// for the disk itself: a keeper that is not there must not cost a copy.
	if dc, ok := p.client.(server.DiskCheck); ok {
		there, err := dc.OnDisk(ctx, keeperPath)
		if err != nil {
			return nil, fmt.Errorf("nothing merged or deleted: the keeper's file could not be confirmed on disk, so its losers are not deleted: %w", err)
		}
		if !there {
			return nil, fmt.Errorf("nothing merged or deleted: the keeper's file %s is not on the server's disk, though the server still lists it — its losers are the copies left; scan or clean the library, then sync", keeperPath)
		}
	}
	if p.opts.Sidecars == nil {
		return nil, nil
	}
	// The losers are the copies being deleted; the keeper must be on disk first.
	if err := p.opts.Sidecars.Visible(ctx, keeperPath); err != nil {
		p.watch.Observe(err)
		return nil, fmt.Errorf("nothing merged or deleted: the keeper's file could not be confirmed on disk, so its losers are not deleted: %w", err)
	}
	var out []sidecar.PlannedMove
	for _, l := range slices.Concat(pg.Losers, pg.Leftovers) {
		moves, err := p.opts.Sidecars.Plan(ctx, l.Path, keeperPath)
		if p.watch.Observe(err) {
			return nil, fmt.Errorf("nothing merged or deleted: %w", err)
		}
		if err != nil {
			pg.Errs = append(pg.Errs, fmt.Sprintf("could not inspect sidecars of %s: %v", l.Path, err))
			continue
		}
		out = append(out, moves...)
	}
	return out, nil
}

// retireSidecars settles what planSidecars found, once the videos are gone.
// A dry run records what would happen and touches nothing.
func (p *pruner) retireSidecars(ctx context.Context, planned []sidecar.PlannedMove, pg *PruneGroup) {
	if len(planned) == 0 {
		return
	}
	if !p.opts.Commit {
		// Report the split the same way a commit would decide it.
		for _, m := range planned {
			exists, err := p.opts.Sidecars.DestinationExists(ctx, m)
			if err != nil {
				pg.Errs = append(pg.Errs, err.Error())
				continue
			}
			switch {
			case exists:
				pg.SidecarsDeleted = append(pg.SidecarsDeleted, m)
			case p.opts.Sidecars.CannotFollow(m):
				pg.SidecarsLeft = append(pg.SidecarsLeft, m)
			default:
				pg.SidecarsRescued = append(pg.SidecarsRescued, m)
			}
		}
		return
	}
	r := p.opts.Sidecars.Retire(ctx, planned)
	pg.SidecarsRescued = append(pg.SidecarsRescued, r.Rescued...)
	pg.SidecarsDeleted = append(pg.SidecarsDeleted, r.Deleted...)
	pg.SidecarsLeft = append(pg.SidecarsLeft, r.Left...)
	for _, f := range r.Failed {
		pg.Errs = append(pg.Errs, fmt.Sprintf("sidecar %s: %v", f.Move.SrcStash, f.Err))
	}
}

// multifileGroup is Prune's branch for a group whose losers are files of the
// same scene as its keeper (REBUILD.md's Phase 5b, "make prune branch on
// this shape"): no sceneMerge — there is only one scene — just deleteFiles
// on whatever the applying run's mutation log shows it moved into
// quarantine and this scene still holds.
func (p *pruner) multifileGroup(ctx context.Context, g ledger.Group) PruneGroup {
	pg := PruneGroup{Signature: g.Signature, Multifile: true}
	if len(g.SceneIDs) != 1 {
		pg.Skipped, pg.Reason = true, fmt.Sprintf("multifile group has %d scenes, want 1", len(g.SceneIDs))
		return pg
	}
	sceneID := g.SceneIDs[0]
	pg.Keeper, pg.AppliedAt = sceneID, g.AppliedAt

	sc, found, err := p.client.FindScene(ctx, sceneID)
	switch {
	case err != nil:
		pg.Skipped, pg.Reason = true, err.Error()
		return pg
	case !found:
		// Merged away by another group's prune, or deleted: nothing of this
		// group is left to delete here. A twin it quarantined that now hangs
		// off another scene is named for the operator.
		return p.settleMultifile(ctx, g, pg, fmt.Sprintf("scene %s is gone from Stash", sceneID))
	}

	rows, err := p.l.MutationsByRun(ctx, g.AppliedRun)
	if err != nil {
		pg.Skipped, pg.Reason = true, err.Error()
		return pg
	}
	// Only this group's own moves: one apply run can quarantine files for
	// several groups, and another's file merged onto this scene is not ours.
	own, err := p.l.AppliedFiles(ctx, g.Signature)
	if err != nil {
		pg.Skipped, pg.Reason = true, err.Error()
		return pg
	}
	ours := func(fileID string) (ledger.Mutation, bool) {
		if len(own) > 0 && !slices.ContainsFunc(own, func(f ledger.AppliedFile) bool { return f.FileID == fileID }) {
			return ledger.Mutation{}, false
		}
		return findRow(rows, "move", "file "+fileID)
	}
	// The survivor is the file of this same scene that apply never moved.
	var survivor *stash.File
	for i := range sc.Files {
		if _, moved := ours(sc.Files[i].ID); !moved {
			survivor = &sc.Files[i]
			break
		}
	}
	for i := range sc.Files {
		f := &sc.Files[i]
		move, ok := ours(f.ID)
		if !ok {
			continue // a file this group kept — never moved
		}
		if move.OK == nil || !*move.OK {
			// As for a loser scene: apply stopped before this file's subtitles.
			pg.Losers, pg.Bytes = nil, 0
			pg.Skipped, pg.Reason = true, fmt.Sprintf("apply did not finish this group — the move of file %s failed; `custodian undo %s` reverses what it did, after which the group can be applied whole",
				f.ID, g.Signature)
			return pg
		}
		if reason := p.multifileLoserRefusal(survivor, f); reason != "" {
			pg.Losers, pg.Bytes = nil, 0
			pg.Skipped, pg.Reason = true, reason
			return pg
		}
		pg.Losers = append(pg.Losers, PruneLoser{SceneID: sceneID, FileID: f.ID, Path: f.Path, Bytes: f.Size})
		pg.Bytes += f.Size
	}
	if len(pg.Losers) == 0 {
		if survivor != nil && !insideDir(survivor.Path, p.opts.QuarantineDir) {
			return p.settleMultifile(ctx, g, pg, "its quarantined files are gone (deleted by hand)")
		}
		pg.Skipped, pg.Reason = true, "nothing left to reclaim — the losers are already gone"
		return pg
	}

	fileIDs := make([]string, len(pg.Losers))
	for i, l := range pg.Losers {
		fileIDs[i] = l.FileID
	}
	keeperPath := survivor.Path

	planned, err := p.planSidecars(ctx, keeperPath, &pg)
	if err != nil {
		pg.Errs = append(pg.Errs, err.Error())
		return pg
	}

	pg.sent = true
	a := &applier{l: p.l, runID: p.runID, opts: Options{Commit: p.opts.Commit}}
	if err := a.do(ctx, ledger.Mutation{
		Kind: "delete", Target: strings.Join(fileIDs, ", "),
		From: pathsOf(pg.Losers, nil), Note: "deleteFiles — removes the videos from disk",
	}, func(ctx context.Context) error { return p.client.DeleteFiles(ctx, fileIDs...) }); err != nil {
		pg.Errs = append(pg.Errs, err.Error())
		return pg
	}

	// The videos are gone; their subtitles are settled whatever became of the run.
	p.retireSidecars(context.WithoutCancel(ctx), planned, &pg)

	if p.opts.Commit {
		// Detached: the files are gone, and the ledger has to say so whatever
		// became of the run.
		if err := p.l.SetOutcome(context.WithoutCancel(ctx), g.Signature, ledger.VerdictReclaimed, p.runID); err != nil {
			pg.Errs = append(pg.Errs, err.Error())
			return pg
		}
	}
	pg.Done = true
	return pg
}

// multifileLoserRefusal is every reason not to delete one file the applying
// run logged a move for, or "". The log says which file ids apply quarantined;
// it does not say what is true now. So the file has to still be inside the
// quarantine directory — one put back by hand, or by an undo that failed half
// way, sits in the library under a logged id — and there has to be a survivor
// outside it that is, by Stash's own fingerprints today, the same bytes. One
// file that fails holds the group: its files are deleted in a single call, and
// a scene half pruned is not a state anybody planned.
func (p *pruner) multifileLoserRefusal(survivor, f *stash.File) string {
	switch {
	case survivor == nil:
		// Every file the scene still holds is one apply moved away: what sits
		// in quarantine is the last copy, and prune is not what removes that.
		return "no file of this scene is left outside quarantine — the quarantined files are its only copies and are not deleted"
	case insideDir(survivor.Path, p.opts.QuarantineDir):
		return fmt.Sprintf("the file this scene keeps, %s, is itself inside %s — nothing is deleted", survivor.Path, p.opts.QuarantineDir)
	case !insideDir(f.Path, p.opts.QuarantineDir):
		return fmt.Sprintf("file %s was quarantined by the applying run but %s is not inside %s — it has been moved since, and prune deletes nothing outside quarantine (`custodian undo` reverses the group)",
			f.ID, f.Path, p.opts.QuarantineDir)
	}
	if diff := notSameBytes(survivor, f); diff != "" {
		return fmt.Sprintf("file %s and the kept file %s are not known to be the same bytes — %s — so nothing is deleted",
			f.ID, survivor.ID, diff)
	}
	return ""
}

func pathsOf(losers, leftovers []PruneLoser) string {
	out := make([]string, 0, len(losers)+len(leftovers))
	for _, l := range slices.Concat(losers, leftovers) {
		out = append(out, l.Path)
	}
	return strings.Join(out, ", ")
}

func hasTag(sc *stash.Scene, name, id string) bool {
	for _, t := range sc.Tags {
		if (id != "" && t.ID == id) || strings.EqualFold(t.Name, name) {
			return true
		}
	}
	return false
}

// insideDir reports whether p lies inside dir — below it, at a path boundary,
// so /data/_quarantine2/x is not inside /data/_quarantine, and neither is
// /data/_quarantine/../x. Both are strings in the Stash server's notation,
// never this machine's, so "path" does the cleaning and path/filepath is not
// asked. A backslash ends a component only when dir itself is written
// Windows-style: on a POSIX server it is a legal character in a name. An empty
// or root dir holds nothing — that is a configuration to refuse, not one under
// which every file in the library is fair game.
func insideDir(p, dir string) bool {
	if strings.Contains(dir, `\`) {
		p, dir = strings.ReplaceAll(p, `\`, "/"), strings.ReplaceAll(dir, `\`, "/")
	}
	if dir == "" {
		return false
	}
	dir = path.Clean(dir)
	if dir == "/" || dir == "." {
		return false
	}
	return strings.HasPrefix(path.Clean(p), dir+"/")
}

// goneFiles accounts for a group whose loser scenes are all gone. Each gone
// loser needs its files known — recorded when apply quarantined them, or else
// the ledger's last sight of the scene (one deleted by hand before apply
// reached it) — and none of them may still be in Stash: one re-homed under
// another scene is a copy still there, not a reclaim. Their durations are
// what the keeper stays held to.
func (p *pruner) goneFiles(ctx context.Context, g ledger.Group, gone []string) ([]float64, string, error) {
	applied, err := p.l.AppliedFiles(ctx, g.Signature)
	if err != nil {
		return nil, "", err
	}
	last, err := p.l.LastFiles(ctx, gone)
	if err != nil {
		return nil, "", err
	}
	byScene := map[string][]ledger.AppliedFile{}
	for _, f := range applied {
		byScene[f.SceneID] = append(byScene[f.SceneID], f)
	}
	var durations []float64
	for _, id := range gone {
		durations = append(durations, comparedLengths(byScene[id], last[id])...)
		files := append(slices.Clone(byScene[id]), last[id]...)
		if len(files) == 0 {
			return nil, fmt.Sprintf("scene %s is gone and the ledger never saw its file, so its length cannot be kept — "+
				"`custodian undo %s` releases the group", id, g.Signature), nil
		}
		for _, f := range files {
			// On the keeper it is a leftover of an earlier merge, which this
			// prune deletes, not a copy living on.
			if other, path, err := p.l.FileLivesOn(ctx, f.FileID, id); err != nil || (other != "" && other != g.Keeper) {
				if err != nil {
					return nil, "", err
				}
				return nil, livesOnReason(id, path, other, g.Signature), nil
			}
			if f.Path == "" {
				continue
			}
			scenes, _, err := p.client.FindScenes(ctx, stash.SceneFilter{PathContains: f.Path}, 1, 50)
			if err != nil {
				return nil, "", err
			}
			for _, sc := range scenes {
				for _, sf := range sc.Files {
					// Another file now at that path is not this one.
					if sf.Path == f.Path && sf.ID == f.FileID && sc.ID != g.Keeper {
						return nil, livesOnReason(id, f.Path, sc.ID, g.Signature), nil
					}
				}
			}
		}
	}
	return durations, "", nil
}

// comparedLengths is what a gone loser holds the keeper to: the copy its
// group compared (apply's record, else its last primary), not a file merged
// onto it later.
func comparedLengths(applied, last []ledger.AppliedFile) []float64 {
	var out []float64
	for _, f := range applied {
		if f.Duration > 0 {
			out = append(out, f.Duration)
		}
	}
	if len(out) > 0 {
		return out
	}
	for _, f := range last {
		if f.Primary {
			out = append(out, f.Duration)
		}
	}
	if len(out) > 0 {
		return out
	}
	for _, f := range append(slices.Clone(applied), last...) {
		out = append(out, f.Duration)
	}
	return out
}

// livesOnReason is why a group whose loser's file lives on is not settled.
func livesOnReason(loser, path, scene, signature string) string {
	return fmt.Sprintf("scene %s is gone, but its file %s lives on under scene %s — nothing is settled or deleted; "+
		"`custodian undo %s` releases the group and brings that file out of quarantine", loser, path, scene, signature)
}

// recordMerged holds the keeper to the copies it absorbs (RecordMergedFor).
func (p *pruner) recordMerged(ctx context.Context, g ledger.Group, durations []float64, merged []string) error {
	return p.l.RecordMergedFor(context.WithoutCancel(ctx), g.Keeper, g.SceneIDs, durations, merged, p.runID)
}

// settleMultifile closes a multifile group with nothing left for it to
// delete. It needs apply's record of the files it moved: each is named if it
// still sits somewhere in Stash, for the operator to keep or delete.
func (p *pruner) settleMultifile(ctx context.Context, g ledger.Group, pg PruneGroup, why string) PruneGroup {
	files, err := p.l.AppliedFiles(ctx, g.Signature)
	if err != nil {
		pg.Skipped, pg.Reason = true, err.Error()
		return pg
	}
	if len(files) == 0 {
		pg.Skipped, pg.Reason = true, why+", and this group's files were not recorded at apply (an older build) — check "+
			p.opts.QuarantineDir+" in Stash; `custodian undo "+g.Signature+"` releases the group"
		return pg
	}
	var left []string
	for _, f := range files {
		scenes, _, err := p.client.FindScenes(ctx, stash.SceneFilter{PathContains: f.Path}, 1, 50)
		if err != nil {
			pg.Skipped, pg.Reason = true, err.Error()
			return pg
		}
		for _, sc := range scenes {
			for _, sf := range sc.Files {
				if sf.ID == f.FileID {
					left = append(left, fmt.Sprintf("%s (now on scene %s)", sf.Path, sc.ID))
				}
			}
		}
	}
	pg.Settled = why + "; nothing to delete, the group is settled"
	if len(left) > 0 {
		pg.Settled += " — still in quarantine, keep or delete by hand: " + strings.Join(left, ", ")
	}
	if p.opts.Commit {
		if err := p.l.SetOutcome(context.WithoutCancel(ctx), g.Signature, ledger.VerdictReclaimed, p.runID); err != nil {
			pg.Errs = append(pg.Errs, err.Error())
			return pg
		}
	}
	pg.Done = true
	return pg
}
