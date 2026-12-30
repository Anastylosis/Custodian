package cli

import (
	"context"
	"fmt"
	"io"
	"os"
	"time"

	"github.com/Anastylosis/Custodian/internal/config"
	"github.com/Anastylosis/Custodian/internal/confirm"
	"github.com/Anastylosis/Custodian/internal/ledger"
	"github.com/Anastylosis/Custodian/internal/pathmap"
	"github.com/Anastylosis/Custodian/internal/server"
	"github.com/Anastylosis/Custodian/internal/sidecar"
	"github.com/Anastylosis/Custodian/internal/subs"
	"github.com/Anastylosis/Custodian/internal/vfs"
	"github.com/spf13/cobra"
)

// captions is `subs` (internal/subs, unchanged) re-pointed at the ledger for
// its scene lookup, per REBUILD.md §7 phase 5a item 3. Everything about how
// a subtitle is matched to a scene — the studio/code, title-similarity and
// runtime signals — is exactly what `subs` already does; only where the
// scene list comes from has moved.

var (
	flagCaptionsDir           string
	flagCaptionsRecursive     bool
	flagCaptionsJSON          string
	flagCaptionsCandidates    int
	flagCaptionsIncludeLikely bool
	flagCaptionsCommit        bool
	flagCaptionsYes           bool
	flagCaptionsLedger        string
)

func newCaptionsCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "captions",
		Short: "Match loose subtitle files to scenes and move them into place",
		Long: `Point this at a folder of loose subtitles and it works out which scene each
one belongs to: studio and code, title similarity, and runtime, combined.
The scene list comes from the ledger, so it costs nothing to re-run.

"captions scan" moves nothing. "captions apply --commit" places the matches,
moving each subtitle next to its video and stamping the language it detected
from the file's own text.`,
	}

	scanCmd := &cobra.Command{
		Use:   "scan",
		Short: "Match a folder of subtitles against the ledger and report",
		RunE:  runCaptionsScan,
	}
	scanCmd.Flags().StringVar(&flagCaptionsDir, "dir", "", "folder holding the subtitles (a server path, e.g. /data/webm, or a folder on this machine)")
	scanCmd.Flags().BoolVar(&flagCaptionsRecursive, "recursive", true, "descend into subdirectories")
	scanCmd.Flags().StringVar(&flagCaptionsJSON, "json", "", "also write the full result to this file")
	scanCmd.Flags().IntVar(&flagCaptionsCandidates, "candidates", 3, "how many candidates to show per subtitle")
	scanCmd.Flags().StringVar(&flagCaptionsLedger, "ledger", "", ledgerFlagUsage)
	_ = scanCmd.MarkFlagRequired("dir")

	applyCmd := &cobra.Command{
		Use:   "apply",
		Short: "Move matched subtitles next to their videos",
		Long: `Moves each matched subtitle next to its scene's video, named
<video-stem>.<lang>.srt so the server attaches it with the right language.

Only CONFIRMED matches are moved by default; --include-likely widens
that. AMBIGUOUS and UNMATCHED subtitles are always left alone.

An existing destination is never overwritten. After applying on Stash,
scan the affected folders so the captions are picked up. Cove cannot rename
a file or take one in from this machine, so there only a subtitle of the
library already named for its video is placed; the rest are left alone as
not possible on Cove.`,
		RunE: runCaptionsApply,
	}
	applyCmd.Flags().StringVar(&flagCaptionsDir, "dir", "", "folder holding the subtitles (a server path, or a folder on this machine)")
	applyCmd.Flags().BoolVar(&flagCaptionsRecursive, "recursive", true, "descend into subdirectories")
	applyCmd.Flags().BoolVar(&flagCaptionsIncludeLikely, "include-likely", false, "also move LIKELY matches, not just CONFIRMED")
	applyCmd.Flags().BoolVar(&flagCaptionsCommit, "commit", false, "actually move files (default is dry-run)")
	applyCmd.Flags().BoolVar(&flagCaptionsYes, "yes", false, "bypass the interactive YES prompt")
	applyCmd.Flags().StringVar(&flagCaptionsLedger, "ledger", "", ledgerFlagUsage)
	_ = applyCmd.MarkFlagRequired("dir")

	cmd.AddCommand(scanCmd, applyCmd)
	return cmd
}

// captionsEnv is everything both subcommands need. libFS is where the
// library lives; srcFS is where the subtitles being scanned live — usually
// the same, but not when the library is on a NAS and the subtitles are on
// the machine running the tool.
type captionsEnv struct {
	libFS vfs.FS
	srcFS vfs.FS
	mp    *pathmap.Mapper
	ix    *subs.Index
	dir   string
}

// captionsSetup says what it reads and how, to out.
func captionsSetup(ctx context.Context, out io.Writer, cfg *config.Config, l *ledger.Ledger, client server.Server, given string) (
	env *captionsEnv, cleanup func(), err error,
) {
	cleanup = func() {}

	mp, err := pathMapper(cfg)
	if err != nil {
		return nil, cleanup, fmt.Errorf("sidecars.path_map: %w", err)
	}

	libFS, cleanup, err := openLibraryFS(ctx, cfg, client)
	if err != nil {
		return nil, func() {}, err
	}

	srcFS, dir := libFS, given
	if local, ok := localDirCandidate(given); ok {
		srcFS, dir = vfs.NewLocal(), local
	} else if mapped, mErr := mp.ToLocal(given); mErr == nil {
		dir = mapped
	} else {
		fmt.Fprintf(out, "no path_map rule covers %s — reading it as a path on %s\n",
			given, libFS.Describe())
	}

	if srcFS == libFS {
		fmt.Fprintf(out, "reading subtitles via %s\n", srcFS.Describe())
	} else {
		fmt.Fprintf(out, "reading subtitles via %s, library on %s\n",
			srcFS.Describe(), libFS.Describe())
	}

	fmt.Fprintln(out, "fetching performer and studio names…")
	names, err := subs.CreatorNames(ctx, client)
	if err != nil {
		cleanup()
		return nil, func() {}, err
	}
	vocab := subs.NewVocab(names)

	fmt.Fprintln(out, "reading scenes from the ledger…")
	scenes, err := sceneRefsFromLedger(ctx, l)
	if err != nil {
		cleanup()
		return nil, func() {}, err
	}
	ix := subs.NewIndex(scenes, subs.IndexOptions{Vocab: vocab})
	fmt.Fprintf(out, "indexed %d scenes, %d creator words\n\n", ix.Len(), vocab.Len())
	return &captionsEnv{libFS: libFS, srcFS: srcFS, mp: mp, ix: ix, dir: dir}, cleanup, nil
}

// sceneRefsFromLedger converts the ledger's filing inputs into the matcher's
// compact form — the ledger read that replaces subs's old FindAllScenesPage
// pagination.
func sceneRefsFromLedger(ctx context.Context, l *ledger.Ledger) ([]subs.SceneRef, error) {
	scenes, err := l.FilingInputs(ctx, ledger.FilingFilter{})
	if err != nil {
		return nil, err
	}
	// As `file` does: a duplicate's losing copy is leaving the library, and
	// beside its keeper it would make every subtitle ambiguous.
	losers, err := l.DuplicateLoserSceneIDs(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]subs.SceneRef, 0, len(scenes))
	for _, s := range scenes {
		if losers[s.SceneID] {
			continue
		}
		out = append(out, subs.SceneRef{
			ID: s.SceneID, Title: s.Title, Date: s.Date, Studio: s.StudioName,
			Performers: s.Performers,
			Path:       s.Path,
			Stem:       trimExt(pathmap.Base(s.Path)),
			Duration:   time.Duration(s.Duration * float64(time.Second)),
		})
	}
	return out, nil
}

// captionsCollectAndMatch scans the folder and matches everything not
// already attached to a scene.
func captionsCollectAndMatch(ctx context.Context, cmd *cobra.Command, env *captionsEnv, cfg *config.Config) (
	[]subs.Match, int, error,
) {
	matches, attached, problems, err := env.match(ctx, cfg, flagCaptionsRecursive, flagCaptionsCandidates)
	for _, p := range problems {
		fmt.Fprintf(cmd.OutOrStdout(), "  ⚠ %s\n", p)
	}
	return matches, attached, err
}

func (env *captionsEnv) match(ctx context.Context, cfg *config.Config, recursive bool, candidates int) (matches []subs.Match, attached int, problems []string, err error) {
	fs, ix, localDir := env.srcFS, env.ix, env.dir
	found, problems, err := subs.Collect(ctx, fs, localDir, cfg.Sidecars.Extensions, recursive)
	if err != nil {
		return nil, 0, problems, fmt.Errorf("scan %s: %w", localDir, err)
	}
	for _, s := range found {
		if err := ctx.Err(); err != nil {
			return matches, attached, problems, err
		}
		ok, err := subs.AlreadyAttached(ctx, fs, s, subs.DefaultVideoExtensions)
		if err == nil && ok {
			attached++
			continue
		}
		matches = append(matches, ix.Match(s, subs.MatchOptions{Candidates: candidates}))
	}
	return matches, attached, problems, nil
}

func runCaptionsScan(cmd *cobra.Command, _ []string) error {
	cfg, l, client, cleanup, err := loadLedgerAndClient(flagCaptionsLedger)
	if err != nil {
		return err
	}
	defer cleanup()

	ctx := context.Background()
	out := cmd.OutOrStdout()

	env, fsCleanup, err := captionsSetup(ctx, out, cfg, l, client, flagCaptionsDir)
	if err != nil {
		return err
	}
	defer fsCleanup()

	matches, attached, err := captionsCollectAndMatch(ctx, cmd, env, cfg)
	if err != nil {
		return err
	}
	if len(matches) == 0 && attached == 0 {
		fmt.Fprintf(out, "No subtitle files found under %s\n", flagCaptionsDir)
		return nil
	}

	sum := subs.Summarize(matches, attached)
	if err := subs.PrintReport(out, matches, sum, flagCaptionsCandidates); err != nil {
		return err
	}
	if flagCaptionsJSON != "" {
		f, err := os.Create(flagCaptionsJSON)
		if err != nil {
			return err
		}
		defer func() { _ = f.Close() }()
		if err := subs.WriteJSON(f, matches, sum); err != nil {
			return err
		}
		fmt.Fprintf(out, "\nFull result written to %s\n", flagCaptionsJSON)
	}
	fmt.Fprintln(out, "\nNothing was moved. Use `custodian captions apply --dir ... --commit` to place these.")
	return nil
}

func runCaptionsApply(cmd *cobra.Command, _ []string) error {
	cfg, l, client, cleanup, err := loadLedgerAndClient(flagCaptionsLedger)
	if err != nil {
		return err
	}
	defer cleanup()

	ctx := context.Background()
	out := cmd.OutOrStdout()

	env, fsCleanup, err := captionsSetup(ctx, out, cfg, l, client, flagCaptionsDir)
	if err != nil {
		return err
	}
	defer fsCleanup()

	flagCaptionsCandidates = 3
	matches, attached, err := captionsCollectAndMatch(ctx, cmd, env, cfg)
	if err != nil {
		return err
	}

	plan := env.plan(matches, cfg, client, flagCaptionsIncludeLikely)
	mode := "DRY RUN"
	if flagCaptionsCommit {
		mode = "COMMIT"
	}
	fmt.Fprintf(out, "=== captions apply (%s) ===\n", mode)
	fmt.Fprintf(out, "  already attached: %d\n", attached)
	fmt.Fprintf(out, "  to place:         %d\n", len(plan.Moves))
	fmt.Fprintf(out, "  left alone:       %d\n", len(plan.Skipped))
	for _, m := range plan.Moves {
		fmt.Fprintf(out, "  [%s] %s\n      → %s\n", m.Verdict, pathmap.Base(m.SrcStash), m.DstStash)
	}
	for _, s := range plan.Skipped {
		fmt.Fprintf(out, "  (skip: %s) %s\n", s.Reason, pathmap.Base(s.SrcStash))
	}
	if len(plan.Moves) == 0 {
		return nil
	}
	if !flagCaptionsCommit {
		fmt.Fprintln(out, "\nDry run. Re-run with --commit to move these.")
		return nil
	}

	// The library backend is opened on first use, and reading a local folder
	// of subtitles never used it. Open it now, so a NAS that cannot be reached
	// is one error before the prompt rather than a FAIL line per subtitle.
	if err := sidecar.Connect(ctx, env.libFS); err != nil {
		return fmt.Errorf("%w\n\nRun `custodian doctor` to diagnose", err)
	}

	ok, err := confirm.PromptYES(os.Stdin, out, confirm.Summary{
		Server:     serverLabel,
		Action:     "move subtitle files",
		GroupCount: len(plan.Moves),
		SceneCount: len(plan.Moves),
	}, flagCaptionsYes)
	if err != nil || !ok {
		return err
	}

	runCtx, release := interruptible(cmd)
	defer release()
	res, placeErr := env.place(runCtx, l, cfg, plan.Moves, nil)
	fmt.Fprintf(out, "\nmoved:   %d\n", len(res.Moved))
	fmt.Fprintf(out, "skipped: %d\n", len(res.Skipped))
	fmt.Fprintf(out, "failed:  %d\n", len(res.Failed))
	for _, s := range res.Skipped {
		fmt.Fprintf(out, "  skip %s: %s\n", pathmap.Base(s.Move.SrcStash), s.Reason)
	}
	for _, f := range res.Failed {
		fmt.Fprintf(out, "  FAIL %s: %v\n", pathmap.Base(f.Move.SrcStash), f.Err)
	}
	if len(res.Moved) > 0 && !cfg.UsesCove() {
		fmt.Fprintln(out, "\nRun a Stash scan over the affected folders so the captions attach.")
	}
	return placeErr
}

func (env *captionsEnv) plan(matches []subs.Match, cfg *config.Config, client server.Server, likely bool) subs.Plan {
	plan := subs.BuildPlacement(matches, env.mp, likely)
	if _, fixed := client.(server.NoRename); fixed {
		plan = keepNames(plan, serverName(cfg), env.srcFS != env.libFS)
	}
	return plan
}

// placed is what became of the subtitles of one run.
type placed struct {
	sidecar.Result
	runID int64
}

// place moves subtitles to their videos, each on record in the mutation log
// before it moves. It ends between two files when ctx does, or when the log
// cannot be written; what it did until then is in the result.
func (env *captionsEnv) place(ctx context.Context, l *ledger.Ledger, cfg *config.Config, moves []subs.Placement, each func()) (res placed, err error) {
	mover, err := sidecar.NewMover(env.libFS, env.mp, cfg.Sidecars.Extensions)
	if err != nil {
		return res, err
	}
	// Subtitles may live on a different machine from the library; the mover
	// streams across the two when they differ.
	mover = mover.WithSource(env.srcFS)
	saved := context.WithoutCancel(ctx)
	runID, err := l.BeginRun(saved, "captions", "")
	if err != nil {
		return res, err
	}
	res.runID = runID
	defer func() {
		notes := fmt.Sprintf("subtitles placed %d, skipped %d, failed %d", len(res.Moved), len(res.Skipped), len(res.Failed))
		if ferr := l.FinishRun(saved, runID, ledger.RunSummary{Notes: notes}); err == nil {
			err = ferr
		}
	}()
	for _, p := range moves {
		if err := ctx.Err(); err != nil {
			return res, fmt.Errorf("captions: stopped: %w", err)
		}
		id, err := l.AppendMutation(saved, ledger.Mutation{RunID: runID, Kind: "caption", Target: "scene " + p.SceneID, From: p.SrcStash, To: p.DstStash})
		if err != nil {
			return res, err
		}
		one := mover.Apply(saved, subs.Plan{Moves: []subs.Placement{p}}.PlannedMoves())
		note := ""
		switch {
		case len(one.Skipped) > 0:
			note = "skipped: " + one.Skipped[0].Reason
		case len(one.Failed) > 0:
			note = one.Failed[0].Err.Error()
		}
		res.Moved = append(res.Moved, one.Moved...)
		res.Skipped = append(res.Skipped, one.Skipped...)
		res.Failed = append(res.Failed, one.Failed...)
		if err := l.MarkMutation(saved, id, note == "", note); err != nil {
			return res, err
		}
		if each != nil {
			each()
		}
	}
	return res, nil
}

// keepNames leaves alone, as not possible, every placement a server that
// cannot rename or receive a file (Cove) would have to make: one from this
// machine, or one that names the subtitle anew.
func keepNames(plan subs.Plan, name string, local bool) subs.Plan {
	var kept []subs.Placement
	for _, m := range plan.Moves {
		why := ""
		switch {
		case local:
			why = "the subtitle is on this machine, and " + name + " cannot take a file in"
		case pathmap.Base(m.SrcStash) != pathmap.Base(m.DstStash):
			why = "it would have to be renamed " + pathmap.Base(m.DstStash) + ", and " + name + " cannot rename a file"
		}
		if why == "" {
			kept = append(kept, m)
			continue
		}
		plan.Skipped = append(plan.Skipped, subs.SkippedPlacement{SrcStash: m.SrcStash, Reason: "not possible on " + name + ": " + why})
	}
	plan.Moves = kept
	return plan
}
