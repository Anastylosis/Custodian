package cli

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"time"

	"github.com/Anastylosis/Custodian/internal/catalog"
	"github.com/Anastylosis/Custodian/internal/config"
	"github.com/Anastylosis/Custodian/internal/confirm"
	"github.com/Anastylosis/Custodian/internal/ledger"
	"github.com/Anastylosis/Custodian/internal/refresh"
	"github.com/Anastylosis/Custodian/internal/server"
	stash "github.com/Anastylosis/stash-go"
	"github.com/spf13/cobra"
)

// refreshChoice is what a refresh is told.
type refreshChoice struct {
	what, create, overwrite, endpoints, skipTags, genders, notGenders []string
	// videos limits it to these, and to what they need.
	videos []string
}

var (
	refreshPick            refreshChoice
	flagRefreshMaxAge      time.Duration
	flagRefreshFor         time.Duration
	flagRefreshLimit       int
	flagRefreshMaxChanges  int
	flagRefreshDifferences bool
	flagRefreshJSON        bool
	flagRefreshCommit      bool
	flagRefreshYes         bool
	flagRefreshLedger      string
)

// boxPause is between two questions to a stash-box; none in tests.
var boxPause = 200 * time.Millisecond

func newRefreshCmd() *cobra.Command {
	refreshPick = refreshChoice{}
	cmd := &cobra.Command{
		Use:   "refresh [video id...]",
		Short: "Bring details in step with the stash-boxes",
		Long: `Asks the stash-boxes your library is linked to what they say today, and brings
over what changed there: of videos the title, date, details, studio, performers
and tags, and the details of the performers, studios and tags themselves. What
is missing in the library is made.

It remembers what each box said the last time, so it can tell a change made on
the box from one made by you. What you changed stays, and is listed with
--differences. What you took off a video stays off. A tag or performer the box
took off goes, unless another box still lists it. The first time there is
nothing to remember: it only adds and fills in, and lists what is different.

Without --commit it changes nothing. The answers are kept either way, so the run
after is quick. Asking takes about half a second for each video, performer,
studio and tag: stop it whenever you like, or give it a time with --for, and the
next one goes on from there.

To keep a library in step, have cron, systemd or the Windows Task Scheduler run
"custodian refresh --commit --yes" once a month; MANUAL.md has examples.
"custodian undo --run" takes a run back.`,
		RunE: runRefresh,
	}
	f := cmd.Flags()
	f.StringSliceVar(&refreshPick.what, "what", refresh.Usual, "what to keep in step: "+strings.Join(refresh.All, ", ")+", or all")
	f.StringSliceVar(&refreshPick.create, "create", refresh.Creatable, "what to make when the library does not have it: "+strings.Join(refresh.Creatable, ", ")+", or none")
	genderFlags(f, &refreshPick.genders, &refreshPick.notGenders)
	f.StringSliceVar(&refreshPick.endpoints, "endpoint", nil, "the stash-boxes to go by, by address or name, the most trusted first (default: all the server has, in its order)")
	f.StringSliceVar(&refreshPick.skipTags, "skip-tags", nil, "tags never to add or take off")
	f.StringSliceVar(&refreshPick.overwrite, "overwrite", nil, "where the box is right even if you changed it, in the words of --what")
	f.DurationVar(&flagRefreshMaxAge, "max-age", 24*time.Hour, "go by answers up to this old instead of asking again")
	f.DurationVar(&flagRefreshFor, "for", 0, "stop asking after this long, e.g. 2h, and go on with the answers there are")
	f.IntVar(&flagRefreshLimit, "limit", 20, "changes printed per kind (0 = all)")
	f.IntVar(&flagRefreshMaxChanges, "max-changes", 0, "change nothing when more entries than this would change (0 = no limit)")
	f.BoolVar(&flagRefreshDifferences, "differences", false, "list what is different and stays as you have it")
	f.BoolVar(&flagRefreshJSON, "json", false, "print the plan as JSON, and do nothing")
	f.BoolVar(&flagRefreshCommit, "commit", false, "actually make the changes")
	f.BoolVar(&flagRefreshYes, "yes", false, "skip the interactive YES prompt (still needs --commit)")
	f.StringVar(&flagRefreshLedger, "ledger", "", ledgerFlagUsage)
	return cmd
}

// libraryOf reads and writes the performers, studios and tags of a server.
func libraryOf(client server.Server) (catalog.Library, error) {
	switch c := client.(type) {
	case catalog.Library:
		return c, nil
	case *stash.Client:
		return catalog.Stash{Client: c, Pause: boxPause}, nil
	}
	return nil, errors.New("this media server's performers, studios and tags cannot be changed")
}

func refreshDeps(client server.Server, l *ledger.Ledger) (refresh.Deps, error) {
	lib, err := libraryOf(client)
	pause := boxPause
	if pause == 0 {
		pause = -1
	}
	return refresh.Deps{Client: client, Lib: lib, Ledger: l, Pause: pause}, err
}

// sourcesOf are the stash-boxes chosen, or all.
func sourcesOf(ctx context.Context, client server.Server, chosen []string) ([]string, error) {
	boxes, err := client.StashBoxes(ctx)
	if err != nil {
		return nil, fmt.Errorf("listing stash-boxes: %w", err)
	}
	if len(boxes) == 0 {
		return nil, errors.New("the server has no stash-box set up (on Cove, a metadata server), so there is nobody to ask")
	}
	var out, have []string
	for _, b := range boxes {
		have = append(have, cmp.Or(b.Name, b.Endpoint))
		if len(chosen) == 0 {
			out = append(out, b.Endpoint)
		}
	}
	for _, c := range chosen {
		if c = strings.TrimSpace(c); c == "" {
			continue
		}
		i := slices.IndexFunc(boxes, func(b stash.StashBox) bool { return b.Endpoint == c || strings.EqualFold(b.Name, c) })
		if i < 0 {
			return nil, fmt.Errorf("the server has no stash-box %q; it has %s", c, strings.Join(have, ", "))
		}
		if !slices.Contains(out, boxes[i].Endpoint) {
			out = append(out, boxes[i].Endpoint)
		}
	}
	return out, nil
}

// refreshWorld reads the choice, the library and the answers there are.
func refreshWorld(ctx context.Context, cfg *config.Config, d refresh.Deps, c refreshChoice, said func(string)) (w refresh.World, err error) {
	if w.What, err = refresh.Pick("--what", c.what, refresh.All); err != nil {
		return w, err
	}
	if len(w.What) == 0 {
		return w, errors.New("--what names nothing to keep in step")
	}
	if w.Create, err = refresh.Pick("--create", c.create, refresh.Creatable); err != nil {
		return w, err
	}
	if w.Overwrite, err = refresh.Pick("--overwrite", c.overwrite, refresh.All); err != nil {
		return w, err
	}
	if w.Genders, err = gendersOf(cfg, c.genders, c.notGenders); err != nil {
		return w, err
	}
	w.SkipTags = c.skipTags
	if w.Sources, err = sourcesOf(ctx, d.Client, c.endpoints); err != nil {
		return w, err
	}
	if len(c.videos) > 0 {
		// What they refer to is not refreshed along with them.
		w.What = slices.DeleteFunc(w.What, func(s string) bool { return strings.HasSuffix(s, "-details") })
		if len(w.What) == 0 {
			return w, errors.New("with video ids, --what needs something of videos")
		}
	}
	said("reading the library")
	w.Items = map[catalog.Kind][]catalog.Entry{}
	for _, kind := range []catalog.Kind{catalog.Tag, catalog.Studio, catalog.Performer} {
		said("  " + string(kind) + "s")
		if w.Items[kind], err = d.Lib.Entries(ctx, kind); err != nil {
			return w, fmt.Errorf("reading the %ss: %w", kind, err)
		}
	}
	if refresh.Covers(w.What, catalog.Video) {
		if w.Items[catalog.Video], err = refreshVideos(ctx, cfg, d, c.videos, said); err != nil {
			return w, err
		}
	}
	w.Answers, err = refresh.Load(ctx, d.Ledger)
	return w, err
}

// refreshVideos reads the videos that are to stay in the library.
func refreshVideos(ctx context.Context, cfg *config.Config, d refresh.Deps, ids []string, said func(string)) ([]catalog.Entry, error) {
	if len(ids) > 0 {
		var out []catalog.Entry
		for _, id := range ids {
			sc, found, err := d.Client.FindScene(ctx, id)
			if err != nil {
				return nil, err
			}
			if !found {
				return nil, fmt.Errorf("there is no video %s", id)
			}
			out = append(out, catalog.OfScene(sc))
		}
		return out, nil
	}
	leaving, err := d.Ledger.DuplicateLoserSceneIDs(ctx)
	if err != nil {
		return nil, err
	}
	rules := keeperRules(cfg)
	var out []catalog.Entry
	const perPage = 500
	for page := 1; ; page++ {
		some, total, err := d.Client.FindScenes(ctx, stash.SceneFilter{}, page, perPage)
		if err != nil {
			return nil, fmt.Errorf("reading the videos: %w", err)
		}
		said(fmt.Sprintf("  videos: %d of %d", min(page*perPage, total), total))
		for i := range some {
			e := catalog.OfScene(&some[i])
			if len(e.Links) > 0 && !leaving[e.ID] && (e.Path == "" || !rules.Quarantined(e.Path)) {
				out = append(out, e)
			}
		}
		if len(some) == 0 || page*perPage >= total {
			return out, nil
		}
	}
}

func runRefresh(cmd *cobra.Command, ids []string) error {
	wrap := func(err error) error {
		if err == nil {
			return nil
		}
		return fmt.Errorf("refresh: %w", err)
	}
	cfg, l, client, cleanup, err := loadLedgerAndClient(flagRefreshLedger)
	if err != nil {
		return err
	}
	defer cleanup()
	d, err := refreshDeps(client, l)
	if err != nil {
		return wrap(err)
	}
	ctx, release := interruptible(cmd)
	defer release()
	progress, out := cmd.ErrOrStderr(), cmd.OutOrStdout()
	refreshPick.videos = ids
	w, err := refreshWorld(ctx, cfg, d, refreshPick, func(s string) { fmt.Fprintln(progress, s) })
	if err != nil {
		return wrap(err)
	}

	askCtx := ctx
	if flagRefreshFor > 0 {
		var cancel context.CancelFunc
		askCtx, cancel = context.WithTimeout(ctx, flagRefreshFor)
		defer cancel()
	}
	// A box that does not answer must not keep the others from being asked; its
	// entries are left alone.
	// Answers are dated to the second.
	fresh := time.Now().Add(-flagRefreshMaxAge).Truncate(time.Second)
	if flagRefreshMaxAge <= 0 {
		w.Forget(time.Now().Add(time.Hour))
	}
	askErr := refresh.Ask(askCtx, d, &w, fresh, asking(progress))
	if ctx.Err() != nil {
		fmt.Fprintln(progress, "stopped; the answers so far are kept, and the next refresh goes on from there")
		return nil
	}
	if askCtx.Err() != nil {
		fmt.Fprintln(progress, "time is up; the next refresh asks about the rest")
		askErr = nil
	}
	w.Forget(fresh)
	plan := refresh.Make(w)
	if len(plan.New) > 0 {
		say := throttled(progress)
		if err := refresh.Detail(ctx, d, w, plan, func(done, of int) {
			say(done == of, "asked about %d of %d to be made", done, of)
		}); err != nil {
			return wrap(errors.Join(askErr, err))
		}
	}
	if flagRefreshJSON {
		if err := json.NewEncoder(out).Encode(planJSON(plan, w)); err != nil {
			return err
		}
		return wrap(askErr)
	}
	fmt.Fprintf(out, "going by: %s\n", strings.Join(w.Sources, ", "))
	if s := w.Genders.String(); s != "" {
		fmt.Fprintf(out, "performers: %s\n", s)
	}
	fmt.Fprint(out, plan.Format(flagRefreshLimit, flagRefreshDifferences))
	changes := plan.Acting()
	if flagRefreshMaxChanges > 0 && changes > flagRefreshMaxChanges {
		return wrap(errors.Join(askErr, fmt.Errorf("%d entries would change, more than --max-changes %d allows, so nothing was changed", changes, flagRefreshMaxChanges)))
	}
	return wrap(errors.Join(askErr, carryOut(ctx, cmd, d, plan, carry{commit: flagRefreshCommit, yes: flagRefreshYes, action: "refresh the details of"})))
}

// asking says how far the questions are.
func asking(progress io.Writer) func(catalog.Kind, string, int, int) {
	say := throttled(progress)
	return func(kind catalog.Kind, endpoint string, done, of int) {
		if done == 0 {
			fmt.Fprintf(progress, "asking %s about %s\n", endpoint, refresh.Plural(of, string(kind)))
			return
		}
		say(done == of, "  asked about %d of %d", done, of)
	}
}

type carry struct {
	commit, yes, undo bool
	action            string
}

// carryOut does a plan that was shown, once it is agreed to.
func carryOut(ctx context.Context, cmd *cobra.Command, d refresh.Deps, plan *refresh.Plan, c carry) error {
	out := cmd.OutOrStdout()
	changes := plan.Acting()
	if !c.commit {
		if changes > 0 {
			fmt.Fprint(out, "\nDRY RUN: nothing was changed. Add --commit to do it.\n")
		} else {
			fmt.Fprint(out, "\nnothing to change\n")
		}
		return nil
	}
	if changes > 0 {
		ok, err := confirm.PromptYES(cmd.InOrStdin(), out, confirm.Summary{Action: c.action, EntryCount: changes, MakeCount: len(plan.New), Server: serverLabel}, c.yes)
		if err != nil || !ok {
			return err
		}
	}
	say, done := throttled(cmd.ErrOrStderr()), 0
	rep, err := refresh.Apply(ctx, d, plan, refresh.Options{Undo: c.undo, Each: func() {
		done++
		say(done == changes, "done %d of %d", done, changes)
	}})
	for _, r := range rep.Results {
		name := strings.TrimSpace(string(r.Kind) + " " + r.ID + " " + r.Title)
		if r.Err != "" {
			fmt.Fprintf(out, "FAILED: %s: %s\n", name, r.Err)
		}
		if r.Stale {
			fmt.Fprintf(out, "left: %s changed since it was looked at\n", name)
		}
		for _, n := range r.Notes {
			fmt.Fprintf(out, "%s: %s\n", name, n)
		}
	}
	fmt.Fprintf(out, "\nchanged: %d, made: %d, removed: %d, left alone: %d, failed: %d\n", rep.Changed, rep.Made, rep.Deleted, rep.Left, rep.Failed)
	if rep.RunID != 0 && !c.undo {
		fmt.Fprintf(out, "to take it back: custodian undo --run %d\n", rep.RunID)
	}
	if err == nil && rep.Failed > 0 {
		err = fmt.Errorf("%d could not be changed", rep.Failed)
	}
	return err
}

func undoRefresh(cmd *cobra.Command, client server.Server, l *ledger.Ledger, runID int64) error {
	d, err := refreshDeps(client, l)
	if err != nil {
		return err
	}
	ctx, release := interruptible(cmd)
	defer release()
	plan, err := refresh.Undo(ctx, d, runID)
	if err != nil {
		return err
	}
	fmt.Fprint(cmd.OutOrStdout(), plan.Format(20, false))
	return carryOut(ctx, cmd, d, plan, carry{commit: flagUndoCommit, yes: flagUndoYes, undo: true, action: "take back the refresh of"})
}

type refreshChangeJSON struct {
	Kind    catalog.Kind         `json:"kind"`
	ID      string               `json:"id"`
	Title   string               `json:"title"`
	Path    string               `json:"path,omitempty"`
	Changes []refresh.Edit       `json:"changes,omitempty"`
	Differ  []refresh.Difference `json:"differ,omitempty"`
	NotDone []string             `json:"not_done,omitempty"`
}

type refreshMadeJSON struct {
	Kind     catalog.Kind `json:"kind"`
	Name     string       `json:"name"`
	Endpoint string       `json:"endpoint"`
	Gender   string       `json:"gender,omitempty"`
}

type refreshJSON struct {
	Sources []string                        `json:"sources"`
	Genders string                          `json:"genders,omitempty"`
	Counts  map[catalog.Kind]*refresh.Count `json:"counts"`
	Changes []refreshChangeJSON             `json:"changes"`
	Made    []refreshMadeJSON               `json:"to_make"`
}

func planJSON(p *refresh.Plan, w refresh.World) refreshJSON {
	out := refreshJSON{Sources: w.Sources, Genders: w.Genders.String(), Counts: p.Counts, Changes: []refreshChangeJSON{}, Made: []refreshMadeJSON{}}
	for _, c := range p.Changes {
		out.Changes = append(out.Changes, refreshChangeJSON{c.Kind, c.ID, c.Title, c.Path, c.Edits, c.Differ, c.Left})
	}
	for _, n := range p.New {
		out.Made = append(out.Made, refreshMadeJSON{n.Kind, n.Name(), n.Endpoint, n.Text["gender"]})
	}
	return out
}
