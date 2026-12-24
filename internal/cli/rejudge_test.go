package cli

import (
	"strings"
	"testing"
	"time"

	"github.com/Anastylosis/Custodian/internal/evidence"
)

func TestFormatRejudge(t *testing.T) {
	sum := evidence.RejudgeSummary{
		ToCertain: 3, ToPartial: 2, ToMistag: 1,
		Duration: 12 * time.Millisecond,
		Examples: []evidence.RejudgeExample{
			{Signature: "hash1+hash2", From: "conflicted", To: "certain", Reason: "matches canonical duration"},
			{Signature: "hash3+hash4", From: "conflicted", To: "mistag", Reason: "sources disagree"},
		},
	}
	got := formatRejudge(sum)
	want := "rejudge\n" +
		"  -> certain:  3\n" +
		"  -> partial:  2\n" +
		"  -> mistag:   1\n" +
		"  duration:    12ms\n" +
		"examples:\n" +
		"  hash1+hash2: conflicted -> certain (matches canonical duration)\n" +
		"  hash3+hash4: conflicted -> mistag (sources disagree)\n"
	if got != want {
		t.Errorf("formatRejudge =\n%q\nwant\n%q", got, want)
	}
}

func TestFormatRejudgeZeroOmitsExamples(t *testing.T) {
	got := formatRejudge(evidence.RejudgeSummary{})
	want := "rejudge\n" +
		"  -> certain:  0\n" +
		"  -> partial:  0\n" +
		"  -> mistag:   0\n" +
		"  duration:    0s\n"
	if got != want {
		t.Errorf("formatRejudge(zero) =\n%q\nwant\n%q", got, want)
	}
}

func TestFormatRejudgeReportsUnjudgedGroups(t *testing.T) {
	got := formatRejudge(evidence.RejudgeSummary{Unjudged: 2, Reverted: 1})
	want := "rejudge\n" +
		"  -> certain:  0\n" +
		"  -> partial:  0\n" +
		"  -> mistag:   0\n" +
		"  back to review, canonical runtimes no longer on file: 1\n" +
		"  left alone, a scene has no live primary file or no duration: 2 — run `custodian sync`\n" +
		"  duration:    0s\n"
	if got != want {
		t.Errorf("formatRejudge =\n%q\nwant\n%q", got, want)
	}
}

func TestFormatRejudgeReportsPromotedGroups(t *testing.T) {
	got := formatRejudge(evidence.RejudgeSummary{ToCertain: 2, Promoted: 2})
	if !strings.Contains(got, "  probable -> certain, every copy matches its runtime on file: 2\n") {
		t.Errorf("formatRejudge =\n%s\nwant the promoted line", got)
	}
}
