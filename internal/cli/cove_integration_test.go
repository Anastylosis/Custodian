package cli

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"

	"github.com/Anastylosis/Custodian/internal/ledger"
)

// Integration test against a real Cove; it runs only when
// CUSTODIAN_INT_COVE_URL is set, with CUSTODIAN_INT_COVE_USER and
// CUSTODIAN_INT_COVE_PASSWORD (and CUSTODIAN_INT_COVE_QUARANTINE, a folder in
// Cove's library, when /media/a is not one). CUSTODIAN_INT_COVE_SEEDED=1 promises the
// fixture library, and turns every "found nothing" into a failure:
//
//   - a/alpha.mp4 and b/alpha.mp4, byte-identical, scanned together (two
//     videos), and c/alpha-small.mp4, a smaller re-encode within phash
//     distance 4: one phash group
//   - e/alpha-cut.mp4, alpha cut to 19.6 s: phash distance 8, outside it
//   - a/bravo.mp4 with a copy d/bravo.mp4 scanned in a later scan: one
//     video, two files
//   - a/charlie.mp4 and a/delta.mp4 sharing one remote id: a stash_id group
//   - a/echo.mp4 and a/foxtrot.mp4 sharing a title and date: a title_date
//     group
//   - f/ and g/2024-05-06_Ann-Golf.Scene_*.mp4: a filename group
//
// That is 11 videos and 12 files, every one with a phash.
func TestIntegrationCoveSyncAndScan(t *testing.T) {
	url := os.Getenv("CUSTODIAN_INT_COVE_URL")
	if url == "" {
		t.Skip("CUSTODIAN_INT_COVE_URL not set; skipping the Cove integration test")
	}
	seeded := os.Getenv("CUSTODIAN_INT_COVE_SEEDED") == "1"
	t.Setenv("CUSTODIAN_INT_COVE_PW_VALUE", os.Getenv("CUSTODIAN_INT_COVE_PASSWORD"))

	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.yaml")
	ledgerPath := filepath.Join(dir, "ledger.sqlite")
	// doctor wants the quarantine folder to exist in Cove's library.
	quarantine := os.Getenv("CUSTODIAN_INT_COVE_QUARANTINE")
	if quarantine == "" {
		quarantine = "/media/a"
	}
	cfg := "cove:\n  url: " + url + "\n  username: " + os.Getenv("CUSTODIAN_INT_COVE_USER") +
		"\n  password_env: CUSTODIAN_INT_COVE_PW_VALUE\nquarantine:\n  dir: " + quarantine + "\nsidecars:\n  enabled: false\n"
	if err := os.WriteFile(cfgPath, []byte(cfg), 0o600); err != nil {
		t.Fatal(err)
	}
	run := func(args ...string) string {
		t.Helper()
		root := NewRootCmd("test", "", "")
		var out bytes.Buffer
		root.SetOut(&out)
		root.SetErr(&out)
		root.SetIn(strings.NewReader(""))
		root.SetArgs(append([]string{"--config", cfgPath}, args...))
		err := root.Execute()
		flagConfigPath = ""
		if err != nil {
			t.Fatalf("custodian %s: %v\n%s", strings.Join(args, " "), err, out.String())
		}
		t.Logf("custodian %s:\n%s", strings.Join(args, " "), out.String())
		return out.String()
	}

	out := run("sync", "--ledger", ledgerPath)
	if !strings.Contains(out, "sync (full)") {
		t.Errorf("first sync is not full:\n%s", out)
	}
	// A second plain sync has a mark to go from on Stash; on Cove it is full
	// all the same, and says why.
	out = run("sync", "--ledger", ledgerPath, "--per-page", "2")
	if !strings.Contains(out, "sync (full)") || !strings.Contains(out, "why full: Cove does not count a file move") {
		t.Errorf("second sync is not a full one that says why:\n%s", out)
	}

	l, err := ledger.OpenForReading(ledgerPath)
	if err != nil {
		t.Fatal(err)
	}
	stats, err := l.Stats(context.Background())
	_ = l.Close()
	if err != nil {
		t.Fatal(err)
	}
	if stats.ScenesLive == 0 {
		t.Fatal("the sync mirrored no scenes")
	}
	if seeded {
		want := ledger.Stats{ScenesLive: 11, FilesLive: 12, ScenesWithMultipleFiles: 1, ScenesWithStashID: 2}
		got := ledger.Stats{ScenesLive: stats.ScenesLive, FilesLive: stats.FilesLive, ScenesWithMultipleFiles: stats.ScenesWithMultipleFiles, ScenesWithStashID: stats.ScenesWithStashID}
		if got != want {
			t.Errorf("ledger = %+v, want %+v", got, want)
		}
		if stats.FilesWithoutPhash != 0 {
			t.Errorf("%d files without a phash: fingerprints were not read", stats.FilesWithoutPhash)
		}
	}

	out = run("scan", "--ledger", ledgerPath)
	for _, gen := range allGenerators {
		m := regexp.MustCompile(`(?m)^\s+` + gen + `\s+found (\d+)`).FindStringSubmatch(out)
		if m == nil {
			t.Errorf("scan did not report %s:\n%s", gen, out)
			continue
		}
		if n, _ := strconv.Atoi(m[1]); n == 0 && seeded {
			t.Errorf("%s found nothing in the fixture library", gen)
		}
	}

	root := NewRootCmd("test", "", "")
	root.SetOut(&bytes.Buffer{})
	root.SetErr(&bytes.Buffer{})
	root.SetArgs([]string{"--config", cfgPath, "canon", "--source", "stash-box", "--ledger", ledgerPath})
	err = root.Execute()
	flagConfigPath = ""
	if err == nil || !strings.Contains(err.Error(), "metadata server") {
		t.Errorf("canon --source stash-box on a Cove with no metadata server: err = %v, want it refused", err)
	}

	run("status", "--ledger", ledgerPath)
	run("groups", "--ledger", ledgerPath)
	run("plan", "--ledger", ledgerPath)
	out = run("doctor", "--ledger", ledgerPath)
	if !strings.Contains(out, "cove:      ") {
		t.Errorf("doctor does not name Cove:\n%s", out)
	}
}
