package cli

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	cove "github.com/Anastylosis/cove-go"
)

// TestIntegrationCoveFileOnDisk files a Cove library whose disk custodian
// reaches: files are renamed there and Cove keeps their videos. It wants an
// empty library (dev/cove/run-tests.sh disk) and the folder behind /media.
func TestIntegrationCoveFileOnDisk(t *testing.T) {
	url := os.Getenv("CUSTODIAN_INT_COVE_DISK_URL")
	if url == "" {
		t.Skip("CUSTODIAN_INT_COVE_DISK_URL not set; skipping the test of filing on Cove's disk")
	}
	user, pw := os.Getenv("CUSTODIAN_INT_COVE_DISK_USER"), os.Getenv("CUSTODIAN_INT_COVE_DISK_PASSWORD")
	media, clips := os.Getenv("CUSTODIAN_INT_COVE_DISK_MEDIA"), os.Getenv("CUSTODIAN_INT_COVE_DISK_CLIPS")
	t.Setenv("CUSTODIAN_INT_COVE_DISK_PW_VALUE", pw)
	ctx := context.Background()
	c := cove.NewClient(url, cove.WithLogin(user, pw))
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}

	dir := t.TempDir()
	cfg := filepath.Join(dir, "config.yaml")
	must(os.WriteFile(cfg, []byte("cove:\n  url: "+url+"\n  username: "+user+"\n  password_env: CUSTODIAN_INT_COVE_DISK_PW_VALUE\n"+
		"quarantine:\n  dir: /media/q\n  backup_dir: "+filepath.Join(dir, "backups")+"\n"+
		"sidecars:\n  enabled: true\n  access: local\n  path_map:\n    - stash: /media\n      local: "+media+"\n"+
		"organize:\n  base_dir: /media/lib\n  path_template: \"{studio_path}/{date} - {title}.{ext}\"\n  required_fields: [studio, title]\n"+
		"  space_char: \" \"\n  folder_space_char: \" \"\n  rename_in_place: true\n"), 0o600))
	run := func(args ...string) string {
		t.Helper()
		root := NewRootCmd("test", "", "")
		var out bytes.Buffer
		root.SetOut(&out)
		root.SetErr(&out)
		root.SetIn(strings.NewReader(""))
		root.SetArgs(append([]string{"--config", cfg}, append(args, "--ledger", filepath.Join(dir, "ledger.sqlite"))...))
		err := root.Execute()
		flagConfigPath = ""
		t.Logf("custodian %s (err %v):\n%s", strings.Join(args, " "), err, out.String())
		must(err)
		return out.String()
	}
	put := func(rel string, b []byte) {
		p := filepath.Join(media, rel)
		must(os.MkdirAll(filepath.Dir(p), 0o777))
		must(os.WriteFile(p, b, 0o666))
		old := time.Now().Add(-2 * time.Minute)
		must(os.Chtimes(p, old, old))
	}
	clip := func(rel, name string) {
		b, err := os.ReadFile(filepath.Join(clips, name))
		must(err)
		put(rel, b)
	}
	wait := func(job string, err error) {
		t.Helper()
		must(err)
		wctx, cancel := context.WithTimeout(ctx, time.Minute)
		defer cancel()
		_, err = c.WaitJob(wctx, job, 200*time.Millisecond)
		must(err)
	}

	srt := []byte("1\n00:00:01,000 --> 00:00:02,000\nhello\n")
	clip("lib/a/delta.mp4", "delta.mp4")
	put("lib/a/delta.en.srt", srt)
	clip("lib/a/foxtrot.mp4", "foxtrot.mp4")
	clip("lib/b/foxtrot copy.mp4", "foxtrot.mp4")
	clip("lib/a/echo.mp4", "echo.mp4")
	clip("lib/a/bravo.mp4", "bravo.mp4")
	wait(c.StartScan(ctx, cove.ScanOptions{Paths: []string{"/media/lib"}, GenerateMD5: true}))
	ids := diskIDs(t, c)

	net, err := c.CreateStudio(ctx, cove.StudioCreate{Name: "Example Network"})
	must(err)
	sub, err := c.CreateStudio(ctx, cove.StudioCreate{Name: "Example Studio", ParentID: net.ID})
	must(err)
	title := func(name, title string, studio int) {
		date := "2024-05-06"
		_, err := c.UpdateVideo(ctx, ids[name], cove.VideoUpdate{Title: &title, Date: &date, StudioID: &studio})
		must(err)
	}
	title("delta.mp4", "Delta", sub.ID)
	title("foxtrot.mp4", "Foxtrot", sub.ID)
	title("echo.mp4", "Echo", sub.ID)
	title("bravo.mp4", "Bravo", net.ID)
	time.Sleep(1200 * time.Millisecond)

	run("sync")
	out := run("file")
	if !strings.Contains(out, "to move:       3") || !strings.Contains(out, "does not recognise a file under 64.00 KiB") || !strings.Contains(out, "Sidecars to move: 1") {
		t.Errorf("dry run:\n%s", out)
	}
	if _, err := os.Stat(filepath.Join(media, "lib/Example Network")); !os.IsNotExist(err) {
		t.Errorf("the dry run made a folder: %v", err)
	}
	// Bravo was renamed by a run that was cut before Cove looked.
	must(os.MkdirAll(filepath.Join(media, "lib/Example Network"), 0o777))
	must(os.Rename(filepath.Join(media, "lib/a/bravo.mp4"), filepath.Join(media, "lib/Example Network/2024-05-06 - Bravo.mp4")))
	out = run("file", "--commit", "--yes")
	if !strings.Contains(out, "moved:    2") || !strings.Contains(out, "already at target: 1") || !strings.Contains(out, "sidecars moved: 1") || !strings.Contains(out, "failed:    0") {
		t.Errorf("file --commit:\n%s", out)
	}
	for name, want := range map[string]string{
		"delta.mp4": "/media/lib/Example Network/Example Studio/2024-05-06 - Delta.mp4",
		"bravo.mp4": "/media/lib/Example Network/2024-05-06 - Bravo.mp4",
		"echo.mp4":  "/media/lib/a/echo.mp4",
	} {
		if got := filePaths(t, c, ids[name]); !slices.Equal(got, []string{want}) {
			t.Errorf("%s is at %v, want %s", name, got, want)
		}
		if _, err := os.Stat(filepath.Join(media, strings.TrimPrefix(want, "/media/"))); err != nil {
			t.Error(err)
		}
	}
	if got := filePaths(t, c, ids["foxtrot.mp4"]); !slices.Contains(got, "/media/lib/Example Network/Example Studio/2024-05-06 - Foxtrot.mp4") {
		t.Errorf("foxtrot, which has an identical copy, is at %v", got)
	}
	if after := diskIDs(t, c); len(after) != len(ids) {
		t.Errorf("videos before %v, after %v", ids, after)
	}
	v, err := c.GetVideo(ctx, ids["delta.mp4"])
	must(err)
	if v.Title == nil || *v.Title != "Delta" || len(v.Files[0].Captions) != 1 || v.Files[0].Captions[0].Filename != "2024-05-06 - Delta.en.srt" {
		t.Errorf("delta kept title %v, captions %+v", v.Title, v.Files[0].Captions)
	}
	ts, err := c.FindTextsByPath(ctx, "/media/lib")
	must(err)
	// Cove keeps the subtitle's old text item until a clean, as the report says.
	if len(ts) != 1 || ts[0].Files[0].Path != "/media/lib/a/delta.en.srt" || !strings.Contains(out, "until Cove's next clean") {
		t.Errorf("texts %+v, report:\n%s", ts, out)
	}
	wait(c.StartClean(ctx, cove.CleanOptions{WholeLibrary: true}))
	if ts, err = c.FindTextsByPath(ctx, "/media/lib"); err != nil || len(ts) != 0 {
		t.Errorf("texts after a clean: %+v %v", ts, err)
	}
	if got := diskIDs(t, c); len(got) != len(ids) {
		t.Errorf("videos after a clean: %v", got)
	}
	run("sync")
	if out = run("file"); !strings.Contains(out, "already filed: 3") || !strings.Contains(out, "to move:       0") {
		t.Errorf("after a sync:\n%s", out)
	}
}

// diskIDs is every video's id by its first file's name.
func diskIDs(t *testing.T, c *cove.Client) map[string]int {
	t.Helper()
	vs, err := c.FindAllVideos(context.Background(), cove.VideoFilter{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]int{}
	for _, v := range vs {
		out[v.Files[0].Basename] = v.ID
	}
	return out
}
