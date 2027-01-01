// Package reclaim applies a duplicate plan reversibly (REBUILD.md §4.4):
// back up, union the losers' metadata onto the keeper, tag each loser and
// move its file to quarantine. Nothing here deletes; `Prune` does that, much
// later.
package reclaim

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/Anastylosis/Custodian/internal/config"
	"github.com/Anastylosis/Custodian/internal/evidence"
	keeperpkg "github.com/Anastylosis/Custodian/internal/keeper"
	"github.com/Anastylosis/Custodian/internal/ledger"
	"github.com/Anastylosis/Custodian/internal/pathmap"
	"github.com/Anastylosis/Custodian/internal/server"
	"github.com/Anastylosis/Custodian/internal/sidecar"
	stash "github.com/Anastylosis/stash-go"
)

// Defaults for Options, per the REBUILD.md §0 decisions table.
const (
	DefaultQuarantineDir = "/data/_quarantine"
	DefaultTag           = "_custodian_quarantine"
	// DefaultMistagTag marks every scene in a `mistag` group — REBUILD.md
	// §4.2: the fix is metadata, not deletion, so apply tags rather than
	// quarantining any of them.
	DefaultMistagTag = "_custodian_mistag"
)

// Options configures Apply. The zero value is a dry run with the defaults
// above.
type Options struct {
	// QuarantineDir is where losers' files are moved, in the server's path
	// notation — it has to be inside a Stash library path or moveFiles
	// refuses.
	QuarantineDir string
	// BackupDir is where the verified database backup lands before any
	// write. Empty falls back to ~/.local/share/custodian/backups.
	BackupDir string
	// Tag is put on every loser scene so quarantine can be reviewed, watched
	// and rescued from Stash's own UI.
	Tag string
	// MistagTag is put on every scene in a `mistag` group — no file moves,
	// just a tag: the group's problem is its metadata, not a duplicate to
	// resolve.
	MistagTag string
	// Commit sends the mutations. Without it nothing is written anywhere.
	Commit bool
	// Limit caps how many groups are acted on (0 = no limit).
	Limit int
	// Sidecars moves the subtitles beside a loser's video; nil skips them
	// and says so in the report.
	Sidecars *sidecar.Mover
	// Approved limits a run to groups a person has seen in a dry run, each only
	// if apply would still do to it exactly what the dry run showed. nil limits
	// nothing.
	Approved map[string]Approval
	// Only limits a run to these signatures; nil limits nothing.
	Only map[string]bool
	// NoMistag leaves the `mistag` groups untagged.
	NoMistag bool
	// Each is called after every group the run looked at.
	Each func()
}

func (o Options) withDefaults() Options {
	if o.QuarantineDir == "" {
		o.QuarantineDir = DefaultQuarantineDir
	}
	if o.Tag == "" {
		o.Tag = DefaultTag
	}
	if o.MistagTag == "" {
		o.MistagTag = DefaultMistagTag
	}
	if o.BackupDir == "" {
		o.BackupDir = DefaultBackupDir()
	}
	return o
}

// DefaultBackupDir is where verified backups land when nothing configures it:
// the platform's data root — $XDG_DATA_HOME (any OS), else ~/.local/share on
// Linux/BSD, else the OS config root (%AppData% on Windows, Application
// Support on macOS) — plus "custodian/backups". BackupDir is a host path (the
// backup file lands on the disk running custodian, not in Stash), so it is
// built with "path/filepath", unlike a Stash path.
func DefaultBackupDir() string {
	if dir := config.DataHome(); dir != "" {
		return filepath.Join(dir, "custodian", "backups")
	}
	return "backups"
}

// Apply quarantines the losers of every live `certain` or `partial` group
// that `plan` has chosen a keeper for, and tags every scene in a live
// `mistag` group, in the order REBUILD.md §4.4 lays down. Without
// Options.Commit it computes and reports the whole plan and sends nothing.
func Apply(ctx context.Context, client server.Server, l *ledger.Ledger, opts Options) (Report, error) {
	if client == nil || l == nil {
		return Report{}, errors.New("reclaim: a Stash client and a ledger are both required")
	}
	opts = opts.withDefaults()

	rep := Report{DryRun: !opts.Commit, QuarantineDir: opts.QuarantineDir, Tag: opts.Tag, MistagTag: opts.MistagTag}
	rep.Backup.Dir = opts.BackupDir
	_, rep.Backup.OnServer = client.(server.ServerBackup)

	// The limit counts groups acted on, not looked at (run): held groups
	// would otherwise fill the window on every run.
	groups, err := plannedGroups(ctx, l, 0)
	if err != nil {
		return rep, err
	}
	files, err := l.PrimaryFiles(ctx, sceneIDsOf(groups))
	if err != nil {
		return rep, err
	}
	mistags, err := mistagGroups(ctx, l, opts)
	if err != nil {
		return rep, err
	}
	multifiles, err := multifileGroups(ctx, l, 0)
	if err != nil {
		return rep, err
	}
	unapproved := func(g ledger.Group) bool { return opts.skips(g.Signature) }
	groups = slices.DeleteFunc(groups, unapproved)
	multifiles = slices.DeleteFunc(multifiles, unapproved)

	var names *quarantineNames
	nr, fixed := client.(server.NoRename)
	if fixed {
		why, err := nr.UsableFolder(ctx, opts.QuarantineDir)
		if err != nil {
			return rep, err
		}
		if why != "" {
			return rep, fmt.Errorf("reclaim: the quarantine directory cannot take files: %s — nothing was changed", why)
		}
		names, err = keptQuarantineNames(ctx, nr, l, opts.QuarantineDir)
		if err != nil {
			return rep, err
		}
	} else if names, err = takenQuarantineNames(ctx, l, opts.QuarantineDir); err != nil {
		return rep, err
	}

	oldDirs, err := l.QuarantineDirs(ctx)
	if err != nil {
		return rep, err
	}
	a := &applier{client: client, l: l, opts: opts, names: names, oldDirs: oldDirs, fixed: fixed}
	if opts.Commit {
		runID, err := l.BeginRun(ctx, "apply", "")
		if err != nil {
			return rep, fmt.Errorf("reclaim: beginning apply run: %w", err)
		}
		a.runID, rep.RunID = runID, runID
	}

	err = a.run(ctx, &rep, groups, files, mistags, multifiles)
	if a.runID != 0 {
		// Detached: an interrupted run is still a run that finished, with a
		// summary of what it got done.
		_ = l.FinishRun(context.WithoutCancel(ctx), a.runID, ledger.RunSummary{Notes: rep.Summary()})
	}
	return rep, err
}

// applier carries the state one Apply run accumulates: the run it logs
// under, the tags it ensured once, and the quarantine names already claimed —
// by this run and by every one before it.
type applier struct {
	client      server.Server
	l           *ledger.Ledger
	opts        Options
	runID       int64
	tagID       string
	mistagTagID string
	// own is custodian's own two tags as Stash knows them, looked up once
	// (ownTags) so the union can leave them behind.
	own   *ownTags
	names *quarantineNames
	// approvedNames are the names the group at hand was approved with (Approval).
	approvedNames map[string]string
	// oldDirs are earlier quarantine dirs: a copy there is never kept.
	oldDirs []string
	// watch reads the sidecar plans' errors across the run: it is what tells
	// one stale path from a library that is not reachable at all.
	watch sidecar.Watch
	// current is the group being written to, so that its first write can put
	// it on record (record).
	current *claim
	// fixed: the server cannot rename a file as it moves it (server.NoRename),
	// so a file keeps its name in quarantine or is not quarantined at all.
	fixed bool
}

// skipError is why a group was left alone before any write: a skip, not a
// failure.
type skipError struct{ reason string }

func (e skipError) Error() string { return e.reason }

// namedFile is a file about to be quarantined under its own name.
type namedFile struct{ what, basename string }

// claimKept claims each file's own name in the quarantine dir, for a server
// that cannot rename: all of them, or none and why, when one is taken there
// already or by another of these files. Names are compared as quarantineNames
// does, by stem.
func (a *applier) claimKept(files []namedFile) string {
	seen := map[string]string{}
	for _, f := range files {
		k := stemKey(f.basename)
		if a.names.stems[k] {
			return fmt.Sprintf("%s's file %s cannot go into %s: a file with that name (before its extension) is there already, and this server cannot rename a file as it moves it — "+
				"the group waits until the name is free (prune or undo what holds it), or rename the file in the library, sync and plan again",
				f.what, f.basename, a.opts.QuarantineDir)
		}
		if other, ok := seen[k]; ok {
			return fmt.Sprintf("%s and %s have files with the same name before the extension (%s), and this server cannot rename a file as it moves it, so they cannot both go into %s — "+
				"rename one of them in the library, sync and plan again",
				other, f.what, f.basename, a.opts.QuarantineDir)
		}
		seen[k] = f.what
	}
	for k := range seen {
		a.names.stems[k] = true
	}
	return ""
}

// claim is one group's entry in the ledger as something apply has written to.
type claim struct {
	signature string
	recorded  bool
}

// record puts the current group on record as quarantined under this run, once,
// BEFORE its first write is logged or sent. It used to happen after the last:
// a group that broke or was interrupted part-way then stayed `certain` with no
// applying run, where undo refused it, `undo --run` did not find it and prune
// did not look — its moved losers stranded — and the next apply took it again,
// from inside quarantine. Recorded first, the worst a crash can leave is a
// group on record with nothing done to it, which undo hands back untouched.
//
// `quarantined` is the verdict for it, part-way or not: it is the one a scan
// and a rejudge leave alone (ledger.terminalVerdictList), so the keeper and the
// steps undo needs cannot be cleared from under it, and prune holds any group
// in it whose losers are not all tagged and inside quarantine.
func (a *applier) record(ctx context.Context) error {
	c := a.current
	if c == nil || c.recorded {
		return nil
	}
	if err := a.l.SetOutcome(context.WithoutCancel(ctx), c.signature, ledger.VerdictQuarantined, a.runID); err != nil {
		return fmt.Errorf("nothing was sent — the group could not be put on record first: %w", err)
	}
	c.recorded = true
	return nil
}

// partWayNote is what a group left part-way tells the operator.
func partWayNote(signature string, runID int64) string {
	return fmt.Sprintf("apply did not finish this group. It is on record as quarantined under run %d so that what was done can be found: "+
		"`custodian undo %s --commit` reverses it, after which `custodian apply` takes the group again. "+
		"Until then `prune` holds it while any loser is untagged or outside quarantine", runID, signature)
}

func (a *applier) run(ctx context.Context, rep *Report, groups []ledger.Group, files map[string]ledger.PrimaryFile, mistags, multifiles []ledger.Group) error {
	if err := a.backup(ctx, rep); err != nil {
		return err
	}
	// The watch is asked before every group, not after: once the library
	// backend is gone, or plainly not there, the next video must not move.
	// So is the context: an interrupted run starts nothing new.
	acted := 0
	for i, g := range groups {
		if a.watch.Stopped() != nil || ctx.Err() != nil {
			break
		}
		if a.opts.Limit > 0 && acted == a.opts.Limit {
			rep.BeyondLimit += len(groups) - i
			break
		}
		gr := a.group(ctx, g, files)
		if gr.Done || gr.Recorded {
			acted++
		}
		rep.Groups = append(rep.Groups, gr)
		a.each()
	}
	// One budget for both: --limit N quarantines from at most N groups.
	for i, g := range multifiles {
		if a.watch.Stopped() != nil || ctx.Err() != nil {
			break
		}
		if a.opts.Limit > 0 && acted == a.opts.Limit {
			rep.BeyondLimit += len(multifiles) - i
			break
		}
		mr := a.multifileGroup(ctx, g)
		if mr.Done || mr.Recorded {
			acted++
		}
		rep.Multifiles = append(rep.Multifiles, mr)
		a.each()
	}
	for _, g := range mistags {
		if a.watch.Stopped() != nil || ctx.Err() != nil {
			break
		}
		rep.Mistags = append(rep.Mistags, a.mistag(ctx, g))
		a.each()
	}
	// Written even when the run stops early: what was quarantined before the
	// stop is exactly what `undo` has to be able to find.
	a.writeChanges(rep)
	if stop := a.watch.Stopped(); stop != nil {
		return fmt.Errorf("reclaim: apply stopped early: %w", stop)
	}
	return interruptedRun(ctx, "apply")
}

func (a *applier) each() {
	if a.opts.Each != nil {
		a.opts.Each()
	}
}

// writeChanges appends this run's entries to <backup file>.changes.json
// (REBUILD.md §4.4's Reversal paragraph), once there is a verified backup to
// put it beside. A dry run has neither a backup nor anything to reverse, so
// it writes nothing.
func (a *applier) writeChanges(rep *Report) {
	if !a.opts.Commit || !rep.Backup.Taken {
		return
	}
	path := rep.Backup.changesPath()
	entries := changeEntriesFromReport(*rep, time.Now().UTC().Format(time.RFC3339))
	if err := writeChanges(path, entries); err != nil {
		rep.ChangesErr = err.Error()
		return
	}
	if len(entries) > 0 {
		rep.ChangesFile = path
	}
}

// backup is §4.4 step 1. A commit run that cannot take a verified backup
// stops here, before the first write.
func (a *applier) backup(ctx context.Context, rep *Report) error {
	if !a.opts.Commit {
		return nil
	}
	if err := os.MkdirAll(a.opts.BackupDir, 0o755); err != nil {
		return fmt.Errorf("reclaim: creating the backup directory %s: %w", a.opts.BackupDir, err)
	}
	// The rows are detached from cancellation like every other (sendLogged);
	// the download is not — it writes nothing, and may be abandoned.
	logCtx := context.WithoutCancel(ctx)
	sb, onServer := a.client.(server.ServerBackup)
	row := ledger.Mutation{RunID: a.runID, Kind: "backup", Target: a.opts.BackupDir, Note: "DownloadVerifiedBackup"}
	if onServer {
		row.Target, row.Note = "server", "server-side database backup"
	}
	id, err := a.l.AppendMutation(logCtx, row)
	if err != nil {
		return err
	}
	if onServer {
		return a.serverBackup(ctx, sb, id, rep)
	}
	// Never IncludeBlobs: with blobs on disk the server answers with a zip, which cannot be verified.
	m, err := a.client.DownloadVerifiedBackup(ctx, stash.BackupOptions{}, a.opts.BackupDir)
	if err != nil {
		_ = a.l.MarkMutation(logCtx, id, false, err.Error())
		rep.Backup.Err = err.Error()
		return fmt.Errorf("reclaim: no verified backup, so nothing was written: %w", err)
	}
	rep.Backup.Taken = true
	rep.Backup.File = filepath.Join(a.opts.BackupDir, m.File)
	rep.Backup.Manifest = rep.Backup.File + stash.ManifestSuffix
	rep.Backup.Bytes = m.Bytes
	return a.l.MarkMutation(logCtx, id, true, rep.Backup.Manifest)
}

// serverBackup is the backup on a server that keeps it on its own disk: it
// must report a file with something in it, and the report says where that is.
func (a *applier) serverBackup(ctx context.Context, sb server.ServerBackup, id int64, rep *Report) error {
	logCtx := context.WithoutCancel(ctx)
	info, err := sb.ServerBackup(ctx)
	if err != nil {
		_ = a.l.MarkMutation(logCtx, id, false, err.Error())
		rep.Backup.Err = err.Error()
		return fmt.Errorf("reclaim: no backup, so nothing was written: %w", err)
	}
	rep.Backup.Taken = true
	rep.Backup.ServerFile = info.Path
	rep.Backup.Bytes = info.Bytes
	return a.l.MarkMutation(logCtx, id, true, "on the server: "+info.Path)
}

// group runs §4.4 steps 2–5 over one candidate group. An error mid-group
// stops that group and is reported; the caller moves on to the next. A group
// stopped after its first write is on record all the same (record), so that
// undo can reverse the part that was done.
func (a *applier) group(ctx context.Context, g ledger.Group, files map[string]ledger.PrimaryFile) GroupReport {
	gr := GroupReport{Signature: g.Signature, Keeper: g.Keeper}
	a.approvedNames = a.opts.Approved[g.Signature].Names

	fresh, reason, err := a.fetch(ctx, g, files)
	switch {
	case err != nil:
		gr.Skipped, gr.Reason = true, err.Error()
		return gr
	case reason != "":
		gr.Skipped, gr.Reason = true, reason
		return gr
	}

	if a.opts.Sidecars == nil {
		gr.Notes = append(gr.Notes,
			"sidecars: no library access configured, so subtitles beside a loser stay where they are")
	}

	// Everything that can refuse the group is settled before its first write.
	// The union is that write: sent first and the loser found unusable
	// afterwards, it leaves the keeper carrying the metadata of a scene that
	// never left.
	plans, err := a.planLosers(ctx, fresh.losers)
	if skip := (skipError{}); errors.As(err, &skip) {
		gr.Skipped, gr.Reason = true, skip.reason
		return gr
	}
	if err != nil {
		for _, p := range plans {
			gr.Losers = append(gr.Losers, p.report)
		}
		gr.Errs = append(gr.Errs, err.Error())
		return gr
	}
	noteSharedBetweenLosers(plans, fresh.losers)
	union, err := a.planUnion(ctx, g, fresh.keeper, fresh.losers, &gr)
	if err != nil {
		gr.Errs = append(gr.Errs, err.Error())
		return gr
	}
	gr.Plan = groupDigest(fresh.keeper, union, plans)
	if a.opts.differs(g.Signature, gr.Plan) {
		gr.Skipped, gr.Reason = true, ChangedReason
		return gr
	}
	gr.Union = union.step

	// From here on the group is written to, and its first write puts it on
	// record (record) — so however the writing ends, undo can find it.
	c := &claim{signature: g.Signature}
	a.current = c
	err = a.write(ctx, fresh, union, plans, &gr)
	a.current = nil
	gr.Recorded = c.recorded
	if err != nil {
		gr.Errs = append(gr.Errs, err.Error())
		if c.recorded {
			gr.Notes = append(gr.Notes, partWayNote(g.Signature, a.runID))
		}
		return gr
	}

	// §4.4 step 4. Losers stay separate scenes in this design, so the keeper
	// should still hold exactly its own file. Say so rather than act.
	if n := len(fresh.keeper.Files); n > 1 {
		gr.Notes = append(gr.Notes, fmt.Sprintf(
			"keeper %s holds %d files — apply did not cause that and does not touch it; run the multifile signal",
			fresh.keeper.ID, n))
	}

	gr.Done = true
	return gr
}

// write is a group's writes, in §4.4's order: the union, then each loser's tag,
// move and sidecars. It stops at the first that fails or is interrupted.
func (a *applier) write(ctx context.Context, fresh freshGroup, union unionPlan, plans []loserPlan, gr *GroupReport) error {
	if err := a.union(ctx, union); err != nil {
		return err
	}
	for _, p := range plans {
		if a.opts.Commit {
			var d float64
			for _, s := range fresh.losers {
				if pf := s.PrimaryFile(); s.ID == p.sceneID && pf != nil {
					d = pf.Duration
				}
			}
			if err := a.l.RecordApplied(context.WithoutCancel(ctx), gr.Signature,
				ledger.AppliedFile{SceneID: p.sceneID, FileID: p.fileID, Path: p.report.To, Duration: d}); err != nil {
				return err
			}
		}
		lr, err := a.quarantine(ctx, p)
		gr.Losers = append(gr.Losers, lr)
		gr.Bytes += lr.Bytes
		if err != nil {
			return err
		}
	}
	return nil
}

// quarantineOf is the quarantine dir, current or earlier, holding p, or "".
func (a *applier) quarantineOf(p string) string {
	if insideDir(p, a.opts.QuarantineDir) {
		return a.opts.QuarantineDir
	}
	for _, d := range a.oldDirs {
		if insideDir(p, d) {
			return d
		}
	}
	return ""
}

// freshGroup is one group as Stash reports it right now, not as the ledger
// remembers it.
type freshGroup struct {
	keeper *stash.Scene
	losers []stash.Scene
}

// fetch re-reads the keeper and every loser from Stash (§4.4 step 2's
// precondition). The ledger can be hours stale, and a scene that has since
// been deleted, emptied or moved is a group to leave alone, not to act on.
// A non-empty reason means "skip this group", and is not an error.
func (a *applier) fetch(ctx context.Context, g ledger.Group, files map[string]ledger.PrimaryFile) (freshGroup, string, error) {
	var out freshGroup
	if g.Keeper == "" {
		return out, "no keeper stored — run `custodian plan`; where it chose none, its report says why", nil
	}
	if reason := keeperRefusal(g); reason != "" {
		return out, reason, nil
	}

	keeper, reason, err := a.scene(ctx, g.Keeper, files)
	if err != nil || reason != "" {
		return out, reason, err
	}
	if pf := keeper.PrimaryFile(); a.quarantineOf(pf.Path) != "" {
		return out, fmt.Sprintf("keeper %s's file %s is inside %s — move it into the library and sync, or re-plan",
			g.Keeper, pf.Path, a.quarantineOf(pf.Path)), nil
	}
	// By the ledger, not the path: quarantine_dir may have changed since.
	if other, err := a.l.QuarantinedWith(ctx, g.Keeper, g.Signature); err != nil || other != "" {
		if err != nil {
			return out, "", err
		}
		return out, fmt.Sprintf("keeper %s is in quarantine for group %s — prune that group (or `custodian undo %s`), then `custodian plan` again", g.Keeper, other, other), nil
	}
	if reason, err := cutKeeperReason(ctx, a.l, g.Keeper, g.SceneIDs); err != nil || reason != "" {
		return out, reason, err
	}
	out.keeper = keeper

	for _, id := range g.SceneIDs {
		if id == g.Keeper {
			continue
		}
		loser, reason, err := a.scene(ctx, id, files)
		if err != nil || reason != "" {
			return freshGroup{}, reason, err
		}
		if other, err := a.l.QuarantinedWith(ctx, id, g.Signature); err != nil || other != "" {
			if err != nil {
				return freshGroup{}, "", err
			}
			return freshGroup{}, fmt.Sprintf("scene %s is in quarantine for group %s — prune that group (or `custodian undo %s`), then `custodian plan` again", id, other, other), nil
		}
		if pf := loser.PrimaryFile(); insideDir(pf.Path, a.opts.QuarantineDir) {
			return freshGroup{}, alreadyQuarantinedReason("scene "+id, pf.Path, a.opts.QuarantineDir, g.Signature), nil
		}
		// Overlapping groups settle one at a time, or a copy one of them keeps
		// is quarantined by the other.
		if mf, _, err := a.l.OtherGroupOn(ctx, id, g.Signature, true); err != nil || mf != "" {
			if err != nil {
				return freshGroup{}, "", err
			}
			return freshGroup{}, fmt.Sprintf("scene %s has a file in quarantine for multifile group %s — prune that group first (or `custodian undo %s`), then `custodian plan` again", id, mf, mf), nil
		}
		if other, verdict, err := a.l.KeeperElsewhere(ctx, id, g.Signature); err != nil || other != "" {
			if err != nil {
				return freshGroup{}, "", err
			}
			next := "apply and prune that group first"
			if verdict == ledger.VerdictQuarantined {
				next = fmt.Sprintf("prune that group first (or `custodian undo %s`)", other)
			}
			return freshGroup{}, fmt.Sprintf("scene %s is the keeper of group %s, which is not settled — %s, then `custodian plan` again", id, other, next), nil
		}
		out.losers = append(out.losers, *loser)
	}
	if len(out.losers) == 0 {
		return freshGroup{}, "no losers left in the group", nil
	}
	// Every loser is outside quarantine by now, so a scene plan left out for
	// being inside it has moved since: the keeper was chosen without it.
	for _, s := range g.Steps {
		if ids, ok := strings.CutPrefix(s.Outcome, "excluded: "); ok && s.Rule == "location" {
			return freshGroup{}, fmt.Sprintf("plan left scene(s) %s out while their file was in quarantine, and it has moved since — run `custodian plan` again", ids), nil
		}
	}
	if !signatureMatches(g.Signature, out.scenes()) {
		return freshGroup{}, staleSignatureReason, nil
	}
	others := map[string]float64{}
	for _, s := range out.losers {
		if pf := s.PrimaryFile(); pf != nil {
			others["scene "+s.ID] = pf.Duration
		} else {
			others["scene "+s.ID] = 0
		}
	}
	if reason, err := liveShortReason(ctx, a.l, keeper, g.SceneIDs, others, ""); err != nil || reason != "" {
		return freshGroup{}, reason, err
	}
	return out, "", nil
}

// alreadyQuarantinedReason is why a group holding a file that already sits in
// quarantine is left alone. Apply never logs or sends a move that starts there:
// the row's From is what undo restores a file to, and a second move would make
// that the quarantine directory itself. A file gets there without its group
// being on record when an older custodian was interrupted part-way through it.
func alreadyQuarantinedReason(what, filePath, dir, signature string) string {
	return fmt.Sprintf("%s's file %s is already inside %s, and moving it again would record quarantine as where it came from; "+
		"if an earlier apply left it there, `custodian undo %s` reverses that apply, otherwise move it into the library, sync, and run `custodian plan` again",
		what, filePath, dir, signature)
}

// staleSignatureReason is why a group whose files changed is skipped. It
// names no file: the signature says that a member changed, not which one.
const staleSignatureReason = "the files in Stash are not the files this group was judged on " +
	"(a primary file's oshash changed) — re-run `custodian sync` and `custodian scan`"

// scenes is every member of the group, keeper first.
func (g freshGroup) scenes() []*stash.Scene {
	out := make([]*stash.Scene, 0, len(g.losers)+1)
	out = append(out, g.keeper)
	for i := range g.losers {
		out = append(out, &g.losers[i])
	}
	return out
}

// signatureMatches reports whether the scenes' primary files, as Stash holds
// them now, are the files the group's signature was built from. The path
// check in scene cannot tell: a file replaced in place, or a primary swapped
// for another file Stash then renamed, keeps the path and is a different
// video. The signature is internal/evidence's — each member's primary-file
// oshash, "scene:<id>" where it has none — and is compared as a multiset,
// because two members holding the same bytes contribute the same token twice.
func signatureMatches(signature string, scenes []*stash.Scene) bool {
	want := ledger.SignatureTokens(signature)
	if len(want) != len(scenes) {
		return false
	}
	got := make([]string, 0, len(scenes))
	for _, sc := range scenes {
		got = append(got, signatureToken(sc))
	}
	want = append([]string(nil), want...)
	sort.Strings(want)
	sort.Strings(got)
	return slices.Equal(want, got)
}

// signatureToken is one scene's share of a group signature. A scene with no
// file has no token any signature could hold.
func signatureToken(sc *stash.Scene) string {
	if pf := sc.PrimaryFile(); pf != nil {
		if h, ok := pf.Fingerprint("oshash"); ok && h != "" {
			return h
		}
	}
	return "scene:" + sc.ID
}

// keeperRefusal holds the stored keeper to the group it is stored on, and
// returns why it cannot be kept, or "". Everything that is not the keeper is
// quarantined, so a wrong keeper is the costliest thing a group can carry, and
// the ledger clearing a stale one (on a verdict change, or when it leaves the
// group) is not a reason for apply to take it on trust.
//
// A keeper from outside the group would make every member a loser. And in a
// `partial` group only a copy that matches the canonical runtime may be kept
// (REBUILD.md §4.3: completeness sits above every quality rule): plan
// restricts its choice to evidence.CompleteSceneIDs, and a keeper outside that
// set is a clip about to outlive the full scene.
func keeperRefusal(g ledger.Group) string {
	if !slices.Contains(g.SceneIDs, g.Keeper) {
		return fmt.Sprintf("keeper %s is not one of this group's scenes (%s) — run `custodian plan` again",
			g.Keeper, strings.Join(g.SceneIDs, ", "))
	}
	if g.Verdict != ledger.VerdictPartial {
		return ""
	}
	complete := evidence.CompleteSceneIDs(g)
	switch {
	case len(complete) == 0:
		return "the group is `partial` and no scene in it is recorded as a complete copy — run `custodian rejudge`, then `custodian plan`"
	case !slices.Contains(complete, g.Keeper):
		return fmt.Sprintf("keeper %s is not a complete copy: the group is `partial` and only scene(s) %s match the canonical runtime — run `custodian plan` again",
			g.Keeper, strings.Join(complete, ", "))
	}
	return ""
}

// scene fetches one scene and checks it against what the ledger recorded.
func (a *applier) scene(ctx context.Context, id string, files map[string]ledger.PrimaryFile) (*stash.Scene, string, error) {
	sc, found, err := a.client.FindScene(ctx, id)
	if err != nil {
		return nil, "", err
	}
	if !found {
		return nil, fmt.Sprintf("scene %s is gone from Stash since the last sync", id), nil
	}
	pf := sc.PrimaryFile()
	if pf == nil {
		return nil, fmt.Sprintf("scene %s has no file", id), nil
	}
	// The ledger reports live primaries only. A scene absent from it lost the
	// file the group was judged on, and whatever Stash shows there now was
	// never compared with anything — there is no recorded path to hold it to.
	known, ok := files[id]
	if !ok {
		return nil, fmt.Sprintf("scene %s has no live primary file in the ledger — re-run `custodian sync` and `custodian scan`", id), nil
	}
	if known.Path != "" && known.Path != pf.Path {
		return nil, fmt.Sprintf("scene %s moved since the last sync (%s → %s) — re-run `custodian sync`",
			id, known.Path, pf.Path), nil
	}
	return sc, "", nil
}

// unionPlan is what a group's union will write, worked out before the group's
// first write.
type unionPlan struct {
	keeperID string
	// untag holds the ids of the quarantine tags the keeper carries.
	untag  []string
	update stash.SceneUpdate
	step   *UnionStep
}

// planUnion reads what union needs and writes nothing.
func (a *applier) planUnion(ctx context.Context, g ledger.Group, keeper *stash.Scene, losers []stash.Scene, gr *GroupReport) (unionPlan, error) {
	own, err := a.ownTags(ctx)
	if err != nil {
		return unionPlan{}, err
	}
	p := unionPlan{keeperID: keeper.ID}
	names := labelsOf(keeper)
	for i := range losers {
		maps.Copy(names, labelsOf(&losers[i]))
	}
	keeper, p.untag = a.withoutOwnTag(own, keeper, gr)

	rules, err := readLinkRules(ctx, a.l, g)
	if err != nil {
		return unionPlan{}, err
	}
	update, drops := rules.union(*keeper, own.strippedFrom(losers))
	fields := unionFields(update)
	update.ID = keeper.ID
	p.update = update
	p.step = &UnionStep{
		Scene: keeper.ID, Fields: fields,
		Before: snapshotBefore(keeper, fields), After: snapshotAfter(update),
	}
	p.step.Edits = names.edits(fields, p.step.Before, p.step.After)
	p.step.Dropped = drops
	for _, d := range drops {
		line := fmt.Sprintf("%s: kept %s, dropped %s", d.Endpoint, d.Kept, d.Dropped)
		if d.Kept == "" {
			line = fmt.Sprintf("%s: %s is not carried over: %s", d.Endpoint, d.Dropped, d.Why)
		}
		p.step.Conflicts = append(p.step.Conflicts, line)
	}
	return p, nil
}

// union is §4.4 step 2: everything the losers know lands on the keeper
// before they are taken out of the way. The mutation logged carries the
// keeper's before/after values as JSON (REBUILD.md §4.4's Reversal
// paragraph) — what `custodian undo` reads back to restore them.
func (a *applier) union(ctx context.Context, p unionPlan) error {
	if len(p.untag) > 0 {
		if err := a.do(ctx, ledger.Mutation{
			Kind: "untag", Target: "scene " + p.keeperID, From: a.opts.Tag, Note: "bulkSceneUpdate REMOVE — the keeper is not quarantined",
		}, func(ctx context.Context) error { return a.client.RemoveSceneTags(ctx, p.untag, p.keeperID) }); err != nil {
			return err
		}
	}
	if len(p.step.Fields) == 0 {
		return nil
	}

	fromJSON, err := json.Marshal(p.step.Before)
	if err != nil {
		return fmt.Errorf("reclaim: encoding union before-state: %w", err)
	}
	toJSON, err := json.Marshal(p.step.After)
	if err != nil {
		return fmt.Errorf("reclaim: encoding union after-state: %w", err)
	}
	return a.do(ctx, ledger.Mutation{
		Kind: "union", Target: "scene " + p.keeperID,
		From: string(fromJSON), To: string(toJSON), Note: "sceneUpdate",
	}, func(ctx context.Context) error { return a.client.UpdateScene(ctx, p.update) })
}

// ownTags is custodian's own two tags as this Stash knows them. A scene's
// tags are matched by id as well as by name, because EnsureTag settles for an
// alias: a quarantine tag the operator renamed, keeping the old name as an
// alias, is still the one apply puts on losers.
type ownTags struct {
	quarantineName, mistagName string
	quarantineID, mistagID     string
}

// ownTags looks the two tags up once per run. Reads only — a dry run asks too,
// and a tag that does not exist yet is simply one no scene can carry.
func (a *applier) ownTags(ctx context.Context) (*ownTags, error) {
	if a.own != nil {
		return a.own, nil
	}
	own := &ownTags{quarantineName: a.opts.Tag, mistagName: a.opts.MistagTag}
	for _, t := range []struct {
		name string
		id   *string
	}{{a.opts.Tag, &own.quarantineID}, {a.opts.MistagTag, &own.mistagID}} {
		id, err := tagID(ctx, a.client, t.name)
		if err != nil {
			return nil, err
		}
		*t.id = id
	}
	a.own = own
	return own, nil
}

// tagID finds a tag by name, else by alias; "" when there is none.
func tagID(ctx context.Context, c server.Server, name string) (string, error) {
	id, found, err := c.FindTagIDByName(ctx, name)
	if err == nil && !found {
		id, _, err = c.FindTagIDByAlias(ctx, name)
	}
	if err != nil {
		return "", fmt.Errorf("reclaim: looking up tag %s: %w", name, err)
	}
	return id, nil
}

func (o *ownTags) isQuarantine(t stash.Tag) bool {
	return (o.quarantineID != "" && t.ID == o.quarantineID) || strings.EqualFold(t.Name, o.quarantineName)
}

func (o *ownTags) isMistag(t stash.Tag) bool {
	return (o.mistagID != "" && t.ID == o.mistagID) || strings.EqualFold(t.Name, o.mistagName)
}

// strippedFrom returns the losers as the union should see them: without
// custodian's own tags. Those say where a scene stands with custodian, not
// what it is. A loser carries the quarantine tag whenever its group is tried
// again — tag() runs before moveFiles, so a failed or timed-out move leaves it
// tagged — or when a quarantined scene turns up in a new, larger group; and
// Union's tag policy is Combine, so the keeper would take it: the tag the
// operator searches Stash for to find what may be deleted.
func (o *ownTags) strippedFrom(losers []stash.Scene) []stash.Scene {
	out := make([]stash.Scene, len(losers))
	for i, sc := range losers {
		var tags []stash.Tag
		for _, t := range sc.Tags {
			if !o.isQuarantine(t) && !o.isMistag(t) {
				tags = append(tags, t)
			}
		}
		sc.Tags = tags
		out[i] = sc
	}
	return out
}

// withoutOwnTag finds the quarantine tag on a keeper that carries it — an
// earlier run leaked it there, or the scene is another group's loser — for
// union to take off, and returns the keeper as it then stands, which is what
// the union's logged before-state is read from: undo restores that state, and
// must not restore the tag with it. A keeper is by definition not something to review and
// delete. The mistag tag is left on: it asks for the keeper's metadata to be
// looked at, which moving its duplicates out of the way does not answer.
func (a *applier) withoutOwnTag(own *ownTags, keeper *stash.Scene, gr *GroupReport) (*stash.Scene, []string) {
	var remove []string
	var kept []stash.Tag
	for _, t := range keeper.Tags {
		switch {
		case own.isQuarantine(t):
			remove = append(remove, t.ID)
			continue
		case own.isMistag(t):
			gr.Notes = append(gr.Notes, fmt.Sprintf(
				"keeper %s carries %s — left on it: its metadata is still to be reviewed", keeper.ID, a.opts.MistagTag))
		}
		kept = append(kept, t)
	}
	if len(remove) == 0 {
		return keeper, nil
	}
	gr.Notes = append(gr.Notes, fmt.Sprintf(
		"keeper %s carries %s, the tag that marks scenes to review and delete — %s from the keeper",
		keeper.ID, a.opts.Tag, verb(!a.opts.Commit, "removed", "it would be removed")))

	cleaned := *keeper
	cleaned.Tags = kept
	return &cleaned, remove
}

// loserPlan is one loser's quarantine, worked out in full before anything is
// written: where its file goes and which companions follow it.
type loserPlan struct {
	sceneID  string
	fileID   string
	from     string
	basename string
	report   LoserReport
	sidecars []sidecar.PlannedMove
}

// planLosers plans every loser of a group, before the group's first write.
//
// The sidecar plan is also the check that this machine can see the loser at
// all. A plan that fails for an ordinary reason is a note — a subtitle is
// never worth losing the reclaim over. A loser that is not visible, or a
// library backend that has gone away, is not ordinary (sidecar.Watch): moving
// it would strand subtitles nothing could then find, so it holds the whole
// group — keeper and the other losers included — exactly as it was. The plans
// made so far come back with the error, for the report.
func (a *applier) planLosers(ctx context.Context, losers []stash.Scene) ([]loserPlan, error) {
	if a.fixed {
		files := make([]namedFile, 0, len(losers))
		for i := range losers {
			files = append(files, namedFile{"scene " + losers[i].ID, losers[i].PrimaryFile().Basename})
		}
		if why := a.claimKept(files); why != "" {
			return nil, skipError{why}
		}
	}
	plans := make([]loserPlan, 0, len(losers))
	for i := range losers {
		loser := &losers[i]
		pf := loser.PrimaryFile()
		p := loserPlan{
			sceneID: loser.ID, fileID: pf.ID, from: pf.Path,
			basename: a.quarantineName(pf.Basename, loser.ID, pf.ID),
		}
		p.report = LoserReport{
			SceneID: loser.ID, FileID: pf.ID, From: pf.Path, Bytes: pf.Size,
			To: pathmap.Join(a.opts.QuarantineDir, p.basename),
		}

		// Planned BEFORE the video moves: afterwards the source directory no
		// longer holds the context that tells competing videos apart.
		planned, err := a.opts.Sidecars.Plan(ctx, pf.Path, p.report.To)
		if a.watch.Observe(err) {
			plans = append(plans, p)
			return plans, fmt.Errorf("nothing in this group was touched — scene %s left where it is, untagged and unmoved: %w", loser.ID, err)
		}
		if err != nil {
			p.report.Notes = append(p.report.Notes, fmt.Sprintf("could not inspect sidecars: %v", err))
		}
		p.sidecars = planned
		plans = append(plans, p)
	}
	return plans, nil
}

// quarantine is §4.4 step 3 for one planned loser: tag it, move its file, then
// move the sidecars after Stash confirms.
func (a *applier) quarantine(ctx context.Context, p loserPlan) (LoserReport, error) {
	lr := p.report
	p.sidecars = a.replanShared(ctx, p.from, lr.To, p.sidecars)

	if err := a.tag(ctx, p.sceneID); err != nil {
		return lr, err
	}
	lr.Tagged = true

	if err := a.do(ctx, ledger.Mutation{
		Kind: "move", Target: "file " + p.fileID, From: p.from, To: lr.To, Note: "moveFiles",
	}, func(ctx context.Context) error {
		return a.client.MoveFiles(ctx, []string{p.fileID},
			stash.MoveTarget{Folder: a.opts.QuarantineDir, Basename: p.basename})
	}); err != nil {
		return lr, err
	}
	lr.Moved = true

	lr.Sidecars = a.resolveSidecars(ctx, p.sidecars)
	return lr, nil
}

// replanShared plans a video's sidecars again just before it moves, when the
// up-front plan left one to a co-owner: that co-owner may be a loser of the
// same group that has moved since, and the subtitle is this video's now.
func (a *applier) replanShared(ctx context.Context, from, to string, planned []sidecar.PlannedMove) []sidecar.PlannedMove {
	if !a.opts.Commit || !slices.ContainsFunc(planned, func(m sidecar.PlannedMove) bool { return m.Shared != "" }) {
		return planned
	}
	again, err := a.opts.Sidecars.Plan(ctx, from, to)
	if err != nil {
		return planned
	}
	return again
}

// resolveSidecars applies the planned companion-file moves, after the
// video's own move succeeded, and logs each one — a dry run only records the
// plan. Shared by a loser scene's quarantine and a multifile file's
// quarantine (quarantineFile), which differ in everything but this tail.
func (a *applier) resolveSidecars(ctx context.Context, planned []sidecar.PlannedMove) []SidecarMove {
	out := make([]SidecarMove, len(planned))
	for i, m := range planned {
		out[i] = SidecarMove{From: m.SrcStash, To: m.DstStash}
	}
	if !a.opts.Commit || len(planned) == 0 {
		return out
	}
	// A video and its subtitles are one step as far as an interrupt goes: the
	// video has moved, and captions left behind are what nothing matches again.
	ctx = context.WithoutCancel(ctx)

	res := a.opts.Sidecars.Apply(ctx, planned)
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
		a.logSidecar(ctx, out[i])
	}
	return out
}

func (a *applier) logSidecar(ctx context.Context, m SidecarMove) {
	ctx = context.WithoutCancel(ctx)
	id, err := a.l.AppendMutation(ctx, ledger.Mutation{
		RunID: a.runID, Kind: "sidecar", Target: pathmap.Base(m.From), From: m.From, To: m.To,
	})
	if err != nil {
		return
	}
	_ = a.l.MarkMutation(ctx, id, m.Done, m.Note)
}

// tag puts the quarantine tag on a loser, creating the tag once per run.
func (a *applier) tag(ctx context.Context, sceneID string) error {
	return a.do(ctx, ledger.Mutation{
		Kind: "tag", Target: "scene " + sceneID, To: a.opts.Tag, Note: "bulkSceneUpdate ADD",
	}, func(ctx context.Context) error {
		tagID, err := a.ensureTag(ctx)
		if err != nil {
			return err
		}
		return a.client.AddSceneTags(ctx, []string{tagID}, sceneID)
	})
}

func (a *applier) ensureTag(ctx context.Context) (string, error) {
	if a.tagID != "" {
		return a.tagID, nil
	}
	id, err := a.client.EnsureTag(ctx, a.opts.Tag)
	if err != nil {
		return "", fmt.Errorf("reclaim: ensuring tag %s: %w", a.opts.Tag, err)
	}
	a.tagID = id
	return id, nil
}

// quarantineName is the basename a loser's file takes in the quarantine
// directory: its own, unless the stem is already taken there (quarantineNames).
func (a *applier) quarantineName(basename, id, fileID string) string {
	if a.fixed {
		return basename // claimed whole by claimKept
	}
	if a.names == nil {
		a.names = newQuarantineNames()
	}
	if name := a.approvedNames[fileID]; name != "" && !a.names.stems[stemKey(name)] {
		a.names.claim(name)
		return name
	}
	return a.names.name(basename, id)
}

// quarantineNames hands out basenames in the quarantine directory, which is
// flat: every loser from every folder of the library lands in the one place,
// and two performers' copies of one scene routinely share a filename.
//
// A name is unique by STEM, compared without case, not by basename. Sidecars
// are matched to a video by its stem (internal/sidecar), so clip.mp4 and
// clip.mkv side by side each read the other's captions as their own: sidecar
// then treats them as co-owners and, rightly, moves and deletes neither's —
// which in quarantine means a caption nothing ever settles.
type quarantineNames struct {
	stems map[string]bool
}

func newQuarantineNames() *quarantineNames {
	return &quarantineNames{stems: map[string]bool{}}
}

// stemKey is what two names may not share: the basename without its final
// extension — sidecar's own definition of a stem — lowercased, because SMB and
// macOS shares compare names without case and sidecar matches that way too.
func stemKey(basename string) string {
	return strings.ToLower(strings.TrimSuffix(basename, path.Ext(basename)))
}

// claim marks a basename's stem as taken.
func (n *quarantineNames) claim(basename string) {
	n.stems[stemKey(basename)] = true
}

// name returns basename if its stem is free, else the first free of
// <stem>_<id><ext>, <stem>_<id>_2<ext>, … — id being the scene's, or the
// file's for a multifile group — and claims what it returns. The id alone is
// not always enough: a scene undone and applied again finds both its plain and
// its suffixed name in the log.
func (n *quarantineNames) name(basename, id string) string {
	ext := path.Ext(basename)
	stem := strings.TrimSuffix(basename, ext)
	candidate := basename
	for i := 1; n.stems[stemKey(candidate)]; i++ {
		candidate = stem + "_" + id + ext
		if i > 1 {
			candidate = fmt.Sprintf("%s_%s_%d%s", stem, id, i, ext)
		}
	}
	n.claim(candidate)
	return candidate
}

// takenQuarantineNames is every name the quarantine directory is known to
// hold or to have held, before this run adds its own: the destination of every
// move the mutation log records into it, by any run — undone, failed and
// pruned ones too, since the captions that travelled with those videos may
// still be there — and every live file the ledger shows inside it, which
// covers what custodian did not put there. Read from the ledger alone, so a dry
// run names files exactly as the commit will.
func takenQuarantineNames(ctx context.Context, l *ledger.Ledger, dir string) (*quarantineNames, error) {
	names := newQuarantineNames()

	log, err := l.Mutations(ctx, 0)
	if err != nil {
		return nil, fmt.Errorf("reclaim: reading the quarantine names earlier runs used: %w", err)
	}
	for _, m := range log {
		if m.Kind == "move" && insideDir(m.To, dir) {
			names.claim(pathmap.Base(m.To))
		}
	}

	live, err := l.LiveFilePaths(ctx)
	if err != nil {
		return nil, fmt.Errorf("reclaim: reading the files already in quarantine: %w", err)
	}
	for p := range live {
		if insideDir(p, dir) {
			names.claim(pathmap.Base(p))
		}
	}
	return names, nil
}

// keptQuarantineNames is what a quarantine dir holds now, for a server that
// cannot rename: what the server lists there, and what the ledger last saw
// there. Unlike takenQuarantineNames it does not hold a name against the dir
// forever once used: no file could ever take it again.
func keptQuarantineNames(ctx context.Context, nr server.NoRename, l *ledger.Ledger, dir string) (*quarantineNames, error) {
	names := newQuarantineNames()
	there, err := nr.FolderNames(ctx, dir)
	if err != nil {
		return nil, fmt.Errorf("reclaim: listing the quarantine directory: %w", err)
	}
	for _, n := range there {
		names.claim(n)
		// A subtitle left there (prune leaves one that could only follow its
		// keeper renamed) would be taken up by a video of its owner's stem.
		if ext := strings.TrimPrefix(path.Ext(n), "."); slices.Contains(sidecar.DefaultExtensions, strings.ToLower(ext)) {
			stem := strings.TrimSuffix(n, path.Ext(n))
			for i := strings.Index(stem, "."); i > 0; i = nextDot(stem, i) {
				names.claim(stem[:i] + ".x")
			}
		}
	}
	live, err := l.LiveFilePaths(ctx)
	if err != nil {
		return nil, fmt.Errorf("reclaim: reading the files already in quarantine: %w", err)
	}
	for p := range live {
		if insideDir(p, dir) {
			names.claim(pathmap.Base(p))
		}
	}
	return names, nil
}

func nextDot(s string, i int) int {
	if j := strings.Index(s[i+1:], "."); j >= 0 {
		return i + 1 + j
	}
	return -1
}

// do sends one write (sendLogged), unless the run was interrupted before it,
// and puts the group it belongs to on record first (record). A dry run sends
// nothing and logs nothing: the report it builds is the whole of its output.
func (a *applier) do(ctx context.Context, m ledger.Mutation, send func(context.Context) error) error {
	if !a.opts.Commit {
		return nil
	}
	if err := interruptedBefore(ctx, m); err != nil {
		return err
	}
	if err := a.record(ctx); err != nil {
		return err
	}
	m.RunID = a.runID
	return sendLogged(ctx, a.l, m, send)
}

// plannedGroups returns the live `certain` and `partial` groups `plan` has
// chosen a keeper for, capped at limit. `partial` is treated exactly like
// `certain` here (REBUILD.md §4.2): its keeper is already the matching
// copy plan chose among the complete scenes, so the rest of Apply doesn't
// need to know which verdict got it there.
func plannedGroups(ctx context.Context, l *ledger.Ledger, limit int) ([]ledger.Group, error) {
	var all []ledger.Group
	for _, v := range []string{ledger.VerdictCertain, ledger.VerdictPartial} {
		gs, err := l.Groups(ctx, ledger.GroupFilter{Verdict: v})
		if err != nil {
			return nil, err
		}
		all = append(all, gs...)
	}
	out := make([]ledger.Group, 0, len(all))
	for _, g := range all {
		if g.Keeper == "" {
			continue
		}
		out = append(out, g)
		if limit > 0 && len(out) == limit {
			break
		}
	}
	return out, nil
}

// mistagGroups returns the live `mistag` groups the run is for, capped at the
// limit. Unlike
// plannedGroups these have no keeper — every scene in the group gets the
// mistag tag, not just the losers.
func mistagGroups(ctx context.Context, l *ledger.Ledger, opts Options) ([]ledger.Group, error) {
	if opts.NoMistag {
		return nil, nil
	}
	all, err := l.Groups(ctx, ledger.GroupFilter{Verdict: ledger.VerdictMistag})
	if err != nil {
		return nil, err
	}
	all = slices.DeleteFunc(all, func(g ledger.Group) bool { return opts.skips(g.Signature) })
	if opts.Limit > 0 && len(all) > opts.Limit {
		all = all[:opts.Limit]
	}
	return all, nil
}

// mistag tags every scene in g with opts.MistagTag — no file move, no
// keeper: the group's problem is metadata, and the fix is the tag showing
// up for review in Stash's UI.
func (a *applier) mistag(ctx context.Context, g ledger.Group) MistagReport {
	mr := MistagReport{Signature: g.Signature, SceneIDs: g.SceneIDs, Reason: g.Reason, Plan: mistagDigest(a.opts.MistagTag, g.SceneIDs)}
	if a.opts.differs(g.Signature, mr.Plan) {
		mr.Err = ChangedReason
		return mr
	}

	err := a.do(ctx, ledger.Mutation{
		Kind:   "tag",
		Target: fmt.Sprintf("group %s (%d scenes)", g.Signature, len(g.SceneIDs)),
		To:     a.opts.MistagTag, Note: "bulkSceneUpdate ADD",
	}, func(ctx context.Context) error {
		tagID, err := a.ensureMistagTag(ctx)
		if err != nil {
			return err
		}
		return a.client.AddSceneTags(ctx, []string{tagID}, g.SceneIDs...)
	})
	if err != nil {
		mr.Err = err.Error()
		return mr
	}
	mr.Tagged = true
	return mr
}

func (a *applier) ensureMistagTag(ctx context.Context) (string, error) {
	if a.mistagTagID != "" {
		return a.mistagTagID, nil
	}
	id, err := a.client.EnsureTag(ctx, a.opts.MistagTag)
	if err != nil {
		return "", fmt.Errorf("reclaim: ensuring tag %s: %w", a.opts.MistagTag, err)
	}
	a.mistagTagID = id
	return id, nil
}

// multifileGroups returns the live `certain` groups whose evidence is
// `multifile`, capped at limit — REBUILD.md's Phase 5b shape: one scene,
// several byte-equivalent files (§1.5's "Known Stash behaviours": Stash
// attaches a re-scanned file to an existing scene by oshash/md5 only), with
// nothing for `plan` to choose between scenes, so these bypass
// plannedGroups' Keeper requirement entirely and are fetched independently.
func multifileGroups(ctx context.Context, l *ledger.Ledger, limit int) ([]ledger.Group, error) {
	all, err := l.Groups(ctx, ledger.GroupFilter{Verdict: ledger.VerdictCertain})
	if err != nil {
		return nil, err
	}
	out := make([]ledger.Group, 0, len(all))
	for _, g := range all {
		if !IsMultifileGroup(g) {
			continue
		}
		out = append(out, g)
		if limit > 0 && len(out) == limit {
			break
		}
	}
	return out, nil
}

// IsMultifileGroup reports whether g's evidence names it a multifile group.
// Exported so internal/cli's confirm summaries, which count these groups
// too, do not have to reimplement the check.
func IsMultifileGroup(g ledger.Group) bool {
	for _, e := range g.Evidence {
		if e.Kind == "multifile" {
			return true
		}
	}
	return false
}

// FileChoice returns the file id evidence.MultifileGenerator recorded as
// the survivor in g's file_choice step, and a reason to skip when there is
// none — a group `scan` never got to write Steps for. `plan` reports the
// same choice this package acts on, so both read it from here.
func FileChoice(g ledger.Group) (fileID, reason string) {
	for _, s := range g.Steps {
		if s.Rule == "file_choice" {
			return s.Detail, ""
		}
	}
	return "", "no file_choice step recorded — run `custodian scan` again"
}

// multifileGroup runs the multifile shape of §4.4 for one scene: make the
// chosen file (evidence.MultifileGenerator's file_choice step) the scene's
// primary if it is not already, then move every other file in that same
// scene into quarantine. There is no second scene to union metadata from,
// and quarantine is pointless for byte-identical copies — but deleteFiles is
// never the first write against something not yet logged, so the other
// files still make the same move-then-verdict-quarantined trip a loser
// scene's file does, just with no tag: the scene has nothing left to
// distinguish it from any other. Prune later deletes what this leaves
// behind; no merge is needed since it is all one scene.
func (a *applier) multifileGroup(ctx context.Context, g ledger.Group) MultifileReport {
	mr := MultifileReport{Signature: g.Signature}
	a.approvedNames = a.opts.Approved[g.Signature].Names
	if len(g.SceneIDs) != 1 {
		mr.Skipped, mr.Reason = true, fmt.Sprintf("multifile group has %d scenes, want 1", len(g.SceneIDs))
		return mr
	}
	sceneID := g.SceneIDs[0]
	mr.SceneID = sceneID
	// A scene another group would merge away keeps its twin out of
	// quarantine until that group is settled: its prune merges the scene.
	if other, v, err := a.l.OtherGroupOn(ctx, sceneID, g.Signature, false); err != nil || other != "" {
		mr.Skipped = true
		if err != nil {
			mr.Reason = err.Error()
		} else {
			mr.Reason = fmt.Sprintf("scene %s is a loser in group %s (%s) — settle that group first", sceneID, other, v)
		}
		return mr
	}

	chosen, reason := FileChoice(g)
	if reason != "" {
		mr.Skipped, mr.Reason = true, reason
		return mr
	}

	sc, found, err := a.client.FindScene(ctx, sceneID)
	switch {
	case err != nil:
		mr.Skipped, mr.Reason = true, err.Error()
		return mr
	case !found:
		mr.Skipped, mr.Reason = true, fmt.Sprintf("scene %s is gone from Stash since the last sync", sceneID)
		return mr
	}
	if len(sc.Files) < 2 {
		mr.Skipped, mr.Reason = true, fmt.Sprintf(
			"scene %s now holds %d file(s) — nothing left to reclaim", sceneID, len(sc.Files))
		return mr
	}
	// The one token of a multifile signature is the primary file's. Files of
	// one scene that really are the same bytes share it, so it survives this
	// group's own SetPrimaryFile and a retry after a failed move.
	if !signatureMatches(g.Signature, []*stash.Scene{sc}) {
		mr.Skipped, mr.Reason = true, staleSignatureReason
		return mr
	}

	var chosenFile *stash.File
	for i := range sc.Files {
		if sc.Files[i].ID == chosen {
			chosenFile = &sc.Files[i]
			break
		}
	}
	if chosenFile == nil {
		mr.Skipped, mr.Reason = true, fmt.Sprintf("chosen file %s is no longer on scene %s", chosen, sceneID)
		return mr
	}
	if dir := a.quarantineOf(chosenFile.Path); dir != "" {
		mr.Skipped, mr.Reason = true, fmt.Sprintf(
			"chosen file %s is inside %s — move it into the library and sync, or re-plan", chosenFile.Path, dir)
		return mr
	}
	mr.Kept, mr.KeptPath = chosenFile.ID, chosenFile.Path

	// Asked of Stash, now, and of every file that is about to go: the group
	// says these files are one video, and a ledger written before scan compared
	// fingerprints — or a scene that has taken on a merge's leftovers since —
	// can say so wrongly. What is wrong here ends in deleteFiles.
	for i := range sc.Files {
		if sc.Files[i].ID == chosen {
			continue
		}
		if insideDir(sc.Files[i].Path, a.opts.QuarantineDir) {
			mr.Skipped, mr.Reason = true, alreadyQuarantinedReason(
				"file "+sc.Files[i].ID, sc.Files[i].Path, a.opts.QuarantineDir, g.Signature)
			return mr
		}
		if diff := notSameBytes(chosenFile, &sc.Files[i]); diff != "" {
			mr.Skipped, mr.Reason = true, fmt.Sprintf(
				"file %s and the kept file %s are not known to be the same bytes — %s — so nothing was touched; run `custodian sync` and `custodian scan`",
				sc.Files[i].ID, chosen, diff)
			return mr
		}
	}

	if a.opts.Sidecars == nil {
		mr.Notes = append(mr.Notes,
			"sidecars: no library access configured, so subtitles beside a moved file stay where they are")
	}

	if a.fixed {
		var files []namedFile
		for _, f := range sc.Files {
			if f.ID != chosen {
				files = append(files, namedFile{"file " + f.ID, f.Basename})
			}
		}
		if why := a.claimKept(files); why != "" {
			mr.Skipped, mr.Reason = true, why
			return mr
		}
	}

	// As for a group of scenes (planLosers): every file is looked at before
	// the first write, which here is SetPrimaryFile.
	var plans []filePlan
	for i := range sc.Files {
		f := sc.Files[i]
		if f.ID == chosen {
			continue
		}
		p, err := a.planFile(ctx, f)
		plans = append(plans, p)
		if err != nil {
			for _, p := range plans {
				mr.Moved = append(mr.Moved, p.report)
			}
			mr.Errs = append(mr.Errs, err.Error())
			return mr
		}
	}

	primary := ""
	if pf := sc.PrimaryFile(); pf.ID != chosen {
		primary = pf.ID
	}
	mr.Plan = multifileDigest(sceneID, chosenFile, primary, plans)
	if a.opts.differs(g.Signature, mr.Plan) {
		mr.Skipped, mr.Reason = true, ChangedReason
		return mr
	}

	// As for a group of scenes: on record with its first write (record).
	c := &claim{signature: g.Signature}
	a.current = c
	err = a.writeFiles(ctx, sc, chosen, plans, &mr)
	a.current = nil
	mr.Recorded = c.recorded
	if err != nil {
		mr.Errs = append(mr.Errs, err.Error())
		if c.recorded {
			mr.Notes = append(mr.Notes, partWayNote(g.Signature, a.runID))
		}
		return mr
	}
	mr.Done = true
	return mr
}

// writeFiles is a multifile group's writes: the primary, then each other
// file's move and sidecars. It stops at the first that fails or is interrupted.
func (a *applier) writeFiles(ctx context.Context, sc *stash.Scene, chosen string, plans []filePlan, mr *MultifileReport) error {
	if primary := sc.PrimaryFile(); primary != nil && primary.ID != chosen {
		if err := a.setPrimary(ctx, sc.ID, primary.ID, chosen); err != nil {
			return err
		}
		mr.PrimarySet = true
	}
	for _, p := range plans {
		if a.opts.Commit {
			if err := a.l.RecordApplied(context.WithoutCancel(ctx), mr.Signature,
				ledger.AppliedFile{SceneID: sc.ID, FileID: p.file.ID, Path: p.report.To, Duration: p.file.Duration}); err != nil {
				return err
			}
		}
		moved, err := a.quarantineFile(ctx, p)
		mr.Moved = append(mr.Moved, moved)
		mr.Bytes += moved.Bytes
		if err != nil {
			return err
		}
	}
	return nil
}

// notSameBytes returns what says a and b are not the same bytes, or "" when
// they are — evidence's rule for calling a scene's files duplicates, asked of
// the live files instead of the ledger's. md5 is the proof when both carry one
// (Stash only computes it with calculateMD5 on); oshash and size together are
// the fallback, and what Stash's own scan-time attach goes by. Every
// fingerprint the two share must agree, and they must share at least one: an
// oshash hashes 128 KiB of a file and its length, so files agreeing on it and
// disagreeing on md5 are different files, and a file with no fingerprint at
// all is one nobody has looked at.
func notSameBytes(a, b *stash.File) string {
	var diffs []string
	compared := false
	for _, kind := range []string{"md5", "oshash"} {
		av, _ := a.Fingerprint(kind)
		bv, _ := b.Fingerprint(kind)
		if av == "" || bv == "" {
			continue
		}
		compared = true
		if av != bv {
			diffs = append(diffs, fmt.Sprintf("%s %s vs %s", kind, av, bv))
		}
	}
	if a.Size != b.Size {
		diffs = append(diffs, fmt.Sprintf("size %d vs %d bytes", a.Size, b.Size))
	}
	if !compared {
		diffs = append(diffs, "no fingerprint in common to compare")
	}
	return strings.Join(diffs, ", ")
}

// setPrimary is the multifile shape's analogue of union: no metadata to
// carry, just which file answers when Stash is asked for "the" video. From
// is the file that was primary before, so `custodian undo` can read it back
// from the mutation log's from_value and restore it.
func (a *applier) setPrimary(ctx context.Context, sceneID, from, to string) error {
	return a.do(ctx, ledger.Mutation{
		Kind: "primary", Target: "scene " + sceneID, From: from, To: to, Note: "SetPrimaryFile",
	}, func(ctx context.Context) error { return a.client.SetPrimaryFile(ctx, sceneID, to) })
}

// filePlan is the multifile shape's loserPlan: one file's move into
// quarantine, worked out before anything is written.
type filePlan struct {
	file     stash.File
	basename string
	report   MovedFile
	sidecars []sidecar.PlannedMove
}

// planFile plans one multifile file's quarantine: the same collision-avoiding
// basename and sidecar handling as a loser scene's (planLosers), but keyed by
// file id rather than scene id — several files share one scene here.
func (a *applier) planFile(ctx context.Context, f stash.File) (filePlan, error) {
	p := filePlan{file: f, basename: a.quarantineName(f.Basename, f.ID, f.ID)}
	p.report = MovedFile{FileID: f.ID, From: f.Path, Bytes: f.Size, To: pathmap.Join(a.opts.QuarantineDir, p.basename)}

	// Planned BEFORE the video moves: afterwards the source directory no
	// longer holds the context that tells competing videos apart.
	planned, err := a.opts.Sidecars.Plan(ctx, f.Path, p.report.To)
	if a.watch.Observe(err) {
		// As for a loser scene (planLosers): not a note to move past.
		return p, fmt.Errorf("nothing in this scene was touched — file %s left where it is: %w", f.ID, err)
	}
	if err != nil {
		p.report.Notes = append(p.report.Notes, fmt.Sprintf("could not inspect sidecars: %v", err))
	}
	p.sidecars = planned
	return p, nil
}

// quarantineFile is the multifile shape's per-file quarantine move, with no
// tag: the scene has nothing to distinguish it from any other.
func (a *applier) quarantineFile(ctx context.Context, p filePlan) (MovedFile, error) {
	mf := p.report
	p.sidecars = a.replanShared(ctx, p.file.Path, mf.To, p.sidecars)
	if err := a.do(ctx, ledger.Mutation{
		Kind: "move", Target: "file " + p.file.ID, From: p.file.Path, To: mf.To, Note: "moveFiles",
	}, func(ctx context.Context) error {
		return a.client.MoveFiles(ctx, []string{p.file.ID}, stash.MoveTarget{Folder: a.opts.QuarantineDir, Basename: p.basename})
	}); err != nil {
		return mf, err
	}
	mf.Moved = true

	mf.Sidecars = a.resolveSidecars(ctx, p.sidecars)
	return mf, nil
}

func sceneIDsOf(groups []ledger.Group) []string {
	var ids []string
	for _, g := range groups {
		ids = append(ids, g.SceneIDs...)
	}
	return ids
}

// unionFields names the fields a SceneUpdate would write, so the plan can
// quote them without re-deriving the union.
func unionFields(u stash.SceneUpdate) []string {
	var f []string
	for _, field := range []struct {
		name string
		set  bool
	}{
		{"title", u.Title != nil},
		{"code", u.Code != nil},
		{"date", u.Date != nil},
		{"details", u.Details != nil},
		{"director", u.Director != nil},
		{"studio_id", u.StudioID != nil},
		{"rating100", u.Rating100 != nil},
		{"organized", u.Organized != nil},
		{"urls", len(u.URLs) > 0},
		{"tag_ids", len(u.TagIDs) > 0},
		{"performer_ids", len(u.PerformerIDs) > 0},
		{"gallery_ids", len(u.GalleryIDs) > 0},
		{"stash_ids", len(u.StashIDs) > 0},
		{"production_date", u.ProductionDate != nil},
		{"groups", len(u.Groups) > 0},
		{"custom_fields", u.CustomFields != nil},
	} {
		if field.set {
			f = append(f, field.name)
		}
	}
	return f
}

// noteSharedBetweenLosers says where a subtitle two losers share ends up: the
// plan made before any move marks it shared, and replanShared hands it to the
// last of them to move, which a dry run does not reach.
func noteSharedBetweenLosers(plans []loserPlan, losers []stash.Scene) {
	names := map[string]bool{}
	for _, l := range losers {
		names[strings.ToLower(l.PrimaryFile().Basename)] = true
	}
	for i := range plans {
		for _, m := range plans[i].sidecars {
			if m.Shared != "" && names[strings.ToLower(m.Shared)] {
				plans[i].report.Notes = append(plans[i].report.Notes, fmt.Sprintf(
					"%s is shared with loser %s; it moves with whichever of them goes last, unless another video by that name stays in the folder", m.SrcStash, m.Shared))
			}
		}
	}
}

// cutKeeperReason refuses a stored keeper whose file a canonical judgement has
// since found shorter: a plan made before that would keep a cut.
func cutKeeperReason(ctx context.Context, l *ledger.Ledger, keeper string, sceneIDs []string) (string, error) {
	cuts, err := l.CutScenes(ctx, []string{keeper})
	if err != nil {
		return "", err
	}
	files, err := l.PrimaryFiles(ctx, sceneIDs)
	if err != nil {
		return "", err
	}
	measured := false
	for _, id := range sceneIDs {
		measured = measured || files[id].Duration > 0
	}
	if f, ok := files[keeper]; ok && f.Duration <= 0 && measured {
		return fmt.Sprintf("keeper %s's file has no duration, so it was never measured against a runtime — let Stash probe it and sync; run `custodian plan` again", keeper), nil
	}
	if d, ok := cuts[keeper]; ok {
		return fmt.Sprintf("keeper %s was found shorter than its canonical runtime (%s); run `custodian plan` again", keeper, d), nil
	}
	return "", nil
}

// liveShortReason holds the keeper's file as Stash has it now — the ledger's
// duration can be older than a probe — to keeper.Whole: within the trimmed
// line of every runtime on file it is kept; with none on file, or its runtime
// check lifted by `groups complete`, it must not be short of another copy as
// Stash has it (others, keyed by what to call it) or of the longest copy prune
// merged into a member. A copy with no duration cannot be compared.
func liveShortReason(ctx context.Context, l *ledger.Ledger, keeper *stash.Scene, sceneIDs []string, others map[string]float64, undoSig string) (string, error) {
	var d float64
	var oshash string
	if pf := keeper.PrimaryFile(); pf != nil {
		d = pf.Duration
		oshash, _ = pf.Fingerprint("oshash")
	}
	if d <= 0 {
		return fmt.Sprintf("keeper %s's file has no duration in Stash, so it cannot be measured — let Stash probe it%s", keeper.ID, wayOut(undoSig)), nil
	}
	canons, err := l.Canonicals(ctx, sceneIDs)
	if err != nil {
		return "", err
	}
	var runtimes []float64
	var shortOf *ledger.Canonical
	for _, id := range slices.Sorted(maps.Keys(canons)) {
		for _, c := range canons[id] {
			if c.Duration <= 0 {
				continue
			}
			runtimes = append(runtimes, c.Duration)
			if shortOf == nil && keeperpkg.Short(d, c.Duration) {
				c := c
				shortOf = &c
			}
		}
	}
	if len(runtimes) > 0 && shortOf == nil {
		return "", nil
	}
	complete, err := l.CompleteFor(ctx, oshash, keeper.ID)
	if err != nil {
		return "", err
	}
	if shortOf != nil && !complete {
		return fmt.Sprintf("keeper %s's file runs %.0fs in Stash, short of the %.0fs runtime on file (%s)%s (or `custodian groups complete %s` if the file is whole)",
			keeper.ID, d, shortOf.Duration, shortOf.Source, wayOut(undoSig), keeper.ID), nil
	}
	merged, err := l.MergedLengths(ctx, sceneIDs)
	if err != nil {
		return "", err
	}
	all := maps.Clone(others)
	for id, m := range merged {
		all["a copy already merged into scene "+id] = m
	}
	// A longer file the keeper holds besides its primary (a hand merge's)
	// is a copy too, and prune would delete it as a leftover.
	for i, f := range keeper.Files {
		if i > 0 && f.Duration > 0 && keeperpkg.Short(d, f.Duration) {
			return fmt.Sprintf("keeper %s's file runs %.0fs in Stash, short of the %.0fs file %s the same scene holds — make that file the scene's primary in Stash, or move it to a scene of its own%s",
				keeper.ID, d, f.Duration, f.ID, wayOut(undoSig)), nil
		}
	}
	names := slices.Sorted(maps.Keys(all))
	for _, n := range names {
		if all[n] <= 0 {
			return fmt.Sprintf("%s has no duration in Stash, and with no runtime on file keeper %s can only be held to the other copies — let Stash probe it%s", n, keeper.ID, wayOut(undoSig)), nil
		}
	}
	for _, n := range names {
		if keeperpkg.Short(d, all[n]) {
			return fmt.Sprintf("keeper %s's file runs %.0fs in Stash, short of %s's %.0fs%s", keeper.ID, d, n, all[n], wayOut(undoSig)), nil
		}
	}
	return "", nil
}

// wayOut is the next step after a refusal: before apply, sync and plan again;
// after it, undo — plan leaves an applied group alone.
func wayOut(undoSig string) string {
	if undoSig != "" {
		return " — its losers are not deleted; `custodian undo " + undoSig + "` returns them"
	}
	return " — run `custodian sync`, then `custodian plan`"
}
