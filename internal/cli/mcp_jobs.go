package cli

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"time"
)

// Work that may outlast the call that asked for it: whatever talks to the
// media server at length or writes. One piece runs at a time, in the order it
// was asked for.

const (
	jobWaiting  = "waiting"
	jobRunning  = "running"
	jobStopping = "stopping"
	jobDone     = "done"
	jobFailed   = "failed"
	jobStopped  = "stopped"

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

type job struct {
	r        *jobRegistry
	id, tool string
	ctx      context.Context
	cancel   context.CancelFunc
	work     func(context.Context, *job) (any, error)
	// back undoes what taking the job had used up, when it never began.
	back func()
	over chan struct{}

	// Guarded by jobRegistry.mu.
	state          string
	started, ended time.Time
	done, of       int
	begun          bool
	result         any
	err            *mcpError
}

// jobRegistry holds the jobs of one server, in memory only.
type jobRegistry struct {
	ctx     context.Context
	cancel  context.CancelFunc
	prefix  string
	explain func(context.Context, error) error

	mu      sync.Mutex
	working bool
	idle    chan struct{} // closed when the server closes and nothing runs
	last    int
	jobs    []*job // oldest first
}

func newJobRegistry(explain func(context.Context, error) error) *jobRegistry {
	ctx, cancel := context.WithCancel(context.Background())
	// The prefix keeps an id of an earlier server from naming a job of this one.
	return &jobRegistry{ctx: ctx, cancel: cancel, explain: explain, idle: make(chan struct{}), prefix: strings.ToLower(rand.Text()[:6])}
}

func (r *jobRegistry) start(tool string, back func(), work func(context.Context, *job) (any, error)) (*job, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.ctx.Err() != nil {
		return nil, &mcpError{Code: "interrupted", Message: "custodian is shutting down"}
	}
	waiting := 0
	for _, j := range r.jobs {
		if j.state == jobWaiting {
			waiting++
		}
	}
	if waiting >= maxWaitingJobs {
		return nil, &mcpError{Code: "too_many_jobs", Message: fmt.Sprintf("%d jobs are waiting already; wait for them, or stop one with stop_job", waiting)}
	}
	r.last++
	j := &job{r: r, id: fmt.Sprintf("%s-%d", r.prefix, r.last), tool: tool, work: work, back: back, over: make(chan struct{}), state: jobWaiting}
	j.ctx, j.cancel = context.WithCancel(r.ctx)
	r.jobs = append(r.jobs, j)
	if !r.working {
		r.working = true
		go r.run()
	}
	return j, nil
}

// run works off the line and ends when it is empty.
func (r *jobRegistry) run() {
	for {
		r.mu.Lock()
		i := slices.IndexFunc(r.jobs, func(j *job) bool { return j.state == jobWaiting })
		if i < 0 {
			r.working = false
			if r.ctx.Err() != nil {
				close(r.idle)
			}
			r.mu.Unlock()
			return
		}
		j := r.jobs[i]
		if j.ctx.Err() != nil {
			r.finishLocked(j, nil, nil)
			r.mu.Unlock()
			continue
		}
		j.state, j.started = jobRunning, time.Now()
		r.mu.Unlock()

		result, err := j.do()
		if err != nil {
			err = r.explain(j.ctx, err)
		}
		r.mu.Lock()
		r.finishLocked(j, result, err)
		r.mu.Unlock()
	}
}

func (j *job) do() (result any, err error) {
	defer func() {
		if p := recover(); p != nil {
			slog.Error("mcp: a job panicked", "tool", j.tool, "panic", r2text(j.r, p))
			result, err = nil, &mcpError{Code: "internal", Message: "the job failed unexpectedly; show_log lists what it wrote until then"}
		}
	}()
	return j.work(j.ctx, j)
}

// r2text is a panic's value without what an error may not say.
func r2text(r *jobRegistry, p any) string {
	return r.explain(context.Background(), fmt.Errorf("%v", p)).Error()
}

func (r *jobRegistry) finishLocked(j *job, result any, err error) {
	if !j.ended.IsZero() {
		return
	}
	j.ended, j.result = time.Now(), result
	stopped := j.ctx.Err() != nil
	switch {
	case err != nil && !stopped:
		j.state = jobFailed
	case err != nil || j.state == jobWaiting:
		j.state = jobStopped
	default:
		j.state = jobDone
	}
	var e *mcpError
	if errors.As(err, &e) && e.Code != "interrupted" {
		j.err = e
	}
	if !j.begun && j.back != nil && j.state != jobDone {
		j.back()
	}
	j.cancel()
	close(j.over)

	finished := 0
	for _, k := range r.jobs {
		if !k.ended.IsZero() {
			finished++
		}
	}
	if finished > maxFinishedJobs {
		i := slices.IndexFunc(r.jobs, func(k *job) bool { return !k.ended.IsZero() })
		r.jobs = slices.Delete(r.jobs, i, i+1)
	}
}

// begin says that from here on the job may have changed something; a job that
// was stopped by now must not go on.
func (j *job) begin() error {
	j.r.mu.Lock()
	defer j.r.mu.Unlock()
	if err := j.ctx.Err(); err != nil {
		return err
	}
	j.begun = true
	return nil
}

func (j *job) progress(done, of int) {
	j.r.mu.Lock()
	defer j.r.mu.Unlock()
	j.done, j.of = done, of
}

// step counts one more done of the total set by progress.
func (j *job) step() {
	j.r.mu.Lock()
	defer j.r.mu.Unlock()
	j.done++
	j.of = max(j.of, j.done)
}

// stop asks a job to end. One still in line ends here and now.
func (r *jobRegistry) stop(j *job) {
	r.mu.Lock()
	defer r.mu.Unlock()
	j.cancel()
	if j.state == jobWaiting {
		r.finishLocked(j, nil, nil)
	}
}

// close stops every job and refuses new ones; the channel is closed once
// nothing runs any more.
func (r *jobRegistry) close() <-chan struct{} {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.ctx.Err() == nil {
		r.cancel()
		if !r.working {
			close(r.idle)
		}
	}
	return r.idle
}

func (r *jobRegistry) find(id string) (*job, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, j := range r.jobs {
		if j.id == id {
			return j, nil
		}
	}
	return nil, &mcpError{Code: "not_found", Message: fmt.Sprintf(
		"there is no such job: they end with the app that started custodian, and only the last %d finished ones are kept; job_status without an id lists them", maxFinishedJobs)}
}

func (r *jobRegistry) view(j *job) (mcpJob, any) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.viewLocked(j)
}

func (r *jobRegistry) viewLocked(j *job) (mcpJob, any) {
	v := mcpJob{ID: j.id, Tool: j.tool, State: j.state, Done: j.done, Of: j.of, Error: j.err}
	if j.state == jobRunning && j.ctx.Err() != nil {
		v.State = jobStopping
	}
	if !j.started.IsZero() {
		end := j.ended
		if end.IsZero() {
			end = time.Now()
		}
		v.Seconds = int(end.Sub(j.started).Seconds())
	}
	switch v.State {
	case jobWaiting:
		v.Note = "it waits for the job before it"
	case jobRunning:
		v.Note = "it goes on; job_status with wait_seconds says when it is done"
	case jobStopping:
		v.Note = "it ends after what it is on; if that takes minutes, a server or a network folder is not answering"
	case jobStopped:
		switch {
		case !j.begun && j.result == nil:
			v.Note = "stopped before it changed anything"
		case j.result == nil:
			v.Note = "stopped part-way; the ledger may have a part of it, and running it again finishes it"
		default:
			v.Note = "stopped part-way: the result is what was done until then"
		}
	}
	return v, j.result
}

// await returns when the job is over or d has passed. A call that is cancelled
// takes its job with it.
func (r *jobRegistry) await(ctx context.Context, j *job, d time.Duration, stop bool) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-j.over:
	case <-t.C:
	case <-ctx.Done():
		if stop {
			r.stop(j)
		}
		return ctx.Err()
	}
	return nil
}

// runMCPJob does work as a job and answers with it, finished or not. work's
// result may come with an error: what was done before it.
func runMCPJob[T any](ctx context.Context, m *mcpServer, tool string, back func(), work func(context.Context, *job) (*T, error)) (mcpJobOf[T], error) {
	j, err := m.jobs.start(tool, back, func(ctx context.Context, j *job) (any, error) {
		out, err := work(ctx, j)
		if out == nil {
			return nil, err
		}
		return out, err
	})
	if err != nil {
		if back != nil {
			back()
		}
		return mcpJobOf[T]{}, err
	}
	if err := m.jobs.await(ctx, j, m.wait, true); err != nil {
		return mcpJobOf[T]{}, err
	}
	v, result := m.jobs.view(j)
	if result == nil && v.Error != nil {
		return mcpJobOf[T]{}, v.Error
	}
	out := mcpJobOf[T]{mcpJob: v}
	out.Result, _ = result.(*T)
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
	r := m.jobs
	if in.Job == "" {
		if in.Wait != 0 {
			return mcpJobs{}, mcpInvalid("wait_seconds waits for one job: name it in job")
		}
		r.mu.Lock()
		defer r.mu.Unlock()
		out := mcpJobs{Jobs: []mcpJob{}}
		for _, j := range slices.Backward(r.jobs) {
			v, _ := r.viewLocked(j)
			out.Jobs = append(out.Jobs, v)
		}
		return out, nil
	}
	j, err := r.find(in.Job)
	if err != nil {
		return mcpJobs{}, err
	}
	wait := min(time.Duration(max(in.Wait, 0))*time.Second, mcpCallWait)
	if err := r.await(ctx, j, wait, false); err != nil {
		return mcpJobs{}, err
	}
	v, result := r.view(j)
	return mcpJobs{Job: &v, Result: result}, nil
}

type mcpStopArgs struct {
	Job string `json:"job" jsonschema:"the job to stop"`
}

func (m *mcpServer) stopJob(_ context.Context, in mcpStopArgs) (mcpJobs, error) {
	j, err := m.jobs.find(in.Job)
	if err != nil {
		return mcpJobs{}, err
	}
	m.jobs.stop(j)
	v, _ := m.jobs.view(j)
	return mcpJobs{Job: &v}, nil
}
