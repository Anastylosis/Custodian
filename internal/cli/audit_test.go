package cli

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Anastylosis/Custodian/internal/audit"
	"github.com/Anastylosis/Custodian/internal/config"
	"github.com/Anastylosis/Custodian/internal/server"
	stash "github.com/Anastylosis/stash-go"
)

// auditRig is a small library on disk, its server, and a way to run commands.
type auditRig struct {
	t   *testing.T
	srv *memServer
	dir string
}

func auditClip(media int) []byte {
	var b []byte
	for _, x := range []struct {
		kind string
		n    int
	}{{"ftyp", 8}, {"moov", 30}, {"mdat", media}} {
		b = binary.BigEndian.AppendUint32(b, uint32(8+x.n))
		b = append(append(b, x.kind...), make([]byte, x.n)...)
	}
	return b
}

func newAuditRig(t *testing.T) *auditRig {
	t.Helper()
	dir := t.TempDir()
	r := &auditRig{t: t, dir: dir, srv: &memServer{lib: filepath.Join(dir, "lib"), scenes: map[string]stash.Scene{}, multi: map[string][]stash.ScrapedScene{}}}
	const box = "https://box.example/graphql"
	hester, pearl := stash.Performer{ID: "p1", Name: "Hester Prynne"}, stash.Performer{ID: "p2", Name: "Pearl Prynne"}
	for id, sc := range map[string]stash.Scene{
		"1": {Title: "Fine", Performers: []stash.Performer{hester}},
		"2": {Title: "One Too Many", Performers: []stash.Performer{hester, pearl}},
		"3": {Title: "Unlinked"},
	} {
		sc.ID = id
		p := "/data/" + id + "/clip.mp4"
		if id == "3" {
			p = "/data/3/Hester Prynne - Unlinked.mp4"
		} else {
			sc.StashIDs = []stash.StashID{{Endpoint: box, ID: "r" + id}}
			r.srv.multi[id] = []stash.ScrapedScene{{RemoteSiteID: "r" + id, Title: sc.Title, Duration: 60,
				Performers: []stash.ScrapedPerformer{{Name: "Hester Prynne", RemoteSiteID: "h"}}}}
		}
		body := auditClip(500)
		if err := os.MkdirAll(filepath.Dir(r.srv.disk(p)), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(r.srv.disk(p), body, 0o600); err != nil {
			t.Fatal(err)
		}
		sc.Files = []stash.File{{ID: "f" + id, Path: p, Basename: filepath.Base(p), Size: int64(len(body)), Duration: 60, ModTime: "2026-01-01T00:00:00Z",
			Fingerprints: []stash.Fingerprint{{Type: "oshash", Value: "aaaaaaaaaaaaaaa" + id}}}}
		r.srv.scenes[id] = sc
	}
	cfg := fmt.Sprintf("stash:\n  url: http://localhost:1\nsidecars:\n  enabled: true\n  access: local\n  path_map:\n    - stash: /data\n      local: %q\n", r.srv.lib)
	if err := os.WriteFile(filepath.Join(dir, "config.yaml"), []byte(cfg), 0o600); err != nil {
		t.Fatal(err)
	}
	old := connect
	connect = func(*config.Config) (server.Server, error) { return r.srv, nil }
	t.Cleanup(func() { connect = old })
	r.run("sync")
	return r
}

func (r *auditRig) try(args ...string) (string, error) {
	r.t.Helper()
	root := NewRootCmd("test", "", "")
	var out, errOut bytes.Buffer
	root.SetOut(&out)
	root.SetErr(&errOut)
	root.SetIn(strings.NewReader(""))
	root.SetArgs(append(args, "--config", filepath.Join(r.dir, "config.yaml"), "--ledger", filepath.Join(r.dir, "ledger.sqlite")))
	err := root.ExecuteContext(context.Background())
	return out.String(), err
}

func (r *auditRig) run(args ...string) string {
	r.t.Helper()
	out, err := r.try(args...)
	if err != nil {
		r.t.Fatalf("%v: %v\n%s", args, err, out)
	}
	return out
}

// found runs audit --json and gives "id check" of each finding.
func (r *auditRig) found(args ...string) (audit.Report, string) {
	r.t.Helper()
	var rep audit.Report
	out := r.run(append([]string{"audit", "--json"}, args...)...)
	if err := json.Unmarshal([]byte(out), &rep); err != nil {
		r.t.Fatalf("%v\n%s", err, out)
	}
	var ids []string
	for _, f := range rep.Findings {
		ids = append(ids, f.ID+" "+f.Check)
	}
	return rep, strings.Join(ids, ", ")
}

func TestAuditCommand(t *testing.T) {
	r := newAuditRig(t)
	before := r.srv.all()
	rep, got := r.found()
	if got != "3 name-says" || rep.Unasked != 2 || rep.Answered != 0 || rep.Files != 0 {
		t.Errorf("before a lookup: %s %+v", got, rep)
	}
	rep, got = r.found("--lookup")
	if got != "2 performer-extra, 3 name-says" || rep.Unasked != 0 || rep.Answered != 2 {
		t.Errorf("after the lookup: %s %+v", got, rep)
	}

	// An answer is kept, and asked for again only with --refresh.
	r.srv.multi["2"][0].Performers = append(r.srv.multi["2"][0].Performers, stash.ScrapedPerformer{Name: "Pearl Prynne"})
	if _, got = r.found("--lookup", "--check", "performer-extra"); got != "2 performer-extra" {
		t.Errorf("asked again: %s", got)
	}
	if _, got = r.found("--lookup", "--refresh", "--check", "performer-extra"); got != "" {
		t.Errorf("refreshed: %s", got)
	}
	if _, got = r.found("--performer", "hester prynne"); got != "" {
		t.Errorf("one performer's videos: %s", got)
	}

	// Damage, found once and gone when the file is whole again.
	clip := r.srv.disk("/data/1/clip.mp4")
	whole, err := os.ReadFile(clip)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(clip, whole[:len(whole)-100], 0o600); err != nil {
		t.Fatal(err)
	}
	rep, got = r.found("--files", "--check", "damaged")
	if got != "1 damaged" || rep.Files != 3 {
		t.Errorf("a cut file: %s %+v", got, rep)
	}
	if err := os.WriteFile(clip, whole, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, got = r.found("--files=quick", "--check", "damaged"); got != "" {
		t.Errorf("a whole file again: %s", got)
	}

	if out := r.run("status"); !strings.Contains(out, "last audit:") || !strings.Contains(out, "findings; ") {
		t.Errorf("status:\n%s", out)
	}
	if after := r.srv.all(); after != before || len(r.srv.writes) != 0 {
		t.Errorf("the library was changed: %v", r.srv.writes)
	}
}

func TestAuditSettles(t *testing.T) {
	r := newAuditRig(t)
	if out := r.run("audit", "ok", "--list"); !strings.Contains(out, "no finding") {
		t.Errorf("empty list: %s", out)
	}
	if out := r.run("audit", "ok", "3", "name-says"); !strings.HasPrefix(out, "settled: 3 name-says: nobody | Hester Prynne — Unlinked") || strings.Count(out, "\n") != 1 {
		t.Errorf("settling: %q", out)
	}
	if rep, got := r.found(); got != "" || rep.Settled != 1 {
		t.Errorf("settled, and still there: %s", got)
	}
	if out := r.run("audit", "ok", "--list"); !strings.Contains(out, "3 name-says: ") {
		t.Errorf("list: %s", out)
	}
	for _, args := range [][]string{{"ok"}, {"ok", "3"}, {"ok", "3", "nonsense"}, {"ok", "1", "length"}, {"ok", "--list", "3"}, {"ok", "--remove", "3", "length"}} {
		if out, err := r.try(append([]string{"audit"}, args...)...); err == nil {
			t.Errorf("%v passes: %s", args, out)
		}
	}
	r.run("audit", "ok", "--remove", "3", "name-says")
	if _, got := r.found(); got != "3 name-says" {
		t.Errorf("taken back: %s", got)
	}
}

func TestAuditReport(t *testing.T) {
	r := newAuditRig(t)
	out := r.run("audit", "--lookup")
	for _, want := range []string{
		"performer-extra: 1 — ", "  2  One Too Many\n      /data/2/clip.mp4\n      here: Pearl Prynne\n      box.example: Hester Prynne\n",
		"videos:       3, 2 of them linked", "checked:      2 against", "files:        0 of 3 checked for damage (custodian audit --files)",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("no %q in\n%s", want, out)
		}
	}
	many := audit.Report{}
	for i := range 30 {
		many.Findings = append(many.Findings, audit.Finding{Check: audit.Bare, ID: fmt.Sprint(i)})
	}
	if s := formatAudit(many, 20); !strings.Contains(s, "… and 10 more (--check bare --limit 0)") || strings.Contains(s, "\n  20\n") {
		t.Errorf("a long list:\n%s", s)
	}
	if s := formatAudit(audit.Report{}, 20); !strings.Contains(s, "nothing looks wrong") {
		t.Errorf("an empty one:\n%s", s)
	}
}

func TestAuditFlags(t *testing.T) {
	r := newAuditRig(t)
	for _, args := range [][]string{{"--check", "size"}, {"--files=half"}, {"--refresh"}, {"--endpoint", "x"}, {"--for", "1h"}, {"extra"}} {
		if out, err := r.try(append([]string{"audit"}, args...)...); err == nil {
			t.Errorf("%v passes: %s", args, out)
		}
	}
	// Out of time during the lookup: the report still comes, from what is there.
	r.srv.hang = true
	if rep, _ := r.found("--lookup", "--files", "--for", "1ns"); rep.Answered != 0 || rep.Files != 0 || rep.Scenes != 3 {
		t.Errorf("%+v", rep)
	}
	r.srv.hang = false
	if _, err := exec.LookPath("ffmpeg"); err == nil {
		if rep, got := r.found("--files=full", "--check", "damaged"); rep.Files != 3 || strings.Count(got, "damaged") != 3 {
			t.Errorf("played: %s %+v", got, rep) // headers without a video in them
		}
	}
}
