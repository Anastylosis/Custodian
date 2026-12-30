package cli

import (
	"context"
	"strings"
	"testing"

	"github.com/Anastylosis/Custodian/internal/config"
	"github.com/Anastylosis/Custodian/internal/ledger"
)

func TestNamedGroupsRefusesWhatApplyWouldLeave(t *testing.T) {
	ctx, l := context.Background(), compareLedger(t)
	if _, err := namedGroups(ctx, l, []string{"h1+h2+h3+h4"}, true); err == nil {
		t.Error("a mistag group with --no-mistag")
	}
	if only, err := namedGroups(ctx, l, []string{"h1+h2+h3+h4"}, false); err != nil || len(only) != 1 {
		t.Errorf("a mistag group = %v, %v", only, err)
	}
	if err := l.UpdateVerdict(ctx, "h1+h2+h3+h4", ledger.VerdictProbable, "", nil); err != nil {
		t.Fatal(err)
	}
	if _, err := namedGroups(ctx, l, []string{"h1+h2+h3+h4"}, false); err == nil || !strings.Contains(err.Error(), "confirm") {
		t.Errorf("a probable group = %v", err)
	}
	if only, err := namedGroups(ctx, l, nil, false); only != nil || err != nil {
		t.Errorf("no names = %v, %v", only, err)
	}
	if err := l.UpdateVerdict(ctx, "h1+h2+h3+h4", ledger.VerdictCertain, "", nil); err != nil {
		t.Fatal(err)
	}
	if _, err := namedGroups(ctx, l, []string{"h1+h"}, false); err == nil || !strings.Contains(err.Error(), "custodian plan") {
		t.Errorf("a group without a keeper = %v, want it sent to plan", err)
	}
	if _, err := planGroups(ctx, l, &config.Config{}, ledger.VerdictCertain, 0, nil); err != nil {
		t.Fatal(err)
	}
	if only, err := namedGroups(ctx, l, []string{"h1+h"}, true); err != nil || len(only) != 1 || !only["h1+h2+h3+h4"] {
		t.Errorf("a planned group by its prefix = %v, %v", only, err)
	}
}
