package reclaim

import (
	"encoding/json"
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
	update, _ := stash.Union(stash.Scene{ID: "1"}, []stash.Scene{loser}, unionPolicy())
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
	if len(recorded) != 13 {
		t.Errorf("the union carries %d fields, want 13: %v", len(recorded), unionFields(update))
	}
}
