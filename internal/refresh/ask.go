package refresh

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/Anastylosis/Custodian/internal/audit"
	"github.com/Anastylosis/Custodian/internal/canonical"
	"github.com/Anastylosis/Custodian/internal/catalog"
	"github.com/Anastylosis/Custodian/internal/ledger"
	"github.com/Anastylosis/Custodian/internal/server"
	stash "github.com/Anastylosis/stash-go"
)

// Deps are what a refresh works on.
type Deps struct {
	Client server.Server
	Lib    catalog.Library
	Ledger *ledger.Ledger
	// Pause is between two questions to a stash-box: none in tests.
	Pause time.Duration
}

// askAtOnce is how many performers, studios or tags are asked about at a time.
const askAtOnce = 25

// stored is an answer as the ledger has it.
type stored struct {
	catalog.Fields
	Picture string `json:"picture,omitempty"`
}

// Load reads what the stash-boxes said so far.
func Load(ctx context.Context, l *ledger.Ledger) (map[Key]Answer, error) {
	rows, err := l.Answers(ctx)
	if err != nil {
		return nil, err
	}
	out := make(map[Key]Answer, len(rows))
	for _, r := range rows {
		var s stored
		a := Answer{EntryID: r.EntryID, AskedAt: r.AskedAt, Found: r.Found, Agreed: r.Base != ""}
		if err := json.Unmarshal([]byte(r.Answer), &s); err != nil {
			return nil, fmt.Errorf("refresh: the stored answer for %s %s: %w", r.Kind, r.ID, err)
		}
		if a.Agreed {
			if err := json.Unmarshal([]byte(r.Base), &a.Base); err != nil {
				return nil, fmt.Errorf("refresh: what was agreed for %s %s: %w", r.Kind, r.ID, err)
			}
		}
		a.Entry = catalog.Entry{Kind: catalog.Kind(r.Kind), ID: r.EntryID, Fields: s.Fields, Picture: s.Picture}
		out[Key{a.Entry.Kind, r.ID, r.Endpoint}] = a
	}
	return out, nil
}

// Due lists the entries of a kind linked on endpoint whose answer is missing,
// for another link, or older than before: the longest unasked first, so that
// runs cut short get round to all of them.
func (w World) Due(kind catalog.Kind, endpoint string, before time.Time) (out []catalog.Entry) {
	for _, e := range w.Items[kind] {
		id := e.Link(endpoint)
		if id == "" || kind == catalog.Performer && !w.Genders.Allows(e.Text["gender"]) && e.Text["gender"] != "" {
			continue
		}
		a, ok := w.Answers[Key{kind, e.ID, endpoint}]
		at, err := time.Parse(time.RFC3339, a.AskedAt)
		if !ok || a.EntryID != id || err != nil || at.Before(before) {
			out = append(out, e)
		}
	}
	slices.SortStableFunc(out, func(a, b catalog.Entry) int {
		return strings.Compare(w.Answers[Key{kind, a.ID, endpoint}].AskedAt, w.Answers[Key{kind, b.ID, endpoint}].AskedAt)
	})
	return out
}

// Forget has w treat the answers older than before as not given, so that
// nothing is changed by what a box said some time ago.
func (w World) Forget(before time.Time) {
	for _, endpoint := range w.Sources {
		for _, kind := range Kinds {
			for _, e := range w.Due(kind, endpoint, before) {
				key := Key{kind, e.ID, endpoint}
				if a, ok := w.Answers[key]; ok {
					a.AskedAt = ""
					w.Answers[key] = a
				}
			}
		}
	}
}

// Ask asks the stash-boxes about everything whose answer is older than before,
// and keeps each answer as it comes, in the ledger and in w. said is told how
// far it is.
func Ask(ctx context.Context, d Deps, w *World, before time.Time, said func(kind catalog.Kind, endpoint string, done, of int)) error {
	var failed []error
	for _, endpoint := range w.Sources {
		for _, kind := range Kinds {
			if !Covers(w.What, kind) {
				continue
			}
			due := w.Due(kind, endpoint, before)
			if w.MostAsked > 0 {
				due = due[:min(len(due), max(w.MostAsked-len(w.Asked), 0))]
			}
			if len(due) == 0 {
				continue
			}
			said(kind, endpoint, 0, len(due))
			step := func(done int) { said(kind, endpoint, done, len(due)) }
			var err error
			if kind == catalog.Video {
				err = askVideos(ctx, d, w, endpoint, due, step)
			} else {
				err = askEntries(ctx, d, w, kind, endpoint, due, step)
			}
			if ctx.Err() != nil {
				return errors.Join(append(failed, err)...)
			}
			if err != nil {
				// The box does not answer: on to the next.
				failed = append(failed, err)
				break
			}
		}
	}
	return errors.Join(failed...)
}

func askVideos(ctx context.Context, d Deps, w *World, endpoint string, due []catalog.Entry, step func(int)) error {
	links, ids := map[string]string{}, make([]string, len(due))
	for i, e := range due {
		ids[i], links[e.ID] = e.ID, e.Link(endpoint)
	}
	done := 0
	_, err := canonical.StashBoxSource{Client: d.Client, Endpoint: endpoint, Delay: d.Pause}.Each(ctx, ids, func(id string, answers []stash.ScrapedScene) error {
		got := map[string]catalog.Entry{}
		for _, a := range answers {
			if a.RemoteSiteID == links[id] {
				got[a.RemoteSiteID] = catalog.OfScraped(a)
			}
		}
		if _, ok := got[links[id]]; !ok {
			if e, found, err := d.Lib.AskVideo(ctx, endpoint, links[id]); err != nil {
				return err
			} else if found {
				got[links[id]] = e
			}
		}
		// The audit asks the same question.
		if err := d.Ledger.PutEntry(context.WithoutCancel(ctx), audit.EntryOf(id, endpoint, links[id], answers)); err != nil {
			return err
		}
		done++
		defer step(done)
		return keep(ctx, d, w, catalog.Video, endpoint, map[string]string{id: links[id]}, got)
	})
	return err
}

func askEntries(ctx context.Context, d Deps, w *World, kind catalog.Kind, endpoint string, due []catalog.Entry, step func(int)) error {
	done := 0
	for some := range slices.Chunk(due, askAtOnce) {
		if err := ctx.Err(); err != nil {
			return err
		}
		links, ids := map[string]string{}, []string{}
		for _, e := range some {
			links[e.ID] = e.Link(endpoint)
			ids = append(ids, e.Link(endpoint))
		}
		got, err := d.Lib.Ask(ctx, kind, endpoint, ids)
		if err != nil {
			return fmt.Errorf("asking %s about %ss: %w", endpoint, kind, err)
		}
		if err := keep(ctx, d, w, kind, endpoint, links, got); err != nil {
			return err
		}
		done += len(some)
		step(done)
	}
	return nil
}

// keep stores the answers for the entries in links, by their id.
func keep(ctx context.Context, d Deps, w *World, kind catalog.Kind, endpoint string, links map[string]string, got map[string]catalog.Entry) error {
	var rows []ledger.BoxAnswer
	now := time.Now().UTC().Format(time.RFC3339)
	for id, link := range links {
		e, found := got[link]
		text, err := json.Marshal(stored{e.Fields, e.Picture})
		if err != nil {
			return err
		}
		rows = append(rows, ledger.BoxAnswer{Kind: string(kind), ID: id, Endpoint: endpoint, EntryID: link, Found: found, Answer: string(text), AskedAt: now})
		key := Key{kind, id, endpoint}
		a := w.Answers[key]
		if a.EntryID != link {
			a = Answer{}
		}
		a.EntryID, a.AskedAt, a.Found, a.Entry = link, now, found, e
		w.Answers[key] = a
	}
	w.Asked = append(w.Asked, rows...)
	return d.Ledger.PutAnswers(context.WithoutCancel(ctx), rows)
}

// Detail asks the stash-boxes about what is to be made, and adds the parent
// studios that are missing too.
func Detail(ctx context.Context, d Deps, w World, p *Plan, step func(done, of int)) error {
	r := newResolver(w)
	for done := 0; done < len(p.New); {
		n := p.New[done]
		switch {
		case n.asked:
		case n.ID != "":
			var ids []string
			for _, m := range p.New[done:] {
				if !m.asked && m.Kind == n.Kind && m.Endpoint == n.Endpoint && m.ID != "" && len(ids) < askAtOnce {
					ids = append(ids, m.ID)
				}
			}
			got, err := d.Lib.Ask(ctx, n.Kind, n.Endpoint, ids)
			if err != nil {
				return fmt.Errorf("asking %s about new %ss: %w", n.Endpoint, n.Kind, err)
			}
			for _, m := range p.New[done:] {
				if m.Kind == n.Kind && m.Endpoint == n.Endpoint && slices.Contains(ids, m.ID) {
					m.take(got)
				}
			}
		case n.Kind == catalog.Tag:
			e, found, err := d.Lib.AskName(ctx, n.Endpoint, n.Name())
			if err != nil {
				return fmt.Errorf("asking %s about the tag %s: %w", n.Endpoint, n.Name(), err)
			}
			n.asked = true
			if found {
				n.Entry = e
			}
		}
		n.asked = true
		if n.Kind == catalog.Studio && len(n.Lists["parent"]) > 0 {
			i := n.Lists["parent"][0]
			if id, why := r.find(catalog.Studio, n.Endpoint, i); id != "" {
				n.Lists["parent"][0].Local = id
			} else if why != "" {
				delete(n.Lists, "parent")
			} else {
				n.Lists["parent"][0].Local = p.toMake(catalog.Studio, n.Endpoint, i)
			}
		}
		if kind := n.Kind; kind != catalog.Performer {
			n.Lists["aliases"] = slices.DeleteFunc(n.Lists["aliases"], func(i catalog.Item) bool {
				return fold(i.Name) == fold(n.Name()) || r.clash(kind, "", i.Name) != ""
			})
		}
		done++
		step(done, len(p.New))
	}
	return nil
}

func (n *New) take(got map[string]catalog.Entry) {
	n.asked = true
	if e, ok := got[n.ID]; ok && e.Name() != "" {
		n.Entry = e
	}
}
