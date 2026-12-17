package reclaim

import (
	"testing"

	"github.com/Anastylosis/Custodian/internal/evidence"
	"github.com/Anastylosis/Custodian/internal/keeper"
	"github.com/Anastylosis/Custodian/internal/ledger"
	"github.com/Anastylosis/Custodian/internal/planning"
)

// planVerdict is `plan --verdict v`: planning.Choose over that verdict's
// groups, the cut marks brought up to date first as plan does.
func planVerdict(t *testing.T, l *ledger.Ledger, v string) map[string]string {
	t.Helper()
	ctx := t.Context()
	if err := evidence.MarkScenes(ctx, l, 0); err != nil {
		t.Fatal(err)
	}
	groups, err := l.Groups(ctx, ledger.GroupFilter{Verdict: v})
	if err != nil {
		t.Fatal(err)
	}
	var ids []string
	for _, g := range groups {
		ids = append(ids, g.SceneIDs...)
	}
	files, err := l.PrimaryFiles(ctx, ids)
	if err != nil {
		t.Fatal(err)
	}
	r := keeper.DefaultRules()
	r.QuarantineDir = "/data/_quarantine"
	planned, _, err := planning.Choose(ctx, l, groups, files, r)
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]string{}
	for _, i := range planned {
		out[groups[i].Signature] = groups[i].Keeper
		t.Logf("plan %s keeper=%s steps=%+v", groups[i].Signature, groups[i].Keeper, groups[i].Steps)
	}
	return out
}

func planAll(t *testing.T, l *ledger.Ledger) map[string]string {
	return planVerdict(t, l, ledger.VerdictCertain)
}

func r11Plan(t *testing.T, l *ledger.Ledger, sig string) string {
	return planVerdict(t, l, ledger.VerdictCertain)[sig]
}
