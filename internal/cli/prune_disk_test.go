package cli

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/Anastylosis/Custodian/internal/reclaim"
)

// On Stash with no library access, prune --commit refuses before anything:
// nothing could confirm a keeper is still on disk.
func TestPruneCommitNeedsToSeeTheLibrary(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(dir, "cfg"))
	t.Setenv("XDG_DATA_HOME", filepath.Join(dir, "data"))
	cfg := filepath.Join(dir, "config.yaml")
	if err := os.WriteFile(cfg, []byte("stash:\n  url: http://127.0.0.1:9\nsidecars:\n  enabled: false\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	root := NewRootCmd("test", "none", "never")
	var out bytes.Buffer
	root.SetOut(&out)
	root.SetErr(&out)
	root.SetArgs([]string{"prune", "--commit", "--yes", "--config", cfg, "--ledger", filepath.Join(dir, "l.sqlite")})
	if err := root.Execute(); !errors.Is(err, reclaim.ErrNoDiskCheck) {
		t.Errorf("err = %v, want ErrNoDiskCheck (output %q)", err, out.String())
	}
}
