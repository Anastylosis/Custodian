package ledger

import (
	"context"
	"slices"
	"testing"

	stash "github.com/Anastylosis/stash-go"
)

// QuarantineDirs fences a folder only while a file apply moved there is still in it.
func TestQuarantineDirsFenceOnlyWhatStillHoldsAFile(t *testing.T) {
	yes, no := true, false
	type mv struct {
		kind, file, from, to string
		ok                   *bool
	}
	cases := []struct {
		name  string
		moves []mv
		live  map[string]string // file id -> live path now
		want  []string
	}{
		{"moved and there", []mv{{"move", "1", "/lib/a.mp4", "/q/a.mp4", &yes}}, map[string]string{"1": "/q/a.mp4"}, []string{"/q"}},
		{"windows notation", []mv{{"move", "1", `D:\lib\a.mp4`, `D:\_q\a.mp4`, &yes}}, map[string]string{"1": `D:\_q\a.mp4`}, []string{`D:\_q`}},
		{"re-created under a new id at the same path", []mv{{"move", "1", "/lib/a.mp4", "/q/a.mp4", &yes}}, map[string]string{"9": "/q/a.mp4"}, []string{"/q"}},
		{"renamed inside quarantine", []mv{{"move", "1", "/lib/a.mp4", "/q/a.mp4", &yes}}, map[string]string{"1": "/q/a (1).mp4"}, []string{"/q"}},
		{"outcome never stamped, file there", []mv{{"move", "1", "/lib/a.mp4", "/q/a.mp4", nil}}, map[string]string{"1": "/q/a.mp4"}, []string{"/q"}},
		{"move refused", []mv{{"move", "1", "/lib/a.mp4", "/data/videos/a.mp4", &no}}, map[string]string{"1": "/lib/a.mp4"}, nil},
		{"undone", []mv{{"move", "1", "/lib/a.mp4", "/data/videos/a.mp4", &yes}, {"undo:move", "1", "/data/videos/a (1).mp4", "/lib/a.mp4", &yes}}, map[string]string{"1": "/lib/a.mp4"}, nil},
		{"rescued by hand into the library", []mv{{"move", "1", "/lib/a.mp4", "/q/a.mp4", &yes}}, map[string]string{"1": "/lib/studio/a.mp4"}, nil},
		{"quarantined again after undo", []mv{{"move", "1", "/lib/a.mp4", "/q/a.mp4", &yes}, {"undo:move", "1", "/q/a.mp4", "/lib/a.mp4", &yes}, {"move", "1", "/lib/a.mp4", "/q/a.mp4", &yes}}, map[string]string{"1": "/q/a.mp4"}, []string{"/q"}},
		{"file gone from Stash", []mv{{"move", "1", "/lib/a.mp4", "/q/a.mp4", &yes}}, nil, nil},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			ctx := context.Background()
			l := newTestLedger(t)
			sync, err := l.BeginRun(ctx, "full", "")
			if err != nil {
				t.Fatal(err)
			}
			var scenes []stash.Scene
			for id, p := range c.live {
				scenes = append(scenes, stash.Scene{ID: "s" + id, Files: []stash.File{fileWithPhash(id, p, 1, "")}})
			}
			if err := l.UpsertScenes(ctx, sync, scenes); err != nil {
				t.Fatal(err)
			}
			for _, m := range c.moves {
				kind := "apply"
				if m.kind != "move" {
					kind = "undo"
				}
				run, err := l.BeginRun(ctx, kind, "")
				if err != nil {
					t.Fatal(err)
				}
				id, err := l.AppendMutation(ctx, Mutation{RunID: run, Kind: m.kind, Target: "file " + m.file, From: m.from, To: m.to})
				if err != nil {
					t.Fatal(err)
				}
				if m.ok != nil {
					if err := l.MarkMutation(ctx, id, *m.ok, ""); err != nil {
						t.Fatal(err)
					}
				}
			}
			got, err := l.QuarantineDirs(ctx)
			if err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(got, c.want) {
				t.Errorf("QuarantineDirs = %q, want %q", got, c.want)
			}
		})
	}
}
