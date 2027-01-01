package organize

import (
	"context"
	"strings"
	"testing"

	"github.com/Anastylosis/Custodian/internal/config"
	stash "github.com/Anastylosis/stash-go"
)

func TestStudioPath(t *testing.T) {
	chain := func(names ...string) *stash.Studio {
		var st *stash.Studio
		for _, n := range names {
			st = &stash.Studio{Name: n, ParentStudio: st}
		}
		return st
	}
	cfg := &config.OrganizeConfig{BaseDir: "/m", PathTemplate: "{studio_path}/{performer}/{title}.{ext}", SpaceChar: ".", FolderSpaceChar: " "}
	f := &stash.File{Basename: "x.mp4"}
	for _, c := range []struct {
		studio    *stash.Studio
		performer string
		want, why string
	}{
		{chain("Big Net", "Sub A/B"), "Ann", "/m/Big Net/Sub A-B/Ann/T.T.mp4", ""},
		{chain("Solo"), "Ann", "/m/Solo/Ann/T.T.mp4", ""},
		{chain("Same", "same"), "Ann", "/m/same/Ann/T.T.mp4", ""},
		{chain("???", "Sub"), "Ann", "", "empty after sanitising"},
		{chain("Big Net", "Sub"), "", "", "{performer} is missing"},
		{nil, "Ann", "", "{studio_path} is missing"},
	} {
		sc := &stash.Scene{ID: "1", Title: "T T", Studio: c.studio}
		if c.performer != "" {
			sc.Performers = performers(c.performer)
		}
		got, why := ComputeTargetPath(sc, f, cfg)
		if got != c.want || !strings.Contains(why, c.why) || (c.why == "") != (why == "") {
			t.Errorf("%+v: %q %q, want %q %q", c.studio, got, why, c.want, c.why)
		}
	}
}

type studioList []stash.Studio

func (s studioList) FindStudios(_ context.Context, _ stash.StudioFilter, page, _ int) ([]stash.Studio, int, error) {
	if page > 1 {
		return nil, len(s), nil
	}
	return s, len(s), nil
}

func TestStudioPaths(t *testing.T) {
	up := func(id string) *stash.Studio { return &stash.Studio{ID: id} }
	list := studioList{{ID: "1", Name: "Top"}, {ID: "2", Name: "Mid", ParentStudio: up("1")}, {ID: "3", Name: "Low", ParentStudio: up("2")},
		{ID: "4", Name: "Ring A", ParentStudio: up("5")}, {ID: "5", Name: "Ring B", ParentStudio: up("4")}}
	got, err := StudioPaths(context.Background(), &config.OrganizeConfig{PathTemplate: "{studio_path}/{title}.{ext}"}, list)
	if err != nil || strings.Join(got["3"], "/") != "Top/Mid/Low" || strings.Join(got["1"], "/") != "Top" || len(got["4"]) != maxStudioDepth {
		t.Errorf("%v %v", got, err)
	}
	if got, err := StudioPaths(context.Background(), &config.OrganizeConfig{PathTemplate: "{studio}/{title}.{ext}"}, nil); got != nil || err != nil {
		t.Errorf("asked without need: %v %v", got, err)
	}
}
