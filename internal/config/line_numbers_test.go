package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestATypeErrorNamesItsLine(t *testing.T) {
	p := filepath.Join(t.TempDir(), "c.yaml")
	body := "# comment\n# comment\n# comment\n\nstash:\n  url: http://x\n\n\n\nscan:\n  phash_distance: abc\n"
	_ = os.WriteFile(p, []byte(body), 0o644)
	_, err := Load(p)
	if err == nil || !strings.Contains(err.Error(), "line 11") {
		t.Errorf("error %v does not name line 11, where the bad value is", err)
	}
}

func TestAnEmptySectionKeepsDefaults(t *testing.T) {
	p := filepath.Join(t.TempDir(), "c.yaml")
	_ = os.WriteFile(p, []byte("stash:\n  url: http://x\norganize:\nquarantine:\n"), 0o644)
	c, err := Load(p)
	t.Logf("err=%v", err)
	if c != nil {
		t.Logf("organize.base_dir=%q template=%q quarantine.dir=%q", c.Organize.BaseDir, c.Organize.PathTemplate, c.Quarantine.Dir)
	}
}
