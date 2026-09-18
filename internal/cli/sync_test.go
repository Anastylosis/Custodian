package cli

import (
	"testing"

	"github.com/Anastylosis/Custodian/internal/mirror"
)

// A sync that follows a failed one, and one that is full without having
// been asked, both say so ahead of the counts.
func TestFormatReportExplainsAFailedPredecessorAndAnUnaskedFullSync(t *testing.T) {
	got := formatReport(mirror.Report{
		Kind:           "full",
		PreviousFailed: "run 4 (incremental, started 2026-08-01T00:00:00Z) failed: boom",
		FullReason:     "no sync has completed yet",
		Pages:          1,
	})
	want := "sync (full)\n" +
		"  previous: run 4 (incremental, started 2026-08-01T00:00:00Z) failed: boom — it did not move the high-water mark\n" +
		"  why full: no sync has completed yet\n" +
		"  pages:    1\n" +
		"  scenes:   0\n" +
		"  files:    0\n" +
		"  gone:     0\n" +
		"  duration: 0s\n"
	if got != want {
		t.Errorf("formatReport =\n%q\nwant\n%q", got, want)
	}
}
