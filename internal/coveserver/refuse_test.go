package coveserver

import (
	"testing"

	stash "github.com/Anastylosis/stash-go"
)

func TestFieldsCoveCannotTakeAreRefused(t *testing.T) {
	date := "2020-01-02"
	for _, u := range []stash.SceneUpdate{
		{ProductionDate: &date},
		{Groups: []stash.SceneGroupInput{{GroupID: "1"}}},
		{CustomFields: &stash.CustomFieldsUpdate{Partial: map[string]any{"a": "b"}}},
	} {
		if refuseUnrepresentable(u) == nil {
			t.Errorf("%+v would be dropped without a word", u)
		}
	}
	if err := refuseUnrepresentable(stash.SceneUpdate{Date: &date}); err != nil {
		t.Error(err)
	}
}
