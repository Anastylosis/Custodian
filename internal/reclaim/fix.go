package reclaim

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	"github.com/Anastylosis/Custodian/internal/audit"
	"github.com/Anastylosis/Custodian/internal/ledger"
	"github.com/Anastylosis/Custodian/internal/server"
	stash "github.com/Anastylosis/stash-go"
)

// FixRun is the kind of a run that fixed findings of the audit.
const FixRun = "audit-fix"

// SceneFix is all that is to be fixed on one scene.
type SceneFix struct {
	ID, Title, Path string
	Seen            *ledger.AuditScene
	Add, Remove     []ledger.AuditPerson
	Studio          *audit.House
	Unlink          []ledger.StashIDRef
	// Left says what is not done, and why.
	Left []string
}

func (f SceneFix) empty() bool {
	return len(f.Add)+len(f.Remove)+len(f.Unlink) == 0 && f.Studio == nil
}

// PlanFixes gathers findings by scene. Doubtful ones are left out for a scene
// that is not among named.
func PlanFixes(findings []audit.Finding, named []string) []SceneFix {
	var out []SceneFix
	at := map[string]int{}
	for _, f := range findings {
		if f.Fix == nil || len(named) > 0 && !slices.Contains(named, f.ID) {
			continue
		}
		i, ok := at[f.ID]
		if !ok {
			i = len(out)
			at[f.ID] = i
			out = append(out, SceneFix{ID: f.ID, Title: f.Title, Path: f.Path, Seen: f.Fix.Seen})
		}
		sf := &out[i]
		if f.Fix.Not != "" {
			sf.Left = append(sf.Left, f.Check+": "+f.Fix.Not)
		}
		if f.Fix.Empty() {
			continue
		}
		if f.Fix.Doubt != "" && !slices.Contains(named, f.ID) {
			sf.Left = append(sf.Left, fmt.Sprintf("%s: %s; name the id %s to do it", f.Check, f.Fix.Doubt, f.ID))
			continue
		}
		sf.Add = append(sf.Add, f.Fix.Add...)
		sf.Remove = append(sf.Remove, f.Fix.Remove...)
		sf.Unlink = append(sf.Unlink, f.Fix.Unlink...)
		if f.Fix.Studio != nil {
			sf.Studio = f.Fix.Studio
		}
	}
	return out
}

// FixOptions is how Fix and UndoFix run.
type FixOptions struct {
	Commit bool
	// Approved limits the run to scenes a person has seen in a dry run, each
	// only if it would still be changed in the same way: FixedScene.Plan there,
	// by scene id. nil limits nothing.
	Approved map[string]string
	// Each is called after every scene.
	Each func()
}

// FixedScene is what happened to one scene, or would.
type FixedScene struct {
	ID, Title, Path string
	Edits           []FieldEdit
	// Left says what was not done, and why.
	Left []string
	Err  string
	// Plan stands for the change, "" for none.
	Plan string
	// Changed: an approved change is no longer what it was, and was not made.
	Changed bool
}

// FixReport is what a run did, or would.
type FixReport struct {
	DryRun bool
	RunID  int64
	Scenes []FixedScene
}

// Counts is how many scenes were changed, left alone, and failed.
func (r FixReport) Counts() (changed, left, failed int) {
	for _, s := range r.Scenes {
		switch {
		case s.Err != "":
			failed++
		case len(s.Edits) > 0:
			changed++
		default:
			left++
		}
	}
	return changed, left, failed
}

func (r FixReport) summary() string {
	changed, left, failed := r.Counts()
	return fmt.Sprintf("%d changed, %d left alone, %d failed", changed, left, failed)
}

// fixState is the fields of a scene a fix touches. A list that is there and
// empty is not the same as one that is not touched.
type fixState struct {
	Performers *[]string        `json:"performer_ids,omitempty"`
	Studio     *string          `json:"studio_id,omitempty"`
	StashIDs   *[]stash.StashID `json:"stash_ids,omitempty"`
}

func studioOf(sc *stash.Scene) string {
	if sc.Studio == nil {
		return ""
	}
	return sc.Studio.ID
}

// write sends the state's fields; an empty one has to be cleared.
func (s fixState) write(ctx context.Context, client server.Server, id string) error {
	u, set := stash.SceneUpdate{ID: id}, false
	var empty []string
	if s.Performers != nil {
		if len(*s.Performers) == 0 {
			empty = append(empty, "performer_ids")
		} else {
			u.PerformerIDs, set = *s.Performers, true
		}
	}
	if s.Studio != nil {
		if *s.Studio == "" {
			empty = append(empty, "studio_id")
		} else {
			u.StudioID, set = s.Studio, true
		}
	}
	if s.StashIDs != nil {
		if len(*s.StashIDs) == 0 {
			empty = append(empty, "stash_ids")
		} else {
			u.StashIDs, set = *s.StashIDs, true
		}
	}
	if set {
		if err := client.UpdateScene(ctx, u); err != nil {
			return err
		}
	}
	if len(empty) > 0 {
		return client.ClearSceneFields(ctx, id, empty...)
	}
	return nil
}

// edits says what changes from one state to another, by name where known.
func (s fixState) edits(to fixState, names labels) []FieldEdit {
	var out []FieldEdit
	list := func(field string, a, b []string) {
		if e := (FieldEdit{Field: field, Added: without(b, a), Removed: without(a, b)}); len(e.Added)+len(e.Removed) > 0 {
			out = append(out, e)
		}
	}
	if s.Performers != nil && to.Performers != nil {
		people := func(ids []string) (l []string) {
			for _, id := range ids {
				l = append(l, names.of("performer_ids", id))
			}
			return l
		}
		list("performers", people(*s.Performers), people(*to.Performers))
	}
	if s.Studio != nil && to.Studio != nil && *s.Studio != *to.Studio {
		of := func(id string) string {
			if id == "" {
				return "none"
			}
			return names.of("studio_id", id)
		}
		out = append(out, FieldEdit{Field: "studio", From: of(*s.Studio), To: of(*to.Studio)})
	}
	if s.StashIDs != nil && to.StashIDs != nil {
		links := func(ids []stash.StashID) (l []string) {
			for _, id := range ids {
				l = append(l, id.Endpoint+" "+id.ID)
			}
			return l
		}
		list("links", links(*s.StashIDs), links(*to.StashIDs))
	}
	return out
}

func (s fixState) json() string {
	b, _ := json.Marshal(s)
	return string(b)
}

// states are the scene's fields as they are and as the fix leaves them. stale
// says what is no longer what the audit saw.
func (f SceneFix) states(sc *stash.Scene) (from, to fixState, stale string) {
	if len(f.Add)+len(f.Remove) > 0 {
		now := performerIDsOf(sc.Performers)
		var seen []string
		for _, p := range f.Seen.Performers {
			seen = append(seen, p.ID)
		}
		if !sameSet(now, seen) {
			return from, to, "performers"
		}
		after := slices.DeleteFunc(slices.Clone(now), func(id string) bool {
			return slices.ContainsFunc(f.Remove, func(p ledger.AuditPerson) bool { return p.ID == id })
		})
		for _, p := range f.Add {
			if !slices.Contains(after, p.ID) {
				after = append(after, p.ID)
			}
		}
		now = append([]string{}, now...)
		after = append([]string{}, after...)
		from.Performers, to.Performers = &now, &after
	}
	if f.Studio != nil {
		now := studioOf(sc)
		if now != f.Seen.StudioID {
			return from, to, "studio"
		}
		from.Studio, to.Studio = &now, &f.Studio.ID
	}
	if len(f.Unlink) > 0 {
		now := append([]stash.StashID{}, sc.StashIDs...)
		after := []stash.StashID{}
		for _, id := range now {
			if !slices.Contains(f.Unlink, ledger.StashIDRef{Endpoint: id.Endpoint, StashID: id.ID}) {
				after = append(after, id)
			}
		}
		if len(now)-len(after) != len(f.Unlink) {
			return from, to, "links"
		}
		from.StashIDs, to.StashIDs = &now, &after
	}
	return from, to, ""
}

// fixer writes scenes one by one, for Fix and for UndoFix.
type fixer struct {
	client    server.Server
	l         *ledger.Ledger
	opts      FixOptions
	kind, run string
	rep       FixReport
}

// change makes one change, or says what it would be.
func (x *fixer) change(ctx context.Context, fs *FixedScene, from, to fixState, names labels) error {
	fs.Edits = from.edits(to, names)
	if len(fs.Edits) == 0 {
		return nil
	}
	fs.Plan = from.json() + " " + to.json()
	if x.opts.Approved != nil && x.opts.Approved[fs.ID] != fs.Plan {
		fs.Edits, fs.Plan, fs.Changed = nil, "", true
		fs.Left = append(fs.Left, "it is not what the preview showed any more; preview it again")
		return nil
	}
	if !x.opts.Commit {
		return nil
	}
	m := ledger.Mutation{Kind: x.kind, Target: "scene " + fs.ID, From: from.json(), To: to.json()}
	if err := interruptedBefore(ctx, m); err != nil {
		fs.Edits = nil
		return err
	}
	if x.rep.RunID == 0 {
		id, err := x.l.BeginRun(ctx, x.run, "")
		if err != nil {
			return err
		}
		x.rep.RunID = id
	}
	m.RunID = x.rep.RunID
	if err := sendLogged(ctx, x.l, m, func(ctx context.Context) error { return to.write(ctx, x.client, fs.ID) }); err != nil {
		fs.Err = err.Error()
		return nil
	}
	// The next audit reads the ledger.
	ctx = context.WithoutCancel(ctx)
	sc, found, err := x.client.FindScene(ctx, fs.ID)
	if err == nil && found {
		err = x.l.UpsertScenes(ctx, x.rep.RunID, []stash.Scene{*sc})
	}
	if err != nil {
		fs.Left = append(fs.Left, `done, but the ledger does not have it yet: run "custodian sync"`)
	}
	return nil
}

// each runs do over the scenes it is given and closes the run.
func (x *fixer) each(ctx context.Context, n int, do func(i int) (FixedScene, error)) (FixReport, error) {
	x.rep.DryRun = !x.opts.Commit
	var failed error
	for i := range n {
		if failed = ctx.Err(); failed != nil {
			break
		}
		var fs FixedScene
		if fs, failed = do(i); failed != nil {
			break
		}
		x.rep.Scenes = append(x.rep.Scenes, fs)
		if x.opts.Each != nil {
			x.opts.Each()
		}
	}
	if ctx.Err() != nil {
		failed = interruptedRun(ctx, x.kind)
	}
	if x.rep.RunID != 0 {
		if err := x.l.FinishRun(context.WithoutCancel(ctx), x.rep.RunID, ledger.RunSummary{Notes: x.rep.summary()}); failed == nil {
			failed = err
		}
	}
	return x.rep, failed
}

// Fix makes the library agree with the other side of the audit's findings. A
// scene that changed since the audit read it is left alone.
func Fix(ctx context.Context, client server.Server, l *ledger.Ledger, fixes []SceneFix, opts FixOptions) (FixReport, error) {
	if opts.Approved != nil {
		fixes = slices.DeleteFunc(slices.Clone(fixes), func(f SceneFix) bool { return opts.Approved[f.ID] == "" })
	}
	x := &fixer{client: client, l: l, opts: opts, kind: "fix", run: FixRun}
	return x.each(ctx, len(fixes), func(i int) (FixedScene, error) {
		f := fixes[i]
		fs := FixedScene{ID: f.ID, Title: f.Title, Path: f.Path, Left: slices.Clone(f.Left)}
		if f.empty() {
			return fs, nil
		}
		sc, found, err := client.FindScene(ctx, f.ID)
		if err != nil {
			fs.Err = err.Error()
			return fs, nil
		}
		if !found {
			fs.Left = append(fs.Left, "it is gone from the media server")
			return fs, nil
		}
		from, to, stale := f.states(sc)
		if stale != "" {
			fs.Changed = opts.Approved != nil
			fs.Left = append(fs.Left, fmt.Sprintf(`its %s changed since the last sync; run "custodian sync" and look again`, stale))
			return fs, nil
		}
		names := labelsOf(sc)
		for _, p := range f.Add {
			names["performer_ids"+p.ID] = p.Name
		}
		if f.Studio != nil {
			names["studio_id"+f.Studio.ID] = f.Studio.Name
		}
		return fs, x.change(ctx, &fs, from, to, names)
	})
}

// UndoFix puts back what a run of Fix changed. A field someone has changed
// since stays as it is.
func UndoFix(ctx context.Context, client server.Server, l *ledger.Ledger, runID int64, opts FixOptions) (FixReport, error) {
	rows, err := l.MutationsByRun(ctx, runID)
	if err != nil {
		return FixReport{}, err
	}
	rows = slices.DeleteFunc(rows, func(m ledger.Mutation) bool { return m.Kind != "fix" })
	x := &fixer{client: client, l: l, opts: opts, kind: "undo:fix", run: "undo"}
	return x.each(ctx, len(rows), func(i int) (FixedScene, error) {
		m := rows[i]
		fs := FixedScene{ID: strings.TrimPrefix(m.Target, "scene ")}
		var before, after fixState
		for s, text := range map[*fixState]string{&before: m.From, &after: m.To} {
			if err := json.Unmarshal([]byte(text), s); err != nil {
				return fs, fmt.Errorf("reclaim: what was written to %s cannot be read from the log: %w", m.Target, err)
			}
		}
		sc, found, err := client.FindScene(ctx, fs.ID)
		if err != nil {
			fs.Err = err.Error()
			return fs, nil
		}
		if !found {
			fs.Left = append(fs.Left, "it is gone from the media server")
			return fs, nil
		}
		fs.Title = sc.Title
		if len(sc.Files) > 0 {
			fs.Path = sc.Files[0].Path
		}
		from, to, notes := restoring(sc, before, after)
		fs.Left = notes
		return fs, x.change(ctx, &fs, from, to, labelsOf(sc))
	})
}

// restoring is the scene's fields as they are and as before the fix, without
// those that are neither what the fix left nor what it found.
func restoring(sc *stash.Scene, before, after fixState) (from, to fixState, notes []string) {
	judge := func(field string, asLeft, asFound bool, put func()) {
		switch {
		case asFound:
			notes = append(notes, "its "+field+" are as they were before")
		case !asLeft:
			notes = append(notes, "its "+field+" changed since the fix, and stay as they are")
		default:
			put()
		}
	}
	if before.Performers != nil && after.Performers != nil {
		now := append([]string{}, performerIDsOf(sc.Performers)...)
		judge("performers", sameSet(now, *after.Performers), sameSet(now, *before.Performers), func() { from.Performers, to.Performers = &now, before.Performers })
	}
	if before.Studio != nil && after.Studio != nil {
		now := studioOf(sc)
		judge("studio", now == *after.Studio, now == *before.Studio, func() { from.Studio, to.Studio = &now, before.Studio })
	}
	if before.StashIDs != nil && after.StashIDs != nil {
		now := append([]stash.StashID{}, sc.StashIDs...)
		judge("links", sameStashIDs(now, *after.StashIDs), sameStashIDs(now, *before.StashIDs), func() { from.StashIDs, to.StashIDs = &now, before.StashIDs })
	}
	return from, to, notes
}

// String is the report as the command prints it.
func (r FixReport) String() string {
	var b strings.Builder
	for _, s := range r.Scenes {
		b.WriteString("  " + strings.TrimSpace(s.ID+"  "+s.Title) + "\n")
		if s.Path != "" {
			b.WriteString("      " + s.Path + "\n")
		}
		for _, e := range s.Edits {
			for _, v := range e.Removed {
				fmt.Fprintf(&b, "      %s: - %s\n", e.Field, v)
			}
			for _, v := range e.Added {
				fmt.Fprintf(&b, "      %s: + %s\n", e.Field, v)
			}
			if e.From != e.To {
				fmt.Fprintf(&b, "      %s: %s → %s\n", e.Field, e.From, e.To)
			}
		}
		for _, n := range s.Left {
			fmt.Fprintf(&b, "      left: %s\n", n)
		}
		if s.Err != "" {
			fmt.Fprintf(&b, "      FAILED: %s\n", s.Err)
		}
	}
	changed, left, failed := r.Counts()
	verb := "changed"
	if r.DryRun {
		verb = "would change"
	}
	fmt.Fprintf(&b, "\n%s: %d, left alone: %d, failed: %d\n", verb, changed, left, failed)
	return b.String()
}
