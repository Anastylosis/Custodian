package evidence

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/Anastylosis/Custodian/internal/ledger"
	stash "github.com/Anastylosis/stash-go"
)

func durationEvidence(a, b float64) Evidence {
	return durationSpreadEvidence(a, b)
}

// sharedStashIDEvidence is what puts a group on the certain/conflicted side
// of Judge's switch rather than the probable/conflicted side.
func sharedStashIDEvidence() Evidence {
	return Evidence{Generator: "stash_id", Kind: "shared_stash_id", Detail: "https://sb uuid-1"}
}

func TestPolicyJudgeCertainWhenAllPairsAgree(t *testing.T) {
	g := Group{Evidence: []Evidence{
		sharedStashIDEvidence(),
		durationEvidence(100, 100.5),
	}}
	Policy{Tolerance: DefaultTolerance}.Judge(&g)
	if g.Verdict != Certain {
		t.Errorf("Verdict = %q, want %q", g.Verdict, Certain)
	}
}

func TestPolicyJudgeConflictedNamesTheWorstPair(t *testing.T) {
	g := Group{Evidence: []Evidence{
		sharedStashIDEvidence(),
		durationEvidence(1000, 1010), // agrees: spread 10 <= min(20.2, 120)
		durationEvidence(1000, 200),  // spread 800, violates
		durationEvidence(1010, 200),  // spread 810, violates — the worst
	}}
	Policy{Tolerance: DefaultTolerance}.Judge(&g)
	if g.Verdict != Conflicted {
		t.Fatalf("Verdict = %q, want %q", g.Verdict, Conflicted)
	}
	if g.Reason != "1010s vs 200s" {
		t.Errorf("Reason = %q, want %q", g.Reason, "1010s vs 200s")
	}
}

func TestPolicyJudgeToleranceEdgeAgrees(t *testing.T) {
	// longest=1000, limit=min(2%*1000, 120)=20; spread exactly 20 agrees.
	g := Group{Evidence: []Evidence{sharedStashIDEvidence(), durationEvidence(1000, 980)}}
	Policy{Tolerance: DefaultTolerance}.Judge(&g)
	if g.Verdict != Certain {
		t.Errorf("Verdict = %q, want %q (spread == limit should agree)", g.Verdict, Certain)
	}
}

func TestPolicyJudgeJustOverToleranceConflicts(t *testing.T) {
	g := Group{Evidence: []Evidence{sharedStashIDEvidence(), durationEvidence(1000, 979.9)}}
	Policy{Tolerance: DefaultTolerance}.Judge(&g)
	if g.Verdict != Conflicted {
		t.Errorf("Verdict = %q, want %q (spread just over limit should conflict)", g.Verdict, Conflicted)
	}
}

func TestPolicyJudgeDefaultsToCertainWithNoDurationEvidence(t *testing.T) {
	g := Group{Evidence: []Evidence{
		{Generator: "stash_id", Kind: "shared_stash_id", Detail: "https://sb uuid-1"},
	}}
	Policy{Tolerance: DefaultTolerance}.Judge(&g)
	if g.Verdict != Certain {
		t.Errorf("Verdict = %q, want %q", g.Verdict, Certain)
	}
}

func TestPolicyJudgeIgnoresUnparsableDurationSpread(t *testing.T) {
	g := Group{Evidence: []Evidence{
		sharedStashIDEvidence(),
		{Generator: "stash_id", Kind: "duration_spread", Detail: "garbage"},
	}}
	Policy{Tolerance: DefaultTolerance}.Judge(&g)
	if g.Verdict != Certain {
		t.Errorf("Verdict = %q, want %q for unparsable evidence", g.Verdict, Certain)
	}
}

// --- probable / rejected / multifile — phase 4 additions ---

func TestPolicyJudgeProbableWhenNoStashIDButDurationsAgree(t *testing.T) {
	g := Group{Evidence: []Evidence{
		{Generator: "phash", Kind: "phash_group", Detail: "distance 4"},
		durationSpreadEvidenceFor("phash", 100, 100.5),
	}}
	Policy{Tolerance: DefaultTolerance}.Judge(&g)
	if g.Verdict != Probable {
		t.Errorf("Verdict = %q, want %q", g.Verdict, Probable)
	}
}

func TestPolicyJudgeConflictedWithoutStashIDStaysConflicted(t *testing.T) {
	g := Group{Evidence: []Evidence{
		{Generator: "title_date", Kind: "title_date", Detail: "a scene / 2024-01-01"},
		durationSpreadEvidenceFor("title_date", 1000, 200),
	}}
	Policy{Tolerance: DefaultTolerance}.Judge(&g)
	if g.Verdict != Conflicted {
		t.Errorf("Verdict = %q, want %q", g.Verdict, Conflicted)
	}
}

func TestPolicyJudgeRejectedWinsOverAgreeingDurations(t *testing.T) {
	g := Group{Evidence: []Evidence{
		{Generator: "phash", Kind: "phash_group", Detail: "distance 4"},
		durationSpreadEvidenceFor("phash", 100, 100.5),
		{Generator: "phash", Kind: "stash_id_conflict", Detail: "https://sb a vs b"},
	}}
	Policy{Tolerance: DefaultTolerance}.Judge(&g)
	if g.Verdict != Rejected {
		t.Errorf("Verdict = %q, want %q", g.Verdict, Rejected)
	}
	if g.Reason != "https://sb a vs b" {
		t.Errorf("Reason = %q, want the stash_id_conflict detail", g.Reason)
	}
}

func TestPolicyJudgeRejectedWinsOverSharedStashID(t *testing.T) {
	// Contradictory as constructed (a group cannot really carry both a
	// shared stash_id and a conflicting one), but it pins down the stated
	// precedence: stash_id_conflict wins over everything else.
	g := Group{Evidence: []Evidence{
		sharedStashIDEvidence(),
		{Generator: "phash", Kind: "stash_id_conflict", Detail: "https://sb a vs b"},
	}}
	Policy{Tolerance: DefaultTolerance}.Judge(&g)
	if g.Verdict != Rejected {
		t.Errorf("Verdict = %q, want %q", g.Verdict, Rejected)
	}
}

func TestPolicyJudgeMultifileIsAlwaysCertain(t *testing.T) {
	g := Group{Evidence: []Evidence{
		{Generator: "multifile", Kind: "multifile", Detail: "/a.mp4; /b.mp4", Value: floatPtr(2)},
	}}
	Policy{Tolerance: DefaultTolerance}.Judge(&g)
	if g.Verdict != Certain {
		t.Errorf("Verdict = %q, want %q", g.Verdict, Certain)
	}
}

type failingGenerator struct{}

func (failingGenerator) Name() string { return "failing" }
func (failingGenerator) Find(context.Context, *ledger.Ledger) ([]Group, error) {
	return nil, errors.New("boom")
}

func TestRunPropagatesGeneratorError(t *testing.T) {
	l := newTestLedger(t)
	_, err := Run(context.Background(), l, []Generator{failingGenerator{}}, Policy{Tolerance: DefaultTolerance})
	if err == nil {
		t.Fatal("Run should fail when a generator fails")
	}
}

func TestRunAppliesDismissedDecision(t *testing.T) {
	ctx := context.Background()
	l := newTestLedger(t)
	sid := stash.StashID{Endpoint: "https://sb", ID: "uuid-1"}
	seedScenes(t, l, []stash.Scene{
		fixtureScene("1", 100, 1000, "d1", sid),
		fixtureScene("2", 100, 900, "d2", sid),
	})

	if err := l.PutDecision(ctx, ledger.Decision{
		Key: "d1+d2", Kind: "not_duplicate", Value: "operator call",
		DecidedAt: time.Now().UTC().Format(time.RFC3339), Notes: "confirmed distinct scenes",
	}); err != nil {
		t.Fatalf("PutDecision: %v", err)
	}

	summary, err := Run(ctx, l, []Generator{StashIDGenerator{}}, Policy{Tolerance: DefaultTolerance})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if summary.Dismissed != 1 {
		t.Fatalf("Summary.Dismissed = %d, want 1: %+v", summary.Dismissed, summary)
	}

	groups, err := l.Groups(ctx, ledger.GroupFilter{})
	if err != nil {
		t.Fatalf("Groups: %v", err)
	}
	if len(groups) != 1 {
		t.Fatalf("Groups = %d, want 1", len(groups))
	}
	if groups[0].Verdict != ledger.VerdictDismissed {
		t.Errorf("Verdict = %q, want dismissed", groups[0].Verdict)
	}
	if groups[0].Reason != "confirmed distinct scenes" {
		t.Errorf("Reason = %q, want the decision's notes", groups[0].Reason)
	}
}

func TestRunSummaryAcrossVerdicts(t *testing.T) {
	ctx := context.Background()
	l := newTestLedger(t)
	agreeing := stash.StashID{Endpoint: "https://sb", ID: "agree"}
	conflicting := stash.StashID{Endpoint: "https://sb", ID: "conflict"}
	seedScenes(t, l, []stash.Scene{
		fixtureScene("1", 100, 1000, "a1", agreeing),
		fixtureScene("2", 100.5, 900, "a2", agreeing),
		fixtureScene("3", 1000, 2000, "c1", conflicting),
		fixtureScene("4", 200, 1500, "c2", conflicting),
	})

	summary, err := Run(ctx, l, []Generator{StashIDGenerator{}}, Policy{Tolerance: DefaultTolerance})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if summary.Certain != 1 {
		t.Errorf("Certain = %d, want 1", summary.Certain)
	}
	if summary.Conflicted != 1 {
		t.Errorf("Conflicted = %d, want 1", summary.Conflicted)
	}
	if summary.Dismissed != 0 {
		t.Errorf("Dismissed = %d, want 0", summary.Dismissed)
	}
	if summary.CertainBytes != 900 {
		t.Errorf("CertainBytes = %d, want 900", summary.CertainBytes)
	}
	if summary.ConflictedBytes != 1500 {
		t.Errorf("ConflictedBytes = %d, want 1500", summary.ConflictedBytes)
	}
	if summary.Duration <= 0 {
		t.Errorf("Duration = %v, want > 0", summary.Duration)
	}

	// The run is recorded.
	last, err := l.LastRun(ctx)
	if err != nil {
		t.Fatalf("LastRun: %v", err)
	}
	if last.Kind != "scan" {
		t.Errorf("last run Kind = %q, want scan", last.Kind)
	}
	if !strings.Contains(last.Notes, "certain 1") || !strings.Contains(last.Notes, "conflicted 1") {
		t.Errorf("last run Notes = %q, want counts for certain and conflicted", last.Notes)
	}
}

func TestRunWithNoGeneratorsProducesNoGroups(t *testing.T) {
	ctx := context.Background()
	l := newTestLedger(t)
	summary, err := Run(ctx, l, nil, Policy{Tolerance: DefaultTolerance})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if summary.Certain != 0 || summary.Conflicted != 0 || summary.Dismissed != 0 {
		t.Errorf("summary = %+v, want all zero", summary)
	}
}

// The operator ruled two files not duplicates of each other. A third copy
// arriving is the normal workload, and it changes the group's signature — so
// the ruling, looked up by exact signature only, stopped applying and the
// pair was judged from scratch inside the larger group.
func TestRunKeepsANotDuplicateRulingWhenTheGroupGainsAMember(t *testing.T) {
	ctx := context.Background()
	l := newTestLedger(t)
	sid := stash.StashID{Endpoint: "https://sb", ID: "uuid-1"}
	seedScenes(t, l, []stash.Scene{
		fixtureScene("1", 100, 1000, "d1", sid),
		fixtureScene("2", 100, 900, "d2", sid),
	})
	if err := l.PutDecision(ctx, ledger.Decision{
		Key: "d1+d2", Kind: "not_duplicate",
		DecidedAt: "2024-01-01T00:00:00Z", Notes: "two takes of one scene",
	}); err != nil {
		t.Fatalf("PutDecision: %v", err)
	}

	seedScenes(t, l, []stash.Scene{fixtureScene("3", 100, 800, "d0", sid)})
	summary, err := Run(ctx, l, []Generator{StashIDGenerator{}}, Policy{Tolerance: DefaultTolerance})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if summary.Certain != 0 || summary.Dismissed != 1 {
		t.Fatalf("summary = %+v, want the larger group dismissed, not certain", summary)
	}

	g, found, err := l.GroupBySignature(ctx, "d0+d1+d2")
	if err != nil || !found {
		t.Fatalf("GroupBySignature = %v, %v", found, err)
	}
	if g.Verdict != Dismissed {
		t.Errorf("Verdict = %q, want dismissed", g.Verdict)
	}
	for _, want := range []string{"two takes of one scene", "d1+d2"} {
		if !strings.Contains(g.Reason, want) {
			t.Errorf("Reason = %q, want it to name the earlier ruling (%q)", g.Reason, want)
		}
	}
}

// threeCopies seeds three scenes under one stash_id — the group d0+d1+d2.
func threeCopies(t *testing.T, l *ledger.Ledger) {
	t.Helper()
	sid := stash.StashID{Endpoint: "https://sb", ID: "uuid-1"}
	seedScenes(t, l, []stash.Scene{
		fixtureScene("1", 100, 1000, "d1", sid),
		fixtureScene("2", 100, 900, "d2", sid),
		fixtureScene("3", 100, 800, "d0", sid),
	})
}

func runStashID(t *testing.T, l *ledger.Ledger) Summary {
	t.Helper()
	summary, err := Run(context.Background(), l, []Generator{StashIDGenerator{}}, Policy{Tolerance: DefaultTolerance})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	return summary
}

// A ruling on three files rules every two of them apart, so it also holds
// once one of them has left the library and the other two regroup.
func TestRunKeepsANotDuplicateRulingWhenTheGroupLosesAMember(t *testing.T) {
	ctx := context.Background()
	l := newTestLedger(t)
	sid := stash.StashID{Endpoint: "https://sb", ID: "uuid-1"}
	seedScenes(t, l, []stash.Scene{
		fixtureScene("1", 100, 1000, "d1", sid),
		fixtureScene("2", 100, 900, "d2", sid),
	})
	if err := l.PutDecision(ctx, ledger.Decision{
		Key: "d0+d1+d2", Kind: "not_duplicate", DecidedAt: "2024-01-01T00:00:00Z", Notes: "three takes",
	}); err != nil {
		t.Fatalf("PutDecision: %v", err)
	}

	summary := runStashID(t, l)
	if summary.Certain != 0 || summary.Dismissed != 1 {
		t.Errorf("summary = %+v, want the remaining pair dismissed", summary)
	}
	if summary.VetoDismissed != 1 || summary.VetoDismissedBytes != summary.DismissedBytes {
		t.Errorf("VetoDismissed = %d (%d bytes), want the pair counted as dismissed by the earlier ruling", summary.VetoDismissed, summary.VetoDismissedBytes)
	}
}

// The operator's "no" about two files outranks their "yes" about a group
// that holds them: being wrong that way round deletes nothing.
func TestRunLetsAVetoedPairOutrankAConfirmationOfTheGroup(t *testing.T) {
	ctx := context.Background()
	l := newTestLedger(t)
	threeCopies(t, l)
	for _, d := range []ledger.Decision{
		{Key: "d1+d2", Kind: "not_duplicate", DecidedAt: "2024-01-01T00:00:00Z", Notes: "two takes"},
		{Key: "d0+d1+d2", Kind: "duplicate", DecidedAt: "2024-02-01T00:00:00Z", Notes: "checked by hand"},
	} {
		if err := l.PutDecision(ctx, d); err != nil {
			t.Fatalf("PutDecision: %v", err)
		}
	}

	if summary := runStashID(t, l); summary.Certain != 0 || summary.Dismissed != 1 {
		t.Errorf("summary = %+v, want the group dismissed for its vetoed pair", summary)
	}
}

// `groups restore` on the ruling lifts it everywhere it reached.
func TestRunJudgesTheGroupAgainOnceTheRulingIsRestored(t *testing.T) {
	ctx := context.Background()
	l := newTestLedger(t)
	threeCopies(t, l)
	if err := l.PutDecision(ctx, ledger.Decision{
		Key: "d1+d2", Kind: "not_duplicate", DecidedAt: "2024-01-01T00:00:00Z", Notes: "two takes",
	}); err != nil {
		t.Fatalf("PutDecision: %v", err)
	}
	if summary := runStashID(t, l); summary.Dismissed != 1 {
		t.Fatalf("summary = %+v, want the group dismissed first", summary)
	}

	if err := l.DeleteDecision(ctx, "d1+d2"); err != nil {
		t.Fatalf("DeleteDecision: %v", err)
	}
	if summary := runStashID(t, l); summary.Certain != 1 || summary.Dismissed != 0 {
		t.Errorf("summary = %+v, want the group judged on its evidence again", summary)
	}
}

// A confirmation is about exactly the files it was made on (REBUILD.md
// §4.1): that two copies are one scene says nothing about a third.
func TestRunDoesNotCarryAConfirmationIntoALargerGroup(t *testing.T) {
	ctx := context.Background()
	l := newTestLedger(t)
	sid := stash.StashID{Endpoint: "https://sb", ID: "uuid-1"}
	seedScenes(t, l, []stash.Scene{
		fixtureScene("1", 100, 1000, "d1", sid),
		fixtureScene("2", 4000, 900, "d2", sid),
		fixtureScene("3", 100, 800, "d0", sid),
	})
	if err := l.PutDecision(ctx, ledger.Decision{
		Key: "d1+d2", Kind: "duplicate", DecidedAt: "2024-01-01T00:00:00Z", Notes: "checked by hand",
	}); err != nil {
		t.Fatalf("PutDecision: %v", err)
	}

	if summary := runStashID(t, l); summary.Certain != 0 || summary.Conflicted != 1 {
		t.Errorf("summary = %+v, want the larger group left to its own evidence", summary)
	}
}

// A veto that cannot be read must stop the scan, not read as "none".
func TestRunFailsWhenVetoedPairsCannotBeRead(t *testing.T) {
	ctx := context.Background()
	l := newTestLedger(t)
	threeCopies(t, l)
	if _, err := l.DB().ExecContext(ctx, `DROP TABLE decision_pair`); err != nil {
		t.Fatalf("dropping decision_pair: %v", err)
	}
	if _, err := Run(ctx, l, []Generator{StashIDGenerator{}}, Policy{Tolerance: DefaultTolerance}); err == nil {
		t.Fatal("Run should fail when the vetoed pairs cannot be read")
	}
}

// TestRunAppliesConfirmedDecision is the mirror of the dismissal case: a
// group the generators would leave unsettled must come back as certain once
// the operator has confirmed it, because the decision is keyed on the file
// hashes rather than on anything a single run computed.
func TestRunAppliesConfirmedDecision(t *testing.T) {
	ctx := context.Background()
	l := newTestLedger(t)
	sid := stash.StashID{Endpoint: "https://sb", ID: "uuid-1"}
	// Durations far enough apart that the tolerance leaves this conflicted.
	seedScenes(t, l, []stash.Scene{
		fixtureScene("1", 100, 1000, "d1", sid),
		fixtureScene("2", 4000, 900, "d2", sid),
	})

	before, err := Run(ctx, l, []Generator{StashIDGenerator{}}, Policy{Tolerance: DefaultTolerance})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if before.Certain != 0 {
		t.Fatalf("Summary.Certain = %d before confirming, want 0: %+v", before.Certain, before)
	}

	if err := l.PutDecision(ctx, ledger.Decision{
		Key: "d1+d2", Kind: "duplicate", Value: "operator call",
		DecidedAt: time.Now().UTC().Format(time.RFC3339), Notes: "checked by hand",
	}); err != nil {
		t.Fatalf("PutDecision: %v", err)
	}

	summary, err := Run(ctx, l, []Generator{StashIDGenerator{}}, Policy{Tolerance: DefaultTolerance})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if summary.Certain != 1 {
		t.Fatalf("Summary.Certain = %d, want 1: %+v", summary.Certain, summary)
	}

	groups, err := l.Groups(ctx, ledger.GroupFilter{})
	if err != nil {
		t.Fatalf("Groups: %v", err)
	}
	if len(groups) != 1 {
		t.Fatalf("Groups = %d, want 1", len(groups))
	}
	if groups[0].Verdict != ledger.VerdictCertain {
		t.Errorf("Verdict = %q, want certain", groups[0].Verdict)
	}
	if groups[0].Reason != "checked by hand" {
		t.Errorf("Reason = %q, want the decision's notes", groups[0].Reason)
	}
}

// TestRunIgnoresUnknownDecisionKind keeps applyDecision from turning a
// decision it does not understand into a verdict change.
func TestRunIgnoresUnknownDecisionKind(t *testing.T) {
	ctx := context.Background()
	l := newTestLedger(t)
	sid := stash.StashID{Endpoint: "https://sb", ID: "uuid-1"}
	seedScenes(t, l, []stash.Scene{
		fixtureScene("1", 100, 1000, "d1", sid),
		fixtureScene("2", 100, 900, "d2", sid),
	})
	if err := l.PutDecision(ctx, ledger.Decision{
		Key: "d1+d2", Kind: "something_else", DecidedAt: time.Now().UTC().Format(time.RFC3339),
	}); err != nil {
		t.Fatalf("PutDecision: %v", err)
	}
	summary, err := Run(ctx, l, []Generator{StashIDGenerator{}}, Policy{Tolerance: DefaultTolerance})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if summary.Dismissed != 0 {
		t.Errorf("Summary.Dismissed = %d, want 0 for an unknown decision kind", summary.Dismissed)
	}
}

func TestRunLeavesSettledGroupsOutOfTheSummary(t *testing.T) {
	// The generators find a quarantined group again — moving a loser's file
	// does not change its oshash, so the signature is unchanged. Run must
	// neither rejudge it nor count it as fresh work.
	ctx := context.Background()
	l := newTestLedger(t)
	sid := stash.StashID{Endpoint: "https://sb", ID: "agree"}
	seedScenes(t, l, []stash.Scene{
		fixtureScene("1", 100, 1000, "a1", sid),
		fixtureScene("2", 100.5, 900, "a2", sid),
	})

	if _, err := Run(ctx, l, []Generator{StashIDGenerator{}}, Policy{Tolerance: DefaultTolerance}); err != nil {
		t.Fatalf("first Run: %v", err)
	}
	groups, err := l.Groups(ctx, ledger.GroupFilter{})
	if err != nil {
		t.Fatalf("Groups: %v", err)
	}
	if len(groups) != 1 {
		t.Fatalf("groups = %d, want 1", len(groups))
	}
	runID, err := l.BeginRun(ctx, "apply", "")
	if err != nil {
		t.Fatalf("BeginRun: %v", err)
	}
	if err := l.SetOutcome(ctx, groups[0].Signature, ledger.VerdictQuarantined, runID); err != nil {
		t.Fatalf("SetOutcome: %v", err)
	}

	sum, err := Run(ctx, l, []Generator{StashIDGenerator{}}, Policy{Tolerance: DefaultTolerance})
	if err != nil {
		t.Fatalf("second Run: %v", err)
	}
	if sum.Settled != 1 {
		t.Errorf("Settled = %d, want 1", sum.Settled)
	}
	if sum.Certain != 0 || sum.CertainBytes != 0 {
		t.Errorf("certain = %d (%d bytes), want 0 — the group is already quarantined",
			sum.Certain, sum.CertainBytes)
	}
	after, err := l.Groups(ctx, ledger.GroupFilter{Verdict: ledger.VerdictQuarantined})
	if err != nil {
		t.Fatalf("Groups: %v", err)
	}
	if len(after) != 1 {
		t.Errorf("quarantined groups = %d, want 1 (the rescan overwrote it)", len(after))
	}
}

// scan's min(2%, 120s) and the trimmed min(5%, 90s) cross over past ~75
// minutes: 105s apart at 100 minutes agrees for scan and is a cut scene for
// the canonical. A scan that knew nothing of canonicals wrote the group back
// as `certain`, without the evidence that says which copy is complete, and
// `plan` then chose between them on quality.
func TestRunJudgesAGroupAgainstItsCanonicalsTheWayRejudgeDoes(t *testing.T) {
	ctx := context.Background()
	l := newTestLedger(t)
	sid := stash.StashID{Endpoint: "https://sb", ID: "uuid-1"}
	seedScenes(t, l, []stash.Scene{
		fixtureScene("1", 6000, 1_000_000, "h1", sid),
		fixtureScene("2", 5895, 4_000_000, "h2", sid),
	})
	putCanonical(t, l, "1", "stash-box", "https://sb", 6000)
	putCanonical(t, l, "2", "stash-box", "https://sb", 6000)
	policy := Policy{Tolerance: DefaultTolerance, Trimmed: DefaultTrimmed}

	for pass := 1; pass <= 2; pass++ {
		summary, err := Run(ctx, l, []Generator{StashIDGenerator{}}, policy)
		if err != nil {
			t.Fatalf("Run %d: %v", pass, err)
		}
		if summary.Partial != 1 || summary.Certain != 0 {
			t.Fatalf("Run %d summary = %+v, want the group partial, not certain", pass, summary)
		}
		if summary.PartialBytes != 1_000_000 {
			t.Errorf("Run %d PartialBytes = %d, want 1000000", pass, summary.PartialBytes)
		}
		groups, err := l.Groups(ctx, ledger.GroupFilter{})
		if err != nil {
			t.Fatalf("Groups: %v", err)
		}
		if len(groups) != 1 || groups[0].Verdict != ledger.VerdictPartial {
			t.Fatalf("Run %d groups = %+v, want one partial", pass, groups)
		}
		if got := CompleteSceneIDs(groups[0]); len(got) != 1 || got[0] != "1" {
			t.Errorf("Run %d CompleteSceneIDs = %v, want [1]", pass, got)
		}
		if !hasEvidenceKind(&groups[0], "shared_stash_id") {
			t.Errorf("Run %d lost the generator's own evidence: %+v", pass, groups[0].Evidence)
		}

		// scan and rejudge are the same judgement, so neither undoes the other.
		sum, err := Rejudge(ctx, l, DefaultTrimmed)
		if err != nil {
			t.Fatalf("Rejudge %d: %v", pass, err)
		}
		if sum.ToCertain+sum.ToPartial+sum.ToMistag+sum.Reverted != 0 {
			t.Errorf("Rejudge %d after scan moved something: %+v", pass, sum)
		}
	}

	last, err := l.LastRun(ctx)
	if err != nil {
		t.Fatalf("LastRun: %v", err)
	}
	if !strings.Contains(last.Notes, "partial 1") {
		t.Errorf("last run Notes = %q, want the partial counted", last.Notes)
	}
}

// Keyless canonicals must not let scan turn a partial group certain.
func TestRunSendsAGroupWhoseCanonicalsStoppedCountingToReview(t *testing.T) {
	for _, rejudgeFirst := range []bool{false, true} {
		t.Run(fmt.Sprintf("rejudge first %v", rejudgeFirst), func(t *testing.T) {
			ctx := context.Background()
			l := newTestLedger(t)
			sid := stash.StashID{Endpoint: "https://sb", ID: "uuid-1"}
			seedScenes(t, l, []stash.Scene{
				fixtureScene("1", 6000, 1_000_000, "h1", sid),
				fixtureScene("2", 5895, 4_000_000, "h2", sid),
			})
			putCanonical(t, l, "1", "stash-box", "https://sb", 6000)
			putCanonical(t, l, "2", "stash-box", "https://sb", 6000)
			policy := Policy{Tolerance: DefaultTolerance, Trimmed: DefaultTrimmed}
			if _, err := Run(ctx, l, []Generator{StashIDGenerator{}}, policy); err != nil {
				t.Fatalf("Run: %v", err)
			}

			if _, err := l.DB().ExecContext(ctx, `UPDATE canonical SET lookup_key = ''`); err != nil {
				t.Fatalf("blanking lookup keys: %v", err)
			}
			if rejudgeFirst {
				if _, err := Rejudge(ctx, l, DefaultTrimmed); err != nil {
					t.Fatalf("Rejudge: %v", err)
				}
			}
			summary, err := Run(ctx, l, []Generator{StashIDGenerator{}}, policy)
			if err != nil {
				t.Fatalf("Run after upgrade: %v", err)
			}
			if summary.Certain != 0 || summary.Conflicted != 1 {
				t.Fatalf("summary = %+v, want the group conflicted, not certain", summary)
			}
			groups, err := l.Groups(ctx, ledger.GroupFilter{})
			if err != nil || len(groups) != 1 {
				t.Fatalf("Groups = %+v, %v", groups, err)
			}
			if !strings.Contains(groups[0].Reason, "custodian canon") {
				t.Errorf("reason = %q, want it to point at canon", groups[0].Reason)
			}
		})
	}
}

// A scan that finds the plan's evidence unchanged keeps the plan.
func TestRunKeepsAPartialGroupsPlanAcrossAnIdleRescan(t *testing.T) {
	ctx := context.Background()
	l := newTestLedger(t)
	sid := stash.StashID{Endpoint: "https://sb", ID: "uuid-1"}
	seedScenes(t, l, []stash.Scene{
		fixtureScene("1", 6000, 1_000_000, "h1", sid),
		fixtureScene("2", 245, 4_000_000, "h2", sid),
	})
	putCanonical(t, l, "1", "stash-box", "https://sb", 6000)
	putCanonical(t, l, "2", "stash-box", "https://sb", 6000)
	policy := Policy{Tolerance: DefaultTolerance}

	if _, err := Run(ctx, l, []Generator{StashIDGenerator{}}, policy); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if err := l.SetChoice(ctx, "h1+h2", "1", []string{"2"}, []Step{{Rule: "completeness", Outcome: "eligible: 1"}}); err != nil {
		t.Fatalf("SetChoice: %v", err)
	}
	if _, err := Run(ctx, l, []Generator{StashIDGenerator{}}, policy); err != nil {
		t.Fatalf("Run again: %v", err)
	}
	groups, err := l.Groups(ctx, ledger.GroupFilter{Verdict: ledger.VerdictPartial})
	if err != nil || len(groups) != 1 {
		t.Fatalf("partial groups = %+v, %v, want one", groups, err)
	}
	if groups[0].Keeper != "1" {
		t.Errorf("Keeper = %q, want 1: nothing about the group changed", groups[0].Keeper)
	}
}

// The operator's word still outranks the generators, and a dismissed or
// review-only group is not the canonical judgement's to move.
func TestRunLeavesDismissedAndProbableGroupsToTheirOwnVerdict(t *testing.T) {
	ctx := context.Background()
	l := newTestLedger(t)
	sid := stash.StashID{Endpoint: "https://sb", ID: "uuid-1"}
	seedScenes(t, l, []stash.Scene{
		fixtureScene("1", 6000, 1_000_000, "h1", sid),
		fixtureScene("2", 245, 4_000_000, "h2", sid),
	})
	putCanonical(t, l, "1", "stash-box", "https://sb", 6000)
	putCanonical(t, l, "2", "stash-box", "https://sb", 6000)
	if err := l.PutDecision(ctx, ledger.Decision{
		Key: "h1+h2", Kind: "not_duplicate", DecidedAt: time.Now().UTC().Format(time.RFC3339), Notes: "different scenes",
	}); err != nil {
		t.Fatalf("PutDecision: %v", err)
	}

	summary, err := Run(ctx, l, []Generator{StashIDGenerator{}}, Policy{Tolerance: DefaultTolerance})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if summary.Dismissed != 1 || summary.Partial != 0 {
		t.Errorf("summary = %+v, want the dismissal to stand", summary)
	}
}

func TestRunCountsAMistagFromTheCanonicalJudgement(t *testing.T) {
	ctx := context.Background()
	l := newTestLedger(t)
	sid := stash.StashID{Endpoint: "https://sb", ID: "uuid-1"}
	seedScenes(t, l, []stash.Scene{
		fixtureScene("1", 1400, 1_000_000, "h1", sid),
		fixtureScene("2", 1400, 900_000, "h2", sid),
	})
	putCanonical(t, l, "1", "stash-box", "https://sb", 1000)
	putCanonical(t, l, "2", "stash-box", "https://sb", 1000)

	summary, err := Run(ctx, l, []Generator{StashIDGenerator{}}, Policy{Tolerance: DefaultTolerance})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if summary.Mistag != 1 || summary.MistagBytes != 900_000 || summary.Certain != 0 {
		t.Errorf("summary = %+v, want one mistag: both copies run longer than the entry says", summary)
	}
}

func TestRunFailsWhenTheCanonicalsCannotBeRead(t *testing.T) {
	ctx := context.Background()
	l := newTestLedger(t)
	sid := stash.StashID{Endpoint: "https://sb", ID: "uuid-1"}
	seedScenes(t, l, []stash.Scene{
		fixtureScene("1", 100, 1000, "h1", sid),
		fixtureScene("2", 100, 900, "h2", sid),
	})
	if _, err := l.DB().ExecContext(ctx, `DROP TABLE canonical`); err != nil {
		t.Fatalf("dropping canonical: %v", err)
	}
	if _, err := Run(ctx, l, []Generator{StashIDGenerator{}}, Policy{Tolerance: DefaultTolerance}); err == nil {
		t.Fatal("Run should fail when the canonical table cannot be read")
	}
}

// scan shares the judgement, so it cannot call two scenes with different
// canonical runtimes `certain` either.
func TestRunDoesNotCallScenesWithDifferentCanonicalsCertain(t *testing.T) {
	ctx := context.Background()
	l := newTestLedger(t)
	sid := stash.StashID{Endpoint: "https://sb", ID: "uuid-1"}
	seedScenes(t, l, []stash.Scene{
		fixtureScene("1", 600, 1_000_000, "h1", sid),
		fixtureScene("2", 1200, 900_000, "h2", sid),
	})
	putCanonical(t, l, "1", "fss", "catalogue", 600)
	putCanonical(t, l, "2", "fss", "catalogue", 1200)

	summary, err := Run(ctx, l, []Generator{StashIDGenerator{}}, Policy{Tolerance: DefaultTolerance})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if summary.Certain != 0 || summary.Partial != 0 || summary.Mistag != 1 {
		t.Errorf("summary = %+v, want one mistag", summary)
	}
}
