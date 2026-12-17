package fsplugin

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/rpc"
	"net/rpc/jsonrpc"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

type fakeQuerier struct {
	data string
	err  error
	got  string
}

func (f *fakeQuerier) Execute(_ context.Context, query string, _ map[string]any) (json.RawMessage, error) {
	f.got = query
	return json.RawMessage(f.data), f.err
}

func TestStashRoots(t *testing.T) {
	q := &fakeQuerier{data: `{"configuration":{"general":{"stashes":[{"path":"/data/lib"},{"path":""},{"path":"/data/more"}]}}}`}
	roots, err := StashRoots{Client: q}.Roots(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(roots) != 2 || roots[0] != "/data/lib" || roots[1] != "/data/more" {
		t.Errorf("roots = %v", roots)
	}
	if !strings.Contains(q.got, "stashes") {
		t.Errorf("query = %q", q.got)
	}

	if _, err := (StashRoots{Client: &fakeQuerier{err: errors.New("401")}}).Roots(context.Background()); err == nil {
		t.Error("a failed query must be an error, not an empty list")
	}
	if _, err := (StashRoots{Client: &fakeQuerier{data: `[`}}).Roots(context.Background()); err == nil {
		t.Error("an undecodable answer must be an error")
	}
	if _, err := (StashRoots{}).Roots(context.Background()); err == nil {
		t.Error("no client must be an error")
	}
}

func TestServerConnectionBaseURL(t *testing.T) {
	tests := []struct {
		sc   ServerConnection
		want string
	}{
		{ServerConnection{Scheme: "https", Host: "stash.example", Port: 443}, "https://stash.example:443"},
		{ServerConnection{Host: "localhost", Port: 9999}, "http://localhost:9999"},
		{ServerConnection{Scheme: "http", Host: "0.0.0.0", Port: 9999}, "http://localhost:9999"},
	}
	for _, tc := range tests {
		got, err := tc.sc.baseURL()
		if err != nil || got != tc.want {
			t.Errorf("baseURL(%+v) = %q, %v; want %q", tc.sc, got, err, tc.want)
		}
	}
	for _, sc := range []ServerConnection{{}, {Host: "localhost"}, {Port: 9999}} {
		if _, err := sc.baseURL(); err == nil {
			t.Errorf("baseURL(%+v) should fail", sc)
		}
	}
}

// stashStub answers the one query the plugin sends, and records how it was
// authenticated.
func stashStub(t *testing.T, root string) (ServerConnection, *string) {
	t.Helper()
	var cookie string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if c, err := r.Cookie("session"); err == nil {
			cookie = c.Value
		}
		body, _ := io.ReadAll(r.Body)
		if !strings.Contains(string(body), "stashes") {
			t.Errorf("unexpected request: %s", body)
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{"configuration": map[string]any{
			"general": map[string]any{"stashes": []map[string]any{{"path": root}}},
		}}})
	}))
	t.Cleanup(srv.Close)
	u, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	port, _ := strconv.Atoi(u.Port())
	return ServerConnection{
		Scheme:        u.Scheme,
		Host:          u.Hostname(),
		Port:          port,
		SessionCookie: &SessionCookie{Name: "session", Value: "placeholder-session"},
	}, &cookie
}

// The whole server half as Stash drives it: JSON-RPC over a byte stream, roots
// fetched back from Stash with the session cookie, a structured answer out.
func TestServe_EndToEnd(t *testing.T) {
	root := filepath.Join(t.TempDir(), "lib")
	if err := os.MkdirAll(root, 0o755); err != nil {
		t.Fatal(err)
	}
	src := filepath.Join(root, "clip.en.srt")
	if err := os.WriteFile(src, []byte("body"), 0o644); err != nil {
		t.Fatal(err)
	}
	sc, cookie := stashStub(t, root)

	hostSide, pluginSide := net.Pipe()
	var log bytes.Buffer
	go func() { _ = Serve(pluginSide, pluginSide, &Runner{Log: &log}) }()
	client := rpc.NewClientWithCodec(jsonrpc.NewClientCodec(hostSide))
	defer func() { _ = client.Close() }()

	run := func(args map[string]any) Response {
		t.Helper()
		var out struct {
			Error  *string  `json:"error"`
			Output Response `json:"output"`
		}
		if err := client.Call("RPCRunner.Run", PluginInput{ServerConnection: sc, Args: args}, &out); err != nil {
			t.Fatalf("RPC transport error: %v", err)
		}
		// A refusal must travel as output: PluginOutput.Error becomes an
		// opaque GraphQL error and the code is lost.
		if out.Error != nil {
			t.Fatalf("PluginOutput.Error set: %s", *out.Error)
		}
		return out.Output
	}

	dst := filepath.Join(root, "Some Performer", "clip.en.srt")
	wantOK(t, run(map[string]any{"op": "rename", "src": src, "dst": dst}))
	if _, err := os.Stat(dst); err != nil {
		t.Errorf("rename did not happen: %v", err)
	}
	if *cookie != "placeholder-session" {
		t.Errorf("Stash was called back with cookie %q", *cookie)
	}
	wantCode(t, run(map[string]any{"op": "remove", "path": filepath.Join(filepath.Dir(root), "clip.en.srt")}), CodeForbidden)
	wantOK(t, run(map[string]any{"op": "read", "path": dst}))

	var stopped bool
	if err := client.Call("RPCRunner.Stop", struct{}{}, &stopped); err != nil || !stopped {
		t.Errorf("Stop = %v, %v", stopped, err)
	}

	// The audit trail: mutations at info, refusals at warning, reads silent.
	got := log.String()
	if !strings.Contains(got, "\x01i\x02custodian-fs: rename") {
		t.Errorf("no info line for the rename in %q", got)
	}
	if !strings.Contains(got, "\x01w\x02custodian-fs: refused remove") || !strings.Contains(got, CodeForbidden) {
		t.Errorf("no warning line for the refusal in %q", got)
	}
	if strings.Contains(got, "read") {
		t.Errorf("a successful read should not be logged: %q", got)
	}
}

func TestRunner_VersionNeedsNoConnection(t *testing.T) {
	var out PluginOutput
	if err := (&Runner{}).Run(PluginInput{Args: map[string]any{"op": "version"}}, &out); err != nil {
		t.Fatal(err)
	}
	if resp := out.Output.(Response); !resp.OK || resp.Protocol != Protocol {
		t.Errorf("version = %+v", resp)
	}
}

func TestRunner_NoConnectionRefusesEverythingElse(t *testing.T) {
	var out PluginOutput
	var log bytes.Buffer
	p := filepath.Join(t.TempDir(), "clip.en.srt")
	if err := (&Runner{Log: &log}).Run(PluginInput{Args: map[string]any{"op": "exists", "path": p}}, &out); err != nil {
		t.Fatal(err)
	}
	wantCode(t, out.Output.(Response), CodeRoots)
	// A failed read-only operation is still worth a line.
	if !strings.Contains(log.String(), "refused exists") {
		t.Errorf("log = %q", log.String())
	}
}

func TestRunner_InjectedRootsAndLogHygiene(t *testing.T) {
	root := t.TempDir()
	var log bytes.Buffer
	r := &Runner{Log: &log, NewRoots: func(ServerConnection) RootProvider { return StaticRoots{root} }}
	var out PluginOutput
	// A newline in a path must not be able to forge a second log line.
	p := filepath.Join(root, "clip\n\x01e\x02forged.en.srt")
	if err := r.Run(PluginInput{Args: map[string]any{"op": "write", "path": p, "content": "AAAA"}}, &out); err != nil {
		t.Fatal(err)
	}
	if n := strings.Count(log.String(), "\n"); n != 1 {
		t.Errorf("want exactly one log line, got %d: %q", n, log.String())
	}
	if strings.Contains(log.String(), "AAAA") {
		t.Error("content must never be logged")
	}
}

func TestStopBeforeRunIsHarmless(t *testing.T) {
	var stopped bool
	if err := (&Runner{}).Stop(struct{}{}, &stopped); err != nil || !stopped {
		t.Errorf("Stop = %v, %v", stopped, err)
	}
}

// The manifest and the code are released together and installed together; a
// manifest that names another binary, interface or version is a plugin that
// does not start, found out on someone's NAS.
func TestManifestMatchesTheCode(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", "packaging", "plugin", "custodian-fs.yml"))
	if err != nil {
		t.Fatal(err)
	}
	manifest := strings.ReplaceAll(string(raw), "\r\n", "\n")
	for _, line := range []string{
		"\nname: custodian-fs\n",
		"\nversion: " + Version + "\n",
		"\nexec:\n  - custodian-fs-plugin\n",
		"\ninterface: rpc\n",
	} {
		if !strings.Contains(manifest, line) {
			t.Errorf("manifest lacks %q", line)
		}
	}
	for _, key := range []string{"\ntasks:", "\nhooks:", "\nui:", "\nsettings:"} {
		if strings.Contains(manifest, key) {
			t.Errorf("manifest has a %q section; the plugin is runPluginOperation-only", strings.TrimSpace(key))
		}
	}
}

// Every attacker-controlled string, the op name and a root-lookup error
// included, stays on the one warning line.
func TestRunner_LogLinesCannotBeForged(t *testing.T) {
	for name, r := range map[string]*Runner{
		"op":    {NewRoots: func(ServerConnection) RootProvider { return StaticRoots{t.TempDir()} }},
		"roots": {NewRoots: func(ServerConnection) RootProvider { return newlineRoots{} }},
	} {
		t.Run(name, func(t *testing.T) {
			var log bytes.Buffer
			r.Log = &log
			args := map[string]any{"op": "remove", "path": "/data/x.srt"}
			if name == "op" {
				args["op"] = "zz\n\x01i\x02custodian-fs: remove \"/data/x.srt\""
			}
			var out PluginOutput
			if err := r.Run(PluginInput{Args: args}, &out); err != nil {
				t.Fatal(err)
			}
			if n := strings.Count(log.String(), "\n"); n != 1 || !strings.HasPrefix(log.String(), logPrefixWarning) {
				t.Errorf("log = %q, want one warning line", log.String())
			}
		})
	}
}

type newlineRoots struct{}

func (newlineRoots) Roots(context.Context) ([]string, error) {
	return nil, errors.New("down\n\x01i\x02custodian-fs: remove \"/etc/x.srt\"")
}

// A frame past the largest legal write ends the session rather than being
// read whole.
func TestServeBoundsTheFrame(t *testing.T) {
	big := io.MultiReader(strings.NewReader(`{"method":"RPCRunner.Run","params":[{"args":{"op":"write","path":"/x.srt","content":"`),
		io.LimitReader(zeros{}, MaxFrameBytes+1<<20))
	var out bytes.Buffer
	if err := Serve(big, &out, &Runner{}); err != nil {
		t.Fatal(err)
	}
	if out.Len() != 0 {
		t.Errorf("answered an oversized frame: %.200s", out.String())
	}
}

type zeros struct{}

func (zeros) Read(p []byte) (int, error) {
	for i := range p {
		p[i] = 'A'
	}
	return len(p), nil
}
