package cli

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Anastylosis/Custodian/internal/ledger"
	cove "github.com/Anastylosis/cove-go"
)

// Write-side integration test against a real, throwaway Cove: apply, prune
// and undo move and delete its files. It runs only when
// CUSTODIAN_INT_COVE_RW_URL is set, with CUSTODIAN_INT_COVE_RW_USER and
// CUSTODIAN_INT_COVE_RW_PASSWORD, on this library (one library folder,
// /media, writable):
//
//   - a/alpha.mp4 and b/alpha-low.mp4 (a smaller encode), sharing a remote
//     id, with b/alpha-low.en.srt scanned as a text: applied, then pruned
//   - a/charlie.mp4 and b/charlie-low.mp4 the same, with
//     b/charlie-low.en.srt: applied, undone, applied again, pruned
//   - a/bravo.mp4 with m/bravo.mp4, the same bytes scanned later, as one
//     video with two files: applied, undone, applied again, pruned
//   - q/, the quarantine folder, holding no media
func TestIntegrationCoveApplyPruneUndo(t *testing.T) {
	url := os.Getenv("CUSTODIAN_INT_COVE_RW_URL")
	if url == "" {
		t.Skip("CUSTODIAN_INT_COVE_RW_URL not set; skipping the Cove write integration test")
	}
	user, pw := os.Getenv("CUSTODIAN_INT_COVE_RW_USER"), os.Getenv("CUSTODIAN_INT_COVE_RW_PASSWORD")
	t.Setenv("CUSTODIAN_INT_COVE_RW_PW_VALUE", pw)
	ctx := context.Background()
	c := cove.NewClient(url, cove.WithLogin(user, pw))

	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.yaml")
	ledgerPath := filepath.Join(dir, "ledger.sqlite")
	backups := filepath.Join(dir, "backups")
	cfg := "cove:\n  url: " + url + "\n  username: " + user + "\n  password_env: CUSTODIAN_INT_COVE_RW_PW_VALUE\n" +
		"quarantine:\n  dir: /media/q\n  backup_dir: " + backups + "\nsidecars:\n  enabled: true\n"
	if err := os.WriteFile(cfgPath, []byte(cfg), 0o600); err != nil {
		t.Fatal(err)
	}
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
	refresh := func() {
		run("sync")
		run("scan", "--generators", "stash_id,multifile")
		run("plan")
	}

	ids := videoIDs(t, c)
	alpha, alphaLow, charlie, charlieLow, bravo := ids["alpha.mp4"], ids["alpha-low.mp4"], ids["charlie.mp4"], ids["charlie-low.mp4"], ids["bravo.mp4"]

	out := run("doctor")
	if !strings.Contains(out, "quarantine: /media/q exists inside the library") || !strings.Contains(out, "library:   Cove at ") {
		t.Errorf("doctor on Cove:\n%s", out)
	}

	refresh()
	out = run("apply", "--commit", "--yes")
	if !strings.Contains(out, "on the server") || !strings.Contains(out, "/backups/") {
		t.Errorf("apply does not say where Cove's backup is:\n%s", out)
	}
	if changes, _ := filepath.Glob(filepath.Join(backups, "*.changes.json")); len(changes) != 1 {
		t.Errorf("changes files in %s: %v", backups, changes)
	}
	for _, v := range []int{alphaLow, charlieLow} {
		if p := filePaths(t, c, v); !slices.Equal(p, []string{"/media/q/" + baseOf(t, c, v)}) {
			t.Errorf("loser %d after apply: %v", v, p)
		}
	}
	for _, s := range []string{"alpha-low.en.srt", "charlie-low.en.srt"} {
		waitText(t, c, "/media/q/"+s)
	}
	bravoFiles := filePaths(t, c, bravo)
	if !slices.Contains(bravoFiles, "/media/q/bravo.mp4") || len(bravoFiles) != 2 {
		t.Errorf("bravo after apply: %v", bravoFiles)
	}

	// Undo charlie's group and the multifile group.
	for _, v := range []int{charlieLow, bravo} {
		run("undo", groupOf(t, ledgerPath, v), "--commit", "--yes")
	}
	if p := filePaths(t, c, charlieLow); !slices.Equal(p, []string{"/media/b/charlie-low.mp4"}) {
		t.Errorf("charlie-low after undo: %v", p)
	}
	waitText(t, c, "/media/b/charlie-low.en.srt")
	if p := filePaths(t, c, bravo); slices.ContainsFunc(p, func(s string) bool { return strings.HasPrefix(s, "/media/q/") }) {
		t.Errorf("bravo after undo: %v", p)
	}
	if v, err := c.GetVideo(ctx, charlieLow); err != nil || len(v.Tags) != 0 {
		t.Errorf("charlie-low after undo still tagged: %+v %v", v, err)
	}

	// Prune alpha's group: the loser is merged into the keeper and deleted;
	// its subtitle would have to be renamed to follow the keeper, so it stays.
	out = run("prune", "--age", "0s", "--commit", "--yes")
	if _, err := c.GetVideo(ctx, alphaLow); !errors.Is(err, cove.ErrNotFound) {
		t.Errorf("alpha-low after prune: %v", err)
	}
	k, err := c.GetVideo(ctx, alpha)
	if err != nil {
		t.Fatal(err)
	}
	if len(k.Files) != 1 || k.Files[0].Path != "/media/a/alpha.mp4" || len(k.RemoteIDs) != 1 || slices.ContainsFunc(k.Tags, func(t cove.TagRef) bool { return t.Name == "_custodian_quarantine" }) {
		t.Errorf("keeper after prune: files %+v remote ids %v tags %+v", k.Files, k.RemoteIDs, k.Tags)
	}
	if !strings.Contains(out, "/media/q/alpha-low.en.srt stays — following the keeper would rename it alpha.en.srt") || !strings.Contains(out, "reclaimed: 1 groups") {
		t.Errorf("prune does not say why the subtitle stayed, or counts the group as failed:\n%s", out)
	}
	waitText(t, c, "/media/q/alpha-low.en.srt")

	// Again for charlie and bravo, then prune them too.
	refresh()
	run("apply", "--commit", "--yes")
	if p := filePaths(t, c, charlieLow); !slices.Equal(p, []string{"/media/q/charlie-low.mp4"}) {
		t.Errorf("charlie-low after the second apply: %v", p)
	}
	out = run("prune", "--age", "0s", "--commit", "--yes")
	if !strings.Contains(out, "reclaimed: 2 groups") {
		t.Errorf("second prune:\n%s", out)
	}
	if _, err := c.GetVideo(ctx, charlieLow); !errors.Is(err, cove.ErrNotFound) {
		t.Errorf("charlie-low after prune: %v", err)
	}
	if p := filePaths(t, c, charlie); len(p) != 1 {
		t.Errorf("charlie after prune: %v", p)
	}
	if p := filePaths(t, c, bravo); len(p) != 1 || strings.HasPrefix(p[0], "/media/q/") {
		t.Errorf("bravo after prune: %v", p)
	}
	l, err := ledger.OpenForReading(ledgerPath)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = l.Close() }()
	gs, err := l.Groups(ctx, ledger.GroupFilter{Verdict: ledger.VerdictReclaimed})
	if err != nil || len(gs) != 3 {
		t.Errorf("reclaimed groups: %d %v", len(gs), err)
	}
}

func videoIDs(t *testing.T, c *cove.Client) map[string]int {
	t.Helper()
	vs, err := c.FindAllVideos(context.Background(), cove.VideoFilter{PathIncludes: "/media/"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]int{}
	for _, v := range vs {
		for _, f := range v.Files {
			if _, ok := out[f.Basename]; !ok {
				out[f.Basename] = v.ID
			}
		}
	}
	for _, want := range []string{"alpha.mp4", "alpha-low.mp4", "charlie.mp4", "charlie-low.mp4", "bravo.mp4"} {
		if out[want] == 0 {
			t.Fatalf("no video for %s in %v", want, out)
		}
	}
	return out
}

func filePaths(t *testing.T, c *cove.Client, id int) []string {
	t.Helper()
	time.Sleep(1100 * time.Millisecond) // Cove's read cache
	v, err := c.GetVideo(context.Background(), id)
	if err != nil {
		t.Fatalf("video %d: %v", id, err)
	}
	var out []string
	for _, f := range v.Files {
		out = append(out, f.Path)
	}
	slices.Sort(out)
	return out
}

func baseOf(t *testing.T, c *cove.Client, id int) string {
	t.Helper()
	v, err := c.GetVideo(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	return path.Base(v.Files[0].Path)
}

// waitText waits, bounded, for Cove to hold a text at p.
func waitText(t *testing.T, c *cove.Client, p string) {
	t.Helper()
	for range 10 {
		if _, err := c.FindTextByPath(context.Background(), p); err == nil {
			return
		}
		time.Sleep(time.Second)
	}
	t.Errorf("no text at %s", p)
}

// groupOf is the signature of the quarantined group holding video id.
func groupOf(t *testing.T, ledgerPath string, id int) string {
	t.Helper()
	l, err := ledger.OpenForReading(ledgerPath)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = l.Close() }()
	gs, err := l.Groups(context.Background(), ledger.GroupFilter{Verdict: ledger.VerdictQuarantined})
	if err != nil {
		t.Fatal(err)
	}
	for _, g := range gs {
		if slices.Contains(g.SceneIDs, strconv.Itoa(id)) {
			return g.Signature
		}
	}
	t.Fatalf("no quarantined group holds video %d", id)
	return ""
}
