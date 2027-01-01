package audit

import (
	"fmt"
	"strings"
	"testing"

	"github.com/Anastylosis/Custodian/internal/ledger"
)

func describe(f *Fix) string {
	if f == nil {
		return "no fix"
	}
	var out []string
	for _, p := range f.Add {
		out = append(out, "+"+p.ID)
	}
	for _, p := range f.Remove {
		out = append(out, "-"+p.ID)
	}
	if f.Studio != nil {
		out = append(out, "studio "+f.Studio.ID)
	}
	for _, l := range f.Unlink {
		out = append(out, "unlink "+l.StashID)
	}
	if f.Doubt != "" {
		out = append(out, "doubt")
	}
	if f.Not != "" {
		out = append(out, "not: "+f.Not)
	}
	return strings.Join(out, ", ")
}

func TestFixes(t *testing.T) {
	type scene = ledger.AuditScene
	type entry = ledger.Entry
	person := func(id, name string, links ...string) Person {
		p := Person{ID: id, Name: name}
		for _, l := range links {
			p.StashIDs = append(p.StashIDs, ref(l))
		}
		return p
	}
	unlinked := func(s *scene, name string) { s.StashIDs, s.Performers, s.Files[0].Path = nil, nil, "/v/"+name+".mp4" }
	for name, c := range map[string]struct {
		change func(*scene, *entry, *World)
		want   string
	}{
		"missing, by link": {func(s *scene, _ *entry, _ *World) { s.Performers = nil }, "performer-missing: +1"},
		"missing, by name": {func(_ *scene, e *entry, _ *World) { e.Performers[1] = ledger.EntryPerson{ID: "x", Name: "bea sample"} }, "performer-missing: +2"},
		"missing, by the server's match": {func(_ *scene, e *entry, _ *World) {
			e.Performers[1] = ledger.EntryPerson{ID: "x", Name: "Somebody", LocalID: "2"}
		}, "performer-missing: +2"},
		"missing, and that match is gone": {func(_ *scene, e *entry, _ *World) {
			e.Performers[1] = ledger.EntryPerson{ID: "x", Name: "Dee", LocalID: "99"}
		}, "performer-missing: not: Dee is not in the library"},
		"one of two is unknown": {func(s *scene, e *entry, _ *World) {
			s.Performers, e.Performers[1] = nil, ledger.EntryPerson{ID: "x", Name: "Dee"}
		}, "performer-missing: +1, not: Dee is not in the library"},
		"a namesake the box knows as another": {func(_ *scene, e *entry, w *World) {
			w.People[1] = person("2", "Bea Sample", "p-bea")
			e.Performers[1] = ledger.EntryPerson{ID: "x", Name: "Bea Sample"}
		}, "performer-missing: not: Bea Sample is not in the library"},
		"two of that name": {func(_ *scene, e *entry, w *World) {
			w.People = append(w.People, person("4", "Bea Sample"))
			e.Performers[1] = ledger.EntryPerson{ID: "x", Name: "Bea Sample"}
		}, "performer-missing: not: more than one performer is called Bea Sample; same-person: no fix"},
		"extra": {func(s *scene, _ *entry, _ *World) {
			s.Performers = append(s.Performers, ledger.AuditPerson{ID: "2", Name: "Bea Sample"})
		}, "performer-extra: -2"},
		"studio, by link": {func(s *scene, _ *entry, _ *World) { s.StudioID, s.Studio = "", "" }, "studio: studio 11"},
		"studio, by name": {func(_ *scene, e *entry, w *World) {
			w.Studios = append(w.Studios, House{ID: "12", Name: "Else Where"})
			e.StudioID, e.Studio = "s-x", "ElseWhere"
		}, "studio: studio 12"},
		"studio unknown": {func(_ *scene, e *entry, _ *World) { e.StudioID, e.Studio = "s-x", "Else" }, "studio: not: the studio Else is not in the library"},
		"length":         {func(s *scene, _ *entry, _ *World) { s.Files[0].Duration = 300 }, "length: unlink e, doubt"},
		"length of a damaged file": {func(s *scene, _ *entry, w *World) {
			s.Files[0].Duration = 300
			w.Files = map[string][]ledger.FileCheck{"70": {{FileID: "70", Result: ledger.FileDamaged, Detail: "cut"}}}
		}, "damaged: no fix; length: not: its file is damaged, so the length says nothing about the link"},
		"a length in doubt spreads": {func(s *scene, _ *entry, _ *World) { s.Files[0].Duration, s.Performers = 300, nil }, "length: unlink e, doubt; performer-missing: +1, doubt"},
		"even when not asked for": {func(s *scene, _ *entry, w *World) {
			s.Files[0].Duration, s.Performers, w.Only = 300, nil, []string{PerformerMissing}
		}, "performer-missing: +1, doubt"},
		"but not once settled": {func(s *scene, _ *entry, w *World) {
			s.Files[0].Duration, s.Performers = 300, nil
			w.Settled = []ledger.AuditOK{{Subject: s.Subject(), Check: Length, Facts: key("5:00", "10:05")}}
		}, "performer-missing: +1"},
		"link":      {func(_ *scene, e *entry, _ *World) { *e = entry{Endpoint: box, EntryID: "e", Title: "Else"} }, "link: unlink e, doubt"},
		"name says": {func(s *scene, _ *entry, _ *World) { unlinked(s, "Bea Sample and Ada Example") }, "name-says: +2, +1"},
		"name says an alias": {func(s *scene, _ *entry, w *World) {
			w.People[1].Aliases = []string{"Miss Bea"}
			unlinked(s, "Miss Bea at home")
		}, "name-says: +2, doubt"},
		"name says one of two": {func(s *scene, _ *entry, w *World) {
			w.People = append(w.People, person("4", "Bea Sample"))
			unlinked(s, "Bea Sample at home")
		}, "name-says: not: more than one performer is called Bea Sample; same-person: no fix"},
		"bare": {func(s *scene, _ *entry, _ *World) { *s = scene{ID: "7"} }, "bare: no fix"},
	} {
		w := library()
		s, e := good()
		c.change(&s, &e, &w)
		w.Scenes, w.Entries["7"] = []scene{s}, []entry{e}
		var got []string
		for _, f := range Run(w).Findings {
			got = append(got, fmt.Sprintf("%s: %s", f.Check, describe(f.Fix)))
			if f.Fix != nil && f.Fix.Seen.ID != "7" {
				t.Errorf("%s: of scene %s", name, f.Fix.Seen.ID)
			}
		}
		if g := strings.Join(got, "; "); g != c.want {
			t.Errorf("%s: %s\nwant %s", name, g, c.want)
		}
	}
	for _, c := range Checks {
		if (c.Fix == "") == (c.ByHand == "") {
			t.Errorf("%s: a fix, or what to do by hand", c.Name)
		}
	}
}
