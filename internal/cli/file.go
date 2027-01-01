package cli

import (
	"context"
	"fmt"
	"io"
	"os"

	"github.com/Anastylosis/Custodian/internal/config"
	"github.com/Anastylosis/Custodian/internal/confirm"
	"github.com/Anastylosis/Custodian/internal/ledger"
	"github.com/Anastylosis/Custodian/internal/organize"
	"github.com/Anastylosis/Custodian/internal/server"
	"github.com/Anastylosis/Custodian/internal/sidecar"
	"github.com/spf13/cobra"
)

var (
	flagFileCommit bool
	flagFileYes    bool
	flagFileForget []string
	flagFileLimit  int
	flagFileLedger string
)

func newFileCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "file",
		Short: "Move and rename files to match the organize template",
		Long: `Computes an ideal path for every live scene in the ledger from a
configurable template and the server's metadata (performer, studio, title,
date, resolution), and reports what would move. Video moves go through the
server's own file move and are logged to the ledger's mutation log; sidecar
files (subtitles, and anything else sharing a video's stem) travel with
their video, since the server's move does not carry them.

Cove cannot rename a file or make a folder itself. With sidecars.access set
to local or ssh, custodian renames the files on the library's disk and has
Cove follow each one. Without, a move that would rename the file or needs a
new folder is reported as not possible, and left where it is.

Scenes that are the losing side of a quarantined or partial duplicate
group are left alone — they are about to leave the library.

Dry-run default, --commit required, interactive YES prompt on commit.`,
		RunE: runFile,
	}
	cmd.Flags().BoolVar(&flagFileCommit, "commit", false, "actually move files (default is dry-run)")
	cmd.Flags().BoolVar(&flagFileYes, "yes", false, "bypass the interactive YES prompt")
	cmd.Flags().StringArrayVar(&flagFileForget, "forget-pending", nil, "a pending subtitle's path (as the note names it) to stop tracking, with --commit; repeatable")
	cmd.Flags().IntVar(&flagFileLimit, "limit", 0, "limit how many scenes are considered (0 = no limit)")
	cmd.Flags().StringVar(&flagFileLedger, "ledger", "", ledgerFlagUsage)
	return cmd
}

func runFile(cmd *cobra.Command, _ []string) error {
	cfg, l, client, cleanup, err := loadLedgerAndClient(flagFileLedger)
	if err != nil {
		return err
	}
	defer cleanup()

	ctx := context.Background()
	out := cmd.OutOrStdout()

	if len(flagFileForget) > 0 {
		return forgetPending(ctx, out, l, flagFileForget)
	}

	result, err := scanFiles(ctx, l, cfg, client, flagFileLimit)
	if err != nil {
		return err
	}
	if err := organize.PrintReport(out, result); err != nil {
		return err
	}

	const doctorHint = "%w\n\nRun `custodian doctor` to diagnose, or set sidecars.enabled: false"

	// Lazy: whether there is anything to move is not known yet, and a run
	// with nothing to move has no business needing the NAS. A setting that
	// cannot be acted on is still refused here, before anything else.
	mover, moverCleanup, err := buildMover(ctx, cfg, client, sidecar.Lazy())
	if err != nil {
		return fmt.Errorf(doctorHint, err)
	}
	defer moverCleanup()

	plan := organize.BuildApplyPlan(result.Entries)
	total := len(plan.Moves) + len(plan.Renames)
	if total > 0 && mover != nil {
		// Now there is work, so the backend has to be there — for the dry run
		// too, which would otherwise preview a note per video in place of the
		// one error that explains them all.
		if err := mover.Connect(ctx); err != nil {
			return fmt.Errorf(doctorHint, err)
		}
		n, notes := organize.PreviewSidecars(ctx, plan, mover, l)
		fmt.Fprintf(out, "\nSidecars to move: %d  (via %s)\n", n, mover.Describe())
		for _, note := range notes {
			fmt.Fprintf(out, "  ⚠ %s\n", note)
		}
	}

	pending, err := l.PendingSidecars(ctx)
	if err != nil {
		return err
	}
	gone, err := l.PendingSidecarsOfGoneFiles(ctx)
	if err != nil {
		return err
	}
	if len(pending) > 0 && mover != nil {
		if err := mover.Connect(ctx); err != nil {
			return fmt.Errorf(doctorHint, err)
		}
	}
	if !flagFileCommit {
		if len(pending) > 0 && mover != nil {
			rep, _ := organize.RetryPending(ctx, l, mover, false, 0)
			fmt.Fprintf(out, "\nPending subtitles: %d\n", len(pending))
			for _, note := range rep.SidecarNotes {
				fmt.Fprintf(out, "  %s\n", note)
			}
		}
		for _, g := range gone {
			fmt.Fprintf(out, "  %s: its file is no longer in the library; --commit stops tracking it\n", g.Src)
		}
		if total > 0 || len(pending) > 0 || len(gone) > 0 {
			how := "via " + serverName(cfg)
			if followsDisk(cfg, client) != nil {
				how = "on the library's disk; " + serverName(cfg) + " is told after each one"
			}
			fmt.Fprintf(out, "\nDry run. Re-run with --commit to move these %s.\n", how)
		}
		return nil
	}
	if total == 0 {
		// Ask only when something can be done: rows waiting on their folder
		// are reported, not prompted for.
		dry, err := organize.RetryPending(ctx, l, mover, false, 0)
		if err != nil {
			return err
		}
		n := dry.Actionable()
		if n == 0 {
			for _, note := range dry.SidecarNotes {
				fmt.Fprintf(out, "  %s\n", note)
			}
			return nil
		}
		ok, err := confirm.PromptYES(os.Stdin, out, confirm.Summary{
			Server: serverLabel,
			Action: "settle subtitles left behind", GroupCount: n, SceneCount: n,
		}, flagFileYes)
		if err != nil || !ok {
			return err
		}
		runCtx, release := interruptible(cmd)
		defer release()
		runID, err := l.BeginRun(ctx, "file", "")
		if err != nil {
			return err
		}
		err = retryPending(runCtx, out, l, mover, runID)
		_ = l.FinishRun(ctx, runID, ledger.RunSummary{Notes: "subtitles left behind"})
		return err
	}

	ok, err := confirm.PromptYES(os.Stdin, out, confirm.Summary{
		Server: serverLabel,
		Action: "move/rename files", GroupCount: total, SceneCount: total,
	}, flagFileYes)
	if err != nil || !ok {
		return err
	}

	runCtx, release := interruptible(cmd)
	defer release()
	report, err := organize.Execute(runCtx, client, l, plan, mover, organize.Options{Commit: true, Disk: followsDisk(cfg, client)})
	if err != nil {
		// Execute returns a populated report even when it stops early — the
		// per-file failures and the STOPPED EARLY line live there. Print it
		// before the error, as reclaim.go and undo.go do, so a stopped run
		// does not lose the only record of what did and did not move.
		if report != nil {
			_ = organize.PrintApplyReport(out, report)
		}
		return err
	}
	if err := organize.PrintApplyReport(out, report); err != nil {
		return err
	}
	return retryPending(runCtx, out, l, mover, report.RunID)
}

// scanFiles works out where each file belongs, and what of that the server can do.
func scanFiles(ctx context.Context, l *ledger.Ledger, cfg *config.Config, client server.Server, limit int) (*organize.ScanResult, error) {
	opts := organize.ScanOptions{Limit: limit}
	if nr, ok := client.(server.NoRename); ok {
		opts.ServerName = serverName(cfg)
		if opts.Disk = followsDisk(cfg, client); opts.Disk == nil {
			opts.Fixed = nr
		}
	}
	var err error
	if opts.Studios, err = organize.StudioPaths(ctx, &cfg.Organize, client); err != nil {
		return nil, err
	}
	return organize.Scan(ctx, l, cfg, opts)
}

// retryPending brings the subtitles earlier runs left behind, and says how
// that went.
func retryPending(ctx context.Context, out io.Writer, l *ledger.Ledger, mover *sidecar.Mover, runID int64) error {
	rep, err := organize.RetryPending(ctx, l, mover, true, runID)
	if n := rep.SidecarsMoved + rep.SidecarsSkipped + rep.SidecarsVanished + rep.SidecarsFailed + rep.SidecarsDropped; n > 0 || len(rep.SidecarNotes) > 0 {
		next := ""
		if rep.SidecarsFailed > 0 {
			next = " (the next `custodian file --commit` tries again)"
		}
		fmt.Fprintf(out, "\nPending subtitles: %d brought, %d settled where they were, %d gone from their folder, %d dropped (file gone), %d still pending%s\n",
			rep.SidecarsMoved, rep.SidecarsSkipped, rep.SidecarsVanished, rep.SidecarsDropped, rep.SidecarsFailed, next)
		for _, note := range rep.SidecarNotes {
			fmt.Fprintf(out, "  %s\n", note)
		}
	}
	return err
}

func forgetPending(ctx context.Context, out io.Writer, l *ledger.Ledger, srcs []string) error {
	found, unknown, err := organize.ForgetPending(ctx, l, srcs, false)
	if err != nil {
		return err
	}
	for _, src := range unknown {
		fmt.Fprintf(out, "  %s: not a pending subtitle (the dry run of `custodian file` lists them)\n", src)
	}
	if len(found) == 0 {
		return nil
	}
	for _, p := range found {
		fmt.Fprintf(out, "  %s (%s)\n", p.Src, p.Note)
	}
	if !flagFileCommit {
		fmt.Fprintf(out, "\n%d named. Dry run. Re-run with --commit to stop tracking them; the files stay where they are.\n", len(found))
		return nil
	}
	ok, err := confirm.PromptYES(os.Stdin, out, confirm.Summary{
		Server: serverLabel,
		Action: "stop tracking subtitles left behind", GroupCount: len(found), SceneCount: len(found),
	}, flagFileYes)
	if err != nil || !ok {
		return err
	}
	found, _, err = organize.ForgetPending(ctx, l, srcs, true)
	if err == nil {
		fmt.Fprintf(out, "Stopped tracking %d subtitle(s).\n", len(found))
	}
	return err
}
