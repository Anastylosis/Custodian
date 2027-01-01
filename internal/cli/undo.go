package cli

import (
	"context"
	"fmt"

	"github.com/Anastylosis/Custodian/internal/confirm"
	"github.com/Anastylosis/Custodian/internal/ledger"
	"github.com/Anastylosis/Custodian/internal/reclaim"
	"github.com/Anastylosis/Custodian/internal/refresh"
	"github.com/spf13/cobra"
)

var (
	flagUndoCommit     bool
	flagUndoYes        bool
	flagUndoRun        int64
	flagUndoQuarantine string
	flagUndoBackupDir  string
	flagUndoLedger     string
)

func newUndoCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "undo [signature]",
		Short: "Reverse a quarantined group's apply",
		Long: `Reverses what "custodian apply" did to one group — or, with --run, to every
group one apply invocation quarantined — reading what it wrote from the
mutation log (REBUILD.md §4.4's Reversal paragraph):

  1. remove the quarantine tag from each loser
  2. move each loser's file back to its recorded original path, refusing if
     a different file now occupies it, and move its subtitles with it
  3. restore the keeper's recorded pre-union field values, skipping any
     field someone changed since apply rather than overwriting it

It works from the rows the log holds, so a group apply broke off part-way is
reversed as far as it was done: a loser apply never reached is left alone,
one it tagged and could not move is only untagged. A file goes back to the
earliest place the log shows it came from, and never into the quarantine
directory; if the log knows no other origin the restore is refused.

Only a group in the "quarantined" verdict can be undone — or, named by
signature, a planned group the log shows an older custodian left part-way
without recording it. "custodian prune" has already merged and deleted a
reclaimed one, and its verified backup is the only way back. Ctrl-C stops the
run between writes; running the same undo again finishes it. Dry run by
default.

--run also takes a run of "custodian audit fix", and puts the performers,
studios and links it changed back, except where someone changed them since. And
it takes a run of "custodian refresh": fields go back to what they were unless
someone changed them since, and what the run made is removed if nothing uses it.
Pictures it fetched stay. The next refresh does not do it all again.`,
		Args: cobra.MaximumNArgs(1),
		RunE: runUndo,
	}
	cmd.Flags().BoolVar(&flagUndoCommit, "commit", false, "actually reverse the quarantine")
	cmd.Flags().BoolVar(&flagUndoYes, "yes", false, "skip the interactive YES prompt (still needs --commit)")
	cmd.Flags().Int64Var(&flagUndoRun, "run", 0, "undo everything this run of apply, audit fix or refresh did, instead of naming a signature")
	cmd.Flags().StringVar(&flagUndoQuarantine, "quarantine-dir", "", "the directory apply quarantined into, in the server's path notation; nothing is restored into it")
	cmd.Flags().StringVar(&flagUndoBackupDir, "backup-dir", "",
		"accepted for symmetry with apply/prune; undo takes no backup of its own — it only reverses already-logged, already-backed-up writes")
	cmd.Flags().StringVar(&flagUndoLedger, "ledger", "", ledgerFlagUsage)
	return cmd
}

func runUndo(cmd *cobra.Command, args []string) error {
	var signature string
	if len(args) == 1 {
		signature = args[0]
	}
	if (signature == "") == (flagUndoRun == 0) {
		return fmt.Errorf("undo: pass exactly one of a signature or --run")
	}

	cfg, l, client, cleanup, err := loadLedgerAndClient(flagUndoLedger)
	if err != nil {
		return err
	}
	defer cleanup()

	ctx := context.Background()
	opts := reclaim.UndoOptions{
		Signature: signature, RunID: flagUndoRun, Commit: flagUndoCommit,
		QuarantineDir: pick(flagUndoQuarantine, cfg.Quarantine.Dir),
	}

	if flagUndoRun != 0 {
		run, err := l.RunByID(ctx, flagUndoRun)
		if err != nil {
			return err
		}
		if run != nil && run.Kind == refresh.RunKind {
			return undoRefresh(cmd, client, l, flagUndoRun)
		}
		if run != nil && run.Kind == reclaim.FixRun {
			return runFix(cmd, undoFixAction, flagUndoCommit, flagUndoYes, func(ctx context.Context, o reclaim.FixOptions) (reclaim.FixReport, error) {
				return reclaim.UndoFix(ctx, client, l, flagUndoRun, o)
			})
		}
	}

	mover, moverCleanup, err := buildMover(ctx, cfg, client)
	if err != nil {
		return fmt.Errorf("sidecar access: %w", err)
	}
	defer moverCleanup()
	opts.Sidecars = mover

	if flagUndoCommit {
		ok, err := confirmUndo(ctx, cmd, l, opts)
		if err != nil {
			return err
		}
		if !ok {
			return nil
		}
	}

	runCtx, release := interruptible(cmd)
	defer release()
	report, err := reclaim.Undo(runCtx, client, l, opts)
	fmt.Fprint(cmd.OutOrStdout(), report.String())
	return err
}

// confirmUndo reads the same groups Undo itself will act on — no Stash
// calls — so the YES gate can say how many groups and scenes are at stake.
func confirmUndo(ctx context.Context, cmd *cobra.Command, l *ledger.Ledger, opts reclaim.UndoOptions) (bool, error) {
	groups, err := undoPreviewGroups(ctx, l, opts)
	if err != nil {
		return false, err
	}
	summary := confirm.Summary{Action: "undo the quarantine of", GroupCount: len(groups), Server: serverLabel}
	for _, g := range groups {
		summary.SceneCount += len(g.SceneIDs) - 1
		summary.ReclaimableBytes += g.Reclaimable
	}
	return confirm.PromptYES(cmd.InOrStdin(), cmd.OutOrStdout(), summary, flagUndoYes)
}

func undoPreviewGroups(ctx context.Context, l *ledger.Ledger, opts reclaim.UndoOptions) ([]ledger.Group, error) {
	if opts.Signature != "" {
		g, found, err := l.GroupBySignature(ctx, opts.Signature)
		if err != nil || !found {
			return nil, err
		}
		return []ledger.Group{g}, nil
	}
	return l.GroupsByAppliedRun(ctx, opts.RunID)
}
