package refresh

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Anastylosis/Custodian/internal/catalog"
	"github.com/Anastylosis/Custodian/internal/gender"
	stash "github.com/Anastylosis/stash-go"
)

const (
	boxA = "https://a.example/graphql"
	boxB = "https://b.example/graphql"
)

// fields reads "title=X; tags=a,b": a text field or a list. An item is a
// name, with the box's id after #, the library's after @ and a gender after !.
func fields(s string) catalog.Fields {
	f := catalog.NewFields()
	for _, part := range strings.Split(s, ";") {
		name, v, ok := strings.Cut(strings.TrimSpace(part), "=")
		if !ok {
			continue
		}
		if _, isList := map[string]bool{"tags": true, "performers": true, "studio": true, "parent": true, "aliases": true, "urls": true}[name]; !isList {
			f.Put(name, v)
			continue
		}
		f.Lists[name] = []catalog.Item{}
		for _, x := range strings.Split(v, ",") {
			if x = strings.TrimSpace(x); x == "" {
				continue
			}
			var i catalog.Item
			for _, c := range []struct {
				mark string
				dst  *string
			}{{"!", &i.Gender}, {"@", &i.Local}, {"#", &i.ID}} {
				x, *c.dst, _ = strings.Cut(x, c.mark)
			}
			i.Name = x
			f.Lists[name] = append(f.Lists[name], i)
		}
	}
	return f
}

func entry(kind catalog.Kind, id, links, f string) catalog.Entry {
	e := catalog.Entry{Kind: kind, ID: id, Fields: fields(f), Picture: "has one"}
	for _, l := range strings.Fields(links) {
		if a, ok := strings.CutPrefix(l, "a:"); ok {
			e.Links = append(e.Links, stash.StashID{Endpoint: boxA, ID: a})
		} else if b, ok := strings.CutPrefix(l, "b:"); ok {
			e.Links = append(e.Links, stash.StashID{Endpoint: boxB, ID: b})
		}
	}
	return e
}

// says puts an answer, and the base when there is one ("-" for an empty one).
func (w *World) says(kind catalog.Kind, id, endpoint, link, answer, base string) {
	a := Answer{EntryID: link, AskedAt: "2027-01-01T00:00:00Z", Found: answer != "gone", Entry: catalog.Entry{Kind: kind, ID: link, Fields: fields(answer)}}
	if base != "" {
		a.Agreed, a.Base = true, fields(base)
	}
	w.Answers[Key{kind, id, endpoint}] = a
}

// small is a library of two tags, two studios and three performers.
func small() World {
	return World{
		Items: map[catalog.Kind][]catalog.Entry{
			catalog.Tag:       {entry(catalog.Tag, "1", "a:T1", "name=Red; description=; aliases=Crimson"), entry(catalog.Tag, "2", "", "name=Blue; description=; aliases=")},
			catalog.Studio:    {entry(catalog.Studio, "1", "a:S1", "name=House; details=; aliases=; urls=; parent="), entry(catalog.Studio, "2", "", "name=Barn; details=; aliases=; urls=; parent=")},
			catalog.Performer: {entry(catalog.Performer, "1", "a:P1", "name=Ada; gender=female; aliases=; urls="), entry(catalog.Performer, "2", "a:P2", "name=Carl; gender=male; aliases=; urls="), entry(catalog.Performer, "3", "", "name=Kim; gender=; aliases=; urls=")},
		},
		Answers: map[Key]Answer{}, Sources: []string{boxA, boxB},
		What: []string{"title", "date", "details", "studio", "performers", "tags"}, Create: Creatable,
	}
}

// outcome is a plan in one line.
func outcome(p *Plan) string {
	var out []string
	for _, c := range p.Changes {
		for _, e := range c.Edits {
			s := e.Field
			if e.From != e.To {
				s += fmt.Sprintf(" %q>%q", e.From, e.To)
			}
			for _, a := range e.Added {
				s += " +" + a
			}
			for _, a := range e.Removed {
				s += " -" + a
			}
			out = append(out, s)
		}
		for _, d := range c.Differ {
			s := "differ " + d.Field
			if d.Both {
				s = "both " + d.Field
			}
			out = append(out, s)
		}
		for _, l := range c.Left {
			out = append(out, "left: "+l)
		}
	}
	for _, n := range p.New {
		out = append(out, fmt.Sprintf("make %s %s", n.Kind, n.Name()))
	}
	if p.KeptOff > 0 {
		out = append(out, fmt.Sprintf("kept off %d", p.KeptOff))
	}
	if p.SkippedPeople > 0 {
		out = append(out, fmt.Sprintf("skipped %d", p.SkippedPeople))
	}
	return strings.Join(out, "; ")
}

func TestVideoAgainstOneBox(t *testing.T) {
	const ada, carl = "Ada#P1@1!FEMALE", "Carl#P2@2!MALE"
	for name, c := range map[string]struct {
		library, answer, base string
		change                func(*World)
		want                  string
	}{
		"same":                         {"title=One", "title=One", "", nil, ""},
		"first time: fills":            {"title=; date=", "title=One; date=2020-01-01", "", nil, `title "">"One"; date "">"2020-01-01"`},
		"first time: differs":          {"title=Mine", "title=One", "", nil, "differ title"},
		"first time: adds":             {"tags=Blue@2", "tags=Red", "", nil, "tags +Red"},
		"changed there":                {"title=One", "title=Two", "title=One", nil, `title "One">"Two"`},
		"changed here":                 {"title=Mine", "title=One", "title=One", nil, "differ title"},
		"changed on both":              {"title=Mine", "title=Two", "title=One", nil, "both title"},
		"emptied here stays":           {"title=", "title=One", "title=One", nil, "differ title"},
		"box says nothing":             {"title=One; tags=Red@1", "title=; tags=", "title=One; tags=Red@1", nil, ""},
		"only line ends":               {"details=a\nb", "details=a\r\nb ", "", nil, ""},
		"box wins when told":           {"title=Mine; tags=Blue@2", "title=One; tags=Red", "title=One; tags=Red@1", func(w *World) { w.Overwrite = []string{"title", "tags"} }, `title "Mine">"One"; tags +Red -Blue`},
		"not asked for":                {"title=; date=", "title=One; date=2020-01-01", "", func(w *World) { w.What = []string{"date"} }, `date "">"2020-01-01"`},
		"tag added there":              {"tags=Red@1", "tags=Red,Blue", "tags=Red@1", nil, "tags +Blue"},
		"tag taken off there":          {"tags=Red@1,Blue@2", "tags=Red", "tags=Red@1,Blue@2", nil, "tags -Blue"},
		"tag taken off here":           {"tags=Red@1", "tags=Red,Blue", "tags=Red@1,Blue@2", nil, "kept off 1"},
		"own tag stays":                {"tags=Red@1,Blue@2", "tags=Red", "tags=Red@1", nil, ""},
		"tag not here is made":         {"tags=", "tags=Green#T9", "", nil, "tags +Green; make tag Green"},
		"tag is not made":              {"tags=", "tags=Green#T9", "", func(w *World) { w.Create = []string{"performers"} }, "left: the tag Green is not in the library"},
		"tag by alias":                 {"tags=", "tags=crimson", "", nil, "tags +crimson"},
		"tag by link":                  {"tags=", "tags=Scarlet#T1", "", nil, "tags +Scarlet"},
		"tag renamed there":            {"tags=Red@1", "tags=Scarlet#T1", "tags=Red#T1@1", nil, ""},
		"tag never wanted":             {"tags=Blue@2", "tags=red", "tags=Blue@2", func(w *World) { w.SkipTags = []string{"RED", "blue"} }, ""},
		"the same tag twice":           {"tags=", "tags=Red,Crimson", "", nil, "tags +Red"},
		"studio filled":                {"studio=", "studio=House#S1", "", nil, `studio "">"House"`},
		"studio changed there":         {"studio=House@1", "studio=Barn#S2", "studio=House#S1@1", nil, `studio "House">"Barn"`},
		"studio changed here":          {"studio=Barn@2", "studio=House#S1", "studio=House#S1@1", nil, "differ studio"},
		"studio taken off here":        {"studio=", "studio=House#S1", "studio=House#S1@1", nil, "differ studio"},
		"studio changed on both":       {"studio=Barn@2", "studio=Mill#S3", "studio=House#S1@1", nil, "both studio"},
		"studio made":                  {"studio=House@1", "studio=Mill#S3", "studio=House#S1@1", nil, `studio "House">"Mill"; make studio Mill`},
		"studio not made":              {"studio=", "studio=Mill#S3", "", func(w *World) { w.Create = nil }, "left: the studio Mill is not in the library"},
		"performers, all":              {"performers=", "performers=" + ada + "," + carl, "", nil, "performers +Ada +Carl"},
		"only women":                   {"performers=", "performers=" + ada + "," + carl, "", func(w *World) { w.Genders = gender.Filter{Only: []string{"female"}} }, "performers +Ada; skipped 1"},
		"only men":                     {"performers=", "performers=" + ada + "," + carl, "", func(w *World) { w.Genders = gender.Filter{Only: []string{"male"}} }, "performers +Carl; skipped 1"},
		"no trans men":                 {"performers=", "performers=" + ada + ",Tom#P7!TRANSGENDER_MALE,Tess#P8!TRANSGENDER_FEMALE", "", func(w *World) { w.Genders = gender.Filter{Not: []string{"transgender_male"}} }, "performers +Ada +Tess; make performer Tess; skipped 1"},
		"gender from the library":      {"performers=", "performers=Carl#P2", "", func(w *World) { w.Genders = gender.Filter{Not: []string{"male"}} }, "skipped 1"},
		"gender not stated":            {"performers=", "performers=Kim", "", func(w *World) { w.Genders = gender.Filter{Not: []string{"unknown"}} }, "skipped 1"},
		"a man there is left alone":    {"performers=Ada@1,Carl@2", "performers=" + ada, "performers=" + ada + "," + carl, func(w *World) { w.Genders = gender.Filter{Not: []string{"male"}} }, ""},
		"a man is taken off":           {"performers=Ada@1,Carl@2", "performers=" + ada, "performers=" + ada + "," + carl, nil, "performers -Carl"},
		"overwriting leaves men alone": {"performers=Carl@2,Kim@3", "performers=" + ada, "", func(w *World) { w.Overwrite, w.Genders = []string{"performers"}, gender.Filter{Not: []string{"male"}} }, "performers +Ada -Kim"},
		"two by that name": {"performers=", "performers=Ada!FEMALE", "", func(w *World) {
			w.Items[catalog.Performer] = append(w.Items[catalog.Performer], entry(catalog.Performer, "4", "", "name=ada; gender=female"))
		}, "left: more than one performer is called Ada"},
		"another by that name":     {"performers=", "performers=Ada#P9!FEMALE", "", nil, "performers +Ada; make performer Ada"},
		"another tag by that name": {"tags=", "tags=Red#T9", "", nil, "left: the tag called Red is linked to another entry"},
		"entry gone":               {"title=One", "gone", "title=One", nil, "left: its entry is gone from " + boxA},
	} {
		t.Run(name, func(t *testing.T) {
			w := small()
			w.Items[catalog.Video] = []catalog.Entry{entry(catalog.Video, "10", "a:V1", c.library)}
			w.says(catalog.Video, "10", boxA, "V1", c.answer, c.base)
			if c.change != nil {
				c.change(&w)
			}
			if got := outcome(Make(w)); got != c.want {
				t.Errorf("got  %s\nwant %s", got, c.want)
			}
		})
	}
}

func TestTwoBoxes(t *testing.T) {
	for name, c := range map[string]struct {
		library, a, baseA, b, baseB string
		change                      func(*World)
		want                        string
	}{
		"the first comes first":          {"title=; date=", "title=One; date=", "", "title=Uno; date=2020-01-01", "", nil, `title "">"One"; date "">"2020-01-01"`},
		"the order is mine":              {"title=", "title=One", "", "title=Uno", "", func(w *World) { slices.Reverse(w.Sources) }, `title "">"Uno"`},
		"one box alone":                  {"title=", "title=One", "", "title=Uno", "", func(w *World) { w.Sources = []string{boxB} }, `title "">"Uno"`},
		"still on the other":             {"tags=Red@1,Blue@2", "tags=Red", "tags=Red@1,Blue@2", "tags=Blue", "", nil, ""},
		"gone from both":                 {"tags=Red@1,Blue@2", "tags=Red", "tags=Red@1,Blue@2", "tags=Red", "", nil, "tags -Blue"},
		"a box gives up its say":         {"title=One", "title=", "title=One", "title=Uno", "", nil, "differ title"},
		"one gone, the other carries on": {"title=One; tags=", "gone", "title=One", "title=One; tags=Red", "", nil, "left: its entry is gone from " + boxA + "; tags +Red"},
	} {
		t.Run(name, func(t *testing.T) {
			w := small()
			w.Items[catalog.Video] = []catalog.Entry{entry(catalog.Video, "10", "a:V1 b:W1", c.library)}
			w.says(catalog.Video, "10", boxA, "V1", c.a, c.baseA)
			w.says(catalog.Video, "10", boxB, "W1", c.b, c.baseB)
			if c.change != nil {
				c.change(&w)
			}
			got := strings.Split(outcome(Make(w)), "; ")
			want := strings.Split(c.want, "; ")
			slices.Sort(got)
			slices.Sort(want)
			if !slices.Equal(got, want) {
				t.Errorf("got  %s\nwant %s", got, want)
			}
		})
	}
}

// What is not known is not guessed at: a box that was not asked, or asked
// about another entry, leaves the video alone.
func TestUnasked(t *testing.T) {
	w := small()
	w.Items[catalog.Video] = []catalog.Entry{
		entry(catalog.Video, "10", "a:V1 b:W1", "title="), entry(catalog.Video, "11", "a:V2", "title="), entry(catalog.Video, "12", "", "title="),
		entry(catalog.Video, "13", "a:V3 a:V4", "title="),
	}
	w.says(catalog.Video, "10", boxA, "V1", "title=One", "")
	w.says(catalog.Video, "11", boxA, "old", "title=One", "title=")
	w.says(catalog.Video, "13", boxA, "V3", "title=One", "")
	w.Items[catalog.Video] = append(w.Items[catalog.Video], entry(catalog.Video, "14", "a:V5", "title="))
	w.says(catalog.Video, "14", boxA, "V5", "title=One", "title=")
	w.Forget(time.Date(2027, 1, 2, 0, 0, 0, 0, time.UTC))
	p := Make(w)
	if got := outcome(p); got != "" {
		t.Errorf("planned %s", got)
	}
	if due := w.Due(catalog.Video, boxA, time.Time{}); len(due) != 3 || !w.Answers[Key{catalog.Video, "14", boxA}].Agreed {
		t.Errorf("due are %d, or the base is lost", len(due))
	}
	if n := *p.Counts[catalog.Video]; n.Linked != 3 || n.Answered != 0 {
		t.Errorf("counted %+v", n)
	}
}

func TestDetailsOfOthers(t *testing.T) {
	for name, c := range map[string]struct {
		kind                         catalog.Kind
		links, library, answer, base string
		change                       func(*World)
		want                         string
	}{
		"performer filled":             {catalog.Performer, "a:P9", "name=Eve; gender=; birthdate=; aliases=; urls=", "name=Eve; gender=female; birthdate=1990-01-01; aliases=Evie; urls=https://x.example/eve", "", nil, `gender "">"female"; birthdate "">"1990-01-01"; aliases +Evie; urls +https://x.example/eve`},
		"performer renamed":            {catalog.Performer, "a:P9", "name=Eve; aliases=Evelyn", "name=Evelyn; aliases=Eve", "name=Eve; aliases=Evelyn", nil, `name "Eve">"Evelyn"; aliases +Eve -Evelyn`},
		"a field the box lacks":        {catalog.Performer, "a:P9", "name=Eve; eye_color=green", "name=Eve", "", nil, ""},
		"only women: a man":            {catalog.Performer, "a:P9", "name=Bob; gender=male; birthdate=", "name=Bob; gender=male; birthdate=1990-01-01", "", func(w *World) { w.Genders = gender.Filter{Only: []string{"female"}} }, ""},
		"the box knows better":         {catalog.Performer, "a:P9", "name=Bo; gender=female; birthdate=", "name=Bo; gender=transgender_male; birthdate=1990-01-01", "", func(w *World) { w.Genders = gender.Filter{Not: []string{"transgender_male"}} }, ""},
		"links differ by a slash":      {catalog.Performer, "a:P9", "name=Eve; urls=https://x.example/eve/", "name=Eve; urls=https://x.example/eve", "", nil, ""},
		"tag renamed":                  {catalog.Tag, "a:T9", "name=Green; description=; aliases=", "name=Verdant; description=A colour; aliases=Green", "name=Green", nil, `name "Green">"Verdant"; description "">"A colour"; aliases +Green`},
		"tag name taken":               {catalog.Tag, "a:T9", "name=Green; description=; aliases=", "name=Blue; description=; aliases=", "name=Green", nil, "left: it is now called Blue, and the library has another tag by that name: Blue"},
		"alias of another tag":         {catalog.Tag, "a:T9", "name=Green; description=; aliases=", "name=Green; aliases=Crimson,Verdant,green", "", nil, "aliases +Verdant"},
		"studio's parent":              {catalog.Studio, "a:S9", "name=Shed; parent=", "name=Shed; parent=House#S1", "", nil, `parent "">"House"`},
		"studio's parent made":         {catalog.Studio, "a:S9", "name=Shed; parent=", "name=Shed; parent=Farm#S8", "", nil, `parent "">"Farm"; make studio Farm`},
		"its own parent":               {catalog.Studio, "a:S9", "name=Shed; parent=", "name=Shed; parent=Shed#S9", "", nil, ""},
		"not chosen":                   {catalog.Tag, "a:T9", "name=Green; description=", "name=Green; description=A colour", "", func(w *World) { w.What = []string{"tags"} }, ""},
		"the box is right about a tag": {catalog.Tag, "a:T9", "name=Mine; description=My words", "name=Mine; description=A colour", "description=A colour", func(w *World) { w.Overwrite = []string{TagDetails} }, `description "My words">"A colour"`},
	} {
		t.Run(name, func(t *testing.T) {
			w := small()
			w.What = []string{PerformerDetails, StudioDetails, TagDetails}
			w.Items[c.kind] = append(w.Items[c.kind], entry(c.kind, "90", c.links, c.library))
			link := w.Items[c.kind][len(w.Items[c.kind])-1].Link(boxA)
			w.says(c.kind, "90", boxA, link, c.answer, c.base)
			if c.change != nil {
				c.change(&w)
			}
			if got := outcome(Make(w)); got != c.want {
				t.Errorf("got  %s\nwant %s", got, c.want)
			}
		})
	}
}

// A tag renamed on the box is found under its new name by a video that lists
// it, before the rename is done here, and is not made a second time.
func TestRenamedTagIsNotMade(t *testing.T) {
	w := small()
	w.What = append(w.What, TagDetails)
	w.Items[catalog.Video] = []catalog.Entry{entry(catalog.Video, "10", "a:V1", "tags=Red@1")}
	w.says(catalog.Tag, "1", boxA, "T1", "name=Scarlet; aliases=", "name=Red; aliases=")
	w.says(catalog.Video, "10", boxA, "V1", "tags=Scarlet", "tags=Red@1")
	if got := outcome(Make(w)); got != `name "Red">"Scarlet"` {
		t.Errorf("got %s", got)
	}
}

// What several videos or boxes ask for is made once.
func TestMadeOnce(t *testing.T) {
	w := small()
	w.Items[catalog.Video] = []catalog.Entry{entry(catalog.Video, "10", "a:V1", "tags=; performers="), entry(catalog.Video, "11", "a:V2", "tags=; performers="), entry(catalog.Video, "12", "b:W1", "tags=; performers=")}
	w.says(catalog.Video, "10", boxA, "V1", "tags=Green; performers=Eve#P5!FEMALE", "")
	w.says(catalog.Video, "11", boxA, "V2", "tags=green; performers=Eve#P6!FEMALE", "")
	w.says(catalog.Video, "12", boxB, "W1", "tags=Green; performers=Eve#x!FEMALE", "")
	p := Make(w)
	var made []string
	for _, n := range p.New {
		made = append(made, fmt.Sprintf("%s %s %d", n.Name(), n.ID, n.For))
	}
	// Two performers of one name on the same box are two people.
	if got := strings.Join(made, ", "); got != "Eve P5 2, Green  3, Eve P6 1" {
		t.Errorf("made %s", got)
	}
}

func TestPick(t *testing.T) {
	for in, want := range map[string]string{"all": "a,b", "none": "", "B, a": "b,a", "": ""} {
		if got, err := Pick("x", strings.Split(in, ","), []string{"a", "b"}); err != nil || strings.Join(got, ",") != want {
			t.Errorf("Pick(%q) = %v, %v", in, got, err)
		}
	}
	if _, err := Pick("x", []string{"c"}, []string{"a", "b"}); err == nil {
		t.Error("an unknown name is taken")
	}
}
