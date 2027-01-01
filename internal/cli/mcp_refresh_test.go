package cli

import (
	"strings"
	"testing"

	"github.com/Anastylosis/Custodian/internal/catalog"
	"github.com/Anastylosis/Custodian/internal/config"
	"github.com/Anastylosis/Custodian/internal/server"
	stash "github.com/Anastylosis/stash-go"
)

func TestMCPRefresh(t *testing.T) {
	old := boxPause
	boxPause = 0
	t.Cleanup(func() { boxPause = old })
	var h *shelf
	lab, s := newMCPWorld(t, false, func(c *mcpConfig) {
		own := c.connect
		c.connect = func(cfg *config.Config) (server.Server, error) {
			srv, err := own(cfg)
			if err != nil {
				return nil, err
			}
			h = newShelf(srv.(*memServer))
			h.put(thing(catalog.Performer, "p1", "h", "name", "Hester Prynne", "gender", "female"))
			h.knows(thing(catalog.Performer, "h", "", "name", "Hester Prynne", "gender", "female"))
			h.knows(thing(catalog.Performer, "pp", "", "name", "Pearl Prynne", "gender", "female"))
			h.told("30", "Harbour", []string{"Forest"}, hesterThere, rogerThere)
			h.told("31", "Tides", nil, pearlThere)
			return h, nil
		}
		c.cfg.Performers.NotGenders = []string{"male"}
	}, config.MCPLedger, config.MCPIdentify)
	for id, title := range map[string]string{"30": "", "31": "Tide"} {
		s.put(t, id, "/data/keep/"+id+".mp4", 500, func(sc *stash.Scene) {
			sc.Title, sc.StashIDs = title, []stash.StashID{{Endpoint: testBox, ID: "r" + id}}
		})
	}
	run[mcpSynced](t, lab, toolSync, toolArgs{})
	lab.wantCode(t, "no gender is called", toolRefreshPreview, toolArgs{"genders": []string{"ladies"}})
	p := run[mcpPreviewOf[mcpRefreshEntry]](t, lab, toolRefreshPreview, toolArgs{"what": []string{"title", "performers", "tags"}})
	if p.Acts != 2 || len(s.writes) != 0 || !strings.Contains(mustJSON(p.Entries), "Pearl Prynne") || strings.Contains(mustJSON(p), "Roger") || !strings.Contains(p.Apply, toolRefreshApply) || !strings.Contains(mustJSON(p.Notes), "to be made, 1 tag: Forest") {
		t.Fatalf("%s", mustJSON(p))
	}
	c := run[mcpChanges](t, lab, toolRefreshApply, toolArgs{"preview_id": p.PreviewID, "only": []string{"video 31"}})
	if c.Counts[didIt] != 1 || h.video("31") != "Tide [] [Pearl Prynne]" || h.video("30") != " [] []" || len(h.have[catalog.Tag]) != 0 {
		t.Errorf("%s\n%s %s", mustJSON(c), h.video("30"), h.video("31"))
	}
	lab.wantCode(t, "corrected details", toolUndoPreview, toolArgs{"run": c.Run})
	// What was agreed on is remembered: taken off since, it stays off.
	s.edit("31", func(sc *stash.Scene) { sc.Performers = nil })
	p = run[mcpPreviewOf[mcpRefreshEntry]](t, lab, toolRefreshPreview, toolArgs{"ids": []string{"31"}})
	if p.Acts != 0 {
		t.Errorf("%s", mustJSON(p))
	}
}
