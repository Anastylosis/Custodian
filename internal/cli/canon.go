package cli

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/Anastylosis/Custodian/internal/canonical"
	"github.com/Anastylosis/Custodian/internal/config"
	"github.com/Anastylosis/Custodian/internal/server"
	"github.com/spf13/cobra"
)

var (
	flagCanonSource   string
	flagCanonEndpoint string
	flagCanonFSSDB    string
	flagCanonFSSJSON  string
	flagCanonVerdict  string
	flagCanonLimit    int
	flagCanonRefresh  bool
	flagCanonLedger   string
)

// canonVerdicts are those whose scenes are looked up by default.
const canonVerdicts = "conflicted,rejected,quarantined,probable"

func newCanonCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "canon",
		Short: "Fetch canonical runtimes from a stash-box or an FSS catalogue",
		Long: `Finds scenes belonging to a live group with one of the given verdicts
(conflicted, rejected, quarantined and probable by default) that carry no
usable canonical duration, asks the configured source(s) about them, and
stores whatever each source found.

A stored duration is usable only while it can be tied to the scene as it is
now: a stash-box answer to the stash_id the scene still carries on that
endpoint, an FSS answer to the scene's current title and date. Correct a
stash_id on the server and sync, and the old answer stops counting and canon asks
again. A scene holding an answer that no longer counts, including one stored
before custodian recorded this, is asked about whatever its group's verdict.
When a source has no match for a scene it is asked about, its earlier answer
for that scene is removed; when every configured source has answered, an
answer that no longer counts and that none of them gave is retired: one
filed under a source no longer configured, or under a stash-box canon is not
set to ask.

Rejected groups are looked up because a rejection for a stash_id conflict is
the one verdict the endpoint itself can overturn: "custodian rejudge" reads
both entries' runtimes, release dates and metadata, and where they describe
one scene the group rejoins the chain.

"custodian rejudge" is what reads canon's results and moves groups between
verdicts; canon itself only fetches and stores.

On Cove the stash-box is one of Cove's metadata servers, asked through Cove
(Cove holds its key): a scene's entry is fetched by the remote id it carries
for that endpoint. A Cove with no such metadata server is an error, never
"no match".`,
		RunE: runCanon,
	}
	cmd.Flags().StringVar(&flagCanonSource, "source", "", "stash-box, fss, or empty to run every configured source")
	cmd.Flags().StringVar(&flagCanonEndpoint, "endpoint", "", "stash-box endpoint (default: sources.stash_box_endpoint, or the server's only configured one)")
	cmd.Flags().StringVar(&flagCanonFSSDB, "fss-db", "", "path to FSS's sqlite database (default: sources.fss.db)")
	cmd.Flags().StringVar(&flagCanonFSSJSON, "fss-json", "", "directory of FSS's *.json exports (default: sources.fss.json_dir)")
	cmd.Flags().StringVar(&flagCanonVerdict, "verdict", canonVerdicts, "comma-separated verdicts whose scenes need a canonical")
	cmd.Flags().IntVar(&flagCanonLimit, "limit", 0, "limit the number of scenes looked up (0 = no limit)")
	cmd.Flags().BoolVar(&flagCanonRefresh, "refresh", false, "look scenes up again even when they already have a usable canonical, replacing it (or removing it, if the source no longer matches)")
	cmd.Flags().StringVar(&flagCanonLedger, "ledger", "", ledgerFlagUsage)
	return cmd
}

var errNoCanonSource = errors.New("canon: no source available — pass --source, or configure sources.stash_box_endpoint / sources.fss in the config")

func runCanon(cmd *cobra.Command, _ []string) error {
	cfg, l, client, cleanup, err := loadLedgerAndClient(flagCanonLedger)
	if err != nil {
		return err
	}
	defer cleanup()

	ctx := context.Background()
	sources, complete, err := buildCanonSources(ctx, cfg, client)
	if err != nil {
		return err
	}
	if len(sources) == 0 {
		return errNoCanonSource
	}

	rep, err := canonical.Fetch(ctx, l, sources, canonical.Options{
		Verdicts: splitVerdicts(flagCanonVerdict),
		Limit:    flagCanonLimit,
		Refresh:  flagCanonRefresh,
		Complete: complete,
	})
	fmt.Fprint(cmd.OutOrStdout(), rep.String())
	return err
}

// splitVerdicts turns --verdict's comma-separated list into the verdicts to
// look up, dropping blanks so "conflicted," and " conflicted " both work.
func splitVerdicts(s string) []string {
	var out []string
	for _, v := range strings.Split(s, ",") {
		if v = strings.TrimSpace(v); v != "" {
			out = append(out, v)
		}
	}
	return out
}

// buildCanonSources resolves --source into the canonical.Source(s) to run.
// An explicit --source picks exactly one and fails if it can't be
// configured; an empty --source runs every source that a flag or the
// config makes available, silently skipping the rest. complete: the
// configured set ran as configured.
func buildCanonSources(ctx context.Context, cfg *config.Config, client server.Server) (sources []canonical.Source, complete bool, err error) {
	return canonPick{flagCanonSource, flagCanonEndpoint, flagCanonFSSDB, flagCanonFSSJSON}.sources(ctx, cfg, client)
}

// canonPick is which sources to ask, and what to ask in place of the
// configured ones.
type canonPick struct{ source, endpoint, fssDB, fssJSON string }

func (p canonPick) sources(ctx context.Context, cfg *config.Config, client server.Server) (sources []canonical.Source, complete bool, err error) {
	switch p.source {
	case "stash-box":
		src, err := p.stashBox(ctx, cfg, client)
		if err != nil {
			return nil, false, err
		}
		return []canonical.Source{src}, false, nil
	case "fss":
		return []canonical.Source{p.fss(cfg)}, false, nil
	case "":
		complete = p.endpoint == "" && p.fssDB == "" && p.fssJSON == ""
		if src, err := p.stashBox(ctx, cfg, client); err == nil {
			sources = append(sources, src)
		} else if !errors.Is(err, errNoDefaultBox) {
			complete = false // Stash could not be asked, so a configured box may be missing
		}
		if fss := p.fss(cfg); fss.DBPath != "" || fss.JSONDir != "" {
			sources = append(sources, fss)
		}
		return sources, complete, nil
	default:
		return nil, false, fmt.Errorf("canon: --source must be stash-box or fss, got %q", p.source)
	}
}

// errNoDefaultBox: no endpoint is configured and the server has none or
// several, so no stash-box is part of the configured set.
var errNoDefaultBox = errors.New("no default stash-box")

// stashBox resolves the endpoint to scrape: --endpoint, then
// sources.stash_box_endpoint, then the server's only configured stash-box
// if it has exactly one.
func (p canonPick) stashBox(ctx context.Context, cfg *config.Config, client server.Server) (canonical.StashBoxSource, error) {
	endpoint := pick(p.endpoint, cfg.Sources.StashBoxEndpoint)
	if endpoint == "" {
		boxes, err := client.StashBoxes(ctx)
		if err != nil {
			return canonical.StashBoxSource{}, fmt.Errorf("canon: listing stash-boxes: %w", err)
		}
		if len(boxes) != 1 {
			return canonical.StashBoxSource{}, fmt.Errorf(
				"canon: no --endpoint given and the server has %d stash-boxes configured (on Cove, metadata servers; want exactly 1 to default to): %w", len(boxes), errNoDefaultBox)
		}
		endpoint = boxes[0].Endpoint
	}
	return canonical.StashBoxSource{Client: client, Endpoint: endpoint}, nil
}

func (p canonPick) fss(cfg *config.Config) *canonical.FSSSource {
	return &canonical.FSSSource{
		DBPath:  pick(p.fssDB, cfg.Sources.FSS.DB),
		JSONDir: pick(p.fssJSON, cfg.Sources.FSS.JSONDir),
	}
}
