package coveserver

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/Anastylosis/Custodian/internal/catalog"
	"github.com/Anastylosis/Custodian/internal/gender"
	cove "github.com/Anastylosis/cove-go"
	stash "github.com/Anastylosis/stash-go"
)

var _ catalog.Library = (*Server)(nil)

func number(n *int) string {
	if n == nil || *n == 0 {
		return ""
	}
	return strconv.Itoa(*n)
}

func genderName(g string) string {
	if n := gender.Of(g); n != gender.Unknown {
		return n
	}
	return ""
}

// coveGenders are the genders as Cove spells them.
var coveGenders = map[string]cove.Gender{"male": cove.GenderMale, "female": cove.GenderFemale, "transgender_male": cove.GenderTransgenderMale,
	"transgender_female": cove.GenderTransgenderFemale, "intersex": cove.GenderIntersex, "non_binary": cove.GenderNonBinary}

func ofPerformer(p cove.Performer) catalog.Entry {
	e := catalog.Entry{Kind: catalog.Performer, ID: strconv.Itoa(p.ID), Fields: catalog.NewFields(), Links: stashIDs(p.RemoteIDs), Picture: deref(p.ImagePath),
		Used: p.VideoCount + p.ImageCount + p.GalleryCount + p.GroupCount + p.AudioCount + p.TextCount + p.FaceCount}
	if p.Favorite {
		e.Used++
	}
	g := ""
	if p.Gender != nil {
		g = genderName(string(*p.Gender))
	}
	for k, v := range map[string]string{"name": p.Name, "disambiguation": deref(p.Disambiguation), "gender": g, "birthdate": deref(p.Birthdate),
		"death_date": deref(p.DeathDate), "country": deref(p.Country), "ethnicity": deref(p.Ethnicity), "eye_color": deref(p.EyeColor),
		"hair_color": deref(p.HairColor), "height": number(p.HeightCm), "weight": number(p.Weight), "measurements": deref(p.Measurements),
		"fake_tits": deref(p.FakeTits), "career_start": deref(p.CareerStart), "career_end": deref(p.CareerEnd), "tattoos": deref(p.Tattoos),
		"piercings": deref(p.Piercings), "details": deref(p.Details)} {
		e.Put(k, v)
	}
	e.Words("aliases", p.Aliases)
	e.Words("urls", p.URLs)
	return e
}

func ofStudio(s cove.Studio) catalog.Entry {
	e := catalog.Entry{Kind: catalog.Studio, ID: strconv.Itoa(s.ID), Fields: catalog.NewFields(), Links: stashIDs(s.RemoteIDs), Picture: deref(s.ImagePath),
		Used: s.VideoCount + s.ImageCount + s.GalleryCount + s.GroupCount + s.ChildStudioCount + s.AudioCount + s.TextCount}
	if s.Favorite {
		e.Used++
	}
	e.Put("name", s.Name)
	e.Put("details", deref(s.Details))
	e.Words("aliases", s.Aliases)
	e.Words("urls", s.URLs)
	e.Lists["parent"] = []catalog.Item{}
	if s.ParentID != nil {
		e.Lists["parent"] = []catalog.Item{{Name: deref(s.ParentName), Local: strconv.Itoa(*s.ParentID)}}
	}
	return e
}

func ofTag(t cove.Tag) catalog.Entry {
	e := catalog.Entry{Kind: catalog.Tag, ID: strconv.Itoa(t.ID), Fields: catalog.NewFields(), Links: stashIDs(t.RemoteIDs),
		Used: t.VideoCount + t.PerformerCount + t.StudioCount + t.ImageCount + len(t.Children)}
	if t.Favorite {
		e.Used++
	}
	e.Put("name", t.Name)
	e.Put("description", deref(t.Description))
	e.Words("aliases", t.Aliases)
	return e
}

func each[T any](all []T, err error, of func(T) catalog.Entry) ([]catalog.Entry, error) {
	if err != nil {
		return nil, err
	}
	out := make([]catalog.Entry, 0, len(all))
	for _, x := range all {
		out = append(out, of(x))
	}
	return out, nil
}

// Entries implements catalog.Library.
func (s *Server) Entries(ctx context.Context, kind catalog.Kind) ([]catalog.Entry, error) {
	switch kind {
	case catalog.Performer:
		all, err := s.c.FindAllPerformers(ctx, cove.PerformerFilter{})
		return each(all, err, ofPerformer)
	case catalog.Studio:
		all, err := s.c.FindAllStudios(ctx, cove.StudioFilter{})
		return each(all, err, ofStudio)
	case catalog.Tag:
		return s.tags(ctx)
	}
	return nil, fmt.Errorf("cove: no list of %ss", kind)
}

// tags reads each tag on its own, as Cove's list leaves their links out.
func (s *Server) tags(ctx context.Context) ([]catalog.Entry, error) {
	all, err := s.c.FindAllTags(ctx, cove.TagFilter{})
	if err != nil {
		return nil, err
	}
	ids := make([]int, len(all))
	for i, t := range all {
		ids[i] = t.ID
	}
	whole, err := readEach(ctx, s.concurrency, "tag", ids, s.c.GetTag)
	if err != nil {
		return nil, err
	}
	whole = slices.DeleteFunc(whole, func(t *cove.Tag) bool { return t == nil })
	return each(whole, nil, func(t *cove.Tag) catalog.Entry { return ofTag(*t) })
}

// Entry implements catalog.Library.
func (s *Server) Entry(ctx context.Context, kind catalog.Kind, id string) (e catalog.Entry, found bool, err error) {
	n, err := intID(string(kind), id)
	if err != nil {
		return e, false, err
	}
	switch kind {
	case catalog.Performer:
		var p *cove.Performer
		if p, err = s.c.GetPerformer(ctx, n); err == nil {
			e = ofPerformer(*p)
		}
	case catalog.Studio:
		var p *cove.Studio
		if p, err = s.c.GetStudio(ctx, n); err == nil {
			e = ofStudio(*p)
		}
	case catalog.Tag:
		var p *cove.Tag
		if p, err = s.c.GetTag(ctx, n); err == nil {
			e = ofTag(*p)
		}
	default:
		err = fmt.Errorf("cove: no %s by id", kind)
	}
	if errors.Is(err, cove.ErrNotFound) {
		return e, false, nil
	}
	return e, err == nil, err
}

// An entry Cove passes on has fewer fields than the library: a field not
// there is not known, which is not the same as empty.

func askedPerformer(p cove.MetadataServerPerformer) catalog.Entry {
	e := catalog.Entry{Kind: catalog.Performer, ID: p.ID, Fields: catalog.NewFields(), Picture: deref(p.ImageURL)}
	for k, v := range map[string]string{"name": p.Name, "disambiguation": deref(p.Disambiguation), "gender": genderName(deref(p.Gender)),
		"birthdate": deref(p.BirthDate), "country": deref(p.Country)} {
		e.Put(k, v)
	}
	e.Words("aliases", p.Aliases)
	e.Words("urls", p.URLs)
	return e
}

func askedStudio(s cove.MetadataServerStudio) catalog.Entry {
	e := catalog.Entry{Kind: catalog.Studio, ID: s.ID, Fields: catalog.NewFields(), Picture: deref(s.ImageURL)}
	e.Put("name", s.Name)
	e.Words("aliases", s.Aliases)
	e.Words("urls", s.URLs)
	e.Words("parent", []string{deref(s.ParentName)})
	return e
}

func askedTag(t cove.MetadataServerTag) catalog.Entry {
	e := catalog.Entry{Kind: catalog.Tag, ID: t.ID, Fields: catalog.NewFields()}
	e.Put("name", t.Name)
	e.Put("description", deref(t.Description))
	e.Words("aliases", t.Aliases)
	return e
}

// Ask implements catalog.Library.
func (s *Server) Ask(ctx context.Context, kind catalog.Kind, endpoint string, ids []string) (map[string]catalog.Entry, error) {
	if err := s.metadataServer(ctx, endpoint); err != nil {
		return nil, err
	}
	var es []catalog.Entry
	var err error
	switch kind {
	case catalog.Performer:
		var all []cove.MetadataServerPerformer
		all, err = s.c.FetchMetadataServerPerformers(ctx, endpoint, ids)
		all = slices.DeleteFunc(all, func(p cove.MetadataServerPerformer) bool { return p.Deleted })
		es, err = each(all, err, askedPerformer)
	case catalog.Studio:
		var all []cove.MetadataServerStudio
		all, err = s.c.FetchMetadataServerStudios(ctx, endpoint, ids)
		es, err = each(all, err, askedStudio)
	case catalog.Tag:
		var all []cove.MetadataServerTag
		all, err = s.c.FetchMetadataServerTags(ctx, endpoint, ids)
		es, err = each(all, err, askedTag)
	default:
		err = fmt.Errorf("cove: no question about a %s", kind)
	}
	if err != nil {
		return nil, err
	}
	out := map[string]catalog.Entry{}
	for _, e := range es {
		out[e.ID] = e
	}
	return out, nil
}

// AskVideo implements catalog.Library: Cove asked by id already.
func (s *Server) AskVideo(context.Context, string, string) (catalog.Entry, bool, error) {
	return catalog.Entry{}, false, nil
}

// AskName implements catalog.Library. Cove gives the ids of an entry's tags, so
// this is for a server that leaves them out.
func (s *Server) AskName(context.Context, string, string) (catalog.Entry, bool, error) {
	return catalog.Entry{}, false, nil
}

var coveFields = map[string]string{"birthdate": "birthdate", "death_date": "deathDate", "eye_color": "eyeColor", "hair_color": "hairColor",
	"height": "heightCm", "fake_tits": "fakeTits", "career_start": "careerStart", "career_end": "careerEnd"}

// Change implements catalog.Library.
func (s *Server) Change(ctx context.Context, kind catalog.Kind, id string, to catalog.Fields) error {
	n, err := intID(string(kind), id)
	if err != nil {
		return err
	}
	text := map[string]*string{}
	var empty []string
	for f, v := range to.Text {
		if v != "" {
			text[f] = &v
			continue
		}
		if c := coveFields[f]; c != "" {
			f = c
		}
		empty = append(empty, f)
	}
	words := func(f string) []string {
		l, ok := to.Lists[f]
		if !ok {
			return nil
		}
		out := []string{}
		for _, i := range l {
			out = append(out, i.Name)
		}
		return out
	}
	set := len(text) > 0 || to.Lists["aliases"] != nil || to.Lists["urls"] != nil
	switch kind {
	case catalog.Performer:
		u := cove.PerformerUpdate{Name: text["name"], Disambiguation: text["disambiguation"], Birthdate: text["birthdate"], DeathDate: text["death_date"],
			Ethnicity: text["ethnicity"], Country: text["country"], EyeColor: text["eye_color"], HairColor: text["hair_color"],
			Measurements: text["measurements"], FakeTits: text["fake_tits"], CareerStart: text["career_start"], CareerEnd: text["career_end"],
			Tattoos: text["tattoos"], Piercings: text["piercings"], Details: text["details"], Aliases: words("aliases"), URLs: words("urls")}
		if g := text["gender"]; g != nil {
			v := coveGenders[*g]
			u.Gender = &v
		}
		for f, dst := range map[string]**int{"height": &u.HeightCm, "weight": &u.Weight} {
			if v := text[f]; v != nil {
				x, err := strconv.Atoi(*v)
				if err != nil {
					return fmt.Errorf("cove: %s %q is not a whole number", f, *v)
				}
				*dst = &x
			}
		}
		if set {
			if _, err := s.c.UpdatePerformer(ctx, n, u); err != nil {
				return err
			}
		}
		if len(empty) > 0 {
			return clearing(empty, func(f ...cove.PerformerField) error { _, err := s.c.ClearPerformerFields(ctx, n, f...); return err })
		}
	case catalog.Studio:
		u := cove.StudioUpdate{Name: text["name"], Details: text["details"], Aliases: words("aliases"), URLs: words("urls")}
		if p, ok := to.Lists["parent"]; ok && len(p) > 0 {
			x, err := intID("studio", p[0].Local)
			if err != nil {
				return err
			}
			u.ParentID, set = &x, true
		} else if ok {
			empty = append(empty, string(cove.StudioFieldParent))
		}
		if set {
			if _, err := s.c.UpdateStudio(ctx, n, u); err != nil {
				return err
			}
		}
		if len(empty) > 0 {
			return clearing(empty, func(f ...cove.StudioField) error { _, err := s.c.ClearStudioFields(ctx, n, f...); return err })
		}
	case catalog.Tag:
		if set {
			if _, err := s.c.UpdateTag(ctx, n, cove.TagUpdate{Name: text["name"], Description: text["description"], Aliases: words("aliases")}); err != nil {
				return err
			}
		}
		if len(empty) > 0 {
			return clearing(empty, func(f ...cove.TagField) error { _, err := s.c.ClearTagFields(ctx, n, f...); return err })
		}
	default:
		return fmt.Errorf("cove: no change of a %s", kind)
	}
	return nil
}

func clearing[F ~string](names []string, do func(...F) error) error {
	slices.Sort(names)
	var out []F
	for _, n := range names {
		out = append(out, F(n))
	}
	return do(out...)
}

// onlyImage has an import touch nothing but a missing picture.
var onlyImage = func() cove.MetadataStrategies {
	m := cove.MetadataStrategies{"image": cove.MetadataMerge}
	for _, f := range strings.Fields("name disambiguation gender birthdate deathDate ethnicity country eyeColor hairColor heightCm height weight measurements fakeTits penisLength circumcised careerStart careerEnd careerLength tattoos piercings details aliases urls parent parentStudio tags") {
		m[f] = cove.MetadataIgnore
	}
	return m
}()

// Picture implements catalog.Library: Cove fetches it itself.
func (s *Server) Picture(ctx context.Context, kind catalog.Kind, id, endpoint string, from catalog.Entry) error {
	n, err := intID(string(kind), id)
	if err != nil {
		return err
	}
	switch kind {
	case catalog.Performer:
		_, err = s.c.ImportPerformerFromMetadataServer(ctx, n, cove.PerformerImport{Endpoint: endpoint, RemoteID: from.ID, FieldStrategies: onlyImage})
	case catalog.Studio:
		_, err = s.c.ImportStudioFromMetadataServer(ctx, n, cove.StudioImport{Endpoint: endpoint, RemoteID: from.ID, FieldStrategies: onlyImage})
	default:
		err = fmt.Errorf("cove: no picture of a %s", kind)
	}
	return err
}

// Make implements catalog.Library. Cove then fills in what it did not pass on.
func (s *Server) Make(ctx context.Context, kind catalog.Kind, endpoint string, e catalog.Entry) (string, error) {
	var links []cove.RemoteID
	if e.ID != "" {
		links = []cove.RemoteID{{Endpoint: endpoint, RemoteID: e.ID}}
	}
	t := e.Text
	words := func(f string) (out []string) {
		for _, i := range e.Lists[f] {
			out = append(out, i.Name)
		}
		return out
	}
	switch kind {
	case catalog.Performer:
		p, err := s.c.CreatePerformer(ctx, cove.PerformerCreate{Name: t["name"], Disambiguation: t["disambiguation"], Gender: coveGenders[t["gender"]],
			Birthdate: t["birthdate"], Country: t["country"], Aliases: words("aliases"), URLs: words("urls"), RemoteIDs: links})
		if err != nil {
			return "", err
		}
		if e.ID != "" {
			_, err = s.c.ImportPerformerFromMetadataServer(ctx, p.ID, cove.PerformerImport{Endpoint: endpoint, RemoteID: e.ID})
		}
		return strconv.Itoa(p.ID), err
	case catalog.Studio:
		in := cove.StudioCreate{Name: t["name"], Aliases: words("aliases"), URLs: words("urls"), RemoteIDs: links}
		if p := e.Lists["parent"]; len(p) > 0 {
			x, err := intID("studio", p[0].Local)
			if err != nil {
				return "", err
			}
			in.ParentID = x
		}
		p, err := s.c.CreateStudio(ctx, in)
		if err != nil {
			return "", err
		}
		if e.ID == "" {
			// Cove passes on a parent's name alone: look its entry up.
			ms, err := s.c.SearchStudioMetadataServer(ctx, p.ID, cove.MetadataSearch{Term: t["name"], Endpoint: endpoint})
			if err != nil {
				return strconv.Itoa(p.ID), err
			}
			for _, m := range ms {
				if strings.EqualFold(strings.TrimSpace(m.Name), t["name"]) {
					e.ID = m.ID
				}
			}
		}
		if e.ID != "" {
			_, err = s.c.ImportStudioFromMetadataServer(ctx, p.ID, cove.StudioImport{Endpoint: endpoint, RemoteID: e.ID, FieldStrategies: onlyImage})
		}
		return strconv.Itoa(p.ID), err
	case catalog.Tag:
		p, err := s.c.CreateTag(ctx, cove.TagCreate{Name: t["name"], Description: t["description"], Aliases: words("aliases"), RemoteIDs: links})
		if err != nil {
			return "", err
		}
		return strconv.Itoa(p.ID), nil
	}
	return "", fmt.Errorf("cove: no making of a %s", kind)
}

// Delete implements catalog.Library.
func (s *Server) Delete(ctx context.Context, kind catalog.Kind, id string) error {
	n, err := intID(string(kind), id)
	if err != nil {
		return err
	}
	switch kind {
	case catalog.Performer:
		return s.c.DeletePerformer(ctx, n)
	case catalog.Studio:
		return s.c.DeleteStudio(ctx, n)
	case catalog.Tag:
		return s.c.DeleteTag(ctx, n)
	}
	return fmt.Errorf("cove: no removing of a %s", kind)
}

func scrapedTags(m cove.MetadataServerVideo) (out []stash.ScrapedTag) {
	for _, n := range m.TagNames {
		t := stash.ScrapedTag{Name: n}
		if i := slices.IndexFunc(m.TagCandidates, func(c cove.MetadataServerCandidate) bool { return c.Name == n }); i >= 0 {
			t.RemoteSiteID, t.StoredID = m.TagCandidates[i].RemoteID, localID(m.TagCandidates[i].LocalID)
		}
		out = append(out, t)
	}
	return out
}
