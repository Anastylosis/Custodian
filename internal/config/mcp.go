package config

import (
	"errors"
	"fmt"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
)

// MCP is what an AI app connected through `custodian mcp` may do beyond
// reading and previewing.
type MCP struct {
	Allow       []string          `yaml:"allow"`
	CaptionDirs map[string]string `yaml:"caption_dirs"`
}

// The groups mcp.allow takes.
const (
	MCPLedger   = "ledger"
	MCPApply    = "apply"
	MCPOrganize = "organize"
	MCPIdentify = "identify"
)

// MCPGroups lists every group mcp.allow takes.
var MCPGroups = []string{MCPLedger, MCPApply, MCPOrganize, MCPIdentify}

// Allows reports whether the tools of group are allowed.
func (m MCP) Allows(group string) bool { return slices.Contains(m.Allow, group) }

var mcpDirName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9 _-]{0,39}$`)

// Validate refuses a setting that would allow less, or something else, than
// its author thinks. `custodian mcp` and `config validate` ask; the other
// commands do not use these settings and run without them.
func (m MCP) Validate() error {
	for _, g := range m.Allow {
		if slices.Contains(MCPGroups, g) {
			continue
		}
		hint := ""
		if g == "prune" {
			hint = "; pruning deletes for good and is only done with `custodian prune`"
		}
		return fmt.Errorf("config: mcp.allow has no group %q (groups: %s)%s", g, strings.Join(MCPGroups, ", "), hint)
	}
	seen := map[string]string{}
	for name, dir := range m.CaptionDirs {
		if !mcpDirName.MatchString(name) {
			return fmt.Errorf("config: mcp.caption_dirs: %q is not a usable name; take up to 40 letters, digits, spaces, _ or -", name)
		}
		if other, ok := seen[strings.ToLower(name)]; ok {
			return fmt.Errorf("config: mcp.caption_dirs: %q and %q differ only in case", min(name, other), max(name, other))
		}
		seen[strings.ToLower(name)] = name
		if dir == "" {
			return fmt.Errorf("config: mcp.caption_dirs.%s has no folder", name)
		}
		// A path of the server's is one with a / in front, on Windows too.
		if !filepath.IsAbs(dir) && !strings.HasPrefix(dir, "/") {
			return errors.New("config: mcp.caption_dirs." + name + " needs the full path: an AI app starts custodian in a folder of its own")
		}
	}
	return nil
}
