package evidence

import (
	"context"
	"testing"
	"time"

	"github.com/Anastylosis/Custodian/internal/ledger"
	stash "github.com/Anastylosis/stash-go"
)

type staticGen struct{ groups []Group }

func (s staticGen) Name() string { return "static" }

func (s staticGen) Find(context.Context, *ledger.Ledger) ([]Group, error) { return s.groups, nil }

func onlyVerdict(t *testing.T, l *ledger.Ledger) string {
	t.Helper()
	gs, err := l.Groups(context.Background(), ledger.GroupFilter{})
	if err != nil || len(gs) != 1 {
		t.Fatalf("Groups = %+v, %v, want one", gs, err)
	}
	return gs[0].Verdict
}

// Both scenes carry the same stash-box entry at the same runtime; an extra
// FSS row on one of them, within the trimmed line, is not a second scene.
func TestRunComparesScenesOnTheSourceTheyShare(t *testing.T) {
	ctx := context.Background()
	l := newTestLedger(t)
	sid := stash.StashID{Endpoint: "https://sb", ID: "uuid-1"}
	seedScenes(t, l, []stash.Scene{
		fixtureScene("1", 1800, 1_000_000, "h1", sid),
		fixtureScene("2", 1800, 2_000_000, "h2", sid),
	})
	putCanonical(t, l, "1", "stash-box", "https://sb", 1800)
	putCanonical(t, l, "2", "stash-box", "https://sb", 1800)
	putCanonical(t, l, "1", "fss", "o", 1850)

	if _, err := Run(ctx, l, []Generator{StashIDGenerator{}}, Policy{Tolerance: DefaultTolerance, Trimmed: DefaultTrimmed}); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if v := onlyVerdict(t, l); v != Certain {
		t.Errorf("verdict = %s, want certain", v)
	}
}

// With no source in common, two scenes are compared across sources at the
// trimmed line, not the stricter one for two answers from one source.
func TestScenesAgreeAcrossSourcesAtTheTrimmedLine(t *testing.T) {
	a := []ledger.Canonical{{Source: "stash-box", Origin: "https://sb", Duration: 1800}}
	b := []ledger.Canonical{{Source: "fss", Origin: "o", Duration: 1850}}
	if !scenesAgree(a, b, DefaultTrimmed) {
		t.Error("1800s (stash-box) and 1850s (fss) disagree, want them within the trimmed line")
	}
	b = []ledger.Canonical{{Source: "stash-box", Origin: "https://sb", Duration: 1850}}
	if scenesAgree(a, b, DefaultTrimmed) {
		t.Error("two stash-box entries 1800s and 1850s agree, want them two scenes")
	}
}

// A title or filename group gets the same FSS row on every scene by
// construction. That row cannot settle a group whose copies disagree, nor
// make a `partial` or `mistag` of it; it only promotes a `probable` group
// whose every copy matches it.
func TestCanonicalsOnlyPromoteAGroupWithNoStashIDBehindIt(t *testing.T) {
	for _, tc := range []struct {
		name   string
		b      float64
		before string
	}{
		{"durations disagree", 500, Conflicted},
		{"trimmed", 960, Conflicted},
		{"durations agree", 995, Certain},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			l := newTestLedger(t)
			seedScenes(t, l, []stash.Scene{
				fixtureScene("1", 1000, 1_000_000, "h1"),
				fixtureScene("2", tc.b, 2_000_000, "h2"),
			})
			putCanonical(t, l, "1", "fss", "o", 1000)
			putCanonical(t, l, "2", "fss", "o", 1000)
			gen := staticGen{[]Group{{Signature: "h1+h2", SceneIDs: []string{"1", "2"},
				Evidence: []Evidence{{Generator: "filename", Kind: "filename_match", Detail: "same name"},
					durationSpreadEvidenceFor("filename", 1000, tc.b)}}}}

			if _, err := Run(ctx, l, []Generator{gen}, Policy{Tolerance: DefaultTolerance, Trimmed: DefaultTrimmed}); err != nil {
				t.Fatalf("Run: %v", err)
			}
			if v := onlyVerdict(t, l); v != tc.before {
				t.Fatalf("after scan: verdict = %s, want %s", v, tc.before)
			}
			if _, err := Rejudge(ctx, l, DefaultTrimmed); err != nil {
				t.Fatalf("Rejudge: %v", err)
			}
			if v := onlyVerdict(t, l); v != tc.before {
				t.Errorf("after rejudge: verdict = %s, want %s", v, tc.before)
			}
		})
	}
}

// `groups confirm` is durable: disagreeing canonicals cannot turn a confirmed
// group into a mistag, at scan or at rejudge.
func TestAConfirmedGroupStaysADuplicateOverDisagreeingCanonicals(t *testing.T) {
	ctx := context.Background()
	l := newTestLedger(t)
	sid := stash.StashID{Endpoint: "https://sb", ID: "uuid-1"}
	seedScenes(t, l, []stash.Scene{
		fixtureScene("1", 1800, 1_000_000, "d1", sid),
		fixtureScene("2", 1850, 2_000_000, "d2", sid),
	})
	putCanonical(t, l, "1", "stash-box", "https://sb", 1800)
	putCanonical(t, l, "2", "stash-box", "https://sb", 1850)
	if err := l.PutDecision(ctx, ledger.Decision{Key: "d1+d2", Kind: "duplicate",
		DecidedAt: time.Now().UTC().Format(time.RFC3339), Notes: "re-release"}); err != nil {
		t.Fatalf("PutDecision: %v", err)
	}
	policy := Policy{Tolerance: DefaultTolerance, Trimmed: DefaultTrimmed}

	if _, err := Run(ctx, l, []Generator{StashIDGenerator{}}, policy); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if v := onlyVerdict(t, l); v != Certain {
		t.Fatalf("after scan: verdict = %s, want certain", v)
	}
	if _, err := Rejudge(ctx, l, DefaultTrimmed); err != nil {
		t.Fatalf("Rejudge: %v", err)
	}
	if v := onlyVerdict(t, l); v != Certain {
		t.Errorf("after rejudge: verdict = %s, want certain", v)
	}
}

// A filename group an older build made `certain` on canonicals alone is sent
// back to review by rejudge, keeper and all, without waiting for a scan.
func TestRejudgeSendsAnUncorroboratedCertainGroupBackToReview(t *testing.T) {
	ctx := context.Background()
	l := newTestLedger(t)
	seedGroupWith(t, l, "h1+h2", Certain, []Evidence{{Generator: "filename", Kind: "filename_match", Detail: "same name"}},
		fixtureScene("1", 1000, 1_000_000, "h1"), fixtureScene("2", 960, 2_000_000, "h2"))
	putCanonical(t, l, "1", "fss", "o", 1000)
	putCanonical(t, l, "2", "fss", "o", 1000)
	if err := l.SetChoice(ctx, "h1+h2", "1", []string{"2"}, nil); err != nil {
		t.Fatalf("SetChoice: %v", err)
	}

	if _, err := Rejudge(ctx, l, DefaultTrimmed); err != nil {
		t.Fatalf("Rejudge: %v", err)
	}
	gs, err := l.Groups(ctx, ledger.GroupFilter{})
	if err != nil || len(gs) != 1 {
		t.Fatalf("Groups = %+v, %v", gs, err)
	}
	if gs[0].Verdict != Conflicted || gs[0].Keeper != "" {
		t.Errorf("group = %s keeper %q, want conflicted with no keeper", gs[0].Verdict, gs[0].Keeper)
	}
}

func runScan(t *testing.T, l *ledger.Ledger) {
	t.Helper()
	if _, err := Run(context.Background(), l, []Generator{StashIDGenerator{}}, Policy{Tolerance: DefaultTolerance, Trimmed: DefaultTrimmed}); err != nil {
		t.Fatalf("Run: %v", err)
	}
}

func runRejudge(t *testing.T, l *ledger.Ledger) {
	t.Helper()
	if _, err := Rejudge(context.Background(), l, DefaultTrimmed); err != nil {
		t.Fatalf("Rejudge: %v", err)
	}
}

func confirm(t *testing.T, l *ledger.Ledger, sig string) {
	t.Helper()
	ctx := context.Background()
	if err := l.PutDecision(ctx, ledger.Decision{Key: sig, Kind: "duplicate",
		DecidedAt: time.Now().UTC().Format(time.RFC3339), Notes: "same scene"}); err != nil {
		t.Fatalf("PutDecision: %v", err)
	}
	if err := l.UpdateVerdict(ctx, sig, Certain, "same scene", nil); err != nil {
		t.Fatalf("UpdateVerdict: %v", err)
	}
}

// A confirmation does not let a cut win: with a copy shorter than its own
// canonical beside a complete one the group is partial, and with a longer one
// beside it, review.
func TestAConfirmedGroupWithAShortCopyIsNotCertain(t *testing.T) {
	for _, tc := range []struct {
		name         string
		a, b         float64 // files
		canonA, canB float64
		want         string
	}{
		{"cut beside complete, different entries", 1800, 900, 1800, 1850, ledger.VerdictPartial},
		{"cut beside longer", 6200, 3000, 6000, 6000, Conflicted},
	} {
		t.Run(tc.name, func(t *testing.T) {
			l := newTestLedger(t)
			sid := stash.StashID{Endpoint: "https://sb", ID: "uuid-1"}
			seedScenes(t, l, []stash.Scene{fixtureScene("1", tc.a, 1_000_000, "d1", sid), fixtureScene("2", tc.b, 2_000_000, "d2", sid)})
			putCanonical(t, l, "1", "stash-box", "https://sb", tc.canonA)
			putCanonical(t, l, "2", "stash-box", "https://sb", tc.canB)
			runScan(t, l)
			confirm(t, l, "d1+d2")
			runScan(t, l)
			if v := onlyVerdict(t, l); v != tc.want {
				t.Errorf("after scan: %s, want %s", v, tc.want)
			}
			runRejudge(t, l)
			if v := onlyVerdict(t, l); v != tc.want {
				t.Errorf("after rejudge: %s, want %s", v, tc.want)
			}
		})
	}
}

// A file is held to every runtime its scene has on file: an FSS row a trimmed
// line below the stash-box entry cannot make a 170 s cut a match.
func TestAScenesWorstRowDecidesItsClass(t *testing.T) {
	l := newTestLedger(t)
	sid := stash.StashID{Endpoint: "https://sb", ID: "uuid-1"}
	seedScenes(t, l, []stash.Scene{fixtureScene("1", 1630, 1_000_000, "h1", sid), fixtureScene("2", 1800, 2_000_000, "h2", sid)})
	putCanonical(t, l, "1", "stash-box", "https://sb", 1800)
	putCanonical(t, l, "2", "stash-box", "https://sb", 1800)
	putCanonical(t, l, "1", "fss", "o", 1715)
	runScan(t, l)
	if v := onlyVerdict(t, l); v != ledger.VerdictPartial {
		t.Errorf("verdict = %s, want partial with scene 1 the cut", v)
	}
}

// The hold outlasts the rows: once canon has dropped the keyless answers, the
// next scans still do not call the cut certain, until a confirmation decides.
func TestTheHoldSurvivesCanonDroppingTheRows(t *testing.T) {
	ctx := context.Background()
	l := newTestLedger(t)
	sid := stash.StashID{Endpoint: "https://sb", ID: "uuid-1"}
	seedScenes(t, l, []stash.Scene{fixtureScene("1", 6000, 1_000_000, "h1", sid), fixtureScene("2", 5895, 4_000_000, "h2", sid)})
	putCanonical(t, l, "1", "stash-box", "https://sb", 6000)
	putCanonical(t, l, "2", "stash-box", "https://sb", 6000)
	runScan(t, l)
	if _, err := l.DB().ExecContext(ctx, `UPDATE canonical SET lookup_key = ''`); err != nil {
		t.Fatal(err)
	}
	runScan(t, l)
	if _, err := l.DB().ExecContext(ctx, `DELETE FROM canonical`); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		runScan(t, l)
		if v := onlyVerdict(t, l); v != Conflicted {
			t.Fatalf("scan %d after the rows went: %s, want conflicted", i+1, v)
		}
		runRejudge(t, l)
		if v := onlyVerdict(t, l); v != Conflicted {
			t.Fatalf("rejudge %d after the rows went: %s, want conflicted", i+1, v)
		}
	}
	confirm(t, l, "h1+h2")
	runScan(t, l)
	if v := onlyVerdict(t, l); v != Certain {
		t.Errorf("after confirm and scan: %s, want certain", v)
	}
}

// A stash_id conflict nobody settled stays rejected through rejudge, whatever
// verdict the group was stored at.
func TestRejudgeRejectsAStoredConflictedGroupWithAnUnsettledConflict(t *testing.T) {
	l := newTestLedger(t)
	seedRejectedConflict(t, l, testEndpoint,
		conflictCase{"101", "aaaa1111", 1800, "One Title", "2022-09-24", 18, ""},
		conflictCase{"102", "bbbb2222", 1800, "Another Title", "2024-10-05", 16, ""},
		1800, 1800)
	if _, err := l.DB().Exec(`UPDATE candidate_group SET verdict = 'conflicted'`); err != nil {
		t.Fatal(err)
	}
	runRejudge(t, l)
	if v := onlyVerdict(t, l); v != Rejected {
		t.Errorf("verdict = %s, want rejected", v)
	}
}

// rejudge holds a certain group waiting for a refetch, as scan does.
func TestRejudgeHoldsACertainGroupAwaitingARefetch(t *testing.T) {
	ctx := context.Background()
	l := newTestLedger(t)
	sid := stash.StashID{Endpoint: "https://sb", ID: "uuid-1"}
	seedScenes(t, l, []stash.Scene{fixtureScene("1", 1800, 1_000_000, "h1", sid), fixtureScene("2", 1800, 2_000_000, "h2", sid)})
	runScan(t, l)
	putCanonical(t, l, "1", "stash-box", "https://sb", 1800)
	if _, err := l.DB().ExecContext(ctx, `UPDATE canonical SET lookup_key = ''`); err != nil {
		t.Fatal(err)
	}
	if err := l.SetChoice(ctx, "h1+h2", "1", []string{"2"}, nil); err != nil {
		t.Fatal(err)
	}
	runRejudge(t, l)
	gs, _ := l.Groups(ctx, ledger.GroupFilter{})
	if len(gs) != 1 || gs[0].Verdict != Conflicted || gs[0].Keeper != "" {
		t.Errorf("groups = %+v, want one conflicted with no keeper", gs)
	}
}
