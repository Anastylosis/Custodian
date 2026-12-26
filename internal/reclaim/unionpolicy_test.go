package reclaim

import (
	"encoding/json"
	"maps"
	"reflect"
	"slices"
	"strings"
	"testing"

	stash "github.com/Anastylosis/stash-go"
)

// Every field the union can send must be one undo has a record of.
func TestUnionSendsOnlyWhatUndoRecords(t *testing.T) {
	rating, index := 80, 2
	loser := stash.Scene{
		ID: "2", Title: "a title", Code: "X-1", Date: "2020-01-02", ProductionDate: "2019-12-01",
		Details: "text", Director: "someone", Rating100: &rating, Organized: true,
		URLs:         []string{"https://example.test/1"},
		Studio:       &stash.Studio{ID: "3"},
		Tags:         []stash.Tag{{ID: "4"}},
		Performers:   []stash.Performer{{ID: "5"}},
		Galleries:    []stash.Gallery{{ID: "6"}},
		StashIDs:     []stash.StashID{{Endpoint: "https://box.test/graphql", ID: "7"}},
		Groups:       []stash.SceneGroup{{Group: stash.Group{ID: "8"}, SceneIndex: &index}},
		CustomFields: map[string]any{"shelf": "top"},
	}
	update, _ := stash.Union(stash.Scene{ID: "1"}, []stash.Scene{loser}, stash.DefaultUnionPolicy())
	raw, err := json.Marshal(update)
	if err != nil {
		t.Fatal(err)
	}
	var sent map[string]json.RawMessage
	if err := json.Unmarshal(raw, &sent); err != nil {
		t.Fatal(err)
	}
	delete(sent, "id")
	recorded := map[string]bool{}
	for _, f := range unionFields(update) {
		recorded[f] = true
	}
	for f := range sent {
		if !recorded[f] {
			t.Errorf("the union sends %s, which undo has no record of", f)
		}
	}
	// A field new to the policy belongs in loser above, and in fieldSnapshot.
	if want := reflect.TypeFor[stash.UnionPolicy]().NumField(); len(recorded) != want {
		t.Errorf("the union carried %d fields of the policy's %d: %v", len(recorded), want, unionFields(update))
	}
}

func TestUndoTakesBackEveryFieldTheUnionCarried(t *testing.T) {
	rating, one, two := 80, 1, 2
	keep := scene("10", "/data/keep/best.mp4", 4<<30)
	keep.Groups = []stash.SceneGroup{{Group: stash.Group{ID: "g1"}, SceneIndex: &one}}
	keep.CustomFields = map[string]any{"shelf": "keeper's own"}
	lose := scene("11", "/data/tmp/worse.mp4", 2<<30)
	lose.ProductionDate, lose.Rating100 = "2019-12-01", &rating
	lose.Groups = []stash.SceneGroup{{Group: stash.Group{ID: "g2"}, SceneIndex: &two}}
	lose.CustomFields = map[string]any{"shelf": "loser's", "source": "disc", "disc": 3, "seen": true}
	f, c := newFakeStash(t, keep, lose)
	l := newLedger(t)
	seedGroups(t, l, planned{sig1, "10", []stash.Scene{keep, lose}})
	if _, err := Apply(t.Context(), c, l, Options{Commit: true, BackupDir: t.TempDir()}); err != nil {
		t.Fatal(err)
	}
	got, _ := f.scene("10")
	if got.ProductionDate != "2019-12-01" || len(got.Groups) != 2 || got.Rating100 == nil ||
		got.CustomFields["shelf"] != "keeper's own" || got.CustomFields["source"] != "disc" || len(got.CustomFields) != 4 {
		t.Fatalf("keeper after apply = %+v", got)
	}

	// The operator corrects one of the carried fields: undo leaves it.
	f.mu.Lock()
	got.CustomFields = maps.Clone(got.CustomFields)
	got.CustomFields["source"] = "tape"
	f.scenes["10"] = got
	f.mu.Unlock()

	rep, err := Undo(t.Context(), c, l, UndoOptions{Signature: sig1, Commit: true})
	if err != nil {
		t.Fatal(err)
	}
	got, _ = f.scene("10")
	if got.ProductionDate != "" || got.Rating100 != nil || !sameGroups(groupsOf(got.Groups), groupsOf(keep.Groups)) {
		t.Errorf("keeper after undo = %+v, want its own production date, rating and groups", got)
	}
	want := map[string]any{"shelf": "keeper's own", "source": "tape"}
	if !reflect.DeepEqual(got.CustomFields, want) {
		t.Errorf("custom fields after undo = %v, want %v", got.CustomFields, want)
	}
	if !strings.Contains(rep.String(), `custom field "source": edited since apply`) {
		t.Errorf("the report does not name the field left alone:\n%s", rep.String())
	}
}

func TestDiffRestoreGroups(t *testing.T) {
	one, two := 1, 2
	in := func(id string, i *int) stash.SceneGroup {
		return stash.SceneGroup{Group: stash.Group{ID: id}, SceneIndex: i}
	}
	after := fieldSnapshot{Groups: []stash.SceneGroupInput{{GroupID: "a", SceneIndex: &one}}}
	_, cleared, _, _ := diffRestore(&stash.Scene{Groups: []stash.SceneGroup{in("a", &one)}}, fieldSnapshot{}, after)
	if !slices.Contains(cleared, "groups") {
		t.Errorf("cleared = %v, want groups emptied", cleared)
	}
	_, cleared, restored, notes := diffRestore(&stash.Scene{Groups: []stash.SceneGroup{in("a", &two)}}, fieldSnapshot{}, after)
	if len(cleared)+len(restored) != 0 || !containsSubstring(notes, "groups: edited") {
		t.Errorf("a moved scene: cleared %v restored %v notes %v", cleared, restored, notes)
	}
}
