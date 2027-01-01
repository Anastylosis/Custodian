package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"path"
	"slices"
	"strings"

	"github.com/Anastylosis/Custodian/internal/confirm"
	"github.com/Anastylosis/Custodian/internal/ledger"
	"github.com/Anastylosis/Custodian/internal/organize"
	"github.com/Anastylosis/Custodian/internal/sidecar"
	"github.com/Anastylosis/Custodian/internal/subs"
	"github.com/Anastylosis/shared/jobs"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const noUndoNote = "there is no undo for this; the log keeps where everything was"

func (m *mcpServer) addOrganizeTools(s *mcp.Server) {
	folders := strings.Join(slices.Sorted(maps.Keys(m.cfg.MCP.CaptionDirs)), ", ")
	addMCPTool(s, m, mcpTool{name: toolFilePreview, title: "Preview filing", network: true,
		description: "Which videos would be moved or renamed to match the folder and name template in custodian's config, with the subtitles that go along, checked against the media server and the disk now; and which would stay, and why. Changes nothing." + untrustedNote + partNote + jobNote},
		m.filePreview)
	addMCPTool(s, m, mcpTool{name: toolCaptionsPreview, title: "Match loose subtitles", network: true,
		description: "Matches the subtitle files of a folder to the library's scenes, by name, creator, language and length, and says where each would be moved, or why it stays and which scenes it could belong to. Folders the user has set up: " + folders + ". Changes nothing." + untrustedNote + partNote + jobNote},
		m.captionsPreview)
	addMCPTool(s, m, mcpTool{name: toolFileApply, title: "File videos", network: true, writes: true, destructive: true, repeatable: true,
		description: "Moves and renames the files file_preview showed, through the media server, with their subtitles. Never overwrites a file. There is no undo, but the log keeps every old path." + askFirst + onlyNote + jobNote},
		m.fileApply)
	addMCPTool(s, m, mcpTool{name: toolCaptionsApply, title: "Place subtitles", network: true, writes: true, destructive: true, repeatable: true,
		description: "Moves the subtitles captions_preview showed next to their videos, under the video's name. Never overwrites a file. There is no undo, but the log keeps every old path." + askFirst + onlyNote + jobNote},
		m.captionsApply)
}

type mcpFileArgs struct {
	Limit int `json:"limit,omitempty" jsonschema:"how many files that need moving to look at, 50 by default and 500 at most"`
	mcpPage
}

type mcpFileEntry struct {
	ID        string     `json:"id" show:"yes" jsonschema:"the file's id, or pending_subtitles"`
	Kind      string     `json:"kind" show:"yes" jsonschema:"move, rename or subtitles"`
	Acts      bool       `json:"would_change" show:"yes"`
	Why       string     `json:"why_not,omitempty" show:"no"`
	Scene     string     `json:"scene,omitempty" show:"yes"`
	From      string     `json:"from,omitempty" show:"no"`
	To        string     `json:"to,omitempty" show:"no"`
	Subtitles []mcpAlong `json:"subtitles,omitempty" jsonschema:"files beside it that go along"`
	Notes     []string   `json:"notes,omitempty" show:"no"`
}

// pendingID is the entry for the subtitles earlier runs left behind.
const pendingID = "pending_subtitles"

type filePlan struct {
	files   map[string]string // file id → plan
	pending map[string]bool   // where the subtitles are
}

func (m *mcpServer) filePreview(ctx context.Context, in mcpFileArgs) (mcpJobOf[mcpPreviewOf[mcpFileEntry]], error) {
	limit, err := checkLimit(in.Limit)
	if err != nil {
		return mcpJobOf[mcpPreviewOf[mcpFileEntry]]{}, err
	}
	return runPreview(ctx, m, toolFilePreview, in.mcpPage, in.Limit != 0, func(ctx context.Context, j *jobs.Job) (*previewed[mcpFileEntry], error) {
		if m.cfg.Organize.BaseDir == "" || m.cfg.Organize.PathTemplate == "" {
			return nil, &mcpError{Code: "not_configured", Message: "no template is configured: set organize.base_dir and organize.path_template in custodian's config"}
		}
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
		scan, err := scanFiles(ctx, l, m.cfg, client, 0)
		if err != nil {
			return nil, err
		}
		plan := organize.BuildApplyPlan(scan.Entries)
		beyond := 0
		if n := len(plan.Moves); n > limit {
			beyond, plan.Moves = n-limit, plan.Moves[:limit]
		}
		if n, room := len(plan.Renames), limit-len(plan.Moves); n > room {
			beyond, plan.Renames = beyond+n-room, plan.Renames[:room]
		}
		pending, err := l.PendingSidecars(ctx)
		if err != nil {
			return nil, err
		}
		out, keep := &previewed[mcpFileEntry]{}, filePlan{map[string]string{}, map[string]bool{}}
		out.Entries = []mcpFileEntry{}
		var idle []mcpFileEntry
		var bytes int64
		if len(plan.Moves)+len(plan.Renames)+len(pending) > 0 {
			mover, cleanup, err := buildMover(ctx, m.cfg, client, sidecar.Lazy())
			if err != nil {
				return nil, fmt.Errorf("reaching the library's files: %w", err)
			}
			defer cleanup()
			if mover == nil {
				out.Notes = append(out.Notes, "sidecars are turned off in the config: subtitles beside a video stay behind when it moves")
			} else if err := mover.Connect(ctx); err != nil {
				return nil, fmt.Errorf("reaching the library's files: %w", err)
			}
			j.Phase("", len(plan.Moves)+len(plan.Renames))
			files, err := organize.Preview(ctx, client, l, plan, mover)
			if err != nil {
				return nil, err
			}
			for _, f := range files {
				e := mcpFileEntry{ID: f.FileID, Kind: f.Status, Scene: f.SceneID, From: f.CurrentPath, To: f.TargetPath}
				if e.Acts = f.Plan != ""; !e.Acts {
					e.Why = m.text(f.Blocked, mcpLongText)
					idle = append(idle, e)
					continue
				}
				for _, s := range f.Sidecars {
					row := mcpAlong{From: s.SrcStash, To: s.DstStash}
					if s.Shared != "" {
						row.Note = "it stays: it also belongs to " + s.Shared
					}
					e.Subtitles = append(e.Subtitles, row)
				}
				if f.AlreadyThere {
					e.Notes = append(e.Notes, "the file is there already; the ledger and what was left beside it follow")
				}
				if f.Note != "" {
					e.Notes = append(e.Notes, m.text(f.Note, mcpLongText))
				}
				out.ids = append(out.ids, e.ID)
				keep.files[f.FileID] = f.Plan
				bytes += f.Size
				out.Entries = append(out.Entries, e)
			}
			if len(pending) > 0 && mover != nil {
				rep, err := organize.RetryPending(ctx, l, mover, false, 0)
				if err != nil {
					return nil, err
				}
				e := mcpFileEntry{ID: pendingID, Kind: "subtitles", Notes: m.notes(rep.SidecarNotes)}
				if e.Acts = rep.Actionable() > 0; e.Acts {
					for _, p := range pending {
						keep.pending[p.Src] = true
						stem := strings.TrimSuffix(path.Base(p.Path), path.Ext(p.Path))
						e.Subtitles = append(e.Subtitles, mcpAlong{From: p.Src, To: path.Join(path.Dir(p.Path), stem+p.Suffix)})
					}
					e.Notes = append([]string{"left behind by an earlier move; brought to their videos where that is possible"}, e.Notes...)
					out.ids = append(out.ids, e.ID)
					out.Entries = append(out.Entries, e)
				} else {
					e.Why = "none of the subtitles left behind earlier can be brought now"
					idle = append(idle, e)
				}
			}
		}
		for _, e := range scan.Entries {
			if e.Status == "conflict" || e.Status == "not_possible" {
				idle = append(idle, mcpFileEntry{ID: e.FileID, Kind: "move", Scene: e.SceneID, From: e.CurrentPath, To: e.TargetPath, Why: m.text(e.Reason, mcpLongText)})
			}
		}
		out.Entries = append(out.Entries, idle...)
		out.plan, out.Size = keep, confirm.HumanBytes(bytes)
		out.Notes = append(out.Notes, fmt.Sprintf("of %d scenes, %d are filed already and %d lack the metadata for a name; %d losing copies of duplicates are left for apply",
			scan.ScenesProcessed+scan.SkippedDuplicate, scan.AlreadyCorrect, scan.SkipNoMetadata, scan.SkippedDuplicate))
		if scan.MultiFileWarning > 0 {
			out.Notes = append(out.Notes, fmt.Sprintf("%d scenes hold several files; only the primary one is filed", scan.MultiFileWarning))
		}
		if beyond > 0 {
			out.Notes = append(out.Notes, moreNote(beyond, "file(s) that need moving"))
		}
		if len(out.ids) > 0 {
			out.Also = append(out.Also, noUndoNote)
			out.Apply = m.how(toolFileApply, "custodian file --commit", "does it")
			if !m.offers(toolFileApply) {
				out.Apply += " It covers every file that needs moving, not only the ones shown here, and asks once more."
			}
		}
		return out, nil
	})
}

func (m *mcpServer) fileApply(ctx context.Context, in mcpApplyArgs) (mcpJobOf[mcpChanges], error) {
	return actOnPreview(ctx, m, toolFileApply, toolFilePreview, in, func(ctx context.Context, j *jobs.Job, kept any, chosen []string) (*mcpChanges, error) {
		keep := kept.(filePlan)
		client, err := m.server()
		if err != nil {
			return nil, err
		}
		if err := m.reach(ctx, client); err != nil {
			return nil, err
		}
		mover, cleanup, err := buildMover(ctx, m.cfg, client, sidecar.Lazy())
		if err != nil {
			return nil, fmt.Errorf("reaching the library's files: %w", err)
		}
		defer cleanup()
		if mover != nil {
			if err := mover.Connect(ctx); err != nil {
				return nil, fmt.Errorf("reaching the library's files: %w", err)
			}
		}
		l, done, err := m.forWriting(false)
		if err != nil {
			return nil, err
		}
		defer done()
		if err := j.Begin(); err != nil {
			return nil, err
		}

		approved, pending := map[string]string{}, false
		for _, id := range chosen {
			if id == pendingID {
				pending = true
			} else {
				approved[id] = keep.files[id]
			}
		}
		out := &mcpChanges{}
		if len(approved) > 0 {
			scan, err := scanFiles(ctx, l, m.cfg, client, 0)
			if err != nil {
				return out, err
			}
			plan := organize.BuildApplyPlan(scan.Entries)
			other := func(e organize.Entry) bool { return approved[e.FileID] == "" }
			plan.Moves, plan.Renames = slices.DeleteFunc(plan.Moves, other), slices.DeleteFunc(plan.Renames, other)
			rep, err := organize.Execute(ctx, client, l, plan, mover, organize.Options{Commit: true, Approved: approved, Disk: followsDisk(m.cfg, client), Each: func() { j.Step("") }})
			if rep != nil {
				out.Run = rep.RunID
				for _, f := range rep.Files {
					outcome, detail := didIt, "now at "+f.TargetPath
					switch f.Outcome {
					case "changed":
						outcome, detail = didChange, f.Detail
					case "failed":
						outcome, detail = didNot, f.Detail
					}
					out.add(f.FileID, outcome, m.text(detail, mcpLongText))
				}
				out.Notes = append(out.Notes, m.notes(rep.SidecarNotes)...)
				if rep.SidecarsMoved > 0 {
					out.Notes = append(out.Notes, fmt.Sprintf("%d subtitle(s) went along", rep.SidecarsMoved))
				}
			}
			if err != nil {
				return out, err
			}
			if rep.Stopped != "" {
				return out, errors.New(rep.Stopped)
			}
		}
		if pending {
			if out.Run == 0 {
				if out.Run, err = l.BeginRun(context.WithoutCancel(ctx), "file", ""); err != nil {
					return out, err
				}
				defer func() {
					_ = l.FinishRun(context.WithoutCancel(ctx), out.Run, ledger.RunSummary{Notes: "subtitles left behind"})
				}()
			}
			rep, err := organize.RetryNamed(ctx, l, mover, true, out.Run, keep.pending)
			settled := rep.SidecarsMoved + rep.SidecarsSkipped + rep.SidecarsVanished + rep.SidecarsDropped
			detail := fmt.Sprintf("%d brought, %d settled where they are, %d gone, %d still pending", rep.SidecarsMoved, rep.SidecarsSkipped, rep.SidecarsVanished+rep.SidecarsDropped, rep.SidecarsFailed)
			outcome := didIt
			switch {
			case (err != nil || rep.SidecarsFailed > 0) && settled > 0:
				outcome = didPart
			case err != nil || rep.SidecarsFailed > 0:
				outcome = didNot
			}
			out.add(pendingID, outcome, detail, m.notes(rep.SidecarNotes)...)
			if err != nil {
				return out, err
			}
		}
		return out, nil
	})
}

type mcpCaptionsArgs struct {
	Folder string `json:"folder,omitempty" jsonschema:"the name of a folder the user has set up; may be left out when there is one"`
	Likely bool   `json:"include_likely,omitempty" jsonschema:"also place likely matches, not only confirmed ones"`
	mcpPage
}

type mcpCandidate struct {
	Scene      string   `json:"scene" show:"yes"`
	Title      string   `json:"title,omitempty" show:"no"`
	Video      string   `json:"video" show:"no"`
	Studio     string   `json:"studio,omitempty" show:"no"`
	Performers []string `json:"performers,omitempty" show:"no"`
	Date       string   `json:"date,omitempty" show:"no"`
	Length     string   `json:"length,omitempty" show:"yes"`
	Score      float64  `json:"score" show:"yes"`
	Because    []string `json:"because,omitempty" show:"no"`
}

type mcpCaptionEntry struct {
	ID         string         `json:"id" show:"yes"`
	Acts       bool           `json:"would_change" show:"yes"`
	Why        string         `json:"why_not,omitempty" show:"no"`
	From       string         `json:"from" show:"no"`
	To         string         `json:"to,omitempty" show:"no"`
	Verdict    string         `json:"match" show:"yes" jsonschema:"CONFIRMED, LIKELY, AMBIGUOUS or UNMATCHED"`
	Language   string         `json:"language,omitempty" show:"yes" jsonschema:"found from its text"`
	Length     string         `json:"length,omitempty" show:"yes" jsonschema:"when its last line ends"`
	Size       string         `json:"size,omitempty" show:"yes"`
	Candidates []mcpCandidate `json:"scenes,omitempty" jsonschema:"the scene it matches, or could match, the best first"`
}

type captionPlan struct {
	folder string
	likely bool
	moves  map[string]subs.Placement // by entry id
	sizes  map[string]int64          // by source
}

// captionDir is the name of the configured folder a call means.
func (m *mcpServer) captionDir(name string) (string, error) {
	dirs := m.cfg.MCP.CaptionDirs
	if name == "" && len(dirs) == 1 {
		return slices.Collect(maps.Keys(dirs))[0], nil
	}
	if _, ok := dirs[name]; ok {
		return name, nil
	}
	return "", mcpInvalid("folder must be one of: %s", strings.Join(slices.Sorted(maps.Keys(dirs)), ", "))
}

func (m *mcpServer) captionsPreview(ctx context.Context, in mcpCaptionsArgs) (mcpJobOf[mcpPreviewOf[mcpCaptionEntry]], error) {
	folder := ""
	if in.PreviewID == "" {
		var err error
		if folder, err = m.captionDir(in.Folder); err != nil {
			return mcpJobOf[mcpPreviewOf[mcpCaptionEntry]]{}, err
		}
	}
	return runPreview(ctx, m, toolCaptionsPreview, in.mcpPage, in.Folder != "" || in.Likely, func(ctx context.Context, _ *jobs.Job) (*previewed[mcpCaptionEntry], error) {
		l, err := m.scratch(ctx)
		if err != nil {
			return nil, err
		}
		defer func() { _ = l.Close() }()
		f, err := m.matchCaptions(ctx, l, folder, in.Likely)
		if err != nil {
			return nil, err
		}
		defer f.close()

		keep := captionPlan{folder: folder, likely: in.Likely, moves: map[string]subs.Placement{}, sizes: f.sizes}
		to, why := map[string]subs.Placement{}, map[string]string{}
		for _, p := range f.plan.Moves {
			to[p.SrcStash] = p
		}
		for _, s := range f.plan.Skipped {
			why[s.SrcStash] = s.Reason
		}
		out := &previewed[mcpCaptionEntry]{}
		out.Entries = []mcpCaptionEntry{}
		var idle []mcpCaptionEntry
		for i, mt := range f.matches {
			sub := mt.Subtitle
			e := mcpCaptionEntry{ID: fmt.Sprintf("s%d", i+1), From: sub.Path, Verdict: string(mt.Verdict), Language: sub.Lang, Size: confirm.HumanBytes(sub.Size)}
			if sub.Runtime > 0 {
				e.Length = subs.HMS(sub.Runtime)
			}
			most := 3
			p, acts := to[sub.Path]
			if acts {
				most = 1
			}
			for _, c := range firstN(mt.Candidates, most) {
				row := mcpCandidate{Scene: c.Scene.ID, Title: m.text(c.Scene.Title, 2*mcpText), Video: c.Scene.Path, Studio: m.text(c.Scene.Studio, mcpText), Performers: m.names(c.Scene.Performers), Date: c.Scene.Date, Score: float64(int(c.Score*100)) / 100}
				if c.Scene.Duration > 0 {
					row.Length = subs.HMS(c.Scene.Duration)
				}
				for _, r := range c.Reasons {
					row.Because = append(row.Because, m.text(fmt.Sprint(r), mcpText))
				}
				e.Candidates = append(e.Candidates, row)
			}
			if acts {
				e.Acts, e.To = true, p.DstStash
				out.ids = append(out.ids, e.ID)
				keep.moves[e.ID] = p
				out.Entries = append(out.Entries, e)
			} else {
				e.Why = m.text(why[sub.Path], mcpLongText)
				idle = append(idle, e)
			}
		}
		out.Entries = append(out.Entries, idle...)
		out.plan = keep
		out.Notes = append(out.Notes, m.notes(f.problems)...)
		if f.attached > 0 {
			out.Notes = append(out.Notes, fmt.Sprintf("%d more subtitles in the folder are next to their video already", f.attached))
		}
		if len(out.ids) > 0 {
			out.Also = append(out.Also, noUndoNote)
			if !m.cfg.UsesCove() {
				out.Also = append(out.Also, "Stash shows them after a scan of their folders, which the user starts in Stash")
			}
			command := "custodian captions apply --commit --dir " + quoteArg(m.cfg.MCP.CaptionDirs[folder])
			if in.Likely {
				command += " --include-likely"
			}
			out.Apply = m.how(toolCaptionsApply, command, "does it")
		}
		return out, nil
	})
}

type foundCaptions struct {
	env      *captionsEnv
	close    func()
	matches  []subs.Match
	plan     subs.Plan
	sizes    map[string]int64
	attached int
	problems []string
}

func (m *mcpServer) matchCaptions(ctx context.Context, l *ledger.Ledger, folder string, likely bool) (*foundCaptions, error) {
	client, err := m.server()
	if err != nil {
		return nil, err
	}
	if err := m.reach(ctx, client); err != nil {
		return nil, err
	}
	env, closeFS, err := captionsSetup(ctx, io.Discard, m.cfg, l, client, m.cfg.MCP.CaptionDirs[folder])
	if err != nil {
		return nil, err
	}
	f := &foundCaptions{env: env, close: closeFS, sizes: map[string]int64{}}
	if f.matches, f.attached, f.problems, err = env.match(ctx, m.cfg, true, 3); err != nil {
		closeFS()
		return nil, fmt.Errorf("reading the folder %q: %w", folder, err)
	}
	for _, mt := range f.matches {
		f.sizes[mt.Subtitle.Path] = mt.Subtitle.Size
	}
	f.plan = env.plan(f.matches, m.cfg, client, likely)
	if err := sidecar.Connect(ctx, env.libFS); err != nil && len(f.plan.Moves) > 0 {
		closeFS()
		return nil, fmt.Errorf("reaching the library's files: %w", err)
	}
	return f, nil
}

func (m *mcpServer) captionsApply(ctx context.Context, in mcpApplyArgs) (mcpJobOf[mcpChanges], error) {
	return actOnPreview(ctx, m, toolCaptionsApply, toolCaptionsPreview, in, func(ctx context.Context, j *jobs.Job, kept any, chosen []string) (*mcpChanges, error) {
		keep := kept.(captionPlan)
		l, done, err := m.forWriting(false)
		if err != nil {
			return nil, err
		}
		defer done()
		f, err := m.matchCaptions(ctx, l, keep.folder, keep.likely)
		if err != nil {
			return nil, err
		}
		defer f.close()

		// Matched again: only what comes out the same is moved.
		now := map[string]subs.Placement{}
		for _, p := range f.plan.Moves {
			now[p.SrcStash] = p
		}
		out := &mcpChanges{}
		ids := map[string]string{} // source → entry id
		var moves []subs.Placement
		for _, id := range chosen {
			p := keep.moves[id]
			if now[p.SrcStash] != p || f.sizes[p.SrcStash] != keep.sizes[p.SrcStash] {
				out.add(id, didChange, "the subtitle, its match or its video is not what the preview showed any more, so it stays where it is")
				continue
			}
			ids[p.SrcStash] = id
			moves = append(moves, p)
		}
		if len(moves) == 0 {
			return out, nil
		}
		if err := j.Begin(); err != nil {
			return nil, err
		}
		res, err := f.env.place(ctx, l, m.cfg, moves, func() { j.Step("") })
		out.Run = res.runID
		for _, p := range res.Moved {
			out.add(ids[p.SrcStash], didIt, "now at "+p.DstStash)
		}
		for _, s := range res.Skipped {
			out.add(ids[s.Move.SrcStash], didSkip, m.text(s.Reason, mcpLongText))
		}
		for _, x := range res.Failed {
			out.add(ids[x.Move.SrcStash], didNot, m.text(x.Err.Error(), mcpLongText))
		}
		if len(res.Moved) > 0 && !m.cfg.UsesCove() {
			out.Notes = append(out.Notes, "Stash shows them after a scan of their folders")
		}
		return out, err
	})
}
