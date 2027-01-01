package audit

import (
	"fmt"
	"strings"
	"testing"

	"github.com/Anastylosis/Custodian/internal/gender"
	"github.com/Anastylosis/Custodian/internal/ledger"
	stash "github.com/Anastylosis/stash-go"
)

const box = "https://box.example/graphql"

func ref(id string) ledger.StashIDRef { return ledger.StashIDRef{Endpoint: box, StashID: id} }

// library has two women, a man, and a studio under a network.
func library() World {
	return World{
		Genders: gender.Filter{Not: []string{"male"}},
		People: []Person{
			{ID: "1", Name: "Ada Example", Gender: "FEMALE", Aliases: []string{"Ada E"}, StashIDs: []ledger.StashIDRef{ref("p-ada")}},
			{ID: "2", Name: "Bea Sample", Gender: "FEMALE"},
			{ID: "3", Name: "Carl Instance", Gender: "MALE"},
		},
		Studios: []House{{ID: "10", Name: "Network"}, {ID: "11", Name: "Small Studio", ParentID: "10", StashIDs: []ledger.StashIDRef{ref("s-small")}}},
		Entries: map[string][]ledger.Entry{},
	}
}

// good is a scene that agrees with its entry in everything.
func good() (ledger.AuditScene, ledger.Entry) {
	return ledger.AuditScene{
		ID: "7", Title: "Title", StudioID: "11", Studio: "Small Studio", StashIDs: []ledger.StashIDRef{ref("e")},
		Performers: []ledger.AuditPerson{{ID: "1", Name: "Ada Example"}},
		Files:      []ledger.AuditFile{{ID: "70", Path: "/v/Ada Example/title.mp4", Oshash: "aa", Duration: 600, Primary: true}},
	}, ledger.Entry{
		SceneID: "7", Endpoint: box, EntryID: "e", Found: true, Title: "Title", Duration: 605, StudioID: "s-small", Studio: "Small Studio",
		Performers: []ledger.EntryPerson{{ID: "p-ada", Name: "Ada"}, {ID: "p-carl", Name: "Carl Instance", Gender: "male"}},
	}
}

func TestAgainstTheEntry(t *testing.T) {
	type scene = ledger.AuditScene
	type entry = ledger.Entry
	for name, c := range map[string]struct {
		change func(*scene, *entry, *World)
		want   string // "check: here | there", "" for nothing
		note   string
	}{
		"all agree":          {func(*scene, *entry, *World) {}, "", ""},
		"missing man, asked": {func(_ *scene, _ *entry, w *World) { w.Genders = gender.Filter{} }, "performer-missing: Ada Example | Carl Instance", ""},
		"missing woman":      {func(_ *scene, e *entry, _ *World) { e.Performers[1] = ledger.EntryPerson{ID: "x", Name: "Dee"} }, "performer-missing: Ada Example | Dee", ""},
		"nobody listed":      {func(s *scene, _ *entry, _ *World) { s.Performers = nil }, "performer-missing: nobody | Ada", ""},
		"found by local id": {func(_ *scene, e *entry, _ *World) {
			e.Performers[0] = ledger.EntryPerson{Name: "Other Name", LocalID: "1"}
		}, "", ""},
		"found by alias": {func(_ *scene, e *entry, _ *World) {
			e.Performers[0] = ledger.EntryPerson{Name: "ÁDA  e."}
		}, "", ""},
		"another one, by our alias": {func(s *scene, e *entry, _ *World) {
			e.Performers[0] = ledger.EntryPerson{ID: "other", Name: "Ada E"}
			s.Performers = append(s.Performers, ledger.AuditPerson{ID: "4", Name: "Ada E"})
		}, "performer-extra: Ada Example | Ada E, Carl Instance", "only the folder's name has Ada Example"},
		"linked to another of the same name": {func(_ *scene, e *entry, _ *World) {
			e.Performers[0] = ledger.EntryPerson{ID: "other", Name: "Ada Example"}
		}, "", ""},
		"found by their alias": {func(_ *scene, e *entry, _ *World) {
			e.Performers[0].ID, e.Performers[0].Aliases = "", []string{"Ada Example"}
		}, "", ""},
		"one too many": {func(s *scene, _ *entry, _ *World) {
			s.Performers = append(s.Performers, ledger.AuditPerson{ID: "2", Name: "Bea Sample"})
		}, "performer-extra: Bea Sample | Ada, Carl Instance", ""},
		"one too many, from the folder": {func(s *scene, _ *entry, _ *World) {
			s.Performers = append(s.Performers, ledger.AuditPerson{ID: "2", Name: "Bea Sample"})
			s.Files[0].Path = "/v/Bea.Sample/title.mp4"
		}, "performer-extra: Bea Sample | Ada, Carl Instance", "only the folder's name has Bea Sample"},
		"an entry without performers": {func(_ *scene, e *entry, _ *World) { e.Performers = nil }, "", ""},
		"the entry has the parent":    {func(_ *scene, e *entry, _ *World) { e.StudioID, e.Studio = "", "network" }, "", ""},
		"we have the parent": {func(s *scene, e *entry, _ *World) {
			s.StudioID, s.Studio, e.Parent = "10", "Network", "Network"
		}, "", ""},
		"another studio":         {func(_ *scene, e *entry, _ *World) { e.StudioID, e.Studio = "s-x", "Else" }, "studio: Small Studio | Else", ""},
		"the studio in one word": {func(_ *scene, e *entry, _ *World) { e.StudioID, e.Studio = "s-x", "SmallStudio" }, "", ""},
		"no studio":              {func(s *scene, _ *entry, _ *World) { s.StudioID, s.Studio = "", "" }, "studio: none | Small Studio", ""},
		"entry, no studio":       {func(_ *scene, e *entry, _ *World) { e.StudioID, e.Studio = "", "" }, "", ""},
		"a trimmed copy":         {func(s *scene, _ *entry, _ *World) { s.Files[0].Duration = 580 }, "", ""},
		"far shorter":            {func(s *scene, _ *entry, _ *World) { s.Files[0].Duration = 300 }, "length: 5:00 | 10:05", ""},
		"one file is right": {func(s *scene, _ *entry, _ *World) {
			s.Files = append(s.Files, ledger.AuditFile{ID: "71", Duration: 90})
		}, "", ""},
		"most copies are as long as ours": {func(s *scene, e *entry, _ *World) {
			s.Files[0].Duration, e.Lengths = 300, []ledger.EntryLength{{Seconds: 301, Submissions: 9}, {Seconds: 605, Submissions: 2}}
		}, "", ""},
		"few copies are as long as ours": {func(s *scene, e *entry, _ *World) {
			s.Files[0].Duration, e.Lengths = 300, []ledger.EntryLength{{Seconds: 605, Submissions: 9}, {Seconds: 301, Submissions: 1}}
		}, "length: 5:00 | 10:05", "other copies last 10:05 (9), 5:01 (1)"},
		"a cut others have too": {func(s *scene, e *entry, _ *World) {
			s.Files[0].Duration, e.Lengths = 720, []ledger.EntryLength{{Seconds: 605, Submissions: 9}, {Seconds: 719, Submissions: 2}, {Seconds: 721, Submissions: 1}}
		}, "", ""},
		"an excerpt others have too": {func(s *scene, e *entry, _ *World) {
			s.Files[0].Duration, e.Lengths = 300, []ledger.EntryLength{{Seconds: 605, Submissions: 9}, {Seconds: 300, Submissions: 8}}
		}, "length: 5:00 | 10:05", "other copies last 10:05 (9), 5:00 (8)"},
		"the whole film, as others have it": {func(s *scene, e *entry, _ *World) {
			s.Files[0].Duration, e.Lengths = 3600, []ledger.EntryLength{{Seconds: 605, Submissions: 9}, {Seconds: 3600, Submissions: 8}}
		}, "length: 1:00:00 | 10:05", "other copies last 10:05 (9), 1:00:00 (8)"},
		"length unknown here":   {func(s *scene, _ *entry, _ *World) { s.Files[0].Duration = 0 }, "", ""},
		"length unknown there":  {func(_ *scene, e *entry, _ *World) { e.Duration = 0 }, "", ""},
		"known as another":      {func(_ *scene, e *entry, _ *World) { *e = entry{Endpoint: box, EntryID: "e", Title: "Else"} }, "link: e | Else", ""},
		"the box knows nothing": {func(_ *scene, e *entry, _ *World) { *e = entry{Endpoint: box, EntryID: "e"} }, "", ""},
		"about to leave":        {func(s *scene, _ *entry, w *World) { s.Files[0].Duration = 9; w.Leaving = map[string]bool{"7": true} }, "", ""},
		"check not asked for":   {func(s *scene, _ *entry, w *World) { s.Files[0].Duration = 9; w.Only = []string{Studio} }, "", ""},
	} {
		w := library()
		s, e := good()
		c.change(&s, &e, &w)
		w.Scenes, w.Entries["7"] = []scene{s}, []entry{e}
		got, note := "", ""
		for _, f := range Run(w).Findings {
			got, note = got+f.Check+": "+f.Here+" | "+f.There, f.Note
			if f.ID != "7" || f.Source != "box.example" {
				t.Errorf("%s: %+v", name, f)
			}
		}
		if got != c.want || note != c.note {
			t.Errorf("%s: got %q (%s), want %q (%s)", name, got, note, c.want, c.note)
		}
	}
}

func TestNamesAndBareScenes(t *testing.T) {
	ada, bea, carl := ledger.AuditPerson{ID: "1", Name: "Ada Example"}, ledger.AuditPerson{ID: "2", Name: "Bea Sample"}, ledger.AuditPerson{ID: "3", Name: "Carl Instance"}
	for path, c := range map[string]struct {
		listed []ledger.AuditPerson
		want   string
		note   string
	}{
		"/v/x/2020 - Bea_Sample - Title.mp4":            {nil, "nobody | Bea Sample", ""},
		"/v/Ada Example/bea.sample.title.mp4":           {[]ledger.AuditPerson{ada}, "Ada Example | Bea Sample", "only the folder's name has Ada Example"},
		"/v/x/Ada Example, Bea Sample - Title.mp4":      {[]ledger.AuditPerson{ada}, "Ada Example | Bea Sample", ""},
		"/v/x/Title with Ada E.mp4":                     {[]ledger.AuditPerson{bea}, "Bea Sample | Ada Example, as ada e", ""},
		"/v/Bea Sample/Title.mp4":                       {[]ledger.AuditPerson{ada}, "", ""},
		"/v/x/Beat Samples - Title.mp4":                 {[]ledger.AuditPerson{ada}, "", ""},
		"/v/x/Carl Instance - Title.mp4":                {[]ledger.AuditPerson{ada}, "", ""},
		"/v/x/Bea Sample - Title.mp4":                   {[]ledger.AuditPerson{bea, carl}, "", ""},
		`C:\v\Ada Example\Bea Sample - Title.mp4`:       {[]ledger.AuditPerson{bea}, "", ""},
		"/v/x/" + strings.Repeat("word ", 300) + ".mp4": {[]ledger.AuditPerson{bea}, "", ""},
	} {
		w := library()
		w.Scenes = []ledger.AuditScene{{ID: "1", Title: "T", Performers: c.listed, Files: []ledger.AuditFile{{ID: "1", Path: path}}}}
		got, note := "", ""
		for _, f := range Run(w).Findings {
			if f.Check != NameSays {
				t.Errorf("%.50s: %+v", path, f)
			}
			got, note = f.Here+" | "+f.There, f.Note
		}
		if got != c.want || note != c.note {
			t.Errorf("%.50s: got %q (%s), want %q (%s)", path, got, note, c.want, c.note)
		}
	}
	w := library()
	w.Scenes = []ledger.AuditScene{{ID: "1"}, {ID: "2", Title: "T"}, {ID: "3", StashIDs: []ledger.StashIDRef{ref("x")}}}
	rep := Run(w)
	if len(rep.Findings) != 1 || rep.Findings[0].Check != Bare || rep.Findings[0].ID != "1" || rep.Linked != 1 || rep.Unasked != 1 || rep.Scenes != 3 {
		t.Errorf("%+v", rep)
	}
}

func TestSamePerson(t *testing.T) {
	w := World{Genders: gender.Filter{Not: []string{"male"}}, People: []Person{
		{ID: "1", Name: "Ada Example"},
		{ID: "2", Name: "Adele Other", Aliases: []string{"ada example"}},
		{ID: "3", Name: "Bea", StashIDs: []ledger.StashIDRef{ref("b")}},
		{ID: "4", Name: "Beatrice", StashIDs: []ledger.StashIDRef{ref("b")}},
		{ID: "5", Name: "Single", Aliases: []string{"Solo"}},
		{ID: "6", Name: "Solo"}, // one word says little
		{ID: "7", Name: "Cleo Twin", Disambiguation: "1970s"},
		{ID: "8", Name: "Cleo Twin", Disambiguation: "2020s"},
		{ID: "9", Name: "Dora Two", StashIDs: []ledger.StashIDRef{ref("d1")}},
		{ID: "10", Name: "Dora Two", StashIDs: []ledger.StashIDRef{ref("d2")}}, // the box tells them apart
	}}
	var got []string
	for _, f := range Run(w).Findings {
		got = append(got, f.ID)
	}
	if strings.Join(got, " ") != "p3+p4 p1+p2" {
		t.Errorf("got %v", got)
	}
	w.Performer = "bea"
	if fs := Run(w).Findings; len(fs) != 1 || fs[0].ID != "p3+p4" {
		t.Errorf("one performer: %+v", fs)
	}
}

func TestDamagedFilesAndSettledFindings(t *testing.T) {
	w := library()
	s, e := good()
	s.Files = append(s.Files, ledger.AuditFile{ID: "71", Path: "/v/b.mp4", Oshash: "bb", Duration: 600}, ledger.AuditFile{ID: "72", Duration: 600}, ledger.AuditFile{ID: "73", Duration: 600})
	w.Scenes, w.Entries["7"] = []ledger.AuditScene{s}, []ledger.Entry{e}
	w.Files = map[string][]ledger.FileCheck{
		"70": {{Result: ledger.FileOK}},
		"71": {{Full: true, Result: ledger.FileDamaged, Detail: "stops early"}, {Result: ledger.FileOK}},
		"72": {{Result: ledger.FileUnknown}},
	}
	rep := Run(w)
	if len(rep.Findings) != 1 || rep.Findings[0].Path != "/v/b.mp4" || rep.Findings[0].There != "stops early" ||
		rep.AllFiles != 4 || rep.Files != 3 || rep.Unsure != 1 || rep.Answered != 1 {
		t.Fatalf("%+v", rep)
	}
	f := rep.Findings[0]
	w.Settled = []ledger.AuditOK{{Subject: f.Subject, Check: f.Check, Facts: f.Facts}}
	if rep := Run(w); len(rep.Findings) != 0 || rep.Settled != 1 {
		t.Errorf("settled: %+v", rep)
	}
	w.Files["71"][0].Detail = "stops earlier still"
	if rep := Run(w); len(rep.Findings) != 1 || rep.Settled != 0 {
		t.Errorf("settled, then changed: %+v", rep)
	}
}

func TestEntryOf(t *testing.T) {
	a := stash.ScrapedScene{Title: "T", Date: "2020-01-02", Duration: 600, RemoteSiteID: "e",
		Studio:     &stash.ScrapedStudio{Name: "S", RemoteSiteID: "s", Parent: &stash.ScrapedStudio{Name: "N", RemoteSiteID: "n"}},
		Performers: []stash.ScrapedPerformer{{Name: "Ada", RemoteSiteID: "p", StoredID: "1", Gender: "FEMALE", Aliases: "A, , B "}},
		Fingerprints: []stash.ScrapedFingerprint{
			{Algorithm: "OSHASH", Duration: 600, Submissions: 3}, {Algorithm: "OSHASH", Duration: 600, Submissions: 2}, {Algorithm: "OSHASH", Duration: 90}, {Algorithm: "OSHASH"},
			{Algorithm: "PHASH", Duration: 90, Submissions: 4},
		}}
	e := EntryOf("7", box, "e", []stash.ScrapedScene{{RemoteSiteID: "x", Title: "Else"}, a})
	if !e.Found || e.Title != "T" || e.Duration != 600 || e.StudioID != "s" || e.Parent != "N" || e.ParentID != "n" ||
		len(e.Performers) != 1 || e.Performers[0].LocalID != "1" || strings.Join(e.Performers[0].Aliases, "|") != "A|B" ||
		len(e.Lengths) != 2 || e.Lengths[0] != (ledger.EntryLength{Seconds: 600, Submissions: 5}) {
		t.Errorf("%+v", e)
	}
	if e := EntryOf("7", box, "other", []stash.ScrapedScene{a}); e.Found || e.Title != "T" {
		t.Errorf("known as another: %+v", e)
	}
	if e := EntryOf("7", box, "other", nil); e.Found || e.Title != "" {
		t.Errorf("unknown: %+v", e)
	}
}

func TestEverydayNamesAndWhoseNameItIs(t *testing.T) {
	w := library()
	w.People = append(w.People, Person{ID: "4", Name: "Hot Stepmom"}, Person{ID: "5", Name: "Zoe Other", Aliases: []string{"Cleo Real"}}, Person{ID: "6", Name: "Cleo Real"})
	add := func(name string) {
		w.Scenes = append(w.Scenes, ledger.AuditScene{ID: strings.ReplaceAll(name, " ", "-"), Files: []ledger.AuditFile{{Path: "/v/" + name + ".mp4", Duration: 9}}})
	}
	add("My Hot Stepmom")
	add("Cleo Real at Home")
	said := func() map[string]string {
		got := map[string]string{}
		for _, f := range Run(w).Findings {
			if f.Check == NameSays {
				got[f.ID] = f.There
			}
		}
		return got
	}
	if got := said(); got["My-Hot-Stepmom"] != "Hot Stepmom" || got["Cleo-Real-at-Home"] != "Cleo Real" {
		t.Errorf("%v", got)
	}
	for i := range 20 {
		add(fmt.Sprintf("%d hot days", i))
		add(fmt.Sprintf("%d a stepmom", i))
	}
	if got := said(); len(got) != 1 || got["Cleo-Real-at-Home"] != "Cleo Real" {
		t.Errorf("with file names full of both words: %v", got)
	}
}
