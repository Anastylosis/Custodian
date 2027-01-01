// Package audit holds what a library says about its scenes against what
// stash-boxes, file names and the files themselves say. It reports
// differences and never says which side is right.
package audit

import (
	"cmp"
	"fmt"
	"math"
	"path"
	"slices"
	"strings"
	"unicode"

	"github.com/Anastylosis/Custodian/internal/evidence"
	"github.com/Anastylosis/Custodian/internal/gender"
	"github.com/Anastylosis/Custodian/internal/ledger"
	"golang.org/x/text/unicode/norm"
)

// The checks, in the order they are reported.
const (
	Damaged          = "damaged"
	Link             = "link"
	Length           = "length"
	Studio           = "studio"
	PerformerExtra   = "performer-extra"
	PerformerMissing = "performer-missing"
	NameSays         = "name-says"
	SamePerson       = "same-person"
	Bare             = "bare"
)

// Check names a check, what it reports and what Fix does about it. ByHand says
// what to do where there is no fix.
type Check struct{ Name, What, Fix, ByHand string }

// Checks lists them all.
var Checks = []Check{
	{Damaged, "files that are cut short, empty, gone or otherwise broken", "", "it needs another copy of the file"},
	{Link, "the stash-box knows the file as another scene than the linked one", "takes the link off", ""},
	{Length, "no file is near the length of the linked scene", "takes the link off", ""},
	{Studio, "another studio than the linked scene has", "sets the linked scene's studio", ""},
	{PerformerExtra, "a performer the linked scene does not list", "takes the performer off", ""},
	{PerformerMissing, "a performer the linked scene lists and the library does not", "adds the performer", ""},
	{NameSays, "the file name holds a known performer the video does not list", "adds the performer", ""},
	{SamePerson, "two performers who look like one person", "", "merge the two on the media server"},
	{Bare, "no title, performers, studio or link", "", "\"custodian identify\" can find out what it is"},
}

// Person is a performer of the library.
type Person struct {
	ID, Name, Disambiguation, Gender string
	Aliases                          []string
	StashIDs                         []ledger.StashIDRef
}

// House is a studio of the library.
type House struct {
	ID, Name, ParentID string
	Aliases            []string
	StashIDs           []ledger.StashIDRef
}

// World is all an audit looks at.
type World struct {
	Scenes  []ledger.AuditScene
	Entries map[string][]ledger.Entry
	Files   map[string][]ledger.FileCheck
	People  []Person
	Studios []House
	// Leaving are scenes about to go as duplicates: nobody will fix them.
	Leaving map[string]bool
	Settled []ledger.AuditOK
	// Genders are the performers worth reporting as missing; leaving men out
	// is a habit of many libraries.
	Genders gender.Filter
	// Only, when not empty, is the checks to run.
	Only []string
	// Performer, when not empty, keeps to scenes listing them, by name.
	Performer string
}

// Finding is one difference.
type Finding struct {
	Check string `json:"check"`
	// ID is the scene's, or "p12+p34" for two performers.
	ID    string `json:"id"`
	Title string `json:"title,omitempty"`
	Path  string `json:"path,omitempty"`
	// Here is what the library says, There what Source says.
	Here   string `json:"here,omitempty"`
	There  string `json:"there,omitempty"`
	Source string `json:"source,omitempty"`
	Note   string `json:"note,omitempty"`

	// Subject and Facts key a settled finding.
	Subject string `json:"-"`
	Facts   string `json:"-"`
	Fix     *Fix   `json:"-"`
}

// Report is what an audit found.
type Report struct {
	Findings []Finding `json:"findings"`
	Scenes   int       `json:"scenes"`
	// Linked scenes have a stash-box link; Answered of them could be held
	// against their entry. Nobody asked about Unasked, and the box had
	// nothing on Silent.
	Linked   int `json:"linked"`
	Answered int `json:"answered"`
	Unasked  int `json:"unasked"`
	Silent   int `json:"silent"`
	// Files is how many files were checked for damage, of AllFiles; Unsure
	// of them the check could not judge.
	Files    int `json:"files_checked"`
	AllFiles int `json:"files"`
	Unsure   int `json:"files_unsure"`
	Settled  int `json:"settled"`
}

type person struct {
	Person
	names []string // folded, the name first
}

type run struct {
	World
	people  map[string]*person
	studios map[string]House
	named   map[string][]*person // by folded name or alias of two words or more
	plain   map[string]int       // how many file names have a word outside any name
	settled map[string]bool
	out     Report
}

func newRun(w World) *run {
	r := &run{World: w, people: map[string]*person{}, studios: map[string]House{}, named: map[string][]*person{}, settled: map[string]bool{}}
	for _, p := range w.People {
		q := &person{Person: p, names: foldAll(append([]string{p.Name}, p.Aliases...))}
		r.people[p.ID] = q
		for _, n := range q.names {
			if strings.Contains(n, " ") && !slices.Contains(r.named[n], q) {
				r.named[n] = append(r.named[n], q)
			}
		}
	}
	for n, who := range r.named { // whose name it is before whose alias
		slices.SortStableFunc(who, func(a, b *person) int { return strings.Compare(own(a, n), own(b, n)) })
	}
	for _, st := range w.Studios {
		r.studios[st.ID] = st
	}
	for _, o := range w.Settled {
		r.settled[key(o.Subject, o.Check, o.Facts)] = true
	}
	return r
}

// own sorts a person called n before one who is that by alias.
func own(p *person, n string) string {
	if p.names[0] == n {
		return "a"
	}
	return "b"
}

// Run makes the checks.
func Run(w World) Report {
	r := newRun(w)
	r.countPlain()
	for i := range w.Scenes {
		sc := &w.Scenes[i]
		if r.covers(sc) {
			r.scene(sc)
		}
	}
	r.samePeople()
	order := map[string]int{}
	for i, c := range Checks {
		order[c.Name] = i
	}
	slices.SortStableFunc(r.out.Findings, func(a, b Finding) int { return order[a.Check] - order[b.Check] })
	return r.out
}

func key(parts ...string) string { return strings.Join(parts, "\x1f") }

// covers reports whether the audit looks at the scene.
func (r *run) covers(sc *ledger.AuditScene) bool {
	return !r.Leaving[sc.ID] && (r.Performer == "" ||
		slices.ContainsFunc(sc.Performers, func(p ledger.AuditPerson) bool { return r.called(p, r.Performer) }))
}

// Covered are the scenes an audit of w looks at, by id.
func Covered(w World) map[string]*ledger.AuditScene {
	r := newRun(w)
	out := map[string]*ledger.AuditScene{}
	for i := range w.Scenes {
		if sc := &w.Scenes[i]; r.covers(sc) {
			out[sc.ID] = sc
		}
	}
	return out
}

func (r *run) called(p ledger.AuditPerson, name string) bool {
	want := fold(name)
	if fold(p.Name) == want {
		return true
	}
	q := r.people[p.ID]
	return q != nil && slices.Contains(q.names, want)
}

func (r *run) wants(check string) bool { return len(r.Only) == 0 || slices.Contains(r.Only, check) }

// add reports a finding, and whether it stands: one that is settled does not.
func (r *run) add(f Finding) bool {
	f.Facts = key(f.Here, f.There)
	settled := r.settled[key(f.Subject, f.Check, f.Facts)]
	switch {
	case !r.wants(f.Check):
	case settled:
		r.out.Settled++
	default:
		r.out.Findings = append(r.out.Findings, f)
	}
	return !settled
}

func (r *run) scene(sc *ledger.AuditScene) {
	r.out.Scenes++
	at := Finding{ID: sc.ID, Title: sc.Title, Subject: sc.Subject()}
	if len(sc.Files) > 0 {
		at.Path = sc.Files[0].Path
	}
	r.files(sc, at)

	var found []ledger.Entry
	if len(sc.StashIDs) > 0 {
		r.out.Linked++
		silent := false
		for _, e := range r.Entries[sc.ID] {
			switch {
			case e.Found:
				found = append(found, e)
			case e.Title != "":
				f := at
				f.Check, f.Here, f.There, f.Source = Link, e.EntryID, e.Title, host(e.Endpoint)
				f.Fix = &Fix{Seen: sc, Unlink: []ledger.StashIDRef{linkOf(e)}, Doubt: doubtLink}
				r.add(f)
			default:
				silent = true
			}
		}
		switch {
		case len(found) > 0:
			r.out.Answered++
		case silent:
			r.out.Silent++
		case len(r.Entries[sc.ID]) == 0:
			r.out.Unasked++
		}
	}
	if len(found) > 0 {
		at.Source = host(found[0].Endpoint)
		doubt := ""
		if r.length(sc, found, at) {
			doubt = doubtEntry
		}
		r.studio(sc, found, at, doubt)
		r.performers(sc, found, at, doubt)
	} else {
		r.nameSays(sc, at)
	}
	if sc.Title == "" && sc.Studio == "" && len(sc.Performers) == 0 && len(sc.StashIDs) == 0 {
		f := at
		f.Check = Bare
		r.add(f)
	}
}

func (r *run) files(sc *ledger.AuditScene, at Finding) {
	for _, file := range sc.Files {
		r.out.AllFiles++
		cs := r.Files[file.ID]
		if len(cs) == 0 {
			continue
		}
		r.out.Files++
		if i := slices.IndexFunc(cs, func(c ledger.FileCheck) bool { return c.Result == ledger.FileDamaged }); i >= 0 {
			f := at
			f.Check, f.Path, f.There, f.Source = Damaged, file.Path, cs[i].Detail, "the file"
			if file.Oshash != "" {
				f.Subject = file.Oshash
			}
			r.add(f)
			continue
		}
		if !slices.ContainsFunc(cs, func(c ledger.FileCheck) bool { return c.Result == ledger.FileOK }) {
			r.out.Unsure++
		}
	}
}

// length reports whether the linked scene may be another one, by its length.
func (r *run) length(sc *ledger.AuditScene, found []ledger.Entry, at Finding) bool {
	var here []string
	var known []float64
	for _, f := range sc.Files {
		if f.Duration > 0 {
			known = append(known, f.Duration)
			if c := clock(f.Duration); !slices.Contains(here, c) {
				here = append(here, c)
			}
		}
	}
	if len(known) == 0 {
		return false
	}
	near := func(l float64) bool {
		return slices.ContainsFunc(known, func(d float64) bool { return evidence.LengthAgrees(d, l, evidence.DefaultTrimmed) })
	}
	var off *ledger.Entry
	for i, e := range found {
		switch {
		case e.Duration <= 0:
			continue
		case near(e.Duration), len(e.Lengths) > 0 && near(float64(e.Lengths[0].Seconds)), knownCut(known, e):
			return false
		case off == nil:
			off = &found[i]
		}
	}
	if off == nil {
		return false
	}
	at.Check, at.Here, at.There = Length, strings.Join(here, ", "), clock(off.Duration)
	var others []string
	for _, l := range off.Lengths[:min(3, len(off.Lengths))] {
		others = append(others, fmt.Sprintf("%s (%d)", clock(float64(l.Seconds)), l.Submissions))
	}
	if len(others) > 0 {
		at.Note = "other copies last " + strings.Join(others, ", ")
	}
	at.Fix = &Fix{Seen: sc, Doubt: doubtLink}
	for _, e := range found {
		if e.Duration > 0 {
			at.Fix.Unlink = append(at.Fix.Unlink, linkOf(e))
		}
	}
	if r.damaged(sc) {
		at.Fix = &Fix{Seen: sc, Not: "its file is damaged, so the length says nothing about the link"}
	}
	return r.add(at)
}

// knownCut: several others have a copy just as long, and it is neither an
// excerpt nor the whole film the scene is from.
func knownCut(lengths []float64, e ledger.Entry) bool {
	for _, d := range lengths {
		copies := 0
		for _, l := range e.Lengths {
			if math.Abs(d-float64(l.Seconds)) <= 2 {
				copies += l.Submissions
			}
		}
		if copies >= 3 && d >= e.Duration*3/4 && d <= e.Duration*4/3 {
			return true
		}
	}
	return false
}

func clock(seconds float64) string {
	s := int(seconds + 0.5)
	if s >= 3600 {
		return fmt.Sprintf("%d:%02d:%02d", s/3600, s/60%60, s%60)
	}
	return fmt.Sprintf("%d:%02d", s/60, s%60)
}

// studio accepts the entry's studio, its parents, and the studios under it.
func (r *run) studio(sc *ledger.AuditScene, found []ledger.Entry, at Finding, doubt string) {
	var off *ledger.Entry
	for i, e := range found {
		if e.Studio == "" {
			continue
		}
		if sc.StudioID != "" && r.related(sc, e) {
			return
		}
		if off == nil {
			off = &found[i]
		}
	}
	if off == nil {
		return
	}
	at.Check, at.Here, at.There = Studio, cmp.Or(sc.Studio, "none"), off.Studio
	at.Fix = &Fix{Seen: sc, Doubt: doubt}
	if h, why := r.house(*off); why == "" {
		at.Fix.Studio = &h
	} else {
		at.Fix.Not = why
	}
	r.add(at)
}

func (r *run) related(sc *ledger.AuditScene, e ledger.Entry) bool {
	own, ok := r.studios[sc.StudioID]
	if !ok {
		own = House{ID: sc.StudioID, Name: sc.Studio}
	}
	is := func(h House, id, name string) bool {
		return name != "" && (id != "" && slices.Contains(h.StashIDs, ledger.StashIDRef{Endpoint: e.Endpoint, StashID: id}) ||
			slices.ContainsFunc(append([]string{h.Name}, h.Aliases...), func(n string) bool { return squash(n) == squash(name) }))
	}
	if is(own, e.ParentID, e.Parent) {
		return true
	}
	for n := 0; n < 10; n++ {
		if is(own, e.StudioID, e.Studio) {
			return true
		}
		up, ok := r.studios[own.ParentID]
		if !ok {
			return false
		}
		own = up
	}
	return false
}

func (r *run) performers(sc *ledger.AuditScene, found []ledger.Entry, at Finding, doubt string) {
	told := false
	var extra []string
	off := &Fix{Seen: sc, Doubt: doubt}
	for _, e := range found {
		told = told || len(e.Performers) > 0
	}
	if told {
		var folderOnly []string
		for _, p := range sc.Performers {
			if slices.ContainsFunc(found, func(e ledger.Entry) bool {
				return slices.ContainsFunc(e.Performers, func(q ledger.EntryPerson) bool { return r.same(p, q, e.Endpoint) })
			}) {
				continue
			}
			extra = append(extra, p.Name)
			off.Remove = append(off.Remove, p)
			if r.onlyInFolder(p, sc) {
				folderOnly = append(folderOnly, p.Name)
			}
		}
		if len(extra) > 0 {
			f := at
			f.Check, f.Here, f.Fix = PerformerExtra, strings.Join(extra, ", "), off
			var there []string
			for _, q := range found[0].Performers {
				there = append(there, q.Name)
			}
			f.There = strings.Join(there, ", ")
			if len(folderOnly) > 0 {
				f.Note = "only the folder's name has " + strings.Join(folderOnly, ", ")
			}
			r.add(f)
		}
	}
	var missing []string
	on := &Fix{Seen: sc, Doubt: doubt}
	for _, e := range found {
		for _, q := range e.Performers {
			if !r.wanted(q) || slices.Contains(missing, q.Name) ||
				slices.ContainsFunc(sc.Performers, func(p ledger.AuditPerson) bool { return r.same(p, q, e.Endpoint) }) {
				continue
			}
			missing = append(missing, q.Name)
			on.add(r.entryPerson(q, e.Endpoint))
		}
	}
	if len(missing) > 0 {
		f := at
		f.Check, f.There, f.Fix = PerformerMissing, strings.Join(missing, ", "), on
		var here []string
		for _, p := range sc.Performers {
			here = append(here, p.Name)
		}
		f.Here = cmp.Or(strings.Join(here, ", "), "nobody")
		r.add(f)
	}
}

// wanted reports whether a performer an entry lists is worth reporting.
func (r *run) wanted(q ledger.EntryPerson) bool {
	g := q.Gender
	if p := r.people[q.LocalID]; g == "" && p != nil {
		g = p.Gender
	}
	return r.Genders.Allows(g)
}

// same compares a scene's performer with an entry's: by stash-box id, by the
// server's own match, then by name and aliases.
func (r *run) same(p ledger.AuditPerson, q ledger.EntryPerson, endpoint string) bool {
	if q.LocalID != "" && q.LocalID == p.ID {
		return true
	}
	names := []string{fold(p.Name)}
	if known := r.people[p.ID]; known != nil {
		linked := false
		for _, l := range known.StashIDs {
			if l.Endpoint == endpoint && l.StashID == q.ID {
				return true
			}
			linked = linked || l.Endpoint == endpoint
		}
		// Somebody else on that stash-box: an alias they share says nothing.
		if linked && q.ID != "" {
			return fold(p.Name) == fold(q.Name)
		}
		names = append(names, known.names...)
	}
	theirs := foldAll(append([]string{q.Name}, q.Aliases...))
	return slices.ContainsFunc(names, func(n string) bool { return n != "" && slices.Contains(theirs, n) })
}

func (r *run) onlyInFolder(p ledger.AuditPerson, sc *ledger.AuditScene) bool {
	if len(sc.Files) == 0 {
		return false
	}
	names := []string{fold(p.Name)}
	if known := r.people[p.ID]; known != nil {
		names = append(names, known.names...)
	}
	dir, file := path.Split(strings.ReplaceAll(sc.Files[0].Path, `\`, "/"))
	dir, file = fold(dir), fold(file)+" "+fold(sc.Title)
	return slices.ContainsFunc(names, func(n string) bool { return hasWords(dir, n) }) &&
		!slices.ContainsFunc(names, func(n string) bool { return hasWords(file, n) })
}

func hasWords(text, words string) bool {
	return words != "" && strings.Contains(" "+text+" ", " "+words+" ")
}

// longest is how many words of a file name are tried as one name.
const longest = 5

// fileWords are the words of the scene's file name.
func fileWords(sc *ledger.AuditScene) []string {
	if len(sc.Files) == 0 {
		return nil
	}
	base := path.Base(strings.ReplaceAll(sc.Files[0].Path, `\`, "/"))
	return strings.Fields(fold(strings.TrimSuffix(base, path.Ext(base))))
}

// countPlain counts the words of every file name that are not part of a name.
func (r *run) countPlain() {
	r.plain = map[string]int{}
	if !r.wants(NameSays) {
		return
	}
	for i := range r.Scenes {
		words := fileWords(&r.Scenes[i])
		seen := map[string]bool{}
		for _, p := range r.Scenes[i].Performers {
			for _, w := range strings.Fields(fold(p.Name)) {
				seen[w] = true
			}
		}
		for i := 0; i < len(words); i++ {
			n := min(longest, len(words)-i)
			for n >= 2 && len(r.named[strings.Join(words[i:i+n], " ")]) == 0 {
				n--
			}
			if n >= 2 {
				i += n - 1
				continue
			}
			if w := words[i]; !seen[w] {
				seen[w] = true
				r.plain[w]++
			}
		}
	}
}

// everyday reports a name made of nothing but words that file names here are
// full of: a performer called "Mother Daughter" is not in every such title.
func (r *run) everyday(name []string) bool {
	often := max(20, len(r.Scenes)/1000)
	return !slices.ContainsFunc(name, func(w string) bool { return r.plain[w] < often })
}

// nameSays looks for performers in the file name, by names of two words or
// more: single ones are too often plain words.
func (r *run) nameSays(sc *ledger.AuditScene, at Finding) {
	words := fileWords(sc)
	listed := map[*person]bool{}
	for _, p := range sc.Performers {
		if q := r.people[p.ID]; q != nil {
			listed[q] = true
		}
	}
	var says []string
	fix := &Fix{Seen: sc}
	for i := 0; i < len(words); i++ {
		for n := min(longest, len(words)-i); n >= 2; n-- {
			said := strings.Join(words[i:i+n], " ")
			who := r.named[said]
			if len(who) == 0 {
				continue
			}
			i += n - 1 // these words are taken
			if !slices.ContainsFunc(who, func(p *person) bool { return listed[p] }) &&
				r.Genders.Allows(who[0].Gender) && !r.everyday(words[i-n+1:i+1]) {
				name := who[0].Name
				if fold(name) != said {
					name += ", as " + said // an alias may be a character, or anybody
				}
				if !slices.Contains(says, name) {
					says = append(says, name)
					switch {
					case len(who) > 1 && own(who[0], said) == own(who[1], said):
						fix.add(ledger.AuditPerson{}, "more than one performer is called "+name)
					case own(who[0], said) != "a":
						fix.Doubt = "the file name only has an alias"
						fallthrough
					default:
						fix.add(ledger.AuditPerson{ID: who[0].ID, Name: who[0].Name}, "")
					}
				}
			}
			break
		}
	}
	if len(says) == 0 {
		return
	}
	var here, folder []string
	for _, p := range sc.Performers {
		here = append(here, p.Name)
		if r.onlyInFolder(p, sc) {
			folder = append(folder, p.Name)
		}
	}
	at.Check, at.Here, at.There, at.Source = NameSays, cmp.Or(strings.Join(here, ", "), "nobody"), strings.Join(says, "; "), "the file name"
	at.Fix = fix
	if len(folder) > 0 {
		at.Note = "only the folder's name has " + strings.Join(folder, ", ")
	}
	r.add(at)
}

// samePeople pairs performers who share a stash-box id, or whose name of two
// words or more is a name of the other. Those a stash-box knows as two stay.
func (r *run) samePeople() {
	if !r.wants(SamePerson) {
		return
	}
	done := map[string]bool{}
	pair := func(a, b *person, why string) {
		if a == b || a.ID == b.ID || apart(a, b) || r.Performer != "" && !slices.Contains(a.names, fold(r.Performer)) && !slices.Contains(b.names, fold(r.Performer)) {
			return
		}
		if len(a.ID) > len(b.ID) || len(a.ID) == len(b.ID) && a.ID > b.ID {
			a, b = b, a
		}
		id := "p" + a.ID + "+p" + b.ID
		if done[id] {
			return
		}
		done[id] = true
		r.add(Finding{Check: SamePerson, ID: id, Subject: "performers:" + a.ID + "+" + b.ID, Here: shown(a), There: shown(b), Source: "the library", Note: why})
	}
	byID := map[ledger.StashIDRef]*person{}
	for _, p := range r.People {
		q := r.people[p.ID]
		for _, id := range p.StashIDs {
			if other := byID[id]; other != nil {
				pair(other, q, "one entry on "+host(id.Endpoint))
			} else {
				byID[id] = q
			}
		}
	}
	for _, p := range r.People {
		q := r.people[p.ID]
		if len(q.names) == 0 {
			continue
		}
		for _, other := range r.named[q.names[0]] {
			pair(q, other, "the same name, or an alias")
		}
	}
}

// apart is two people with one name: told apart by hand, or by a stash-box.
func apart(a, b *person) bool {
	shared, differ := false, false
	for _, x := range a.StashIDs {
		for _, y := range b.StashIDs {
			if x.Endpoint == y.Endpoint {
				shared, differ = shared || x == y, differ || x != y
			}
		}
	}
	if shared {
		return false
	}
	return differ || a.Disambiguation != b.Disambiguation && a.Disambiguation != "" && b.Disambiguation != ""
}

func shown(p *person) string {
	if p.Disambiguation != "" {
		return p.Name + " (" + p.Disambiguation + ")"
	}
	return p.Name
}

func host(endpoint string) string {
	_, rest, ok := strings.Cut(endpoint, "://")
	if !ok {
		return endpoint
	}
	rest, _, _ = strings.Cut(rest, "/")
	return rest
}

// fold makes names comparable: no case, accents, apostrophes or punctuation,
// one space between words.
func fold(s string) string {
	var b strings.Builder
	space := false
	for _, c := range norm.NFKD.String(s) {
		switch {
		case unicode.Is(unicode.Mn, c), c == '\'', c == '’', c == '`':
		case unicode.IsLetter(c), unicode.IsDigit(c):
			if space && b.Len() > 0 {
				b.WriteByte(' ')
			}
			space = false
			b.WriteRune(unicode.ToLower(c))
		default:
			space = true
		}
	}
	return b.String()
}

// squash is fold without the spaces.
func squash(s string) string { return strings.ReplaceAll(fold(s), " ", "") }

func foldAll(names []string) []string {
	var out []string
	for _, n := range names {
		if n = fold(n); n != "" && !slices.Contains(out, n) {
			out = append(out, n)
		}
	}
	return out
}
