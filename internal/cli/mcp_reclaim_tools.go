package cli

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/Anastylosis/Custodian/internal/confirm"
	"github.com/Anastylosis/Custodian/internal/evidence"
	"github.com/Anastylosis/Custodian/internal/ledger"
	"github.com/Anastylosis/Custodian/internal/reclaim"
	"github.com/Anastylosis/Custodian/internal/refresh"
	"github.com/Anastylosis/shared/jobs"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func (m *mcpServer) addReclaimTools(s *mcp.Server) {
	addMCPTool(s, m, mcpTool{name: toolApplyPreview, title: "Preview an apply", network: true,
		description: "What applying the stored plan would do, group by group, checked against the media server now: which file stays, which files move to quarantine and where, every field of the keeper that would change, tags, and why a group would be left alone. Changes nothing." + untrustedNote + partNote + jobNote},
		m.applyPreview)
	addMCPTool(s, m, mcpTool{name: toolUndoPreview, title: "Preview an undo", network: true,
		description: "What undoing would do for one quarantined group, or for all groups of one apply run: files moved back and where to, fields restored, tags taken off, and what cannot be put back. Changes nothing." + untrustedNote + partNote + jobNote},
		m.undoPreview)
	addMCPTool(s, m, mcpTool{name: toolApply, title: "Quarantine duplicates", network: true, writes: true, destructive: true, repeatable: true,
		description: "Does what apply_preview showed: takes a verified backup of the server's database, then for each group carries the extra copies' metadata over to the kept one, tags them and moves their files to the quarantine folder. Deletes nothing; undo_preview and undo_groups bring it back." + askFirst + onlyNote + jobNote},
		m.apply)
	addMCPTool(s, m, mcpTool{name: toolUndo, title: "Undo an apply", network: true, writes: true, destructive: true, repeatable: true,
		description: "Does what undo_preview showed: moves the files back out of quarantine, takes the tag off and restores the fields. Fields someone has edited since are left as they are." + askFirst + onlyNote + jobNote},
		m.undo)
}

type mcpMove struct {
	Scene     string     `json:"scene,omitempty" show:"yes"`
	File      string     `json:"file,omitempty" show:"yes"`
	From      string     `json:"from" show:"no"`
	To        string     `json:"to" show:"no"`
	Size      string     `json:"size,omitempty" show:"yes"`
	Subtitles []mcpAlong `json:"subtitles,omitempty" jsonschema:"files beside it that go along"`
	Note      string     `json:"note,omitempty" show:"no"`
}

type mcpAlong struct {
	From string `json:"from" show:"no"`
	To   string `json:"to" show:"no"`
	Note string `json:"note,omitempty" show:"no"`
}

type mcpEdit struct {
	Field   string   `json:"field" show:"yes"`
	From    string   `json:"from,omitempty" show:"no"`
	To      string   `json:"to,omitempty" show:"no"`
	Added   []string `json:"added,omitempty" show:"no"`
	Removed []string `json:"removed,omitempty" show:"no"`
}

type mcpApplyEntry struct {
	ID      string    `json:"id" show:"yes" jsonschema:"the group's id"`
	Kind    string    `json:"kind" show:"yes" jsonschema:"duplicates (scenes), extra_files (copies in one scene) or wrong_metadata (scenes are only tagged)"`
	Acts    bool      `json:"would_change" show:"yes"`
	Why     string    `json:"why_not,omitempty" show:"no"`
	Verdict string    `json:"verdict" show:"yes"`
	Reason  string    `json:"reason,omitempty" show:"no" jsonschema:"why they are taken for the same"`
	Files   []mcpFile `json:"files" jsonschema:"every copy; keeper marks the one that stays"`
	Moves   []mcpMove `json:"moves,omitempty" jsonschema:"to quarantine"`
	Keeper  []mcpEdit `json:"keeper_changes,omitempty" jsonschema:"fields of the kept scene that change"`
	Lost    []string  `json:"conflicts,omitempty" show:"no" jsonschema:"what cannot be carried over because the kept scene has another value"`
	Tag     string    `json:"tag,omitempty" show:"no" jsonschema:"put on the other scenes"`
	Notes   []string  `json:"notes,omitempty" show:"no"`
}

type mcpApplyPreviewArgs struct {
	Groups []string `json:"groups,omitempty" jsonschema:"only these groups, by id; without it the planned ones in order"`
	Limit  int      `json:"limit,omitempty" jsonschema:"how many groups to look at, 50 by default and 500 at most"`
	mcpPage
}

// applyPlan is what a preview keeps for apply_groups, by the ids it showed.
type applyPlan map[string]struct {
	signature string
	approval  reclaim.Approval
}

func (m *mcpServer) applyPreview(ctx context.Context, in mcpApplyPreviewArgs) (mcpJobOf[mcpPreviewOf[mcpApplyEntry]], error) {
	none := mcpJobOf[mcpPreviewOf[mcpApplyEntry]]{}
	limit, err := checkLimit(in.Limit)
	if err != nil {
		return none, err
	}
	if len(in.Groups) > mcpMostPreviewed {
		return none, mcpInvalid("groups: %d at most", mcpMostPreviewed)
	}
	if in.Groups != nil && (len(in.Groups) == 0 || in.Limit != 0) {
		return none, mcpInvalid("groups needs at least one id, and no limit beside it")
	}
	return runPreview(ctx, m, toolApplyPreview, in.mcpPage, in.Groups != nil || in.Limit != 0, func(ctx context.Context, j *jobs.Job) (*previewed[mcpApplyEntry], error) {
		client, err := m.server()
		if err != nil {
			return nil, err
		}
		if err := m.reach(ctx, client); err != nil {
			return nil, err
		}
		l, err := m.scratch(ctx)
		if err != nil {
			return nil, err
		}
		defer func() { _ = l.Close() }()

		opts := applyOptions(m.cfg)
		var asked []ledger.Group
		if in.Groups != nil {
			opts.Only = map[string]bool{}
			for _, id := range in.Groups {
				g, err := m.findGroup(ctx, l, id)
				if err != nil {
					return nil, err
				}
				if !opts.Only[g.Signature] {
					opts.Only[g.Signature] = true
					asked = append(asked, g)
				}
			}
			j.Phase("", len(asked))
		} else {
			opts.Limit = limit
			ready, _, err := applicable(ctx, l)
			if err != nil {
				return nil, err
			}
			j.Phase("", min(limit, len(ready)))
		}
		opts.Each = func() { j.Step("") }
		if err := evidence.MarkScenes(ctx, l, 0); err != nil {
			return nil, err
		}
		mover, cleanup, err := buildMover(ctx, m.cfg, client)
		if err != nil {
			return nil, fmt.Errorf("reaching the library's files: %w", err)
		}
		defer cleanup()
		opts.Sidecars = mover
		rep, err := reclaim.Apply(ctx, client, l, opts)
		if err != nil {
			return nil, err
		}
		return m.applyShown(ctx, l, rep, asked)
	})
}

func (m *mcpServer) applyShown(ctx context.Context, l *ledger.Ledger, rep reclaim.Report, asked []ledger.Group) (*previewed[mcpApplyEntry], error) {
	ids, err := m.ids(ctx, l)
	if err != nil {
		return nil, err
	}
	live, err := l.Groups(ctx, ledger.GroupFilter{})
	if err != nil {
		return nil, err
	}
	bySig := map[string]ledger.Group{}
	for _, g := range live {
		bySig[g.Signature] = g
	}
	files, multi, err := groupFiles(ctx, l, live)
	if err != nil {
		return nil, err
	}
	out, plan := &previewed[mcpApplyEntry]{}, applyPlan{}
	out.Entries = []mcpApplyEntry{}
	var bytes int64
	seen := map[string]bool{}
	var idle []mcpApplyEntry
	row := func(sig, kind string) mcpApplyEntry {
		seen[sig] = true
		g := bySig[sig]
		shown := m.group(ids, g, files, multi, 0, 1000, true)
		return mcpApplyEntry{ID: shown.ID, Kind: kind, Verdict: g.Verdict, Reason: m.text(g.Reason, 2*mcpText), Files: shown.Files}
	}
	put := func(e mcpApplyEntry, sig string, a reclaim.Approval, ok bool, why ...string) {
		if e.Acts = ok; ok {
			out.ids = append(out.ids, e.ID)
			plan[e.ID] = struct {
				signature string
				approval  reclaim.Approval
			}{sig, a}
			out.Entries = append(out.Entries, e)
			return
		}
		e.Why = m.text(strings.Join(slices.DeleteFunc(why, func(s string) bool { return s == "" }), "; "), mcpLongText)
		e.Moves, e.Keeper, e.Tag = nil, nil, ""
		idle = append(idle, e)
	}

	for _, g := range rep.Groups {
		e := row(g.Signature, "duplicates")
		e.Tag, e.Notes = rep.Tag, m.notes(g.Notes)
		if g.Union != nil {
			e.Keeper, e.Lost = m.edits(g.Union.Edits), m.notes(g.Union.Conflicts)
		}
		for _, f := range g.Losers {
			e.Moves = append(e.Moves, m.move(f.SceneID, f.FileID, f.From, f.To, f.Bytes, f.Sidecars, f.Notes))
		}
		a, ok := g.Approval()
		if ok {
			bytes += g.Bytes
		}
		put(e, g.Signature, a, ok, append([]string{g.Reason}, g.Errs...)...)
	}
	for _, g := range rep.Multifiles {
		e := row(g.Signature, "extra_files")
		e.Notes = m.notes(g.Notes)
		if g.PrimarySet {
			e.Notes = append(e.Notes, "the kept file becomes the scene's primary file")
		}
		for _, f := range g.Moved {
			e.Moves = append(e.Moves, m.move(g.SceneID, f.FileID, f.From, f.To, f.Bytes, f.Sidecars, f.Notes))
		}
		a, ok := g.Approval()
		if ok {
			bytes += g.Bytes
		}
		put(e, g.Signature, a, ok, append([]string{g.Reason}, g.Errs...)...)
	}
	for _, g := range rep.Mistags {
		e := row(g.Signature, "wrong_metadata")
		e.Tag = rep.MistagTag
		e.Notes = []string{"its scenes are only tagged for review; no file moves, and undo does not take this tag off"}
		a, ok := g.Approval()
		put(e, g.Signature, a, ok, g.Err)
	}
	for _, g := range asked {
		if !seen[g.Signature] {
			put(row(g.Signature, "duplicates"), g.Signature, reclaim.Approval{}, false,
				"its verdict is "+g.Verdict+"; only certain, partial and mistag groups are applied")
		}
	}
	out.Entries = append(out.Entries, idle...)
	out.plan, out.Size = plan, confirm.HumanBytes(bytes)

	if len(out.ids) > 0 {
		where := "into " + rep.Backup.Dir
		if rep.Backup.OnServer {
			where = "on the server's own disk"
		}
		out.Also = append(out.Also,
			"a verified backup of the server's database is taken first, "+where+"; without one nothing is changed",
			"files move to "+rep.QuarantineDir+"; nothing is deleted")
		if slices.ContainsFunc(out.Entries, func(e mcpApplyEntry) bool {
			return slices.ContainsFunc(e.Moves, func(m mcpMove) bool { return len(m.Subtitles) > 0 })
		}) {
			also := "subtitles wait in quarantine with their video; when the user prunes it, the ones the kept copy lacks move beside that copy, so none has to be copied by hand"
			if m.cfg.UsesCove() {
				also = "subtitles go to quarantine with their video. A prune deletes the ones the kept copy has too; one that it lacks stays in quarantine, as Cove cannot rename it: to use it, the user copies it beside the kept video, under that video's name"
			}
			out.Also = append(out.Also, also)
		}
		out.Apply = m.how(toolApply, "custodian apply --commit", "does it")
		if !m.offers(toolApply) {
			out.Apply += " It covers every planned group, not only the ones shown here, and asks once more."
		}
	}
	if rep.BeyondLimit > 0 {
		out.Notes = append(out.Notes, moreNote(rep.BeyondLimit, "group(s)"))
	}
	if _, unplanned, err := applicable(ctx, l); err != nil {
		return nil, err
	} else if len(unplanned) > 0 && asked == nil {
		out.Notes = append(out.Notes, fmt.Sprintf("%d group(s) have no keeper yet, so they would be left alone until they are planned", len(unplanned)))
	}
	return out, nil
}

func (m *mcpServer) move(scene, file, from, to string, bytes int64, along []reclaim.SidecarMove, notes []string) mcpMove {
	out := mcpMove{Scene: scene, File: file, From: from, To: to, Note: m.text(strings.Join(notes, "; "), mcpLongText)}
	if bytes > 0 {
		out.Size = confirm.HumanBytes(bytes)
	}
	for _, s := range along {
		out.Subtitles = append(out.Subtitles, mcpAlong{From: s.From, To: s.To, Note: m.text(s.Note, mcpLongText)})
	}
	return out
}

func (m *mcpServer) edits(edits []reclaim.FieldEdit) []mcpEdit {
	var out []mcpEdit
	for _, e := range edits {
		row := mcpEdit{Field: e.Field, From: m.text(e.From, mcpLongText), To: m.text(e.To, mcpLongText)}
		for _, s := range e.Added {
			row.Added = append(row.Added, m.text(s, mcpLongText))
		}
		for _, s := range e.Removed {
			row.Removed = append(row.Removed, m.text(s, mcpLongText))
		}
		out = append(out, row)
	}
	return out
}

func (m *mcpServer) apply(ctx context.Context, in mcpApplyArgs) (mcpJobOf[mcpChanges], error) {
	return actOnPreview(ctx, m, toolApply, toolApplyPreview, in, func(ctx context.Context, j *jobs.Job, kept any, chosen []string) (*mcpChanges, error) {
		plan := kept.(applyPlan)
		client, err := m.server()
		if err != nil {
			return nil, err
		}
		if err := m.reach(ctx, client); err != nil {
			return nil, err
		}
		mover, cleanup, err := buildMover(ctx, m.cfg, client)
		if err != nil {
			return nil, fmt.Errorf("reaching the library's files: %w", err)
		}
		defer cleanup()
		l, done, err := m.forWriting(false)
		if err != nil {
			return nil, err
		}
		defer done()
		if err := j.Begin(); err != nil {
			return nil, err
		}

		opts := applyOptions(m.cfg)
		opts.Commit, opts.Sidecars, opts.Each = true, mover, func() { j.Step("") }
		opts.Approved = map[string]reclaim.Approval{}
		shown := map[string]string{} // signature → the id the preview gave it
		for _, id := range chosen {
			opts.Approved[plan[id].signature] = plan[id].approval
			shown[plan[id].signature] = id
		}
		if err := evidence.MarkScenes(context.WithoutCancel(ctx), l, 0); err != nil {
			return nil, err
		}
		rep, err := reclaim.Apply(ctx, client, l, opts)
		out := &mcpChanges{Run: rep.RunID}
		if rep.Backup.Taken {
			out.Backup = pick(rep.Backup.File, rep.Backup.ServerFile)
		}
		if rep.Backup.Err != "" {
			out.Notes = append(out.Notes, "no backup, so nothing was changed: "+m.text(rep.Backup.Err, 1000))
		}
		if rep.ChangesErr != "" {
			out.Notes = append(out.Notes, "the list of changes beside the backup could not be written; the log has them: "+m.text(rep.ChangesErr, 1000))
		}
		undoable := false
		one := func(sig string, skipped, recorded, finished bool, reason string, errs, notes []string) {
			undoable = undoable || recorded
			outcome := didIt
			switch {
			case skipped && reason == reclaim.ChangedReason:
				outcome = didChange
			case skipped:
				outcome = didSkip
			case recorded && (len(errs) > 0 || !finished):
				outcome = didPart
			case len(errs) > 0:
				outcome = didNot
			}
			out.add(shown[sig], outcome, m.text(reason, mcpLongText), m.notes(append(slices.Clone(errs), notes...))...)
		}
		for _, g := range rep.Groups {
			notes := slices.Clone(g.Notes)
			for _, f := range g.Losers {
				notes = append(append(notes, f.Notes...), leftBehind(f.Sidecars)...)
			}
			one(g.Signature, g.Skipped, g.Recorded, g.Done, g.Reason, g.Errs, notes)
		}
		for _, g := range rep.Multifiles {
			notes := slices.Clone(g.Notes)
			for _, f := range g.Moved {
				notes = append(append(notes, f.Notes...), leftBehind(f.Sidecars)...)
			}
			one(g.Signature, g.Skipped, g.Recorded, g.Done, g.Reason, g.Errs, notes)
		}
		for _, g := range rep.Mistags {
			switch {
			case g.Err == reclaim.ChangedReason:
				out.add(shown[g.Signature], didChange, g.Err)
			case g.Err != "":
				out.add(shown[g.Signature], didNot, m.text(g.Err, mcpLongText))
			default:
				out.add(shown[g.Signature], didIt, "its scenes are tagged")
			}
		}
		if undoable {
			out.Undo = m.how(toolUndoPreview, fmt.Sprintf("custodian undo --run %d", rep.RunID), fmt.Sprintf("shows how to take run %d back", rep.RunID))
			out.Notes = append(out.Notes, "the moved files are in quarantine and take up space until the user runs `"+m.command("custodian prune")+"`, which deletes the ones older than 30 days for good")
		}
		return out, err
	})
}

func leftBehind(moves []reclaim.SidecarMove) (out []string) {
	for _, s := range moves {
		if s.Failed || !s.Done {
			out = append(out, fmt.Sprintf("the subtitle %s did not move: %s", s.From, pick(s.Note, "it was not tried")))
		}
	}
	return out
}

type mcpUndoArgs struct {
	ID  string `json:"id,omitempty" jsonschema:"one quarantined group, from list_duplicates"`
	Run int64  `json:"run,omitempty" jsonschema:"every group of one apply run"`
	mcpPage
}

type mcpUndoEntry struct {
	ID     string    `json:"id" show:"yes" jsonschema:"the group's id"`
	Acts   bool      `json:"would_change" show:"yes"`
	Why    string    `json:"why_not,omitempty" show:"no"`
	Keeper string    `json:"keeper,omitempty" show:"yes" jsonschema:"the scene that was kept"`
	Moves  []mcpMove `json:"moves,omitempty" jsonschema:"back out of quarantine"`
	Fields []mcpEdit `json:"keeper_changes,omitempty" jsonschema:"fields of the kept scene that are restored"`
	Untag  []string  `json:"untagged_scenes,omitempty" show:"yes" jsonschema:"scenes the quarantine tag comes off"`
	Back   string    `json:"verdict_after,omitempty" show:"yes"`
	Notes  []string  `json:"notes,omitempty" show:"no"`
}

type undoPlan struct {
	signature string // or run
	run       int64
	groups    map[string]string // id → signature
	plans     map[string]string // signature → plan
}

func (m *mcpServer) undoPreview(ctx context.Context, in mcpUndoArgs) (mcpJobOf[mcpPreviewOf[mcpUndoEntry]], error) {
	if in.PreviewID == "" && (in.ID == "") == (in.Run == 0) {
		return mcpJobOf[mcpPreviewOf[mcpUndoEntry]]{}, m.whichUndo(ctx)
	}
	return runPreview(ctx, m, toolUndoPreview, in.mcpPage, in.ID != "" || in.Run != 0, func(ctx context.Context, j *jobs.Job) (*previewed[mcpUndoEntry], error) {
		client, err := m.server()
		if err != nil {
			return nil, err
		}
		if err := m.reach(ctx, client); err != nil {
			return nil, err
		}
		l, err := m.scratch(ctx)
		if err != nil {
			return nil, err
		}
		defer func() { _ = l.Close() }()
		plan := undoPlan{run: in.Run, groups: map[string]string{}, plans: map[string]string{}}
		if in.ID != "" {
			g, err := m.findGroup(ctx, l, in.ID)
			if err != nil {
				return nil, err
			}
			plan.signature = g.Signature
			if g.Verdict == ledger.VerdictReclaimed {
				return nil, &mcpError{Code: "refused", Message: "prune has deleted this group's other copies; only the database backup from before it, and copies of the files kept elsewhere, can bring them back"}
			}
		} else if groups, err := l.GroupsByAppliedRun(ctx, in.Run); err != nil {
			return nil, err
		} else if len(groups) == 0 {
			if run, err := l.RunByID(ctx, in.Run); err == nil && run != nil && (run.Kind == reclaim.FixRun || run.Kind == refresh.RunKind) {
				return nil, &mcpError{Code: "refused", Message: "that run corrected details; the user takes it back with `" + m.command(fmt.Sprintf("custodian undo --run %d", in.Run)) + "`, a dry run until --commit"}
			}
			return nil, m.whichUndo(ctx)
		} else {
			j.Phase("", len(groups))
		}
		mover, cleanup, err := buildMover(ctx, m.cfg, client)
		if err != nil {
			return nil, fmt.Errorf("reaching the library's files: %w", err)
		}
		defer cleanup()
		rep, err := reclaim.Undo(ctx, client, l, reclaim.UndoOptions{
			Signature: plan.signature, RunID: plan.run, QuarantineDir: m.cfg.Quarantine.Dir, Sidecars: mover, Each: func() { j.Step("") },
		})
		if err != nil {
			return nil, err
		}
		ids, err := m.ids(ctx, l)
		if err != nil {
			return nil, err
		}
		out := &previewed[mcpUndoEntry]{}
		out.Entries = []mcpUndoEntry{}
		var idle []mcpUndoEntry
		put := func(e mcpUndoEntry, sig, digest string, ok bool, why ...string) {
			e.ID = ids(sig)
			why = slices.DeleteFunc(why, func(s string) bool { return s == "" })
			if e.Acts = ok && digest != ""; e.Acts {
				out.ids = append(out.ids, e.ID)
				plan.groups[e.ID], plan.plans[sig] = sig, digest
				if len(why) > 0 {
					e.Notes = append(e.Notes, m.notes(why)...)
				}
				out.Entries = append(out.Entries, e)
				return
			}
			e.Why = m.text(pick(strings.Join(why, "; "), "there is nothing to put back"), mcpLongText)
			idle = append(idle, e)
		}
		for _, g := range rep.Groups {
			e := mcpUndoEntry{Keeper: g.Keeper, Fields: m.edits(g.KeeperEdits), Back: g.RestoredVerdict, Notes: m.notes(append(slices.Clone(g.Notes), g.KeeperNotes...))}
			problems := slices.Clone(g.Errs)
			for _, f := range g.Losers {
				if f.Untagged {
					e.Untag = append(e.Untag, f.SceneID)
				}
				problems = append(problems, f.Errs...)
				if f.MovedBack && f.To != "" {
					e.Moves = append(e.Moves, m.move(f.SceneID, f.FileID, f.From, f.To, 0, f.Sidecars, f.Notes))
				} else {
					e.Notes = append(e.Notes, m.notes(f.Notes)...)
				}
			}
			put(e, g.Signature, g.Plan, !g.Skipped, append([]string{g.Reason}, problems...)...)
		}
		for _, g := range rep.Multifiles {
			e := mcpUndoEntry{Keeper: g.SceneID, Back: g.RestoredVerdict, Notes: m.notes(g.Notes)}
			if g.PrimaryRestored {
				e.Notes = append(e.Notes, "file "+g.Primary+" becomes the scene's primary file again")
			}
			problems := slices.Clone(g.Errs)
			for _, f := range g.Moved {
				problems = append(problems, f.Errs...)
				if f.MovedBack && f.To != "" {
					e.Moves = append(e.Moves, m.move(g.SceneID, f.FileID, f.From, f.To, 0, f.Sidecars, f.Notes))
				} else {
					e.Notes = append(e.Notes, m.notes(f.Notes)...)
				}
			}
			put(e, g.Signature, g.Plan, !g.Skipped, append([]string{g.Reason}, problems...)...)
		}
		out.Entries = append(out.Entries, idle...)
		out.plan = plan
		if len(out.ids) > 0 {
			command := "custodian undo --commit " + quoteArg(plan.signature)
			if plan.run != 0 {
				command = fmt.Sprintf("custodian undo --commit --run %d", plan.run)
			}
			out.Apply = m.how(toolUndo, command, "does it")
		}
		return out, nil
	})
}

// whichUndo is the error for an undo that names nothing: it says what there is.
func (m *mcpServer) whichUndo(ctx context.Context) error {
	l, err := m.open()
	if err != nil {
		return err
	}
	defer func() { _ = l.Close() }()
	groups, err := l.Groups(ctx, ledger.GroupFilter{Verdict: ledger.VerdictQuarantined})
	if err != nil {
		return err
	}
	if len(groups) == 0 {
		return &mcpError{Code: "nothing_to_undo", Message: "no group is in quarantine"}
	}
	count, at := map[int64]int{}, map[int64]string{}
	var runs []int64
	for _, g := range groups {
		if count[g.AppliedRun]++; count[g.AppliedRun] == 1 {
			runs = append(runs, g.AppliedRun)
			at[g.AppliedRun] = g.AppliedAt
		}
	}
	slices.Sort(runs)
	slices.Reverse(runs)
	var list []string
	for _, r := range firstN(runs, 10) {
		list = append(list, fmt.Sprintf("run %d of %s (%d groups)", r, at[r], count[r]))
	}
	text := "name either one quarantined group in id, or an apply run in run: " + strings.Join(list, ", ")
	if len(runs) > 10 {
		text += fmt.Sprintf(" and %d older ones", len(runs)-10)
	}
	return mcpInvalid("%s", text)
}

func (m *mcpServer) undo(ctx context.Context, in mcpApplyArgs) (mcpJobOf[mcpChanges], error) {
	return actOnPreview(ctx, m, toolUndo, toolUndoPreview, in, func(ctx context.Context, j *jobs.Job, kept any, chosen []string) (*mcpChanges, error) {
		plan := kept.(undoPlan)
		client, err := m.server()
		if err != nil {
			return nil, err
		}
		if err := m.reach(ctx, client); err != nil {
			return nil, err
		}
		mover, cleanup, err := buildMover(ctx, m.cfg, client)
		if err != nil {
			return nil, fmt.Errorf("reaching the library's files: %w", err)
		}
		defer cleanup()
		l, done, err := m.forWriting(false)
		if err != nil {
			return nil, err
		}
		defer done()
		if err := j.Begin(); err != nil {
			return nil, err
		}
		out := &mcpChanges{}
		if plan.signature != "" {
			if _, found, err := l.GroupBySignature(ctx, plan.signature); err != nil {
				return nil, err
			} else if !found {
				return out, nil // settle says that it is gone
			}
		}
		approved, shown := map[string]string{}, map[string]string{}
		for _, id := range chosen {
			sig := plan.groups[id]
			approved[sig], shown[sig] = plan.plans[sig], id
		}
		rep, err := reclaim.Undo(ctx, client, l, reclaim.UndoOptions{
			Signature: plan.signature, RunID: plan.run, QuarantineDir: m.cfg.Quarantine.Dir, Sidecars: mover,
			Commit: true, Approved: approved, Each: func() { j.Step("") },
		})
		out.Run = rep.RunID
		one := func(sig string, skipped, finished, some bool, reason string, errs, notes []string) {
			outcome := didIt
			switch {
			case skipped && reason == reclaim.ChangedReason:
				outcome = didChange
			case skipped:
				outcome = didSkip
			case (len(errs) > 0 || !finished) && some:
				outcome = didPart
			case len(errs) > 0 || !finished:
				outcome = didNot
			}
			out.add(shown[sig], outcome, m.text(reason, mcpLongText), m.notes(append(slices.Clone(errs), notes...))...)
		}
		for _, g := range rep.Groups {
			errs, notes, some := slices.Clone(g.Errs), append(slices.Clone(g.Notes), g.KeeperNotes...), len(g.KeeperFields) > 0
			for _, f := range g.Losers {
				errs, some = append(errs, f.Errs...), some || f.Untagged || f.MovedBack
				notes = append(append(notes, f.Notes...), leftBehind(f.Sidecars)...)
			}
			one(g.Signature, g.Skipped, g.Done, some, g.Reason, errs, notes)
		}
		for _, g := range rep.Multifiles {
			errs, notes, some := slices.Clone(g.Errs), slices.Clone(g.Notes), g.PrimaryRestored
			for _, f := range g.Moved {
				errs, some = append(errs, f.Errs...), some || f.MovedBack
				notes = append(append(notes, f.Notes...), leftBehind(f.Sidecars)...)
			}
			one(g.Signature, g.Skipped, g.Done, some, g.Reason, errs, notes)
		}
		if err != nil || slices.ContainsFunc(out.all, func(e mcpChange) bool { return e.Outcome == didPart }) {
			out.Notes = append(out.Notes, "what is not back yet can be undone again: make a new undo_preview")
		}
		return out, err
	})
}
