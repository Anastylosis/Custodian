package reclaim

import (
	"context"
	"strings"
	"testing"

	"github.com/Anastylosis/Custodian/internal/ledger"
)

// A scene whose spare file is in quarantine for a multifile group is not itself "in quarantine".
func TestR22MultifileQuarantineDoesNotCallTheKeeperQuarantined(t *testing.T) {
	w := newR19World(t, 1)
	w.everSig = map[string]bool{}
	for _, o := range r20Parse("new:1:2:60000 dupfile:1:g1 cycle:31 new:2:0:60000 sync scan:31 plan:certain") {
		w.exec20(o)
	}
	gs, _ := w.l.Groups(context.Background(), ledger.GroupFilter{})
	for _, g := range gs {
		t.Logf("group %v keeper %q %s", g.SceneIDs, g.Keeper, g.Verdict)
	}
	rep, err := Apply(w.ctx(), w.c, w.l, Options{Commit: true, BackupDir: t.TempDir(), QuarantineDir: w.qd()})
	if err != nil {
		t.Fatal(err)
	}
	for _, g := range rep.Groups {
		t.Logf("apply %v done=%v reason=%s", g.Keeper, g.Done, g.Reason)
		if strings.Contains(g.Reason, "keeper 1 is in quarantine") {
			t.Errorf("keeper 1's primary is in the library; refusal reads %q", g.Reason)
		}
	}
}
