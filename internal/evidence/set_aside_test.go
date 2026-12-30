package evidence

import (
	"context"
	"slices"
	"testing"

	"github.com/Anastylosis/Custodian/internal/ledger"
	stash "github.com/Anastylosis/stash-go"
)

// Copies 1 and 2 are settled, 2 in quarantine; copy 3 turns up. It is judged
// against 1 alone, by every generator, until 2 is moved back.
func TestAQuarantinedCopyIsNotGroupedAgain(t *testing.T) {
	sid := stash.StashID{Endpoint: "https://box.test/graphql", ID: "same"}
	name := func(id, dir string) string { return dir + "/2024-05-06_Jane.Doe-A.Fine.Day_" + id + ".mp4" }
	at := func(id, dir string, ids ...stash.StashID) stash.Scene {
		sc := fixtureScene(id, 1000, 900, "h"+id, ids...)
		sc.Title, sc.Date = "A Fine Day", "2024-05-06"
		sc.Files[0].Path = name("1080p", dir+"/"+id)
		sc.Files[0].Basename = "2024-05-06_Jane.Doe-A.Fine.Day_1080p.mp4"
		return sc
	}
	for _, tc := range []struct {
		gen Generator
		ids []stash.StashID
	}{{StashIDGenerator{}, []stash.StashID{sid}}, {FilenameGenerator{}, nil}, {TitleDateGenerator{}, nil}} {
		t.Run(tc.gen.Name(), func(t *testing.T) {
			ctx := context.Background()
			l := newTestLedger(t)
			seedScenes(t, l, []stash.Scene{at("1", "/data/a", tc.ids...), at("2", "/data/_quarantine", tc.ids...)})
			scan := func() Summary {
				t.Helper()
				sum, err := Run(ctx, l, []Generator{tc.gen}, Policy{Tolerance: DefaultTolerance})
				if err != nil {
					t.Fatal(err)
				}
				return sum
			}
			scan()
			if err := l.SetChoice(ctx, "h1+h2", "1", []string{"2"}, nil); err != nil {
				t.Fatal(err)
			}
			run, err := l.BeginRun(ctx, "apply", "")
			if err != nil {
				t.Fatal(err)
			}
			files, err := l.PrimaryFiles(ctx, []string{"2"})
			if err != nil {
				t.Fatal(err)
			}
			fileID := at("2", "x").Files[0].ID
			if err := l.RecordApplied(ctx, "h1+h2", ledger.AppliedFile{SceneID: "2", FileID: fileID, Path: files["2"].Path}); err != nil {
				t.Fatal(err)
			}
			if err := l.SetOutcome(ctx, "h1+h2", ledger.VerdictQuarantined, run); err != nil {
				t.Fatal(err)
			}

			third := at("3", "/data/b", tc.ids...)
			seedScenes(t, l, []stash.Scene{at("1", "/data/a", tc.ids...), at("2", "/data/_quarantine", tc.ids...), third})
			if sum := scan(); sum.Settled != 1 {
				t.Errorf("Settled = %d, want 1", sum.Settled)
			}
			if g, ok, err := l.GroupBySignature(ctx, "h1+h3"); err != nil || !ok || !slices.Equal(g.SceneIDs, []string{"1", "3"}) {
				t.Errorf("group h1+h3 = %+v, %v, %v; want scenes 1 and 3", g, ok, err)
			}

			seedScenes(t, l, []stash.Scene{at("1", "/data/a", tc.ids...), at("2", "/data/c", tc.ids...), third})
			scan()
			if _, ok, err := l.GroupBySignature(ctx, "h1+h2+h3"); err != nil || !ok {
				t.Errorf("a copy moved back is not grouped: %v, %v", ok, err)
			}
		})
	}
}
