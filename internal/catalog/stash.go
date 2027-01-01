package catalog

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/Anastylosis/Custodian/internal/gender"
	stash "github.com/Anastylosis/stash-go"
)

// Stash is the Library of a Stash server.
type Stash struct {
	*stash.Client
	// Pause is between two questions to a stash-box: Stash takes one at a
	// time.
	Pause time.Duration
}

var _ Library = Stash{}

func number(n int) string {
	if n == 0 {
		return ""
	}
	return strconv.Itoa(n)
}

// hasPicture tells a picture from the one Stash makes up.
func hasPicture(path string) string {
	if path == "" || strings.Contains(path, "default=true") {
		return ""
	}
	return path
}

func marked(favorite bool, rating *int) int {
	if favorite || rating != nil {
		return 1
	}
	return 0
}

func ofStashPerformer(p stash.Performer) Entry {
	e := Entry{Kind: Performer, ID: p.ID, Fields: NewFields(), Links: p.StashIDs, Picture: hasPicture(p.ImagePath),
		Used: p.SceneCount + p.ImageCount + p.GalleryCount + marked(p.Favorite, p.Rating100)}
	for k, v := range map[string]string{"name": p.Name, "disambiguation": p.Disambiguation, "gender": genderName(p.Gender), "birthdate": p.Birthdate,
		"death_date": p.DeathDate, "country": p.Country, "ethnicity": p.Ethnicity, "eye_color": p.EyeColor, "hair_color": p.HairColor,
		"height": number(p.HeightCM), "weight": number(p.Weight), "measurements": p.Measurements, "fake_tits": p.FakeTits,
		"career_start": p.CareerStart, "career_end": p.CareerEnd, "tattoos": p.Tattoos, "piercings": p.Piercings, "details": p.Details} {
		e.Put(k, v)
	}
	e.Words("aliases", p.Aliases)
	e.Words("urls", p.URLs)
	return e
}

// genderName is a gender's name, "" when none is stated.
func genderName(g string) string {
	if n := gender.Of(g); n != gender.Unknown {
		return n
	}
	return ""
}

func ofStashStudio(s stash.Studio) Entry {
	e := Entry{Kind: Studio, ID: s.ID, Fields: NewFields(), Links: s.StashIDs, Picture: hasPicture(s.ImagePath),
		Used: s.SceneCount + s.ImageCount + s.GalleryCount + s.GroupCount + len(s.ChildStudios) + marked(s.Favorite, s.Rating100)}
	e.Put("name", s.Name)
	e.Put("details", s.Details)
	e.Words("aliases", s.Aliases)
	e.Words("urls", s.URLs)
	e.Lists["parent"] = []Item{}
	if s.ParentStudio != nil && s.ParentStudio.ID != "" {
		e.Lists["parent"] = []Item{{Name: s.ParentStudio.Name, Local: s.ParentStudio.ID}}
	}
	return e
}

func ofStashTag(t stash.Tag) Entry {
	e := Entry{Kind: Tag, ID: t.ID, Fields: NewFields(), Links: t.StashIDs, Picture: hasPicture(t.ImagePath),
		Used: t.SceneCount + t.SceneMarkerCount + t.ImageCount + t.GalleryCount + t.PerformerCount + marked(t.Favorite, nil)}
	e.Put("name", t.Name)
	e.Put("description", t.Description)
	e.Words("aliases", t.Aliases)
	return e
}

// every reads all pages.
func every[T any](find func(page, perPage int) ([]T, int, error), of func(T) Entry) ([]Entry, error) {
	const perPage = 1000
	var out []Entry
	for page := 1; ; page++ {
		some, total, err := find(page, perPage)
		if err != nil {
			return nil, err
		}
		for _, x := range some {
			out = append(out, of(x))
		}
		if len(some) == 0 || page*perPage >= total {
			return out, nil
		}
	}
}

// Entries implements Library.
func (s Stash) Entries(ctx context.Context, kind Kind) ([]Entry, error) {
	switch kind {
	case Performer:
		return every(func(p, n int) ([]stash.Performer, int, error) {
			return s.FindPerformers(ctx, stash.PerformerFilter{}, p, n)
		}, ofStashPerformer)
	case Studio:
		return every(func(p, n int) ([]stash.Studio, int, error) { return s.FindStudios(ctx, stash.StudioFilter{}, p, n) }, ofStashStudio)
	case Tag:
		return every(func(p, n int) ([]stash.Tag, int, error) { return s.FindTags(ctx, stash.TagFilter{}, p, n) }, ofStashTag)
	}
	return nil, fmt.Errorf("catalog: no list of %ss", kind)
}

// Entry implements Library.
func (s Stash) Entry(ctx context.Context, kind Kind, id string) (Entry, bool, error) {
	switch kind {
	case Performer:
		p, ok, err := s.FindPerformer(ctx, id)
		if err != nil || !ok {
			return Entry{}, false, err
		}
		return ofStashPerformer(*p), true, nil
	case Studio:
		p, ok, err := s.FindStudio(ctx, id)
		if err != nil || !ok {
			return Entry{}, false, err
		}
		return ofStashStudio(*p), true, nil
	case Tag:
		p, ok, err := s.FindTag(ctx, id)
		if err != nil || !ok {
			return Entry{}, false, err
		}
		return ofStashTag(*p), true, nil
	}
	return Entry{}, false, fmt.Errorf("catalog: no %s by id", kind)
}

func ofScrapedPerformer(p stash.ScrapedPerformer, endpoint string) Entry {
	in := p.Input(endpoint)
	e := ofStashPerformer(stash.Performer{Name: in.Name, Disambiguation: in.Disambiguation, Gender: in.Gender, Birthdate: in.Birthdate,
		DeathDate: in.DeathDate, Country: in.Country, Ethnicity: in.Ethnicity, EyeColor: in.EyeColor, HairColor: in.HairColor,
		HeightCM: in.HeightCM, Weight: in.Weight, Measurements: in.Measurements, FakeTits: in.FakeTits, CareerStart: in.CareerStart,
		CareerEnd: in.CareerEnd, Tattoos: in.Tattoos, Piercings: in.Piercings, Details: in.Details, Aliases: in.Aliases, URLs: in.URLs})
	e.ID, e.Picture = p.RemoteSiteID, in.Image
	return e
}

func ofScrapedStudio(s stash.ScrapedStudio) Entry {
	e := Entry{Kind: Studio, ID: s.RemoteSiteID, Fields: NewFields(), Picture: s.Image}
	e.Put("name", s.Name)
	e.Put("details", s.Details)
	e.Words("aliases", strings.Split(s.Aliases, ","))
	urls := s.URLs
	if len(urls) == 0 && s.URL != "" {
		urls = []string{s.URL}
	}
	e.Words("urls", urls)
	e.Lists["parent"] = []Item{}
	if s.Parent != nil && s.Parent.Name != "" {
		e.Lists["parent"] = []Item{{ID: s.Parent.RemoteSiteID, Name: Clean(s.Parent.Name), Local: s.Parent.StoredID}}
	}
	return e
}

func ofScrapedTag(t stash.ScrapedTag) Entry {
	e := Entry{Kind: Tag, ID: t.RemoteSiteID, Fields: NewFields()}
	e.Put("name", t.Name)
	e.Put("description", t.Description)
	e.Words("aliases", t.Aliases)
	return e
}

func (s Stash) scrape(ctx context.Context, kind Kind, endpoint, query string) (out []Entry, err error) {
	switch kind {
	case Performer:
		ps, err := s.ScrapePerformers(ctx, endpoint, query)
		for _, p := range ps {
			out = append(out, ofScrapedPerformer(p, endpoint))
		}
		return out, err
	case Studio:
		ss, err := s.ScrapeStudios(ctx, endpoint, query)
		for _, p := range ss {
			out = append(out, ofScrapedStudio(p))
		}
		return out, err
	case Tag:
		ts, err := s.ScrapeTags(ctx, endpoint, query)
		for _, p := range ts {
			out = append(out, ofScrapedTag(p))
		}
		return out, err
	}
	return nil, fmt.Errorf("catalog: no question about a %s", kind)
}

// Ask implements Library.
func (s Stash) Ask(ctx context.Context, kind Kind, endpoint string, ids []string) (map[string]Entry, error) {
	out := map[string]Entry{}
	for i, id := range ids {
		if i > 0 && s.Pause > 0 {
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(s.Pause):
			}
		}
		es, err := s.scrape(ctx, kind, endpoint, id)
		if err != nil {
			return nil, err
		}
		for _, e := range es {
			if e.ID == id {
				out[id] = e
			}
		}
	}
	return out, nil
}

// AskVideo implements Library: Stash asks about its own videos by their
// fingerprints, which an entry need not have.
func (s Stash) AskVideo(ctx context.Context, endpoint, id string) (Entry, bool, error) {
	found, err := s.ScrapeScenes(ctx, endpoint, id)
	for _, a := range found {
		if a.RemoteSiteID == id {
			return OfScraped(a), true, err
		}
	}
	return Entry{}, false, err
}

// AskName implements Library.
func (s Stash) AskName(ctx context.Context, endpoint, name string) (Entry, bool, error) {
	es, err := s.scrape(ctx, Tag, endpoint, name)
	return Called(es, name), err == nil && Called(es, name).ID != "", err
}

// Called is the entry with a name, else the one with it as an alias.
func Called(es []Entry, name string) Entry {
	for _, e := range es {
		if strings.EqualFold(e.Name(), name) {
			return e
		}
	}
	for _, e := range es {
		for _, a := range e.Lists["aliases"] {
			if strings.EqualFold(a.Name, name) {
				return e
			}
		}
	}
	return Entry{}
}

// Change implements Library.
func (s Stash) Change(ctx context.Context, kind Kind, id string, to Fields) error {
	text := map[string]*string{}
	var empty []string
	set := false
	for f, v := range to.Text {
		if v == "" {
			if f == "height" {
				f = "height_cm"
			}
			empty = append(empty, f)
			continue
		}
		if f == "gender" {
			v = strings.ToUpper(v)
		}
		text[f], set = &v, true
	}
	words := func(f string) []string {
		l, ok := to.Lists[f]
		if !ok {
			return nil
		}
		if len(l) == 0 {
			if kind == Performer && f == "aliases" {
				f = "alias_list"
			}
			empty = append(empty, f)
			return nil
		}
		set = true
		return names(l)
	}
	aliases, urls := words("aliases"), words("urls")
	var err error
	switch kind {
	case Performer:
		u := stash.PerformerUpdate{ID: id, Name: text["name"], Disambiguation: text["disambiguation"], Gender: text["gender"],
			Birthdate: text["birthdate"], DeathDate: text["death_date"], Country: text["country"], Ethnicity: text["ethnicity"],
			EyeColor: text["eye_color"], HairColor: text["hair_color"], Measurements: text["measurements"], FakeTits: text["fake_tits"],
			CareerStart: text["career_start"], CareerEnd: text["career_end"], Tattoos: text["tattoos"], Piercings: text["piercings"],
			Details: text["details"], Aliases: aliases, URLs: urls}
		if u.HeightCM, err = whole(text["height"]); err != nil {
			return err
		}
		if u.Weight, err = whole(text["weight"]); err != nil {
			return err
		}
		if set {
			err = s.UpdatePerformer(ctx, u)
		}
		if err == nil && len(empty) > 0 {
			err = s.ClearPerformerFields(ctx, id, empty...)
		}
	case Studio:
		u := stash.StudioUpdate{ID: id, Name: text["name"], Details: text["details"], Aliases: aliases, URLs: urls}
		if p, ok := to.Lists["parent"]; ok && len(p) > 0 {
			u.ParentID, set = &p[0].Local, true
		} else if ok {
			empty = append(empty, "parent_id")
		}
		if set {
			err = s.UpdateStudio(ctx, u)
		}
		if err == nil && len(empty) > 0 {
			err = s.ClearStudioFields(ctx, id, empty...)
		}
	case Tag:
		if set {
			err = s.UpdateTag(ctx, stash.TagUpdate{ID: id, Name: text["name"], Description: text["description"], Aliases: aliases})
		}
		if err == nil && len(empty) > 0 {
			err = s.ClearTagFields(ctx, id, empty...)
		}
	default:
		err = fmt.Errorf("catalog: no change of a %s", kind)
	}
	return err
}

func whole(s *string) (*int, error) {
	if s == nil {
		return nil, nil
	}
	n, err := strconv.Atoi(*s)
	if err != nil {
		return nil, fmt.Errorf("catalog: %q is not a whole number", *s)
	}
	return &n, nil
}

// Picture implements Library.
func (s Stash) Picture(ctx context.Context, kind Kind, id, _ string, from Entry) error {
	switch kind {
	case Performer:
		return s.UpdatePerformer(ctx, stash.PerformerUpdate{ID: id, Image: &from.Picture})
	case Studio:
		return s.UpdateStudio(ctx, stash.StudioUpdate{ID: id, Image: &from.Picture})
	case Tag:
		return s.UpdateTag(ctx, stash.TagUpdate{ID: id, Image: &from.Picture})
	}
	return fmt.Errorf("catalog: no picture of a %s", kind)
}

// Make implements Library.
func (s Stash) Make(ctx context.Context, kind Kind, endpoint string, e Entry) (string, error) {
	var links []stash.StashID
	if e.ID != "" {
		links = []stash.StashID{{Endpoint: endpoint, ID: e.ID}}
	}
	t := e.Text
	aliases, urls := names(e.Lists["aliases"]), names(e.Lists["urls"])
	// A picture that cannot be had must not keep the entry from being made.
	with := func(do func(image string) (string, error)) (string, error) {
		if e.Picture != "" {
			if id, err := do(e.Picture); err == nil {
				return id, nil
			}
		}
		return do("")
	}
	switch kind {
	case Performer:
		in := stash.PerformerInput{Name: t["name"], Disambiguation: t["disambiguation"], Gender: strings.ToUpper(t["gender"]), Birthdate: t["birthdate"],
			DeathDate: t["death_date"], Country: t["country"], Ethnicity: t["ethnicity"], EyeColor: t["eye_color"], HairColor: t["hair_color"],
			Measurements: t["measurements"], FakeTits: t["fake_tits"], CareerStart: t["career_start"], CareerEnd: t["career_end"],
			Tattoos: t["tattoos"], Piercings: t["piercings"], Details: t["details"], Aliases: aliases, URLs: urls, StashIDs: links}
		if in.Gender == strings.ToUpper(gender.Unknown) {
			in.Gender = ""
		}
		in.HeightCM, _ = strconv.Atoi(t["height"])
		in.Weight, _ = strconv.Atoi(t["weight"])
		return with(func(image string) (string, error) { in.Image = image; return s.CreatePerformerFrom(ctx, in) })
	case Studio:
		in := stash.StudioInput{Name: t["name"], Details: t["details"], Aliases: aliases, URLs: urls, StashIDs: links}
		if p := e.Lists["parent"]; len(p) > 0 {
			in.ParentID = p[0].Local
		}
		return with(func(image string) (string, error) { in.Image = image; return s.CreateStudioFrom(ctx, in) })
	case Tag:
		return s.CreateTagFrom(ctx, stash.TagInput{Name: t["name"], Description: t["description"], Aliases: aliases, StashIDs: links})
	}
	return "", fmt.Errorf("catalog: no making of a %s", kind)
}

// Delete implements Library.
func (s Stash) Delete(ctx context.Context, kind Kind, id string) error {
	switch kind {
	case Performer:
		return s.DeletePerformer(ctx, id)
	case Studio:
		return s.DeleteStudio(ctx, id)
	case Tag:
		return s.DeleteTag(ctx, id)
	}
	return fmt.Errorf("catalog: no removing of a %s", kind)
}
