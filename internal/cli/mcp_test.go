package cli

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Anastylosis/Custodian/internal/config"
	"github.com/Anastylosis/Custodian/internal/evidence"
	"github.com/Anastylosis/Custodian/internal/ledger"
	"github.com/Anastylosis/Custodian/internal/server"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/spf13/cobra"
)

const (
	mcpKey  = "topsecretkey"
	mcpPass = "hunter2pass"
)

type mcpLab struct {
	cfg     mcpConfig
	session *mcp.ClientSession
	mu      sync.Mutex
	queries []string
	// delay holds the server's answers back.
	delay time.Duration
}

// mcpSeed fills a ledger whose every name, title and note says "marker".
func mcpSeed(t *testing.T, path string) {
	t.Helper()
	ctx := context.Background()
	l, err := ledger.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = l.Close() }()
	run := func(kind string, sum ledger.RunSummary) int64 {
		id, err := l.BeginRun(ctx, kind, "")
		if err != nil {
			t.Fatal(err)
		}
		if err := l.FinishRun(ctx, id, sum); err != nil {
			t.Fatal(err)
		}
		return id
	}
	run("full", ledger.RunSummary{Complete: true, HighWater: "2026-01-01T00:00:00Z"})
	for i, size := range []int64{4 << 30, 1 << 30, 2 << 30, 3 << 30, 5 << 30, 6 << 30} {
		id := fmt.Sprint(i + 1)
		insertSceneFile(t, l, id, "/data/marker dir/marker "+id+".mp4", "marker "+id+".mp4", size, 1920, 1080, 8_000_000, "h264")
	}
	scan := run("scan", ledger.RunSummary{Notes: "marker"})
	ev := []ledger.Evidence{
		{Generator: "stash_id", Kind: "shared_stash_id", Detail: "marker detail"},
		{Generator: "stash_id", Kind: "shared_stash_id", Detail: "https://user:" + mcpPass + "@box.test/graphql?apikey=" + mcpKey + " marker-id"},
	}
	if err := l.ReplaceGroups(ctx, scan, []ledger.Group{
		{Signature: "aaaa1111+bbbb2222", SceneIDs: []string{"1", "2"}, Verdict: ledger.VerdictCertain, Reason: "marker reason", Evidence: ev},
		{Signature: "cccc3333+dddd4444", SceneIDs: []string{"3", "4"}, Verdict: ledger.VerdictProbable, Reason: "marker reason", Evidence: ev},
		{Signature: "eeee5555+ffff6666", SceneIDs: []string{"5", "6"}, Verdict: ledger.VerdictMistag, Reason: "marker reason", Evidence: ev},
	}); err != nil {
		t.Fatal(err)
	}
	if err := l.SetChoice(ctx, "aaaa1111+bbbb2222", "1", []string{"2"},
		[]ledger.Step{{Rule: "tier", Outcome: "tie", Detail: "marker"}, {Rule: "bitrate", Outcome: "keep marker", Detail: "marker"}}); err != nil {
		t.Fatal(err)
	}
	putRuntime(t, l, "1", 600)
	for scene, id := range map[string]string{"1": "marker-id-one", "2": "marker-id-two"} {
		if _, err := l.DB().Exec(`INSERT INTO scene_stash_id(scene_id, endpoint, stash_id) VALUES(?, ?, ?)`,
			scene, "https://user:"+mcpPass+"@box.test/graphql", id); err != nil {
			t.Fatal(err)
		}
	}
}

// putRuntime files a runtime that counts for a scene without title or date.
func putRuntime(t *testing.T, l *ledger.Ledger, scene string, seconds float64) {
	t.Helper()
	if err := l.PutCanonical(context.Background(), ledger.Canonical{
		SceneID: scene, Source: "fss", Origin: "/marker/catalogue", Duration: seconds,
		Title: "marker title", LookupKey: ledger.TitleDateKey("", ""),
	}); err != nil {
		t.Fatal(err)
	}
	if known, err := l.Canonicals(context.Background(), []string{scene}); err != nil || len(known[scene]) == 0 {
		t.Fatalf("the runtime of %s does not count: %v %v", scene, known, err)
	}
}

func newMCPLab(t *testing.T, change func(*mcpConfig)) *mcpLab {
	t.Helper()
	lab := &mcpLab{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		lab.mu.Lock()
		lab.queries = append(lab.queries, string(body))
		delay := lab.delay
		lab.mu.Unlock()
		select {
		case <-time.After(delay):
		case <-r.Context().Done():
			return
		}
		if r.Header.Get("ApiKey") != mcpKey {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"data":{"version":{"version":"v0.32.1","hash":"","build_time":""},"stats":{"scene_count":6}}}`)
	}))
	t.Cleanup(srv.Close)
	t.Setenv("MCP_TEST_KEY", mcpKey)

	dir := t.TempDir()
	library := filepath.Join(dir, "marker library")
	for i := range 6 {
		p := filepath.Join(library, "marker dir", fmt.Sprintf("marker %d.mp4", i+1))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	cfg := &config.Config{
		Stash:      config.Stash{URL: strings.Replace(srv.URL, "://", "://user:"+mcpPass+"@", 1), APIKeyEnv: "MCP_TEST_KEY"},
		Sources:    config.Sources{StashBoxEndpoint: "https://user:" + mcpPass + "@box.test/graphql"},
		Quarantine: config.Quarantine{Dir: "/data/marker quarantine", Tag: "q"},
		Sidecars:   config.SidecarsConfig{Enabled: true, Access: "local", PathMap: []config.PathMapRule{{Stash: "/data", Local: library}}},
	}
	lab.cfg = mcpConfig{cfg: cfg, ledger: filepath.Join(dir, "marker.sqlite"), version: "test"}
	mcpSeed(t, lab.cfg.ledger)
	if change != nil {
		change(&lab.cfg)
	}
	lab.session = connectMCP(t, lab.cfg)
	return lab
}

func connectMCP(t *testing.T, cfg mcpConfig) *mcp.ClientSession {
	t.Helper()
	s, m, err := newMCPServer(cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { <-m.jobs.Close() })
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	st, ct := mcp.NewInMemoryTransports()
	ss, err := s.Connect(ctx, st, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ss.Close() })
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "0"}, nil).Connect(ctx, ct, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cs.Close() })
	return cs
}

type toolArgs = map[string]any

func (l *mcpLab) call(t *testing.T, name string, args toolArgs) (string, bool) {
	t.Helper()
	res, err := l.session.CallTool(context.Background(), &mcp.CallToolParams{Name: name, Arguments: args})
	if err != nil {
		t.Fatalf("%s: protocol error: %v", name, err)
	}
	b, err := json.Marshal(res)
	if err != nil {
		t.Fatal(err)
	}
	return string(b), res.IsError
}

func callInto[T any](t *testing.T, l *mcpLab, name string, args toolArgs) T {
	t.Helper()
	res, err := l.session.CallTool(context.Background(), &mcp.CallToolParams{Name: name, Arguments: args})
	if err != nil {
		t.Fatalf("%s: protocol error: %v", name, err)
	}
	b, _ := json.Marshal(res.StructuredContent)
	var out T
	if res.IsError || json.Unmarshal(b, &out) != nil {
		t.Fatalf("%s: isError=%v %s", name, res.IsError, mustJSON(res.Content))
	}
	return out
}

func mustJSON(v any) string {
	b, _ := json.Marshal(v)
	return string(b)
}

func (l *mcpLab) wantCode(t *testing.T, code, tool string, args toolArgs) {
	t.Helper()
	if text, isError := l.call(t, tool, args); !isError || !strings.Contains(text, code) {
		t.Errorf("%s %v: want %s, got %s", tool, args, code, text)
	}
}

// callAllArgs are the calls that work on the seeded ledger and change nothing.
var callAllArgs = map[string]toolArgs{
	toolStatus: {}, toolGroups: {}, toolEffects: {}, toolSetup: {}, toolNext: {}, toolLog: {}, toolAudit: {},
	toolPlanPreview: {}, toolApplyPreview: {}, toolIdentifyPreview: {"via": "stash-box"}, toolJobStatus: {},
}

// tools are the names of those the server offers.
func (l *mcpLab) tools(t *testing.T) (names []string) {
	t.Helper()
	res, err := l.session.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, tool := range res.Tools {
		names = append(names, tool.Name)
	}
	return names
}

// callAll calls every tool, with every group, and returns all it said.
func (l *mcpLab) callAll(t *testing.T) string {
	t.Helper()
	var b strings.Builder
	say := func(name string, args toolArgs) {
		text, isError := l.call(t, name, args)
		if isError {
			t.Errorf("%s: %s", name, text)
		}
		b.WriteString(text)
	}
	for _, name := range l.tools(t) {
		if args, ok := callAllArgs[name]; ok {
			say(name, args)
		}
	}
	for _, g := range callInto[mcpGroupsOut](t, l, toolGroups, toolArgs{}).Groups {
		say(toolExplain, toolArgs{"id": g.ID})
	}
	return b.String()
}

// dumpLedger is every row of every table.
func dumpLedger(t *testing.T, path string) string {
	t.Helper()
	l, err := ledger.OpenForReading(path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = l.Close() }()
	list := func(q string) (out []string) {
		rows, err := l.DB().Query(q)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = rows.Close() }()
		cols, _ := rows.Columns()
		for rows.Next() {
			v := make([]any, len(cols))
			p := make([]any, len(cols))
			for i := range v {
				p[i] = &v[i]
			}
			if err := rows.Scan(p...); err != nil {
				t.Fatal(err)
			}
			out = append(out, fmt.Sprint(v...))
		}
		return out
	}
	var b strings.Builder
	for _, table := range list(`SELECT name FROM sqlite_master WHERE type = 'table' ORDER BY name`) {
		fmt.Fprintln(&b, table, list(`SELECT * FROM "`+table+`"`))
	}
	return b.String()
}

// treeOf is every file below dir but SQLite's own beside the ledger.
func treeOf(t *testing.T, dir string) string {
	t.Helper()
	var b strings.Builder
	if err := filepath.WalkDir(dir, func(p string, d os.DirEntry, err error) error {
		if err != nil || strings.HasSuffix(p, "-wal") || strings.HasSuffix(p, "-shm") {
			return err
		}
		body := []byte(nil)
		if !d.IsDir() {
			body, err = os.ReadFile(p)
		}
		fmt.Fprintf(&b, "%s %x\n", p, sha256.Sum256(body))
		return err
	}); err != nil {
		t.Fatal(err)
	}
	return b.String()
}

func TestMCPReadsAndPreviewsChangeNothing(t *testing.T) {
	lab := newMCPLab(t, nil)
	before := dumpLedger(t, lab.cfg.ledger)
	files := treeOf(t, filepath.Dir(lab.cfg.ledger))
	lab.callAll(t)
	if after := treeOf(t, filepath.Dir(lab.cfg.ledger)); after != files {
		t.Errorf("files changed:\n%s\nwas:\n%s", after, files)
	}
	if after := dumpLedger(t, lab.cfg.ledger); after != before {
		t.Errorf("the ledger changed:\n%s\nwas:\n%s", after, before)
	}
	for _, q := range lab.queries {
		if strings.Contains(q, "mutation") {
			t.Errorf("a tool sent %s", q)
		}
	}
}

func TestMCPAnswers(t *testing.T) {
	lab := newMCPLab(t, nil)
	st := callInto[mcpStatus](t, lab, toolStatus, toolArgs{})
	if st.Server != "Stash" || st.Scenes != 6 || st.Verdicts["certain"].Groups != 1 || st.LastSync == nil || st.LastSync.Age != "under an hour" {
		t.Errorf("status %+v", st)
	}

	all := callInto[mcpGroupsOut](t, lab, toolGroups, toolArgs{"limit": 2})
	if all.Total != 3 || len(all.Groups) != 2 || all.NextOffset != 2 {
		t.Fatalf("groups %+v", all)
	}
	rest := callInto[mcpGroupsOut](t, lab, toolGroups, toolArgs{"limit": 2, "offset": 2})
	if len(rest.Groups) != 1 || rest.NextOffset != 0 {
		t.Errorf("rest %+v", rest)
	}
	if far := callInto[mcpGroupsOut](t, lab, toolGroups, toolArgs{"offset": 1 << 40}); len(far.Groups) != 0 || far.NextOffset != 0 {
		t.Errorf("past the end %+v", far)
	}

	g := callInto[mcpExplained](t, lab, toolExplain, toolArgs{"id": "aaaa"})
	if g.ID != "aaaa1111+bbbb2222" || !g.Files[0].Keeper || g.Files[0].Scene != "1" || g.Files[0].Path == "" ||
		len(g.Steps) != 2 || g.Evidence[0].Detail != "marker detail" || len(g.Runtimes) != 1 || g.Runtimes[0].Title != "marker title" || g.Commands[0] != "custodian groups dismiss aaaa1111+bbbb2222" {
		t.Errorf("explained %+v", g)
	}

	e := callInto[mcpEffects](t, lab, toolEffects, toolArgs{})
	if e.Ready != 1 || e.Scenes != 1 || e.MistagScenes != 2 || e.DroppedLinks != 1 || e.Dropped[0].Dropped != "marker-id-two" {
		t.Errorf("effects %+v", e)
	}

	s := callInto[mcpSetup](t, lab, toolSetup, toolArgs{})
	if !s.OK || s.Gaps == nil || s.Gaps.ServerScenes != 6 || len(s.Checks) != 3 {
		t.Errorf("setup %+v", s)
	}
}

func TestMCPNextStep(t *testing.T) {
	commands := func(lab *mcpLab) []string {
		var out []string
		for _, s := range callInto[mcpNext](t, lab, toolNext, toolArgs{}).Steps {
			out = append(out, s.Command)
		}
		return out
	}
	lab := newMCPLab(t, nil)
	want := []string{"custodian apply", "custodian groups review --verdict probable,conflicted,rejected"}
	if got := commands(lab); !slices.Equal(got, want) {
		t.Errorf("got %q, want %q", got, want)
	}

	// Asked for with its own ledger, the commands need it too.
	own := newMCPLab(t, func(c *mcpConfig) { c.flags = " --ledger '/some where/l.sqlite'" })
	if got := commands(own); got[0] != "custodian apply --ledger '/some where/l.sqlite'" {
		t.Errorf("commands %q", got)
	}
	hidden := newMCPLab(t, func(c *mcpConfig) { c.flags, c.hideNames = " --ledger /x", true })
	if n := callInto[mcpNext](t, hidden, toolNext, toolArgs{}); !slices.Contains(n.Notes, ownPathsNote) || strings.Contains(mustJSON(n), "/x") {
		t.Errorf("%+v", n)
	}
	if n := callInto[mcpNext](t, lab, toolNext, toolArgs{}); slices.Contains(n.Notes, ownPathsNote) {
		t.Errorf("notes %q", n.Notes)
	}

	alter := func(q string, args ...any) {
		t.Helper()
		l, err := ledger.Open(lab.cfg.ledger)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = l.Close() }()
		if _, err := l.DB().Exec(q, args...); err != nil {
			t.Fatal(err)
		}
	}
	alter(`UPDATE run SET started_at = ? WHERE kind = 'full'`, time.Now().Add(-9*24*time.Hour).UTC().Format(time.RFC3339))
	if got := commands(lab); got[0] != "custodian sync" {
		t.Errorf("an old sync: got %q", got)
	}
	alter(`UPDATE candidate_group SET keeper = '' WHERE verdict = 'certain'`)
	if got := commands(lab); !slices.Contains(got, "custodian plan --verdict certain") || slices.Contains(got, "custodian apply") {
		t.Errorf("no keeper: got %q", got)
	}
	alter(`UPDATE run SET high_water = NULL`)
	if got := commands(lab); !slices.Equal(got, []string{"custodian sync"}) {
		t.Errorf("never synced: got %q", got)
	}

	// Every command it can name exists, with those flags.
	src, err := os.ReadFile("mcp_tools.go")
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range regexp.MustCompile(`"custodian ([a-z -]+?)(?: --verdict [a-z,]*)? ?"`).FindAllStringSubmatch(string(src), -1) {
		cmd, rest, err := NewRootCmd("", "", "").Find(strings.Fields(m[1]))
		if err != nil || len(rest) > 0 || cmd.Name() == "custodian" {
			t.Errorf("custodian %s is no command", m[1])
		}
		if strings.Contains(m[0], "--verdict") && cmd.Flags().Lookup("verdict") == nil {
			t.Errorf("custodian %s takes no --verdict", m[1])
		}
	}
}

func TestMCPWithoutALedger(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "sub", "none.sqlite")
	lab := newMCPLab(t, func(c *mcpConfig) { c.ledger = missing })
	for _, tool := range []string{toolStatus, toolGroups, toolEffects} {
		lab.wantCode(t, "no_ledger", tool, toolArgs{})
	}
	lab.wantCode(t, "no_ledger", toolExplain, toolArgs{"id": "x"})
	if s := callInto[mcpNext](t, lab, toolNext, toolArgs{}); len(s.Steps) != 1 || s.Steps[0].Command != "custodian sync" {
		t.Errorf("next %+v", s)
	}
	if s := callInto[mcpSetup](t, lab, toolSetup, toolArgs{}); s.OK || !strings.Contains(mustJSON(s), "custodian sync") {
		t.Errorf("setup %+v", s)
	}
	if _, err := os.Stat(filepath.Dir(missing)); !os.IsNotExist(err) {
		t.Errorf("a reader made %s", filepath.Dir(missing))
	}
}

func TestMCPLedgerOfAnotherServer(t *testing.T) {
	lab := newMCPLab(t, nil)
	l, err := ledger.Open(lab.cfg.ledger)
	if err != nil {
		t.Fatal(err)
	}
	if err := l.StampServer(context.Background(), "cove", "http://me:"+mcpPass+"@other.test"); err != nil {
		t.Fatal(err)
	}
	_ = l.Close()
	lab.wantCode(t, "failed", toolStatus, toolArgs{})
	if text, _ := lab.call(t, toolStatus, toolArgs{}); strings.Contains(text, mcpPass) || !strings.Contains(text, "other.test") {
		t.Error(text)
	}
}

func TestMCPBadArguments(t *testing.T) {
	lab := newMCPLab(t, nil)
	lab.wantCode(t, "invalid_args", toolGroups, toolArgs{"verdict": "certain' OR 1=1"})
	lab.wantCode(t, "invalid_args", toolGroups, toolArgs{"offset": -1})
	lab.wantCode(t, "invalid_args", toolGroups, toolArgs{"limit": -1})
	lab.wantCode(t, "invalid_args", toolExplain, toolArgs{"id": " "})
	for _, id := range []string{"nope", "%", strings.Repeat("x", 1<<20)} {
		text, isError := lab.call(t, toolExplain, toolArgs{"id": id})
		if !isError || !strings.Contains(text, "not_found") || len(text) > 1000 {
			t.Errorf("%.20q: %.300s", id, text)
		}
	}
	if out := callInto[mcpGroupsOut](t, lab, toolGroups, toolArgs{"limit": 1 << 30}); len(out.Groups) != 3 {
		t.Errorf("got %+v", out)
	}
}

func TestMCPNeverShowsSecrets(t *testing.T) {
	for _, hide := range []bool{false, true} {
		lab := newMCPLab(t, func(c *mcpConfig) { c.hideNames = hide })
		all := lab.callAll(t)
		// Now with a server that refuses, and one that is gone.
		t.Setenv("MCP_TEST_KEY", "wrong"+mcpKey)
		text, _ := lab.call(t, toolSetup, toolArgs{})
		all += text
		lab.cfg.cfg.Stash.URL = "http://user:" + mcpPass + "@127.0.0.1:1"
		gone := &mcpLab{session: connectMCP(t, lab.cfg)}
		text, _ = gone.call(t, toolSetup, toolArgs{})
		all += text
		if !strings.Contains(text, `\"ok\":false`) && !strings.Contains(text, `"ok":false`) {
			t.Errorf("a missing server passed: %s", text)
		}
		for _, secret := range []string{mcpKey, mcpPass} {
			if strings.Contains(all, secret) {
				t.Errorf("hide=%v: %s is in the answers", hide, secret)
			}
		}
	}
}

func TestMCPHideNames(t *testing.T) {
	lab := newMCPLab(t, func(c *mcpConfig) { c.hideNames = true })
	all := lab.callAll(t)
	text, _ := lab.call(t, toolExplain, toolArgs{"id": "aaaa1111+bbbb2222"})
	all += text
	if !strings.Contains(text, "not_found") {
		t.Errorf("a raw signature is accepted: %s", text)
	}
	low := strings.ToLower(all)
	for _, w := range []string{"marker", "catalogue", "aaaa1111", "bbbb2222", "/data", "box.test"} {
		if strings.Contains(low, w) {
			i := strings.Index(low, w)
			t.Errorf("%q leaked: …%s…", w, all[max(0, i-80):min(len(all), i+80)])
		}
	}

	// Errors name no path either.
	lab.cfg.ledger = filepath.Join(t.TempDir(), "marker.sqlite")
	if err := os.WriteFile(lab.cfg.ledger, []byte("this is not a database, and says marker"), 0o600); err != nil {
		t.Fatal(err)
	}
	broken := &mcpLab{session: connectMCP(t, lab.cfg)}
	for _, tool := range []string{toolStatus, toolNext, toolSetup} {
		if text, _ := broken.call(t, tool, toolArgs{}); strings.Contains(text, "marker") {
			t.Errorf("%s: %s", tool, text)
		}
	}
}

func TestMCPAnswersStayShort(t *testing.T) {
	lab := newMCPLab(t, nil)
	l, err := ledger.Open(lab.cfg.ledger)
	if err != nil {
		t.Fatal(err)
	}
	long := strings.Repeat("ü", 20_000)
	var ids, sig []string
	// One transaction for all rows; the ledger has one connection.
	if _, err := l.DB().Exec("BEGIN"); err != nil {
		t.Fatal(err)
	}
	for i := range 300 {
		id := fmt.Sprint(1000 + i)
		insertSceneFile(t, l, id, "/data/"+long, long, 1, 1, 1, 1, "h264")
		ids, sig = append(ids, id), append(sig, "h"+id)
	}
	if _, err := l.DB().Exec("COMMIT"); err != nil {
		t.Fatal(err)
	}
	var ev []ledger.Evidence
	for i := range 2000 {
		ev = append(ev, ledger.Evidence{Generator: "phash", Kind: fmt.Sprint(i), Detail: long})
	}
	if err := l.ReplaceGroups(context.Background(), 2, []ledger.Group{{
		Signature: strings.Join(sig, "+"), SceneIDs: ids, Verdict: ledger.VerdictConflicted, Reason: long, Evidence: ev,
	}}); err != nil {
		t.Fatal(err)
	}
	_ = l.Close()
	if text, isError := lab.call(t, toolGroups, toolArgs{}); isError || len(text) > 100_000 {
		t.Errorf("list: %v %d bytes", isError, len(text))
	}
	g := callInto[mcpGroupsOut](t, lab, toolGroups, toolArgs{"verdict": "conflicted"}).Groups[0]
	if len(g.ID) > mcpLongID || len(g.Files) != mcpScenes || g.MoreFiles != 300-mcpScenes {
		t.Errorf("listed: id of %d, %d files, %d more", len(g.ID), len(g.Files), g.MoreFiles)
	}
	seen := map[string]bool{}
	for from := 0; ; from += mcpFiles {
		e := callInto[mcpExplained](t, lab, toolExplain, toolArgs{"id": g.ID, "files_offset": from})
		for _, f := range e.Files {
			seen[f.Scene] = true
		}
		if e.MoreFiles == 0 {
			break
		}
	}
	if len(seen) != 300 {
		t.Errorf("paging shows %d of 300 files", len(seen))
	}
	text, isError := lab.call(t, toolExplain, toolArgs{"id": g.ID})
	// Twice what the answer holds: as text and as data.
	if isError || len(text) > 300_000 {
		t.Errorf("explain: %v %d bytes", isError, len(text))
	}
}

func TestMCPCancelAndTwoAtOnce(t *testing.T) {
	lab := newMCPLab(t, nil)
	lab.mu.Lock()
	lab.delay = time.Minute
	lab.mu.Unlock()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 2)
	for range 2 {
		go func() {
			_, err := lab.session.CallTool(ctx, &mcp.CallToolParams{Name: toolSetup, Arguments: toolArgs{}})
			done <- err
		}()
	}
	// The slow check does not hold up the other tools.
	start := time.Now()
	callInto[mcpStatus](t, lab, toolStatus, toolArgs{})
	if time.Since(start) > 10*time.Second {
		t.Error("status waited for the setup check")
	}
	cancel()
	for range 2 {
		select {
		case err := <-done:
			if err == nil {
				t.Error("a cancelled call answered")
			}
		case <-time.After(10 * time.Second):
			t.Fatal("a cancelled call hangs")
		}
	}
	lab.mu.Lock()
	lab.delay = 0
	lab.mu.Unlock()
	callInto[mcpSetup](t, lab, toolSetup, toolArgs{})
}

func TestMCPDisable(t *testing.T) {
	lab := newMCPLab(t, func(c *mcpConfig) { c.disable = []string{toolSetup} })
	all := newMCPLab(t, nil).tools(t)
	if got := lab.tools(t); len(got) != len(all)-1 || slices.Contains(got, toolSetup) {
		t.Errorf("%v", got)
	}
	if _, _, err := newMCPServer(mcpConfig{cfg: &config.Config{}, disable: []string{"nope"}}); err == nil {
		t.Error("an unknown tool in --disable must be refused")
	}
}

func TestMCPManualListsTheTools(t *testing.T) {
	doc, err := os.ReadFile(filepath.Join("..", "..", "MANUAL.md"))
	if err != nil {
		t.Fatal(err)
	}
	_, section, _ := strings.Cut(string(doc), "### `custodian mcp`")
	section, _, _ = strings.Cut(section, "\n### ")
	var got []string
	for _, m := range regexp.MustCompile("(?m)^\\| `([a-z_]+)` \\| (?:`([a-z]+)` )?\\|").FindAllStringSubmatch(section, -1) {
		got = append(got, m[1]+" "+m[2])
	}
	var want []string
	for _, r := range mcpToolRules {
		want = append(want, r.name+" "+r.group)
	}
	slices.Sort(got)
	slices.Sort(want)
	if !slices.Equal(got, want) {
		t.Errorf("MANUAL.md lists %v, the server has %v", got, want)
	}
}

func (l *mcpLab) ledger(t *testing.T, change func(*ledger.Ledger)) {
	t.Helper()
	x, err := ledger.Open(l.cfg.ledger)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = x.Close() }()
	change(x)
}

func (l *mcpLab) steps(t *testing.T) []string {
	t.Helper()
	var out []string
	for _, s := range callInto[mcpNext](t, l, toolNext, toolArgs{}).Steps {
		out = append(out, s.Command)
	}
	return out
}

// regroup replaces the groups, as a new scan would.
func (l *mcpLab) regroup(t *testing.T, groups ...ledger.Group) {
	t.Helper()
	l.ledger(t, func(x *ledger.Ledger) {
		ctx := context.Background()
		id, err := x.BeginRun(ctx, "scan", "")
		if err != nil {
			t.Fatal(err)
		}
		if err := x.ReplaceGroups(ctx, id, groups); err != nil {
			t.Fatal(err)
		}
		if err := x.FinishRun(ctx, id, ledger.RunSummary{}); err != nil {
			t.Fatal(err)
		}
	})
}

var sharedID = []ledger.Evidence{{Generator: "stash_id", Kind: "shared_stash_id", Detail: "x"}}

func TestMCPNextStepRuntimes(t *testing.T) {
	lab := newMCPLab(t, nil)
	lab.regroup(t, ledger.Group{Signature: "a+b", SceneIDs: []string{"3", "4"}, Verdict: ledger.VerdictConflicted, Evidence: sharedID})
	has := func(what string, want ...string) {
		t.Helper()
		got := lab.steps(t)
		for _, c := range []string{"custodian canon", "custodian rejudge"} {
			if slices.Contains(got, c) != slices.Contains(want, c) {
				t.Errorf("%s: want %q of canon and rejudge, got %q", what, want, got)
			}
		}
	}
	has("no runtime on file", "custodian canon", "custodian rejudge")
	lab.ledger(t, func(x *ledger.Ledger) {
		if _, err := x.DB().Exec(`UPDATE file SET duration = 600`); err != nil {
			t.Fatal(err)
		}
		putRuntime(t, x, "3", 600)
		putRuntime(t, x, "4", 600)
	})
	has("fetched, not judged", "custodian rejudge")
	lab.ledger(t, func(x *ledger.Ledger) {
		if _, err := evidence.Rejudge(context.Background(), x, evidence.DefaultTrimmed); err != nil {
			t.Fatal(err)
		}
	})
	has("judged")

	lab.regroup(t, ledger.Group{Signature: "c+d", SceneIDs: []string{"5", "6"}, Verdict: ledger.VerdictConflicted, Evidence: sharedID})
	lab.ledger(t, func(x *ledger.Ledger) {
		id, err := x.BeginRun(context.Background(), "canon", "")
		if err != nil {
			t.Fatal(err)
		}
		if err := x.FinishRun(context.Background(), id, ledger.RunSummary{}); err != nil {
			t.Fatal(err)
		}
	})
	has("asked, and nobody knew")

	lab.regroup(t, ledger.Group{Signature: "scene:5", SceneIDs: []string{"5"}, Verdict: ledger.VerdictConflicted,
		Evidence: []ledger.Evidence{{Generator: "multifile", Kind: "multifile_mismatch", Detail: "x"}}})
	has("different videos in one scene")
	if n := callInto[mcpNext](t, lab, toolNext, toolArgs{}); !strings.Contains(strings.Join(n.Notes, " "), "split them") {
		t.Errorf("notes %q", n.Notes)
	}
}

func TestMCPNextStepDoesNotRepeatPlan(t *testing.T) {
	lab := newMCPLab(t, nil)
	lab.regroup(t,
		ledger.Group{Signature: "a+b", SceneIDs: []string{"1", "2"}, Verdict: ledger.VerdictCertain},
		ledger.Group{Signature: "a+b+c", SceneIDs: []string{"1", "2", "3"}, Verdict: ledger.VerdictCertain})
	if got := lab.steps(t); !slices.Contains(got, "custodian plan --verdict certain") {
		t.Fatalf("before plan: %q", got)
	}
	lab.ledger(t, func(x *ledger.Ledger) {
		ctx := context.Background()
		groups, err := x.Groups(ctx, ledger.GroupFilter{Verdict: ledger.VerdictCertain})
		if err != nil {
			t.Fatal(err)
		}
		files, err := x.PrimaryFiles(ctx, allSceneIDs(groups))
		if err != nil {
			t.Fatal(err)
		}
		if _, _, err := choose(ctx, x, groups, files, lab.cfg.cfg); err != nil {
			t.Fatal(err)
		}
	})
	n := callInto[mcpNext](t, lab, toolNext, toolArgs{})
	if got := lab.steps(t); slices.Contains(got, "custodian plan --verdict certain") || !slices.Contains(got, "custodian apply") {
		t.Errorf("after plan: %q", got)
	}
	if !strings.Contains(strings.Join(n.Notes, " "), "no keeper in 1 group") {
		t.Errorf("notes %q", n.Notes)
	}
}

func TestMCPNextStepMistagAndPrune(t *testing.T) {
	lab := newMCPLab(t, nil)
	lab.regroup(t, ledger.Group{Signature: "a+b", SceneIDs: []string{"1", "2"}, Verdict: ledger.VerdictMistag})
	n := callInto[mcpNext](t, lab, toolNext, toolArgs{})
	if notes := strings.Join(n.Notes, " "); len(n.Steps) != 0 || !strings.Contains(notes, "wrongly identified") || strings.Contains(notes, "nothing to do") {
		t.Errorf("only mistag: %+v", n)
	}

	lab.regroup(t, ledger.Group{Signature: "a+b", SceneIDs: []string{"1", "2"}, Verdict: ledger.VerdictCertain})
	quarantine := func(ago time.Duration) {
		lab.ledger(t, func(x *ledger.Ledger) {
			ctx := context.Background()
			id, err := x.BeginRun(ctx, "apply", "")
			if err != nil {
				t.Fatal(err)
			}
			if _, err := x.DB().Exec(`UPDATE run SET started_at = ? WHERE id = ?`, time.Now().Add(-ago).UTC().Format(time.RFC3339), id); err != nil {
				t.Fatal(err)
			}
			if err := x.SetOutcome(ctx, "a+b", ledger.VerdictQuarantined, id); err != nil {
				t.Fatal(err)
			}
		})
	}
	quarantine(24 * time.Hour)
	if got := lab.steps(t); len(got) != 0 {
		t.Errorf("quarantined yesterday: %q", got)
	}
	quarantine(40 * 24 * time.Hour)
	if got := lab.steps(t); !slices.Equal(got, []string{"custodian prune"}) {
		t.Errorf("quarantined 40 days ago: %q", got)
	}
}

func TestMCPStatusCountsWhatThePlanFrees(t *testing.T) {
	lab := newMCPLab(t, nil)
	lab.regroup(t,
		ledger.Group{Signature: "a+b", SceneIDs: []string{"1", "2"}, Verdict: ledger.VerdictConflicted},
		ledger.Group{Signature: "c+d", SceneIDs: []string{"3", "4"}, Verdict: ledger.VerdictDismissed},
		ledger.Group{Signature: "e+f", SceneIDs: []string{"5", "6"}, Verdict: ledger.VerdictCertain})
	lab.ledger(t, func(x *ledger.Ledger) {
		if _, err := x.DB().Exec(`UPDATE candidate_group SET reclaimable = 7`); err != nil {
			t.Fatal(err)
		}
		if _, err := x.DB().Exec(`INSERT INTO file(id, scene_id, path, basename, size, is_primary, seen_run) VALUES('second', '1', '/data/s', 's', 1, 0, 1)`); err != nil {
			t.Fatal(err)
		}
	})
	if st := callInto[mcpStatus](t, lab, toolStatus, toolArgs{}); st.ReclaimableBytes != 0 || st.Multifile != 1 {
		t.Errorf("nothing is planned and one scene has two files: %+v", st)
	}
}

func TestMCPCommandsForAGroup(t *testing.T) {
	lab := newMCPLab(t, nil)
	lab.regroup(t,
		ledger.Group{Signature: "a+b", SceneIDs: []string{"1", "2"}, Verdict: ledger.VerdictConflicted},
		ledger.Group{Signature: "a+b+c", SceneIDs: []string{"1", "2", "3"}, Verdict: ledger.VerdictConflicted},
		ledger.Group{Signature: "d+e", SceneIDs: []string{"4", "5"}, Verdict: ledger.VerdictPartial},
		ledger.Group{Signature: "e+f", SceneIDs: []string{"5", "6"}, Verdict: ledger.VerdictMistag})
	want := func(id string, commands ...string) {
		t.Helper()
		if got := callInto[mcpExplained](t, lab, toolExplain, toolArgs{"id": id}).Commands; !slices.Equal(got, commands) {
			t.Errorf("%s: got %q, want %q", id, got, commands)
		}
	}
	want("a+b", "custodian groups confirm a+b", "custodian groups dismiss a+b")
	want("d+e", "custodian groups dismiss d+e")
	want("e+f", "custodian groups dismiss e+f")
	lab.ledger(t, func(x *ledger.Ledger) {
		if _, err := dismissGroup(context.Background(), x, mustGroup(t, x, "a+b"), "no"); err != nil {
			t.Fatal(err)
		}
	})
	want("a+b", "custodian groups restore a+b")
	want("a+b+c", "custodian groups restore a+b")

	lab.cfg.hideNames = true
	hidden := &mcpLab{session: connectMCP(t, lab.cfg)}
	for _, g := range callInto[mcpGroupsOut](t, hidden, toolGroups, toolArgs{"verdict": "partial"}).Groups {
		e := callInto[mcpExplained](t, hidden, toolExplain, toolArgs{"id": g.ID})
		if !slices.Equal(e.Commands, []string{"custodian groups review --verdict partial"}) {
			t.Errorf("hidden: %q", e.Commands)
		}
	}
}

func TestMCPClean(t *testing.T) {
	for raw, secrets := range map[string][]string{
		"http://host.test/graphql?apikey=QUERYKEY": {"QUERYKEY"},
		"http://user:PA/SS@host.test":              {"PA/SS", "SS@"},
		"http://user:pa ss@host.test":              {"pa ss", "ss@"},
		"http://user:p@ss@host.test":               {"p@ss", "ss@"},
		"http://user:p%40ss@host.test":             {"p%40ss", "p@ss"},
	} {
		m := &mcpServer{mcpConfig: mcpConfig{cfg: &config.Config{Stash: config.Stash{URL: raw}}}}
		got := m.clean("it mirrors " + raw + " and also " + raw + "/more, " + raw)
		for _, s := range secrets {
			if strings.Contains(got, s) {
				t.Errorf("%s: %q in %q", raw, s, got)
			}
		}
		if strings.Count(got, "host.test") != 3 {
			t.Errorf("%s: the host is gone from %q", raw, got)
		}
	}
}

func TestMCPLeavesAnOldLedgerAlone(t *testing.T) {
	lab := newMCPLab(t, nil)
	lab.ledger(t, func(x *ledger.Ledger) {
		for _, q := range []string{`DROP TABLE upgrade_todo`, `UPDATE schema_version SET version = 9`} {
			if _, err := x.DB().Exec(q); err != nil {
				t.Fatal(err)
			}
		}
	})
	empty := filepath.Join(t.TempDir(), "empty.sqlite")
	if err := os.WriteFile(empty, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{lab.cfg.ledger, empty} {
		cfg := lab.cfg
		cfg.ledger = path
		x := &mcpLab{session: connectMCP(t, cfg)}
		before := treeOf(t, filepath.Dir(path))
		for _, tool := range []string{toolStatus, toolGroups, toolEffects, toolNext} {
			x.wantCode(t, "ledger_outdated", tool, toolArgs{})
		}
		callInto[mcpSetup](t, x, toolSetup, toolArgs{})
		if after := treeOf(t, filepath.Dir(path)); after != before {
			t.Errorf("%s was changed", path)
		}
	}
}

func TestMCPLibraryThatNeverAnswers(t *testing.T) {
	stuck, entered := make(chan struct{}), make(chan struct{}, 9)
	lab := newMCPLab(t, func(c *mcpConfig) {
		c.sidecars = func(context.Context, *cobra.Command, *config.Config, *ledger.Ledger, server.Server) int {
			entered <- struct{}{}
			<-stuck
			return 0
		}
	})
	_, m, err := newMCPServer(lab.cfg)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		_, err := m.setup(ctx, mcpNoArgs{})
		done <- err
	}()
	<-entered
	cancel()
	select {
	case err := <-done:
		if err == nil {
			t.Error("a cancelled check answered")
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the call waits for a folder that never answers")
	}
	// The next one says so, and does not wait or pile up.
	out, err := m.setup(context.Background(), mcpNoArgs{})
	if err != nil || out.OK || !strings.Contains(mustJSON(out), "network folder") || out.Gaps == nil || len(entered) != 0 {
		t.Errorf("%v %+v", err, out)
	}
	close(stuck)
	for start := time.Now(); ; time.Sleep(10 * time.Millisecond) {
		if out, err = m.setup(context.Background(), mcpNoArgs{}); err == nil && out.OK {
			break
		}
		if time.Since(start) > 10*time.Second {
			t.Fatalf("still stuck: %v %+v", err, out)
		}
	}
}

func TestMCPSetupRunsOnceAtATimeAndSurvivesAPanic(t *testing.T) {
	var now, most atomic.Int32
	lab := newMCPLab(t, func(c *mcpConfig) {
		c.sidecars = func(context.Context, *cobra.Command, *config.Config, *ledger.Ledger, server.Server) int {
			most.Store(max(most.Load(), now.Add(1)))
			time.Sleep(50 * time.Millisecond)
			now.Add(-1)
			panic("marker")
		}
	})
	var wg sync.WaitGroup
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			res, err := lab.session.CallTool(context.Background(), &mcp.CallToolParams{Name: toolSetup, Arguments: toolArgs{}})
			if err != nil || res.IsError || !strings.Contains(mustJSON(res), "failed unexpectedly") {
				t.Errorf("%v %s", err, mustJSON(res))
			}
		}()
	}
	wg.Wait()
	if most.Load() != 1 {
		t.Errorf("%d checks at once", most.Load())
	}
}

func TestMCPPanicIsAnError(t *testing.T) {
	s := mcp.NewServer(&mcp.Implementation{Name: "x", Version: "0"}, nil)
	m := &mcpServer{mcpConfig: mcpConfig{cfg: &config.Config{}}, outs: map[string]reflect.Type{}}
	addMCPTool(s, m, mcpTool{name: toolStatus}, func(context.Context, mcpNoArgs) (mcpStatus, error) { panic("marker") })
	st, ct := mcp.NewInMemoryTransports()
	if _, err := s.Connect(context.Background(), st, nil); err != nil {
		t.Fatal(err)
	}
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "x", Version: "0"}, nil).Connect(context.Background(), ct, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = cs.Close() }()
	res, err := cs.CallTool(context.Background(), &mcp.CallToolParams{Name: toolStatus, Arguments: toolArgs{}})
	if err != nil || !res.IsError || !strings.Contains(mustJSON(res), "internal") || strings.Contains(mustJSON(res), "marker") {
		t.Errorf("%v %s", err, mustJSON(res))
	}
}

func TestMCPSetupWithTheServerDown(t *testing.T) {
	library := func(change func(*config.Config), hide bool) mcpCheck {
		lab := newMCPLab(t, func(c *mcpConfig) {
			c.cfg.Stash.URL, c.hideNames = "http://127.0.0.1:1", hide
			change(c.cfg)
		})
		out := callInto[mcpSetup](t, lab, toolSetup, toolArgs{})
		if out.OK || out.Gaps == nil {
			t.Errorf("setup %+v", out)
		}
		return out.Checks[2]
	}
	if c := library(func(c *config.Config) { c.Sidecars.Access = "auto" }, false); !c.OK || c.Skipped {
		t.Errorf("a local folder needs no server: %+v", c)
	}
	if c := library(func(c *config.Config) { c.Sidecars.Access, c.Sidecars.PathMap = "stash", nil }, true); c.OK || !c.Skipped {
		t.Errorf("the plugin needs the server: %+v", c)
	}
	if c := library(func(c *config.Config) { c.Sidecars.Enabled = false }, true); !c.Skipped || c.Detail == "" {
		t.Errorf("turned off: %+v", c)
	}
}

func TestMCPSaysWhatItDoesNotKnow(t *testing.T) {
	lab := newMCPLab(t, nil)
	if n := callInto[mcpNext](t, lab, toolNext, toolArgs{}); !strings.Contains(strings.Join(n.Notes, " "), "added since the last sync at 20") {
		t.Errorf("notes %q", n.Notes)
	}
}

func TestMCPPhashLimitIsNoMeasurement(t *testing.T) {
	for _, hide := range []bool{false, true} {
		lab := newMCPLab(t, func(c *mcpConfig) { c.hideNames = hide })
		lab.regroup(t, ledger.Group{Signature: "a+b", SceneIDs: []string{"3", "4"}, Verdict: ledger.VerdictCertain,
			Evidence: []ledger.Evidence{{Generator: "phash", Kind: "phash_group", Detail: "distance 4, duration_diff 1s"}}})
		id := callInto[mcpGroupsOut](t, lab, toolGroups, toolArgs{"verdict": "certain"}).Groups[0].ID
		out := callInto[mcpExplained](t, lab, toolExplain, toolArgs{"id": id})
		if strings.Contains(out.Evidence[0].Detail, "not what was measured") == hide {
			t.Errorf("hide %v: evidence %+v", hide, out.Evidence)
		}
	}
}

// With names hidden, what is wrong with the server is still said.
func TestMCPSetupHidingNames(t *testing.T) {
	lab := newMCPLab(t, func(c *mcpConfig) { c.cfg.Stash.URL, c.hideNames = "http://127.0.0.1:1", true })
	lab.ledger(t, func(l *ledger.Ledger) {
		if err := l.StampServer(context.Background(), "stash", "http://namemarker.test"); err != nil {
			t.Fatal(err)
		}
	})
	out := callInto[mcpSetup](t, lab, toolSetup, toolArgs{})
	if len(out.Checks) != 2 || !strings.Contains(out.Checks[0].Detail, "does not answer") || !strings.Contains(out.Checks[1].Detail, "another server") ||
		strings.Contains(mustJSON(out), "namemarker") {
		t.Errorf("got %+v", out.Checks)
	}
}

func TestMCPNeverTrustsANewHost(t *testing.T) {
	var got *config.Config
	lab := newMCPLab(t, func(c *mcpConfig) {
		c.cfg.Sidecars.SSH.AcceptNewHostKey = true
		c.sidecars = func(_ context.Context, _ *cobra.Command, cfg *config.Config, _ *ledger.Ledger, _ server.Server) int {
			got = cfg
			return 0
		}
	})
	callInto[mcpSetup](t, lab, toolSetup, toolArgs{})
	if got == nil || got.Sidecars.SSH.AcceptNewHostKey || !lab.cfg.cfg.Sidecars.SSH.AcceptNewHostKey {
		t.Error("an unknown host would be trusted, or the caller's config was changed")
	}
}

// The command itself, over real pipes: nothing but protocol on stdout, and it
// ends with its input although a call is waiting for the server.
func TestMCPOverStdio(t *testing.T) {
	if os.Getenv("MCP_TEST_CHILD") != "" {
		root := NewRootCmd("test", "", "")
		root.SetArgs([]string{"mcp", "-vv", "--config", os.Getenv("MCP_TEST_CONFIG"), "--ledger", os.Getenv("MCP_TEST_LEDGER")})
		if err := root.Execute(); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		os.Exit(0)
	}
	lab := newMCPLab(t, nil)
	silent, err := net.Listen("tcp", "127.0.0.1:0") // accepts, never answers
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = silent.Close() }()
	cfg := filepath.Join(t.TempDir(), "c.yaml")
	if err := os.WriteFile(cfg, []byte("stash:\n  url: http://"+silent.Addr().String()+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(os.Args[0], "-test.run=^TestMCPOverStdio$")
	cmd.Env = append(os.Environ(), "MCP_TEST_CHILD=1", "MCP_TEST_CONFIG="+cfg, "MCP_TEST_LEDGER="+lab.cfg.ledger)
	in, _ := cmd.StdinPipe()
	out, _ := cmd.StdoutPipe()
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = cmd.Process.Kill() }()
	for _, line := range []string{
		`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"t","version":"0"}}}`,
		`{"jsonrpc":"2.0","method":"notifications/initialized"}`,
		`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"library_status","arguments":{}}}`,
		`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"check_setup","arguments":{}}}`,
	} {
		if _, err := io.WriteString(in, line+"\n"); err != nil {
			t.Fatal(err)
		}
	}
	answers := 0
	lines := bufio.NewScanner(out)
	lines.Buffer(nil, 1<<20)
	for lines.Scan() {
		var m struct {
			JSONRPC string `json:"jsonrpc"`
			ID      int    `json:"id"`
		}
		if json.Unmarshal(lines.Bytes(), &m) != nil || m.JSONRPC != "2.0" {
			t.Fatalf("not protocol: %q", lines.Text())
		}
		if answers++; answers == 2 {
			_ = in.Close()
		}
	}
	ended := make(chan error, 1)
	start := time.Now()
	go func() { ended <- cmd.Wait() }()
	select {
	case err := <-ended:
		if err != nil || answers < 2 {
			t.Errorf("%d answers, exit %v", answers, err)
		}
	case <-time.After(20 * time.Second):
		t.Error("still running long after its input ended")
	}
	t.Logf("ended after %s", time.Since(start))
}
