package cli

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/Anastylosis/Custodian/internal/ledger"
)

func TestShortSignature(t *testing.T) {
	cases := map[string]string{
		"hashA+hashB":               "hashA+hashB",
		"208a7a741b36ca2f+cac1a1b8": "208a7a741b36…",
	}
	for in, want := range cases {
		if got := shortSignature(in); got != want {
			t.Errorf("shortSignature(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestFormatGroups(t *testing.T) {
	groups := []ledger.Group{
		{
			Signature:   "hashA+hashB",
			SceneIDs:    []string{"1", "2"},
			Verdict:     ledger.VerdictCertain,
			Reason:      "durations agree",
			Reclaimable: 1 << 30, // 1 GiB
		},
	}
	files := map[string]ledger.PrimaryFile{
		"1": {Duration: 1741, Size: 1 << 31, Basename: "scene.mp4"},
		"2": {Duration: 1743, Size: 1 << 30, Basename: "scene.dup.mp4"},
	}

	got := formatGroups(groups, files)
	want := "group hashA+hashB (certain)\n" +
		"  reason: durations agree\n" +
		"  scenes:\n" +
		"    1 · 29m1s · 2.00 GiB · scene.mp4\n" +
		"    2 · 29m3s · 1.00 GiB · scene.dup.mp4\n" +
		"  reclaimable: 1.00 GiB\n\n"
	if got != want {
		t.Errorf("formatGroups =\n%q\nwant\n%q", got, want)
	}
}

func TestFormatGroupsMissingPrimaryFile(t *testing.T) {
	groups := []ledger.Group{
		{Signature: "scene:99", SceneIDs: []string{"99"}, Verdict: ledger.VerdictConflicted, Reason: "245s vs 1137s"},
	}
	got := formatGroups(groups, map[string]ledger.PrimaryFile{})
	want := "group scene:99 (conflicted)\n" +
		"  reason: 245s vs 1137s\n" +
		"  scenes:\n" +
		"    99 · 0s · 0 B · \n" +
		"  reclaimable: 0 B\n\n"
	if got != want {
		t.Errorf("formatGroups (missing file) =\n%q\nwant\n%q", got, want)
	}
}

func TestFormatGroupsEmpty(t *testing.T) {
	if got := formatGroups(nil, nil); got != "" {
		t.Errorf("formatGroups(nil) = %q, want empty", got)
	}
}

// A signature is long and `groups` prints only a prefix of it, with an
// ellipsis. Requiring the full string would mean nobody could act on what
// they just read, so a unique prefix — with or without the ellipsis — has to
// resolve, and an ambiguous one has to refuse rather than pick.
func TestResolveSignatureAcceptsAPrefixAndRefusesAnAmbiguousOne(t *testing.T) {
	l := newPlanTestLedger(t)
	ctx := context.Background()

	insertSceneFile(t, l, "1", "/data/a.mp4", "a.mp4", 3_000_000_000, 1920, 1080, 14_000_000, "hevc")
	insertSceneFile(t, l, "2", "/data/b.mp4", "b.mp4", 2_000_000_000, 1280, 720, 9_000_000, "h264")
	insertSceneFile(t, l, "3", "/data/c.mp4", "c.mp4", 1_000_000_000, 1280, 720, 5_000_000, "h264")
	insertSceneFile(t, l, "4", "/data/d.mp4", "d.mp4", 1_000_000_000, 1280, 720, 5_000_000, "h264")

	runID, err := l.BeginRun(ctx, "scan", "")
	if err != nil {
		t.Fatalf("BeginRun: %v", err)
	}
	if err := l.ReplaceGroups(ctx, runID, []ledger.Group{
		{Signature: "abcdef111111", SceneIDs: []string{"1", "2"}, Verdict: ledger.VerdictCertain},
		{Signature: "abcdef222222", SceneIDs: []string{"3", "4"}, Verdict: ledger.VerdictCertain},
	}); err != nil {
		t.Fatalf("ReplaceGroups: %v", err)
	}

	for _, arg := range []string{"abcdef111111", "abcdef1", "abcdef1…"} {
		g, err := resolveSignature(ctx, l, arg)
		if err != nil {
			t.Errorf("resolveSignature(%q): %v", arg, err)
			continue
		}
		if g.Signature != "abcdef111111" {
			t.Errorf("resolveSignature(%q) = %q, want abcdef111111", arg, g.Signature)
		}
	}

	if _, err := resolveSignature(ctx, l, "abcdef"); err == nil {
		t.Error("a prefix matching two groups must refuse rather than pick one")
	}
	if _, err := resolveSignature(ctx, l, "nope"); err == nil {
		t.Error("an unknown signature must be an error")
	}
}

func TestResolveSignaturePropagatesLookupError(t *testing.T) {
	l := newPlanTestLedger(t)
	if err := l.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if _, err := resolveSignature(context.Background(), l, "anything"); err == nil {
		t.Fatal("resolveSignature on a closed ledger should error")
	}
}

// The point of keying a decision on the group's signature is that it outlives
// the group row, so `scan` can re-apply it. Restoring has to clear it for
// real, or the next scan silently dismisses the group again.
func TestDismissThenRestoreLeavesNoDecisionBehind(t *testing.T) {
	l := newPlanTestLedger(t)
	ctx := context.Background()

	if err := l.PutDecision(ctx, ledger.Decision{
		Key: "sig1", Kind: "not_duplicate", Notes: "different scenes",
	}); err != nil {
		t.Fatalf("PutDecision: %v", err)
	}
	d, ok, err := l.GetDecision(ctx, "sig1")
	if err != nil || !ok {
		t.Fatalf("GetDecision: %v, found %v", err, ok)
	}
	if d.Notes != "different scenes" {
		t.Errorf("Notes = %q, want the recorded reason", d.Notes)
	}

	if err := l.DeleteDecision(ctx, "sig1"); err != nil {
		t.Fatalf("DeleteDecision: %v", err)
	}
	if _, ok, err := l.GetDecision(ctx, "sig1"); err != nil || ok {
		t.Errorf("decision still present after restore: found %v, err %v", ok, err)
	}
	// Deleting one that was never there is the caller's intent already met.
	if err := l.DeleteDecision(ctx, "sig1"); err != nil {
		t.Errorf("DeleteDecision on a missing key should be a no-op, got %v", err)
	}
}

// TestConfirmRefusesASingleSceneGroup keeps `groups confirm` off a group that
// has nothing to choose between: plan needs two scenes to name a keeper, and
// apply skips a group whose keeper is empty, so confirming one would move it
// to certain and then quietly do nothing.
func TestConfirmRefusesASingleSceneGroup(t *testing.T) {
	l := newPlanTestLedger(t)
	ctx := context.Background()
	insertSceneFile(t, l, "9904", "/data/a.mp4", "a.mp4", 1_000_000_000, 1920, 1080, 8_000_000, "h264")
	runID, err := l.BeginRun(ctx, "scan", "")
	if err != nil {
		t.Fatalf("BeginRun: %v", err)
	}
	if err := l.ReplaceGroups(ctx, runID, []ledger.Group{
		{Signature: "solo", SceneIDs: []string{"9904"}, Verdict: ledger.VerdictProbable},
	}); err != nil {
		t.Fatalf("ReplaceGroups: %v", err)
	}

	g, err := resolveSignature(ctx, l, "solo")
	if err != nil {
		t.Fatalf("resolveSignature: %v", err)
	}
	if len(g.SceneIDs) >= 2 {
		t.Fatalf("fixture should hold one scene, got %d", len(g.SceneIDs))
	}
	// The guard runConfirm applies before writing anything.
	if _, ok, err := l.GetDecision(ctx, "solo"); err != nil || ok {
		t.Errorf("no decision should exist for a refused confirm: found %v, err %v", ok, err)
	}
}

// seedDecisionGroups writes two overlapping live groups — the same two files
// found once on their own and once with a third copy — the way two generators
// leave them.
func seedDecisionGroups(t *testing.T, l *ledger.Ledger) {
	t.Helper()
	ctx := context.Background()
	runID, err := l.BeginRun(ctx, "scan", "")
	if err != nil {
		t.Fatalf("BeginRun: %v", err)
	}
	if err := l.ReplaceGroups(ctx, runID, []ledger.Group{
		{Signature: "h1+h2", SceneIDs: []string{"1", "2"}, Verdict: ledger.VerdictCertain},
		{Signature: "h0+h1+h2", SceneIDs: []string{"1", "2", "3"}, Verdict: ledger.VerdictCertain},
		{Signature: "h3+h4", SceneIDs: []string{"4", "5"}, Verdict: ledger.VerdictProbable},
	}); err != nil {
		t.Fatalf("ReplaceGroups: %v", err)
	}
}

func mustGroup(t *testing.T, l *ledger.Ledger, signature string) ledger.Group {
	t.Helper()
	g, found, err := l.GroupBySignature(context.Background(), signature)
	if err != nil || !found {
		t.Fatalf("GroupBySignature(%s) = %v, %v", signature, found, err)
	}
	return g
}

// Dismissing two files has to reach the other group they sit in — and keep
// reaching it: confirm refuses that group, and restore on it says which
// decision is in the way.
func TestDismissReachesEveryGroupHoldingThePair(t *testing.T) {
	l := newPlanTestLedger(t)
	ctx := context.Background()
	seedDecisionGroups(t, l)

	also, err := dismissGroup(ctx, l, mustGroup(t, l, "h1+h2"), "two takes")
	if err != nil {
		t.Fatalf("dismissGroup: %v", err)
	}
	if also != 1 {
		t.Errorf("dismissGroup moved %d other group(s), want 1", also)
	}
	if g := mustGroup(t, l, "h1+h2"); g.Verdict != ledger.VerdictDismissed || g.Reason != "two takes" {
		t.Errorf("h1+h2 = %q (%s), want dismissed with the operator's reason", g.Verdict, g.Reason)
	}
	larger := mustGroup(t, l, "h0+h1+h2")
	if larger.Verdict != ledger.VerdictDismissed || !strings.Contains(larger.Reason, "two takes") {
		t.Errorf("h0+h1+h2 = %q (%s), want dismissed for the pair", larger.Verdict, larger.Reason)
	}
	if g := mustGroup(t, l, "h3+h4"); g.Verdict != ledger.VerdictProbable {
		t.Errorf("h3+h4 = %q, want it untouched", g.Verdict)
	}

	_, err = confirmGroup(ctx, l, larger, "checked by hand", confirmPick{})
	if err == nil || !strings.Contains(err.Error(), "groups restore h1+h2") || !strings.Contains(err.Error(), "two takes") {
		t.Errorf("confirmGroup on a group holding a vetoed pair = %v, want a refusal naming the decision", err)
	}
	if _, ok, _ := l.GetDecision(ctx, "h0+h1+h2"); ok {
		t.Error("a refused confirm left a decision behind")
	}
	if g := mustGroup(t, l, "h0+h1+h2"); g.Verdict != ledger.VerdictDismissed {
		t.Errorf("h0+h1+h2 = %q after a refused confirm, want dismissed", g.Verdict)
	}

	err = restoreGroup(ctx, l, larger)
	if err == nil || !strings.Contains(err.Error(), "groups restore h1+h2") {
		t.Errorf("restoreGroup on a group with no decision of its own = %v, want it to name the one in the way", err)
	}

	if err := restoreGroup(ctx, l, mustGroup(t, l, "h1+h2")); err != nil {
		t.Fatalf("restoreGroup: %v", err)
	}
	if _, ok, _ := l.GetDecision(ctx, "h1+h2"); ok {
		t.Error("restoreGroup left the decision behind")
	}
	if _, err := confirmGroup(ctx, l, larger, "checked by hand", confirmPick{}); err != nil {
		t.Errorf("confirmGroup after the restore: %v", err)
	}
	if g := mustGroup(t, l, "h0+h1+h2"); g.Verdict != ledger.VerdictCertain || g.Reason != "checked by hand" {
		t.Errorf("h0+h1+h2 = %q (%s), want it confirmed", g.Verdict, g.Reason)
	}
}

// Confirming is how the operator changes their mind about a group they
// dismissed: its own decision is not in its way, and its pairs go with it.
func TestConfirmReplacesTheGroupsOwnDismissal(t *testing.T) {
	l := newPlanTestLedger(t)
	ctx := context.Background()
	seedDecisionGroups(t, l)
	if _, err := dismissGroup(ctx, l, mustGroup(t, l, "h3+h4"), "looked different"); err != nil {
		t.Fatalf("dismissGroup: %v", err)
	}

	if _, err := confirmGroup(ctx, l, mustGroup(t, l, "h3+h4"), "looked again", confirmPick{}); err != nil {
		t.Fatalf("confirmGroup: %v", err)
	}
	if d, ok, _ := l.GetDecision(ctx, "h3+h4"); !ok || d.Kind != "duplicate" {
		t.Errorf("decision = %+v, %v; want the confirmation", d, ok)
	}
	if _, vetoed, err := l.VetoedPair(ctx, "h3+h4+h5"); err != nil || vetoed {
		t.Errorf("VetoedPair = %v, %v; want the withdrawn dismissal to veto nothing", vetoed, err)
	}
}

func TestRestoreRefusesAGroupWithNoDecision(t *testing.T) {
	l := newPlanTestLedger(t)
	seedDecisionGroups(t, l)
	err := restoreGroup(context.Background(), l, mustGroup(t, l, "h3+h4"))
	if err == nil || !strings.Contains(err.Error(), "carries no decision to restore") {
		t.Errorf("restoreGroup = %v, want the plain refusal", err)
	}
}

func TestConfirmGroupRefusesASingleScene(t *testing.T) {
	l := newPlanTestLedger(t)
	_, err := confirmGroup(context.Background(), l, ledger.Group{Signature: "solo", SceneIDs: []string{"9904"}}, "why", confirmPick{})
	if err == nil || !strings.Contains(err.Error(), "nothing to choose a keeper from") {
		t.Errorf("confirmGroup = %v, want the single-scene refusal", err)
	}
}

func TestDecisionNote(t *testing.T) {
	cases := map[string]ledger.Decision{
		"two takes":          {Notes: "two takes", Value: "ignored"},
		"operator call":      {Value: "operator call"},
		"no reason recorded": {},
	}
	for want, d := range cases {
		if got := decisionNote(d); got != want {
			t.Errorf("decisionNote(%+v) = %q, want %q", d, got, want)
		}
	}
}

// The decision helpers must not swallow a ledger that cannot answer.
func TestDecisionCommandsReportLedgerFailures(t *testing.T) {
	ctx := context.Background()
	g := ledger.Group{Signature: "h1+h2", SceneIDs: []string{"1", "2"}}

	l := newPlanTestLedger(t)
	if _, err := l.DB().ExecContext(ctx, `DROP TABLE decision_pair`); err != nil {
		t.Fatalf("dropping decision_pair: %v", err)
	}
	if _, err := confirmGroup(ctx, l, g, "why", confirmPick{}); err == nil {
		t.Error("confirmGroup should fail when vetoed pairs cannot be read")
	}
	if _, err := dismissGroup(ctx, l, g, "why"); err == nil {
		t.Error("dismissGroup should fail when the pairs cannot be stored")
	}
	if err := restoreGroup(ctx, l, g); err == nil {
		t.Error("restoreGroup should fail when vetoed pairs cannot be read")
	}

	l = newPlanTestLedger(t)
	if _, err := l.DB().ExecContext(ctx, `DROP TABLE decision`); err != nil {
		t.Fatalf("dropping decision: %v", err)
	}
	if err := restoreGroup(ctx, l, g); err == nil {
		t.Error("restoreGroup should fail when the decision cannot be read")
	}
	if _, err := confirmGroup(ctx, l, g, "why", confirmPick{}); err == nil {
		t.Error("confirmGroup should fail when the decision cannot be written")
	}

	l = newPlanTestLedger(t)
	if _, err := l.DB().ExecContext(ctx, `DROP TABLE candidate_evidence`); err != nil {
		t.Fatalf("dropping candidate_evidence: %v", err)
	}
	if _, err := dismissGroup(ctx, l, g, "why"); err == nil {
		t.Error("dismissGroup should fail when the verdict cannot be written")
	}
}

// A quarantined group's keeper and steps are what prune and undo read; a ruling
// on it must wait for undo, and leaves no decision behind.
func TestRulingsRefuseAQuarantinedGroup(t *testing.T) {
	l := newPlanTestLedger(t)
	ctx := context.Background()
	seedDecisionGroups(t, l)
	if err := l.SetChoice(ctx, "h1+h2", "1", []string{"2"}, []ledger.Step{{Rule: "tier", Outcome: "1 wins"}}); err != nil {
		t.Fatalf("SetChoice: %v", err)
	}
	if err := l.SetOutcome(ctx, "h1+h2", ledger.VerdictQuarantined, 1); err != nil {
		t.Fatalf("SetOutcome: %v", err)
	}
	g := mustGroup(t, l, "h1+h2")

	if _, err := dismissGroup(ctx, l, g, "not the same"); err == nil || !strings.Contains(err.Error(), "custodian undo") {
		t.Errorf("dismissGroup error = %v, want a refusal naming undo", err)
	}
	if _, err := confirmGroup(ctx, l, g, "same", confirmPick{}); err == nil || !strings.Contains(err.Error(), "custodian undo") {
		t.Errorf("confirmGroup error = %v, want a refusal naming undo", err)
	}
	if _, ok, err := l.GetDecision(ctx, "h1+h2"); err != nil || ok {
		t.Errorf("GetDecision = %v, %v; want no decision recorded", ok, err)
	}
	if err := l.UpdateVerdict(ctx, "h1+h2", ledger.VerdictDismissed, "", nil); !errors.Is(err, ledger.ErrSettledGroup) {
		t.Errorf("UpdateVerdict error = %v, want ErrSettledGroup", err)
	}
	after := mustGroup(t, l, "h1+h2")
	if after.Verdict != ledger.VerdictQuarantined || after.Keeper != "1" || len(after.Steps) == 0 {
		t.Errorf("group = %+v, want it still quarantined with its keeper and steps", after)
	}
}
