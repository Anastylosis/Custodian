package cli

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/Anastylosis/Custodian/internal/evidence"
	"github.com/spf13/cobra"
)

var (
	flagRejudgeTrimmedPct float64
	flagRejudgeTrimmedSec float64
	flagRejudgeLedger     string
)

func newRejudgeCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "rejudge",
		Short: "Re-classify groups against their canonical runtimes",
		Long: `Runs evidence.Rejudge over every live group a canonical runtime can speak
to — "conflicted", "certain" and "rejected", and the "partial" and "mistag"
an earlier judgement left — that now has a canonical duration for all of its
scenes (fetched by "custodian canon"): all scenes matching moves a group to
certain, one matching and the rest shorter moves it to partial, and any scene
longer than canonical — or sources disagreeing on it — moves it to mistag.
Before any of that the scenes' canonical runtimes must agree with each other,
within min(2%, 120s): scenes whose authorities give them different runtimes
are different scenes, and the group is a mistag naming both.

"custodian scan" makes the same judgement with the canonicals it finds on
file; rejudge is how runtimes fetched since, or a different threshold, reach
the groups without a rescan. A "partial" or "mistag" whose canonical runtimes
no longer count — a stash_id corrected in Stash, an answer withdrawn — goes
back to "conflicted" (or "rejected") for review rather than staying plannable.

A "rejected" group is only reconsidered when the stash-box's own answers show
its two entries are one scene: runtimes that agree, titles that are not
numbered as different scenes of one release ("Scene #03"/"#04", "Pt. 2"/"Pt.
3", "Part II"/"Part III", "S01E02"/"S01E03", "Some Title 2"/"Some Title 3"),
and something that positively ties the entries together — equivalent titles,
or the same release date on both entries and the same studio on both scenes.
Agreeing runtimes alone settle nothing. Where the scenes disagree on several
endpoints, every one must settle or the rejection stands; "custodian groups
confirm" is for the pair you know to be one scene. The group then names the
entry that reads as the original — the earliest release date, or where the
dates tie the entry carrying more metadata.

A group with a scene whose primary file is gone from the ledger, or carries
no duration, is left exactly as it was and counted: there is nothing to hold
against the canonical runtime, and a missing file is not a short one.

Read-only against Stash — rejudge only reads and writes the ledger.`,
		RunE: runRejudge,
	}
	cmd.Flags().Float64Var(&flagRejudgeTrimmedPct, "trimmed-pct", evidence.DefaultTrimmed.Percent*100, "trimmed tolerance, percent of the canonical duration")
	cmd.Flags().Float64Var(&flagRejudgeTrimmedSec, "trimmed-seconds", evidence.DefaultTrimmed.Seconds, "trimmed tolerance, flat seconds cap")
	cmd.Flags().StringVar(&flagRejudgeLedger, "ledger", "", ledgerFlagUsage)
	return cmd
}

func runRejudge(cmd *cobra.Command, _ []string) error {
	_, l, _, cleanup, err := loadLedgerAndClient(flagRejudgeLedger)
	if err != nil {
		return err
	}
	defer cleanup()

	trimmed := evidence.Trimmed{Percent: flagRejudgeTrimmedPct / 100, Seconds: flagRejudgeTrimmedSec}
	sum, err := evidence.Rejudge(context.Background(), l, trimmed)
	if err != nil {
		return err
	}

	fmt.Fprint(cmd.OutOrStdout(), formatRejudge(sum))
	return nil
}

// formatRejudge renders an evidence.RejudgeSummary as the plain-text lines
// `rejudge` prints: from->to counts, then a few examples.
func formatRejudge(s evidence.RejudgeSummary) string {
	var b strings.Builder
	b.WriteString("rejudge\n")
	fmt.Fprintf(&b, "  -> certain:  %d\n", s.ToCertain)
	fmt.Fprintf(&b, "  -> partial:  %d\n", s.ToPartial)
	fmt.Fprintf(&b, "  -> mistag:   %d\n", s.ToMistag)
	if s.Promoted > 0 {
		fmt.Fprintf(&b, "  probable -> certain, every copy matches its runtime on file: %d\n", s.Promoted)
	}
	if s.Resolved > 0 {
		fmt.Fprintf(&b, "  conflicts settled by the stash-box: %d\n", s.Resolved)
	}
	if s.Reverted > 0 {
		fmt.Fprintf(&b, "  back to review, canonical runtimes no longer on file: %d\n", s.Reverted)
	}
	if s.Unjudged > 0 {
		fmt.Fprintf(&b, "  left alone, a scene has no live primary file or no duration: %d — run `custodian sync`\n", s.Unjudged)
	}
	fmt.Fprintf(&b, "  duration:    %s\n", s.Duration.Round(time.Millisecond))

	if len(s.Examples) > 0 {
		b.WriteString("examples:\n")
		for _, e := range s.Examples {
			fmt.Fprintf(&b, "  %s: %s -> %s (%s)\n", shortSignature(e.Signature), e.From, e.To, e.Reason)
		}
	}
	return b.String()
}
