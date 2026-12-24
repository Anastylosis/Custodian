package evidence

import (
	"context"
	"strings"
	"testing"

	"github.com/Anastylosis/Custodian/internal/ledger"
	stash "github.com/Anastylosis/stash-go"
)

// probablePair seeds two scenes with no stash_id and a phash generator that
// finds them, so scan leaves them `probable` unless a runtime promotes them.
func probablePair(t *testing.T, l *ledger.Ledger, a, b float64) Generator {
	t.Helper()
	seedScenes(t, l, []stash.Scene{
		fixtureScene("1", a, 1_000_000, "h1"),
		fixtureScene("2", b, 2_000_000, "h2"),
	})
	return staticGen{[]Group{{Signature: "h1+h2", SceneIDs: []string{"1", "2"},
		Evidence: []Evidence{{Generator: "phash", Kind: "phash_match", Detail: "distance 2"},
			durationSpreadEvidenceFor("phash", a, b)}}}}
}

func putFSS(t *testing.T, l *ledger.Ledger, sceneID string, duration float64, matchedBy string) {
	t.Helper()
	if err := l.PutCanonical(context.Background(), ledger.Canonical{
		SceneID: sceneID, Source: "fss", Origin: "o", Duration: duration, MatchedBy: matchedBy,
		LookupKey: ledger.TitleDateKey("", ""), FetchedRun: 1,
	}); err != nil {
		t.Fatalf("PutCanonical: %v", err)
	}
}

func scanWith(t *testing.T, l *ledger.Ledger, gen Generator) {
	t.Helper()
	if _, err := Run(context.Background(), l, []Generator{gen}, Policy{Tolerance: DefaultTolerance, Trimmed: DefaultTrimmed}); err != nil {
		t.Fatalf("Run: %v", err)
	}
}

func TestScanPromotesAProbableGroupEveryCopyOfWhichMatchesItsRuntime(t *testing.T) {
	ctx := context.Background()
	l := newTestLedger(t)
	gen := probablePair(t, l, 1520, 1521)
	putFSS(t, l, "1", 1521, "title, 4 stores agree")
	putFSS(t, l, "2", 1521, "title, 4 stores agree")

	scanWith(t, l, gen)
	g := onlyGroup(t, l)
	if g.Verdict != Certain {
		t.Fatalf("verdict = %s (%s), want certain", g.Verdict, g.Reason)
	}
	want := "every copy matches the runtime on file: fss 1521s (title, 4 stores agree)"
	if g.Reason != want {
		t.Errorf("reason = %q, want %q", g.Reason, want)
	}
	if !strings.Contains(PromotedReason(g), "probable -> certain") {
		t.Errorf("PromotedReason = %q", PromotedReason(g))
	}

	sum, err := Rejudge(ctx, l, DefaultTrimmed)
	if err != nil {
		t.Fatalf("Rejudge: %v", err)
	}
	if sum.ToCertain != 0 || sum.Reverted != 0 {
		t.Errorf("an idle rejudge moved something: %+v", sum)
	}
	if v := onlyVerdict(t, l); v != Certain {
		t.Errorf("after rejudge: %s, want certain", v)
	}
}

func TestRejudgePromotesAndRevertsAProbableGroup(t *testing.T) {
	ctx := context.Background()
	l := newTestLedger(t)
	gen := probablePair(t, l, 1520, 1521)
	scanWith(t, l, gen)
	if v := onlyVerdict(t, l); v != Probable {
		t.Fatalf("after scan without runtimes: %s, want probable", v)
	}

	putFSS(t, l, "1", 1521, "title")
	putFSS(t, l, "2", 1521, "title")
	sum, err := Rejudge(ctx, l, DefaultTrimmed)
	if err != nil {
		t.Fatalf("Rejudge: %v", err)
	}
	if sum.ToCertain != 1 || sum.Promoted != 1 {
		t.Fatalf("summary = %+v, want one promoted", sum)
	}
	if len(sum.Examples) != 1 || !strings.HasPrefix(sum.Examples[0].Reason, "every copy matches") {
		t.Errorf("examples = %+v", sum.Examples)
	}

	if _, err := l.DeleteCanonicals(ctx, "fss", "o", []string{"2"}); err != nil {
		t.Fatalf("DeleteCanonicals: %v", err)
	}
	sum, err = Rejudge(ctx, l, DefaultTrimmed)
	if err != nil {
		t.Fatalf("Rejudge: %v", err)
	}
	g := onlyGroup(t, l)
	if g.Verdict != Probable || g.Reason != probableReason || sum.Reverted != 1 {
		t.Fatalf("after a runtime went away: %s (%s), %+v; want probable again", g.Verdict, g.Reason, sum)
	}
	for _, e := range g.Evidence {
		if e.Generator == "canonical_duration" {
			t.Errorf("canonical row left behind: %+v", e)
		}
	}
}

// What a runtime cannot do for a probable group: anything but promote it
// when every copy matches.
func TestAProbableGroupStaysProbableUnlessEveryCopyMatches(t *testing.T) {
	for _, tc := range []struct {
		name   string
		a, b   float64
		c1, c2 float64
		one    bool
	}{
		{"both copies a cut of the runtime", 1000, 1010, 1200, 1200, false},
		{"one scene has no runtime", 1520, 1521, 1521, 0, true},
		{"the scenes' runtimes disagree", 1520, 1521, 1521, 1800, false},
		{"both longer than the runtime", 1500, 1510, 1300, 1300, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			l := newTestLedger(t)
			gen := probablePair(t, l, tc.a, tc.b)
			putFSS(t, l, "1", tc.c1, "title")
			if !tc.one {
				putFSS(t, l, "2", tc.c2, "title")
			}
			scanWith(t, l, gen)
			if g := onlyGroup(t, l); g.Verdict != Probable {
				t.Fatalf("after scan: %s (%s), want probable", g.Verdict, g.Reason)
			}
			if _, err := Rejudge(ctx, l, DefaultTrimmed); err != nil {
				t.Fatalf("Rejudge: %v", err)
			}
			if g := onlyGroup(t, l); g.Verdict != Probable {
				t.Errorf("after rejudge: %s (%s), want probable", g.Verdict, g.Reason)
			}
		})
	}
}

// A dismissed group is the operator's: no runtime promotes it.
func TestADismissedGroupIsNotPromoted(t *testing.T) {
	ctx := context.Background()
	l := newTestLedger(t)
	gen := probablePair(t, l, 1520, 1521)
	putFSS(t, l, "1", 1521, "title")
	putFSS(t, l, "2", 1521, "title")
	if err := l.PutDecision(ctx, ledger.Decision{Key: "h1+h2", Kind: "not_duplicate", Value: "two angles", DecidedAt: "2026-12-24T00:00:00Z"}); err != nil {
		t.Fatalf("PutDecision: %v", err)
	}
	scanWith(t, l, gen)
	runRejudge(t, l)
	if v := onlyVerdict(t, l); v != Dismissed {
		t.Errorf("verdict = %s, want dismissed", v)
	}
}
