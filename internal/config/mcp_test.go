package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestMCPAllowsNothingByDefault(t *testing.T) {
	cfg, err := Load(filepath.Join(t.TempDir(), "none.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg.MCP.Allow) != 0 || len(cfg.MCP.CaptionDirs) != 0 {
		t.Errorf("the defaults allow %v", cfg.MCP)
	}
	for _, g := range MCPGroups {
		if cfg.MCP.Allows(g) {
			t.Errorf("%s is allowed", g)
		}
	}
}

func TestMCPSettings(t *testing.T) {
	dir := filepath.ToSlash(t.TempDir())
	for _, c := range []struct{ yaml, wrong string }{
		{"allow: [ledger, apply, organize, identify]", ""},
		{"allow: [aply]", "ledger, apply, organize, identify"},
		{"allow: [Apply]", "no group"},
		{"allow: [prune]", "custodian prune"},
		{"caption_dirs: {downloads: '" + dir + "'}", ""},
		{"caption_dirs: {downloads: subs}", "full path"},
		{"caption_dirs: {downloads: ''}", "no folder"},
		{"caption_dirs: {'../x': '" + dir + "'}", "not a usable name"},
		{"caption_dirs: {New: '" + dir + "', new: '" + dir + "'}", "only in case"},
	} {
		p := filepath.Join(t.TempDir(), "c.yaml")
		if err := os.WriteFile(p, []byte("mcp:\n  "+c.yaml+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		cfg, err := Load(p)
		if err != nil {
			t.Fatalf("%s: the other commands must still run: %v", c.yaml, err)
		}
		err = cfg.MCP.Validate()
		problems, checkErr := Check(p)
		if checkErr != nil || (len(problems) > 0) != (err != nil) {
			t.Errorf("%s: config validate says %v (%v), want %v", c.yaml, problems, checkErr, err)
		}
		if c.wrong == "" && err != nil || c.wrong != "" && (err == nil || !strings.Contains(err.Error(), c.wrong)) {
			t.Errorf("%s: %v", c.yaml, err)
		}
	}
}
