package stashfs

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"testing"

	"github.com/Anastylosis/Custodian/internal/vfs"
)

// scriptedRunner answers every call with a canned reply and records what it
// was asked, so the wire format can be pinned with literal strings — the paths
// here are another machine's, and must not depend on the one running the test.
type scriptedRunner struct {
	reply string
	err   error
	calls []map[string]any
	ids   []string
}

func (s *scriptedRunner) RunPluginOperation(_ context.Context, pluginID string, args map[string]any) (json.RawMessage, error) {
	s.calls = append(s.calls, args)
	s.ids = append(s.ids, pluginID)
	if s.err != nil {
		return nil, s.err
	}
	return json.RawMessage(s.reply), nil
}

func TestPathsReachThePluginVerbatim(t *testing.T) {
	// Forward slashes, backslashes, a drive letter, a UNC path, spaces and the
	// punctuation media filenames are full of: none of it is this package's to
	// interpret.
	paths := []string{
		"/data/lib/Some Performer/clip.en.srt",
		`B:\lib\Some Performer\clip.en.srt`,
		`\\nas\share\lib\clip.en.srt`,
		"/data/lib/Some Performer & Friend's (2026) + more/clip.en.srt",
		"/data/lib/unclean/../clip.en.srt", // refusing this is the plugin's job
	}
	for _, p := range paths {
		r := &scriptedRunner{reply: `{"ok":true}`}
		fs := New(r, "")
		ctx := context.Background()

		if _, err := fs.ReadDir(ctx, p); err != nil {
			t.Fatal(err)
		}
		if _, err := fs.Exists(ctx, p); err != nil {
			t.Fatal(err)
		}
		if err := fs.MkdirAll(ctx, p); err != nil {
			t.Fatal(err)
		}
		if err := fs.Remove(ctx, p); err != nil {
			t.Fatal(err)
		}
		if _, err := fs.Open(ctx, p); err != nil {
			t.Fatal(err)
		}
		if err := fs.Rename(ctx, p, p+".moved"); err != nil {
			t.Fatal(err)
		}
		w, err := fs.Create(ctx, p)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write([]byte("hi")); err != nil {
			t.Fatal(err)
		}
		if err := w.Close(); err != nil {
			t.Fatal(err)
		}

		want := []map[string]any{
			{"op": "readdir", "path": p},
			{"op": "exists", "path": p},
			{"op": "mkdirall", "path": p},
			{"op": "remove", "path": p},
			{"op": "read", "path": p},
			{"op": "rename", "src": p, "dst": p + ".moved"},
			{"op": "write", "path": p, "content": "aGk="},
		}
		if len(r.calls) != len(want) {
			t.Fatalf("calls = %v", r.calls)
		}
		for i := range want {
			got, _ := json.Marshal(r.calls[i])
			exp, _ := json.Marshal(want[i])
			if string(got) != string(exp) {
				t.Errorf("call %d = %s, want %s", i, got, exp)
			}
			if r.ids[i] != "custodian-fs" {
				t.Errorf("plugin id = %q", r.ids[i])
			}
		}
	}
}

func TestDescribeCloseAndPluginID(t *testing.T) {
	if got := New(&scriptedRunner{}, "").Describe(); got != "stash plugin custodian-fs" {
		t.Errorf("Describe = %q", got)
	}
	r := &scriptedRunner{reply: `{"ok":true}`}
	fs := New(r, "custodian-fs-dev")
	if got := fs.Describe(); got != "stash plugin custodian-fs-dev" {
		t.Errorf("Describe = %q", got)
	}
	_ = fs.Remove(context.Background(), "/data/lib/clip.en.srt")
	if r.ids[0] != "custodian-fs-dev" {
		t.Errorf("plugin id = %q", r.ids[0])
	}
	if err := fs.Close(); err != nil {
		t.Errorf("Close = %v", err)
	}
}

func TestErrorMappingIsByCode(t *testing.T) {
	tests := []struct {
		reply    string
		is       error
		isNot    []error
		contains string
	}{
		// The messages deliberately say the opposite of the code: mapping must
		// never read them.
		{`{"ok":false,"code":"exists","message":"does not exist"}`, vfs.ErrExist, []error{vfs.ErrNotExist}, "does not exist"},
		{`{"ok":false,"code":"not_exist","message":"already exists"}`, vfs.ErrNotExist, []error{vfs.ErrExist}, "already exists"},
		{`{"ok":false,"code":"too_large","message":"over the limit"}`, ErrTooLarge, []error{vfs.ErrExist, vfs.ErrNotExist}, "over the limit"},
		{`{"ok":false,"code":"forbidden","message":"path \"/etc/x.srt\" is outside Stash's library roots"}`, nil, []error{vfs.ErrExist, vfs.ErrNotExist}, "forbidden"},
		{`{"ok":false,"code":"io","message":"already exists, says the disk"}`, nil, []error{vfs.ErrExist, vfs.ErrNotExist}, "(io)"},
		{`{"ok":false,"code":"exists"}`, vfs.ErrExist, nil, "no message"},
		// No code is not the plugin answering: the backend is down.
		{`{"ok":false,"message":"something"}`, vfs.ErrBackendDown, []error{vfs.ErrExist, vfs.ErrNotExist}, "no code: something"},
		{`{}`, vfs.ErrBackendDown, []error{vfs.ErrExist, vfs.ErrNotExist}, "no code"},
	}
	for _, tc := range tests {
		fs := New(&scriptedRunner{reply: tc.reply}, "")
		err := fs.Rename(context.Background(), "/data/lib/a.en.srt", "/data/lib/b.en.srt")
		if err == nil {
			t.Fatalf("%s: want an error", tc.reply)
		}
		if tc.is != nil && !errors.Is(err, tc.is) {
			t.Errorf("%s: %v is not %v", tc.reply, err, tc.is)
		}
		for _, not := range tc.isNot {
			if errors.Is(err, not) {
				t.Errorf("%s: %v must not be %v", tc.reply, err, not)
			}
		}
		if !strings.Contains(err.Error(), tc.contains) {
			t.Errorf("%s: %q should contain %q", tc.reply, err, tc.contains)
		}
	}
}

func TestEveryMethodSurfacesARefusal(t *testing.T) {
	fs := New(&scriptedRunner{reply: `{"ok":false,"code":"forbidden","message":"no"}`}, "")
	ctx := context.Background()
	p := "/data/lib/clip.en.srt"
	if _, err := fs.ReadDir(ctx, p); err == nil {
		t.Error("ReadDir")
	}
	if _, err := fs.Exists(ctx, p); err == nil {
		t.Error("Exists")
	}
	if _, err := fs.Open(ctx, p); err == nil {
		t.Error("Open")
	}
	if err := fs.MkdirAll(ctx, p); err == nil {
		t.Error("MkdirAll")
	}
	if err := fs.Remove(ctx, p); err == nil {
		t.Error("Remove")
	}
	if err := fs.Rename(ctx, p, p); err == nil {
		t.Error("Rename")
	}
	// Create cannot know yet; the refusal is Close's to report.
	w, err := fs.Create(ctx, p)
	if err != nil {
		t.Fatalf("Create = %v", err)
	}
	if err := w.Close(); err == nil {
		t.Error("Close after Create")
	}
}

func TestTransportAndDecodingFailures(t *testing.T) {
	ctx := context.Background()
	boom := errors.New("stash api: plugin not found")
	err := New(&scriptedRunner{err: boom}, "").Remove(ctx, "/data/lib/clip.en.srt")
	if !errors.Is(err, boom) || !strings.Contains(err.Error(), `remove via plugin "custodian-fs"`) {
		t.Errorf("transport error = %v", err)
	}
	for _, reply := range []string{`"a string, not an object"`, `{"ok":`} {
		if err := New(&scriptedRunner{reply: reply}, "").Remove(ctx, "/data/lib/clip.en.srt"); !errors.Is(err, vfs.ErrBackendDown) || !strings.Contains(err.Error(), "not its format") {
			t.Errorf("reply %s: err = %v", reply, err)
		}
	}
	for _, reply := range []string{`null`, ``, ` null `} {
		if err := New(&scriptedRunner{reply: reply}, "").Remove(ctx, "/data/lib/clip.en.srt"); !errors.Is(err, ErrPluginUnavailable) {
			t.Errorf("reply %q: err = %v, want ErrPluginUnavailable", reply, err)
		}
	}
	if _, err := New(&scriptedRunner{reply: `{"ok":true,"content":"not base64!"}`}, "").Open(ctx, "/data/lib/clip.en.srt"); err == nil {
		t.Error("undecodable content must be an error")
	}
}

func TestNoRunner(t *testing.T) {
	ctx := context.Background()
	for _, fs := range []*FS{New(nil, ""), nil} {
		if _, err := fs.Exists(ctx, "/data/lib/clip.en.srt"); err == nil {
			t.Error("Exists without a runner should fail")
		}
		if _, err := fs.Create(ctx, "/data/lib/clip.en.srt"); err == nil {
			t.Error("Create without a runner should fail")
		}
	}
}

// A cancelled context must stop the call before it leaves: each of these is a
// mutation on someone's server.
func TestCancelledContextSendsNothing(t *testing.T) {
	r := &scriptedRunner{reply: `{"ok":true}`}
	fs := New(r, "")
	ctx, cancel := context.WithCancel(context.Background())
	live, err := fs.Create(ctx, "/data/lib/late.en.srt")
	if err != nil {
		t.Fatal(err)
	}
	cancel()
	p := "/data/lib/clip.en.srt"

	if _, err := fs.ReadDir(ctx, p); !errors.Is(err, context.Canceled) {
		t.Errorf("ReadDir = %v", err)
	}
	if _, err := fs.Exists(ctx, p); !errors.Is(err, context.Canceled) {
		t.Errorf("Exists = %v", err)
	}
	if _, err := fs.Open(ctx, p); !errors.Is(err, context.Canceled) {
		t.Errorf("Open = %v", err)
	}
	if _, err := fs.Create(ctx, p); !errors.Is(err, context.Canceled) {
		t.Errorf("Create = %v", err)
	}
	if err := fs.MkdirAll(ctx, p); !errors.Is(err, context.Canceled) {
		t.Errorf("MkdirAll = %v", err)
	}
	if err := fs.Remove(ctx, p); !errors.Is(err, context.Canceled) {
		t.Errorf("Remove = %v", err)
	}
	if err := fs.Rename(ctx, p, p+"2"); !errors.Is(err, context.Canceled) {
		t.Errorf("Rename = %v", err)
	}
	if _, err := fs.Probe(ctx); !errors.Is(err, context.Canceled) {
		t.Errorf("Probe = %v", err)
	}
	// A writer opened before the cancellation must not send on Close either.
	if err := live.Close(); !errors.Is(err, context.Canceled) {
		t.Errorf("Close = %v", err)
	}
	if len(r.calls) != 0 {
		t.Errorf("calls were sent after cancellation: %v", r.calls)
	}
}

func TestWriter(t *testing.T) {
	ctx := context.Background()

	t.Run("sends once, on the first close", func(t *testing.T) {
		r := &scriptedRunner{reply: `{"ok":true}`}
		w, _ := New(r, "").Create(ctx, "/data/lib/clip.en.srt")
		_, _ = io.Copy(w, strings.NewReader("hello "))
		_, _ = io.Copy(w, strings.NewReader("world"))
		if len(r.calls) != 0 {
			t.Fatal("nothing should be sent before Close")
		}
		if err := w.Close(); err != nil {
			t.Fatal(err)
		}
		if err := w.Close(); err != nil {
			t.Errorf("second Close = %v", err)
		}
		if len(r.calls) != 1 || r.calls[0]["content"] != "aGVsbG8gd29ybGQ=" {
			t.Errorf("calls = %v", r.calls)
		}
		if _, err := w.Write([]byte("late")); err == nil {
			t.Error("Write after Close should fail")
		}
	})

	t.Run("an empty file is still a file", func(t *testing.T) {
		r := &scriptedRunner{reply: `{"ok":true}`}
		w, _ := New(r, "").Create(ctx, "/data/lib/clip.en.srt")
		if err := w.Close(); err != nil {
			t.Fatal(err)
		}
		if len(r.calls) != 1 || r.calls[0]["content"] != "" {
			t.Errorf("calls = %v", r.calls)
		}
	})

	t.Run("over the cap is refused, not truncated", func(t *testing.T) {
		r := &scriptedRunner{reply: `{"ok":true}`}
		w, _ := New(r, "").Create(ctx, "/data/lib/clip.en.srt")
		if _, err := w.Write(bytes.Repeat([]byte{'a'}, MaxContentBytes)); err != nil {
			t.Fatalf("exactly the cap should be accepted: %v", err)
		}
		if _, err := w.Write([]byte{'a'}); !errors.Is(err, ErrTooLarge) {
			t.Errorf("Write over the cap = %v", err)
		}
		if err := w.Close(); !errors.Is(err, ErrTooLarge) {
			t.Errorf("Close = %v", err)
		}
		if len(r.calls) != 0 {
			t.Error("a truncated file was sent")
		}
	})
}

func TestReadDirDecodesEntries(t *testing.T) {
	r := &scriptedRunner{reply: `{"ok":true,"entries":[{"name":"clip.mp4","is_dir":false,"size":11},{"name":"extras","is_dir":true,"size":0}]}`}
	got, err := New(r, "").ReadDir(context.Background(), "/data/lib/Some Performer")
	if err != nil {
		t.Fatal(err)
	}
	want := []vfs.Entry{{Name: "clip.mp4", Size: 11}, {Name: "extras", IsDir: true}}
	if len(got) != 2 || got[0] != want[0] || got[1] != want[1] {
		t.Errorf("entries = %+v", got)
	}
}

func TestProbe(t *testing.T) {
	ctx := context.Background()

	info, err := New(&scriptedRunner{reply: `{"ok":true,"version":"0.1.0","protocol":1}`}, "").Probe(ctx)
	if err != nil || info.Version != "0.1.0" || info.Protocol != Protocol {
		t.Errorf("Probe = %+v, %v", info, err)
	}

	// Not installed, disabled, wrong architecture: Stash errors, or says null.
	for _, r := range []*scriptedRunner{{err: errors.New("stash api: plugin not found")}, {reply: `null`}} {
		_, err := New(r, "").Probe(ctx)
		if !errors.Is(err, ErrPluginUnavailable) || errors.Is(err, ErrPluginIncompatible) {
			t.Errorf("Probe = %v, want ErrPluginUnavailable", err)
		}
	}
	_, err = New(&scriptedRunner{err: errors.New("stash api: plugin not found")}, "").Probe(ctx)
	if !strings.Contains(err.Error(), "plugin not found") || !strings.Contains(err.Error(), "installed and enabled") {
		t.Errorf("the message should carry both the cause and the fix: %v", err)
	}

	// Installed, but another generation.
	info, err = New(&scriptedRunner{reply: `{"ok":true,"version":"9.0.0","protocol":2}`}, "").Probe(ctx)
	if !errors.Is(err, ErrPluginIncompatible) || errors.Is(err, ErrPluginUnavailable) {
		t.Errorf("Probe = %v, want ErrPluginIncompatible", err)
	}
	if info.Version != "9.0.0" || info.Protocol != 2 {
		t.Errorf("the mismatched version should still be reported: %+v", info)
	}
	// Installed, and too old to know the question.
	_, err = New(&scriptedRunner{reply: `{"ok":false,"code":"bad_request","message":"unknown op \"version\""}`}, "").Probe(ctx)
	if !errors.Is(err, ErrPluginIncompatible) {
		t.Errorf("Probe = %v, want ErrPluginIncompatible", err)
	}
}

// dyingRunner answers the probe, then stops answering the way it is told.
type dyingRunner struct {
	after string // "null", "transport" or "roots"
	calls int
}

func (d *dyingRunner) RunPluginOperation(_ context.Context, _ string, args map[string]any) (json.RawMessage, error) {
	d.calls++
	switch args["op"] {
	case "version":
		return json.RawMessage(`{"ok":true,"version":"0.1.0","protocol":1}`), nil
	case "roots":
		return json.RawMessage(`{"ok":true,"size":1}`), nil
	}
	switch d.after {
	case "transport":
		return nil, errors.New("plugin custodian-fs is disabled")
	case "roots":
		return json.RawMessage(`{"ok":false,"code":"roots","message":"reading library roots from Stash: x509"}`), nil
	default:
		return json.RawMessage(`null`), nil
	}
}

// A plugin that stops answering after the probe is a backend gone, and stays
// gone: later calls fail the same way without reaching Stash.
func TestAPluginThatDiesMidRunIsDownForGood(t *testing.T) {
	for _, after := range []string{"null", "transport", "roots"} {
		t.Run(after, func(t *testing.T) {
			r := &dyingRunner{after: after}
			fs := New(r, "")
			ctx := context.Background()
			if _, err := fs.Probe(ctx); err != nil {
				t.Fatalf("Probe: %v", err)
			}
			_, err := fs.ReadDir(ctx, "/data/a")
			if !errors.Is(err, vfs.ErrBackendDown) {
				t.Fatalf("ReadDir error = %v, want ErrBackendDown", err)
			}
			calls := r.calls
			if _, err := fs.Exists(ctx, "/data/a/clip.en.srt"); !errors.Is(err, vfs.ErrBackendDown) {
				t.Errorf("Exists error = %v, want ErrBackendDown", err)
			}
			if r.calls != calls {
				t.Errorf("a call reached Stash after the plugin went down")
			}
		})
	}
}

func TestProbeReportsAPluginThatCannotReadTheRoots(t *testing.T) {
	r := &scriptedRunner{reply: `{"ok":false,"code":"roots","message":"no server_connection"}`}
	fs := New(&probeThenScripted{r}, "")
	if _, err := fs.Probe(context.Background()); !errors.Is(err, vfs.ErrBackendDown) {
		t.Fatalf("Probe error = %v, want ErrBackendDown", err)
	}
}

type probeThenScripted struct{ rest *scriptedRunner }

func (p *probeThenScripted) RunPluginOperation(ctx context.Context, id string, args map[string]any) (json.RawMessage, error) {
	if args["op"] == "version" {
		return json.RawMessage(`{"ok":true,"version":"0.1.0","protocol":1}`), nil
	}
	return p.rest.RunPluginOperation(ctx, id, args)
}

func TestProbeCallsAPluginWithoutTheRootsCheckIncompatible(t *testing.T) {
	r := &scriptedRunner{reply: `{"ok":false,"code":"bad_request","message":"unknown op \"roots\""}`}
	if _, err := New(&probeThenScripted{r}, "").Probe(context.Background()); !errors.Is(err, ErrPluginIncompatible) {
		t.Fatalf("Probe error = %v, want ErrPluginIncompatible", err)
	}
}

// flakyRunner fails its first call, then answers.
type flakyRunner struct{ calls int }

func (f *flakyRunner) RunPluginOperation(context.Context, string, map[string]any) (json.RawMessage, error) {
	f.calls++
	if f.calls == 1 {
		return nil, errors.New("Client.Timeout exceeded")
	}
	return json.RawMessage(`{"ok":true,"exists":true}`), nil
}

// One dropped read is retried; a dropped mutation is not, since it may have
// happened, and the backend counts as down.
func TestATransientErrorIsRetriedOnlyForReads(t *testing.T) {
	ctx := context.Background()
	r := &flakyRunner{}
	if ok, err := New(r, "").Exists(ctx, "/data/x.en.srt"); err != nil || !ok || r.calls != 2 {
		t.Errorf("Exists = %v, %v after %d calls, want true after a retry", ok, err, r.calls)
	}
	r = &flakyRunner{}
	if err := New(r, "").Remove(ctx, "/data/x.en.srt"); !errors.Is(err, vfs.ErrBackendDown) || r.calls != 1 {
		t.Errorf("Remove = %v after %d calls, want down after one", err, r.calls)
	}
}
