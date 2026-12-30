package cli

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/Anastylosis/Custodian/internal/config"
	"github.com/Anastylosis/Custodian/internal/confirm"
	"github.com/Anastylosis/Custodian/internal/coveserver"
	"github.com/Anastylosis/Custodian/internal/evidence"
	"github.com/Anastylosis/Custodian/internal/keeper"
	"github.com/Anastylosis/Custodian/internal/server"
	"github.com/spf13/cobra"
)

var (
	flagScanTolerancePct float64
	flagScanToleranceSec float64
	flagScanTrimmedPct   float64
	flagScanTrimmedSec   float64
	flagScanLedger       string
	flagScanGenerators   string
)

// allGenerators is scan's default --generators list, in the order the
// summary reports them.
var allGenerators = []string{"stash_id", "phash", "multifile", "filename", "title_date"}

func newScanCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "scan",
		Short: "Find duplicate-candidate groups from the ledger's signals",
		Long: `Runs every evidence generator against the ledger, judges each group against
the duration tolerance, and replaces the ledger's candidate groups for this run.

A group whose scenes all have a canonical runtime on file (from "custodian
canon") is then judged against it exactly as "custodian rejudge" would —
certain, partial or mistag, under the same trimmed threshold — so a rescan
never hands a clip back to "plan" as a quality contest.

The multifile generator calls a scene's files duplicates only when their
fingerprints say they are the same bytes (md5 where Stash computed it, else
oshash and size). A scene holding files that differ — what a merge leaves
behind — is held as conflicted, counted on its own line, and never planned.

Every generator but phash reads only what "custodian sync" already mirrored.
phash calls Stash's own findDuplicateScenes live — read-only, but it needs a
reachable server; without stash.url configured it is skipped with a note,
and when Stash does not answer the scan stops with nothing changed. On Cove
it runs Cove's duplicate search instead, which never groups past a phash
distance of 16, so a larger scan.phash_distance is refused.`,
		RunE: runScan,
	}
	cmd.Flags().Float64Var(&flagScanTolerancePct, "tolerance-pct", 2, "duration tolerance, percent of the longer duration")
	cmd.Flags().Float64Var(&flagScanToleranceSec, "tolerance-seconds", 120, "duration tolerance, flat seconds cap")
	cmd.Flags().Float64Var(&flagScanTrimmedPct, "trimmed-pct", evidence.DefaultTrimmed.Percent*100, "trimmed tolerance against a canonical runtime, percent of it (as in rejudge)")
	cmd.Flags().Float64Var(&flagScanTrimmedSec, "trimmed-seconds", evidence.DefaultTrimmed.Seconds, "trimmed tolerance against a canonical runtime, flat seconds cap (as in rejudge)")
	cmd.Flags().StringVar(&flagScanLedger, "ledger", "", ledgerFlagUsage)
	cmd.Flags().StringVar(&flagScanGenerators, "generators", strings.Join(allGenerators, ","),
		"comma-separated generators to run: stash_id, phash, multifile, filename, title_date")
	return cmd
}

func runScan(cmd *cobra.Command, _ []string) error {
	cfg, l, client, cleanup, err := loadLedgerAndClient(flagScanLedger)
	if err != nil {
		return err
	}
	defer cleanup()

	policy := evidence.Policy{
		Tolerance:     evidence.Tolerance{Percent: flagScanTolerancePct / 100, Seconds: flagScanToleranceSec},
		Trimmed:       evidence.Trimmed{Percent: flagScanTrimmedPct / 100, Seconds: flagScanTrimmedSec},
		QuarantineDir: cfg.Quarantine.Dir,
	}
	gens, notes := buildGenerators(strings.Split(flagScanGenerators, ","), cfg, client)
	if err := phashDistanceAllowed(cfg, gens); err != nil {
		return err
	}
	if err := phashReachable(context.Background(), gens, client); err != nil {
		return err
	}
	for _, note := range notes {
		fmt.Fprintln(cmd.OutOrStdout(), note)
	}

	summary, err := evidence.Run(context.Background(), l, gens, policy)
	if err != nil {
		return err
	}

	fmt.Fprint(cmd.OutOrStdout(), formatSummary(summary))
	return nil
}

// buildGenerators turns a --generators list into evidence.Generator values.
// phash is skipped (with a note, not an error) when no server URL is
// configured — every other generator only reads the ledger. An unknown name
// is also a note rather than a hard failure, so a typo doesn't blank the run.
func buildGenerators(names []string, cfg *config.Config, client server.Server) ([]evidence.Generator, []string) {
	var gens []evidence.Generator
	var notes []string
	for _, raw := range names {
		name := strings.TrimSpace(raw)
		switch name {
		case "":
			continue
		case "stash_id":
			gens = append(gens, evidence.StashIDGenerator{})
		case "multifile":
			gens = append(gens, evidence.MultifileGenerator{Rules: multifileRules(cfg)})
		case "filename":
			gens = append(gens, evidence.FilenameGenerator{})
		case "title_date":
			gens = append(gens, evidence.TitleDateGenerator{})
		case "phash":
			if _, url := cfg.Server(); url == "" {
				notes = append(notes, "skipping phash: no stash.url configured")
				continue
			}
			gens = append(gens, evidence.PhashGenerator{
				Client:       client,
				Distance:     cfg.Scan.PhashDistance,
				DurationDiff: cfg.Scan.DurationDiffSeconds,
			})
		default:
			notes = append(notes, fmt.Sprintf("skipping unknown generator %q", name))
		}
	}
	return gens, notes
}

// multifileRules are the keeper rules the multifile generator ranks a
// scene's files by: the ones `plan` runs with, plus the configured
// quarantine directory, which lies inside the library root and would
// otherwise pass organize.Filed's "is it under the base dir?" as filed.
func multifileRules(cfg *config.Config) keeper.Rules {
	return keeperRules(cfg)
}

// formatSummary renders an evidence.Summary as the plain-text lines `scan` prints.
func formatSummary(s evidence.Summary) string {
	out := "scan\n"
	if len(s.Generators) > 0 {
		out += "  generators:\n"
		for _, name := range allGenerators {
			gs, ok := s.Generators[name]
			if !ok {
				continue
			}
			out += fmt.Sprintf("    %-10s found %d (new %d, known %d)\n", name, gs.Found, gs.New, gs.Known)
		}
	}
	out += fmt.Sprintf("  certain:     %d (%s)\n", s.Certain, confirm.HumanBytes(s.CertainBytes))
	out += fmt.Sprintf("  conflicted:  %d (%s)\n", s.Conflicted, confirm.HumanBytes(s.ConflictedBytes))
	if s.MultifileMismatch > 0 {
		out += fmt.Sprintf("    of which %d: one scene holding files that are not the same bytes — nothing will be chosen for you; look at them in Stash (`custodian groups --verdict conflicted`)\n", s.MultifileMismatch)
	}
	if s.Partial > 0 {
		out += fmt.Sprintf("  partial:     %d (%s) — by canonical runtime: one copy complete, the rest shorter\n", s.Partial, confirm.HumanBytes(s.PartialBytes))
	}
	if s.Mistag > 0 {
		out += fmt.Sprintf("  mistag:      %d (%s) — by canonical runtime: metadata to fix, nothing to delete\n", s.Mistag, confirm.HumanBytes(s.MistagBytes))
	}
	out += fmt.Sprintf("  probable:    %d (%s) — review only, plan does not choose a keeper yet\n", s.Probable, confirm.HumanBytes(s.ProbableBytes))
	out += fmt.Sprintf("  rejected:    %d (%s)\n", s.Rejected, confirm.HumanBytes(s.RejectedBytes))
	out += fmt.Sprintf("  dismissed:   %d (%s)\n", s.Dismissed, confirm.HumanBytes(s.DismissedBytes))
	if s.VetoDismissed > 0 {
		out += fmt.Sprintf("    of which %d (%s): only because they hold two files an earlier dismissal ruled apart — `custodian groups --verdict dismissed` names the ruling\n",
			s.VetoDismissed, confirm.HumanBytes(s.VetoDismissedBytes))
	}
	if s.Settled > 0 {
		out += fmt.Sprintf("  settled:     %d — already quarantined or reclaimed, left untouched\n", s.Settled)
	}
	out += fmt.Sprintf("  duration:    %s\n", s.Duration.Round(time.Millisecond))
	return out
}

// phashReachable fails the scan when phash cannot reach Stash: a scan
// replaces every group, so skipping it would retire the groups it found.
func phashReachable(ctx context.Context, gens []evidence.Generator, client server.Server) error {
	if client == nil || !slices.ContainsFunc(gens, func(g evidence.Generator) bool { return g.Name() == "phash" }) {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	if _, err := client.ServerVersion(ctx); err != nil {
		name := "Stash"
		if _, ok := client.(*coveserver.Server); ok {
			name = "Cove"
		}
		return fmt.Errorf("phash needs %s, which did not answer (%w) — nothing was changed; try again when it is up", name, err)
	}
	return nil
}

// phashDistanceAllowed refuses a distance Cove's duplicate search would
// silently cap, before the scan replaces any group.
func phashDistanceAllowed(cfg *config.Config, gens []evidence.Generator) error {
	if !cfg.UsesCove() || cfg.Scan.PhashDistance <= coveserver.MaxPhashDistance ||
		!slices.ContainsFunc(gens, func(g evidence.Generator) bool { return g.Name() == "phash" }) {
		return nil
	}
	return fmt.Errorf("scan.phash_distance is %d, but Cove's duplicate search never groups past %d — lower it, or leave phash out with --generators; nothing was changed",
		cfg.Scan.PhashDistance, coveserver.MaxPhashDistance)
}
