package cli

import (
	"context"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Anastylosis/Custodian/internal/config"
	"github.com/Anastylosis/shared/jobs"
	"github.com/Anastylosis/shared/previews"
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
		if j := end(job(tool, nil).ID); j.Job.State != string(jobs.Done) {
			t.Fatalf("%s", mustJSON(j))
		}
	}
	p := end(job(toolApplyPreview, nil).ID)
	id := p.Result.(map[string]any)["preview_id"].(string)

	s.before = func(string) { <-hold }
	slow := job(toolApply, toolArgs{"preview_id": id})
	if slow.State != string(jobs.Running) {
		t.Fatalf("%+v", slow)
	}
	var line []mcpJob
	for range maxWaitingJobs {
		line = append(line, job(toolPlanPreview, nil))
	}
	if line[0].State != string(jobs.Waiting) || line[0].Note == "" {
		t.Errorf("%+v", line[0])
	}
	lab.wantCode(t, "too_many_jobs", toolPlanPreview, nil)
	// Reading goes on meanwhile.
	callInto[mcpStatus](t, lab, toolStatus, nil)
	if j := callInto[mcpJobs](t, lab, toolStopJob, toolArgs{"job": line[1].ID}); j.Job.State != string(jobs.Stopped) {
		t.Errorf("%s", mustJSON(j))
	}
	if j := callInto[mcpJobs](t, lab, toolStopJob, toolArgs{"job": slow.ID}); j.Job.State != string(jobs.Stopping) {
		t.Errorf("%s", mustJSON(j))
	}
	close(hold)
	if j := end(slow.ID); j.Job.State != string(jobs.Stopped) || j.Result == nil {
		t.Errorf("%s", mustJSON(j))
	}
	if j := end(line[0].ID); j.Job.State != string(jobs.Done) {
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
	reaches := func(want jobs.State) {
		t.Helper()
		var is string
		for start := time.Now(); time.Since(start) < 10*time.Second; time.Sleep(5 * time.Millisecond) {
			if is = callInto[mcpJobs](t, lab, toolJobStatus, nil).Jobs[0].State; is == string(want) {
				return
			}
		}
		t.Fatalf("the job is %s, not %s", is, want)
	}
	reaches(jobs.Stopping) // the call ends here before the server hears of it
	close(hold)
	reaches(jobs.Stopped)
	s.onVersion = nil
	if len(s.writes) != 0 {
		t.Errorf("%v", s.writes)
	}
	if c := run[mcpChanges](t, lab, toolApply, toolArgs{"preview_id": p.PreviewID}); c.Counts[didIt] != 2 {
		t.Errorf("%s", mustJSON(c))
	}
}

// lineLab has a planned library and calls that answer at once.
type lineLab struct {
	*mcpLab
	s *memServer
}

func newLineLab(t *testing.T, now func() time.Time) lineLab {
	t.Helper()
	lab, s := newMCPWorld(t, false, func(c *mcpConfig) { c.wait, c.now = 30*time.Millisecond, now }, config.MCPLedger, config.MCPApply)
	l := lineLab{lab, s}
	for _, tool := range []string{toolSync, toolScan, toolPlan} {
		l.end(t, l.start(t, tool, nil).ID)
	}
	return l
}

func (l lineLab) start(t *testing.T, tool string, args toolArgs) mcpJob {
	t.Helper()
	return callInto[mcpJobOf[any]](t, l.mcpLab, tool, args).mcpJob
}

func (l lineLab) end(t *testing.T, id string) mcpJobs {
	t.Helper()
	return callInto[mcpJobs](t, l.mcpLab, toolJobStatus, toolArgs{"job": id, "wait_seconds": 20})
}

func (l lineLab) preview(t *testing.T) string {
	t.Helper()
	return l.end(t, l.start(t, toolApplyPreview, nil).ID).Result.(map[string]any)["preview_id"].(string)
}

// busy has a job running until free is called.
func (l lineLab) busy(t *testing.T) (free func()) {
	t.Helper()
	hold, holding := make(chan struct{}), make(chan struct{})
	l.s.onVersion = sync.OnceFunc(func() { close(holding); <-hold })
	id := l.start(t, toolSync, nil).ID
	<-holding
	return func() {
		t.Helper()
		close(hold)
		if j := l.end(t, id); j.Job.State != string(jobs.Done) {
			t.Errorf("%s", mustJSON(j))
		}
	}
}

// A preview works for an hour. That holds for a job that had to wait in line
// too, and what it was to do is then not done.
func TestMCPPreviewTooOld(t *testing.T) {
	var late atomic.Int64
	l := newLineLab(t, func() time.Time { return time.Now().Add(time.Duration(late.Load())) })
	id := l.preview(t)
	late.Store(int64(time.Hour))
	l.wantCode(t, "preview_gone", toolApply, toolArgs{"preview_id": id})

	id = l.preview(t)
	free := l.busy(t)
	waits := l.start(t, toolApply, toolArgs{"preview_id": id})
	if waits.State != string(jobs.Waiting) {
		t.Fatalf("%s", mustJSON(waits))
	}
	late.Store(int64(2 * time.Hour))
	free()
	j := l.end(t, waits.ID).Job
	if j.State != string(jobs.Failed) || j.Error == nil || j.Error.Code != "preview_gone" || !strings.Contains(j.Error.Message, "nothing was done") || len(l.s.writes) != 0 {
		t.Errorf("%v %s", l.s.writes, mustJSON(j))
	}
	l.wantCode(t, "preview_gone", toolApply, toolArgs{"preview_id": id})
}

// A job that is stopped while it waits in line leaves its preview usable,
// unless there was a newer one since.
func TestMCPPreviewIsGivenBack(t *testing.T) {
	l := newLineLab(t, nil)
	id := l.preview(t)
	l.wantCode(t, "not of", toolUndo, toolArgs{"preview_id": id})
	free := l.busy(t)
	waits := l.start(t, toolApply, toolArgs{"preview_id": id})
	l.wantCode(t, "preview_gone", toolApply, toolArgs{"preview_id": id})
	if j := callInto[mcpJobs](t, l.mcpLab, toolStopJob, toolArgs{"job": waits.ID}).Job; j.State != string(jobs.Stopped) || !strings.Contains(j.Note, "before it changed anything") {
		t.Errorf("%s", mustJSON(j))
	}
	free()
	l.wantCode(t, "only is empty", toolApply, toolArgs{"preview_id": id, "only": []string{}})

	newer := l.preview(t)
	l.wantCode(t, "preview_gone", toolApply, toolArgs{"preview_id": id})
	if j := l.end(t, l.start(t, toolApply, toolArgs{"preview_id": newer}).ID).Job; j.State != string(jobs.Done) || len(l.s.writes) == 0 {
		t.Errorf("%s", mustJSON(j))
	}
	l.wantCode(t, "preview_gone", toolApply, toolArgs{"preview_id": newer})
}

// Only the newest look counts, also when it found nothing to do.
func TestMCPPreviewOfNothing(t *testing.T) {
	_, m, err := newMCPServer(mcpConfig{cfg: &config.Config{}})
	if err != nil {
		t.Fatal(err)
	}
	look := func(ids ...string) string {
		t.Helper()
		out, err := runPreview(context.Background(), m, "x", mcpPage{}, false, func(context.Context, *jobs.Job) (*previewed[string], error) {
			return &previewed[string]{ids: ids}, nil
		})
		if err != nil {
			t.Fatal(err)
		}
		return out.Result.PreviewID
	}
	id := look("1")
	if none := look(); none != "" {
		t.Errorf("a preview of nothing can be applied: %s", none)
	}
	if _, err := previews.Look[keptPreview](m.previews, "x", id); !errors.Is(err, previews.ErrGone) {
		t.Errorf("%v", err)
	}
}

func TestMCPJobPanics(t *testing.T) {
	_, m, err := newMCPServer(mcpConfig{cfg: &config.Config{}})
	if err != nil {
		t.Fatal(err)
	}
	gone := 0
	_, err = runMCPJob(context.Background(), m, "x", func() { gone++ }, func(context.Context, *jobs.Job) (*mcpSynced, error) { panic("boom") })
	var e *mcpError
	if !errors.As(err, &e) || e.Code != "internal" || gone != 1 {
		t.Errorf("%v, given back %d times", err, gone)
	}
	if _, err := runMCPJob(context.Background(), m, "y", nil, func(context.Context, *jobs.Job) (*mcpSynced, error) { return &mcpSynced{Scenes: 1}, nil }); err != nil {
		t.Errorf("the next job: %v", err)
	}
	<-m.jobs.Close()
	if _, err := runMCPJob(context.Background(), m, "z", nil, func(context.Context, *jobs.Job) (*mcpSynced, error) { return nil, nil }); err == nil {
		t.Error("a closed server takes jobs")
	}
}
