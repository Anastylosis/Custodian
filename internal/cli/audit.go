package cli

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"slices"
	"strings"
	"time"

	"github.com/Anastylosis/Custodian/internal/audit"
	"github.com/Anastylosis/Custodian/internal/canonical"
	"github.com/Anastylosis/Custodian/internal/config"
	"github.com/Anastylosis/Custodian/internal/ledger"
	"github.com/Anastylosis/Custodian/internal/server"
	"github.com/Anastylosis/Custodian/internal/sidecar"
	stash "github.com/Anastylosis/stash-go"
	"github.com/spf13/cobra"
)

var (
	flagAuditLedger    string
	flagAuditChecks    string
	flagAuditPerformer string
	flagAuditGenders   []string
	flagAuditNotGender []string
	flagAuditLimit     int
	flagAuditJSON      bool
	flagAuditLookup    bool
	flagAuditRefresh   bool
	flagAuditEndpoint  string
	flagAuditFiles     string
	flagAuditFor       time.Duration
	flagAuditOKList    bool
	flagAuditOKRemove  bool
)

const (
	filesQuick = "quick"
	filesFull  = "full"
)

// auditWorkers is how many files' headers are read at a time.
const auditWorkers = 8

func newAuditCmd() *cobra.Command {
	var checks strings.Builder
	for _, c := range audit.Checks {
		fmt.Fprintf(&checks, "  %-18s %s\n", c.Name, c.What)
	}
	cmd := &cobra.Command{
		Use:   "audit",
		Short: "Report details and files that look wrong, changing nothing",
		Long: `Holds what the library says about each video against other sources: the
stash-box entry it is linked to, its file name, and the file itself. It prints
the differences and changes nothing, in the library or anywhere else. It does
not say who is right: stash-boxes are wrong too.

The checks:
` + checks.String() + `
It reads the ledger, so run "custodian sync" first. The stash-box's answers
come from "custodian audit --lookup", which asks about every linked video once
and keeps the answers: about a third of a second each, so hours for a large
library. Stop it whenever you like, or give it a time with --for; the next one
goes on from there.

--files checks the files themselves, and needs sidecars.access to reach the
library's disk. The quick check compares the sizes in each file's header with
the file and finds cut downloads. --files=full plays every file to the end with
ffmpeg, which finds damage in the middle too and takes as long as reading the
whole library. Both keep their results and only look at new, changed and
damaged files the next time.

A finding that is no mistake can be settled with "custodian audit ok", and one
that is can be corrected with "custodian audit fix".`,
		Args: cobra.NoArgs,
		RunE: runAudit,
	}
	f := cmd.Flags()
	f.StringVar(&flagAuditChecks, "check", "", "only these checks, comma-separated")
	f.StringVar(&flagAuditPerformer, "performer", "", "only videos listing this performer, by name or alias")
	genderFlags(f, &flagAuditGenders, &flagAuditNotGender)
	f.IntVar(&flagAuditLimit, "limit", 20, "findings printed per check (0 = all)")
	f.BoolVar(&flagAuditJSON, "json", false, "emit every finding as JSON")
	f.BoolVar(&flagAuditLookup, "lookup", false, "first ask the stash-box about linked videos it has not been asked about")
	f.BoolVar(&flagAuditRefresh, "refresh", false, "with --lookup, ask about all of them again")
	f.StringVar(&flagAuditEndpoint, "endpoint", "", "with --lookup, ask only this stash-box (default: sources.stash_box_endpoint, or all the server has)")
	f.StringVar(&flagAuditFiles, "files", "", "first check the files for damage: quick or full")
	f.Lookup("files").NoOptDefVal = filesQuick
	f.DurationVar(&flagAuditFor, "for", 0, "stop --lookup and --files after this long, e.g. 2h, and report")
	f.StringVar(&flagAuditLedger, "ledger", "", ledgerFlagUsage)
	cmd.AddCommand(newAuditOKCmd(), newAuditFixCmd())
	return cmd
}

func newAuditOKCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "ok <id> <check>",
		Short: "Settle a finding that is no mistake",
		Long: `Keeps a finding of "custodian audit" out of later reports: "this is right as it
is". It names the finding by the id and the check it was printed with. When
either side changes what it says, the finding comes back.

--list prints what has been settled, and --remove takes one back.`,
		Args: cobra.MaximumNArgs(2),
		RunE: runAuditOK,
	}
	cmd.Flags().BoolVar(&flagAuditOKList, "list", false, "print the settled findings")
	cmd.Flags().BoolVar(&flagAuditOKRemove, "remove", false, "take a settled finding back")
	cmd.Flags().StringVar(&flagAuditLedger, "ledger", "", ledgerFlagUsage)
	return cmd
}

func auditChecks(s string) ([]string, error) {
	var out, names []string
	for _, c := range audit.Checks {
		names = append(names, c.Name)
	}
	for _, c := range splitVerdicts(s) {
		if !slices.Contains(names, c) {
			return nil, fmt.Errorf("audit: no check is called %q; there are %s", c, strings.Join(names, ", "))
		}
		out = append(out, c)
	}
	return out, nil
}

func runAudit(cmd *cobra.Command, _ []string) error {
	only, err := auditChecks(flagAuditChecks)
	if err != nil {
		return err
	}
	if flagAuditFiles != "" && flagAuditFiles != filesQuick && flagAuditFiles != filesFull {
		return fmt.Errorf("audit: --files is %s or %s, not %q", filesQuick, filesFull, flagAuditFiles)
	}
	given := cmd.Flags().Changed
	if (given("refresh") || given("endpoint")) && !flagAuditLookup {
		return errors.New("audit: --refresh and --endpoint go with --lookup")
	}
	if given("for") && !flagAuditLookup && flagAuditFiles == "" {
		return errors.New("audit: --for goes with --lookup or --files")
	}
	cfg, l, client, cleanup, err := loadLedgerAndClient(flagAuditLedger)
	if err != nil {
		return err
	}
	defer cleanup()
	genders, err := gendersOf(cfg, flagAuditGenders, flagAuditNotGender)
	if err != nil {
		return fmt.Errorf("audit: %w", err)
	}

	ctx := context.Background()
	runCtx, release := interruptible(cmd)
	defer release()
	if flagAuditFor > 0 {
		var cancel context.CancelFunc
		runCtx, cancel = context.WithTimeout(runCtx, flagAuditFor)
		defer cancel()
	}
	progress := cmd.ErrOrStderr()
	world, err := auditWorld(ctx, cfg, l, client)
	if err != nil {
		return err
	}
	world.Only, world.Performer, world.Genders = only, flagAuditPerformer, genders

	if flagAuditLookup {
		if err := auditLookup(runCtx, progress, cfg, l, client, world); err != nil {
			return err
		}
		if world.Entries, err = l.Entries(ctx); err != nil {
			return err
		}
	}
	if flagAuditFiles != "" && runCtx.Err() == nil {
		if err := auditFiles(runCtx, progress, cfg, l, client, world, flagAuditFiles == filesFull); err != nil {
			return err
		}
		if world.Files, err = l.FileChecks(ctx); err != nil {
			return err
		}
	}

	rep := audit.Run(world)
	if len(only) == 0 && flagAuditPerformer == "" {
		id, err := l.BeginRun(ctx, "audit", "")
		if err != nil {
			return err
		}
		if err := l.FinishRun(ctx, id, ledger.RunSummary{ScenesSeen: rep.Scenes, FilesSeen: rep.Files, Notes: auditNotes(rep)}); err != nil {
			return err
		}
	}
	out := cmd.OutOrStdout()
	if flagAuditJSON {
		enc := json.NewEncoder(out)
		enc.SetIndent("", "  ")
		if rep.Findings == nil {
			rep.Findings = []audit.Finding{}
		}
		return enc.Encode(rep)
	}
	fmt.Fprint(out, formatAudit(rep, flagAuditLimit))
	return nil
}

func auditNotes(rep audit.Report) string {
	return fmt.Sprintf("%d findings; %d of %d linked videos and %d of %d files checked", len(rep.Findings), rep.Answered, rep.Linked, rep.Files, rep.AllFiles)
}

// auditWorld reads all the audit looks at.
func auditWorld(ctx context.Context, cfg *config.Config, l *ledger.Ledger, client server.Server) (w audit.World, err error) {
	if w.Scenes, err = l.AuditScenes(ctx); err != nil {
		return w, err
	}
	if w.Entries, err = l.Entries(ctx); err != nil {
		return w, err
	}
	if w.Files, err = l.FileChecks(ctx); err != nil {
		return w, err
	}
	if w.Settled, err = l.AuditOKs(ctx); err != nil {
		return w, err
	}
	if w.Leaving, err = l.DuplicateLoserSceneIDs(ctx); err != nil {
		return w, err
	}
	rules := keeperRules(cfg)
	w.Scenes = slices.DeleteFunc(w.Scenes, func(s ledger.AuditScene) bool {
		return len(s.Files) > 0 && rules.Quarantined(s.Files[0].Path)
	})
	const perPage = 1000
	for page := 1; ; page++ {
		ps, total, err := client.FindPerformers(ctx, stash.PerformerFilter{}, page, perPage)
		if err != nil {
			return w, fmt.Errorf("audit: reading the performers: %w", err)
		}
		for _, p := range ps {
			w.People = append(w.People, audit.Person{ID: p.ID, Name: p.Name, Disambiguation: p.Disambiguation, Gender: p.Gender, Aliases: p.Aliases, StashIDs: auditRefs(p.StashIDs)})
		}
		if len(ps) == 0 || page*perPage >= total {
			break
		}
	}
	for page := 1; ; page++ {
		ss, total, err := client.FindStudios(ctx, stash.StudioFilter{}, page, perPage)
		if err != nil {
			return w, fmt.Errorf("audit: reading the studios: %w", err)
		}
		for _, s := range ss {
			h := audit.House{ID: s.ID, Name: s.Name, Aliases: s.Aliases, StashIDs: auditRefs(s.StashIDs)}
			if s.ParentStudio != nil {
				h.ParentID = s.ParentStudio.ID
			}
			w.Studios = append(w.Studios, h)
		}
		if len(ss) == 0 || page*perPage >= total {
			break
		}
	}
	return w, nil
}

func auditRefs(ids []stash.StashID) (out []ledger.StashIDRef) {
	for _, id := range ids {
		out = append(out, ledger.StashIDRef{Endpoint: id.Endpoint, StashID: id.ID})
	}
	return out
}

// auditLookup asks the stash-boxes about the linked scenes, and keeps each
// answer as it comes. Running out of time is no error.
func auditLookup(ctx context.Context, progress io.Writer, cfg *config.Config, l *ledger.Ledger, client server.Server, w audit.World) error {
	var endpoints []string
	if e := cmp.Or(flagAuditEndpoint, cfg.Sources.StashBoxEndpoint); e != "" {
		endpoints = []string{e}
	} else {
		boxes, err := client.StashBoxes(ctx)
		if err != nil {
			return fmt.Errorf("audit: listing stash-boxes: %w", err)
		}
		if len(boxes) == 0 {
			return errors.New("audit: the server has no stash-box set up (on Cove, a metadata server), so there is nobody to ask")
		}
		for _, b := range boxes {
			endpoints = append(endpoints, b.Endpoint)
		}
	}
	before := ""
	if flagAuditRefresh {
		before = time.Now().UTC().Add(time.Second).Format(time.RFC3339)
	}
	picked := audit.Covered(w)
	for _, endpoint := range endpoints {
		ids, err := l.ScenesWithoutEntry(ctx, endpoint, before)
		if err != nil {
			return stopped(ctx, err)
		}
		ids = slices.DeleteFunc(ids, func(id string) bool { return picked[id] == nil })
		if len(ids) == 0 {
			continue
		}
		fmt.Fprintf(progress, "asking %s about %d linked videos\n", endpoint, len(ids))
		say := throttled(progress)
		done := 0
		_, err = canonical.StashBoxSource{Client: client, Endpoint: endpoint}.Each(ctx, ids, func(id string, answers []stash.ScrapedScene) error {
			sc := picked[id]
			i := slices.IndexFunc(sc.StashIDs, func(r ledger.StashIDRef) bool { return r.Endpoint == endpoint })
			if i < 0 {
				return nil
			}
			done++
			say(done == len(ids), "  asked about %d of %d", done, len(ids))
			return l.PutEntry(context.WithoutCancel(ctx), audit.EntryOf(id, endpoint, sc.StashIDs[i].StashID, answers))
		})
		if err != nil {
			if ctx.Err() != nil {
				fmt.Fprintf(progress, "stopped after %d of %d; the next --lookup goes on from there\n", done, len(ids))
			}
			return stopped(ctx, err)
		}
	}
	return nil
}

// stopped drops the error of a run that was told to stop.
func stopped(ctx context.Context, err error) error {
	if ctx.Err() != nil {
		return nil
	}
	return err
}

// throttled prints at most every ten seconds, and the last one.
func throttled(w io.Writer) func(last bool, format string, args ...any) {
	at := time.Now()
	return func(last bool, format string, args ...any) {
		if last || time.Since(at) >= 10*time.Second {
			at = time.Now()
			fmt.Fprintf(w, format+"\n", args...)
		}
	}
}

func auditFiles(ctx context.Context, progress io.Writer, cfg *config.Config, l *ledger.Ledger, client server.Server, w audit.World, full bool) error {
	if !sidecar.ReachesVideos(cfg) {
		return errors.New("audit: --files reads the videos on the library's disk, which needs sidecars.enabled, and sidecars.access set to local or ssh")
	}
	if full {
		if _, err := exec.LookPath("ffmpeg"); err != nil {
			return errors.New("audit: --files=full needs ffmpeg on this computer, and there is none")
		}
	}
	mapper, err := pathMapper(cfg)
	if err != nil {
		return err
	}
	fs, closeFS, err := openLibraryFS(ctx, cfg, client)
	if err != nil {
		return err
	}
	defer closeFS()
	var todo []ledger.AuditFile
	var known []string
	picked, local, outside := audit.Covered(w), map[string]string{}, 0
	for _, sc := range w.Scenes {
		if picked[sc.ID] == nil {
			continue
		}
		for _, f := range sc.Files {
			at, err := mapper.ToLocal(f.Path)
			if err != nil {
				outside++
				continue
			}
			local[f.Path] = at
			i := slices.IndexFunc(w.Files[f.ID], func(c ledger.FileCheck) bool { return c.Full == full && c.Result != ledger.FileDamaged })
			if i < 0 {
				todo = append(todo, f)
			} else if len(known) < 5 {
				known = append(known, f.Path)
			}
		}
	}
	if outside > 0 {
		fmt.Fprintf(progress, "%d files are outside sidecars.path_map and stay unchecked\n", outside)
	}
	if len(todo) == 0 {
		fmt.Fprintln(progress, "every file has been checked since it last changed")
		return nil
	}
	fmt.Fprintf(progress, "checking %d files\n", len(todo))
	say, done := throttled(progress), 0
	err = audit.FileRun{
		FS: fs, Local: func(p string) string { return local[p] }, Full: full, Workers: auditWorkers, Known: known,
		Save: func(ctx context.Context, c ledger.FileCheck) error {
			return l.PutFileCheck(context.WithoutCancel(ctx), c)
		},
		Done: func(n, all, damaged int) {
			done = n
			say(n == all, "  checked %d of %d, %d damaged", n, all, damaged)
		},
	}.Check(ctx, todo)
	if err != nil && ctx.Err() != nil {
		fmt.Fprintf(progress, "stopped after %d of %d; the next one goes on from there\n", done, len(todo))
	}
	return stopped(ctx, err)
}

func formatAudit(rep audit.Report, limit int) string {
	var b strings.Builder
	for _, c := range audit.Checks {
		var fs []audit.Finding
		for _, f := range rep.Findings {
			if f.Check == c.Name {
				fs = append(fs, f)
			}
		}
		if len(fs) == 0 {
			continue
		}
		fmt.Fprintf(&b, "%s: %d — %s\n", c.Name, len(fs), c.What)
		for i, f := range fs {
			if limit > 0 && i == limit {
				fmt.Fprintf(&b, "  … and %d more (--check %s --limit 0)\n", len(fs)-i, c.Name)
				break
			}
			b.WriteString(formatFinding(f))
		}
		b.WriteByte('\n')
	}
	if slices.ContainsFunc(rep.Findings, func(f audit.Finding) bool { return !f.Fix.Empty() }) {
		b.WriteString("to correct some: custodian audit fix --check <check> [id…], a dry run\n\n")
	}
	if len(rep.Findings) == 0 {
		b.WriteString("nothing looks wrong in what was checked\n\n")
	}
	fmt.Fprintf(&b, "videos:       %d, %d of them linked to a stash-box\n", rep.Scenes, rep.Linked)
	fmt.Fprintf(&b, "checked:      %d against their stash-box entry", rep.Answered)
	if rep.Unasked > 0 {
		fmt.Fprintf(&b, "; %d not asked about yet (custodian audit --lookup)", rep.Unasked)
	}
	if rep.Silent > 0 {
		fmt.Fprintf(&b, "; %d the stash-box had no answer on", rep.Silent)
	}
	b.WriteByte('\n')
	fmt.Fprintf(&b, "files:        %d of %d checked for damage", rep.Files, rep.AllFiles)
	if rep.Unsure > 0 {
		fmt.Fprintf(&b, ", %d of them of a kind the check cannot judge", rep.Unsure)
	}
	if rep.Files == 0 {
		b.WriteString(" (custodian audit --files)")
	}
	b.WriteByte('\n')
	if rep.Settled > 0 {
		fmt.Fprintf(&b, "settled:      %d findings left out (custodian audit ok --list)\n", rep.Settled)
	}
	return b.String()
}

func formatFinding(f audit.Finding) string {
	s := "  " + f.ID
	if f.Title != "" {
		s += "  " + f.Title
	}
	if f.Path != "" {
		s += "\n      " + f.Path
	}
	s += "\n"
	if f.Here != "" {
		s += fmt.Sprintf("      here: %s\n", f.Here)
	}
	if f.There != "" {
		s += fmt.Sprintf("      %s: %s\n", f.Source, f.There)
	}
	if f.Note != "" {
		s += fmt.Sprintf("      (%s)\n", f.Note)
	}
	return s
}

func runAuditOK(cmd *cobra.Command, args []string) error {
	if flagAuditOKList == (len(args) > 0) || !flagAuditOKList && len(args) != 2 {
		return errors.New("audit ok: give the id and the check of a finding, or --list alone")
	}
	cfg, l, client, cleanup, err := loadLedgerAndClient(flagAuditLedger)
	if err != nil {
		return err
	}
	defer cleanup()
	ctx, out := context.Background(), cmd.OutOrStdout()
	settled, err := l.AuditOKs(ctx)
	if err != nil {
		return err
	}
	if flagAuditOKList {
		for _, o := range settled {
			fmt.Fprintf(out, "%s  (settled %s)\n", o.Label, o.DecidedAt)
		}
		if len(settled) == 0 {
			fmt.Fprintln(out, "no finding has been settled")
		}
		return nil
	}
	if _, err := auditChecks(args[1]); err != nil {
		return err
	}
	// The label starts with what the finding was settled by.
	name := args[0] + " " + args[1] + ":"
	if flagAuditOKRemove {
		n := 0
		for _, o := range settled {
			if !strings.HasPrefix(o.Label, name) {
				continue
			}
			if _, err := l.DeleteAuditOK(ctx, o); err != nil {
				return err
			}
			n++
			fmt.Fprintf(out, "taken back: %s\n", o.Label)
		}
		if n == 0 {
			return fmt.Errorf("audit ok: nothing is settled as %s %s; see --list", args[0], args[1])
		}
		return nil
	}
	world, err := auditWorld(ctx, cfg, l, client)
	if err != nil {
		return err
	}
	world.Only = []string{args[1]}
	found := audit.Run(world).Findings
	// A finding is worded by whom the audit leaves out: settle both.
	if world.Genders, err = gendersOf(cfg, nil, nil); err != nil {
		return fmt.Errorf("audit ok: %w", err)
	}
	found = append(found, audit.Run(world).Findings...)
	n := 0
	done := map[string]bool{}
	for _, f := range found {
		if f.ID != args[0] || done[f.Subject+f.Facts] {
			continue
		}
		done[f.Subject+f.Facts] = true
		label := name
		for _, part := range []string{f.Here, f.There} {
			if part != "" {
				label += " " + part + " |"
			}
		}
		label = strings.TrimSuffix(label, " |")
		if t := cmp.Or(f.Title, f.Path); t != "" {
			label += " — " + t
		}
		if err := l.PutAuditOK(ctx, ledger.AuditOK{Subject: f.Subject, Check: f.Check, Facts: f.Facts, Label: label}); err != nil {
			return err
		}
		n++
		fmt.Fprintf(out, "settled: %s\n", label)
	}
	if n == 0 {
		return fmt.Errorf("audit ok: there is no such finding: %s %s", args[0], args[1])
	}
	return nil
}
