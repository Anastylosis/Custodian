package keeper

import (
	"strings"
	"testing"

	"github.com/Anastylosis/Custodian/internal/ledger"
)

// Every copy sits in an earlier quarantine: the message must name it.
func TestR26AllInOldQuarantineNamesThatDir(t *testing.T) {
	r := DefaultRules()
	r.QuarantineDir = "/data/_q2"
	r.OldQuarantineDirs = []string{"/data/_q"}
	g := ledger.Group{Signature: "s", SceneIDs: []string{"1", "2"}}
	files := map[string]ledger.PrimaryFile{
		"1": {Path: "/data/_q/a.mp4", Size: 1, Duration: 600},
		"2": {Path: "/data/_q/b.mp4", Size: 1, Duration: 600},
	}
	c := Choose(g, files, r)
	if len(c.Steps) == 0 {
		t.Fatal("no steps")
	}
	if !strings.HasSuffix(c.Steps[0].Detail, "/data/_q") {
		t.Errorf("detail = %q, want it to name /data/_q", c.Steps[0].Detail)
	}
}
