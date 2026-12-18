package cli

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Anastylosis/Custodian/internal/mirror"
)

// runSyncAgainst runs `custodian sync` with args against a fake Stash whose
// findScenes always answers body, and returns what it printed.
func runSyncAgainst(t *testing.T, body string, args ...string) (string, error) {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Query string `json:"query"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if strings.Contains(req.Query, "findScenes") {
			fmt.Fprint(w, body)
			return
		}
		fmt.Fprint(w, `{"data":{"version":{"version":"v0.31.1"}}}`)
	}))
	t.Cleanup(srv.Close)

	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.yaml")
	if err := os.WriteFile(cfgPath, []byte("stash:\n  url: "+srv.URL+"\n"), 0o600); err != nil {
		t.Fatalf("writing config: %v", err)
	}
	withConfigPath(t, cfgPath)

	cmd := newSyncCmd()
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&out)
	cmd.SetArgs(append([]string{"--ledger", filepath.Join(dir, "custodian.ledger.sqlite")}, args...))
	err := cmd.Execute()
	return out.String(), err
}

// A sync that could not account for Stash's total still stored what it
// fetched: the counts are printed, and the command fails so a pipeline stops
// before scanning a partial mirror.
func TestSyncPrintsTheReportAndFailsWhenTheLibraryMoved(t *testing.T) {
	out, err := runSyncAgainst(t,
		`{"data":{"findScenes":{"count":2,"scenes":[{"id":"1","title":"clip","updated_at":"2024-01-01T00:00:00Z","files":[]}]}}}`,
		"--full")
	if !errors.Is(err, mirror.ErrLibraryMoved) {
		t.Fatalf("sync error = %v, want ErrLibraryMoved", err)
	}
	if !strings.Contains(out, "sync (full)") || !strings.Contains(out, "  scenes:   1\n") || !strings.Contains(out, "  gone:     0\n") {
		t.Errorf("output =\n%s\nwant the partial report", out)
	}
}

func TestSyncRejectsAnOversizedPerPage(t *testing.T) {
	out, err := runSyncAgainst(t, `{"data":{"findScenes":{"count":0,"scenes":[]}}}`, "--per-page", "100000")
	if err == nil || !strings.Contains(err.Error(), "per-page") {
		t.Fatalf("sync error = %v, want the per-page limit", err)
	}
	if strings.Contains(out, "sync (") {
		t.Errorf("output =\n%s\nwant no report: nothing ran", out)
	}
}

// A sync that follows a failed one, and one that is full without having
// been asked, both say so ahead of the counts.
func TestFormatReportExplainsAFailedPredecessorAndAnUnaskedFullSync(t *testing.T) {
	got := formatReport(mirror.Report{
		Kind:           "full",
		PreviousFailed: "run 4 (incremental, started 2026-08-01T00:00:00Z) failed: boom",
		FullReason:     "no sync has completed yet",
		Pages:          1,
	})
	want := "sync (full)\n" +
		"  previous: run 4 (incremental, started 2026-08-01T00:00:00Z) failed: boom — it did not move the high-water mark\n" +
		"  why full: no sync has completed yet\n" +
		"  pages:    1\n" +
		"  scenes:   0\n" +
		"  files:    0\n" +
		"  gone:     0\n" +
		"  duration: 0s\n"
	if got != want {
		t.Errorf("formatReport =\n%q\nwant\n%q", got, want)
	}
}
