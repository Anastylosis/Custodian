package cli

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/Anastylosis/Custodian/internal/config"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// A slow job outlasts its call, others wait behind it, and each can be stopped.
func TestMCPJobs(t *testing.T) {
	hold := make(chan struct{})
	lab, s := newMCPWorld(t, false, func(c *mcpConfig) { c.wait = 30 * time.Millisecond }, config.MCPLedger, config.MCPApply)
	job := func(name string, args toolArgs) mcpJob { return callInto[mcpJobOf[any]](t, lab, name, args).mcpJob }
	end := func(id string) mcpJobs {
		t.Helper()
		return callInto[mcpJobs](t, lab, toolJobStatus, toolArgs{"job": id, "wait_seconds": 20})
	}
	for _, tool := range []string{toolSync, toolScan, toolPlan} {
		if j := end(job(tool, nil).ID); j.Job.State != jobDone {
			t.Fatalf("%s", mustJSON(j))
		}
	}
	p := end(job(toolApplyPreview, nil).ID)
	id := p.Result.(map[string]any)["preview_id"].(string)

	s.before = func(string) { <-hold }
	slow := job(toolApply, toolArgs{"preview_id": id})
	if slow.State != jobRunning {
		t.Fatalf("%+v", slow)
	}
	var line []mcpJob
	for range maxWaitingJobs {
		line = append(line, job(toolPlanPreview, nil))
	}
	if line[0].State != jobWaiting || line[0].Note == "" {
		t.Errorf("%+v", line[0])
	}
	lab.wantCode(t, "too_many_jobs", toolPlanPreview, nil)
	// Reading goes on meanwhile.
	callInto[mcpStatus](t, lab, toolStatus, nil)
	if j := callInto[mcpJobs](t, lab, toolStopJob, toolArgs{"job": line[1].ID}); j.Job.State != jobStopped {
		t.Errorf("%s", mustJSON(j))
	}
	if j := callInto[mcpJobs](t, lab, toolStopJob, toolArgs{"job": slow.ID}); j.Job.State != jobStopping {
		t.Errorf("%s", mustJSON(j))
	}
	close(hold)
	if j := end(slow.ID); j.Job.State != jobStopped || j.Result == nil {
		t.Errorf("%s", mustJSON(j))
	}
	if j := end(line[0].ID); j.Job.State != jobDone {
		t.Errorf("%s", mustJSON(j))
	}
	list := callInto[mcpJobs](t, lab, toolJobStatus, nil)
	if len(list.Jobs) != 4+1+maxWaitingJobs || list.Jobs[0].ID != line[maxWaitingJobs-1].ID {
		t.Errorf("%s", mustJSON(list))
	}
}

// A call the app gives up takes its job with it, and leaves the preview usable
// when the job had not begun.
func TestMCPCancelledCall(t *testing.T) {
	lab, s := newMCPWorld(t, false, nil, config.MCPLedger, config.MCPApply)
	lab.ready(t)
	p := run[mcpPreviewOf[mcpApplyEntry]](t, lab, toolApplyPreview, nil)
	running, hold := make(chan struct{}), make(chan struct{})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	s.onVersion = func() { close(running); <-hold }
	go func() {
		_, err := lab.session.CallTool(ctx, &mcp.CallToolParams{Name: toolApply, Arguments: toolArgs{"preview_id": p.PreviewID}})
		done <- err
	}()
	<-running
	cancel()
	if err := <-done; err == nil {
		t.Error("a cancelled call answered")
	}
	close(hold)
	for start := time.Now(); time.Since(start) < 10*time.Second; time.Sleep(5 * time.Millisecond) {
		if callInto[mcpJobs](t, lab, toolJobStatus, nil).Jobs[0].State == jobStopped {
			break
		}
	}
	s.onVersion = nil
	if len(s.writes) != 0 {
		t.Errorf("%v", s.writes)
	}
	if c := run[mcpChanges](t, lab, toolApply, toolArgs{"preview_id": p.PreviewID}); c.Counts[didIt] != 2 {
		t.Errorf("%s", mustJSON(c))
	}
}

func TestMCPPreviewStore(t *testing.T) {
	s := newPreviewStore()
	now := time.Unix(1e9, 0)
	s.now = func() time.Time { return now }
	first := s.add("a", keptPreview{ids: []string{"1"}})
	p, back, err := s.take("a", first)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.take("a", first); !errors.Is(err, errNoPreview) {
		t.Errorf("taken twice: %v", err)
	}
	second := s.add("a", keptPreview{})
	back()
	if _, err := s.look("a", first); !errors.Is(err, errNoPreview) {
		t.Errorf("a given-back preview outlives a newer one: %v", err)
	}
	if _, err := s.look("b", second); err == nil || !strings.Contains(err.Error(), "not of b") {
		t.Errorf("%v", err)
	}
	now = now.Add(previewLife)
	if _, err := s.look("a", second); !errors.Is(err, errNoPreview) {
		t.Errorf("an hour later: %v", err)
	}
	if s.tooOld(p) == nil {
		t.Error("a job whose turn came after an hour must not act")
	}
}

func TestMCPJobPanics(t *testing.T) {
	_, m, err := newMCPServer(mcpConfig{cfg: &config.Config{}})
	if err != nil {
		t.Fatal(err)
	}
	gone := 0
	_, err = runMCPJob(context.Background(), m, "x", func() { gone++ }, func(context.Context, *job) (*mcpSynced, error) { panic("boom") })
	var e *mcpError
	if !errors.As(err, &e) || e.Code != "internal" || gone != 1 {
		t.Errorf("%v, given back %d times", err, gone)
	}
	if _, err := runMCPJob(context.Background(), m, "y", nil, func(context.Context, *job) (*mcpSynced, error) { return &mcpSynced{Scenes: 1}, nil }); err != nil {
		t.Errorf("the next job: %v", err)
	}
	<-m.jobs.close()
	if _, err := runMCPJob(context.Background(), m, "z", nil, func(context.Context, *job) (*mcpSynced, error) { return nil, nil }); err == nil {
		t.Error("a closed server takes jobs")
	}
}
