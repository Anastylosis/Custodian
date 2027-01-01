package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"flag"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Anastylosis/Custodian/internal/config"
	"github.com/Anastylosis/Custodian/internal/ledger"
	"github.com/Anastylosis/shared/jobs"
	"github.com/Anastylosis/shared/mcpserve"
	stash "github.com/Anastylosis/stash-go"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/spf13/cobra"
)

var updateGolden = flag.Bool("update-mcp", false, "rewrite the lists of MCP tools in testdata")

// The whole list as an app sees it: names, texts, annotations and arguments. A
// change of it is a change of what people have agreed to.
func TestMCPToolLists(t *testing.T) {
	for name, allow := range map[string][]string{"mcp_tools_default.json": nil, "mcp_tools_all.json": config.MCPGroups} {
		cfg := &config.Config{MCP: config.MCP{Allow: allow, CaptionDirs: map[string]string{"downloads": "/data/loose"}}}
		lab := &mcpLab{session: connectMCP(t, mcpConfig{cfg: cfg})}
		res, err := lab.session.ListTools(context.Background(), nil)
		if err != nil {
			t.Fatal(err)
		}
		type tool struct{ Name, Description, Annotations, Arguments any }
		list := []tool{}
		for _, x := range res.Tools {
			list = append(list, tool{x.Name, x.Description, x.Annotations, x.InputSchema})
			if allow == nil && !x.Annotations.ReadOnlyHint && x.Name != toolStopJob {
				t.Errorf("%s writes and is offered without a group", x.Name)
			}
		}
		var got bytes.Buffer
		enc := json.NewEncoder(&got)
		enc.SetEscapeHTML(false)
		enc.SetIndent("", "  ")
		if err := enc.Encode(list); err != nil {
			t.Fatal(err)
		}
		file := filepath.Join("testdata", name)
		if *updateGolden {
			if err := os.WriteFile(file, got.Bytes(), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		want, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		if got.String() != strings.ReplaceAll(string(want), "\r\n", "\n") {
			t.Errorf("the tools are not those of %s; if that is meant, run the test with -update-mcp and read the diff", file)
		}
	}
}

func TestMCPGroupsDecideTheTools(t *testing.T) {
	for allow, want := range map[string][]string{
		"":         nil,
		"ledger":   {toolSync, toolScan, toolRuntimes, toolRejudge, toolPlan, toolRule, toolComplete},
		"apply":    {toolApply, toolUndo},
		"organize": {toolFileApply},
		"identify": {toolIdentifyApply, toolFixApply, toolRefreshApply},
	} {
		cfg := &config.Config{MCP: config.MCP{Allow: strings.Fields(allow)}}
		var got []string
		for _, n := range (&mcpLab{session: connectMCP(t, mcpConfig{cfg: cfg})}).tools(t) {
			if i := slices.IndexFunc(mcpToolRules, func(r mcpToolRule) bool { return r.name == n }); mcpToolRules[i].group != "" {
				got = append(got, n)
			}
		}
		slices.Sort(got)
		slices.Sort(want)
		if !slices.Equal(got, want) {
			t.Errorf("%q gives %v, want %v", allow, got, want)
		}
	}
	for _, bad := range []string{"prune", "Apply", "all"} {
		_, _, err := newMCPServer(mcpConfig{cfg: &config.Config{MCP: config.MCP{Allow: []string{bad}}}})
		if err == nil || !strings.Contains(err.Error(), "ledger, apply, organize, identify") {
			t.Errorf("%s: %v", bad, err)
		}
	}
	// Without its preview an applying tool is of no use.
	lab := &mcpLab{session: connectMCP(t, mcpConfig{cfg: &config.Config{MCP: config.MCP{Allow: config.MCPGroups}}, disable: []string{toolApplyPreview}})}
	if got := lab.tools(t); slices.Contains(got, toolApply) || !slices.Contains(got, toolUndo) {
		t.Errorf("%v", got)
	}
}

// Every field of every answer says whether it stays with names hidden.
func TestMCPEveryFieldIsDecided(t *testing.T) {
	cfg := &config.Config{MCP: config.MCP{Allow: config.MCPGroups, CaptionDirs: map[string]string{"x": "/data/x"}}}
	_, m, err := newMCPServer(mcpConfig{cfg: cfg})
	if err != nil {
		t.Fatal(err)
	}
	if len(m.outs) != len(mcpToolNames) {
		t.Errorf("%d tools of %d", len(m.outs), len(mcpToolNames))
	}
	seen := map[reflect.Type]bool{}
	var walk func(reflect.Type)
	walk = func(x reflect.Type) {
		for x.Kind() == reflect.Pointer || x.Kind() == reflect.Slice || x.Kind() == reflect.Map {
			x = x.Elem()
		}
		if x.Kind() != reflect.Struct || seen[x] {
			return
		}
		seen[x] = true
		for i := range x.NumField() {
			f := x.Field(i)
			if tag := f.Tag.Get("show"); f.IsExported() && holdsValue(f.Type) && tag != "yes" && tag != "no" {
				t.Errorf("%s.%s: does it stay under --hide-names? Give it show:\"yes\" or show:\"no\"", x, f.Name)
			}
			walk(f.Type)
		}
	}
	for _, x := range m.outs {
		walk(x)
	}
}

// With every group allowed, nothing that would need a name to agree to is
// offered, and the rest gives no name away.
func TestMCPHideNamesWithGroups(t *testing.T) {
	lab, s := newMCPWorld(t, false, func(c *mcpConfig) { c.hideNames, c.flags = true, " --ledger /secret/place" }, config.MCPGroups...)
	s.edit("11", func(sc *stash.Scene) { sc.Title = "MARKER" })
	for i, id := range []string{"40", "41"} {
		s.put(t, id, "/data/keep/Harbour"+id+".mp4", 500, func(sc *stash.Scene) {
			sc.StashIDs = []stash.StashID{{Endpoint: boxEndpoint, ID: "harbour"}}
			sc.Files[0].Duration = float64(600 * (i + 1))
		})
	}
	lab.ready(t)
	for _, n := range lab.tools(t) {
		if i := slices.IndexFunc(mcpToolRules, func(r mcpToolRule) bool { return r.name == n }); mcpToolRules[i].named {
			t.Errorf("%s is offered", n)
		}
	}
	lab.ledger(t, func(l *ledger.Ledger) {
		if _, err := l.AppendMutation(context.Background(), ledger.Mutation{Kind: "move", Target: "MARKER", From: "/data/MARKER", To: "/data/MARKER", Note: "MARKER"}); err != nil {
			t.Fatal(err)
		}
	})
	if log := callInto[mcpLog](t, lab, toolLog, nil); log.Total != 1 || log.Entries[0].Kind != "move" {
		t.Errorf("%+v", log)
	}
	if r := run[mcpFetched](t, lab, toolRuntimes, nil); len(r.Sources) != 1 || r.Sources[0].Source != "stash-box" || r.Sources[0].LookedUp == 0 {
		t.Errorf("%+v", r)
	}
	var all strings.Builder
	for _, c := range []struct {
		tool string
		args toolArgs
	}{{toolSync, nil}, {toolScan, nil}, {toolRejudge, nil}, {toolPlan, nil}, {toolPlanPreview, nil}, {toolRuntimes, nil}, {toolLog, nil},
		{toolJobStatus, nil}, {toolStatus, nil}, {toolGroups, nil}, {toolEffects, nil}, {toolNext, nil}} {
		text, _ := lab.call(t, c.tool, c.args)
		all.WriteString(text)
	}
	s.down = os.ErrNotExist
	text, _ := lab.call(t, toolSync, nil)
	all.WriteString(text)
	for _, w := range []string{"MARKER", "Market", "market", "Pier", "pier", "/data", "/secret", "box.example", "file does not exist", "0000000000"} {
		if i := strings.Index(all.String(), w); i >= 0 {
			t.Errorf("%q leaked: …%s…", w, all.String()[max(0, i-100):i+50])
		}
	}
	_, m, err := newMCPServer(lab.cfg)
	if err != nil {
		t.Fatal(err)
	}
	if got := m.heldBack(); !slices.Contains(got, toolApply) || slices.Contains(got, toolSync) {
		t.Errorf("%v", got)
	}
}

// Every command an answer names exists, with its flags.
func TestMCPNamedCommandsParse(t *testing.T) {
	lab, s := newFilingWorld(t, false)
	loose := filepath.Join(filepath.Dir(s.lib), "it's loose")
	if err := os.MkdirAll(loose, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(loose, "2024-05-01 Hester Prynne - Night Fair.srt"), []byte("1\n00:09:50,000 --> 00:09:55,000\nthat was the night for all of us\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := lab.cfg
	conf := *cfg.cfg
	conf.MCP.Allow = nil
	conf.MCP.CaptionDirs = map[string]string{"downloads": loose}
	cfg.cfg, cfg.flags = &conf, " --config /etc/c.yaml --ledger /var/l.sqlite"
	run[mcpScanned](t, lab, toolScan, toolArgs{})
	run[mcpPlan](t, lab, toolPlan, toolArgs{})
	s.urls["https://shop.example/market-day"] = stash.ScrapedScene{Title: "x"}
	s.edit("30", func(sc *stash.Scene) { sc.URLs = []string{"https://shop.example/30"} })
	s.urls["https://shop.example/30"] = stash.ScrapedScene{Title: "x", Details: "more"}
	run[mcpSynced](t, lab, toolSync, toolArgs{"full": true})

	reads := &mcpLab{cfg: cfg, session: connectMCP(t, cfg)}
	var text strings.Builder
	for _, c := range []struct {
		tool string
		args toolArgs
	}{{toolPlanPreview, toolArgs{"limit": 1}}, {toolApplyPreview, nil}, {toolFilePreview, nil}, {toolCaptionsPreview, nil}, {toolIdentifyPreview, toolArgs{"via": "url", "limit": 2}}} {
		res := callInto[map[string]any](t, reads, c.tool, c.args)
		result := res["result"].(map[string]any)
		note, _ := result["to_apply"].(string)
		if c.tool == toolPlanPreview {
			note = result["notes"].([]any)[0].(string)
		}
		if note == "" || !strings.Contains(note, "--ledger /var/l.sqlite") {
			t.Errorf("%s names no command: %s", c.tool, mustJSON(result))
		}
		text.WriteString(note + "\n")
	}
	n := 0
	for _, x := range regexp.MustCompile("`custodian ([^`]*)`").FindAllStringSubmatch(text.String(), -1) {
		n++
		args := shellWords(x[1])
		cmd, rest, err := NewRootCmd("", "", "").Find(args)
		if err == nil {
			cmd.RunE, cmd.Run = nil, func(*cobra.Command, []string) {}
			err = cmd.ParseFlags(rest)
		}
		if err != nil {
			t.Errorf("custodian %s: %v", x[1], err)
		}
		if strings.Contains(x[1], "captions") && !slices.Contains(args, loose) {
			t.Errorf("%q does not name the folder", args)
		}
	}
	if n != 6 {
		t.Errorf("%d commands in\n%s", n, text.String())
	}
}

// shellWords splits as sh does, or a Windows program, for the quotes quoteArg
// writes.
func shellWords(s string) (out []string) {
	if runtime.GOOS == "windows" {
		for _, w := range regexp.MustCompile(`"[^"]*"|\S+`).FindAllString(s, -1) {
			if in, ok := strings.CutPrefix(w, `"`); ok {
				w = strings.TrimSuffix(in, `"`)
				if end := len(w) - len(strings.TrimRight(w, `\`)); end > 0 {
					w = w[:len(w)-end/2]
				}
			}
			out = append(out, w)
		}
		return out
	}
	word, in, quoted := strings.Builder{}, false, false
	for i := 0; i < len(s); i++ {
		switch c := s[i]; {
		case c == '\'':
			quoted, in = !quoted, true
		case quoted:
			word.WriteByte(c)
		case c == '\\':
			i++
			word.WriteByte(s[i])
		case c == ' ':
			if in {
				out = append(out, word.String())
			}
			word.Reset()
			in = false
		default:
			word.WriteByte(c)
			in = true
		}
	}
	return append(out, word.String())
}

func TestMCPQuotedArgumentsComeBack(t *testing.T) {
	for _, s := range []string{"plain", "with space", "it's loose", `C:\media\my subs`, `C:\my subs\`, `D:\`, "/srv/a b/"} {
		if got := shellWords("x --dir " + quoteArg(s) + " --commit"); len(got) != 4 || got[2] != s || got[3] != "--commit" {
			t.Errorf("%s: %q", s, got)
		}
	}
}

func TestMCPSetupFlags(t *testing.T) {
	dir := t.TempDir()
	own := filepath.Join(dir, "my config.yaml")
	if err := os.WriteFile(own, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", dir)
	t.Setenv("XDG_DATA_HOME", dir)
	t.Setenv("XDG_CONFIG_HOME", dir)
	if flags, _, err := setupFlags("", config.DefaultConfigPath(), ""); err != nil || flags != "" {
		t.Errorf("%q %v", flags, err)
	}
	flags, path, err := setupFlags(own, own, "l.sqlite")
	if err != nil || !filepath.IsAbs(path) || !strings.Contains(flags, quoteArg(own)) || !strings.Contains(flags, "--ledger ") {
		t.Errorf("%q %q %v", flags, path, err)
	}
}

func TestMCPVisible(t *testing.T) {
	for in, want := range map[string]string{
		"plain Zoë 花子\n\tx": "plain Zoë 花子\n\tx",
		"a\u202eb":          "a[U+202E]b",
		"a\x1b[2Jb":         "a[U+001B][2Jb",
		"\ufeffa\u200b":     "[U+FEFF]a[U+200B]",
		// A joiner stays where it does something.
		"👩\u200d💻 a\u200db": "👩\u200d💻 a[U+200D]b",
	} {
		if got := shownText(in); got != want {
			t.Errorf("%q: %q", in, got)
		}
	}
}

// The app closes stdin while a job writes: it finishes what it is on, and only
// the protocol was on stdout.
func TestMCPClosingTheApp(t *testing.T) {
	lab, s := newMCPWorld(t, false, nil, config.MCPLedger, config.MCPApply)
	lab.ready(t)
	srv, m, err := newMCPServer(lab.cfg)
	if err != nil {
		t.Fatal(err)
	}
	in, app := io.Pipe()
	var out lockedBuffer
	moving, goOn := make(chan struct{}), make(chan struct{})
	first := true
	s.before = func(op string) {
		if op == "move" && first {
			first = false
			close(moving)
			<-goOn
		}
	}
	ended := make(chan error, 1)
	go func() {
		ended <- m.serve(context.Background(), srv, mcpserve.Options{In: in, Out: &out, Wait: 20 * time.Second})
	}()
	send := func(line string) {
		if _, err := io.WriteString(app, line+"\n"); err != nil {
			t.Error(err)
		}
	}
	send(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"t","version":"0"}}}`)
	send(`{"jsonrpc":"2.0","method":"notifications/initialized"}`)
	send(`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"apply_preview","arguments":{}}}`)
	id := ""
	for start := time.Now(); id == "" && time.Since(start) < 10*time.Second; time.Sleep(5 * time.Millisecond) {
		if found := regexp.MustCompile(`"structuredContent":.*?"preview_id":"(\w+)"`).FindStringSubmatch(out.String()); found != nil {
			id = found[1]
		}
	}
	send(`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"apply_groups","arguments":{"preview_id":"` + id + `"}}}`)
	<-moving
	_ = app.Close()
	select {
	case err := <-ended:
		t.Fatalf("it left while a file was being moved: %v", err)
	case <-time.After(100 * time.Millisecond):
	}
	close(goOn)
	select {
	case err := <-ended:
		if err != nil {
			t.Error(err)
		}
	case <-time.After(20 * time.Second):
		t.Fatal("it does not end")
	}
	for _, line := range strings.Split(strings.TrimSpace(out.String()), "\n") {
		if !json.Valid([]byte(line)) || !strings.Contains(line, `"jsonrpc"`) {
			t.Errorf("stdout has %q", line)
		}
	}
	// What was done is whole, and nothing is left open.
	log := callInto[mcpLog](t, lab, toolLog, toolArgs{"outcome": "pending"})
	if log.Total != 0 {
		t.Errorf("%s", mustJSON(log))
	}
	u := callInto[mcpJobOf[mcpPreviewOf[mcpUndoEntry]]](t, lab, toolUndoPreview, toolArgs{"run": callInto[mcpLog](t, lab, toolLog, toolArgs{}).Entries[0].Run})
	if u.Result == nil || u.Result.Acts != 1 {
		t.Errorf("%s", mustJSON(u))
	}
}

// A write that never ends does not keep the server, which then says where to look.
func TestMCPClosingGivesUp(t *testing.T) {
	_, m, err := newMCPServer(mcpConfig{cfg: &config.Config{}, wait: time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	stuck := make(chan struct{})
	t.Cleanup(func() { close(stuck); <-m.jobs.Close() })
	if _, err := runMCPJob(context.Background(), m, "x", nil, func(context.Context, *jobs.Job) (*mcpSynced, error) { <-stuck; return nil, nil }); err != nil {
		t.Fatal(err)
	}
	in, app := io.Pipe()
	_ = app.Close()
	s := mcp.NewServer(&mcp.Implementation{Name: "t", Version: "0"}, nil)
	err = m.serve(context.Background(), s, mcpserve.Options{In: in, Out: io.Discard, Wait: 50 * time.Millisecond})
	if err == nil || !strings.Contains(err.Error(), "PENDING") {
		t.Errorf("%v", err)
	}
}

func TestMCPEndsOnASignal(t *testing.T) {
	_, m, err := newMCPServer(mcpConfig{cfg: &config.Config{}})
	if err != nil {
		t.Fatal(err)
	}
	ctx, signal := context.WithCancel(context.Background())
	signal()
	in, app := io.Pipe()
	defer func() { _ = app.Close() }()
	s := mcp.NewServer(&mcp.Implementation{Name: "t", Version: "0"}, nil)
	if err := m.serve(ctx, s, mcpserve.Options{In: in, Out: io.Discard, Wait: 5 * time.Second}); err != nil {
		t.Error(err)
	}
	if _, err := runMCPJob(context.Background(), m, "x", nil, func(context.Context, *jobs.Job) (*mcpSynced, error) { return nil, nil }); err == nil {
		t.Error("it still takes jobs")
	}
}
