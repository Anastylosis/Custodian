// Package cli wires up the cobra command tree and global flags for custodian.
package cli

import (
	"cmp"
	"context"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"strings"
	"sync"
	"syscall"
	"text/tabwriter"

	"github.com/Anastylosis/Custodian/internal/config"
	"github.com/spf13/cobra"
)

// Global flag values, populated by cobra during command setup.
var (
	flagConfigPath string
	flagVerbose    int
)

// chain is the order the commands are meant to be run in, and the list
// `custodian` with no arguments prints. Keeping it here rather than deriving
// it from cobra's alphabetical order is the point: the sequence is the
// product, and a user who runs the tool blind should be told it.
var chain = []struct{ name, what string }{
	{"sync", "mirror Stash's scenes and files into the local ledger"},
	{"scan", "find duplicate-candidate groups from the ledger's signals"},
	{"canon", "fetch canonical runtimes from a stash-box or an FSS catalogue"},
	{"identify", "link scenes to a stash-box, opt-in and never silent"},
	{"rejudge", "re-classify groups against those runtimes"},
	{"plan", "choose the keeper in every group"},
	{"apply", "union metadata onto the keeper, quarantine the losers"},
	{"prune", "delete quarantined losers once they are old enough"},
	{"undo", "reverse an apply from the mutation log"},
	{"adopt", "take over what an earlier ledger quarantined, after changing servers"},
	{"file", "move and rename files to match the organize template"},
	{"captions", "match loose subtitles to scenes and move them into place"},
	{"audit", "report details and files that look wrong, changing nothing"},
	{"refresh", "bring details in step with the stash-boxes"},
	{"groups", "list duplicate-candidate groups"},
	{"log", "print the mutation log"},
	{"status", "print where the library stands"},
	{"config", "manage the config file"},
	{"doctor", "check Stash, the ledger and access to the library"},
	{"mcp", "let an AI app read and preview, and do what you allow"},
}

// NewRootCmd builds the root cobra command and attaches all subcommands.
// version/commit/date are injected by main via ldflags at build time.
func NewRootCmd(version, commit, date string) *cobra.Command {
	root := &cobra.Command{
		Use:     "custodian",
		Short:   "Custodian — keep one best copy of every scene in a Stash or Cove library",
		Version: version,
		Long: `custodian removes bloat from a library managed by Stash or Cove: every scene exists
once, as the best copy you have, and nothing on disk is there twice or larger
than it needs to be.

It works off a local ledger — a mirror of the server's scenes and files — so every
step after ` + "`sync`" + ` is fast and repeatable. Nothing is deleted on the way: a
loser is quarantined inside the library and only ` + "`prune`" + ` removes it, days
later, after a verified database backup. Every write is dry-run by default and
needs both --commit and a typed YES.

Run the commands in the order below.`,
		SilenceUsage: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			if len(args) > 0 {
				return fmt.Errorf("unknown command %q for %q", args[0], cmd.CommandPath())
			}
			printChain(cmd.OutOrStdout())
			return nil
		},
		PersistentPreRunE: func(cmd *cobra.Command, _ []string) error {
			verbose := flagVerbose
			// A config that cannot be read is for the command to report, and
			// the config commands are there to repair it.
			if name := commandName(cmd); name != "" && name != "config" && !strings.HasPrefix(name, "config ") {
				if cfg, err := config.Load(cmp.Or(flagConfigPath, config.DefaultConfigPath())); err == nil {
					if err := useSettings(cmd, cfg); err != nil {
						return err
					}
					verbose = cmp.Or(verbose, cfg.Verbose)
				}
			}
			setupLogger(cmd.ErrOrStderr(), verbose)
			return nil
		},
	}

	// Custom version template showing commit and date alongside the version tag.
	root.SetVersionTemplate(fmt.Sprintf("Custodian %s (commit: %s, built: %s)\n", version, commit, date))

	root.PersistentFlags().StringVar(&flagConfigPath, "config", "", "path to config file (default: ~/.config/custodian/config.yaml or ./config.yaml)")
	root.PersistentFlags().CountVarP(&flagVerbose, "verbose", "v", "increase log verbosity (-v info, -vv debug)")

	root.AddCommand(newSyncCmd())
	root.AddCommand(newScanCmd())
	root.AddCommand(newCanonCmd())
	root.AddCommand(newIdentifyCmd())
	root.AddCommand(newRejudgeCmd())
	root.AddCommand(newPlanCmd())
	root.AddCommand(newApplyCmd())
	root.AddCommand(newPruneCmd())
	root.AddCommand(newUndoCmd())
	root.AddCommand(newAdoptCmd())
	root.AddCommand(newFileCmd())
	root.AddCommand(newCaptionsCmd())
	root.AddCommand(newGroupsCmd())
	root.AddCommand(newLogCmd())
	root.AddCommand(newAuditCmd())
	root.AddCommand(newRefreshCmd())
	root.AddCommand(newStatusCmd())
	root.AddCommand(newConfigCmd())
	root.AddCommand(newDoctorCmd())
	root.AddCommand(newMCPCmd(version))

	return root
}

// printChain writes the chain, one line per command, in run order.
func printChain(w io.Writer) {
	fmt.Fprintln(w, "custodian — one best copy of every scene, nothing on disk twice.")
	fmt.Fprintln(w)
	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	for _, c := range chain {
		fmt.Fprintf(tw, "  %s\t%s\n", c.name, c.what)
	}
	_ = tw.Flush()
	fmt.Fprintln(w)
	fmt.Fprintln(w, "Every write is a dry run until you pass --commit.")
	fmt.Fprintln(w, "`custodian <command> --help` for flags; MANUAL.md for the whole story.")
}

// setupLogger installs a slog default handler whose level depends on -v count:
//
//	0 (default) → warn
//	1 (-v)      → info
//	2+ (-vv)    → debug
func setupLogger(w io.Writer, verbose int) {
	level := slog.LevelWarn
	switch {
	case verbose >= 2:
		level = slog.LevelDebug
	case verbose == 1:
		level = slog.LevelInfo
	}

	handler := slog.NewTextHandler(w, &slog.HandlerOptions{
		Level: level,
	})
	slog.SetDefault(slog.New(handler))
}

// notifyContext is signal.NotifyContext, held in a variable so a test can
// deliver the "signal" itself.
var notifyContext = signal.NotifyContext

// interruptible returns the context a command that writes to Stash runs under:
// cancelled by the first SIGINT or SIGTERM, which the run observes BETWEEN
// writes — the one in flight finishes and is logged, nothing is sent after it,
// and the command prints its report of what was done. A killed apply is
// otherwise a group half moved and a mutation row that says neither way.
//
// It is called by the command, around the run and after its YES prompt, rather
// than installed once for the whole process: a handler swallows the signal, so
// on a command that does not watch its context — or one still waiting at the
// prompt — Ctrl-C would stop doing anything at all. For the same reason the
// handler is released as soon as it has fired: a second Ctrl-C kills custodian
// the ordinary way, and the write then in flight shows as PENDING in the log.
//
// The returned func releases the handler; defer it.
func interruptible(cmd *cobra.Command) (context.Context, context.CancelFunc) {
	parent := cmd.Context()
	if parent == nil {
		parent = context.Background()
	}
	ctx, stop := notifyContext(parent, os.Interrupt, syscall.SIGTERM)

	finished := make(chan struct{})
	go func() {
		select {
		case <-ctx.Done():
			// release closes finished before it cancels, so a context that is
			// done for that reason is told from one a signal cancelled.
			select {
			case <-finished:
				return
			default:
			}
			fmt.Fprintln(cmd.ErrOrStderr(),
				"\ninterrupted — finishing the write in flight, then stopping and reporting what was done."+
					"\nPress Ctrl-C again to kill custodian outright; that write would then show as PENDING in `custodian log`.")
			stop()
		case <-finished:
		}
	}()

	var once sync.Once
	return ctx, func() {
		once.Do(func() {
			close(finished)
			stop()
		})
	}
}
