package cli

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Anastylosis/Custodian/internal/ledger"
	stash "github.com/Anastylosis/stash-go"
)

// A `file` run with nothing to move has no sidecar work, so it must not need
// the library backend. The config below points sidecars at an SSH port nothing
// listens on: a run that dialled would fail on it.
func TestFileWithNothingToMoveDoesNotOpenTheLibraryBackend(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.yaml")
	cfg := `sidecars:
  enabled: true
  access: auto
  ssh:
    host: 127.0.0.1
    port: 1
    user: nobody
`
	if err := os.WriteFile(cfgPath, []byte(cfg), 0o600); err != nil {
		t.Fatal(err)
	}
	withConfigPath(t, cfgPath)

	for _, args := range [][]string{
		{"--ledger", filepath.Join(dir, "ledger.sqlite")},
		{"--ledger", filepath.Join(dir, "ledger.sqlite"), "--commit", "--yes"},
	} {
		t.Run(strings.Join(args[2:], " "), func(t *testing.T) {
			t.Cleanup(func() { flagFileCommit, flagFileYes, flagFileLimit, flagFileLedger = false, false, 0, "" })
			cmd := newFileCmd()
			out := &bytes.Buffer{}
			cmd.SetOut(out)
			cmd.SetErr(out)
			cmd.SetArgs(args)
			if err := cmd.Execute(); err != nil {
				t.Fatalf("file on an empty ledger: %v\n%s", err, out)
			}
			if strings.Contains(out.String(), "Sidecars to move") {
				t.Errorf("reported sidecars with nothing to move:\n%s", out)
			}
		})
	}
}

// A setting nobody can act on is refused before anything else happens, with
// the pointer to doctor the eager dial used to give.
func TestFileRefusesAnUnknownAccessMode(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.yaml")
	if err := os.WriteFile(cfgPath, []byte("sidecars:\n  enabled: true\n  access: lcoal\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	withConfigPath(t, cfgPath)
	t.Cleanup(func() { flagFileLedger = "" })

	cmd := newFileCmd()
	out := &bytes.Buffer{}
	cmd.SetOut(out)
	cmd.SetErr(out)
	cmd.SetArgs([]string{"--ledger", filepath.Join(dir, "ledger.sqlite")})
	err := cmd.Execute()
	if err == nil || !strings.Contains(err.Error(), `"lcoal"`) || !strings.Contains(err.Error(), "custodian doctor") {
		t.Fatalf("file with access: lcoal = %v, want a refusal naming the mode and doctor", err)
	}
}

// A commit that stops early (three videos in a row not visible through the
// library backend) must not lose the report: the per-file failures and the
// STOPPED EARLY line are the only record of what did and did not move, and
// organize.Execute hands them back on the same call that returns the error.
func TestFileCommitPrintsTheReportWhenExecuteStopsEarly(t *testing.T) {
	dir := t.TempDir()
	root := t.TempDir() // mapped library root; nothing exists under it
	cfgPath := filepath.Join(dir, "config.yaml")
	cfg := fmt.Sprintf("sidecars:\n  enabled: true\n  access: local\n  path_map:\n    - stash: /data\n      local: %s\n", root)
	if err := os.WriteFile(cfgPath, []byte(cfg), 0o600); err != nil {
		t.Fatal(err)
	}
	withConfigPath(t, cfgPath)
	t.Cleanup(func() { flagFileCommit, flagFileYes, flagFileLimit, flagFileLedger = false, false, 0, "" })

	ledgerPath := filepath.Join(dir, "ledger.sqlite")
	l, err := ledger.Open(ledgerPath)
	if err != nil {
		t.Fatalf("ledger.Open: %v", err)
	}
	ctx := context.Background()
	runID, err := l.BeginRun(ctx, "full", "")
	if err != nil {
		t.Fatalf("BeginRun: %v", err)
	}
	var scenes []stash.Scene
	for i := 1; i <= 3; i++ {
		id := fmt.Sprintf("%d", i)
		scenes = append(scenes, stash.Scene{
			ID: id, Title: fmt.Sprintf("T%d", i), Date: "2024-01-01",
			Performers: []stash.Performer{{Name: fmt.Sprintf("P%d", i)}},
			Files: []stash.File{{
				ID: "f" + id, Path: fmt.Sprintf("/data/incoming/x%d.mp4", i),
				Basename: fmt.Sprintf("x%d.mp4", i), Height: 1080, Width: 1920,
			}},
		})
	}
	if err := l.UpsertScenes(ctx, runID, scenes); err != nil {
		t.Fatalf("UpsertScenes: %v", err)
	}
	if err := l.FinishRun(ctx, runID, ledger.RunSummary{}); err != nil {
		t.Fatalf("FinishRun: %v", err)
	}
	if err := l.Close(); err != nil {
		t.Fatal(err)
	}

	cmd := newFileCmd()
	out := &bytes.Buffer{}
	cmd.SetOut(out)
	cmd.SetErr(out)
	cmd.SetArgs([]string{"--ledger", ledgerPath, "--commit", "--yes"})
	if err := cmd.Execute(); err == nil {
		t.Fatal("want an error: three videos in a row are not visible through the library backend")
	}
	got := out.String()
	for _, want := range []string{"file apply", "failed:    3", "STOPPED EARLY"} {
		if !strings.Contains(got, want) {
			t.Errorf("output is missing %q — the report was not printed on a stopped run:\n%s", want, got)
		}
	}
}
