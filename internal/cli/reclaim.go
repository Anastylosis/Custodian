package cli

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/Anastylosis/Custodian/internal/config"
	"github.com/Anastylosis/Custodian/internal/confirm"
	"github.com/Anastylosis/Custodian/internal/evidence"
	"github.com/Anastylosis/Custodian/internal/ledger"
	"github.com/Anastylosis/Custodian/internal/reclaim"
	"github.com/spf13/cobra"
)

var (
	flagApplyCommit     bool
	flagApplyYes        bool
	flagApplyLimit      int
	flagApplyQuarantine string
	flagApplyBackupDir  string
	flagApplyLedger     string
	flagApplyNoMistag   bool
)

func newApplyCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "apply [signature...]",
		Short: "Quarantine the losers of every planned duplicate group",
		Long: `Acts on what "custodian plan" chose, in the order REBUILD.md §4.4 lays down:

  1. take a verified database backup, and refuse to continue without one
  2. union each loser's metadata onto the keeper (sceneUpdate)
  3. tag every loser, move its file into the quarantine directory, and move
     its subtitles after it

Nothing is deleted. The loser scene stays in Stash carrying the quarantine
tag, so it can be reviewed and rescued from Stash's own UI; "custodian prune"
is what merges and deletes, 30 days later.

A group is put on record as quarantined with its first write, not its last.
One that breaks part-way, or is interrupted, is therefore still found by
"custodian undo", which reverses as much as was done; apply takes it again
after that. A file already inside the quarantine directory is never moved a
second time. Ctrl-C stops the run between writes: the one in flight finishes
and is logged, and the report says what was done.

On Cove the backup is Cove's own, written on the Cove server (Cove has no
download); the report says where. Cove cannot rename a file as it moves it,
so a group with a loser whose name is already taken in the quarantine
directory, or shared with another loser, is skipped with the reason. The
quarantine directory must exist inside one of Cove's library folders.

With signatures (or the prefixes "custodian groups" prints), only those groups
are acted on. Every scene of a mistag group is tagged for review as well,
unless --no-mistag is given.

Dry run by default: the plan above is computed in full — including the exact
mutations that would be sent — and nothing is written anywhere.`,
		RunE: runApply,
	}
	cmd.Flags().BoolVar(&flagApplyCommit, "commit", false, "actually write to Stash and move files")
	cmd.Flags().BoolVar(&flagApplyYes, "yes", false, "skip the interactive YES prompt (still needs --commit)")
	cmd.Flags().IntVar(&flagApplyLimit, "limit", 0, "limit the number of groups acted on (0 = no limit)")
	cmd.Flags().StringVar(&flagApplyQuarantine, "quarantine-dir", "", "where losers' files go, in the server's path notation")
	cmd.Flags().StringVar(&flagApplyBackupDir, "backup-dir", "", "where the verified database backup is written")
	cmd.Flags().StringVar(&flagApplyLedger, "ledger", "", ledgerFlagUsage)
	cmd.Flags().BoolVar(&flagApplyNoMistag, "no-mistag", false, "do not tag the scenes of mistag groups")
	return cmd
}

func runApply(cmd *cobra.Command, args []string) error {
	cfg, l, client, cleanup, err := loadLedgerAndClient(flagApplyLedger)
	if err != nil {
		return err
	}
	defer cleanup()

	ctx := context.Background()
	opts := applyOptions(cfg)
	opts.QuarantineDir = pick(flagApplyQuarantine, opts.QuarantineDir)
	opts.BackupDir = pick(flagApplyBackupDir, opts.BackupDir)
	opts.Commit, opts.Limit, opts.NoMistag = flagApplyCommit, flagApplyLimit, flagApplyNoMistag
	if opts.Only, err = namedGroups(ctx, l, args, opts.NoMistag); err != nil {
		return err
	}

	mover, moverCleanup, err := buildMover(ctx, cfg, client)
	if err != nil {
		return fmt.Errorf("sidecar access: %w", err)
	}
	defer moverCleanup()
	opts.Sidecars = mover

	if flagApplyCommit {
		ok, err := confirmApply(ctx, cmd, l, opts)
		if err != nil {
			return err
		}
		if !ok {
			return nil
		}
	}

	runCtx, release := interruptible(cmd)
	defer release()
	// The keeper check reads the cut marks; bring them up to the runtimes on file.
	if err := evidence.MarkScenes(ctx, l, 0); err != nil {
		return err
	}
	report, err := reclaim.Apply(runCtx, client, l, opts)
	fmt.Fprint(cmd.OutOrStdout(), report.String())
	return err
}

// namedGroups is the groups named on the command line, nil for none named. A
// name apply could do nothing for is an error, not a run that does nothing.
func namedGroups(ctx context.Context, l *ledger.Ledger, args []string, noMistag bool) (map[string]bool, error) {
	if len(args) == 0 {
		return nil, nil
	}
	only := map[string]bool{}
	for _, a := range args {
		g, err := resolveSignature(ctx, l, a)
		if err != nil {
			return nil, err
		}
		if err := refuseSettled(g); err != nil {
			return nil, err
		}
		switch short := shortSignature(g.Signature); {
		case g.Verdict == ledger.VerdictMistag && noMistag:
			return nil, fmt.Errorf("%s is a mistag group: apply would only tag it, and --no-mistag says not to", short)
		case g.Verdict == ledger.VerdictMistag, reclaim.IsMultifileGroup(g):
		case g.Verdict != ledger.VerdictCertain && g.Verdict != ledger.VerdictPartial:
			return nil, fmt.Errorf("%s is %s: `custodian groups confirm` it first, then plan", short, g.Verdict)
		case g.Keeper == "":
			return nil, fmt.Errorf("%s has no keeper: run `custodian plan` first", short)
		}
		only[g.Signature] = true
	}
	return only, nil
}

// applyOptions is a dry run of apply as the config has it.
func applyOptions(cfg *config.Config) reclaim.Options {
	return reclaim.Options{
		QuarantineDir: cfg.Quarantine.Dir, BackupDir: cfg.Quarantine.BackupDir,
		Tag: cfg.Quarantine.Tag, MistagTag: cfg.Quarantine.MistagTag,
	}
}

// confirmApply reads the plan out of the ledger — no Stash calls — so the
// YES gate can say how many groups and how many bytes are at stake.
func confirmApply(ctx context.Context, cmd *cobra.Command, l *ledger.Ledger, opts reclaim.Options) (bool, error) {
	summary := confirm.Summary{Action: "quarantine", Limit: opts.Limit, Server: serverLabel}
	for _, verdict := range []string{ledger.VerdictCertain, ledger.VerdictPartial} {
		groups, err := l.Groups(ctx, ledger.GroupFilter{Verdict: verdict})
		if err != nil {
			return false, err
		}
		for _, g := range groups {
			multifile := reclaim.IsMultifileGroup(g)
			if (!multifile && g.Keeper == "") || (opts.Only != nil && !opts.Only[g.Signature]) {
				continue
			}
			summary.GroupCount++
			summary.SceneCount += multifileSceneCount(g, multifile)
			summary.ReclaimableBytes += g.Reclaimable
		}
	}
	return confirm.PromptYES(cmd.InOrStdin(), cmd.OutOrStdout(), summary, flagApplyYes)
}

// multifileSceneCount is how many "scenes" a group's quarantine touches for
// the YES-prompt summary: every loser scene for a normal group, zero for a
// multifile one — no scene disappears, only files within the one it already
// has (`plan` never sets Keeper on these, so they need the flag rather than
// the usual Keeper check).
func multifileSceneCount(g ledger.Group, multifile bool) int {
	if multifile {
		return 0
	}
	return len(g.SceneIDs) - 1
}

var (
	flagPruneAge        string
	flagPruneCommit     bool
	flagPruneYes        bool
	flagPruneLimit      int
	flagPruneQuarantine string
	flagPruneBackupDir  string
	flagPruneLedger     string
	flagPruneSubmit     bool
)

func newPruneCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "prune",
		Short: "Merge and delete quarantined losers once they are old enough",
		Long: `The only irreversible step, and it runs on nothing that was not first
quarantined and logged. For every group "custodian apply" quarantined more
than --age ago, whose losers still carry the quarantine tag:

  1. take a verified database backup
  2. sceneMerge the losers into the keeper, carrying their play history
  3. deleteFiles their videos from disk

A loser someone un-tagged in Stash has been rescued, and its whole group is
left alone. So is a group apply did not finish, and one holding a file that
is not the one apply logged or that no longer sits inside the quarantine
directory: prune deletes nothing else. Ctrl-C stops the run between groups,
never between a merge and its delete.

Everything that can fail harmlessly is done before the merge, which cannot be
taken back. If the delete after it fails all the same, the losers' files are
left hanging off the keeper inside quarantine and the group stays
quarantined; the next prune finds them there — by the file ids apply logged
and its own logged merge — and deletes them. Dry run by default.

On Cove the backup is Cove's own, written on the Cove server, and the merge
leaves the keeper's metadata as it was (Cove's own merge would add the
losers' tags, the quarantine tag among them).

--submit-fingerprints tells the stash-box the keeper is linked on about every
copy before it is deleted, so that the next person with that file finds the
scene. They go out under the account your media server uses there. Only for a
link whose runtime is known ("custodian canon", "custodian audit --lookup") and
agrees with every copy.`,
		RunE: runPrune,
	}
	cmd.Flags().StringVar(&flagPruneAge, "age", "30d", "how long a quarantine must have sat before it is pruned")
	cmd.Flags().BoolVar(&flagPruneCommit, "commit", false, "actually merge and delete")
	cmd.Flags().BoolVar(&flagPruneYes, "yes", false, "skip the interactive YES prompt (still needs --commit)")
	cmd.Flags().IntVar(&flagPruneLimit, "limit", 0, "limit the number of groups acted on (0 = no limit)")
	cmd.Flags().StringVar(&flagPruneQuarantine, "quarantine-dir", "", "the directory apply quarantined into, in the server's path notation; nothing outside it is deleted")
	cmd.Flags().StringVar(&flagPruneBackupDir, "backup-dir", "", "where the verified database backup is written")
	cmd.Flags().BoolVar(&flagPruneSubmit, "submit-fingerprints", false, "send the copies' fingerprints to the stash-box their scene is linked on, before they are deleted")
	cmd.Flags().StringVar(&flagPruneLedger, "ledger", "", ledgerFlagUsage)
	return cmd
}

func runPrune(cmd *cobra.Command, _ []string) error {
	cfg, l, client, cleanup, err := loadLedgerAndClient(flagPruneLedger)
	if err != nil {
		return err
	}
	defer cleanup()

	age, err := parseAge(flagPruneAge)
	if err != nil {
		return err
	}
	if age == 0 {
		// reclaim treats a zero Age as "unset" and substitutes DefaultAge, so
		// passing it through would make `--age 0` mean the 30-day gate rather
		// than none at all. The smallest non-zero duration says what the flag
		// says: everything already quarantined is old enough.
		age = time.Nanosecond
	}

	ctx := context.Background()
	opts := reclaim.PruneOptions{
		Age:           age,
		QuarantineDir: pick(flagPruneQuarantine, cfg.Quarantine.Dir),
		BackupDir:     pick(flagPruneBackupDir, cfg.Quarantine.BackupDir),
		Tag:           cfg.Quarantine.Tag,
		Commit:        flagPruneCommit,
		Limit:         flagPruneLimit,

		SubmitFingerprints: flagPruneSubmit,
	}

	mover, moverCleanup, err := buildMover(ctx, cfg, client)
	if err != nil {
		return fmt.Errorf("sidecar access: %w", err)
	}
	defer moverCleanup()
	opts.Sidecars = mover
	if flagPruneCommit && !reclaim.CanCheckDisk(client, mover) {
		return reclaim.ErrNoDiskCheck
	}

	if flagPruneCommit {
		ok, err := confirmPrune(ctx, cmd, l, opts)
		if err != nil {
			return err
		}
		if !ok {
			return nil
		}
	}

	runCtx, release := interruptible(cmd)
	defer release()
	if err := evidence.MarkScenes(ctx, l, 0); err != nil {
		return err
	}
	report, err := reclaim.Prune(runCtx, client, l, opts)
	fmt.Fprint(cmd.OutOrStdout(), report.String())
	return err
}

func confirmPrune(ctx context.Context, cmd *cobra.Command, l *ledger.Ledger, opts reclaim.PruneOptions) (bool, error) {
	groups, err := l.Groups(ctx, ledger.GroupFilter{
		Verdict:       ledger.VerdictQuarantined,
		AppliedBefore: time.Now().Add(-opts.Age),
	})
	if err != nil {
		return false, err
	}
	summary := confirm.Summary{Action: "delete quarantined files", GroupCount: len(groups), Limit: opts.Limit, Server: serverLabel}
	for _, g := range groups {
		summary.SceneCount += len(g.SceneIDs) - 1
		summary.ReclaimableBytes += g.Reclaimable
	}
	return confirm.PromptYES(cmd.InOrStdin(), cmd.OutOrStdout(), summary, flagPruneYes)
}

var (
	flagLogLimit  int
	flagLogLedger string
)

func newLogCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "log",
		Short: "Print the mutation log — every write custodian made, newest first",
		Long: `Each row is one write, recorded before it was sent and stamped with its
outcome afterwards, so a run that died mid-way still shows what it was
attempting. A dry run writes nothing here.`,
		RunE: runLog,
	}
	cmd.Flags().IntVar(&flagLogLimit, "limit", 50, "how many entries to print (0 = all)")
	cmd.Flags().StringVar(&flagLogLedger, "ledger", "", ledgerFlagUsage)
	return cmd
}

func runLog(cmd *cobra.Command, _ []string) error {
	_, l, _, cleanup, err := loadLedgerForReading(flagLogLedger)
	if err != nil {
		return err
	}
	defer cleanup()

	entries, err := l.Mutations(context.Background(), flagLogLimit)
	if err != nil {
		return err
	}
	fmt.Fprint(cmd.OutOrStdout(), formatMutations(entries))
	return nil
}

// formatMutations renders the mutation log as the lines `log` prints.
func formatMutations(entries []ledger.Mutation) string {
	if len(entries) == 0 {
		return "(the mutation log is empty — nothing has been written to Stash)\n"
	}
	var b strings.Builder
	for _, m := range entries {
		fmt.Fprintf(&b, "%s  %-8s %-7s %s\n", m.At, m.Kind, outcomeOf(m.OK), m.Target)
		if m.From != "" || m.To != "" {
			fmt.Fprintf(&b, "    %s → %s\n", orDash(m.From), orDash(m.To))
		}
		if m.Note != "" {
			fmt.Fprintf(&b, "    %s\n", m.Note)
		}
	}
	fmt.Fprintf(&b, "\n%d entries\n", len(entries))
	return b.String()
}

func outcomeOf(ok *bool) string {
	switch {
	case ok == nil:
		return "PENDING"
	case *ok:
		return "ok"
	default:
		return "FAILED"
	}
}

func orDash(s string) string {
	if s == "" {
		return "—"
	}
	return s
}

// pick returns the first non-empty of its arguments, so a flag beats config
// and config beats the package default.
func pick(values ...string) string {
	for _, v := range values {
		if v != "" {
			return v
		}
	}
	return ""
}

// parseAge accepts Go durations plus the day and week suffixes a retention
// window is naturally written in: "30d", "6w", "720h".
func parseAge(s string) (time.Duration, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return reclaim.DefaultAge, nil
	}
	for suffix, unit := range map[string]time.Duration{
		"d": 24 * time.Hour,
		"w": 7 * 24 * time.Hour,
	} {
		if !strings.HasSuffix(s, suffix) {
			continue
		}
		n, err := strconv.ParseFloat(strings.TrimSuffix(s, suffix), 64)
		if err != nil {
			return 0, fmt.Errorf("--age %q: %w", s, err)
		}
		return time.Duration(n * float64(unit)), nil
	}
	d, err := time.ParseDuration(s)
	if err != nil {
		return 0, fmt.Errorf("--age %q: want something like 30d, 6w or 720h", s)
	}
	return d, nil
}
