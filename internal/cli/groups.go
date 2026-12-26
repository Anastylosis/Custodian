package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/Anastylosis/Custodian/internal/confirm"
	"github.com/Anastylosis/Custodian/internal/ledger"
	"github.com/spf13/cobra"
)

var (
	flagGroupsVerdict string
	flagGroupsJSON    bool
	flagGroupsLimit   int
	flagGroupsLedger  string
	flagDismissReason string
	flagConfirmReason string
)

func newGroupsCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "groups",
		Short: "List duplicate-candidate groups",
		RunE:  runGroups,
	}
	cmd.Flags().StringVar(&flagGroupsVerdict, "verdict", "", "filter to one verdict: certain, conflicted, dismissed, partial, mistag, probable, rejected")
	cmd.Flags().BoolVar(&flagGroupsJSON, "json", false, "emit groups as JSON")
	cmd.Flags().IntVar(&flagGroupsLimit, "limit", 0, "limit the number of groups printed (0 = no limit)")
	cmd.Flags().StringVar(&flagGroupsLedger, "ledger", "", ledgerFlagUsage)

	cmd.AddCommand(newReviewCmd(), newDismissCmd(), newConfirmCmd(), newRestoreCmd(), newCompleteCmd())
	return cmd
}

// newDismissCmd and newRestoreCmd are how an operator overrules the policy.
//
// A decision is keyed on the group's signature — its sorted file oshashes,
// falling back to a shared stash_id — and never on scene ids, because scene
// ids die on a merge and change on a rescan. So a dismissal survives both,
// and `scan` re-applies it to the group it rebuilds.
//
// A dismissal also outlives the signature. The signature is the whole
// membership, and a new copy arriving changes it; the ledger therefore keeps
// the ruling pair by pair as well, and any group holding two files that were
// ruled apart is dismissed with them (ledger.VetoedPair).
func newDismissCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "dismiss <signature>",
		Short: "Mark a group not a duplicate, permanently",
		Long: `Records the decision against the group's file hashes, so it survives a
rescan and a merge, and moves the group to the dismissed verdict now.

The ruling covers every two files of the group, and follows them: a group
that gains or loses a member, or another group holding two of the same files,
is dismissed as well — now if it is already listed, otherwise by the scan
that finds it — with a reason naming this decision. "custodian groups
restore" on this group's signature lifts all of it.

Take the signature from "custodian groups"; the printed prefix is enough as
long as it is unique.`,
		Args: cobra.ExactArgs(1),
		RunE: runDismiss,
	}
	cmd.Flags().StringVar(&flagDismissReason, "reason", "", "why, recorded with the decision")
	cmd.Flags().StringVar(&flagGroupsLedger, "ledger", "", ledgerFlagUsage)
	return cmd
}

// newConfirmCmd is dismiss's mirror: the operator reviewed a group the
// generators could not settle — typically `probable`, where duration was the
// only agreeing signal — and says it really is a duplicate.
func newConfirmCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "confirm <signature>",
		Short: "Mark a reviewed group a real duplicate, so plan and apply act on it",
		Long: `Moves a group to the certain verdict, where "custodian plan" chooses a
keeper and "custodian apply" quarantines the losers. Use it on a group the
generators left in conflicted or probable that you have checked yourself.

Like dismiss, the decision is recorded against the group's file hashes, so a
rescan keeps it. "custodian groups restore" undoes either one. Unlike a
dismissal it covers exactly these files: once a copy joins or leaves, the new
group is judged on its own evidence.

A group holding two files an earlier dismissal ruled apart is refused; restore
that dismissal first.

Take the signature from "custodian groups"; the printed prefix is enough as
long as it is unique.`,
		Args: cobra.ExactArgs(1),
		RunE: runConfirm,
	}
	cmd.Flags().StringVar(&flagConfirmReason, "reason", "", "why, recorded with the decision")
	cmd.Flags().StringVar(&flagGroupsLedger, "ledger", "", ledgerFlagUsage)
	return cmd
}

func runConfirm(cmd *cobra.Command, args []string) error {
	_, l, _, cleanup, err := loadLedgerAndClient(flagGroupsLedger)
	if err != nil {
		return err
	}
	defer cleanup()

	ctx := context.Background()
	g, err := resolveSignature(ctx, l, args[0])
	if err != nil {
		return err
	}
	reason := flagConfirmReason
	if reason == "" {
		reason = "confirmed by the operator"
	}
	if err := confirmGroup(ctx, l, g, reason); err != nil {
		return err
	}
	fmt.Fprintf(cmd.OutOrStdout(),
		"confirmed %s: %s — run `custodian plan` to choose its keeper\n",
		shortSignature(g.Signature), reason)
	return nil
}

// confirmGroup records that g is a real duplicate and moves it to certain.
//
// It refuses a group holding two files an earlier dismissal ruled apart. The
// next scan would dismiss the group again whatever is recorded here —
// evidence.applyDecision lets a vetoed pair outrank a confirmation — so
// accepting it would only open a window in which `plan` and `apply` act on a
// group the ledger already says no to. A dismissal of g itself is not in the
// way: confirming is how the operator changes their mind about it.
func confirmGroup(ctx context.Context, l *ledger.Ledger, g ledger.Group, reason string) error {
	if err := refuseSettled(g); err != nil {
		return err
	}
	if len(g.SceneIDs) < 2 {
		return fmt.Errorf("%s holds %d scene(s) — nothing to choose a keeper from",
			shortSignature(g.Signature), len(g.SceneIDs))
	}
	if veto, vetoed, err := l.VetoedPair(ctx, g.Signature); err != nil {
		return err
	} else if vetoed {
		return fmt.Errorf("%s holds two files already ruled not duplicates of each other (%s) — `custodian groups restore %s` first if that no longer holds",
			shortSignature(g.Signature), decisionNote(veto), veto.Key)
	}

	if err := l.PutDecision(ctx, ledger.Decision{
		Key:       g.Signature,
		Kind:      "duplicate",
		DecidedAt: time.Now().UTC().Format(time.RFC3339),
		Notes:     reason,
	}); err != nil {
		return err
	}
	return l.UpdateVerdict(ctx, g.Signature, ledger.VerdictCertain, reason, nil)
}

// refuseSettled stops a ruling on a group apply or prune acted on, before any
// decision is recorded.
func refuseSettled(g ledger.Group) error {
	switch g.Verdict {
	case ledger.VerdictQuarantined:
		return fmt.Errorf("%s is quarantined — `custodian undo %s` first, then rule on it", shortSignature(g.Signature), g.Signature)
	case ledger.VerdictReclaimed:
		return fmt.Errorf("%s was reclaimed by prune — its losers are gone and there is nothing to rule on", shortSignature(g.Signature))
	}
	return nil
}

// decisionNote is a decision's reason as the operator gave it.
func decisionNote(d ledger.Decision) string {
	if d.Notes != "" {
		return d.Notes
	}
	if d.Value != "" {
		return d.Value
	}
	return "no reason recorded"
}

func newRestoreCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "restore <signature>",
		Short: "Undo a dismissal so the group is judged again",
		Args:  cobra.ExactArgs(1),
		RunE:  runRestore,
	}
	cmd.Flags().StringVar(&flagGroupsLedger, "ledger", "", ledgerFlagUsage)
	return cmd
}

func runDismiss(cmd *cobra.Command, args []string) error {
	_, l, _, cleanup, err := loadLedgerAndClient(flagGroupsLedger)
	if err != nil {
		return err
	}
	defer cleanup()

	ctx := context.Background()
	g, err := resolveSignature(ctx, l, args[0])
	if err != nil {
		return err
	}

	reason := flagDismissReason
	if reason == "" {
		reason = "dismissed by the operator"
	}
	also, err := dismissGroup(ctx, l, g, reason)
	if err != nil {
		return err
	}
	fmt.Fprintf(cmd.OutOrStdout(), "dismissed %s: %s\n", shortSignature(g.Signature), reason)
	if also > 0 {
		fmt.Fprintf(cmd.OutOrStdout(), "  and %d other group(s) holding two of the same files\n", also)
	}
	return nil
}

// dismissGroup records that g is not a duplicate, moves it to dismissed, and
// takes with it every other live group holding two of g's files — generators
// overlap, so the pair just ruled apart can be sitting in a second group
// under another signature, `certain`. It reports how many of those it moved.
func dismissGroup(ctx context.Context, l *ledger.Ledger, g ledger.Group, reason string) (int, error) {
	if err := refuseSettled(g); err != nil {
		return 0, err
	}
	if err := l.PutDecision(ctx, ledger.Decision{
		Key:       g.Signature,
		Kind:      "not_duplicate",
		DecidedAt: time.Now().UTC().Format(time.RFC3339),
		Notes:     reason,
	}); err != nil {
		return 0, err
	}
	if err := l.UpdateVerdict(ctx, g.Signature, ledger.VerdictDismissed, reason, nil); err != nil {
		return 0, err
	}
	return l.DismissVetoedGroups(ctx)
}

func runRestore(cmd *cobra.Command, args []string) error {
	_, l, _, cleanup, err := loadLedgerAndClient(flagGroupsLedger)
	if err != nil {
		return err
	}
	defer cleanup()

	ctx := context.Background()
	g, err := resolveSignature(ctx, l, args[0])
	if err != nil {
		return err
	}
	if err := restoreGroup(ctx, l, g); err != nil {
		return err
	}
	fmt.Fprintf(cmd.OutOrStdout(),
		"restored %s — run `custodian scan` to judge it again\n", shortSignature(g.Signature))
	return nil
}

// restoreGroup deletes the decision recorded on g, and with it the pairs it
// ruled apart. A group dismissed for somebody else's pair has no decision of
// its own, so the refusal names the one that would have to go.
func restoreGroup(ctx context.Context, l *ledger.Ledger, g ledger.Group) error {
	if _, ok, err := l.GetDecision(ctx, g.Signature); err != nil {
		return err
	} else if !ok {
		if veto, vetoed, err := l.VetoedPair(ctx, g.Signature); err != nil {
			return err
		} else if vetoed {
			return fmt.Errorf("%s carries no decision of its own — it is dismissed for a pair ruled apart on another group; `custodian groups restore %s` lifts that",
				shortSignature(g.Signature), veto.Key)
		}
		return fmt.Errorf("%s carries no decision to restore", shortSignature(g.Signature))
	}
	return l.DeleteDecision(ctx, g.Signature)
}

// resolveSignature accepts either a full signature or the truncated prefix
// `groups` prints, and refuses an ambiguous one rather than picking.
func resolveSignature(ctx context.Context, l *ledger.Ledger, arg string) (ledger.Group, error) {
	arg = strings.TrimSuffix(arg, "…")
	if g, found, err := l.GroupBySignature(ctx, arg); err != nil {
		return ledger.Group{}, err
	} else if found {
		return g, nil
	}

	all, err := l.Groups(ctx, ledger.GroupFilter{})
	if err != nil {
		return ledger.Group{}, err
	}
	var matches []ledger.Group
	for _, g := range all {
		if strings.HasPrefix(g.Signature, arg) {
			matches = append(matches, g)
		}
	}
	switch len(matches) {
	case 0:
		return ledger.Group{}, fmt.Errorf("no group with signature %q — run `custodian groups` to list them", arg)
	case 1:
		return matches[0], nil
	default:
		return ledger.Group{}, fmt.Errorf("%q matches %d groups; give more of the signature", arg, len(matches))
	}
}

func runGroups(cmd *cobra.Command, _ []string) error {
	_, l, _, cleanup, err := loadLedgerForReading(flagGroupsLedger)
	if err != nil {
		return err
	}
	defer cleanup()

	ctx := context.Background()
	groups, err := l.Groups(ctx, ledger.GroupFilter{Verdict: flagGroupsVerdict})
	if err != nil {
		return err
	}
	if flagGroupsLimit > 0 && len(groups) > flagGroupsLimit {
		groups = groups[:flagGroupsLimit]
	}

	out := cmd.OutOrStdout()
	if flagGroupsJSON {
		enc := json.NewEncoder(out)
		enc.SetIndent("", "  ")
		return enc.Encode(groups)
	}

	files, err := l.PrimaryFiles(ctx, allSceneIDs(groups))
	if err != nil {
		return err
	}
	if flagGroupsVerdict == ledger.VerdictProbable {
		fmt.Fprintln(out, "probable groups are review-only: plan does not choose a keeper for them yet")
		fmt.Fprintln(out)
	}
	fmt.Fprint(out, formatGroups(groups, files))
	return nil
}

func allSceneIDs(groups []ledger.Group) []string {
	var ids []string
	for _, g := range groups {
		ids = append(ids, g.SceneIDs...)
	}
	return ids
}

// formatGroups renders groups as the plain-text blocks `groups` prints,
// given each scene's primary file info.
func formatGroups(groups []ledger.Group, files map[string]ledger.PrimaryFile) string {
	var b strings.Builder
	for _, g := range groups {
		formatGroup(&b, g, files)
	}
	return b.String()
}

func formatGroup(b *strings.Builder, g ledger.Group, files map[string]ledger.PrimaryFile) {
	fmt.Fprintf(b, "group %s (%s)\n", shortSignature(g.Signature), g.Verdict)
	fmt.Fprintf(b, "  reason: %s\n", g.Reason)
	b.WriteString("  scenes:\n")
	for _, id := range g.SceneIDs {
		pf := files[id]
		fmt.Fprintf(b, "    %s · %s · %s · %s\n", id, formatSceneDuration(pf.Duration), confirm.HumanBytes(pf.Size), pf.Basename)
	}
	fmt.Fprintf(b, "  reclaimable: %s\n\n", confirm.HumanBytes(g.Reclaimable))
}

func formatSceneDuration(seconds float64) string {
	return time.Duration(seconds * float64(time.Second)).Round(time.Second).String()
}

// shortSignature truncates a group's signature to a readable prefix.
func shortSignature(sig string) string {
	const n = 12
	r := []rune(sig)
	if len(r) <= n {
		return sig
	}
	return string(r[:n]) + "…"
}

var (
	flagCompleteReason string
	flagCompleteUndo   bool
)

func newCompleteCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "complete <scene-id>",
		Short: "Record that a scene's file is complete although a canonical runtime called it short",
		Long: `Lifts the cut mark on the scene's current file and keeps it off: plan may
choose that file as a keeper again. Use it when you have checked the file and
the canonical runtime is the one that is wrong (a release with extra footage,
an entry for another cut). It covers this file only; a replaced file is judged
afresh.`,
		Args: cobra.ExactArgs(1),
		RunE: runComplete,
	}
	cmd.Flags().StringVar(&flagCompleteReason, "reason", "", "why, recorded with the decision")
	cmd.Flags().BoolVar(&flagCompleteUndo, "undo", false, "withdraw an earlier complete on this file; the next scan or rejudge may mark it again")
	cmd.Flags().StringVar(&flagGroupsLedger, "ledger", "", ledgerFlagUsage)
	return cmd
}

func runComplete(cmd *cobra.Command, args []string) error {
	_, l, _, cleanup, err := loadLedgerAndClient(flagGroupsLedger)
	if err != nil {
		return err
	}
	defer cleanup()
	if flagCompleteUndo {
		if err := l.UnmarkComplete(context.Background(), args[0]); err != nil {
			return err
		}
		fmt.Fprintf(cmd.OutOrStdout(), "scene %s's file no longer recorded complete — run `custodian rejudge`\n", args[0])
		return nil
	}
	reason := flagCompleteReason
	if reason == "" {
		reason = "checked by the operator"
	}
	if err := l.MarkComplete(context.Background(), args[0], reason, time.Now().UTC().Format(time.RFC3339)); err != nil {
		return err
	}
	fmt.Fprintf(cmd.OutOrStdout(), "scene %s's file recorded complete: %s — run `custodian plan`, or `custodian prune` if its group was applied\n", args[0], reason)
	return nil
}
