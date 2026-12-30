package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	"github.com/Anastylosis/Custodian/internal/config"
	"github.com/Anastylosis/Custodian/internal/confirm"
	"github.com/Anastylosis/Custodian/internal/evidence"
	"github.com/Anastylosis/Custodian/internal/keeper"
	"github.com/Anastylosis/Custodian/internal/ledger"
	"github.com/Anastylosis/Custodian/internal/organize"
	"github.com/Anastylosis/Custodian/internal/planning"
	"github.com/Anastylosis/Custodian/internal/reclaim"
	stash "github.com/Anastylosis/stash-go"
	"github.com/spf13/cobra"
)

var (
	flagPlanVerdict string
	flagPlanJSON    bool
	flagPlanLimit   int
	flagPlanLedger  string
)

// planRuleOrder is internal/keeper's rule chain order, so the histogram
// reads the same way the rules run rather than in map-iteration order.
// "completeness" leads a `partial` group's Steps but is never itself the
// last (deciding) step unless it was the group's only eligible scene.
var planRuleOrder = []string{"chosen", "tier", "bitrate", "codec", "size", "location", "identified", "scene_id", "completeness", "cut", "overlap"}

func newPlanCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "plan",
		Short: "Choose the keeper in every duplicate-candidate group and store the plan",
		Long: `Runs internal/keeper.Choose over every live group with the given verdict
(certain by default), stores its choice, and reports why: the keeper, the
losers, and the rule that decided it.

Pure and read-only against Stash — plan never calls Stash and never writes a
file. "apply" (later) is what acts on this plan.`,
		RunE: runPlan,
	}
	cmd.Flags().StringVar(&flagPlanVerdict, "verdict", ledger.VerdictCertain, "verdict to plan: certain, conflicted, dismissed, partial")
	cmd.Flags().BoolVar(&flagPlanJSON, "json", false, "emit the planned groups as JSON")
	cmd.Flags().IntVar(&flagPlanLimit, "limit", 0, "limit the number of groups planned (0 = no limit)")
	cmd.Flags().StringVar(&flagPlanLedger, "ledger", "", ledgerFlagUsage)
	return cmd
}

func runPlan(cmd *cobra.Command, _ []string) error {
	cfg, l, _, cleanup, err := loadLedgerAndClient(flagPlanLedger)
	if err != nil {
		return err
	}
	defer cleanup()

	ctx := context.Background()
	p, err := planGroups(ctx, l, cfg, flagPlanVerdict, flagPlanLimit, nil)
	if err != nil {
		return err
	}

	out := cmd.OutOrStdout()
	if flagPlanJSON {
		enc := json.NewEncoder(out)
		enc.SetIndent("", "  ")
		return enc.Encode(p.groups)
	}

	head, err := planUpFront(ctx, l, p.groups, cfg)
	if err != nil {
		return err
	}
	fmt.Fprint(out, head+formatPlan(p.groups, p.files, p.multi, p.histogram, p.total))
	return nil
}

type planned struct {
	groups    []ledger.Group
	files     map[string]ledger.PrimaryFile
	multi     map[string][]ledger.SceneFile
	histogram map[string]int
	total     int64
}

// planGroups chooses the keeper in the groups of one verdict and stores it.
// only names the groups by signature; nil means all of them.
func planGroups(ctx context.Context, l *ledger.Ledger, cfg *config.Config, verdict string, limit int, only map[string]bool) (p planned, err error) {
	// The keeper choice reads the cut marks; bring them up to the runtimes on file.
	if err := evidence.MarkScenes(ctx, l, 0); err != nil {
		return p, err
	}
	if verdict == ledger.VerdictQuarantined || verdict == ledger.VerdictReclaimed {
		return p, fmt.Errorf("plan: %s groups were acted on already; their keeper is what prune and undo read", verdict)
	}
	if p.groups, err = l.Groups(ctx, ledger.GroupFilter{Verdict: verdict}); err != nil {
		return p, err
	}
	if only != nil {
		p.groups = slices.DeleteFunc(p.groups, func(g ledger.Group) bool { return !only[g.Signature] })
	}
	if limit > 0 && len(p.groups) > limit {
		p.groups = p.groups[:limit]
	}
	if p.files, err = l.PrimaryFiles(ctx, allSceneIDs(p.groups)); err != nil {
		return p, err
	}
	// A multifile group's keeper and losers are files of one scene, not
	// scenes, so its report needs every file rather than just the primary.
	if p.multi, err = l.MultiFileScenes(ctx); err != nil {
		return p, err
	}
	p.histogram, p.total, err = choose(ctx, l, p.groups, p.files, cfg)
	return p, err
}

// planUpFront is what `apply` will do besides quarantining, said before the
// groups: the mistag tagging, and the stash_ids the planned unions drop.
func planUpFront(ctx context.Context, l *ledger.Ledger, groups []ledger.Group, cfg *config.Config) (string, error) {
	mistags, err := l.Groups(ctx, ledger.GroupFilter{Verdict: ledger.VerdictMistag})
	if err != nil {
		return "", err
	}
	drops, err := reclaim.PlannedStashIDDrops(ctx, l, groups)
	if err != nil {
		return "", err
	}
	scenes := 0
	for _, g := range mistags {
		scenes += len(g.SceneIDs)
	}
	tag := reclaim.DefaultMistagTag
	if cfg != nil && cfg.Quarantine.MistagTag != "" {
		tag = cfg.Quarantine.MistagTag
	}
	var b strings.Builder
	reclaim.WriteMistagTagging(&b, tag, len(mistags), scenes, false)
	reclaim.WriteStashIDDrops(&b, drops, false)
	if b.Len() == 0 {
		return "", nil
	}
	return "apply will also:\n" + b.String() + "\n", nil
}

// choose runs keeper.Choose over every group, stores each choice, and fills
// in Keeper/Steps/Reclaimable on groups in place. Returns a rule-name
// histogram of what decided each group and the total reclaimable bytes.
func choose(ctx context.Context, l *ledger.Ledger, groups []ledger.Group, files map[string]ledger.PrimaryFile, cfg *config.Config) (map[string]int, int64, error) {
	planned, total, err := planning.Choose(ctx, l, groups, files, keeperRules(cfg))
	if err != nil {
		return nil, 0, err
	}
	histogram := map[string]int{}
	for _, i := range planned {
		if rule := decidingRule(groups[i].Steps); rule != "" {
			histogram[rule]++
		}
	}
	return histogram, total, nil
}

// keeperRules is keeper.DefaultRules with Filed backed by organize.Filed
// (REBUILD.md §4.3's already_correct) when cfg has an organize template
// configured; otherwise Filed stays nil and Choose falls back to the
// StagingPrefixes heuristic.
func keeperRules(cfg *config.Config) keeper.Rules {
	rules := keeper.DefaultRules()
	if cfg != nil {
		rules.QuarantineDir = cfg.Quarantine.Dir
	}
	if cfg != nil && cfg.Organize.BaseDir != "" && cfg.Organize.PathTemplate != "" {
		orgCfg := &cfg.Organize
		rules.Filed = func(p string) bool { return organize.Filed(p, orgCfg) }
	}
	return rules
}

// formatPlan renders planned groups as the plain-text blocks `plan` prints,
// followed by the groups-planned/reclaimable/decided-by summary.
func formatPlan(groups []ledger.Group, files map[string]ledger.PrimaryFile, multi map[string][]ledger.SceneFile, histogram map[string]int, total int64) string {
	var b strings.Builder
	for _, g := range groups {
		formatPlanGroup(&b, g, files, multi)
	}
	fmt.Fprintf(&b, "planned: %d groups, %s reclaimable\n", len(groups), confirm.HumanBytes(total))
	if len(histogram) > 0 {
		b.WriteString("decided by:\n")
		for _, rule := range planRuleOrder {
			if n, ok := histogram[rule]; ok {
				fmt.Fprintf(&b, "  %-11s %d\n", rule+":", n)
			}
		}
	}
	return b.String()
}

func formatPlanGroup(b *strings.Builder, g ledger.Group, files map[string]ledger.PrimaryFile, multi map[string][]ledger.SceneFile) {
	fmt.Fprintf(b, "group %s (%s)\n", shortSignature(g.Signature), g.Verdict)
	if evidence.PromotedReason(g) != "" {
		fmt.Fprintf(b, "  promoted from probable: %s\n", g.Reason)
	}
	if reclaim.IsMultifileGroup(g) {
		formatMultifileKeeperAndLosers(b, g, multi)
	} else {
		fmt.Fprintf(b, "  keeper: %s\n", formatFileSummary(g.Keeper, files[g.Keeper]))
		for _, id := range g.SceneIDs {
			if id == g.Keeper {
				continue
			}
			fmt.Fprintf(b, "  loser:  %s\n", formatFileSummary(id, files[id]))
		}
	}
	// Only the rules that were not ties, plus the first deciding one, so the
	// report stays short — keeper.Choose already stops at the first rule
	// that decides, so this is just the tail of Steps.
	for _, s := range g.Steps {
		if isTieOutcome(s.Outcome) {
			continue
		}
		fmt.Fprintf(b, "  %s: %s → %s\n", s.Rule, s.Detail, s.Outcome)
	}
	fmt.Fprintf(b, "  reclaimable: %s\n\n", confirm.HumanBytes(g.Reclaimable))
}

// formatMultifileKeeperAndLosers renders a multifile group: its keeper and
// losers are files of one scene, so neither is a scene id and neither is in
// the primary-file map. The kept file is the one `scan` recorded in the
// file_choice step — the same one `apply` acts on, read through
// reclaim.FileChoice — and every other live file of that scene is a loser.
func formatMultifileKeeperAndLosers(b *strings.Builder, g ledger.Group, multi map[string][]ledger.SceneFile) {
	if len(g.SceneIDs) != 1 {
		fmt.Fprintf(b, "  (multifile group has %d scenes, want 1 — `apply` will skip it)\n", len(g.SceneIDs))
		return
	}
	sceneID := g.SceneIDs[0]
	chosen, reason := reclaim.FileChoice(g)
	if reason != "" {
		fmt.Fprintf(b, "  (%s)\n", reason)
		return
	}

	fmt.Fprintf(b, "  scene:  %s\n", sceneID)
	for _, f := range multi[sceneID] {
		label := "loser: "
		if f.ID == chosen {
			label = "keeper:"
		}
		fmt.Fprintf(b, "  %s %s · %s · %s\n", label, f.ID, confirm.HumanBytes(f.Size), f.Path)
	}
}

func isTieOutcome(outcome string) bool {
	return outcome == "tie" || strings.HasPrefix(outcome, "tie ")
}

// formatFileSummary renders one scene's primary file as `plan`'s keeper/
// loser line: id, resolution tier, bitrate, size, basename.
func formatFileSummary(id string, pf ledger.PrimaryFile) string {
	tier := stash.TierOf(pf.Width, pf.Height)
	return fmt.Sprintf("%s · %s · %s · %s · %s", id, tier, formatBitrate(pf.BitRate), confirm.HumanBytes(pf.Size), pf.Basename)
}

func formatBitrate(bps int64) string {
	switch {
	case bps >= 1_000_000:
		return fmt.Sprintf("%.1f Mbps", float64(bps)/1_000_000)
	case bps > 0:
		return fmt.Sprintf("%d kbps", bps/1_000)
	default:
		return "unknown"
	}
}

// decidingRule is the rule that chose the keeper: the last step that is not
// an exclusion (a copy in quarantine or found a cut, left out before the
// comparison), or completeness when only one copy was eligible.
func decidingRule(steps []keeper.Step) string {
	for i := len(steps) - 1; i >= 0; i-- {
		if !strings.HasPrefix(steps[i].Outcome, "excluded: ") {
			return steps[i].Rule
		}
	}
	return ""
}
