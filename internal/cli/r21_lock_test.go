package cli

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Anastylosis/Custodian/internal/ledger"
)

// r21: while one run holds the ledger, every command that writes it refuses
// before it reads or writes anything; a reader still opens it.
func TestR21EveryWriterRefusesALockedLedger(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(dir, "cfg"))
	t.Setenv("XDG_DATA_HOME", filepath.Join(dir, "data"))
	cfg := filepath.Join(dir, "config.yaml")
	if err := os.WriteFile(cfg, []byte("stash:\n  url: http://127.0.0.1:9\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	withConfigPath(t, cfg)
	path := filepath.Join(dir, "custodian.sqlite")
	l, err := ledger.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	_ = l.Close()
	release, err := ledger.Lock(path)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	for _, args := range [][]string{
		{"sync"}, {"scan"}, {"plan"}, {"canon"}, {"rejudge"},
		{"apply", "--commit", "--yes"}, {"prune", "--commit", "--yes"}, {"undo", "x", "--commit", "--yes"},
		{"groups", "complete", "1"}, {"groups", "confirm", "x"}, {"groups", "dismiss", "x"}, {"groups", "restore", "x"},
		{"file", "--commit", "--yes"}, {"identify", "--via", "url", "--commit"},
	} {
		root := NewRootCmd("test", "none", "never")
		var out bytes.Buffer
		root.SetOut(&out)
		root.SetErr(&out)
		root.SetArgs(append(args, "--ledger", path))
		err := root.Execute()
		if err == nil || (!errors.Is(err, ledger.ErrLocked) && !strings.Contains(err.Error(), "another custodian run")) {
			t.Errorf("%v with the ledger locked: err = %v, want the run lock's refusal (output %q)", args, err, out.String())
		}
	}
	root := NewRootCmd("test", "none", "never")
	var out bytes.Buffer
	root.SetOut(&out)
	root.SetErr(&out)
	root.SetArgs([]string{"status", "--ledger", path})
	if err := root.Execute(); err != nil && strings.Contains(err.Error(), "another custodian run") {
		t.Errorf("status refused by the lock: %v", err)
	}
}
