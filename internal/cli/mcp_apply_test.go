package cli

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/Anastylosis/Custodian/internal/config"
	"github.com/Anastylosis/Custodian/internal/ledger"
	"github.com/Anastylosis/shared/jobs"
	stash "github.com/Anastylosis/stash-go"
)

func onBoth(t *testing.T, f func(t *testing.T, cove bool)) {
	t.Run("Stash", func(t *testing.T) { f(t, false) })
	t.Run("Cove", func(t *testing.T) { f(t, true) })
}

// From an empty ledger to an apply of one of two groups, and back.
func TestMCPApplyAndUndo(t *testing.T) {
	onBoth(t, func(t *testing.T, cove bool) {
		lab, s := newMCPWorld(t, cove, nil, config.MCPLedger, config.MCPApply)
		lab.ready(t)
		was, tree := s.all(), treeOf(t, s.lib)

		p := run[mcpPreviewOf[mcpApplyEntry]](t, lab, toolApplyPreview, toolArgs{})
		if p.PreviewID == "" || p.Total != 2 || p.Acts != 2 || len(s.writes) != 0 {
			t.Fatalf("%v %s", s.writes, mustJSON(p))
		}
		i := slices.IndexFunc(p.Entries, func(e mcpApplyEntry) bool { return e.Files[0].Scene == "10" })
		e := p.Entries[i]
		if !e.Files[0].Keeper || len(e.Moves) != 1 || e.Moves[0].From != "/data/tmp/market-small.mp4" || !strings.HasPrefix(e.Moves[0].To, "/data/quarantine/") ||
			len(e.Moves[0].Subtitles) != 1 || e.Tag != "to-delete" || !strings.Contains(mustJSON(e.Keeper), `"field":"director","to":"Hester Prynne"`) {
			t.Errorf("%s", mustJSON(e))
		}
		if also := strings.Join(p.Also, " "); strings.Contains(also, "the ones the kept copy lacks move") == cove || strings.Contains(also, "Cove cannot rename it") != cove {
			t.Errorf("%q", p.Also)
		}
		if onServer := strings.Contains(p.Also[0], "server's own disk"); onServer != cove {
			t.Errorf("%q", p.Also)
		}

		c := run[mcpChanges](t, lab, toolApply, toolArgs{"preview_id": p.PreviewID, "only": []string{e.ID}})
		if c.Counts[didIt] != 1 || len(c.Entries) != 1 || c.Backup == "" || c.Run == 0 || !strings.Contains(c.Undo, toolUndoPreview) {
			t.Fatalf("%s", mustJSON(c))
		}
		if s.writes[0] != "backup" {
			t.Errorf("writes %v", s.writes)
		}
		for file, want := range map[string]bool{e.Moves[0].To: true, e.Moves[0].Subtitles[0].To: true, e.Moves[0].From: false, "/data/tmp/pier-small.mp4": true} {
			if _, err := os.Stat(s.disk(file)); (err == nil) != want {
				t.Errorf("%s: %v", file, err)
			}
		}
		lab.wantCode(t, "preview_gone", toolApply, toolArgs{"preview_id": p.PreviewID})

		// Undone without saying what: the answer says what there is.
		lab.wantCode(t, "run ", toolUndoPreview, toolArgs{})
		u := run[mcpPreviewOf[mcpUndoEntry]](t, lab, toolUndoPreview, toolArgs{"run": c.Run})
		if u.Acts != 1 || u.Entries[0].Moves[0].To != "/data/tmp/market-small.mp4" || !slices.Equal(u.Entries[0].Untag, []string{"11"}) || len(u.Entries[0].Fields) == 0 {
			t.Fatalf("%s", mustJSON(u))
		}
		back := run[mcpChanges](t, lab, toolUndo, toolArgs{"preview_id": u.PreviewID})
		if back.Counts[didIt] != 1 {
			t.Fatalf("%s", mustJSON(back))
		}
		if s.all() != was || treeOf(t, s.lib) != tree {
			t.Errorf("not as it was:\n%s\n%s", was, s.all())
		}
		lab.wantCode(t, "nothing_to_undo", toolUndoPreview, toolArgs{})
	})
}

// Between the preview and the yes, one group changed on the server and one in
// the ledger: neither is touched.
func TestMCPApplyLeavesAloneWhatChanged(t *testing.T) {
	onBoth(t, func(t *testing.T, cove bool) {
		lab, s := newMCPWorld(t, cove, nil, config.MCPLedger, config.MCPApply)
		lab.ready(t)
		p := run[mcpPreviewOf[mcpApplyEntry]](t, lab, toolApplyPreview, toolArgs{})
		s.edit("11", func(sc *stash.Scene) { sc.Title = "Night Market" })
		for _, e := range p.Entries {
			if e.Files[0].Scene == "20" {
				run[mcpRuled](t, lab, toolRule, toolArgs{"id": e.ID, "ruling": "dismiss", "reason": "two\npiers"})
			}
		}
		c := run[mcpChanges](t, lab, toolApply, toolArgs{"preview_id": p.PreviewID})
		if c.Counts[didChange] != 2 || c.Undo != "" {
			t.Errorf("%s", mustJSON(c))
		}
		if slices.ContainsFunc(s.writes, func(w string) bool { return w != "backup" }) {
			t.Errorf("writes %v", s.writes)
		}
	})
}

func TestMCPApplyWithoutABackup(t *testing.T) {
	lab, s := newMCPWorld(t, false, nil, config.MCPLedger, config.MCPApply)
	lab.ready(t)
	p := run[mcpPreviewOf[mcpApplyEntry]](t, lab, toolApplyPreview, toolArgs{})
	if err := os.WriteFile(lab.cfg.cfg.Quarantine.BackupDir, nil, 0o600); err != nil { // a file in its place
		t.Fatal(err)
	}
	c := callInto[mcpJobOf[mcpChanges]](t, lab, toolApply, toolArgs{"preview_id": p.PreviewID})
	if c.State != string(jobs.Failed) || c.Error == nil || c.Result.Counts[didNothing] != 2 || len(s.writes) != 0 {
		t.Errorf("%v %s", s.writes, mustJSON(c))
	}
}

func TestMCPApplyWhileAnotherCommandRuns(t *testing.T) {
	lab, s := newMCPWorld(t, false, nil, config.MCPLedger, config.MCPApply)
	lab.ready(t)
	p := run[mcpPreviewOf[mcpApplyEntry]](t, lab, toolApplyPreview, toolArgs{})
	release, err := ledger.Lock(lab.cfg.ledger)
	if err != nil {
		t.Fatal(err)
	}
	lab.wantCode(t, "busy", toolApply, toolArgs{"preview_id": p.PreviewID})
	lab.wantCode(t, "busy", toolScan, toolArgs{})
	s.down = os.ErrDeadlineExceeded
	release()
	lab.wantCode(t, "server_unreachable", toolApply, toolArgs{"preview_id": p.PreviewID})
	s.down = nil
	// Nothing was done, so the preview still counts.
	if c := run[mcpChanges](t, lab, toolApply, toolArgs{"preview_id": p.PreviewID}); c.Counts[didIt] != 2 {
		t.Errorf("%s", mustJSON(c))
	}
}

// Stopped in the first group, apply finishes the write it is on, says what is
// left, and undo takes back what was done.
func TestMCPApplyStoppedCanBeUndone(t *testing.T) {
	onBoth(t, func(t *testing.T, cove bool) {
		for _, at := range []string{"backup", "update", "tag", "move"} {
			lab, s := newMCPWorld(t, cove, nil, config.MCPLedger, config.MCPApply)
			lab.ready(t)
			was, tree := s.all(), treeOf(t, s.lib)
			p := run[mcpPreviewOf[mcpApplyEntry]](t, lab, toolApplyPreview, toolArgs{})
			done := false
			s.before = func(op string) {
				if op != at || done {
					return
				}
				done = true
				for _, j := range callInto[mcpJobs](t, lab, toolJobStatus, toolArgs{}).Jobs {
					if j.State == string(jobs.Running) {
						callInto[mcpJobs](t, lab, toolStopJob, toolArgs{"job": j.ID})
					}
				}
			}
			c := callInto[mcpJobOf[mcpChanges]](t, lab, toolApply, toolArgs{"preview_id": p.PreviewID})
			if c.State != string(jobs.Stopped) || c.Result == nil || c.Result.Counts[didNothing] == 0 {
				t.Fatalf("%s: %s", at, mustJSON(c))
			}
			if at != "backup" {
				u := run[mcpPreviewOf[mcpUndoEntry]](t, lab, toolUndoPreview, toolArgs{"run": c.Result.Run})
				run[mcpChanges](t, lab, toolUndo, toolArgs{"preview_id": u.PreviewID})
			}
			if s.all() != was || treeOf(t, s.lib) != tree {
				t.Errorf("%s: not as it was:\n%s\n%s", at, was, s.all())
			}
		}
	})
}

func TestMCPPreviewArguments(t *testing.T) {
	lab, s := newMCPWorld(t, false, nil, config.MCPLedger, config.MCPApply)
	lab.ready(t)
	p := run[mcpPreviewOf[mcpApplyEntry]](t, lab, toolApplyPreview, toolArgs{"groups": []string{idOf(t, lab, "10")}})
	if p.Total != 1 || p.Entries[0].Files[0].Scene != "10" {
		t.Errorf("%s", mustJSON(p))
	}
	again := callInto[mcpJobOf[mcpPreviewOf[mcpApplyEntry]]](t, lab, toolApplyPreview, toolArgs{"preview_id": p.PreviewID, "offset": 0})
	if again.Result.Total != 1 || again.Result.PreviewID != p.PreviewID {
		t.Errorf("%s", mustJSON(again))
	}
	id := p.PreviewID
	for _, c := range []struct {
		code, tool string
		args       toolArgs
	}{
		{"invalid_args", toolApplyPreview, toolArgs{"preview_id": id, "limit": 3}},
		{"invalid_args", toolApplyPreview, toolArgs{"offset": 3}},
		{"invalid_args", toolApplyPreview, toolArgs{"groups": []string{}}},
		{"not_found", toolApplyPreview, toolArgs{"groups": []string{"../../etc"}}},
		{"invalid_args", toolApply, toolArgs{"preview_id": id, "only": []string{}}},
		{"invalid_args", toolApply, toolArgs{"preview_id": id, "only": []string{"nope"}}},
		{"invalid_args", toolApply, toolArgs{"preview_id": id, "only": []string{p.Entries[0].ID, p.Entries[0].ID}}},
		{"invalid_args", toolApply, toolArgs{"preview_id": ""}},
		{"invalid_args", toolUndo, toolArgs{"preview_id": id}},
		{"preview_gone", toolApply, toolArgs{"preview_id": "made-up"}},
		{"not_found", toolStopJob, toolArgs{"job": "x"}},
		{"invalid_args", toolJobStatus, toolArgs{"wait_seconds": 3}},
		{"invalid_args", toolRule, toolArgs{"id": p.Entries[0].ID, "ruling": "delete"}},
		{"invalid_args", toolRule, toolArgs{"id": p.Entries[0].ID, "ruling": "dismiss", "reason": strings.Repeat("x", 1000)}},
		{"invalid_args", toolPlan, toolArgs{"verdict": "quarantined"}},
		{"invalid_args", toolPlan, toolArgs{"groups": []string{}}},
		{"invalid_args", toolPlan, toolArgs{"groups": []string{p.Entries[0].ID}, "limit": 1}},
		{"not_found", toolPlan, toolArgs{"groups": []string{"nope"}}},
	} {
		lab.wantCode(t, c.code, c.tool, c.args)
	}
	// Anything beyond the preview is refused outright.
	res, _ := lab.call(t, toolApply, toolArgs{"preview_id": id, "force": true})
	if !strings.Contains(res, "force") || len(s.writes) != 0 {
		t.Errorf("%v %s", s.writes, res)
	}
	// A newer preview replaces it.
	run[mcpPreviewOf[mcpApplyEntry]](t, lab, toolApplyPreview, toolArgs{})
	lab.wantCode(t, "preview_gone", toolApply, toolArgs{"preview_id": id})
}

func idOf(t *testing.T, lab *mcpLab, scene string) string {
	t.Helper()
	for _, g := range callInto[mcpGroupsOut](t, lab, toolGroups, toolArgs{}).Groups {
		if slices.ContainsFunc(g.Files, func(f mcpFile) bool { return f.Scene == scene }) {
			return g.ID
		}
	}
	t.Fatal("no group with scene " + scene)
	return ""
}

// Planning one group leaves the others without a keeper, so apply does too.
func TestMCPPlansOnlyTheNamedGroups(t *testing.T) {
	lab, _ := newMCPWorld(t, false, nil, config.MCPLedger)
	run[mcpSynced](t, lab, toolSync, toolArgs{})
	run[mcpScanned](t, lab, toolScan, toolArgs{})
	id := idOf(t, lab, "10")
	keepers := func() (with []string) {
		for _, g := range callInto[mcpGroupsOut](t, lab, toolGroups, toolArgs{}).Groups {
			if slices.ContainsFunc(g.Files, func(f mcpFile) bool { return f.Keeper }) {
				with = append(with, g.ID)
			}
		}
		return with
	}
	if p := run[mcpPlan](t, lab, toolPlanPreview, toolArgs{"groups": []string{id}}); p.Total != 1 || p.Groups[0].ID != id || len(keepers()) != 0 {
		t.Errorf("%s", mustJSON(p))
	}
	if p := run[mcpPlan](t, lab, toolPlan, toolArgs{"groups": []string{id, id}}); p.Total != 1 || !p.Stored || !slices.Equal(keepers(), []string{id}) {
		t.Errorf("%v %s", keepers(), mustJSON(p))
	}
	run[mcpRuled](t, lab, toolRule, toolArgs{"id": id, "ruling": "dismiss"})
	lab.wantCode(t, "invalid_args", toolPlan, toolArgs{"groups": []string{id}})
}

func TestMCPLedgerTools(t *testing.T) {
	onBoth(t, func(t *testing.T, cove bool) {
		lab, s := newMCPWorld(t, cove, nil, config.MCPLedger)
		lab.wantCode(t, "no_ledger", toolScan, toolArgs{})
		if _, err := os.Stat(filepath.Dir(lab.cfg.ledger)); err == nil {
			t.Error("a scan without a ledger made one")
		}
		lab.ready(t)
		id := idOf(t, lab, "20")
		if r := run[mcpRuled](t, lab, toolRule, toolArgs{"id": id, "ruling": "dismiss", "reason": "two \u202epiers"}); r.Verdict != ledger.VerdictDismissed {
			t.Errorf("%+v", r)
		}
		if g := callInto[mcpExplained](t, lab, toolExplain, toolArgs{"id": id}); !strings.Contains(mustJSON(g), "two [U+202E]piers") {
			t.Errorf("%s", mustJSON(g))
		}
		run[mcpRuled](t, lab, toolRule, toolArgs{"id": id, "ruling": "restore"})
		if s := run[mcpScanned](t, lab, toolScan, toolArgs{}); s.Verdicts["certain"].Groups != 2 {
			t.Errorf("%+v", s)
		}
		if r := run[mcpRuled](t, lab, toolRule, toolArgs{"id": id, "ruling": "confirm"}); r.Verdict != ledger.VerdictCertain {
			t.Errorf("%+v", r)
		}
		run[mcpRejudged](t, lab, toolRejudge, toolArgs{})
		run[mcpCompleted](t, lab, toolComplete, toolArgs{"scene": "21"})
		run[mcpCompleted](t, lab, toolComplete, toolArgs{"scene": "21", "undo": true})
		lab.wantCode(t, "refused", toolComplete, toolArgs{"scene": "nope"})
		before := dumpLedger(t, lab.cfg.ledger)
		if p := run[mcpPlan](t, lab, toolPlanPreview, toolArgs{}); p.Stored || p.WithKeeper != 2 || p.Groups[0].Decided == "" || !strings.Contains(p.Notes[0], toolPlan) {
			t.Errorf("%s", mustJSON(p))
		}
		if dumpLedger(t, lab.cfg.ledger) != before {
			t.Error("the preview wrote to the ledger")
		}
		if len(s.writes) != 0 {
			t.Errorf("the server was written to: %v", s.writes)
		}
		l, err := ledger.OpenForReading(lab.cfg.ledger)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = l.Close() }()
		if log, _ := l.Mutations(context.Background(), 0); len(log) != 0 {
			t.Errorf("%+v", log)
		}
	})
}
