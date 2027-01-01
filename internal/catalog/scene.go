package catalog

import (
	"context"
	"slices"

	"github.com/Anastylosis/Custodian/internal/server"
	stash "github.com/Anastylosis/stash-go"
)

// OfScene is a video of the library.
func OfScene(sc *stash.Scene) Entry {
	e := Entry{Kind: Video, ID: sc.ID, Fields: NewFields(), Links: sc.StashIDs}
	if len(sc.Files) > 0 {
		e.Path = sc.Files[0].Path
	}
	for k, v := range map[string]string{"title": sc.Title, "date": sc.Date, "code": sc.Code, "details": sc.Details, "director": sc.Director} {
		e.Put(k, v)
	}
	e.Words("urls", sc.URLs)
	studio, people, tags := []Item{}, []Item{}, []Item{}
	if sc.Studio != nil && sc.Studio.ID != "" {
		studio = append(studio, Item{Name: sc.Studio.Name, Local: sc.Studio.ID})
	}
	for _, p := range sc.Performers {
		people = append(people, Item{Name: p.Name, Local: p.ID, Gender: p.Gender})
	}
	for _, t := range sc.Tags {
		tags = append(tags, Item{Name: t.Name, Local: t.ID})
	}
	e.Lists["studio"], e.Lists["performers"], e.Lists["tags"] = studio, people, tags
	return e
}

// OfScraped is a stash-box's video.
func OfScraped(a stash.ScrapedScene) Entry {
	e := Entry{Kind: Video, ID: a.RemoteSiteID, Fields: NewFields(), Picture: a.Image}
	for k, v := range map[string]string{"title": a.Title, "date": a.Date, "code": a.Code, "details": a.Details, "director": a.Director} {
		e.Put(k, v)
	}
	e.Words("urls", a.URLs)
	studio, people, tags := []Item{}, []Item{}, []Item{}
	if a.Studio != nil && a.Studio.Name != "" {
		studio = append(studio, Item{ID: a.Studio.RemoteSiteID, Name: Clean(a.Studio.Name), Local: a.Studio.StoredID})
	}
	for _, p := range a.Performers {
		people = append(people, Item{ID: p.RemoteSiteID, Name: Clean(p.Name), Local: p.StoredID, Gender: p.Gender})
	}
	for _, t := range a.Tags {
		tags = append(tags, Item{ID: t.RemoteSiteID, Name: Clean(t.Name), Local: t.StoredID})
	}
	e.Lists["studio"], e.Lists["performers"], e.Lists["tags"] = studio, people, tags
	return e
}

func locals(items []Item) (ids []string) {
	for _, i := range items {
		if !slices.Contains(ids, i.Local) {
			ids = append(ids, i.Local)
		}
	}
	return ids
}

func names(items []Item) (out []string) {
	for _, i := range items {
		out = append(out, i.Name)
	}
	return out
}

// ChangeScene sets a video's fields that are there, and empties the empty.
func ChangeScene(ctx context.Context, client server.Server, id string, to Fields) error {
	u, set := stash.SceneUpdate{ID: id}, false
	var empty []string
	for name, dst := range map[string]**string{"title": &u.Title, "date": &u.Date, "code": &u.Code, "details": &u.Details, "director": &u.Director} {
		v, ok := to.Text[name]
		switch {
		case !ok:
		case v == "":
			empty = append(empty, name)
		default:
			*dst, set = &v, true
		}
	}
	list := func(name, field string, put func([]Item)) {
		items, ok := to.Lists[name]
		switch {
		case !ok:
		case len(items) == 0:
			empty = append(empty, field)
		default:
			put(items)
			set = true
		}
	}
	list("urls", "urls", func(i []Item) { u.URLs = names(i) })
	list("tags", "tag_ids", func(i []Item) { u.TagIDs = locals(i) })
	list("performers", "performer_ids", func(i []Item) { u.PerformerIDs = locals(i) })
	list("studio", "studio_id", func(i []Item) { u.StudioID = &i[0].Local })
	if set {
		if err := client.UpdateScene(ctx, u); err != nil {
			return err
		}
	}
	if len(empty) > 0 {
		slices.Sort(empty)
		return client.ClearSceneFields(ctx, id, empty...)
	}
	return nil
}
