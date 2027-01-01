package refresh

import (
	"slices"

	"github.com/Anastylosis/Custodian/internal/catalog"
)

// resolver finds the library's entry for one a stash-box names.
type resolver struct {
	byID  map[catalog.Kind]map[string]catalog.Entry
	link  map[string]string
	name  map[string][]string
	alias map[string][]string
}

func at(kind catalog.Kind, parts ...string) string {
	k := string(kind)
	for _, p := range parts {
		k += "\x00" + p
	}
	return k
}

func newResolver(w World) *resolver {
	r := &resolver{byID: map[catalog.Kind]map[string]catalog.Entry{}, link: map[string]string{}, name: map[string][]string{}, alias: map[string][]string{}}
	put := func(m map[string][]string, key, id string) {
		if !slices.Contains(m[key], id) {
			m[key] = append(m[key], id)
		}
	}
	for _, kind := range []catalog.Kind{catalog.Tag, catalog.Studio, catalog.Performer} {
		r.byID[kind] = map[string]catalog.Entry{}
		for _, e := range w.Items[kind] {
			r.byID[kind][e.ID] = e
			for _, l := range e.Links {
				r.link[at(kind, l.Endpoint, l.ID)] = e.ID
				// What the box calls it today, for an entry renamed there.
				if a, ok := w.Answers[Key{kind, e.ID, l.Endpoint}]; ok && a.Found && kind == catalog.Tag && a.Entry.Name() != "" {
					put(r.name, at(kind, fold(a.Entry.Name())), e.ID)
				}
			}
			put(r.name, at(kind, fold(e.Name())), e.ID)
			for _, al := range e.Lists["aliases"] {
				put(r.alias, at(kind, fold(al.Name)), e.ID)
			}
		}
	}
	return r
}

// find returns the library's id for what a box lists: by link, by the match
// the server made, by name, and for a tag by alias. why says what is in the
// way when it is neither there nor to be made.
func (r *resolver) find(kind catalog.Kind, endpoint string, i catalog.Item) (id, why string) {
	if i.ID != "" {
		if id := r.link[at(kind, endpoint, i.ID)]; id != "" {
			return id, ""
		}
	}
	another := func(id string) bool {
		l := r.byID[kind][id].Link(endpoint)
		return l != "" && i.ID != "" && l != i.ID
	}
	if _, ok := r.byID[kind][i.Local]; ok && !another(i.Local) {
		return i.Local, ""
	}
	taken := false
	look := func(ids []string) []string {
		var out []string
		for _, id := range ids {
			if another(id) {
				taken = true
				continue
			}
			out = append(out, id)
		}
		return out
	}
	found := look(r.name[at(kind, fold(i.Name))])
	if len(found) == 0 && kind != catalog.Performer {
		found = look(r.alias[at(kind, fold(i.Name))])
	}
	switch {
	case len(found) == 1:
		return found[0], ""
	case len(found) > 1:
		return "", "more than one " + string(kind) + " is called " + i.Name
	case taken && kind != catalog.Performer:
		return "", "the " + string(kind) + " called " + i.Name + " is linked to another entry"
	}
	return "", ""
}

// clash is the entry that has a name or alias already, other than id: studios
// and tags cannot share one.
func (r *resolver) clash(kind catalog.Kind, id, name string) string {
	if kind == catalog.Performer {
		return ""
	}
	for _, m := range []map[string][]string{r.name, r.alias} {
		for _, other := range m[at(kind, fold(name))] {
			if other != id {
				return r.byID[kind][other].Name()
			}
		}
	}
	return ""
}
