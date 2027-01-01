package catalog

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	stash "github.com/Anastylosis/stash-go"
)

const box = "https://box.example/graphql"

// library is a Stash that answers by what a query mentions, and keeps the
// input of each mutation.
func library(t *testing.T, answers map[string]string) (Stash, *[]string) {
	t.Helper()
	sent := &[]string{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		var q struct {
			Query     string
			Variables map[string]json.RawMessage
		}
		if err := json.Unmarshal(b, &q); err != nil {
			t.Error(err)
		}
		if strings.Contains(q.Query, "mutation") {
			v, _ := json.Marshal(q.Variables)
			*sent = append(*sent, string(v))
		}
		for k, a := range answers {
			if strings.Contains(q.Query, k+"(") {
				_, _ = io.WriteString(w, a)
				return
			}
		}
		_, _ = io.WriteString(w, `{"errors":[{"message":"no answer"}]}`)
	}))
	t.Cleanup(srv.Close)
	return Stash{Client: stash.NewClient(srv.URL)}, sent
}

func TestStashEntries(t *testing.T) {
	s, _ := library(t, map[string]string{
		"findPerformers": `{"data":{"findPerformers":{"count":1,"performers":[{"id":"5","name":"Eve","gender":"TRANSGENDER_FEMALE","height_cm":170,"favorite":true,"scene_count":2,"image_path":"http://x/5?default=true","alias_list":["Evie"],"stash_ids":[{"endpoint":"` + box + `","stash_id":"P5"}]}]}}}`,
		"findTag":        `{"data":{"findTag":null}}`,
	})
	ctx := context.Background()
	all, err := s.Entries(ctx, Performer)
	if err != nil || len(all) != 1 {
		t.Fatalf("%v %v", all, err)
	}
	e := all[0]
	if e.Text["gender"] != "transgender_female" || e.Text["height"] != "170" || e.Text["weight"] != "" || e.Picture != "" || e.Link(box) != "P5" || e.Used != 3 || len(e.Lists["aliases"]) != 1 {
		t.Errorf("%+v", e)
	}
	if _, ok, err := s.Entry(ctx, Tag, "9"); ok || err != nil {
		t.Errorf("a tag that is gone: %v %v", ok, err)
	}
	if _, err := s.Entries(ctx, Video); err == nil {
		t.Error("videos are listed here")
	}
}

// Stash finds tags by name or alias, the first need not be the one.
func TestStashAsks(t *testing.T) {
	s, _ := library(t, map[string]string{"scrapeSingleTag": `{"data":{"scrapeSingleTag":[{"name":"Red Hair (Female)","remote_site_id":"T8","alias_list":["Red Hair"]},{"name":"Red Hair","remote_site_id":"T9","description":"Hair"}]}}`})
	ctx := context.Background()
	if e, ok, err := s.AskName(ctx, box, "red hair"); err != nil || !ok || e.ID != "T9" || e.Text["description"] != "Hair" {
		t.Errorf("%+v %v %v", e, ok, err)
	}
	if e, ok, _ := s.AskName(ctx, box, "hair"); ok {
		t.Errorf("hair is %+v", e)
	}
	got, err := s.Ask(ctx, Tag, box, []string{"T8", "T1"})
	if err != nil || len(got) != 1 || got["T8"].Name() != "Red Hair (Female)" {
		t.Errorf("%+v %v", got, err)
	}
}

func TestStashChanges(t *testing.T) {
	s, sent := library(t, map[string]string{"performerUpdate": `{"data":{"performerUpdate":{"id":"5"}}}`, "studioUpdate": `{"data":{"studioUpdate":{"id":"6"}}}`,
		"tagUpdate": `{"data":{"tagUpdate":{"id":"7"}}}`})
	ctx := context.Background()
	f := NewFields()
	f.Put("gender", "non_binary")
	f.Put("height", "170")
	f.Put("birthdate", "")
	f.Put("weight", "")
	f.Words("aliases", nil)
	if err := s.Change(ctx, Performer, "5", f); err != nil {
		t.Error(err)
	}
	f = NewFields()
	f.Lists["parent"] = []Item{}
	if err := s.Change(ctx, Studio, "6", f); err != nil {
		t.Error(err)
	}
	f = NewFields()
	f.Put("name", "Red")
	f.Words("aliases", []string{"Crimson"})
	if err := s.Change(ctx, Tag, "7", f); err != nil {
		t.Error(err)
	}
	want := []string{`"gender":"NON_BINARY","height_cm":170`, `"alias_list":[],"birthdate":null`, `"weight":null`, `"parent_id":null`, `"aliases":["Crimson"],"id":"7","name":"Red"`}
	got := strings.Join(*sent, "\n")
	for _, w := range want {
		if !strings.Contains(got, w) {
			t.Errorf("%s was not sent:\n%s", w, got)
		}
	}
}

// A picture that cannot be had does not keep an entry from being made.
func TestStashMakes(t *testing.T) {
	s, sent := library(t, nil)
	e := Entry{Kind: Performer, ID: "P5", Fields: NewFields(), Picture: "https://box.example/p.jpg"}
	e.Put("name", "Eve")
	e.Put("gender", "female")
	if _, err := s.Make(context.Background(), Performer, box, e); err == nil {
		t.Error("made on a server that refuses")
	}
	if len(*sent) != 2 || !strings.Contains((*sent)[0], "p.jpg") || strings.Contains((*sent)[1], "p.jpg") || !strings.Contains((*sent)[1], `"stash_id":"P5"`) || !strings.Contains((*sent)[1], `"FEMALE"`) {
		t.Errorf("sent %v", *sent)
	}
}

func TestOfScene(t *testing.T) {
	e := OfScene(&stash.Scene{ID: "1", Title: " One ", Studio: &stash.Studio{ID: "s", Name: "House"}, Tags: []stash.Tag{{ID: "t", Name: "Red"}},
		Performers: []stash.Performer{{ID: "p", Name: "Ada", Gender: "FEMALE"}}, Files: []stash.File{{Path: "/a.mp4"}}})
	if e.Text["title"] != "One" || e.Path != "/a.mp4" || e.Lists["studio"][0].Local != "s" || e.Lists["performers"][0].Gender != "FEMALE" {
		t.Errorf("%+v", e)
	}
	a := OfScraped(stash.ScrapedScene{RemoteSiteID: "r", Tags: []stash.ScrapedTag{{Name: "Red", RemoteSiteID: "T1", StoredID: "t"}}})
	if a.ID != "r" || !slices.Equal(names(a.Lists["tags"]), []string{"Red"}) || a.Lists["tags"][0].Local != "t" || a.Lists["studio"] == nil {
		t.Errorf("%+v", a)
	}
}
