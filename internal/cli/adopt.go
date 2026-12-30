package cli

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"

	"github.com/spf13/cobra"

	"github.com/Anastylosis/Custodian/internal/config"
	"github.com/Anastylosis/Custodian/internal/confirm"
	"github.com/Anastylosis/Custodian/internal/ledger"
)

var (
	flagAdoptCommit     bool
	flagAdoptQuarantine string
	flagAdoptLedger     string
)

func newAdoptCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "adopt <earlier-ledger>",
		Short: "Take over what an earlier ledger quarantined",
		Long: `For a library that moved to another server, such as from Stash to Cove. The
new ledger knows nothing of the files an earlier one quarantined, so "custodian
prune" would never remove them, nor "custodian undo" put them back.

Adopt finds each of those files again by its oshash and size, and copies the
record of the quarantine into this ledger, dated as it was. Run "custodian
sync" first. A group is left out, with the reason, when a file is not in the
quarantine directory any more, when its scene does not carry the quarantine
tag, or when the copy that was kept is not in the library.

The server and the files are not touched, and the earlier ledger is only
read. Dry run by default.`,
		Args: cobra.ExactArgs(1),
		RunE: runAdopt,
	}
	cmd.Flags().BoolVar(&flagAdoptCommit, "commit", false, "actually write the records into the ledger")
	cmd.Flags().StringVar(&flagAdoptQuarantine, "quarantine-dir", "", "the quarantine directory, in the server's path notation (default: quarantine.dir)")
	cmd.Flags().StringVar(&flagAdoptLedger, "ledger", "", ledgerFlagUsage)
	return cmd
}

func runAdopt(cmd *cobra.Command, args []string) error {
	info, err := os.Stat(args[0])
	if err != nil {
		return fmt.Errorf("the earlier ledger: %w", err)
	}
	cfg, l, _, cleanup, err := loadLedgerAndClient(flagAdoptLedger)
	if err != nil {
		return err
	}
	defer cleanup()
	mine := flagAdoptLedger
	if mine == "" {
		mine = config.DefaultLedgerPath()
	}
	if mine, err := os.Stat(mine); err == nil && os.SameFile(info, mine) {
		return errors.New("that is the ledger in use; name the earlier one")
	}
	ctx := context.Background()
	// A copy in memory: the earlier ledger stays as it is.
	old, err := ledger.Scratch(ctx, args[0])
	if err != nil {
		return fmt.Errorf("the earlier ledger: %w", err)
	}
	defer func() { _ = old.Close() }()

	groups, err := l.Adopt(ctx, old, pick(flagAdoptQuarantine, cfg.Quarantine.Dir), cfg.Quarantine.Tag, flagAdoptCommit)
	if err != nil {
		return err
	}
	fmt.Fprint(cmd.OutOrStdout(), formatAdopted(groups, flagAdoptCommit))
	return nil
}

func formatAdopted(groups []ledger.AdoptedGroup, committed bool) string {
	var b strings.Builder
	var taken, known, left int
	var bytes int64
	for _, g := range groups {
		if g.Known {
			known++
			continue
		}
		fmt.Fprintf(&b, "group %s (quarantined %s)\n", shortSignature(g.Signature), g.AppliedAt)
		if g.Reason != "" {
			left++
			fmt.Fprintf(&b, "  LEFT OUT: %s\n\n", g.Reason)
			continue
		}
		taken++
		bytes += g.Bytes
		fmt.Fprintf(&b, "  keeper: %s · %s\n", g.Keeper, g.KeeperAt)
		for _, f := range g.Files {
			fmt.Fprintf(&b, "  loser:  %s · %s · %s\n", f.SceneID, confirm.HumanBytes(f.Size), f.Path)
		}
		b.WriteString("\n")
	}
	verb := "would take over"
	if committed {
		verb = "taken over"
	}
	fmt.Fprintf(&b, "%s: %d groups, %s\n", verb, taken, confirm.HumanBytes(bytes))
	fmt.Fprintf(&b, "left out:  %d groups\n", left)
	if known > 0 {
		fmt.Fprintf(&b, "known:     %d groups this ledger has already\n", known)
	}
	switch {
	case !committed:
		b.WriteString("\nDRY RUN — nothing was written. Re-run with --commit to act.\n")
	case taken > 0:
		b.WriteString("\nThe files are where they were. `custodian prune` shows which it would delete.\n")
	}
	return b.String()
}
