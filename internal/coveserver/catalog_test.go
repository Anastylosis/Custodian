package coveserver

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/Anastylosis/Custodian/internal/catalog"
)

const catBox = "https://box.example/graphql"

// catCove answers by method and path, and keeps what it was sent.
type catCove struct {
	answers map[string]string
	sent    []string
}

func (c *catCove) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	key := r.Method + " " + strings.TrimPrefix(r.URL.Path, "/api/")
	if r.Method != http.MethodGet && !strings.HasSuffix(key, "/find") && !strings.HasSuffix(key, "/query") {
		c.sent = append(c.sent, key+" "+string(body))
	}
	a, ok := c.answers[key]
	if !ok {
		problem(w, http.StatusNotFound, "no "+key)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_, _ = io.WriteString(w, a)
}

func newCatCove(t *testing.T, answers map[string]string) (*catCove, *Server) {
	t.Helper()
	c := &catCove{answers: answers}
	srv := httptest.NewServer(c)
	t.Cleanup(srv.Close)
	return c, New(Options{URL: srv.URL, APIToken: "tok"})
}

// Cove's list of tags has no links; a tag on its own has.
func TestTagsHaveTheirLinks(t *testing.T) {
	const list = `{"items":[{"id":1,"name":"Red"},{"id":2,"name":"Gone"},{"id":3,"name":"Blue"}],"totalCount":3}`
	answers := map[string]string{
		"GET tags/1": `{"id":1,"name":"Red","description":"A colour","aliases":["Crimson"],"videoCount":4,"remoteIds":[{"endpoint":"` + catBox + `","remoteId":"T1"}]}`,
		"GET tags/3": `{"id":3,"name":"Blue"}`,
	}
	for _, k := range []string{"GET tags", "POST tags/find", "POST tags/query"} {
		answers[k] = list
	}
	_, s := newCatCove(t, answers)
	got, err := s.Entries(context.Background(), catalog.Tag)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0].Link(catBox) != "T1" || got[0].Used != 4 || got[0].Text["description"] != "A colour" || got[1].Name() != "Blue" {
		t.Errorf("%+v", got)
	}
}

func TestChangeOnCove(t *testing.T) {
	c, s := newCatCove(t, map[string]string{"PUT performers/5": `{"id":5}`, "PUT studios/6": `{"id":6}`, "PUT tags/7": `{"id":7}`,
		"PATCH performers/5": `{"id":5}`, "PATCH studios/6": `{"id":6}`, "PATCH tags/7": `{"id":7}`})
	f := catalog.NewFields()
	f.Put("name", "Eve")
	f.Put("gender", "transgender_female")
	f.Put("height", "170")
	f.Put("birthdate", "")
	f.Words("aliases", nil)
	if err := s.Change(context.Background(), catalog.Performer, "5", f); err != nil {
		t.Error(err)
	}
	f = catalog.NewFields()
	f.Lists["parent"] = []catalog.Item{{Name: "House", Local: "9"}}
	if err := s.Change(context.Background(), catalog.Studio, "6", f); err != nil {
		t.Error(err)
	}
	f = catalog.NewFields()
	f.Put("description", "")
	if err := s.Change(context.Background(), catalog.Tag, "7", f); err != nil {
		t.Error(err)
	}
	sent := strings.Join(c.sent, "\n")
	for _, want := range []string{`"name":"Eve"`, `"heightCm":170`, `"aliases":[]`, `"parentId":9`, "birthdate", "description"} {
		if !strings.Contains(sent, want) {
			t.Errorf("%s was not sent:\n%s", want, sent)
		}
	}
	if strings.Contains(sent, "urls") || strings.Contains(sent, "country") {
		t.Errorf("more was sent than was to change:\n%s", sent)
	}
	f = catalog.NewFields()
	f.Put("height", "tall")
	if err := s.Change(context.Background(), catalog.Performer, "5", f); err == nil {
		t.Error("a height of tall was taken")
	}
	if err := s.Change(context.Background(), catalog.Video, "5", f); err == nil {
		t.Error("a video was changed")
	}
}

func TestEntryOnCove(t *testing.T) {
	_, s := newCatCove(t, map[string]string{
		"GET performers/5": `{"id":5,"name":"Eve","gender":"TransgenderFemale","favorite":true,"videoCount":2,"heightCm":170,"remoteIds":[{"endpoint":"` + catBox + `","remoteId":"P5"}]}`,
		"GET studios/6":    `{"id":6,"name":"Shed","parentId":9,"parentName":"House","childStudioCount":1}`,
	})
	ctx := context.Background()
	p, ok, err := s.Entry(ctx, catalog.Performer, "5")
	if err != nil || !ok || p.Text["gender"] != "transgender_female" || p.Text["height"] != "170" || p.Used != 3 || p.Link(catBox) != "P5" {
		t.Errorf("%+v %v %v", p, ok, err)
	}
	st, ok, err := s.Entry(ctx, catalog.Studio, "6")
	if err != nil || !ok || st.Used != 1 || len(st.Lists["parent"]) != 1 || st.Lists["parent"][0].Local != "9" {
		t.Errorf("%+v %v %v", st, ok, err)
	}
	if _, ok, err := s.Entry(ctx, catalog.Tag, "7"); ok || err != nil {
		t.Errorf("a tag that is gone: %v %v", ok, err)
	}
	if _, _, err := s.Entry(ctx, catalog.Tag, "x"); err == nil {
		t.Error("an id of x was taken")
	}
}

// A picture alone is fetched: every other field of the import is ignored.
func TestOnlyThePicture(t *testing.T) {
	c, s := newCatCove(t, nil)
	_ = s.Picture(context.Background(), catalog.Performer, "5", catBox, catalog.Entry{ID: "P5"})
	if len(c.sent) != 1 {
		t.Fatalf("sent %v", c.sent)
	}
	var body struct{ FieldStrategies map[string]string }
	_, js, _ := strings.Cut(c.sent[0], "{")
	if err := json.Unmarshal([]byte("{"+js), &body); err != nil {
		t.Fatal(err)
	}
	var other []string
	for f, how := range body.FieldStrategies {
		if how != fmt.Sprint(onlyImage["name"]) {
			other = append(other, f)
		}
	}
	if !slices.Equal(other, []string{"image"}) || len(body.FieldStrategies) < 20 {
		t.Errorf("%v of %v", other, body.FieldStrategies)
	}
}
