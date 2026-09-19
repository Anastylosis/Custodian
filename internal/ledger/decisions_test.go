package ledger

import (
	"context"
	"reflect"
	"strings"
	"testing"
)

func putVeto(t *testing.T, l *Ledger, key, decidedAt, notes string) {
	t.Helper()
	if err := l.PutDecision(context.Background(), Decision{
		Key: key, Kind: "not_duplicate", DecidedAt: decidedAt, Notes: notes,
	}); err != nil {
		t.Fatalf("PutDecision(%s): %v", key, err)
	}
}

func TestSignatureTokens(t *testing.T) {
	cases := map[string][]string{
		"":               nil,
		"h1":             {"h1"},
		"h1+h2":          {"h1", "h2"},
		"h1+h1+scene:12": {"h1", "h1", "scene:12"},
	}
	for sig, want := range cases {
		if got := SignatureTokens(sig); !reflect.DeepEqual(got, want) {
			t.Errorf("SignatureTokens(%q) = %q, want %q", sig, got, want)
		}
	}
}

func TestDecisionVetoes(t *testing.T) {
	for kind, want := range map[string]bool{
		"not_duplicate": true, "dismiss": true, "duplicate": false, "": false,
	} {
		if got := (Decision{Kind: kind}).Vetoes(); got != want {
			t.Errorf("Decision{Kind: %q}.Vetoes() = %v, want %v", kind, got, want)
		}
	}
}

// A ruling on {h1,h2} has to reach the two files wherever they turn up next,
// and nothing else.
func TestVetoedPairFollowsThePairIntoOtherGroups(t *testing.T) {
	ctx := context.Background()
	l := newTestLedger(t)
	putVeto(t, l, "h1+h2", "2024-01-01T00:00:00Z", "two takes")

	cases := []struct {
		signature string
		want      bool
	}{
		{"h0+h1+h2", true},
		{"h1+h2+h3", true},
		{"h2+h1", true},
		{"h1+h3", false},
		{"h2+h3+h4", false},
		{"h1", false},
		{"", false},
		// The decision's own group is GetDecision's to report.
		{"h1+h2", false},
	}
	for _, c := range cases {
		d, got, err := l.VetoedPair(ctx, c.signature)
		if err != nil {
			t.Fatalf("VetoedPair(%q): %v", c.signature, err)
		}
		if got != c.want {
			t.Errorf("VetoedPair(%q) = %v, want %v", c.signature, got, c.want)
		}
		if got && (d.Key != "h1+h2" || d.Notes != "two takes" || d.Kind != "not_duplicate") {
			t.Errorf("VetoedPair(%q) returned %+v, want the h1+h2 decision", c.signature, d)
		}
	}
}

// A ruling on three files rules every two of them apart, so the group
// losing a member is covered as well as the group gaining one.
func TestVetoedPairCoversEveryTwoMembers(t *testing.T) {
	ctx := context.Background()
	l := newTestLedger(t)
	putVeto(t, l, "h1+h2+scene:7", "2024-01-01T00:00:00Z", "three scenes")

	for _, sig := range []string{"h1+h2", "h2+scene:7", "h1+scene:7", "h1+h9+scene:7"} {
		if _, got, err := l.VetoedPair(ctx, sig); err != nil || !got {
			t.Errorf("VetoedPair(%q) = %v, %v; want the pair vetoed", sig, got, err)
		}
	}
	if _, got, err := l.VetoedPair(ctx, "h1+scene:8"); err != nil || got {
		t.Errorf("VetoedPair(h1+scene:8) = %v, %v; want no veto", got, err)
	}
}

// Two scenes holding byte-identical files sign as one token twice. Ruling
// those two apart says nothing about a group that holds the file once.
func TestVetoedPairOfOneTokenTwiceNeedsItTwice(t *testing.T) {
	ctx := context.Background()
	l := newTestLedger(t)
	putVeto(t, l, "h1+h1", "2024-01-01T00:00:00Z", "same bytes, two scenes")

	if _, got, err := l.VetoedPair(ctx, "h1+h2"); err != nil || got {
		t.Errorf("VetoedPair(h1+h2) = %v, %v; want no veto: the group holds h1 once", got, err)
	}
	if _, got, err := l.VetoedPair(ctx, "h1+h1+h2"); err != nil || !got {
		t.Errorf("VetoedPair(h1+h1+h2) = %v, %v; want the pair vetoed", got, err)
	}
}

func TestVetoedPairReportsTheEarliestDecision(t *testing.T) {
	ctx := context.Background()
	l := newTestLedger(t)
	putVeto(t, l, "h2+h3", "2024-02-01T00:00:00Z", "later")
	putVeto(t, l, "h1+h2", "2024-01-01T00:00:00Z", "earlier")

	d, got, err := l.VetoedPair(ctx, "h1+h2+h3")
	if err != nil || !got {
		t.Fatalf("VetoedPair = %v, %v", got, err)
	}
	if d.Key != "h1+h2" {
		t.Errorf("VetoedPair named %q, want the earlier decision h1+h2", d.Key)
	}
}

// The pairs belong to their decision: a confirmation put over a dismissal,
// and a restore, both withdraw them. A positive decision never has any.
func TestDecisionPairsAreWrittenAndRemovedWithTheirDecision(t *testing.T) {
	ctx := context.Background()
	vetoed := func(l *Ledger) bool {
		t.Helper()
		_, got, err := l.VetoedPair(ctx, "h1+h2+h3")
		if err != nil {
			t.Fatalf("VetoedPair: %v", err)
		}
		return got
	}

	t.Run("legacy kind", func(t *testing.T) {
		l := newTestLedger(t)
		if err := l.PutDecision(ctx, Decision{Key: "h1+h2", Kind: "dismiss", DecidedAt: "2024-01-01"}); err != nil {
			t.Fatalf("PutDecision: %v", err)
		}
		if !vetoed(l) {
			t.Error("a `dismiss` decision stored no pairs")
		}
	})
	t.Run("positive decision", func(t *testing.T) {
		l := newTestLedger(t)
		if err := l.PutDecision(ctx, Decision{Key: "h1+h2", Kind: "duplicate", DecidedAt: "2024-01-01"}); err != nil {
			t.Fatalf("PutDecision: %v", err)
		}
		if vetoed(l) {
			t.Error("a `duplicate` decision vetoed a pair")
		}
	})
	t.Run("confirmed over a dismissal", func(t *testing.T) {
		l := newTestLedger(t)
		putVeto(t, l, "h1+h2", "2024-01-01", "")
		if err := l.PutDecision(ctx, Decision{Key: "h1+h2", Kind: "duplicate", DecidedAt: "2024-01-02"}); err != nil {
			t.Fatalf("PutDecision: %v", err)
		}
		if vetoed(l) {
			t.Error("the pairs of a dismissal outlived the confirmation that replaced it")
		}
	})
	t.Run("restored", func(t *testing.T) {
		l := newTestLedger(t)
		putVeto(t, l, "h1+h2", "2024-01-01", "")
		putVeto(t, l, "h1+h2", "2024-01-02", "put twice")
		if err := l.DeleteDecision(ctx, "h1+h2"); err != nil {
			t.Fatalf("DeleteDecision: %v", err)
		}
		if vetoed(l) {
			t.Error("the pairs of a dismissal outlived its restore")
		}
		var n int
		if err := l.DB().QueryRowContext(ctx, `SELECT COUNT(*) FROM decision_pair`).Scan(&n); err != nil {
			t.Fatalf("counting pairs: %v", err)
		}
		if n != 0 {
			t.Errorf("decision_pair holds %d rows after the restore, want 0", n)
		}
	})
}

func TestVetoReason(t *testing.T) {
	cases := []struct {
		d    Decision
		want string
	}{
		{Decision{Key: "h1+h2", Notes: "two takes", Value: "ignored"}, "two takes"},
		{Decision{Key: "h1+h2", Value: "operator call"}, "operator call"},
		{Decision{Key: "h1+h2"}, "no reason recorded"},
	}
	for _, c := range cases {
		got := VetoReason(c.d)
		if !strings.Contains(got, c.want) || !strings.Contains(got, "decision h1+h2") {
			t.Errorf("VetoReason(%+v) = %q, want it to carry %q and the decision's key", c.d, got, c.want)
		}
	}
}

// seedVetoGroups writes the groups DismissVetoedGroups has to tell apart.
func seedVetoGroups(t *testing.T, l *Ledger) {
	t.Helper()
	ctx := context.Background()
	runID, err := l.BeginRun(ctx, "scan", "")
	if err != nil {
		t.Fatalf("BeginRun: %v", err)
	}
	if err := l.ReplaceGroups(ctx, runID, []Group{
		{Signature: "h0+h1+h2", SceneIDs: []string{"10", "11", "12"}, Verdict: VerdictCertain, Reason: "durations agree"},
		{Signature: "h1+h2+h5", SceneIDs: []string{"11", "12", "15"}, Verdict: VerdictQuarantined, Reason: "applied"},
		{Signature: "h1+h2+h6", SceneIDs: []string{"11", "12", "16"}, Verdict: VerdictDismissed, Reason: "its own reason"},
		{Signature: "h1+h7", SceneIDs: []string{"11", "17"}, Verdict: VerdictCertain, Reason: "durations agree"},
	}); err != nil {
		t.Fatalf("ReplaceGroups: %v", err)
	}
	if err := l.SetChoice(ctx, "h0+h1+h2", "10", []string{"11", "12"},
		[]Step{{Rule: "resolution", Outcome: "10 wins", Detail: "1080p vs 720p"}}); err != nil {
		t.Fatalf("SetChoice: %v", err)
	}
}

func TestDismissVetoedGroups(t *testing.T) {
	ctx := context.Background()
	l := newTestLedger(t)
	seedVetoGroups(t, l)
	putVeto(t, l, "h1+h2", "2024-01-01T00:00:00Z", "two takes")

	moved, err := l.DismissVetoedGroups(ctx)
	if err != nil {
		t.Fatalf("DismissVetoedGroups: %v", err)
	}
	if moved != 1 {
		t.Errorf("moved = %d, want 1", moved)
	}

	want := map[string]string{
		"h0+h1+h2": VerdictDismissed,
		"h1+h2+h5": VerdictQuarantined, // apply's, not ours
		"h1+h2+h6": VerdictDismissed,   // already there, reason untouched
		"h1+h7":    VerdictCertain,     // shares one file, not a pair
	}
	for sig, verdict := range want {
		g, found, err := l.GroupBySignature(ctx, sig)
		if err != nil || !found {
			t.Fatalf("GroupBySignature(%s) = %v, %v", sig, found, err)
		}
		if g.Verdict != verdict {
			t.Errorf("%s verdict = %q, want %q", sig, g.Verdict, verdict)
		}
		switch sig {
		case "h0+h1+h2":
			if !strings.Contains(g.Reason, "two takes") || !strings.Contains(g.Reason, "decision h1+h2") {
				t.Errorf("%s reason = %q, want it to name the earlier ruling", sig, g.Reason)
			}
			// The keeper was chosen for a group that is no longer a duplicate.
			if g.Keeper != "" || len(g.Steps) != 0 {
				t.Errorf("%s kept keeper %q and %d step(s) through its dismissal", sig, g.Keeper, len(g.Steps))
			}
		case "h1+h2+h6":
			if g.Reason != "its own reason" {
				t.Errorf("%s reason = %q, want it left alone", sig, g.Reason)
			}
		}
	}

	// Idle the second time.
	if moved, err := l.DismissVetoedGroups(ctx); err != nil || moved != 0 {
		t.Errorf("second DismissVetoedGroups = %d, %v; want 0, nil", moved, err)
	}
}

// legacyDecisions turns l into a ledger from before decision_pair: the
// decisions are there, the table is not, and the version says so.
func legacyDecisions(t *testing.T, l *Ledger, decisions ...Decision) {
	t.Helper()
	ctx := context.Background()
	for _, d := range decisions {
		if _, err := l.DB().ExecContext(ctx,
			`INSERT INTO decision(key, kind, value, decided_at, notes) VALUES(?, ?, ?, ?, ?)`,
			d.Key, d.Kind, d.Value, d.DecidedAt, d.Notes); err != nil {
			t.Fatalf("seeding decision %s: %v", d.Key, err)
		}
	}
	for _, stmt := range []string{
		`DROP TABLE decision_pair`,
		`DELETE FROM schema_version`,
		`INSERT INTO schema_version(version) VALUES(8)`,
	} {
		if _, err := l.DB().ExecContext(ctx, stmt); err != nil {
			t.Fatalf("%s: %v", stmt, err)
		}
	}
}

// The rulings a real ledger already holds have to reach the groups that
// outgrew them — including the one sitting there `certain` with a keeper,
// which `apply` would otherwise be free to act on before the next scan.
func TestOpenMigratesDecisionsIntoPairs(t *testing.T) {
	ctx := context.Background()
	l := newTestLedger(t)
	seedVetoGroups(t, l)
	legacyDecisions(t, l,
		Decision{Key: "h1+h2", Kind: "not_duplicate", DecidedAt: "2024-01-01T00:00:00Z", Notes: "two takes"},
		Decision{Key: "h8+h9+scene:3", Kind: "dismiss", DecidedAt: "2024-01-02T00:00:00Z"},
		Decision{Key: "h1+h7", Kind: "duplicate", DecidedAt: "2024-01-03T00:00:00Z", Notes: "checked"},
		Decision{Key: "h4", Kind: "not_duplicate", DecidedAt: "2024-01-04T00:00:00Z"},
	)

	if err := l.applySchema(ctx); err != nil {
		t.Fatalf("applySchema on an old ledger: %v", err)
	}

	rows, err := l.DB().QueryContext(ctx, `SELECT a || '|' || b || '|' || decision_key FROM decision_pair ORDER BY 1`)
	if err != nil {
		t.Fatalf("reading decision_pair: %v", err)
	}
	var got []string
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			t.Fatalf("scanning decision_pair: %v", err)
		}
		got = append(got, s)
	}
	_ = rows.Close()
	want := []string{
		"h1|h2|h1+h2",
		"h8|h9|h8+h9+scene:3",
		"h8|scene:3|h8+h9+scene:3",
		"h9|scene:3|h8+h9+scene:3",
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("decision_pair = %q, want %q", got, want)
	}

	g, _, err := l.GroupBySignature(ctx, "h0+h1+h2")
	if err != nil {
		t.Fatalf("GroupBySignature: %v", err)
	}
	if g.Verdict != VerdictDismissed || g.Keeper != "" {
		t.Errorf("h0+h1+h2 = %q keeper %q after the migration, want it dismissed with no keeper", g.Verdict, g.Keeper)
	}
	if g, _, _ := l.GroupBySignature(ctx, "h1+h7"); g.Verdict != VerdictCertain {
		t.Errorf("h1+h7 = %q, want the confirmed group left certain", g.Verdict)
	}

	var version int
	if err := l.DB().QueryRowContext(ctx, `SELECT MAX(version) FROM schema_version`).Scan(&version); err != nil {
		t.Fatalf("reading schema_version: %v", err)
	}
	if version != currentSchemaVersion {
		t.Errorf("schema_version = %d, want %d", version, currentSchemaVersion)
	}

	// A one-off: the next Open must not dismiss what the operator has since
	// put back by hand.
	if err := l.UpdateVerdict(ctx, "h0+h1+h2", VerdictConflicted, "put back", nil); err != nil {
		t.Fatalf("UpdateVerdict: %v", err)
	}
	if err := l.applySchema(ctx); err != nil {
		t.Fatalf("applySchema again: %v", err)
	}
	if g, _, _ := l.GroupBySignature(ctx, "h0+h1+h2"); g.Verdict != VerdictConflicted {
		t.Errorf("h0+h1+h2 = %q after a second Open, want it left as it was", g.Verdict)
	}
}

// A ledger with no negative decision has nothing to migrate and no group to
// touch.
func TestOpenMigratesALedgerWithoutDismissals(t *testing.T) {
	ctx := context.Background()
	l := newTestLedger(t)
	seedVetoGroups(t, l)
	legacyDecisions(t, l, Decision{Key: "h1+h2", Kind: "duplicate", DecidedAt: "2024-01-01T00:00:00Z"})

	if err := l.applySchema(ctx); err != nil {
		t.Fatalf("applySchema: %v", err)
	}
	if g, _, _ := l.GroupBySignature(ctx, "h0+h1+h2"); g.Verdict != VerdictCertain {
		t.Errorf("h0+h1+h2 = %q, want it untouched", g.Verdict)
	}
}

// Every read and write of the pairs has to fail loudly: a veto that silently
// reads as "none" is a file quarantined against the operator's word.
func TestDecisionPairFailuresAreReported(t *testing.T) {
	ctx := context.Background()

	t.Run("pair table gone", func(t *testing.T) {
		l := newTestLedger(t)
		if _, err := l.DB().ExecContext(ctx, `DROP TABLE decision_pair`); err != nil {
			t.Fatalf("dropping decision_pair: %v", err)
		}
		if err := l.PutDecision(ctx, Decision{Key: "h1+h2", Kind: "not_duplicate", DecidedAt: "2024-01-01"}); err == nil {
			t.Error("PutDecision should fail without decision_pair")
		}
		if _, ok, _ := l.GetDecision(ctx, "h1+h2"); ok {
			t.Error("PutDecision kept the decision although its pairs could not be stored")
		}
		if err := l.DeleteDecision(ctx, "h1+h2"); err == nil {
			t.Error("DeleteDecision should fail without decision_pair")
		}
		if _, _, err := l.VetoedPair(ctx, "h1+h2+h3"); err == nil {
			t.Error("VetoedPair should fail without decision_pair")
		}
	})

	t.Run("pairs cannot be inserted", func(t *testing.T) {
		l := newTestLedger(t)
		for _, stmt := range []string{
			`DROP TABLE decision_pair`,
			`CREATE TABLE decision_pair (decision_key TEXT)`,
		} {
			if _, err := l.DB().ExecContext(ctx, stmt); err != nil {
				t.Fatalf("%s: %v", stmt, err)
			}
		}
		if err := l.PutDecision(ctx, Decision{Key: "h1+h2", Kind: "not_duplicate", DecidedAt: "2024-01-01"}); err == nil {
			t.Error("PutDecision should fail when a pair cannot be stored")
		}
	})

	t.Run("decision table gone", func(t *testing.T) {
		l := newTestLedger(t)
		if _, err := l.DB().ExecContext(ctx, `DROP TABLE decision`); err != nil {
			t.Fatalf("dropping decision: %v", err)
		}
		if err := l.PutDecision(ctx, Decision{Key: "h1+h2", Kind: "duplicate", DecidedAt: "2024-01-01"}); err == nil {
			t.Error("PutDecision should fail without decision")
		}
		if err := l.DeleteDecision(ctx, "h1+h2"); err == nil {
			t.Error("DeleteDecision should fail without decision")
		}
		if err := l.migrateDecisionPairs(ctx); err == nil {
			t.Error("migrateDecisionPairs should fail without decision")
		}
	})

	t.Run("groups cannot be read", func(t *testing.T) {
		l := newTestLedger(t)
		if _, err := l.DB().ExecContext(ctx, `DROP TABLE candidate_group`); err != nil {
			t.Fatalf("dropping candidate_group: %v", err)
		}
		if _, err := l.DismissVetoedGroups(ctx); err == nil {
			t.Error("DismissVetoedGroups should fail when the groups cannot be read")
		}
	})

	t.Run("migration cannot store a pair", func(t *testing.T) {
		l := newTestLedger(t)
		legacyDecisions(t, l, Decision{Key: "h1+h2", Kind: "not_duplicate", DecidedAt: "2024-01-01"})
		// schema.sql only creates the table when it is missing, so a wrong
		// one survives into the migration.
		if _, err := l.DB().ExecContext(ctx, `CREATE TABLE decision_pair (decision_key TEXT)`); err != nil {
			t.Fatalf("creating a broken decision_pair: %v", err)
		}
		if _, err := l.DB().ExecContext(ctx, `DROP INDEX IF EXISTS idx_decision_pair_key`); err != nil {
			t.Fatalf("dropping the index: %v", err)
		}
		if err := l.applySchema(ctx); err == nil {
			t.Error("applySchema should fail when the pairs cannot be migrated")
		}
	})

	t.Run("migration cannot dismiss", func(t *testing.T) {
		l := newTestLedger(t)
		seedVetoGroups(t, l)
		legacyDecisions(t, l, Decision{Key: "h1+h2", Kind: "not_duplicate", DecidedAt: "2024-01-01"})
		// schema.sql would put a dropped table back, so break what it
		// cannot: the group's own row, made read-only by a trigger.
		if _, err := l.DB().ExecContext(ctx,
			`CREATE TRIGGER no_verdicts BEFORE UPDATE ON candidate_group BEGIN SELECT RAISE(ABORT, 'read-only'); END`); err != nil {
			t.Fatalf("creating the trigger: %v", err)
		}
		if err := l.applySchema(ctx); err == nil {
			t.Error("applySchema should fail when a vetoed group cannot be dismissed")
		}
	})
}
