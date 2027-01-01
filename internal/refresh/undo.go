package refresh

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	"github.com/Anastylosis/Custodian/internal/catalog"
)

// Undo plans how to take a run back: text fields nobody changed since return
// to what they were, what was added to lists goes and what was taken off comes
// back, and what the run made is removed once nothing uses it. Pictures stay.
// What is taken back is not done again by the next refresh, which sees it was
// taken off.
func Undo(ctx context.Context, d Deps, runID int64) (*Plan, error) {
	rows, err := d.Ledger.MutationsByRun(ctx, runID)
	if err != nil {
		return nil, err
	}
	p := &Plan{Counts: map[catalog.Kind]*Count{}}
	for _, m := range rows {
		if m.OK != nil && !*m.OK && m.Kind != didMake {
			continue
		}
		kind, id, _ := strings.Cut(m.Target, " ")
		switch m.Kind {
		case didMake:
			if !strings.HasPrefix(id, `"`) {
				p.Deletes = append(p.Deletes, Delete{Kind: catalog.Kind(kind), ID: id, Name: m.To})
			}
		case didChange:
			c, err := d.back(ctx, catalog.Kind(kind), id, m.From, m.To)
			if err != nil {
				return nil, err
			}
			p.Changes = append(p.Changes, c)
		}
	}
	return p, nil
}

func (d Deps) back(ctx context.Context, kind catalog.Kind, id, from, to string) (*Change, error) {
	c := &Change{Kind: kind, ID: id, From: catalog.NewFields(), To: catalog.NewFields()}
	var before, after catalog.Fields
	for text, f := range map[string]*catalog.Fields{from: &before, to: &after} {
		if err := json.Unmarshal([]byte(text), f); err != nil {
			return nil, fmt.Errorf("refresh: what was written to %s cannot be read from the log: %w", c.Target(), err)
		}
	}
	now, found, err := d.read(ctx, kind, id)
	if err != nil {
		return nil, err
	}
	if !found {
		c.Left = []string{"it is gone from the media server"}
		return c, nil
	}
	c.Title, c.Path = now.Name(), now.Path
	for _, f := range textFields[kind] {
		was, ok := before.Text[f]
		switch {
		case !ok || sameText(now.Text[f], was):
		case !sameText(now.Text[f], after.Text[f]):
			c.Left = append(c.Left, "its "+f+" changed since, and stays as it is")
		default:
			c.From.Text[f], c.To.Text[f] = now.Text[f], was
			c.Edits = append(c.Edits, Edit{Field: f, From: now.Text[f], To: was})
		}
	}
	for _, f := range listFields[kind] {
		was, ok := before.Lists[f]
		if !ok {
			continue
		}
		cur, did := now.Lists[f], after.Lists[f]
		if single(f) {
			switch {
			case sameList(f, cur, was):
			case !sameList(f, cur, did):
				c.Left = append(c.Left, "its "+f+" changed since, and stays as it is")
			default:
				c.From.Lists[f], c.To.Lists[f] = cur, was
				c.Edits = append(c.Edits, Edit{Field: f, From: first(cur), To: first(was)})
			}
			continue
		}
		next := slices.DeleteFunc(slices.Clone(cur), func(i catalog.Item) bool { return in(f, did, i) && !in(f, was, i) })
		ed := Edit{Field: f}
		for _, i := range was {
			if !in(f, did, i) && !in(f, next, i) {
				next = append(next, i)
				ed.Added = append(ed.Added, i.Name)
			}
		}
		for _, i := range cur {
			if !in(f, next, i) {
				ed.Removed = append(ed.Removed, i.Name)
			}
		}
		if len(ed.Added)+len(ed.Removed) > 0 {
			c.From.Lists[f], c.To.Lists[f] = cur, next
			c.Edits = append(c.Edits, ed)
		}
	}
	return c, nil
}

func first(l []catalog.Item) string {
	if len(l) == 0 {
		return ""
	}
	return l[0].Name
}

func in(f string, l []catalog.Item, i catalog.Item) bool {
	return slices.ContainsFunc(l, func(x catalog.Item) bool {
		if holds(f) != "" {
			return x.Local == i.Local
		}
		return word(f, x.Name) == word(f, i.Name)
	})
}
