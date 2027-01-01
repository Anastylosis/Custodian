package refresh

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/Anastylosis/Custodian/internal/catalog"
	"github.com/Anastylosis/Custodian/internal/ledger"
	stash "github.com/Anastylosis/stash-go"
)

// RunKind is the kind of a run that refreshed.
const RunKind = "refresh"

// The kinds of its writes in the mutation log.
const (
	didChange = "refresh"
	didMake   = "refresh:make"
	undoes    = "undo:"
)

// ErrInterrupted is a run told to stop: the write in flight was finished.
var ErrInterrupted = errors.New("interrupted: the write in flight was finished and logged, and nothing was sent after it")

// Result is what became of a change.
type Result struct {
	Kind      catalog.Kind
	ID, Title string
	// Err is why it failed; Stale that the entry was no longer as the plan
	// saw it, and was left alone.
	Err   string
	Stale bool
	// Notes say what of it is not done.
	Notes []string
}

// Report is what a run did.
type Report struct {
	RunID                                int64
	Changed, Made, Deleted, Left, Failed int
	Results                              []Result
}

func (r Report) notes() string {
	return fmt.Sprintf("%d changed, %d made, %d removed, %d left alone, %d failed", r.Changed, r.Made, r.Deleted, r.Left, r.Failed)
}

// Options is how a plan is carried out.
type Options struct {
	// Only limits it to these targets, as Change.Target names them; nil does
	// not.
	Only map[string]bool
	Each func()
	// Undo marks the run as one that takes another back.
	Undo bool
}

type applier struct {
	Deps
	plan *Plan
	opts Options
	rep  Report
}

// Apply does what the plan says and nothing else. An entry that is no longer
// as the plan saw it is left alone.
func Apply(ctx context.Context, d Deps, p *Plan, opts Options) (Report, error) {
	a := &applier{Deps: d, plan: p, opts: opts}
	err := a.run(ctx)
	if a.rep.RunID != 0 {
		if ferr := d.Ledger.FinishRun(context.WithoutCancel(ctx), a.rep.RunID, ledger.RunSummary{Notes: a.rep.notes()}); err == nil {
			err = ferr
		}
	}
	return a.rep, err
}

func (a *applier) run(ctx context.Context) error {
	if a.opts.Only == nil {
		if err := a.Ledger.PutBases(context.WithoutCancel(ctx), a.plan.settled); err != nil {
			return err
		}
	}
	for _, kind := range Kinds {
		for _, c := range a.plan.Changes {
			if c.Kind != kind || !c.Acts() || a.opts.Only != nil && !a.opts.Only[c.Target()] {
				continue
			}
			if ctx.Err() != nil {
				return ErrInterrupted
			}
			res, err := a.change(ctx, c)
			if err != nil {
				return err
			}
			switch {
			case res.Err != "":
				a.rep.Failed++
			case res.Stale:
				a.rep.Left++
			default:
				a.rep.Changed++
			}
			a.rep.Results = append(a.rep.Results, res)
			if a.opts.Each != nil {
				a.opts.Each()
			}
		}
	}
	// A parent after the studios under it.
	for _, x := range slices.Backward(a.plan.Deletes) {
		if ctx.Err() != nil {
			return ErrInterrupted
		}
		if err := a.delete(ctx, x); err != nil {
			return err
		}
	}
	return nil
}

// logged makes one write, in the log before it is sent and marked after. Once
// begun it is finished, whatever becomes of ctx.
func (a *applier) logged(ctx context.Context, kind, target, from, to string, send func(context.Context) (string, error)) error {
	ctx = context.WithoutCancel(ctx)
	if a.rep.RunID == 0 {
		run := RunKind
		if a.opts.Undo {
			run = "undo"
		}
		id, err := a.Ledger.BeginRun(ctx, run, "")
		if err != nil {
			return err
		}
		a.rep.RunID = id
	}
	if a.opts.Undo {
		kind = undoes + kind
	}
	id, err := a.Ledger.AppendMutation(ctx, ledger.Mutation{RunID: a.rep.RunID, Kind: kind, Target: target, From: from, To: to})
	if err != nil {
		return err
	}
	target, err = send(ctx)
	if target != "" {
		err = errors.Join(err, a.Ledger.NameMutation(ctx, id, target))
	}
	if err != nil {
		_ = a.Ledger.MarkMutation(ctx, id, false, err.Error())
		return &sendError{err}
	}
	return a.Ledger.MarkMutation(ctx, id, true, "")
}

// sendError is a write the server refused; the run goes on.
type sendError struct{ error }

func (e *sendError) Unwrap() error { return e.error }

func asText(f catalog.Fields) string {
	b, _ := json.Marshal(f)
	return string(b)
}

// read is an entry as it is now.
func (d Deps) read(ctx context.Context, kind catalog.Kind, id string) (catalog.Entry, bool, error) {
	if kind != catalog.Video {
		return d.Lib.Entry(ctx, kind, id)
	}
	sc, found, err := d.Client.FindScene(ctx, id)
	if err != nil || !found {
		return catalog.Entry{}, false, err
	}
	return catalog.OfScene(sc), true, nil
}

func (a *applier) change(ctx context.Context, c *Change) (Result, error) {
	res := Result{Kind: c.Kind, ID: c.ID, Title: c.Title}
	failed := func(err error) (Result, error) {
		var s *sendError
		if err != nil && !errors.As(err, &s) {
			return res, err
		}
		res.Err = err.Error()
		return res, nil
	}
	now, found, err := a.read(ctx, c.Kind, c.ID)
	if err != nil {
		res.Err = err.Error()
		return res, nil
	}
	if !found || !agrees(now, c.From) {
		res.Stale = true
		return res, nil
	}
	to, err := a.real(ctx, c.To)
	if err != nil {
		return failed(err)
	}
	if len(to.Text)+len(to.Lists) > 0 {
		err := a.logged(ctx, didChange, c.Target(), asText(c.From), asText(to), func(ctx context.Context) (string, error) {
			if c.Kind == catalog.Video {
				return "", catalog.ChangeScene(ctx, a.Client, c.ID, to)
			}
			return "", a.Lib.Change(ctx, c.Kind, c.ID, to)
		})
		if err != nil {
			return failed(err)
		}
	}
	ctx = context.WithoutCancel(ctx)
	if c.pictureAt != "" {
		// The picture comes from elsewhere, and its absence is no reason to
		// call the rest a failure.
		if err := a.logged(ctx, didChange+":picture", c.Target(), "", c.picture.Picture, func(ctx context.Context) (string, error) {
			return "", a.Lib.Picture(ctx, c.Kind, c.ID, c.pictureAt, c.picture)
		}); err != nil {
			var s *sendError
			if !errors.As(err, &s) {
				return res, err
			}
			res.Notes = append(res.Notes, "no picture: "+err.Error())
		}
	}
	if c.Kind == catalog.Video {
		sc, found, err := a.Client.FindScene(ctx, c.ID)
		if err == nil && found {
			err = a.Ledger.UpsertScenes(ctx, a.rep.RunID, []stash.Scene{*sc})
		}
		if err != nil {
			res.Notes = append(res.Notes, `done, but the ledger does not have it yet: run "custodian sync"`)
		}
	}
	for i := range c.bases {
		c.bases[i].Base = a.named(c.bases[i].Base)
	}
	return res, a.Ledger.PutBases(ctx, c.bases)
}

// agrees reports whether an entry still has the values a change starts from.
func agrees(now catalog.Entry, from catalog.Fields) bool {
	for f, v := range from.Text {
		if !sameText(now.Text[f], v) {
			return false
		}
	}
	for f, l := range from.Lists {
		if !sameList(f, now.Lists[f], l) {
			return false
		}
	}
	return true
}

func sameList(f string, a, b []catalog.Item) bool {
	return !slices.ContainsFunc(a, func(i catalog.Item) bool { return !in(f, b, i) }) &&
		!slices.ContainsFunc(b, func(i catalog.Item) bool { return !in(f, a, i) })
}

// real makes what a change needs and the library does not have.
func (a *applier) real(ctx context.Context, f catalog.Fields) (catalog.Fields, error) {
	out := catalog.Fields{Text: f.Text, Lists: map[string][]catalog.Item{}}
	for name, l := range f.Lists {
		l = slices.Clone(l)
		for i := range l {
			n := a.plan.unmade(l[i].Local)
			if n == nil {
				continue
			}
			if err := a.make(ctx, n); err != nil {
				return f, err
			}
			l[i].Local = n.made
		}
		out.Lists[name] = l
	}
	return out, nil
}

func (p *Plan) unmade(local string) *New {
	s, ok := strings.CutPrefix(local, unmade)
	i, err := strconv.Atoi(s)
	if !ok || err != nil || i >= len(p.New) {
		return nil
	}
	return p.New[i]
}

func (a *applier) make(ctx context.Context, n *New) error {
	if n.made != "" {
		return nil
	}
	e := n.Entry
	f, err := a.real(ctx, e.Fields)
	if err != nil {
		return err
	}
	e.Fields = f
	err = a.logged(ctx, didMake, string(n.Kind)+" "+strconv.Quote(n.Name()), n.Endpoint+" "+n.ID, n.Name(), func(ctx context.Context) (string, error) {
		id, err := a.Lib.Make(ctx, n.Kind, n.Endpoint, e)
		if id == "" {
			if err == nil {
				err = errors.New("the server gave no id")
			}
			return "", fmt.Errorf("making the %s %s: %w", n.Kind, n.Name(), err)
		}
		n.made = id
		a.rep.Made++
		if err != nil {
			a.rep.Results = append(a.rep.Results, Result{Kind: n.Kind, ID: id, Title: n.Name(), Notes: []string{"made, but not complete: " + err.Error()}})
		}
		return string(n.Kind) + " " + id, nil
	})
	return err
}

// named is a base with the ids of what was made meanwhile.
func (a *applier) named(base string) string {
	var f catalog.Fields
	if json.Unmarshal([]byte(base), &f) != nil {
		return base
	}
	for _, l := range f.Lists {
		for i := range l {
			if n := a.plan.unmade(l[i].Local); n != nil {
				l[i].Local = n.made
			}
		}
	}
	return asText(f)
}

func (a *applier) delete(ctx context.Context, x Delete) error {
	res := Result{Kind: x.Kind, ID: x.ID, Title: x.Name}
	e, found, err := a.Lib.Entry(ctx, x.Kind, x.ID)
	switch {
	case err != nil:
		res.Err = err.Error()
	case !found:
		return nil
	case e.Used > 0:
		res.Notes = []string{"something uses it, or you marked it: it stays"}
	default:
		err := a.logged(ctx, didMake, string(x.Kind)+" "+x.ID, x.Name, "", func(ctx context.Context) (string, error) {
			return "", a.Lib.Delete(ctx, x.Kind, x.ID)
		})
		var s *sendError
		if err != nil && !errors.As(err, &s) {
			return err
		}
		if err != nil {
			res.Err = err.Error()
		}
	}
	switch {
	case res.Err != "":
		a.rep.Failed++
	case res.Notes != nil:
		a.rep.Left++
	default:
		a.rep.Deleted++
	}
	a.rep.Results = append(a.rep.Results, res)
	return nil
}
