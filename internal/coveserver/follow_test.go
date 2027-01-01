package coveserver

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Anastylosis/Custodian/internal/server"
)

// followCove has video 1 with file 11, and knows a file's new path once it
// has scanned it.
type followCove struct {
	mu    sync.Mutex
	path  string // where file 11 is for Cove
	disk  string // where it is on disk
	stuck bool   // a scan never starts
	fails bool   // a scan fails
	calls []string
}

func (f *followCove) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	p := r.URL.Path
	if p != "/api/videos/find" && !strings.HasPrefix(p, "/api/jobs/") || r.Method == http.MethodDelete {
		f.calls = append(f.calls, r.Method+" "+p)
	}
	switch {
	case p == "/api/videos/find":
		_, _ = fmt.Fprintf(w, `{"items":[{"id":1,"files":[{"id":11,"path":%q}]}],"totalCount":1}`, f.path)
	case p == "/api/metadata/scan":
		var o struct{ Paths []string }
		_ = json.NewDecoder(r.Body).Decode(&o)
		if !f.stuck && !f.fails && slices.Contains(o.Paths, f.disk) {
			f.path = f.disk
		}
		_, _ = w.Write([]byte(`{"jobId":"j1"}`))
	case p == "/api/videos/1/rescan":
		_, _ = w.Write([]byte(`{"jobId":"j2"}`))
	case strings.HasPrefix(p, "/api/jobs/"):
		status := "completed"
		if f.stuck {
			status = "pending"
		} else if f.fails {
			status = "failed"
		}
		_, _ = fmt.Fprintf(w, `{"id":"j1","status":%q,"error":"boom"}`, status)
	case p == "/api/metadata/library-folders":
		_, _ = w.Write([]byte(`[{"path":"/media/lib"}]`))
	default:
		problem(w, 404, "no "+p)
	}
}

func newFollowCove(t *testing.T) (*followCove, *Server) {
	f := &followCove{path: "/media/lib/a.mp4", disk: "/media/lib/New/b.mp4"}
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	s := New(Options{URL: srv.URL, APIToken: "tok", StaleWait: time.Millisecond})
	s.poll = time.Millisecond
	return f, s
}

func TestFollow(t *testing.T) {
	ctx := context.Background()
	f, s := newFollowCove(t)
	if err := s.Recaption(ctx, "11"); err == nil {
		t.Error("recaptioned a file whose video is not known")
	}
	if err := s.Follow(ctx, "11", "/media/lib/New/other.mp4"); err == nil || !strings.Contains(err.Error(), "did not recognise") {
		t.Errorf("a file that is not there: %v", err)
	}
	if err := s.Follow(ctx, "12", "/media/lib/New/b.mp4"); err == nil {
		t.Error("followed another file")
	}
	if err := s.Follow(ctx, "11", "/media/lib/New/b.mp4"); err != nil || f.path != "/media/lib/New/b.mp4" {
		t.Errorf("follow: %v, at %s", err, f.path)
	}
	f.calls = nil
	if err := s.Follow(ctx, "11", "/media/lib/New/b.mp4"); err != nil || len(f.calls) != 0 {
		t.Errorf("one Cove already has there: %v, asked %v", err, f.calls)
	}
	if err := s.Recaption(ctx, "11"); err != nil || !slices.Contains(f.calls, "POST /api/videos/1/rescan") {
		t.Errorf("recaption: %v, asked %v", err, f.calls)
	}
	f.path, f.fails = "/media/lib/a.mp4", true
	if err := s.Follow(ctx, "11", "/media/lib/New/b.mp4"); err == nil || errors.Is(err, server.ErrBusy) {
		t.Errorf("a failed scan: %v", err)
	}
}

func TestFollowGivesUpOnABusyCove(t *testing.T) {
	f, s := newFollowCove(t)
	f.stuck, s.followWait = true, 30*time.Millisecond
	if err := s.Follow(context.Background(), "11", "/media/lib/New/b.mp4"); !errors.Is(err, server.ErrBusy) {
		t.Errorf("%v", err)
	}
	if !slices.ContainsFunc(f.calls, func(c string) bool { return strings.HasPrefix(c, "DELETE ") || strings.Contains(c, "cancel") }) {
		t.Errorf("the scan was left queued: %v", f.calls)
	}
}

func TestFollowsInto(t *testing.T) {
	_, s := newFollowCove(t)
	for dir, ok := range map[string]bool{"/media/lib": true, "/media/lib/New/Deep": true, "/media/library": false, "/tmp": false} {
		if why, err := s.FollowsInto(context.Background(), dir); err != nil || (why == "") != ok {
			t.Errorf("%s: %q %v", dir, why, err)
		}
	}
}
