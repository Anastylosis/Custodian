package cli

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/Anastylosis/shared/jobs"
)

// Work that may outlast the call that asked for it: whatever talks to the
// media server at length or writes. One piece runs at a time, in the order it
// was asked for.

const (
	maxWaitingJobs  = 5
	maxFinishedJobs = 20
	// mcpCallWait is how long a call waits for its job, well under the minute
	// after which some apps give up.
	mcpCallWait = 25 * time.Second
)

// mcpJob is a job as the tools show it.
type mcpJob struct {
	ID      string    `json:"job" show:"yes" jsonschema:"for job_status and stop_job"`
	Tool    string    `json:"tool" show:"yes" jsonschema:"the tool that started it"`
	State   string    `json:"state" show:"yes" jsonschema:"waiting, running, stopping, done, failed or stopped; the last three are final"`
	Seconds int       `json:"seconds" show:"yes" jsonschema:"how long it has run"`
	Done    int       `json:"progress_done,omitempty" show:"yes"`
	Of      int       `json:"progress_of,omitempty" show:"yes"`
	Error   *mcpError `json:"error,omitempty"`
	Note    string    `json:"note,omitempty" show:"yes"`
}

// mcpJobOf is a job with what it found or did: whole once it is done, and as
// far as it got when it failed or was stopped.
type mcpJobOf[T any] struct {
	mcpJob
	Result *T `json:"result,omitempty"`
}

func newMCPJobs(m *mcpServer) *jobs.Registry {
	return jobs.New(jobs.Options{
		Waiting: maxWaitingJobs, Keep: maxFinishedJobs,
		Panicked: func(v jobs.View, p *jobs.PanicError) {
			slog.Error("mcp: a job panicked", "tool", v.Kind, "panic", m.explain(context.Background(), fmt.Errorf("%v", p.Value)))
		},
	})
}

// viewOf is a job as the tools show it.
func viewOf(v jobs.View) mcpJob {
	out := mcpJob{ID: v.ID, Tool: v.Kind, State: string(v.State), Seconds: int(v.Elapsed.Seconds()), Done: v.Done, Of: v.Total}
	var p *jobs.PanicError
	var e *mcpError
	if errors.As(v.Err, &p) {
		out.Error = &mcpError{Code: "internal", Message: "the job failed unexpectedly; show_log lists what it wrote until then"}
	} else if errors.As(v.Err, &e) && e.Code != "interrupted" {
		out.Error = e
	}
	switch v.State {
	case jobs.Waiting:
		out.Note = "it waits for the job before it"
	case jobs.Running:
		out.Note = "it goes on; job_status with wait_seconds says when it is done"
	case jobs.Stopping:
		out.Note = "it ends after what it is on; if that takes minutes, a server or a network folder is not answering"
	case jobs.Stopped:
		switch {
		case !v.Began && v.Result == nil:
			out.Note = "stopped before it changed anything"
		case v.Result == nil:
			out.Note = "stopped part-way; the ledger may have a part of it, and running it again finishes it"
		default:
			out.Note = "stopped part-way: the result is what was done until then"
		}
	}
	return out
}

// runMCPJob does work as a job and answers with it, finished or not. work's
// result may come with an error: what was done before it. unused, if set, is
// called when the job ends without having begun to change anything.
func runMCPJob[T any](ctx context.Context, m *mcpServer, tool string, unused func(), work func(context.Context, *jobs.Job) (*T, error)) (mcpJobOf[T], error) {
	none := mcpJobOf[T]{}
	j, err := m.jobs.Run(ctx, tool, jobs.Spec{NeverBegan: unused, Begins: true}, jobs.Patience{Most: m.wait}, func(ctx context.Context, j *jobs.Job) (any, error) {
		out, err := work(ctx, j)
		if err != nil {
			err = m.explain(ctx, err)
		}
		if out == nil {
			return nil, err
		}
		return out, err
	})
	var full *jobs.FullError
	switch {
	case errors.Is(err, jobs.ErrClosed):
		return none, &mcpError{Code: "interrupted", Message: "custodian is shutting down"}
	case errors.As(err, &full):
		return none, &mcpError{Code: "too_many_jobs", Message: fmt.Sprintf("%d jobs are waiting already; wait for them, or stop one with stop_job", maxWaitingJobs)}
	case err != nil:
		return none, err
	}
	v := j.View()
	out := mcpJobOf[T]{mcpJob: viewOf(v)}
	if v.Result == nil && out.Error != nil {
		return none, out.Error
	}
	out.Result, _ = v.Result.(*T)
	return out, nil
}

type mcpJobStatusArgs struct {
	Job  string `json:"job,omitempty" jsonschema:"the job; without it every job is listed, newest first, without results"`
	Wait int    `json:"wait_seconds,omitempty" jsonschema:"with job: answer once it has ended, or after this many seconds, 25 at most"`
}

type mcpJobs struct {
	Job    *mcpJob  `json:"job,omitempty"`
	Result any      `json:"result,omitempty" jsonschema:"the result as the tool that started the job gives it"`
	Jobs   []mcpJob `json:"jobs,omitempty"`
}

func (m *mcpServer) jobStatus(ctx context.Context, in mcpJobStatusArgs) (mcpJobs, error) {
	if in.Job == "" {
		if in.Wait != 0 {
			return mcpJobs{}, mcpInvalid("wait_seconds waits for one job: name it in job")
		}
		out := mcpJobs{Jobs: []mcpJob{}}
		for _, v := range m.jobs.List() {
			out.Jobs = append(out.Jobs, viewOf(v))
		}
		return out, nil
	}
	j, err := m.findJob(in.Job)
	if err != nil {
		return mcpJobs{}, err
	}
	wait := min(time.Duration(max(in.Wait, 0))*time.Second, mcpCallWait)
	if err := m.jobs.Wait(ctx, j, jobs.Patience{Most: wait}); err != nil {
		return mcpJobs{}, err
	}
	v := j.View()
	shown := viewOf(v)
	return mcpJobs{Job: &shown, Result: v.Result}, nil
}

func (m *mcpServer) findJob(id string) (*jobs.Job, error) {
	j, err := m.jobs.Find(id)
	if err != nil {
		return nil, &mcpError{Code: "not_found", Message: fmt.Sprintf(
			"there is no such job: they end with the app that started custodian, and only the last %d finished ones are kept; job_status without an id lists them", maxFinishedJobs)}
	}
	return j, nil
}

type mcpStopArgs struct {
	Job string `json:"job" jsonschema:"the job to stop"`
}

func (m *mcpServer) stopJob(_ context.Context, in mcpStopArgs) (mcpJobs, error) {
	j, err := m.findJob(in.Job)
	if err != nil {
		return mcpJobs{}, err
	}
	m.jobs.Stop(j)
	shown := viewOf(j.View())
	return mcpJobs{Job: &shown}, nil
}
