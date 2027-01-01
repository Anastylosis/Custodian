package audit

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"net/url"
	"os/exec"
	"path"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Anastylosis/Custodian/internal/confirm"
	"github.com/Anastylosis/Custodian/internal/container"
	"github.com/Anastylosis/Custodian/internal/ledger"
	"github.com/Anastylosis/Custodian/internal/vfs"
)

// FileRun checks files for damage and keeps each outcome as it comes, so a
// run that is stopped goes on where it was.
type FileRun struct {
	FS vfs.FS
	// Local turns the server's path into the one FS knows.
	Local func(string) string
	Save  func(context.Context, ledger.FileCheck) error
	// Full has ffmpeg read all of each file, one after the other. Otherwise
	// only headers are read, Workers files at a time.
	Full    bool
	FFmpeg  string
	Workers int
	// Known are paths, as the server has them, of files that were there before.
	Known []string
	// Done is told after each file.
	Done func(done, all, damaged int)
}

// gaveUp is how many files in a row may be missing before the library itself
// is suspected to be out of reach.
const gaveUp = 20

// ErrUnreachable is a library whose files are not where they should be.
var ErrUnreachable = errors.New("the library's files are not where sidecars.path_map says")

// Check checks the files. One that is missing is only believed while others
// are there: a disk that is not mounted is no damage.
func (r FileRun) Check(ctx context.Context, files []ledger.AuditFile) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	workers := max(r.Workers, 1)
	if r.Full {
		workers = 1
	}
	var (
		mu            sync.Mutex
		failed        error
		done, damaged int
		missing       []ledger.FileCheck
		first         string // of the missing
		there         = r.Known
	)
	save := func(cs ...ledger.FileCheck) error {
		for _, c := range cs {
			if err := r.Save(ctx, c); err != nil {
				return err
			}
			done++
			if c.Result == ledger.FileDamaged {
				damaged++
			}
		}
		if r.Done != nil && len(cs) > 0 {
			r.Done(done, len(files), damaged)
		}
		return nil
	}
	believe := func() error {
		if len(missing) == 0 {
			return nil
		}
		for _, p := range there {
			if f, err := r.open(ctx, r.Local(p)); err == nil {
				_ = f.Close()
				err := save(missing...)
				missing = nil
				return err
			}
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		return fmt.Errorf("%w: %d in a row are missing, such as %s; check that setting, and that the disk is mounted", ErrUnreachable, len(missing), first)
	}
	next := make(chan ledger.AuditFile)
	var wg sync.WaitGroup
	for range workers {
		wg.Go(func() {
			for f := range next {
				if ctx.Err() != nil {
					continue // empty the channel
				}
				c, gone, err := r.one(ctx, f)
				mu.Lock()
				switch {
				case failed != nil:
				case err != nil:
					failed = err
				case gone:
					if len(missing) == 0 {
						first = r.Local(f.Path)
					}
					if missing = append(missing, c); len(missing) >= gaveUp {
						failed = believe()
					}
				default:
					there = []string{f.Path}
					failed = save(append(missing, c)...)
					missing = nil
				}
				if failed != nil {
					cancel()
				}
				mu.Unlock()
			}
		})
	}
	for _, f := range files {
		if ctx.Err() != nil {
			break
		}
		next <- f
	}
	close(next)
	wg.Wait()
	if failed == nil && ctx.Err() == nil {
		failed = believe()
	}
	if failed != nil {
		return failed
	}
	return ctx.Err()
}

func pick(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

// one checks a file. gone is one that is not there; an error says nothing of
// the file.
func (r FileRun) one(ctx context.Context, f ledger.AuditFile) (c ledger.FileCheck, gone bool, err error) {
	c = ledger.FileCheck{FileID: f.ID, Full: r.Full, Size: f.Size, ModTime: f.ModTime, Result: ledger.FileOK}
	at := r.Local(f.Path)
	file, err := r.open(ctx, at)
	if errors.Is(err, fs.ErrNotExist) || errors.Is(err, vfs.ErrNotExist) {
		c.Result, c.Detail = ledger.FileDamaged, "not on disk"
		return c, true, nil
	}
	if err != nil {
		return r.unreadable(ctx, c, err)
	}
	defer func() { _ = file.Close() }()
	size, err := file.Seek(0, io.SeekEnd)
	if err != nil {
		return r.unreadable(ctx, c, err)
	}
	if size != f.Size {
		c.Result = ledger.FileDamaged
		c.Detail = fmt.Sprintf("%s on disk, where the server knows %s", confirm.HumanBytes(size), confirm.HumanBytes(f.Size))
		if size > 0 {
			c.Detail += ": changed since the last scan, or cut"
		}
		return c, false, nil
	}
	if r.Full {
		problem, err := r.play(ctx, at, f.Duration)
		if err != nil {
			return c, false, err
		}
		if problem != "" {
			c.Result, c.Detail = ledger.FileDamaged, problem
		}
		return c, false, nil
	}
	res, err := container.Check(file, size)
	if err != nil {
		return r.unreadable(ctx, c, err)
	}
	switch {
	case res.Problem != "":
		c.Result, c.Detail = ledger.FileDamaged, res.Problem
	case res.Unsure != "":
		c.Result, c.Detail = ledger.FileUnknown, res.Unsure
	}
	return c, false, nil
}

// unreadable tells a file the disk will not give from a lost connection,
// which ends the run.
func (r FileRun) unreadable(ctx context.Context, c ledger.FileCheck, err error) (ledger.FileCheck, bool, error) {
	if ctx.Err() != nil || errors.Is(err, vfs.ErrBackendDown) {
		return c, false, err
	}
	c.Result, c.Detail = ledger.FileDamaged, "cannot be read: "+err.Error()
	return c, false, nil
}

func (r FileRun) open(ctx context.Context, at string) (vfs.File, error) {
	rc, err := r.FS.Open(ctx, at)
	if err != nil {
		return nil, err
	}
	f, ok := rc.(vfs.File)
	if !ok {
		_ = rc.Close()
		return nil, fmt.Errorf("audit: %s cannot read a file in parts", r.FS.Describe())
	}
	return f, nil
}

// watched remembers a failed read, which ffmpeg would take for damage.
type watched struct {
	vfs.File
	failed func(error)
}

func (w watched) Read(b []byte) (int, error) {
	n, err := w.File.Read(b)
	if err != nil && !errors.Is(err, io.EOF) {
		w.failed(err)
	}
	return n, err
}

var (
	address  = regexp.MustCompile(` @ 0x[0-9a-f]+`)
	harmless = regexp.MustCompile(`(?i)non.monoton|deprecated pixel format|last message repeated|timestamps are unset|application provided invalid`)
)

// tooShort is how much of a video may be missing from what was played: the
// length the server knows is the container's, often a little off.
func tooShort(played, known float64) bool {
	return known > 0 && known-played > max(5, known*0.02)
}

// play has ffmpeg decode the whole file and returns what is wrong with it.
// ffmpeg reads it from here, over HTTP on this machine only, so the same way
// works for a local library and one behind SSH.
func (r FileRun) play(ctx context.Context, at string, duration float64) (string, error) {
	var mu sync.Mutex
	var readErr error
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return "", err
	}
	name := "/video" + path.Ext(at)
	srv := &http.Server{ReadHeaderTimeout: 10 * time.Second, Handler: http.HandlerFunc(func(w http.ResponseWriter, q *http.Request) {
		if q.URL.Path != name {
			http.NotFound(w, q)
			return
		}
		fail := func(err error) {
			mu.Lock()
			defer mu.Unlock()
			if readErr == nil {
				readErr = err
			}
		}
		f, err := r.open(q.Context(), at)
		if err != nil {
			fail(err)
			http.Error(w, "unreadable", http.StatusInternalServerError)
			return
		}
		defer func() { _ = f.Close() }()
		w.Header().Set("Content-Type", "application/octet-stream")
		http.ServeContent(w, q, "", time.Time{}, watched{f, fail})
	})}
	go func() { _ = srv.Serve(l) }()
	defer func() { _ = srv.Close() }()

	u := url.URL{Scheme: "http", Host: l.Addr().String(), Path: name}
	cmd := exec.CommandContext(ctx, pick(r.FFmpeg, "ffmpeg"), "-hide_banner", "-nostdin", "-nostats", "-v", "error",
		"-progress", "pipe:1", "-i", u.String(), "-map", "0:v?", "-map", "0:a?", "-f", "null", "-")
	var progress, messages bytes.Buffer
	cmd.Stdout, cmd.Stderr = &progress, &tail{Buffer: &messages}
	runErr := cmd.Run()
	if ctx.Err() != nil {
		return "", ctx.Err()
	}
	mu.Lock()
	defer mu.Unlock()
	if readErr != nil {
		if errors.Is(readErr, vfs.ErrBackendDown) {
			return "", readErr
		}
		return "cannot be read to the end: " + readErr.Error(), nil
	}
	var exit *exec.ExitError
	if runErr != nil && !errors.As(runErr, &exit) {
		return "", fmt.Errorf("running ffmpeg: %w", runErr)
	}
	first, n := complaints(messages.String(), u.String())
	played := lastTime(progress.String())
	switch {
	case runErr != nil:
		return "ffmpeg cannot play it: " + pick(first, runErr.Error()), nil
	case tooShort(played, duration):
		return fmt.Sprintf("plays for %s of %s", clock(played), clock(duration)), nil
	case n > 0:
		return fmt.Sprintf("plays to the end with %d errors, the first: %s", n, first), nil
	}
	return "", nil
}

// tail keeps the first megabyte: a badly damaged file has endless complaints.
type tail struct{ *bytes.Buffer }

func (t *tail) Write(b []byte) (int, error) {
	if room := 1<<20 - t.Len(); room > 0 {
		t.Buffer.Write(b[:min(room, len(b))])
	}
	return len(b), nil
}

func complaints(text, from string) (first string, n int) {
	sc := bufio.NewScanner(strings.NewReader(text))
	for sc.Scan() {
		line := strings.TrimSpace(address.ReplaceAllString(strings.ReplaceAll(sc.Text(), from, "the file"), ""))
		if line == "" || harmless.MatchString(line) {
			continue
		}
		n++
		if first == "" {
			first = line
		}
	}
	return first, n
}

// lastTime is how far ffmpeg got, from its progress report.
func lastTime(progress string) float64 {
	at := 0.0
	for _, line := range strings.Split(progress, "\n") {
		if v, ok := strings.CutPrefix(strings.TrimSpace(line), "out_time_us="); ok {
			if us, err := strconv.ParseFloat(v, 64); err == nil && us/1e6 > at {
				at = us / 1e6
			}
		}
	}
	return at
}
