package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Anastylosis/Custodian/internal/catalog"
	"github.com/Anastylosis/Custodian/internal/config"
	"github.com/Anastylosis/Custodian/internal/ledger"
	"github.com/Anastylosis/Custodian/internal/server"
	stash "github.com/Anastylosis/stash-go"
)

const testBox = "https://box.example/graphql"

// shelf is a memServer that has performers, studios and tags too, and a
// stash-box that knows some.
type shelf struct {
	*memServer
	have map[catalog.Kind]map[string]catalog.Entry
	box  map[catalog.Kind]map[string]catalog.Entry
	next int
	// fail is what the library answers to a write, by what is written.
	fail  map[string]error
	boxes error
	slow  time.Duration
}

func newShelf(s *memServer) *shelf {
	h := &shelf{memServer: s, have: map[catalog.Kind]map[string]catalog.Entry{}, box: map[catalog.Kind]map[string]catalog.Entry{}, next: 100, fail: map[string]error{}}
	for _, k := range []catalog.Kind{catalog.Performer, catalog.Studio, catalog.Tag} {
		h.have[k], h.box[k] = map[string]catalog.Entry{}, map[string]catalog.Entry{}
	}
	return h
}

// thing is an entry with text fields given as name, value pairs.
func thing(kind catalog.Kind, id, link string, text ...string) catalog.Entry {
	e := catalog.Entry{Kind: kind, ID: id, Fields: catalog.NewFields(), Picture: "yes"}
	if link != "" {
		e.Links = []stash.StashID{{Endpoint: testBox, ID: link}}
	}
	fields := map[catalog.Kind][]string{catalog.Performer: {"name", "gender", "birthdate"}, catalog.Studio: {"name"}, catalog.Tag: {"name", "description"}}
	for _, f := range fields[kind] {
		e.Put(f, "")
	}
	for i := 0; i < len(text); i += 2 {
		e.Put(text[i], text[i+1])
	}
	e.Words("aliases", nil)
	if kind == catalog.Studio {
		e.Lists["parent"] = []catalog.Item{}
	}
	return e
}

func (h *shelf) put(e catalog.Entry) { h.have[e.Kind][e.ID] = e }

func (h *shelf) knows(e catalog.Entry) { h.box[e.Kind][e.ID] = e }

func (h *shelf) UpdateScene(ctx context.Context, u stash.SceneUpdate) error {
	if err := h.fail["video "+u.ID]; err != nil {
		return err
	}
	if err := h.memServer.UpdateScene(ctx, u); err != nil {
		return err
	}
	h.edit(u.ID, func(sc *stash.Scene) {
		for i, t := range sc.Tags {
			sc.Tags[i].Name = h.have[catalog.Tag][t.ID].Name()
		}
		for i, p := range sc.Performers {
			sc.Performers[i].Name = h.have[catalog.Performer][p.ID].Name()
		}
		if sc.Studio != nil {
			sc.Studio = &stash.Studio{ID: sc.Studio.ID, Name: h.have[catalog.Studio][sc.Studio.ID].Name()}
		}
	})
	return nil
}

func (h *shelf) ScrapeMultiScenes(ctx context.Context, e string, ids []string) ([][]stash.ScrapedScene, error) {
	if h.boxes != nil {
		return nil, h.boxes
	}
	time.Sleep(h.slow)
	h.mu.Lock()
	h.asked += 1000
	h.mu.Unlock()
	return h.memServer.ScrapeMultiScenes(ctx, e, ids)
}

func (h *shelf) Entries(_ context.Context, kind catalog.Kind) (out []catalog.Entry, _ error) {
	for id := range h.have[kind] {
		e, _, _ := h.Entry(context.Background(), kind, id)
		out = append(out, e)
	}
	slices.SortFunc(out, func(a, b catalog.Entry) int { return strings.Compare(a.ID, b.ID) })
	return out, nil
}

func (h *shelf) Entry(_ context.Context, kind catalog.Kind, id string) (catalog.Entry, bool, error) {
	e, ok := h.have[kind][id]
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, sc := range h.scenes {
		for _, t := range sc.Tags {
			if kind == catalog.Tag && t.ID == id {
				e.Used++
			}
		}
		for _, t := range sc.Performers {
			if kind == catalog.Performer && t.ID == id {
				e.Used++
			}
		}
		if kind == catalog.Studio && sc.Studio != nil && sc.Studio.ID == id {
			e.Used++
		}
	}
	for _, s := range h.have[catalog.Studio] {
		if p := s.Lists["parent"]; kind == catalog.Studio && len(p) > 0 && p[0].Local == id {
			e.Used++
		}
	}
	return e, ok, nil
}

func (h *shelf) Ask(_ context.Context, kind catalog.Kind, _ string, ids []string) (map[string]catalog.Entry, error) {
	if h.boxes != nil {
		return nil, h.boxes
	}
	out := map[string]catalog.Entry{}
	for _, id := range ids {
		if e, ok := h.box[kind][id]; ok {
			out[id] = e
		}
	}
	return out, nil
}

func (h *shelf) AskVideo(_ context.Context, _, id string) (catalog.Entry, bool, error) {
	e, ok := h.box[catalog.Video][id]
	return e, ok, nil
}

func (h *shelf) AskName(_ context.Context, _, name string) (catalog.Entry, bool, error) {
	for _, e := range h.box[catalog.Tag] {
		if strings.EqualFold(e.Name(), name) {
			return e, true, nil
		}
	}
	return catalog.Entry{}, false, nil
}

func (h *shelf) Change(_ context.Context, kind catalog.Kind, id string, to catalog.Fields) error {
	if err := h.fail[string(kind)+" "+id]; err != nil {
		return err
	}
	h.write("change " + string(kind))
	e := h.have[kind][id]
	f := catalog.NewFields()
	for _, from := range []catalog.Fields{e.Fields, to} {
		for k, v := range from.Text {
			f.Text[k] = v
		}
		for k, v := range from.Lists {
			f.Lists[k] = v
		}
	}
	e.Fields = f
	h.have[kind][id] = e
	return nil
}

func (h *shelf) Picture(_ context.Context, kind catalog.Kind, id, _ string, from catalog.Entry) error {
	if err := h.fail["picture"]; err != nil {
		return err
	}
	h.write("picture")
	e := h.have[kind][id]
	e.Picture = from.Picture
	h.have[kind][id] = e
	return nil
}

func (h *shelf) Make(_ context.Context, kind catalog.Kind, endpoint string, e catalog.Entry) (string, error) {
	if err := h.fail["make "+e.Name()]; err != nil {
		return "", err
	}
	h.write("make " + string(kind))
	h.next++
	if e.ID != "" {
		e.Links = []stash.StashID{{Endpoint: endpoint, ID: e.ID}}
	}
	e.ID = strconv.Itoa(h.next)
	h.put(e)
	return e.ID, nil
}

func (h *shelf) Delete(_ context.Context, kind catalog.Kind, id string) error {
	h.write("delete " + string(kind))
	delete(h.have[kind], id)
	return nil
}

// told is what the box says about a video.
func (h *shelf) told(id, title string, tags []string, people ...stash.ScrapedPerformer) {
	a := stash.ScrapedScene{RemoteSiteID: "r" + id, Title: title, Duration: 60, Performers: people}
	for _, t := range tags {
		a.Tags = append(a.Tags, stash.ScrapedTag{Name: t})
	}
	h.multi[id] = []stash.ScrapedScene{a}
}

func (h *shelf) video(id string) string {
	sc := h.scenes[id]
	var tags, people []string
	for _, t := range sc.Tags {
		tags = append(tags, t.Name)
	}
	for _, p := range sc.Performers {
		people = append(people, p.Name)
	}
	return sc.Title + " [" + strings.Join(tags, " ") + "] [" + strings.Join(people, ", ") + "]"
}

var (
	hesterThere = stash.ScrapedPerformer{Name: "Hester Prynne", RemoteSiteID: "h", Gender: "FEMALE"}
	rogerThere  = stash.ScrapedPerformer{Name: "Roger Chillingworth", RemoteSiteID: "rc", Gender: "MALE"}
	pearlThere  = stash.ScrapedPerformer{Name: "Pearl Prynne", RemoteSiteID: "pp", Gender: "FEMALE"}
)

// refreshRig is the audit's library with two linked videos, one linked tag and
// one linked performer.
func refreshRig(t *testing.T) (*auditRig, *shelf) {
	t.Helper()
	old := boxPause
	boxPause = 0
	t.Cleanup(func() { boxPause = old })
	r := newAuditRig(t)
	h := newShelf(r.srv)
	connect = func(*config.Config) (server.Server, error) { return h, nil }
	h.put(thing(catalog.Performer, "p1", "h", "name", "Hester Prynne", "gender", "female"))
	h.put(thing(catalog.Tag, "t1", "T1", "name", "Scarlet"))
	h.knows(thing(catalog.Performer, "h", "", "name", "Hester Prynne", "gender", "female", "birthdate", "1620-01-01"))
	h.knows(thing(catalog.Performer, "pp", "", "name", "Pearl Prynne", "gender", "female", "birthdate", "1642-01-01"))
	h.knows(thing(catalog.Performer, "rc", "", "name", "Roger Chillingworth", "gender", "male"))
	h.knows(thing(catalog.Tag, "T1", "", "name", "Scarlet", "description", "A letter"))
	h.knows(thing(catalog.Tag, "T2", "", "name", "Forest", "description", "Trees"))
	r.srv.edit("1", func(sc *stash.Scene) { sc.Tags = []stash.Tag{{ID: "t1", Name: "Scarlet"}} })
	r.srv.edit("2", func(sc *stash.Scene) { sc.Performers = sc.Performers[:1] })
	h.told("1", "Fine", []string{"Scarlet", "Forest"}, hesterThere, rogerThere)
	h.told("2", "Two", nil, hesterThere, pearlThere)
	return r, h
}

func TestRefreshMonths(t *testing.T) {
	r, h := refreshRig(t)

	// A dry run says what it would do, and asks again only when told to.
	out := r.run("refresh")
	for _, want := range []string{"performers: not male", "videos: 2 linked, 2 for the first time", "tags: + Forest", "performers: + Pearl Prynne",
		"birthdate: (empty) → 1620-01-01", "description: (empty) → A letter", "to be made, 1 performer: Pearl Prynne", "to be made, 1 tag: Forest",
		"1 performer not added to videos because of their gender", "left as the library has it: 1 field", "DRY RUN"} {
		if !strings.Contains(out, want) {
			t.Errorf("the dry run does not say %q:\n%s", want, out)
		}
	}
	if len(h.writes) != 0 {
		t.Fatalf("a dry run wrote %v", h.writes)
	}
	asked := h.asked / 1000
	if out := r.run("refresh", "--differences"); h.asked/1000 != asked || !strings.Contains(out, "title: One Too Many, the box has Two") {
		t.Errorf("asked %d times after %d:\n%s", h.asked/1000, asked, out)
	}
	if r.run("refresh", "--max-age", "0s"); h.asked/1000 == asked {
		t.Error("--max-age 0s asks nobody")
	}

	out = r.run("refresh", "--commit", "--yes")
	if !strings.Contains(out, "changed: 4, made: 2, removed: 0, left alone: 0, failed: 0") || !strings.Contains(out, "custodian undo --run") {
		t.Errorf("%s", out)
	}
	if got := h.video("1") + h.video("2"); got != "Fine [Scarlet Forest] [Hester Prynne]One Too Many [] [Hester Prynne, Pearl Prynne]" {
		t.Errorf("the library has %s", got)
	}
	var forest catalog.Entry
	for _, e := range h.have[catalog.Tag] {
		if e.Name() == "Forest" {
			forest = e
		}
	}
	if forest.Text["description"] != "Trees" || forest.Link(testBox) != "T2" {
		t.Errorf("the tag was made as %+v", forest)
	}
	first := lastRun(t, r)

	// Once in step, there is nothing to do, and nothing is asked of a person.
	if out := r.run("refresh", "--commit"); !strings.Contains(out, "changed: 0, made: 0") {
		t.Errorf("%s", out)
	}

	// The next month: the box retitles a video I had named myself, takes a tag
	// off and brings another; I took Pearl off.
	h.edit("2", func(sc *stash.Scene) { sc.Performers = sc.Performers[:1] })
	h.told("1", "Finer", []string{"Forest"}, hesterThere)
	h.told("2", "Three", []string{"Scarlet"}, hesterThere, pearlThere)
	out = r.run("refresh", "--max-age", "0s", "--commit", "--yes")
	if got := h.video("1") + h.video("2"); got != "Finer [Forest] [Hester Prynne]One Too Many [Scarlet] [Hester Prynne]" {
		t.Errorf("the library has %s\n%s", got, out)
	}
	if !strings.Contains(out, "1 of them changed on both sides") || !strings.Contains(out, "1 item someone took off in the library stay off") {
		t.Errorf("%s", out)
	}

	// Undone, both videos are as before, but for what changed since.
	second := lastRun(t, r)
	h.edit("1", func(sc *stash.Scene) { sc.Title = "My own" })
	if out := r.run("undo", "--run", second); !strings.Contains(out, "DRY RUN") || h.video("1") != "My own [Forest] [Hester Prynne]" {
		t.Errorf("%s", out)
	}
	out = r.run("undo", "--run", second, "--commit", "--yes")
	if got := h.video("1") + h.video("2"); got != "My own [Forest Scarlet] [Hester Prynne]One Too Many [] [Hester Prynne]" || !strings.Contains(out, "its title changed since, and stays as it is") {
		t.Errorf("after the undo the library has %s\n%s", got, out)
	}
	// What was taken back is not done again.
	if out := r.run("refresh", "--commit", "--yes"); h.video("2") != "One Too Many [] [Hester Prynne]" {
		t.Errorf("%s\n%s", h.video("2"), out)
	}

	// The first run: what it made goes, as nothing uses it any more.
	out = r.run("undo", "--run", first, "--commit", "--yes")
	if len(h.have[catalog.Performer]) != 1 || len(h.have[catalog.Tag]) != 1 || h.video("1") != "My own [Scarlet] [Hester Prynne]" {
		t.Errorf("%d performers, %d tags, %s\n%s", len(h.have[catalog.Performer]), len(h.have[catalog.Tag]), h.video("1"), out)
	}
	if got := h.have[catalog.Performer]["p1"].Text["birthdate"]; got != "" {
		t.Errorf("the birthdate is still %q", got)
	}
}

// lastRun is the last run that refreshed.
func lastRun(t *testing.T, r *auditRig) string {
	t.Helper()
	l, err := ledger.Open(filepath.Join(r.dir, "ledger.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = l.Close() }()
	id := int64(0)
	for i := int64(1); ; i++ {
		run, err := l.RunByID(context.Background(), i)
		if err != nil {
			t.Fatal(err)
		}
		if run == nil {
			return fmt.Sprint(id)
		}
		if run.Kind == "refresh" {
			id = i
		}
	}
}

func TestRefreshGenders(t *testing.T) {
	for _, c := range []struct {
		name, config string
		args         []string
		want         string
	}{
		{"as it comes", "", nil, "[Hester Prynne]"},
		{"everybody", "", []string{"--genders", "all"}, "[Hester Prynne, Roger Chillingworth]"},
		{"only men", "", []string{"--genders", "male"}, "[Roger Chillingworth]"},
		{"no women", "", []string{"--not-genders", "female"}, "[Roger Chillingworth]"},
		{"the config: only men", "performers: {genders: [male]}\n", nil, "[Roger Chillingworth]"},
		{"the config: everybody", "performers: {not_genders: []}\n", nil, "[Hester Prynne, Roger Chillingworth]"},
		{"the command's own", "performers: {genders: [male]}\ncommands: {refresh: {genders: [female]}}\n", nil, "[Hester Prynne]"},
		{"the command line wins", "performers: {genders: [male]}\n", []string{"--not-genders", "male"}, "[Hester Prynne]"},
	} {
		t.Run(c.name, func(t *testing.T) {
			r, h := refreshRig(t)
			h.edit("1", func(sc *stash.Scene) { sc.Performers = nil })
			r.config(c.config)
			out := r.run(append([]string{"refresh", "--what", "performers", "--commit", "--yes"}, c.args...)...)
			if got := h.video("1"); !strings.HasSuffix(got, "] "+c.want) {
				t.Errorf("the video has %s, want %s\n%s", got, c.want, out)
			}
		})
	}
}

// config adds to the rig's config.
func (r *auditRig) config(more string) {
	r.t.Helper()
	p := filepath.Join(r.dir, "config.yaml")
	b, err := os.ReadFile(p)
	if err != nil {
		r.t.Fatal(err)
	}
	if err := os.WriteFile(p, append(b, more...), 0o600); err != nil {
		r.t.Fatal(err)
	}
}

// An entry that does not know the file is still the one the video is linked to.
func TestRefreshAsksByID(t *testing.T) {
	r, h := refreshRig(t)
	h.multi["1"] = nil
	h.multi["2"] = nil
	e := catalog.OfScraped(stash.ScrapedScene{RemoteSiteID: "r1", Title: "Fine", Date: "2020-01-01"})
	h.box[catalog.Video] = map[string]catalog.Entry{"r1": e}
	out := r.run("refresh", "--what", "date")
	if !strings.Contains(out, "date: (empty) → 2020-01-01") || !strings.Contains(out, "1 whose entry is gone") {
		t.Errorf("%s", out)
	}
}

func TestRefreshOneThing(t *testing.T) {
	r, h := refreshRig(t)
	r.config("commands: {refresh: {what: [tags], create: [tags], skip_tags: [forest], limit: 0}}\n")
	h.told("2", "Two", []string{"Forest", "Dark"}, hesterThere, pearlThere)
	out := r.run("refresh", "2", "--commit", "--yes")
	if h.video("2") != "One Too Many [Dark] [Hester Prynne]" || h.video("1") != "Fine [Scarlet] [Hester Prynne]" || len(h.have[catalog.Performer]) != 1 {
		t.Errorf("%s %s\n%s", h.video("1"), h.video("2"), out)
	}
	if out := r.run("refresh", "2", "--what", "title", "--overwrite", "title", "--commit", "--yes"); h.video("2") != "Two [Dark] [Hester Prynne]" {
		t.Errorf("%s\n%s", h.video("2"), out)
	}
}

func TestRefreshStops(t *testing.T) {
	r, h := refreshRig(t)
	for want, args := range map[string][]string{
		"no gender is called":              {"--genders", "ladies"},
		`--what has no "covers"`:           {"--what", "covers"},
		`--create has no "videos"`:         {"--create", "videos"},
		`no stash-box "else"; it has box`:  {"--endpoint", "else"},
		"names nothing":                    {"--what", "none"},
		"there is no video 77":             {"77"},
		"needs something of videos":        {"2", "--what", "tag-details"},
		"more than --max-changes 2 allows": {"--max-changes", "2", "--commit", "--yes"},
	} {
		if out, err := r.try(append([]string{"refresh"}, args...)...); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%v: %v\n%s", args, err, out)
		}
	}
	// Without a yes nothing happens.
	if out, _ := r.try("refresh", "--commit"); !strings.Contains(out, "Entries affected:   4") || !strings.Contains(out, "Aborted") {
		t.Errorf("%s", out)
	}
	// What it said before is not gone by.
	h.boxes = errors.New("the box is down")
	if out, err := r.try("refresh", "--max-age", "0s", "--commit", "--yes"); err == nil || !strings.Contains(err.Error(), "the box is down") {
		t.Errorf("%v\n%s", err, out)
	}
	h.boxes = nil
	if len(h.writes) != 0 {
		t.Errorf("wrote %v", h.writes)
	}
}

// One entry the server refuses, or that changes while the run is on, does not
// stop the others, and is tried again the next time.
func TestRefreshFailures(t *testing.T) {
	r, h := refreshRig(t)
	h.fail["video 1"] = errors.New("refused")
	h.fail["make Pearl Prynne"] = errors.New("no room")
	p := h.have[catalog.Performer]["p1"]
	p.Picture = ""
	h.put(p)
	there := h.box[catalog.Performer]["h"]
	there.Picture = "https://box.example/h.jpg"
	h.knows(there)
	h.fail["picture"] = errors.New("not found")
	out, err := r.try("refresh", "--commit", "--yes")
	if err == nil || !strings.Contains(out, "FAILED: video 1 Fine: refused") || !strings.Contains(out, "no room") || !strings.Contains(out, "no picture: not found") || !strings.Contains(out, "changed: 2, made: 1, removed: 0, left alone: 0, failed: 2") {
		t.Errorf("%v\n%s", err, out)
	}
	h.fail = map[string]error{}
	before := len(h.writes)
	h.before = func(op string) {
		if op == "make performer" {
			h.edit("2", func(sc *stash.Scene) { sc.Title = "Changed meanwhile" })
		}
	}
	out = r.run("refresh", "--commit", "--yes")
	if h.video("1") != "Fine [Scarlet Forest] [Hester Prynne]" || h.have[catalog.Performer]["p1"].Picture != "https://box.example/h.jpg" || len(h.writes) == before {
		t.Errorf("%s\n%s", h.video("1"), out)
	}
	// A tag of that name was made by the first try, and is not made twice.
	if n := len(h.have[catalog.Tag]); n != 2 {
		t.Errorf("there are %d tags", n)
	}
}

func TestRefreshLeavesWhatChanged(t *testing.T) {
	r, h := refreshRig(t)
	h.before = func(op string) {
		if op == "change tag" {
			h.edit("1", func(sc *stash.Scene) { sc.Tags = nil })
		}
	}
	out := r.run("refresh", "--commit", "--yes")
	if !strings.Contains(out, "left: video 1 Fine changed since it was looked at") || h.video("1") != "Fine [] [Hester Prynne]" {
		t.Errorf("%s\n%s", h.video("1"), out)
	}
}

func TestRefreshTimeAndJSON(t *testing.T) {
	r, h := refreshRig(t)
	h.slow = 30 * time.Millisecond
	// Time runs out while the videos are asked about; the next run has them.
	out := r.run("refresh", "--for", "1ns")
	if !strings.Contains(out, "videos: 2 linked, 2 not asked about yet") {
		t.Errorf("%s", out)
	}
	if out := r.run("refresh"); strings.Contains(out, "not asked about yet") {
		t.Errorf("%s", out)
	}
	var got refreshJSON
	out = r.run("refresh", "--json", "--commit", "--yes")
	if err := json.Unmarshal([]byte(out), &got); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	if len(got.Changes) != 4 || len(got.Made) != 2 || got.Genders != "not male" || got.Counts[catalog.Video].Answered != 2 || len(h.writes) != 0 {
		t.Errorf("%s\nwrote %v", out, h.writes)
	}
}

// A video on its way out of the library is not worth the trouble.
func TestRefreshLeavesQuarantineAlone(t *testing.T) {
	r, h := refreshRig(t)
	h.edit("1", func(sc *stash.Scene) { sc.Files[0].Path = "/data/_quarantine/clip.mp4" })
	if out := r.run("refresh"); !strings.Contains(out, "videos: 1 linked") {
		t.Errorf("%s", out)
	}
}
