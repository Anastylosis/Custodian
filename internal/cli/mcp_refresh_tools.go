package cli

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/Anastylosis/Custodian/internal/catalog"
	"github.com/Anastylosis/Custodian/internal/config"
	"github.com/Anastylosis/Custodian/internal/ledger"
	"github.com/Anastylosis/Custodian/internal/reclaim"
	"github.com/Anastylosis/Custodian/internal/refresh"
	"github.com/Anastylosis/shared/jobs"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// mcpMostAsked is how many questions one preview puts to the stash-boxes.
const mcpMostAsked = 500

func (m *mcpServer) addRefreshTools(s *mcp.Server) {
	addMCPTool(s, m, mcpTool{name: toolRefreshPreview, title: "Preview a refresh", network: true,
		description: fmt.Sprintf("What bringing the library in step with its stash-boxes would change: details of videos, performers, studios and tags that changed on the box since the last refresh, and what is missing. What the user changed or took off themselves stays. It asks the boxes about %d entries at most, the longest unasked first; for a whole library the user runs `custodian refresh`. Changes nothing.", mcpMostAsked) + untrustedNote + partNote + jobNote},
		m.refreshPreview)
	addMCPTool(s, m, mcpTool{name: toolRefreshApply, title: "Refresh details", network: true, writes: true, destructive: true, repeatable: true,
		description: "Makes the changes refresh_preview showed, and the performers, studios and tags they need, and nothing else. `custodian undo --run` takes it back." + askFirst + onlyNote + jobNote},
		m.refreshApply)
}

type mcpRefreshArgs struct {
	What       []string `json:"what,omitempty" jsonschema:"what to bring in step: title, date, details, code, director, urls, studio, performers, tags (of videos), performer-details, studio-details, tag-details; without it as the config says"`
	IDs        []string `json:"ids,omitempty" jsonschema:"only these videos, by id"`
	Genders    []string `json:"genders,omitempty" jsonschema:"only performers of these genders: male, female, transgender_male, transgender_female, intersex, non_binary, unknown, or all; without it as the config says"`
	NotGenders []string `json:"not_genders,omitempty" jsonschema:"all performers but those of these genders"`
	mcpPage
}

type mcpRefreshEntry struct {
	ID      string    `json:"id" show:"yes" jsonschema:"what it is and its id, as in video 12"`
	Acts    bool      `json:"would_change" show:"yes"`
	Title   string    `json:"title,omitempty" show:"no"`
	Path    string    `json:"path,omitempty" show:"no"`
	Changes []mcpEdit `json:"changes,omitempty"`
	Differ  []mcpEdit `json:"kept_different,omitempty" jsonschema:"fields that stay as the library has them: from is the library's, to the box's"`
	Left    []string  `json:"not_done,omitempty" show:"no" jsonschema:"what would not be done, and why"`
}

type refreshPlan struct {
	plan  *refresh.Plan
	asked []ledger.BoxAnswer
}

// list is a command's setting that holds names, or def.
func listSetting(cfg *config.Config, command, flag string, def []string) []string {
	v, ok := cfg.Commands[command][flag]
	if !ok {
		return def
	}
	if text := settingText(v); text != "" {
		return strings.Split(text, ",")
	}
	return nil
}

func (m *mcpServer) refreshPreview(ctx context.Context, in mcpRefreshArgs) (mcpJobOf[mcpPreviewOf[mcpRefreshEntry]], error) {
	c := refreshChoice{what: in.What, genders: in.Genders, notGenders: in.NotGenders, videos: in.IDs,
		create:    listSetting(m.cfg, "refresh", "create", refresh.Creatable),
		overwrite: listSetting(m.cfg, "refresh", "overwrite", nil),
		endpoints: listSetting(m.cfg, "refresh", "endpoint", nil),
		skipTags:  listSetting(m.cfg, "refresh", "skip_tags", nil)}
	if len(c.what) == 0 {
		c.what = listSetting(m.cfg, "refresh", "what", refresh.Usual)
	}
	if len(c.genders)+len(c.notGenders) == 0 {
		c.genders, c.notGenders = listSetting(m.cfg, "refresh", "genders", nil), listSetting(m.cfg, "refresh", "not_genders", nil)
	}
	others := len(in.What)+len(in.IDs)+len(in.Genders)+len(in.NotGenders) > 0
	return runPreview(ctx, m, toolRefreshPreview, in.mcpPage, others, func(ctx context.Context, j *jobs.Job) (*previewed[mcpRefreshEntry], error) {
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
		d, err := refreshDeps(client, l)
		if err != nil {
			return nil, err
		}
		w, err := refreshWorld(ctx, m.cfg, d, c, func(string) {})
		if err != nil {
			return nil, mcpInvalid("%s", m.text(strings.ReplaceAll(err.Error(), "--", ""), mcpLongText))
		}
		w.MostAsked = mcpMostAsked
		fresh := time.Now().Add(-24 * time.Hour)
		if err := refresh.Ask(ctx, d, &w, fresh, func(kind catalog.Kind, _ string, done, of int) {
			if done == 0 {
				j.Phase("asking about "+string(kind)+"s", of)
			} else {
				j.Step("")
			}
		}); err != nil {
			return nil, err
		}
		w.Forget(fresh)
		plan := refresh.Make(w)
		if err := refresh.Detail(ctx, d, w, plan, func(int, int) {}); err != nil {
			return nil, err
		}
		out := &previewed[mcpRefreshEntry]{}
		out.Entries = []mcpRefreshEntry{}
		var idle []mcpRefreshEntry
		unasked, more := 0, 0
		for _, n := range plan.Counts {
			unasked += n.Linked - n.Answered
		}
		for _, x := range plan.Changes {
			e := mcpRefreshEntry{ID: x.Target(), Acts: x.Acts(), Title: m.text(x.Title, 2*mcpText), Path: m.text(x.Path, 2*mcpText), Changes: m.edits(fieldEdits(x.Edits)), Left: m.notes(x.Left)}
			for _, f := range x.Differ {
				e.Differ = append(e.Differ, m.edits(fieldEdits([]refresh.Edit{f.Edit}))...)
			}
			switch {
			case !e.Acts:
				idle = append(idle, e)
			case len(out.ids) == mcpMostPreviewed:
				more++
			default:
				out.ids = append(out.ids, e.ID)
				out.Entries = append(out.Entries, e)
			}
		}
		out.Entries = append(out.Entries, firstN(idle, mcpMostPreviewed)...)
		if more > 0 {
			out.Notes = append(out.Notes, fmt.Sprintf("%d more would change: apply these, then preview again", more))
		}
		if unasked > 0 {
			out.Notes = append(out.Notes, fmt.Sprintf("the stash-boxes were not asked about %d linked entries yet: preview again after applying this, or have the user run `%s`", unasked, m.command("custodian refresh")))
		}
		for _, kind := range refresh.Kinds {
			var names []string
			for _, n := range plan.New {
				if n.Kind == kind {
					names = append(names, n.Name())
				}
			}
			if len(names) > 0 {
				out.Notes = append(out.Notes, m.text(fmt.Sprintf("to be made, %s: %s", refresh.Plural(len(names), string(kind)), strings.Join(firstN(names, mcpDetails), ", ")), mcpLongText))
			}
		}
		out.plan = refreshPlan{plan, w.Asked}
		if len(out.ids) > 0 {
			command := "custodian refresh --commit"
			for _, id := range in.IDs {
				command += " " + quoteArg(id)
			}
			if len(in.What) > 0 {
				command += " --what " + quoteArg(strings.Join(in.What, ","))
			}
			out.Apply = m.how(toolRefreshApply, command+genderArgs(in.Genders, in.NotGenders), "does it")
		}
		return out, nil
	})
}

func fieldEdits(edits []refresh.Edit) (out []reclaim.FieldEdit) {
	for _, e := range edits {
		out = append(out, reclaim.FieldEdit{Field: e.Field, From: e.From, To: e.To, Added: e.Added, Removed: e.Removed})
	}
	return out
}

func (m *mcpServer) refreshApply(ctx context.Context, in mcpApplyArgs) (mcpJobOf[mcpChanges], error) {
	return actOnPreview(ctx, m, toolRefreshApply, toolRefreshPreview, in, func(ctx context.Context, j *jobs.Job, kept any, chosen []string) (*mcpChanges, error) {
		plan := kept.(refreshPlan)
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
		d, err := refreshDeps(client, l)
		if err != nil {
			return nil, err
		}
		if err := j.Begin(); err != nil {
			return nil, err
		}
		// The preview kept its answers to itself.
		if err := l.PutAnswers(ctx, plan.asked); err != nil {
			return nil, err
		}
		only := map[string]bool{}
		for _, id := range chosen {
			only[id] = true
		}
		rep, err := refresh.Apply(ctx, d, plan.plan, refresh.Options{Only: only, Each: func() { j.Step("") }})
		out := &mcpChanges{Run: rep.RunID}
		for _, r := range rep.Results {
			id := string(r.Kind) + " " + r.ID
			outcome, notes := didIt, r.Notes
			switch {
			case r.Err != "":
				outcome, notes = didNot, append([]string{r.Err}, notes...)
			case r.Stale:
				outcome = didChange
			case !only[id]:
				continue // made on the way, and named in the preview
			}
			out.add(id, outcome, "", m.notes(notes)...)
		}
		if rep.RunID != 0 {
			out.Undo = "`" + m.command(fmt.Sprintf("custodian undo --run %d", rep.RunID)) + "`, for the user to run; a dry run until --commit"
		}
		return out, err
	})
}
