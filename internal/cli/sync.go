package cli

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/Anastylosis/Custodian/internal/config"
	"github.com/Anastylosis/Custodian/internal/coveserver"
	"github.com/Anastylosis/Custodian/internal/ledger"
	"github.com/Anastylosis/Custodian/internal/mirror"
	"github.com/Anastylosis/Custodian/internal/server"
	stash "github.com/Anastylosis/stash-go"
	"github.com/spf13/cobra"
)

// ledgerFlagUsage is one string so every command's --help says the same
// thing about where the ledger lives.
const ledgerFlagUsage = "path to the ledger sqlite file (default: ./custodian.ledger.sqlite, else ~/.local/share/custodian/)"

var (
	flagSyncFull    bool
	flagSyncRebind  bool
	flagSyncPerPage int
	flagSyncLedger  string
)

func newSyncCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "sync",
		Short: "Mirror Stash's scenes and files into the local ledger",
		Long: `Pages Stash's scenes and files into the ledger, incrementally by default:
only scenes updated since the last sync that COMPLETED are fetched, less a
small overlap. A sync that failed or was interrupted keeps what it fetched
but never moves that mark, and the next sync says so. When no completed sync
has a mark to offer — a new ledger, or one from before the mark was recorded
— a plain sync is a full one.

Incremental sync cannot see a scene deleted from Stash outright — there is no
updated_at event for "this row is gone". Run with --full periodically, or
after any bulk deletion in Stash, so what quietly vanished gets tombstoned.

Run it while Stash is idle. Pages are fetched sorted by path, and a scan or
clean running meanwhile shifts rows between them. A sync whose pages do not
add up to the total Stash reported keeps what it fetched but tombstones
nothing, leaves the mark where it was, and exits with an error asking to be
run again.

Against Cove every sync is full: Cove does not count a file move as an
update, so an incremental one could miss it.`,
		RunE: runSync,
	}
	cmd.Flags().BoolVar(&flagSyncFull, "full", false, "resync the whole library and tombstone what's gone")
	cmd.Flags().BoolVar(&flagSyncRebind, "rebind-server", false, "the same server moved to a new address: record the one in the config")
	cmd.Flags().IntVar(&flagSyncPerPage, "per-page", 500, fmt.Sprintf("scenes fetched per page (at most %d)", mirror.MaxPerPage))
	cmd.Flags().StringVar(&flagSyncLedger, "ledger", "", ledgerFlagUsage)
	return cmd
}

func runSync(cmd *cobra.Command, _ []string) error {
	rebindServer = flagSyncRebind
	_, l, client, cleanup, err := loadLedgerAndClient(flagSyncLedger)
	if err != nil {
		return err
	}
	defer cleanup()

	ctx := context.Background()
	report, err := mirror.Sync(ctx, client, l, mirror.Options{
		Full:    flagSyncFull,
		PerPage: flagSyncPerPage,
	})
	// A sync that failed part-way still mirrored the pages before the
	// failure; show what it did before returning why it stopped.
	if report.Kind != "" {
		fmt.Fprint(cmd.OutOrStdout(), formatReport(report))
	}
	return err
}

// formatReport renders a mirror.Report as the plain-text lines `sync` prints.
func formatReport(report mirror.Report) string {
	s := fmt.Sprintf("sync (%s)\n", report.Kind)
	if report.PreviousFailed != "" {
		s += fmt.Sprintf("  previous: %s — it did not move the high-water mark\n", report.PreviousFailed)
	}
	if report.FullReason != "" {
		s += fmt.Sprintf("  why full: %s\n", report.FullReason)
	}
	if report.Since != "" {
		s += fmt.Sprintf("  since:    %s\n", report.Since)
	}
	s += fmt.Sprintf("  pages:    %d\n", report.Pages)
	s += fmt.Sprintf("  scenes:   %d\n", report.Scenes)
	s += fmt.Sprintf("  files:    %d\n", report.Files)
	s += fmt.Sprintf("  gone:     %d\n", report.Gone)
	s += fmt.Sprintf("  duration: %s\n", report.Duration.Round(time.Second))
	return s
}

// newStashClient builds the Stash client every command shares, honouring
// the configured timeout.
func newStashClient(cfg *config.Config) *stash.Client {
	opts := []stash.Option{stash.WithAPIKey(cfg.StashAPIKey())}
	if cfg.Stash.Timeout > 0 {
		opts = append(opts, stash.WithHTTPClient(&http.Client{Timeout: cfg.Stash.Timeout}))
	}
	return stash.NewClient(cfg.Stash.URL, opts...)
}

// loadLedgerAndClient is the boilerplate `sync` and `status` share: parse
// config, open the ledger, build a Stash client. Returns a cleanup func the
// caller MUST defer.
// loadLedgerAndClient opens the ledger for a command that may write it, under
// the run lock; loadLedgerForReading opens it without.
func loadLedgerAndClient(ledgerOverride string) (*config.Config, *ledger.Ledger, server.Server, func(), error) {
	return openLedgerAndClient(ledgerOverride, true)
}

func loadLedgerForReading(ledgerOverride string) (*config.Config, *ledger.Ledger, server.Server, func(), error) {
	return openLedgerAndClient(ledgerOverride, false)
}

func openLedgerAndClient(ledgerOverride string, lock bool) (*config.Config, *ledger.Ledger, server.Server, func(), error) {
	cfgPath := flagConfigPath
	if cfgPath == "" {
		cfgPath = config.DefaultConfigPath()
	}
	cfg, err := config.Load(cfgPath)
	if err != nil {
		return nil, nil, nil, nil, err
	}

	ledgerPath := ledgerOverride
	if ledgerPath == "" {
		ledgerPath = config.DefaultLedgerPath()
	}
	if err := config.EnsureDir(ledgerPath); err != nil {
		return nil, nil, nil, nil, fmt.Errorf("creating ledger directory: %w", err)
	}

	release := func() {}
	if lock {
		if release, err = ledger.Lock(ledgerPath); err != nil {
			return nil, nil, nil, nil, err
		}
	}
	open := ledger.Open
	if !lock {
		open = ledger.OpenForReading
	}
	l, err := open(ledgerPath)
	if err != nil {
		release()
		return nil, nil, nil, nil, fmt.Errorf("opening ledger at %s: %w", ledgerPath, err)
	}
	cleanup := func() { _ = l.Close(); release() }
	if err := checkServer(l, cfg, lock); err != nil {
		cleanup()
		return nil, nil, nil, nil, fmt.Errorf("ledger at %s: %w", ledgerPath, err)
	}

	srv, err := connect(cfg)
	if err != nil {
		cleanup()
		return nil, nil, nil, nil, err
	}
	if cfg.UsesCove() {
		serverLabel = "Cove"
	}
	return cfg, l, srv, cleanup, nil
}

// errOtherServer is a ledger made from another server than the config names.
var errOtherServer = errors.New("it mirrors")

// checkServer refuses a ledger stamped with another server, and stamps an
// unstamped one when the command may write.
func checkServer(l *ledger.Ledger, cfg *config.Config, write bool) error {
	ctx := context.Background()
	kind, url := cfg.Server()
	hadKind, hadURL, err := l.ServerIdentity(ctx)
	if err != nil {
		return err
	}
	if hadKind == "" {
		if write {
			return l.StampServer(ctx, kind, url)
		}
		return nil
	}
	if hadKind == kind && hadURL != url && write && rebindServer {
		return l.RebindServer(ctx, url)
	}
	if hadKind != kind || hadURL != url {
		fix := "use a ledger of its own for each server (--ledger)"
		if hadKind == kind {
			fix += ", or `custodian sync --rebind-server` if it is the same server at a new address"
		}
		return fmt.Errorf("%w %s at %s, but the config points at %s at %s — %s", errOtherServer, hadKind, hadURL, kind, url, fix)
	}
	return nil
}

// serverLabel names the server in confirmation prompts; empty is Stash.
var serverLabel string

// rebindServer lets sync record a moved server's new address.
var rebindServer bool

// connect is newServer, which tests replace.
var connect = newServer

// newServer is the client for the server the config selects.
func newServer(cfg *config.Config) (server.Server, error) {
	if cfg.UsesCove() {
		return newCoveServer(cfg)
	}
	return newStashClient(cfg), nil
}

func newCoveServer(cfg *config.Config) (*coveserver.Server, error) {
	o := coveserver.Options{URL: cfg.Cove.URL, Timeout: cfg.Cove.Timeout}
	switch {
	case cfg.Cove.Username != "":
		o.Username, o.Password = cfg.Cove.Username, cfg.CovePassword()
		if o.Password == "" {
			return nil, fmt.Errorf("cove.username is set but the password variable %q is empty or unset (cove.password_env)", cfg.Cove.PasswordEnv)
		}
	default:
		o.APIToken = cfg.CoveAPIToken()
	}
	return coveserver.New(o), nil
}

// serverName is the configured server's name for messages.
func serverName(cfg *config.Config) string {
	if cfg.UsesCove() {
		return "Cove"
	}
	return "Stash"
}
