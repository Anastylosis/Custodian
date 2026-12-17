package reclaim

import (
	"strings"
	"testing"
	"time"

	stash "github.com/Anastylosis/stash-go"
)

// A held quarantined group's message must name a command that acts on it:
// plan skips applied groups and dismiss refuses them, so only undo (or
// groups complete, for a runtime) gets it out.
func TestPruneHintsNameACommandThatActs(t *testing.T) {
	cases := map[string][]float64{
		"loser never probed":     {1800, 0},
		"keeper never probed":    {0, 1800},
		"keeper short of a copy": {1500, 1800},
	}
	for name, d := range cases {
		t.Run(name, func(t *testing.T) {
			scenes := []stash.Scene{
				scene("10", "/data/keep/a.mp4", 4<<30, withOshash("aaaaaaaaaaaaaaaa"), withDur(d[0])),
				scene("11", "/data/_quarantine/b.mp4", 2<<30, withOshash("bbbbbbbbbbbbbbbb"), withDur(d[1]), withTag(DefaultTag)),
			}
			_, c := newFakeStash(t, scenes...)
			l := newLedger(t)
			sig := "aaaaaaaaaaaaaaaa+bbbbbbbbbbbbbbbb"
			quarantinedGroup(t, l, sig, "10", scenes, 60*24*time.Hour)
			rep, err := Prune(t.Context(), c, l, PruneOptions{})
			if err != nil {
				t.Fatal(err)
			}
			r := rep.Groups[0].Reason
			if !rep.Groups[0].Skipped || !strings.Contains(r, "custodian undo "+sig) {
				t.Errorf("reason %q: want the group held, naming undo", r)
			}
			for _, dead := range []string{"groups dismiss", "then `custodian plan`"} {
				if strings.Contains(r, dead) {
					t.Errorf("reason %q names %q, which refuses a quarantined group", r, dead)
				}
			}
		})
	}
}
