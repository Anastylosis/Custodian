package cli

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/Anastylosis/Custodian/internal/audit"
	"github.com/Anastylosis/Custodian/internal/confirm"
	"github.com/Anastylosis/Custodian/internal/reclaim"
	"github.com/spf13/cobra"
)

var (
	flagFixChecks    string
	flagFixPerformer string
	flagFixGenders   []string
	flagFixNotGender []string
	flagFixCommit    bool
	flagFixYes       bool
)

func newAuditFixCmd() *cobra.Command {
	var does strings.Builder
	for _, c := range audit.Checks {
		if c.Fix != "" {
			fmt.Fprintf(&does, "  %-18s %s\n", c.Name, c.Fix)
		}
	}
	cmd := &cobra.Command{
		Use:   "fix [id...] --check <checks>",
		Short: "Correct what the audit found, as the other side says",
		Long: `Makes the library agree with the other side of findings of "custodian audit": the
stash-box entry or the file name. Settle the findings that are no mistakes first
("custodian audit ok"), or name the ids of those to correct.

What it does for each check:
` + does.String() + `
It changes those fields on the media server and nothing else: no file, and no
title, date or tag. It makes no performers or studios, so one the library does
not have is left out and named in the report. Taking a link off, going by an
alias, and going by an entry that may be the wrong one are done only for videos
named by their id.

It goes by the last sync, and leaves a video alone that has changed since. Every
change is logged, and "custodian undo --run" takes the run back. Dry run by
default.`,
		RunE: runAuditFix,
	}
	f := cmd.Flags()
	f.StringVar(&flagFixChecks, "check", "", "the checks whose findings to correct, comma-separated (required)")
	f.StringVar(&flagFixPerformer, "performer", "", "only videos listing this performer, by name or alias")
	genderFlags(f, &flagFixGenders, &flagFixNotGender)
	f.BoolVar(&flagFixCommit, "commit", false, "actually make the changes")
	f.BoolVar(&flagFixYes, "yes", false, "skip the interactive YES prompt (still needs --commit)")
	f.StringVar(&flagAuditLedger, "ledger", "", ledgerFlagUsage)
	return cmd
}

// fixChecks reads --check, and refuses a check that has no fix.
func fixChecks(s string) ([]string, error) {
	only, err := auditChecks(s)
	if err != nil {
		return nil, err
	}
	var can []string
	for _, c := range audit.Checks {
		switch {
		case c.Fix != "":
			can = append(can, c.Name)
		case slices.Contains(only, c.Name):
			return nil, fmt.Errorf("audit fix: there is no fix for %s: %s", c.Name, c.ByHand)
		}
	}
	if len(only) == 0 {
		return nil, fmt.Errorf("audit fix: say with --check what to correct: %s", strings.Join(can, ", "))
	}
	return only, nil
}

// fixesFor plans the fixes of an audit, for the scenes named or for all.
func fixesFor(w audit.World, ids []string) ([]reclaim.SceneFix, error) {
	fixes := reclaim.PlanFixes(audit.Run(w).Findings, ids)
	var unknown []string
	for _, id := range ids {
		if !slices.ContainsFunc(fixes, func(f reclaim.SceneFix) bool { return f.ID == id }) {
			unknown = append(unknown, id)
		}
	}
	if len(unknown) > 0 {
		return nil, fmt.Errorf("audit fix: no finding of %s for %s", strings.Join(w.Only, ", "), strings.Join(unknown, ", "))
	}
	return fixes, nil
}

func runAuditFix(cmd *cobra.Command, ids []string) error {
	only, err := fixChecks(flagFixChecks)
	if err != nil {
		return err
	}
	cfg, l, client, cleanup, err := loadLedgerAndClient(flagAuditLedger)
	if err != nil {
		return err
	}
	defer cleanup()
	genders, err := gendersOf(cfg, flagFixGenders, flagFixNotGender)
	if err != nil {
		return fmt.Errorf("audit fix: %w", err)
	}
	world, err := auditWorld(context.Background(), cfg, l, client)
	if err != nil {
		return err
	}
	world.Only, world.Performer, world.Genders = only, flagFixPerformer, genders
	fixes, err := fixesFor(world, ids)
	if err != nil {
		return err
	}
	return runFix(cmd, "correct the details of", flagFixCommit, flagFixYes, func(ctx context.Context, o reclaim.FixOptions) (reclaim.FixReport, error) {
		return reclaim.Fix(ctx, client, l, fixes, o)
	})
}

// runFix shows what a fix or its undo would do, and with commit asks and does
// exactly that.
func runFix(cmd *cobra.Command, action string, commit, yes bool, run func(context.Context, reclaim.FixOptions) (reclaim.FixReport, error)) error {
	out := cmd.OutOrStdout()
	ctx, release := interruptible(cmd)
	defer release()
	rep, err := run(ctx, reclaim.FixOptions{})
	fmt.Fprint(out, rep.String())
	if err != nil {
		return err
	}
	changes, _, _ := rep.Counts()
	if changes == 0 {
		return nil
	}
	if !commit {
		fmt.Fprint(out, "\nDRY RUN: nothing was changed. Add --commit to do it.\n")
		return nil
	}
	ok, err := confirm.PromptYES(cmd.InOrStdin(), out, confirm.Summary{Action: action, SceneCount: changes, Server: serverLabel, ScenesOnly: true}, yes)
	if err != nil || !ok {
		return err
	}
	shown := map[string]string{}
	for _, s := range rep.Scenes {
		if s.Plan != "" {
			shown[s.ID] = s.Plan
		}
	}
	rep, err = run(ctx, reclaim.FixOptions{Commit: true, Approved: shown})
	changed, left, failed := rep.Counts()
	for _, s := range rep.Scenes {
		if s.Err != "" {
			fmt.Fprintf(out, "FAILED: %s: %s\n", s.ID, s.Err)
		}
		if s.Changed {
			fmt.Fprintf(out, "left: %s changed since it was shown\n", s.ID)
		}
	}
	fmt.Fprintf(out, "\nchanged: %d, left alone: %d, failed: %d\n", changed, left, failed)
	if rep.RunID != 0 && action != undoFixAction {
		fmt.Fprintf(out, "to take it back: custodian undo --run %d\n", rep.RunID)
	}
	if err == nil && failed > 0 {
		err = fmt.Errorf("%d could not be changed", failed)
	}
	return err
}

const undoFixAction = "put back what was fixed in"
