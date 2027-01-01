package cli

import (
	"context"
	"regexp"
	"strings"
	"testing"

	"github.com/Anastylosis/Custodian/internal/config"
	"github.com/Anastylosis/Custodian/internal/server"
	stash "github.com/Anastylosis/stash-go"
)

// fixRig is the audit's library after a lookup, with a length that is off on
// scene 1 and a studio missing on scene 2.
func fixRig(t *testing.T) *auditRig {
	r := newAuditRig(t)
	r.srv.multi["1"][0].Duration = 600
	r.srv.multi["2"][0].Studio = &stash.ScrapedStudio{Name: "Scarlet"}
	if _, got := r.found("--lookup"); got != "1 length, 2 studio, 2 performer-extra, 3 name-says" {
		t.Fatal(got)
	}
	return r
}

var takeBack = regexp.MustCompile(`custodian undo --run (\d+)`)

// fixed commits a fix and returns its run.
func (r *auditRig) fixed(args ...string) string {
	r.t.Helper()
	out := r.run(append([]string{"audit", "fix", "--commit", "--yes"}, args...)...)
	m := takeBack.FindStringSubmatch(out)
	if m == nil {
		r.t.Fatalf("no run in\n%s", out)
	}
	return m[1]
}

func TestAuditFix(t *testing.T) {
	r := fixRig(t)
	before := r.srv.all()

	out := r.run("audit", "fix", "--check", "studio,performer-extra,name-says,length")
	for _, want := range []string{
		"  2  One Too Many\n", "performers: - Pearl Prynne (p2)", "studio: none → Scarlet (s1)", "performers: + Hester Prynne (p1)",
		"left: length: which side is wrong takes a look at both; name the id 1 to do it", "would change: 2, left alone: 1, failed: 0", "DRY RUN",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("no %q in\n%s", want, out)
		}
	}
	if len(r.srv.writes) != 0 {
		t.Fatalf("a dry run wrote %v", r.srv.writes)
	}

	run := r.fixed("--check", "studio,performer-extra,name-says,length")
	if sc := r.srv.scenes["2"]; len(sc.Performers) != 1 || sc.Performers[0].ID != "p1" || sc.Studio == nil || sc.Studio.ID != "s1" {
		t.Errorf("scene 2: %+v", sc)
	}
	// The ledger knows without a sync.
	if _, got := r.found(); got != "1 length" {
		t.Errorf("after the fix: %s", got)
	}

	// Named, the link goes, and it was the only one.
	unlink := r.fixed("1", "--check", "length")
	if got := r.srv.scenes["1"].StashIDs; len(got) != 0 {
		t.Errorf("links: %v", got)
	}

	if out := r.run("undo", "--run", run); !strings.Contains(out, "performers: + Pearl Prynne") && !strings.Contains(out, "performers: + p2") || !strings.Contains(out, "DRY RUN") {
		t.Errorf("undo, dry:\n%s", out)
	}
	r.run("undo", "--run", run, "--commit", "--yes")
	r.run("undo", "--run", unlink, "--commit", "--yes")
	if got := r.srv.all(); got != before {
		t.Errorf("after both undos:\n%s\nwant\n%s", got, before)
	}
	n := len(r.srv.writes)
	if out := r.run("undo", "--run", run, "--commit", "--yes"); !strings.Contains(out, "are as they were before") || len(r.srv.writes) != n {
		t.Errorf("undone twice:\n%s", out)
	}
}

func TestAuditFixLeavesWhatChanged(t *testing.T) {
	r := fixRig(t)
	r.srv.edit("2", func(sc *stash.Scene) { sc.Performers = sc.Performers[1:] })
	out := r.run("audit", "fix", "--check", "performer-extra", "--commit", "--yes")
	if !strings.Contains(out, `its performers changed since the last sync`) || len(r.srv.writes) != 0 {
		t.Errorf("%v\n%s", r.srv.writes, out)
	}
	run := r.fixed("--check", "name-says")
	r.srv.edit("3", func(sc *stash.Scene) {
		sc.Performers = append(sc.Performers, stash.Performer{ID: "p2", Name: "Pearl Prynne"})
	})
	out = r.run("undo", "--run", run, "--commit", "--yes")
	if !strings.Contains(out, "its performers changed since the fix, and stay as they are") || len(r.srv.scenes["3"].Performers) != 2 {
		t.Errorf("%s", out)
	}
}

// A change between what was shown and the write is not written over.
func TestAuditFixWritesWhatItShowed(t *testing.T) {
	r := fixRig(t)
	srv := &secondLook{memServer: r.srv, id: "3", then: func() {
		r.srv.edit("3", func(sc *stash.Scene) { sc.Performers = []stash.Performer{{ID: "p2", Name: "Pearl Prynne"}} })
	}}
	connect = func(*config.Config) (server.Server, error) { return srv, nil }
	out := r.run("audit", "fix", "--check", "name-says", "--commit", "--yes")
	if !strings.Contains(out, "left: 3 changed since it was shown") || len(r.srv.writes) != 0 {
		t.Errorf("%v\n%s", r.srv.writes, out)
	}
}

// secondLook runs then before the scene is read a second time.
type secondLook struct {
	*memServer
	id    string
	looks int
	then  func()
}

func (s *secondLook) FindScene(ctx context.Context, id string) (*stash.Scene, bool, error) {
	if id == s.id {
		if s.looks++; s.looks == 2 {
			s.then()
		}
	}
	return s.memServer.FindScene(ctx, id)
}

func TestAuditFixRefuses(t *testing.T) {
	r := fixRig(t)
	for want, args := range map[string][]string{
		"say with --check":     {},
		"no check is called":   {"--check", "size"},
		"another copy":         {"--check", "studio,damaged"},
		"merge the two":        {"--check", "same-person"},
		"custodian identify":   {"--check", "bare"},
		"no finding of length": {"2", "--check", "length"},
	} {
		if out, err := r.try(append([]string{"audit", "fix"}, args...)...); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%v: %v\n%s", args, err, out)
		}
	}
	// Settled is settled.
	r.run("audit", "ok", "3", "name-says")
	if out := r.run("audit", "fix", "--check", "name-says", "--commit", "--yes"); !strings.Contains(out, "would change: 0") || len(r.srv.writes) != 0 {
		t.Errorf("%s", out)
	}
	// Without a yes nothing happens.
	if out, _ := r.try("audit", "fix", "--check", "studio", "--commit"); len(r.srv.writes) != 0 {
		t.Errorf("%s", out)
	}
}

func TestMCPFix(t *testing.T) {
	lab, s := newMCPWorld(t, false, nil, config.MCPLedger, config.MCPIdentify, config.MCPApply)
	s.put(t, "30", "/data/keep/Hester Prynne - Harbour.mp4", 500, func(sc *stash.Scene) { sc.Title = "Harbour" })
	s.put(t, "31", "/data/keep/Hester Prynne - Tide.mp4", 500, func(sc *stash.Scene) { sc.Title = "Tide" })
	run[mcpSynced](t, lab, toolSync, toolArgs{})
	lab.wantCode(t, "say with check", toolFixPreview, toolArgs{})
	lab.wantCode(t, "another copy", toolFixPreview, toolArgs{"check": "damaged"})
	lab.wantCode(t, "no finding", toolFixPreview, toolArgs{"check": "name-says", "ids": []string{"nope"}})
	p := run[mcpPreviewOf[mcpFixEntry]](t, lab, toolFixPreview, toolArgs{"check": "name-says"})
	if p.Total != 2 || p.Acts != 2 || len(s.writes) != 0 || !strings.Contains(mustJSON(p.Entries[0].Changes), "Hester Prynne") || !strings.Contains(p.Apply, toolFixApply) {
		t.Fatalf("%s", mustJSON(p))
	}
	s.edit("31", func(sc *stash.Scene) { sc.Performers = []stash.Performer{{ID: "p2", Name: "Pearl Prynne"}} })
	c := run[mcpChanges](t, lab, toolFixApply, toolArgs{"preview_id": p.PreviewID})
	if c.Counts[didIt] != 1 || c.Counts[didChange] != 1 || len(s.scenes["30"].Performers) != 1 || s.scenes["31"].Performers[0].ID != "p2" || !strings.Contains(c.Undo, "undo --run") {
		t.Errorf("%s", mustJSON(c))
	}
	lab.wantCode(t, "corrected details", toolUndoPreview, toolArgs{"run": c.Run})
	lab.wantCode(t, "preview_gone", toolFixApply, toolArgs{"preview_id": p.PreviewID})
}
