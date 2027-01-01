package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Anastylosis/Custodian/internal/ledger"
	cove "github.com/Anastylosis/cove-go"
)

// Integration test of canon, identify, file, captions and
// doctor --generate-phashes against a real, throwaway Cove, on the library
// TestIntegrationCoveApplyPruneUndo describes, freshly set up. It runs only
// when CUSTODIAN_INT_COVE_CMD_URL is set, with CUSTODIAN_INT_COVE_CMD_USER,
// CUSTODIAN_INT_COVE_CMD_PASSWORD, and:
//
//   - CUSTODIAN_INT_COVE_CMD_MEDIA: the library's /media on this machine,
//     writable
//   - CUSTODIAN_INT_COVE_CMD_BOX: a metadata server Cove is configured with,
//     a fake stash-box answering from the JSON list of entries in
//     CUSTODIAN_INT_COVE_CMD_BOXDB, re-read on every request; Cove's
//     identify applies a single fingerprint match
//   - CUSTODIAN_INT_COVE_CMD_SITE: a page one of Cove's video scrapers reads
//     as "Scraped Title One", dated 2021-03-04
//
//nolint:gocyclo // one scenario, step by step
func TestIntegrationCoveCommands(t *testing.T) {
	url := os.Getenv("CUSTODIAN_INT_COVE_CMD_URL")
	if url == "" {
		t.Skip("CUSTODIAN_INT_COVE_CMD_URL not set; skipping the Cove command integration test")
	}
	user, pw := os.Getenv("CUSTODIAN_INT_COVE_CMD_USER"), os.Getenv("CUSTODIAN_INT_COVE_CMD_PASSWORD")
	media, box, boxDB, site := os.Getenv("CUSTODIAN_INT_COVE_CMD_MEDIA"), os.Getenv("CUSTODIAN_INT_COVE_CMD_BOX"),
		os.Getenv("CUSTODIAN_INT_COVE_CMD_BOXDB"), os.Getenv("CUSTODIAN_INT_COVE_CMD_SITE")
	t.Setenv("CUSTODIAN_INT_COVE_CMD_PW_VALUE", pw)
	ctx := context.Background()
	c := cove.NewClient(url, cove.WithLogin(user, pw))

	dir := t.TempDir()
	ledgerPath := filepath.Join(dir, "ledger.sqlite")
	writeCfg := func(organize string) string {
		p := filepath.Join(dir, "config.yaml")
		cfg := "cove:\n  url: " + url + "\n  username: " + user + "\n  password_env: CUSTODIAN_INT_COVE_CMD_PW_VALUE\n" +
			"quarantine:\n  dir: /media/q\n  backup_dir: " + filepath.Join(dir, "backups") + "\nsidecars:\n  enabled: true\n" + organize
		if err := os.WriteFile(p, []byte(cfg), 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	cfgPath := writeCfg("")
	exec := func(args ...string) (string, error) {
		t.Helper()
		root := NewRootCmd("test", "", "")
		var out bytes.Buffer
		root.SetOut(&out)
		root.SetErr(&out)
		root.SetIn(strings.NewReader(""))
		root.SetArgs(append([]string{"--config", cfgPath}, append(args, "--ledger", ledgerPath)...))
		err := root.Execute()
		flagConfigPath = ""
		t.Logf("custodian %s (err %v):\n%s", strings.Join(args, " "), err, out.String())
		return out.String(), err
	}
	run := func(args ...string) string {
		t.Helper()
		out, err := exec(args...)
		if err != nil {
			t.Fatalf("custodian %s: %v", strings.Join(args, " "), err)
		}
		return out
	}
	setBox := func(entries []map[string]any) {
		b, _ := json.Marshal(entries)
		if err := os.WriteFile(boxDB, b, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	// writeMedia drops a file into the library, dated back so Cove's scan does
	// not defer it.
	writeMedia := func(rel string, b []byte) {
		p := filepath.Join(media, rel)
		if err := os.WriteFile(p, b, 0o666); err != nil {
			t.Fatal(err)
		}
		_ = os.Chmod(p, 0o666)
		old := time.Now().Add(-2 * time.Minute)
		_ = os.Chtimes(p, old, old)
	}
	scanCove := func(phashes bool, paths ...string) {
		job, err := c.StartScan(ctx, cove.ScanOptions{Paths: paths, GeneratePhashes: phashes, GenerateMD5: true})
		if err != nil {
			t.Fatal(err)
		}
		wctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
		defer cancel()
		if _, err := c.WaitJob(wctx, job, 500*time.Millisecond); err != nil {
			t.Fatal(err)
		}
	}

	ids := videoIDs(t, c)
	alpha, charlie, bravo := ids["alpha.mp4"], ids["charlie.mp4"], ids["bravo.mp4"]
	bv, err := c.GetVideo(ctx, bravo)
	if err != nil {
		t.Fatal(err)
	}
	bravoPhash := bv.PrimaryFile().Fingerprint("phash")

	// canon: the linked entries' runtimes, read through Cove.
	setBox([]map[string]any{
		{"id": "aaaaaaaa-0000-0000-0000-000000000001", "title": "Alpha", "duration": 20},
		{"id": "cccccccc-0000-0000-0000-000000000003", "title": "Charlie", "duration": 11},
	})
	for _, v := range []int{alpha, ids["alpha-low.mp4"], charlie, ids["charlie-low.mp4"]} {
		vid, err := c.GetVideo(ctx, v)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := c.UpdateVideo(ctx, v, cove.VideoUpdate{RemoteIDs: append(vid.RemoteIDs, cove.RemoteID{Endpoint: box, RemoteID: vid.RemoteIDs[0].RemoteID})}); err != nil {
			t.Fatal(err)
		}
	}
	time.Sleep(1200 * time.Millisecond)
	run("sync")
	run("scan", "--generators", "stash_id")
	out := run("canon", "--source", "stash-box", "--endpoint", box, "--verdict", "certain,conflicted,partial")
	if !strings.Contains(out, "matched 4") || !strings.Contains(out, "removed 0") {
		t.Errorf("canon through Cove:\n%s", out)
	}
	canonCount := func() int {
		l, err := ledger.OpenForReading(ledgerPath)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = l.Close() }()
		cs, err := l.Canonicals(ctx, []string{strconv.Itoa(alpha), strconv.Itoa(charlie)})
		if err != nil {
			t.Fatal(err)
		}
		return len(cs)
	}
	refresh := []string{"canon", "--source", "stash-box", "--endpoint", box, "--verdict", "certain,conflicted,partial", "--refresh"}
	// A box that answers with an error: canon fails and every runtime stays.
	if err := os.WriteFile(boxDB, []byte("null"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := exec(refresh...); err == nil || canonCount() != 2 {
		t.Errorf("canon with the box failing: err %v, %d scenes keep a runtime", err, canonCount())
	}
	if _, err := exec("canon", "--source", "stash-box", "--endpoint", "http://127.0.0.1:1/graphql", "--verdict", "certain", "--refresh"); err == nil || canonCount() != 2 {
		t.Errorf("canon against a server Cove is not configured with: err %v, %d scenes keep a runtime", err, canonCount())
	}
	// Entries the box no longer has are an answer: their runtimes go.
	setBox([]map[string]any{})
	out = run(refresh...)
	if !strings.Contains(out, "removed 4") || canonCount() != 0 {
		t.Errorf("canon with the entries gone:\n%s", out)
	}

	// identify --via url: Cove's scraper fills bravo's empty fields.
	if err := c.AddVideoURLs(ctx, bravo, site); err != nil {
		t.Fatal(err)
	}
	time.Sleep(1200 * time.Millisecond)
	run("sync")
	out = run("identify", "--via", "url")
	if !strings.Contains(out, `scraped: title="Scraped Title One"`) || !strings.Contains(out, "fills empty: title, code, date, details") {
		t.Errorf("identify --via url dry run:\n%s", out)
	}
	run("identify", "--via", "url", "--commit", "--yes")
	time.Sleep(1200 * time.Millisecond)
	if v, err := c.GetVideo(ctx, bravo); err != nil || v.Title == nil || *v.Title != "Scraped Title One" || v.Date == nil || *v.Date != "2021-03-04" {
		t.Errorf("bravo after identify --via url: %+v %v", v, err)
	}

	// identify --via stash-box: one fingerprint candidate, within the
	// duration tolerance, handed to Cove's identify job.
	setBox([]map[string]any{{"id": "bbbbbbbb-0000-0000-0000-000000000002", "title": "Bravo", "duration": 12,
		"fingerprints": []map[string]any{{"algorithm": "PHASH", "hash": bravoPhash, "duration": 12}}}})
	out = run("identify", "--via", "stash-box", "--endpoint", box)
	if !strings.Contains(out, "selected: Bravo (12s)") {
		t.Errorf("identify --via stash-box dry run:\n%s", out)
	}
	out = run("identify", "--via", "stash-box", "--endpoint", box, "--commit", "--yes")
	if !strings.Contains(out, "Researched 1 video: 1 applied") || !strings.Contains(out, "1 scene(s) gained a stash_id") {
		t.Errorf("identify --via stash-box:\n%s", out)
	}

	// file: name-keeping moves into a folder that exists go through Cove,
	// subtitle with them; a rename or a missing folder is not possible.
	cfgPath = writeCfg("organize:\n  base_dir: /media\n  path_template: \"m/{title}.{ext}\"\n  required_fields: []\n")
	out = run("file")
	if !strings.Contains(out, "it would have to be renamed") || strings.Contains(out, "to move:       1") {
		t.Errorf("file with a renaming template:\n%s", out)
	}
	cfgPath = writeCfg("organize:\n  base_dir: /media\n  path_template: \"nowhere/{stem}.{ext}\"\n  required_fields: []\n")
	out = run("file")
	if !strings.Contains(out, "/media/nowhere does not exist on the Cove server") {
		t.Errorf("file into a missing folder:\n%s", out)
	}
	cfgPath = writeCfg("organize:\n  base_dir: /media\n  path_template: \"m/{stem}.{ext}\"\n  required_fields: []\n")
	out = run("file", "--commit", "--yes")
	if !strings.Contains(out, "moved:    4") || !strings.Contains(out, "Cove library") {
		t.Errorf("file --commit:\n%s", out)
	}
	if p := filePaths(t, c, ids["alpha-low.mp4"]); !slices.Equal(p, []string{"/media/m/alpha-low.mp4"}) {
		t.Errorf("alpha-low after file: %v", p)
	}
	waitText(t, c, "/media/m/alpha-low.en.srt")

	// captions: subtitles read through Cove; a placement that renames is
	// not possible.
	var sub strings.Builder
	for i := 1; i <= 40; i++ {
		fmt.Fprintf(&sub, "%d\n00:00:%02d,000 --> 00:00:%02d,500\nThe weather was good and we walked along the river talking about the day.\n\n", i, i, i)
	}
	writeMedia("q/Scraped Title One.srt", []byte(sub.String()))
	scanCove(true, "/media/q")
	out = run("captions", "scan", "--dir", "/media/q")
	if !strings.Contains(out, "Scraped Title One.srt") {
		t.Errorf("captions scan through Cove:\n%s", out)
	}
	out = run("captions", "apply", "--dir", "/media/q", "--include-likely")
	if strings.Contains(out, "to place:         1") || !strings.Contains(out, "left alone:") {
		t.Errorf("captions apply on Cove:\n%s", out)
	}

	// doctor --generate-phashes: a video scanned without a phash gets one
	// from Cove's generate job.
	src, err := os.ReadFile(filepath.Join(media, "m", "charlie.mp4"))
	if err != nil {
		t.Fatal(err)
	}
	writeMedia("q/nophash.mp4", append(src, 0, 0, 0, 16, 'f', 'r', 'e', 'e', 1, 2, 3, 4, 5, 6, 7, 8))
	scanCove(false, "/media/q")
	run("sync")
	out = run("doctor", "--generate-phashes")
	if !strings.Contains(out, "1 file(s) with none") || !strings.Contains(out, "/media/q/nophash.mp4") {
		t.Errorf("doctor --generate-phashes dry run:\n%s", out)
	}
	out = run("doctor", "--generate-phashes", "--commit", "--yes")
	if !strings.Contains(out, "(FINISHED)") || !strings.Contains(out, "resynced: 1 scene(s)") {
		t.Errorf("doctor --generate-phashes:\n%s", out)
	}
	out = run("doctor", "--generate-phashes")
	if !strings.Contains(out, "0 file(s) with none") {
		t.Errorf("phash gap after generating:\n%s", out)
	}

	// audit: alpha against its entry, and a file cut off on disk. Nothing is
	// said about what agrees.
	setBox([]map[string]any{
		{"id": "aaaaaaaa-0000-0000-0000-000000000001", "title": "Alpha", "duration": 20, "performers": []string{"Ada Example"}},
		{"id": "cccccccc-0000-0000-0000-000000000003", "title": "Charlie", "duration": 1100},
	})
	charlieFile := filepath.Join(media, "m", "charlie.mp4")
	whole, err := os.ReadFile(charlieFile)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(charlieFile, whole[:len(whole)-len(whole)/4], 0o666); err != nil {
		t.Fatal(err)
	}
	cfgPath = writeCfg("  access: local\n  path_map:\n    - stash: /media\n      local: " + media + "\n")
	run("sync")
	audited := func(args ...string) map[string]string {
		t.Helper()
		var rep struct {
			Findings []struct{ Check, ID, Here, There string }
		}
		out := run(append([]string{"audit", "--json"}, args...)...)
		if err := json.NewDecoder(strings.NewReader(out[strings.Index(out, "{"):])).Decode(&rep); err != nil {
			t.Fatalf("audit --json: %v\n%s", err, out)
		}
		got := map[string]string{}
		for _, f := range rep.Findings {
			got[f.Check+" "+f.ID] = f.Here + " | " + f.There
		}
		return got
	}
	got := audited("--lookup", "--endpoint", box, "--files")
	for check, want := range map[string]string{
		fmt.Sprintf("performer-missing %d", alpha): "nobody | Ada Example", fmt.Sprintf("length %d", charlie): "0:10 | 18:20",
	} {
		if got[check] != want {
			t.Errorf("audit: %s is %q, want %q, in %v", check, got[check], want, got)
		}
	}
	if got[fmt.Sprintf("damaged %d", charlie)] == "" || got[fmt.Sprintf("damaged %d", alpha)] != "" || got[fmt.Sprintf("length %d", alpha)] != "" {
		t.Errorf("audit: %v", got)
	}
	run("audit", "ok", strconv.Itoa(charlie), "length")
	if got := audited(); got[fmt.Sprintf("length %d", charlie)] != "" || got[fmt.Sprintf("damaged %d", charlie)] == "" {
		t.Errorf("audit after ok: %v", got)
	}

	// audit fix, and back: a performer on a video that has none, and the only
	// link of another.
	if _, err := c.CreatePerformer(ctx, cove.PerformerCreate{Name: "Ada Example"}); err != nil {
		t.Fatal(err)
	}
	low := ids["charlie-low.mp4"]
	state := func(id int) (people []string, links int) {
		t.Helper()
		v, err := c.GetVideo(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		for _, p := range v.Performers {
			people = append(people, p.Name)
		}
		return people, len(v.RemoteIDs)
	}
	_, had := state(low)
	out = run("audit", "fix", "--check", "performer-missing,length")
	if people, _ := state(alpha); len(people) != 0 || !strings.Contains(out, "performers: + Ada Example") || !strings.Contains(out, fmt.Sprintf("name the id %d to do it", low)) {
		t.Errorf("audit fix, dry (%v):\n%s", people, out)
	}
	takenBack := regexp.MustCompile(`custodian undo --run (\d+)`)
	var fixes []string
	for _, args := range [][]string{{"--check", "performer-missing"}, {strconv.Itoa(low), "--check", "length"}} {
		m := takenBack.FindStringSubmatch(run(append([]string{"audit", "fix", "--commit", "--yes"}, args...)...))
		if m == nil {
			t.Fatalf("audit fix %v made no run", args)
		}
		fixes = append(fixes, m[1])
	}
	if people, _ := state(alpha); !slices.Equal(people, []string{"Ada Example"}) {
		t.Errorf("audit fix: performers of alpha: %v", people)
	}
	if _, links := state(low); links != had-1 {
		t.Errorf("audit fix: charlie-low has %d links, had %d", links, had)
	}
	if got := audited(); got[fmt.Sprintf("performer-missing %d", alpha)] != "" || got[fmt.Sprintf("length %d", low)] != "" {
		t.Errorf("audit after the fix: %v", got)
	}
	for _, n := range fixes {
		run("undo", "--run", n, "--commit", "--yes")
	}
	people, _ := state(alpha)
	if _, links := state(low); len(people) != 0 || links != had {
		t.Errorf("after undo: performers of alpha %v, links of charlie-low %d, had %d", people, links, had)
	}
	if err := os.WriteFile(charlieFile, whole, 0o666); err != nil {
		t.Fatal(err)
	}

	// prune --submit-fingerprints: the stash-box hears of the copy of alpha
	// before it is deleted.
	run("scan", "--generators", "stash_id")
	run("plan")
	run("apply", "--commit", "--yes", "--no-mistag")
	out = run("prune", "--age", "0", "--submit-fingerprints")
	if !strings.Contains(out, "would submit to "+box) {
		t.Errorf("prune dry run does not say what it submits:\n%s", out)
	}
	if _, err := os.Stat(boxDB + ".submitted"); err == nil {
		t.Error("a dry run submitted fingerprints")
	}
	files := map[string][]string{}
	for _, id := range []int{alpha, ids["alpha-low.mp4"]} {
		v, err := c.GetVideo(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		for _, kind := range []string{"oshash", "md5", "phash"} {
			if fp := v.PrimaryFile().Fingerprint(kind); fp != "" {
				files[v.PrimaryFile().Path] = append(files[v.PrimaryFile().Path], strings.ToLower(fp))
			}
		}
	}
	out = run("prune", "--age", "0", "--submit-fingerprints", "--commit", "--yes")
	sent, err := os.ReadFile(boxDB + ".submitted")
	if err != nil {
		t.Fatalf("nothing was submitted: %v\n%s", err, out)
	}
	if len(files) != 2 {
		t.Errorf("fingerprints before the prune: %v", files)
	}
	for p, fps := range files {
		for _, fp := range fps {
			if !strings.Contains(strings.ToLower(string(sent)), fp) {
				t.Errorf("%s: %s was not submitted:\n%s", p, fp, sent)
			}
		}
	}
	if strings.Contains(string(sent), "cccccccc") || !strings.Contains(out, "fingerprints: submitted to "+box) {
		t.Errorf("submitted:\n%s\n%s", sent, out)
	}
}
