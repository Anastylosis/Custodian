package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/Anastylosis/Custodian/internal/catalog"
	"github.com/Anastylosis/Custodian/internal/config"
	"github.com/Anastylosis/Custodian/internal/ledger"
	stash "github.com/Anastylosis/stash-go"
)

// Integration test of refresh and its undo against a real, throwaway Stash or
// Cove with at least two videos. It runs only when CUSTODIAN_INT_REFRESH_URL is
// set, with CUSTODIAN_INT_REFRESH_BOX, a stash-box the server is configured
// with, a fake one answering from the JSON list in CUSTODIAN_INT_REFRESH_BOXDB
// (dev/cove/fakebox.py). CUSTODIAN_INT_REFRESH_USER and _PASSWORD say it is a
// Cove.
//
//nolint:gocyclo // one scenario, step by step
func TestIntegrationRefresh(t *testing.T) {
	url, box, db := os.Getenv("CUSTODIAN_INT_REFRESH_URL"), os.Getenv("CUSTODIAN_INT_REFRESH_BOX"), os.Getenv("CUSTODIAN_INT_REFRESH_BOXDB")
	if url == "" {
		t.Skip("CUSTODIAN_INT_REFRESH_URL not set; skipping the refresh integration test")
	}
	user := os.Getenv("CUSTODIAN_INT_REFRESH_USER")
	onCove := user != ""
	old := boxPause
	boxPause = 0
	defer func() { boxPause = old }()
	ctx, dir := context.Background(), t.TempDir()

	text := "stash:\n  url: " + url + "\n"
	if onCove {
		text = "cove:\n  url: " + url + "\n  username: " + user + "\n  password_env: CUSTODIAN_INT_REFRESH_PASSWORD\n"
	}
	// Everything else about the run is in the config too.
	cfgPath := filepath.Join(dir, "config.yaml")
	text += "ledger: " + filepath.Join(dir, "ledger.sqlite") + "\nperformers:\n  not_genders: [male, transgender_male]\ncommands:\n  refresh:\n    endpoint: [" + box + "]\n    max_age: 0s\n"
	if err := os.WriteFile(cfgPath, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	client, err := connect(cfg)
	if err != nil {
		t.Fatal(err)
	}
	lib, err := libraryOf(client)
	if err != nil {
		t.Fatal(err)
	}
	run := func(args ...string) string {
		t.Helper()
		root := NewRootCmd("test", "", "")
		var out bytes.Buffer
		root.SetOut(&out)
		root.SetErr(&out)
		root.SetIn(strings.NewReader(""))
		root.SetArgs(append([]string{"--config", cfgPath}, args...))
		err := root.Execute()
		flagConfigPath = ""
		t.Logf("custodian %s (err %v):\n%s", strings.Join(args, " "), err, out.String())
		if err != nil {
			t.Fatalf("custodian %s: %v", strings.Join(args, " "), err)
		}
		return out.String()
	}
	lastRun := func() string {
		l, err := ledger.OpenForReading(filepath.Join(dir, "ledger.sqlite"))
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = l.Close() }()
		for i, last := int64(1), int64(0); ; i++ {
			r, err := l.RunByID(ctx, i)
			if err != nil {
				t.Fatal(err)
			}
			if r == nil {
				return fmt.Sprint(last)
			}
			if r.Kind == "refresh" {
				last = i
			}
		}
	}
	type row = map[string]any
	says := func(entries ...row) {
		b, _ := json.Marshal(entries)
		if err := os.WriteFile(db, b, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	find := func(kind catalog.Kind, name string) catalog.Entry {
		t.Helper()
		all, err := lib.Entries(ctx, kind)
		if err != nil {
			t.Fatal(err)
		}
		for _, e := range all {
			if e.Name() == name {
				return e
			}
		}
		return catalog.Entry{}
	}
	counts := func() string {
		var out []string
		for _, kind := range []catalog.Kind{catalog.Tag, catalog.Studio, catalog.Performer} {
			all, err := lib.Entries(ctx, kind)
			if err != nil {
				t.Fatal(err)
			}
			for _, e := range all {
				out = append(out, string(kind)+" "+e.Name())
			}
		}
		slices.Sort(out)
		return strings.Join(out, ", ")
	}
	scenes, _, err := client.FindScenes(ctx, stash.SceneFilter{}, 1, 100)
	if err != nil || len(scenes) < 2 {
		t.Fatalf("%d videos, %v", len(scenes), err)
	}
	one, two := scenes[0].ID, scenes[1].ID
	video := func(id string) string {
		t.Helper()
		sc, ok, err := client.FindScene(ctx, id)
		if err != nil || !ok {
			t.Fatalf("video %s: %v", id, err)
		}
		e := catalog.OfScene(sc)
		names := func(f string) string {
			var out []string
			for _, i := range e.Lists[f] {
				out = append(out, i.Name)
			}
			slices.Sort(out)
			return strings.Join(out, ",")
		}
		return e.Text["title"] + "|" + e.Text["date"] + "|" + e.Text["details"] + "|" + names("studio") + "|" + names("performers") + "|" + names("tags")
	}

	// Two empty videos linked to the box, and one tag and one performer of the
	// library's own, which the box knows by link and by name.
	before := counts()
	for id, link := range map[string]string{one: "aaaaaaaa-0000-4000-8000-00000000000a", two: "aaaaaaaa-0000-4000-8000-00000000000b"} {
		if err := client.ClearSceneFields(ctx, id, "title", "date", "details", "studio_id", "performer_ids", "tag_ids"); err != nil {
			t.Fatal(err)
		}
		if err := client.UpdateScene(ctx, stash.SceneUpdate{ID: id, StashIDs: []stash.StashID{{Endpoint: box, ID: link}}}); err != nil {
			t.Fatal(err)
		}
	}
	own := func(kind catalog.Kind, link, name string) string {
		e := catalog.Entry{Kind: kind, ID: link, Fields: catalog.NewFields()}
		e.Put("name", name)
		id, err := lib.Make(ctx, kind, box, e)
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	const (
		tScarlet, tForest = "bbbbbbbb-0000-4000-8000-000000000001", "bbbbbbbb-0000-4000-8000-000000000002"
		sHouse, sCustom   = "cccccccc-0000-4000-8000-000000000001", "cccccccc-0000-4000-8000-000000000002"
		pHester, pRoger   = "dddddddd-0000-4000-8000-000000000001", "dddddddd-0000-4000-8000-000000000002"
		pPearl, pTom      = "dddddddd-0000-4000-8000-000000000003", "dddddddd-0000-4000-8000-000000000004"
	)
	// Cove reads the entry of what is made from the box.
	says(row{"kind": "performer", "id": pHester, "name": "Hester Rig"})
	hesterID := own(catalog.Performer, pHester, "Hester Rig")
	tagID := own(catalog.Tag, tScarlet, "Scarlet Rig")
	start := counts()

	people := []row{
		{"kind": "performer", "id": pHester, "name": "Hester Rig", "gender": "FEMALE", "birth_date": "1981-02-03", "country": "US", "image": true},
		{"kind": "performer", "id": pRoger, "name": "Roger Rig", "gender": "MALE"},
		{"kind": "performer", "id": pPearl, "name": "Pearl Rig", "gender": "TRANSGENDER_FEMALE", "birth_date": "1999-02-03", "aliases": []string{"Little Pearl"}, "image": true},
		{"kind": "performer", "id": pTom, "name": "Tom Rig", "gender": "TRANSGENDER_MALE"},
	}
	studios := []row{
		{"kind": "studio", "id": sHouse, "name": "House Rig", "image": true},
		{"kind": "studio", "id": sCustom, "name": "Custom Rig", "parent": sHouse, "urls": []string{"https://custom.example/"}},
	}
	tag := func(id, name, description string, aliases ...string) row {
		return row{"kind": "tag", "id": id, "name": name, "description": description, "aliases": append([]string{}, aliases...)}
	}
	says(slices.Concat(people, studios, []row{
		tag(tScarlet, "Scarlet Rig", "A letter"), tag(tForest, "Forest Rig", "Trees", "Wood Rig"),
		{"id": "aaaaaaaa-0000-4000-8000-00000000000a", "title": "Harbour", "date": "2020-01-02", "details": "By the sea.", "studio": sCustom,
			"tags": []string{tScarlet, tForest}, "people": []string{pHester, pRoger, pPearl, pTom}},
		{"id": "aaaaaaaa-0000-4000-8000-00000000000b", "title": "Tide", "tags": []string{tForest}, "people": []string{pRoger}},
	})...)

	blank := video(one) + video(two)
	if out := run("refresh"); !strings.Contains(out, "DRY RUN") || video(one)+video(two) != blank || counts() != start {
		t.Fatal("a dry run changed the library")
	}
	run("refresh", "--commit", "--yes")
	first := lastRun()
	if got, want := video(one)+"\n"+video(two), "Harbour|2020-01-02|By the sea.|Custom Rig|Hester Rig,Pearl Rig|Forest Rig,Scarlet Rig\nTide|||||Forest Rig"; got != want {
		t.Errorf("after the first run:\n%s\nwant\n%s", got, want)
	}
	pearl, custom, forest, scarlet, hester := find(catalog.Performer, "Pearl Rig"), find(catalog.Studio, "Custom Rig"), find(catalog.Tag, "Forest Rig"), find(catalog.Tag, "Scarlet Rig"), find(catalog.Performer, "Hester Rig")
	if pearl.Text["gender"] != "transgender_female" || pearl.Text["birthdate"] != "1999-02-03" || pearl.Link(box) != pPearl || pearl.Picture == "" {
		t.Errorf("Pearl was made as %+v", pearl)
	}
	if p := custom.Lists["parent"]; custom.Link(box) != sCustom || len(p) != 1 || p[0].Name != "House Rig" || find(catalog.Studio, "House Rig").Link(box) != sHouse {
		t.Errorf("the studio was made as %+v", custom)
	}
	if forest.Text["description"] != "Trees" || forest.Link(box) != tForest || scarlet.Text["description"] != "A letter" {
		t.Errorf("the tags are %+v and %+v", forest, scarlet)
	}
	if hester.ID != hesterID || hester.Text["birthdate"] != "1981-02-03" || hester.Text["gender"] != "female" || hester.Picture == "" {
		t.Errorf("Hester is %+v", hester)
	}
	// In step: a second run has nothing to do.
	if out := run("refresh", "--commit", "--yes"); !strings.Contains(out, "changed: 0, made: 0") {
		t.Error("the library is not in step after a refresh")
	}

	// A month on: the box retitles, renames a tag and takes one off; the
	// details were rewritten here.
	mine := "My own words."
	if err := client.UpdateScene(ctx, stash.SceneUpdate{ID: one, Details: &mine}); err != nil {
		t.Fatal(err)
	}
	people[0]["birth_date"] = "1981-02-04"
	studios[1]["name"] = "Customs Rig"
	says(slices.Concat(people, studios, []row{
		tag(tScarlet, "Crimson Rig", "A letter", "Scarlet Rig"), tag(tForest, "Forest Rig", "Trees", "Wood Rig"),
		{"id": "aaaaaaaa-0000-4000-8000-00000000000a", "title": "Harbour Lights", "date": "2020-01-02", "details": "By the big sea.", "studio": sCustom,
			"tags": []string{tScarlet}, "people": []string{pHester, pRoger, pPearl, pTom}},
		{"id": "aaaaaaaa-0000-4000-8000-00000000000b", "title": "Tide", "tags": []string{tForest}, "people": []string{pRoger}},
	})...)
	monthOn := video(one)
	out := run("refresh", "--commit", "--yes", "--differences")
	second := lastRun()
	if got, want := video(one), "Harbour Lights|2020-01-02|My own words.|Customs Rig|Hester Rig,Pearl Rig|Crimson Rig"; got != want || !strings.Contains(out, "changed on both sides") {
		t.Errorf("after the second run:\n%s\nwant\n%s", got, want)
	}
	if e := find(catalog.Tag, "Crimson Rig"); e.ID != tagID || len(e.Lists["aliases"]) != 1 {
		t.Errorf("the renamed tag is %+v", e)
	}
	if e := find(catalog.Performer, "Hester Rig"); e.Text["birthdate"] != "1981-02-04" {
		t.Errorf("Hester is %+v", e)
	}
	if out := run("refresh", "--commit", "--yes"); !strings.Contains(out, "changed: 0, made: 0") {
		t.Error("the library is not in step after the second refresh")
	}

	run("undo", "--run", second, "--commit", "--yes")
	if got := video(one); got != monthOn {
		t.Errorf("after the undo:\n%s\nwant\n%s", got, monthOn)
	}
	run("undo", "--run", first, "--commit", "--yes")
	if got := counts(); got != start {
		t.Errorf("after both undos the library has\n%s\nwant\n%s", got, start)
	}
	if got := video(one); got != "||My own words.|||" {
		t.Errorf("after both undos the video has %s", got)
	}
	if e := find(catalog.Performer, "Hester Rig"); e.Text["birthdate"] != "" {
		t.Errorf("Hester is %+v", e)
	}

	for kind, id := range map[catalog.Kind]string{catalog.Performer: hesterID, catalog.Tag: tagID} {
		if err := lib.Delete(ctx, kind, id); err != nil {
			t.Error(err)
		}
	}
	if got := counts(); got != before {
		t.Errorf("left behind: %s, was %s", got, before)
	}
}
