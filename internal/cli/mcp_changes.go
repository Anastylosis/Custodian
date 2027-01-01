package cli

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/Anastylosis/shared/jobs"
	"github.com/Anastylosis/shared/previews"
)

// What the previews and the tools that act on them share.

const (
	mcpPreviewed     = 50  // entries a preview looks at, unless asked for more
	mcpMostPreviewed = 500 // and at most

	askFirst = " Only call this after you have shown the user what the preview lists and they have clearly said yes to it in this conversation."
	onlyNote = " It takes only the preview's id, and a choice among its entries. What changed since the preview is left alone and reported. A preview works once, for an hour."
	partNote = " Long previews come in parts: call again with preview_id and offset, and show the user all of it before asking for a yes."
)

// mcpPreviewOf is a preview of changes, one entry for each thing.
type mcpPreviewOf[E any] struct {
	PreviewID  string   `json:"preview_id,omitempty" show:"yes" jsonschema:"what the applying tool takes; missing when there is nothing to apply"`
	Total      int      `json:"total" show:"yes" jsonschema:"entries over all parts"`
	Acts       int      `json:"would_change" show:"yes" jsonschema:"how many of them would be changed; the others say why not"`
	Size       string   `json:"size,omitempty" show:"yes" jsonschema:"of the files that would move"`
	Entries    []E      `json:"entries"`
	NextOffset int      `json:"next_offset,omitempty" show:"yes" jsonschema:"there is more: call again with preview_id and this offset"`
	Also       []string `json:"also,omitempty" show:"no" jsonschema:"what else happens when it is applied"`
	Notes      []string `json:"notes,omitempty" show:"no"`
	Apply      string   `json:"to_apply,omitempty" show:"no" jsonschema:"how it is applied"`
}

type mcpPage struct {
	PreviewID string `json:"preview_id,omitempty" jsonschema:"show another part of this preview; goes with offset only"`
	Offset    int    `json:"offset,omitempty" jsonschema:"where the part starts, from next_offset"`
}

func checkLimit(limit int) (int, error) {
	switch {
	case limit < 0:
		return 0, mcpInvalid("limit cannot be negative")
	case limit == 0:
		return mcpPreviewed, nil
	}
	return min(limit, mcpMostPreviewed), nil
}

// previewed is what making a preview finds: the answer with every entry, and
// what the applying tool needs, for the entries in ids.
type previewed[E any] struct {
	mcpPreviewOf[E]
	ids  []string
	plan any
}

// runPreview answers with a part of a kept preview, or makes a new one. others
// says the call has arguments a kept preview takes no more.
func runPreview[E any](ctx context.Context, m *mcpServer, tool string, page mcpPage, others bool, look func(context.Context, *jobs.Job) (*previewed[E], error)) (mcpJobOf[mcpPreviewOf[E]], error) {
	none := mcpJobOf[mcpPreviewOf[E]]{}
	if page.Offset < 0 {
		return none, mcpInvalid("offset cannot be negative")
	}
	if page.PreviewID != "" {
		if others {
			return none, mcpInvalid("preview_id shows more of a preview that is made: it goes with offset only")
		}
		p, err := previews.Look[keptPreview](m.previews, tool, page.PreviewID)
		if err != nil {
			return none, previewError(err)
		}
		out, ok := p.Value.page(p.ID, page.Offset).(*mcpPreviewOf[E])
		if !ok {
			return none, errors.New("a preview of another kind")
		}
		return mcpJobOf[mcpPreviewOf[E]]{mcpJob: mcpJob{Tool: tool, State: string(jobs.Done)}, Result: out}, nil
	}
	if page.Offset != 0 {
		return none, mcpInvalid("offset goes with the preview_id of a preview that is made")
	}
	return runMCPJob(ctx, m, tool, nil, func(ctx context.Context, j *jobs.Job) (*mcpPreviewOf[E], error) {
		p, err := look(ctx, j)
		if err != nil {
			return nil, err
		}
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		all := p.Entries
		p.Total, p.Acts = len(all), len(p.ids)
		part := func(id string, offset int) any {
			out := p.mcpPreviewOf
			out.PreviewID = id
			out.Entries, out.NextOffset = mcpPart(all, offset)
			return &out
		}
		id := ""
		if _, more := mcpPart(all, 0); len(p.ids) > 0 || more > 0 {
			id = previews.Add(m.previews, tool, keptPreview{page: part, ids: p.ids, plan: p.plan}).ID
		} else {
			m.previews.DropKind(tool) // what was shown before no longer counts
		}
		return part(id, 0).(*mcpPreviewOf[E]), nil
	})
}

// mcpApplyArgs is all that a tool acting on a preview takes.
type mcpApplyArgs struct {
	PreviewID string   `json:"preview_id" jsonschema:"the preview the user has said yes to"`
	Only      []string `json:"only,omitempty" jsonschema:"act on these entries of the preview alone, by their ids; without it on all that would change"`
}

const (
	didIt      = "done"
	didNot     = "failed"
	didPart    = "part_done"
	didSkip    = "skipped"
	didChange  = "changed_since"
	didNothing = "not_reached"
)

type mcpChange struct {
	ID       string   `json:"id" show:"yes"`
	Outcome  string   `json:"outcome" show:"yes" jsonschema:"done, part_done, changed_since (left alone, it is not what the preview showed), skipped, failed or not_reached"`
	Detail   string   `json:"detail,omitempty" show:"no"`
	Problems []string `json:"problems,omitempty" show:"no"`
}

// mcpChanges is what applying a preview did. Whatever went wrong comes first.
type mcpChanges struct {
	Run     int64          `json:"run,omitempty" show:"yes" jsonschema:"for show_log and for undoing it"`
	Counts  map[string]int `json:"outcomes" show:"yes" jsonschema:"entries by outcome"`
	Entries []mcpChange    `json:"entries"`
	More    int            `json:"more,omitempty" show:"yes" jsonschema:"entries not listed, all of them done; show_log has them"`
	Backup  string         `json:"backup,omitempty" show:"no" jsonschema:"where the database backup taken before the first change is"`
	Notes   []string       `json:"notes,omitempty" show:"no"`
	Undo    string         `json:"undo,omitempty" show:"no" jsonschema:"how to take it back"`

	all []mcpChange
}

func (c *mcpChanges) add(id, outcome, detail string, problems ...string) {
	c.all = append(c.all, mcpChange{ID: id, Outcome: outcome, Detail: detail, Problems: problems})
}

// settle accounts for every chosen entry and cuts the list to one answer.
func (c *mcpChanges) settle(chosen []string, stopped bool) {
	for _, id := range chosen {
		if slices.ContainsFunc(c.all, func(e mcpChange) bool { return e.ID == id }) {
			continue
		}
		if stopped {
			c.add(id, didNothing, "it ended before this one, which is as it was")
		} else {
			c.add(id, didChange, "it is no longer among the things to do, so nothing was done")
		}
	}
	c.Counts = map[string]int{}
	for _, e := range c.all {
		c.Counts[e.Outcome]++
	}
	slices.SortStableFunc(c.all, func(a, b mcpChange) int {
		rank := func(e mcpChange) int {
			return slices.Index([]string{didPart, didNot, didChange, didSkip, didNothing, didIt}, e.Outcome)
		}
		return rank(a) - rank(b)
	})
	room := mcpAnswer
	c.Entries, _ = previews.Part(c.all, 0, 0, &room)
	c.More = len(c.all) - len(c.Entries)
}

// actOnPreview acts on a preview: once, and only on what it showed.
func actOnPreview(ctx context.Context, m *mcpServer, tool, preview string, in mcpApplyArgs, act func(context.Context, *jobs.Job, any, []string) (*mcpChanges, error)) (mcpJobOf[mcpChanges], error) {
	p, claim, err := previews.Take[keptPreview](m.previews, preview, in.PreviewID)
	if err != nil {
		return mcpJobOf[mcpChanges]{}, previewError(err)
	}
	chosen, err := pickOnly(in.Only, p.Value.ids)
	if err != nil {
		claim.Back()
		return mcpJobOf[mcpChanges]{}, err
	}
	return runMCPJob(ctx, m, tool, claim.Back, func(ctx context.Context, j *jobs.Job) (*mcpChanges, error) {
		if err := claim.Expired(); err != nil {
			return nil, previewError(err)
		}
		j.Phase("", len(chosen))
		out, err := act(ctx, j, p.Value.plan, chosen)
		if out != nil {
			out.settle(chosen, err != nil)
		}
		return out, err
	})
}

// notes are lines of the core's for the user, in words that fit here.
func (m *mcpServer) notes(lines []string) []string {
	var out []string
	for _, s := range lines {
		s = strings.NewReplacer("--commit stops tracking it", "applying this stops tracking it", "--commit would stop", "applying this would stop").Replace(s)
		out = append(out, m.text(s, mcpLongText))
	}
	return out
}

func moreNote(n int, what string) string {
	return fmt.Sprintf("%d more %s were not looked at: raise limit (%d at most), or go on after this one", n, what, mcpMostPreviewed)
}
