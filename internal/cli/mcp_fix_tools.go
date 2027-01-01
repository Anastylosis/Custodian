package cli

import (
	"context"
	"fmt"
	"strings"

	"github.com/Anastylosis/Custodian/internal/reclaim"
	"github.com/Anastylosis/shared/jobs"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func (m *mcpServer) addFixTools(s *mcp.Server) {
	addMCPTool(s, m, mcpTool{name: toolFixPreview, title: "Preview corrections", network: true,
		description: "What correcting findings of audit_library would change: performers added or taken off, the studio set, or a stash-box link taken off, so that the library agrees with the linked entry or the file name. The other side can be the wrong one, so let the user judge each. Doubtful ones are only done for scenes named in ids. Changes nothing." + untrustedNote + partNote + jobNote},
		m.fixPreview)
	addMCPTool(s, m, mcpTool{name: toolFixApply, title: "Correct details", network: true, writes: true, destructive: true, repeatable: true,
		description: "Changes the performers, studios and stash-box links fix_preview showed, and nothing else. `custodian undo --run` takes it back." + askFirst + onlyNote + jobNote},
		m.fixApply)
}

type mcpFixArgs struct {
	Check      string   `json:"check,omitempty" jsonschema:"whose findings to correct, comma-separated: link, length, studio, performer-extra, performer-missing, name-says"`
	IDs        []string `json:"ids,omitempty" jsonschema:"only these scenes, by id; without it all with such a finding, except the doubtful"`
	Performer  string   `json:"performer,omitempty" jsonschema:"only videos listing this performer, by name or alias"`
	Genders    []string `json:"genders,omitempty" jsonschema:"only performers of these genders: male, female, transgender_male, transgender_female, intersex, non_binary, unknown, or all; without it as the config says"`
	NotGenders []string `json:"not_genders,omitempty" jsonschema:"all performers but those of these genders"`
	mcpPage
}

type mcpFixEntry struct {
	ID      string    `json:"id" show:"yes" jsonschema:"the scene's id"`
	Acts    bool      `json:"would_change" show:"yes"`
	Title   string    `json:"title,omitempty" show:"no"`
	Path    string    `json:"path,omitempty" show:"no"`
	Changes []mcpEdit `json:"changes,omitempty"`
	Left    []string  `json:"not_done,omitempty" show:"no" jsonschema:"what would not be done, and why"`
}

type fixPlan struct {
	fixes []reclaim.SceneFix
	plans map[string]string
}

func (m *mcpServer) fixPreview(ctx context.Context, in mcpFixArgs) (mcpJobOf[mcpPreviewOf[mcpFixEntry]], error) {
	var only []string
	if in.PreviewID == "" {
		var err error
		if only, err = fixChecks(in.Check); err != nil {
			return mcpJobOf[mcpPreviewOf[mcpFixEntry]]{}, mcpInvalid("%s", strings.ReplaceAll(strings.TrimPrefix(err.Error(), "audit fix: "), "--check", "check"))
		}
	}
	genders, err := gendersOf(m.cfg, in.Genders, in.NotGenders)
	if err != nil {
		return mcpJobOf[mcpPreviewOf[mcpFixEntry]]{}, mcpInvalid("%v", err)
	}
	return runPreview(ctx, m, toolFixPreview, in.mcpPage, in.Check != "" || len(in.IDs) > 0 || in.Performer != "" || len(in.Genders)+len(in.NotGenders) > 0, func(ctx context.Context, j *jobs.Job) (*previewed[mcpFixEntry], error) {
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
		world, err := auditWorld(ctx, m.cfg, l, client)
		if err != nil {
			return nil, err
		}
		world.Only, world.Performer, world.Genders = only, in.Performer, genders
		fixes, err := fixesFor(world, in.IDs)
		if err != nil {
			return nil, mcpInvalid("%s", m.text(strings.TrimPrefix(err.Error(), "audit fix: "), mcpLongText))
		}
		out, plan := &previewed[mcpFixEntry]{}, fixPlan{plans: map[string]string{}}
		out.Entries = []mcpFixEntry{}
		if len(fixes) > mcpMostPreviewed {
			out.Notes = append(out.Notes, moreNote(len(fixes)-mcpMostPreviewed, "scenes"))
			fixes = fixes[:mcpMostPreviewed]
		}
		plan.fixes = fixes
		j.Phase("", len(fixes))
		rep, err := reclaim.Fix(ctx, client, l, fixes, reclaim.FixOptions{Each: func() { j.Step("") }})
		if err != nil {
			return nil, err
		}
		var idle []mcpFixEntry
		for _, s := range rep.Scenes {
			e := mcpFixEntry{ID: s.ID, Title: m.text(s.Title, 2*mcpText), Path: m.text(s.Path, 2*mcpText), Changes: m.edits(s.Edits), Left: m.notes(s.Left)}
			if s.Err != "" {
				e.Left = append(e.Left, m.text(s.Err, mcpLongText))
			}
			if e.Acts = s.Plan != ""; !e.Acts {
				idle = append(idle, e)
				continue
			}
			out.ids = append(out.ids, s.ID)
			plan.plans[s.ID] = s.Plan
			out.Entries = append(out.Entries, e)
		}
		out.Entries = append(out.Entries, idle...)
		out.plan = plan
		if len(out.ids) > 0 {
			command := "custodian audit fix --commit --check " + quoteArg(strings.Join(only, ","))
			if in.Performer != "" {
				command += " --performer " + quoteArg(in.Performer)
			}
			command += genderArgs(in.Genders, in.NotGenders)
			for _, id := range in.IDs {
				command += " " + quoteArg(id)
			}
			out.Apply = m.how(toolFixApply, command, "does it")
		}
		return out, nil
	})
}

func (m *mcpServer) fixApply(ctx context.Context, in mcpApplyArgs) (mcpJobOf[mcpChanges], error) {
	return actOnPreview(ctx, m, toolFixApply, toolFixPreview, in, func(ctx context.Context, j *jobs.Job, kept any, chosen []string) (*mcpChanges, error) {
		plan := kept.(fixPlan)
		client, err := m.server()
		if err != nil {
			return nil, err
		}
		if err := m.reach(ctx, client); err != nil {
			return nil, err
		}
		l, done, err := m.forWriting(false)
		if err != nil {
			return nil, err
		}
		defer done()
		if err := j.Begin(); err != nil {
			return nil, err
		}
		approved := map[string]string{}
		for _, id := range chosen {
			approved[id] = plan.plans[id]
		}
		rep, err := reclaim.Fix(ctx, client, l, plan.fixes, reclaim.FixOptions{Commit: true, Approved: approved, Each: func() { j.Step("") }})
		out := &mcpChanges{Run: rep.RunID}
		for _, s := range rep.Scenes {
			outcome := didIt
			switch {
			case s.Err != "":
				outcome = didNot
			case s.Changed:
				outcome = didChange
			case len(s.Edits) == 0:
				outcome = didSkip
			}
			var problems []string
			if s.Err != "" {
				problems = []string{s.Err}
			}
			out.add(s.ID, outcome, "", m.notes(append(problems, s.Left...))...)
		}
		if rep.RunID != 0 {
			out.Undo = "`" + m.command(fmt.Sprintf("custodian undo --run %d", rep.RunID)) + "`, for the user to run; a dry run until --commit"
		}
		return out, err
	})
}
