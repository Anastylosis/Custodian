package refresh

import (
	"cmp"
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	"github.com/Anastylosis/Custodian/internal/catalog"
	"github.com/Anastylosis/Custodian/internal/gender"
	"github.com/Anastylosis/Custodian/internal/ledger"
)

// Key names an answer: whose it is, and from which stash-box.
type Key struct {
	Kind         catalog.Kind
	ID, Endpoint string
}

// Answer is what a stash-box said about an entry, and the base: what it said
// when the library last agreed.
type Answer struct {
	EntryID string
	// AskedAt is empty for one that is not to be gone by.
	AskedAt string
	Found   bool
	Entry   catalog.Entry
	// Agreed: there is a base.
	Agreed bool
	Base   catalog.Fields
}

// World is all a plan goes by.
type World struct {
	// Items is the library. Videos can be some of them; the others are all.
	Items   map[catalog.Kind][]catalog.Entry
	Answers map[Key]Answer
	// Sources are the stash-boxes to go by. A field comes from the first that
	// has one.
	Sources []string
	// What to keep in step, of All; Overwrite is where the box is right
	// whatever the library says.
	What, Overwrite []string
	// Create is what to make when it is missing, of Creatable.
	Create   []string
	Genders  gender.Filter
	SkipTags []string
	// MostAsked is how many entries Ask asks about at most, 0 for all, and
	// Asked what it was told.
	MostAsked int
	Asked     []ledger.BoxAnswer
}

// Edit is one field of a change, in names.
type Edit struct {
	Field   string   `json:"field"`
	From    string   `json:"from,omitempty"`
	To      string   `json:"to,omitempty"`
	Added   []string `json:"added,omitempty"`
	Removed []string `json:"removed,omitempty"`
}

// Change is what is to be done to one entry, and what is not.
type Change struct {
	Kind            catalog.Kind
	ID, Title, Path string
	From, To        catalog.Fields
	Edits           []Edit
	// Differ are the fields where the library has something else than the box
	// and keeps it: From is the library's. Both is set when the box changed
	// too since they last agreed.
	Differ []Difference
	// Left says what else was not done, and why.
	Left []string

	pictureAt string
	picture   catalog.Entry
	bases     []ledger.BoxAnswer
}

// Difference is a field that stays as the library has it.
type Difference struct {
	Edit
	Both bool `json:"both_changed"`
}

// Acts reports whether the change changes anything.
func (c *Change) Acts() bool { return len(c.Edits) > 0 }

// Target names what is changed, as the mutation log does.
func (c *Change) Target() string { return string(c.Kind) + " " + c.ID }

// New is a performer, studio or tag to be made.
type New struct {
	Kind     catalog.Kind
	Endpoint string
	catalog.Entry
	// For is how many changes ask for it.
	For int
	// asked: the box was asked for its details.
	asked bool
	made  string
}

// Count is how a kind fared.
type Count struct {
	// Linked to one of the stash-boxes; Answered of those.
	Linked   int `json:"linked"`
	Answered int `json:"answered"`
	// Gone: the box no longer has the entry.
	Gone int `json:"gone"`
	// LeftOut are performers left out by their gender.
	LeftOut int `json:"left_out_by_gender"`
	// First are those looked at for the first time.
	First int `json:"first_time"`
}

// Plan is what is to be done.
type Plan struct {
	Counts  map[catalog.Kind]*Count
	Changes []*Change
	New     []*New
	// KeptOff counts what the box lists and someone took off in the library;
	// SkippedPeople those not added because of their gender.
	KeptOff, SkippedPeople int
	// Deletes are entries an undone run made.
	Deletes []Delete

	settled []ledger.BoxAnswer
}

// Delete is an entry to remove, if nothing uses it.
type Delete struct {
	Kind     catalog.Kind
	ID, Name string
}

type box struct {
	endpoint string
	Answer
	base catalog.Fields // the next one
}

type planner struct {
	World
	*resolver
	plan Plan
	skip map[string]bool
}

// Make plans what it takes to bring the library in step.
func Make(w World) *Plan {
	p := &planner{World: w, resolver: newResolver(w), skip: map[string]bool{}}
	p.plan.Counts = map[catalog.Kind]*Count{}
	for _, t := range w.SkipTags {
		p.skip[fold(t)] = true
	}
	for _, kind := range Kinds {
		if !Covers(w.What, kind) {
			continue
		}
		p.plan.Counts[kind] = &Count{}
		for _, e := range w.Items[kind] {
			p.entry(e)
		}
	}
	return &p.plan
}

func (p *planner) entry(e catalog.Entry) {
	n := p.plan.Counts[e.Kind]
	c := &Change{Kind: e.Kind, ID: e.ID, Title: e.Name(), Path: e.Path, From: catalog.NewFields(), To: catalog.NewFields()}
	var boxes []*box
	linked, unasked, first := false, false, true
	for _, s := range p.Sources {
		id := e.Link(s)
		if id == "" {
			continue
		}
		linked = true
		a, ok := p.Answers[Key{e.Kind, e.ID, s}]
		switch {
		case !ok || a.EntryID != id || a.AskedAt == "":
			unasked = true
		case !a.Found:
			c.Left = append(c.Left, "its entry is gone from "+s)
			n.Gone++
		default:
			first = first && !a.Agreed
			b := &box{endpoint: s, Answer: a, base: catalog.NewFields()}
			for k, v := range a.Base.Text {
				b.base.Text[k] = v
			}
			for k, v := range a.Base.Lists {
				b.base.Lists[k] = v
			}
			boxes = append(boxes, b)
		}
	}
	if !linked {
		return
	}
	if e.Kind == catalog.Performer && !p.Genders.Allows(genderOf(e, boxes)) {
		n.LeftOut++
		return
	}
	n.Linked++
	if unasked {
		return
	}
	n.Answered++
	if first && len(boxes) > 0 {
		n.First++
	}
	for _, f := range textFields[e.Kind] {
		if wants(p.What, e.Kind, f) {
			p.text(c, e, boxes, f)
		}
	}
	for _, f := range listFields[e.Kind] {
		if !wants(p.What, e.Kind, f) {
			continue
		}
		if single(f) {
			p.one(c, e, boxes, f)
		} else {
			p.list(c, e, boxes, f)
		}
	}
	if e.Kind != catalog.Video && e.Picture == "" {
		for _, b := range boxes {
			if b.Entry.Picture != "" {
				c.pictureAt, c.picture = b.endpoint, b.Entry
				c.picture.ID = b.EntryID
				c.Edits = append(c.Edits, Edit{Field: "picture", From: "none", To: "the one on " + b.endpoint})
				break
			}
		}
	}
	for _, b := range boxes {
		text, _ := json.Marshal(b.base)
		c.bases = append(c.bases, ledger.BoxAnswer{Kind: string(e.Kind), ID: e.ID, Endpoint: b.endpoint, EntryID: b.EntryID, Base: string(text)})
	}
	if !c.Acts() {
		p.plan.settled = append(p.plan.settled, c.bases...)
	}
	if c.Acts() || len(c.Differ)+len(c.Left) > 0 {
		p.plan.Changes = append(p.plan.Changes, c)
	}
}

// genderOf is what a box says, else the library.
func genderOf(e catalog.Entry, boxes []*box) string {
	for _, b := range boxes {
		if g := b.Entry.Text["gender"]; g != "" {
			return g
		}
	}
	return e.Text["gender"]
}

func (p *planner) text(c *Change, e catalog.Entry, boxes []*box, f string) {
	i := slices.IndexFunc(boxes, func(b *box) bool { return b.Entry.Text[f] != "" })
	cur, known := e.Text[f]
	if i < 0 || !known {
		return
	}
	b := boxes[i]
	now := b.Entry.Text[f]
	was, agreed := b.Base.Text[f]
	set := false
	switch {
	case sameText(cur, now):
	case wants(p.Overwrite, e.Kind, f), !agreed && cur == "", agreed && sameText(cur, was):
		set = true
	case !agreed:
		c.Differ = append(c.Differ, Difference{Edit{Field: f, From: cur, To: now}, false})
	case !sameText(was, now):
		c.Differ = append(c.Differ, Difference{Edit{Field: f, From: cur, To: now}, true})
	default:
		c.Differ = append(c.Differ, Difference{Edit{Field: f, From: cur, To: now}, false})
	}
	if set && f == "name" {
		if other := p.clash(e.Kind, e.ID, now); other != "" {
			c.Left = append(c.Left, fmt.Sprintf("it is now called %s, and the library has another %s by that name: %s", now, e.Kind, other))
			return
		}
	}
	b.base.Text[f] = now
	if set {
		c.From.Text[f], c.To.Text[f] = cur, now
		c.Edits = append(c.Edits, Edit{Field: f, From: cur, To: now})
	}
}

// want is the library's id for an item of a box, or one to be made.
func (p *planner) want(c *Change, kind catalog.Kind, endpoint string, i catalog.Item) (string, bool) {
	id, why := p.find(kind, endpoint, i)
	if id != "" {
		return id, true
	}
	if why == "" && !slices.Contains(p.Create, string(kind)+"s") {
		why = fmt.Sprintf("the %s %s is not in the library", kind, i.Name)
	}
	if why != "" {
		c.Left = append(c.Left, why)
		return "", false
	}
	return p.plan.toMake(kind, endpoint, i), true
}

const unmade = "+"

// toMake notes an entry to be made and returns what stands for its id until
// it is.
func (p *Plan) toMake(kind catalog.Kind, endpoint string, i catalog.Item) string {
	for n, m := range p.New {
		if m.Kind == kind && fold(m.Name()) == fold(i.Name) && (m.Endpoint != endpoint || m.ID == i.ID || m.ID == "" || i.ID == "") {
			m.For++
			return fmt.Sprint(unmade, n)
		}
	}
	e := catalog.Entry{Kind: kind, ID: i.ID, Fields: catalog.NewFields()}
	e.Put("name", i.Name)
	if kind == catalog.Performer && i.Gender != "" {
		e.Put("gender", gender.Of(i.Gender))
	}
	p.New = append(p.New, &New{Kind: kind, Endpoint: endpoint, Entry: e, For: 1})
	return fmt.Sprint(unmade, len(p.New)-1)
}

func ofBox(boxes []*box, f string) *box {
	i := slices.IndexFunc(boxes, func(b *box) bool { return len(b.Entry.Lists[f]) > 0 })
	if i < 0 {
		return nil
	}
	return boxes[i]
}

// one keeps a list of at most one: a video's studio, a studio's parent.
func (p *planner) one(c *Change, e catalog.Entry, boxes []*box, f string) {
	b := ofBox(boxes, f)
	cur, known := e.Lists[f]
	if b == nil || !known {
		return
	}
	kind, now := holds(f), b.Entry.Lists[f][0]
	was, agreed := b.Base.Lists[f]
	id, why := p.find(kind, b.endpoint, now)
	if why != "" {
		c.Left = append(c.Left, why)
		return
	}
	if kind == e.Kind && id == e.ID {
		return
	}
	now.Local = id
	have := catalog.Item{}
	if len(cur) > 0 {
		have = cur[0]
	}
	theirs := len(was) > 0 && same(was[0], now)
	set := false
	switch {
	case id != "" && have.Local == id:
	case wants(p.Overwrite, e.Kind, f), !agreed && have.Local == "", agreed && !theirs && len(was) > 0 && was[0].Local == have.Local, agreed && len(was) == 0 && have.Local == "":
		set = true
	default:
		c.Differ = append(c.Differ, Difference{Edit{Field: f, From: have.Name, To: now.Name}, agreed && !theirs})
	}
	if set && id == "" {
		var ok bool
		if now.Local, ok = p.want(c, kind, b.endpoint, now); !ok {
			return
		}
	}
	b.base.Lists[f] = []catalog.Item{now}
	if set {
		c.From.Lists[f], c.To.Lists[f] = cur, []catalog.Item{now}
		c.Edits = append(c.Edits, Edit{Field: f, From: have.Name, To: now.Name})
	}
}

// same compares two items of one box: by its id, by the library's, by name.
func same(a, b catalog.Item) bool {
	switch {
	case a.ID != "" && b.ID != "":
		return a.ID == b.ID
	case a.Local != "" && b.Local != "":
		return a.Local == b.Local
	}
	return fold(a.Name) == fold(b.Name)
}

// left reports whether an item is not to be dealt with at all.
func (p *planner) left(f string, i catalog.Item) bool {
	switch f {
	case "tags":
		return p.skip[fold(i.Name)]
	case "performers":
		g := i.Gender
		if gender.Of(g) == gender.Unknown {
			g = p.byID[catalog.Performer][i.Local].Text["gender"]
		}
		return !p.Genders.Allows(g)
	}
	return false
}

func (p *planner) list(c *Change, e catalog.Entry, boxes []*box, f string) {
	cur, known := e.Lists[f]
	if !known {
		return
	}
	// An entry cannot have its own name as an alias.
	name, renamed := c.To.Text["name"]
	if !renamed {
		name = e.Name()
	}
	own := func(i catalog.Item) bool { return f == "aliases" && fold(i.Name) == fold(name) }
	after := slices.Clone(cur)
	if renamed {
		after = slices.DeleteFunc(after, own)
	}

	kind := holds(f)
	is := func(a, b catalog.Item) bool {
		if kind == "" {
			return word(f, a.Name) == word(f, b.Name)
		}
		return a.Local != "" && a.Local == b.Local
	}
	has := func(l []catalog.Item, i catalog.Item) bool {
		return slices.ContainsFunc(l, func(x catalog.Item) bool { return is(x, i) })
	}
	// theirs is a box's list with the library's ids.
	theirs := func(b *box) []catalog.Item {
		out := slices.Clone(b.Entry.Lists[f])
		for n, i := range out {
			if kind != "" {
				out[n].Local, _ = p.find(kind, b.endpoint, i)
			}
		}
		return out
	}

	if b := ofBox(boxes, f); b != nil {
		listed := theirs(b)
		was := b.Base.Lists[f]
		before := func(i catalog.Item) bool {
			return slices.ContainsFunc(was, func(o catalog.Item) bool {
				if kind == "" {
					return is(o, i)
				}
				return same(o, i)
			})
		}
		win := wants(p.Overwrite, e.Kind, f)
		base := []catalog.Item{}
		for _, i := range listed {
			if own(i) {
				continue
			}
			if p.left(f, i) {
				if f == "performers" && !has(after, i) && !before(i) {
					p.plan.SkippedPeople++
				}
				continue
			}
			switch {
			case has(after, i):
			case before(i) && !win:
				p.plan.KeptOff++
			case f == "aliases" && p.clash(e.Kind, e.ID, i.Name) != "":
				continue
			default:
				if kind != "" && i.Local == "" {
					id, ok := p.want(c, kind, b.endpoint, i)
					if !ok {
						continue
					}
					i.Local = id
				}
				if !has(after, i) {
					after = append(after, i)
				}
			}
			base = append(base, i)
		}
		drop := func(o catalog.Item) bool {
			if p.left(f, o) || slices.ContainsFunc(listed, func(i catalog.Item) bool { return is(i, o) || kind != "" && same(i, o) }) {
				return false
			}
			return !slices.ContainsFunc(boxes, func(x *box) bool { return x != b && has(theirs(x), o) })
		}
		for _, o := range was {
			if p.left(f, o) {
				base = append(base, o)
				continue
			}
			if has(after, o) && drop(o) {
				after = slices.DeleteFunc(after, func(i catalog.Item) bool { return is(i, o) })
			}
		}
		if win {
			after = slices.DeleteFunc(after, func(i catalog.Item) bool { return !has(base, i) && drop(i) })
		}
		b.base.Lists[f] = base
	}

	ed := Edit{Field: f, Added: without(after, cur, has), Removed: without(cur, after, has)}
	if len(ed.Added)+len(ed.Removed) > 0 {
		c.From.Lists[f], c.To.Lists[f] = cur, after
		c.Edits = append(c.Edits, ed)
	}
}

// without names what a has and b does not.
func without(a, b []catalog.Item, has func([]catalog.Item, catalog.Item) bool) (out []string) {
	for _, i := range a {
		if !has(b, i) {
			out = append(out, i.Name)
		}
	}
	return out
}

// Tally adds up the edits of a kind by field.
func (p *Plan) Tally(kind catalog.Kind) (changed int, fields []Tallied) {
	by := map[string]*Tallied{}
	for _, c := range p.Changes {
		if c.Kind != kind || !c.Acts() {
			continue
		}
		changed++
		for _, e := range c.Edits {
			t := by[e.Field]
			if t == nil {
				t = &Tallied{Field: e.Field}
				by[e.Field] = t
			}
			t.Entries++
			t.Added += len(e.Added)
			t.Removed += len(e.Removed)
		}
	}
	for _, t := range by {
		fields = append(fields, *t)
	}
	slices.SortFunc(fields, func(a, b Tallied) int { return cmp.Or(b.Entries-a.Entries, strings.Compare(a.Field, b.Field)) })
	return changed, fields
}

// Tallied is how often a field changes.
type Tallied struct {
	Field                   string
	Entries, Added, Removed int
}

// Acting counts the entries changed.
func (p *Plan) Acting() (n int) {
	for _, c := range p.Changes {
		if c.Acts() {
			n++
		}
	}
	return n + len(p.Deletes)
}
