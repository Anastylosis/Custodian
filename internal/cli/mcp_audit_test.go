package cli

import (
	"strings"
	"testing"

	"github.com/Anastylosis/Custodian/internal/config"
	stash "github.com/Anastylosis/stash-go"
)

func TestMCPAudit(t *testing.T) {
	for _, hide := range []bool{false, true} {
		lab, s := newMCPWorld(t, false, func(c *mcpConfig) { c.hideNames = hide }, config.MCPLedger)
		s.put(t, "30", "/data/keep/Hester Prynne - Harbour.mp4", 500, func(sc *stash.Scene) { sc.Title = "Harbour" })
		s.put(t, "31", "/data/keep/Hester Prynne - Tide.mp4", 500, func(sc *stash.Scene) { sc.Title = "Tide" })
		run[mcpSynced](t, lab, toolSync, toolArgs{})
		out := callInto[mcpAuditOut](t, lab, toolAudit, toolArgs{"check": "name-says", "limit": 1})
		if out.Total != 2 || len(out.Findings) != 1 || out.NextOffset != 1 || out.Findings[0].ID != "30" || out.Findings[0].Check != "name-says" ||
			len(out.Counts) != 1 || out.Counts[0].Found != 2 || out.Files == 0 || out.FilesChecked != 0 || out.NotAskedYet == 0 {
			t.Errorf("hide=%v: %+v", hide, out)
		}
		if named := out.Findings[0].There == "Hester Prynne" && strings.Contains(out.Findings[0].Path, "Harbour"); named == hide {
			t.Errorf("hide=%v: %+v", hide, out.Findings[0])
		}
		if rest := callInto[mcpAuditOut](t, lab, toolAudit, toolArgs{"check": "name-says", "offset": 1}); len(rest.Findings) != 1 || rest.Findings[0].ID != "31" || rest.NextOffset != 0 {
			t.Errorf("the rest: %+v", rest)
		}
		lab.wantCode(t, "invalid_args", toolAudit, toolArgs{"check": "everything"})
		lab.wantCode(t, "invalid_args", toolAudit, toolArgs{"offset": -1})
		if len(s.writes) != 0 {
			t.Errorf("it wrote: %v", s.writes)
		}
	}
}
