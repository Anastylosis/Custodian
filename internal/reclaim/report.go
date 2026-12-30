package reclaim

import (
	"fmt"
	"path"
	"path/filepath"
	"strings"

	"github.com/Anastylosis/Custodian/internal/confirm"
)

// Report is what one Apply run did — or, in a dry run, exactly what it would
// have done, down to the mutations that were never sent.
type Report struct {
	DryRun        bool
	RunID         int64
	QuarantineDir string
	Tag           string
	MistagTag     string
	Backup        BackupStep
	Groups        []GroupReport
	Multifiles    []MultifileReport
	Mistags       []MistagReport
	// BeyondLimit counts groups not looked at because --limit was reached.
	BeyondLimit int
	// ChangesFile is where the append-only changes JSON landed, beside the
	// backup (REBUILD.md §4.4's Reversal paragraph). Empty on a dry run, or
	// if ChangesErr explains why it could not be written.
	ChangesFile string
	ChangesErr  string
}

// MistagReport is one `mistag` group's outcome: every scene tagged, no
// files moved.
type MistagReport struct {
	Signature string
	SceneIDs  []string
	Reason    string
	Tagged    bool
	Err       string
	// Plan is GroupReport.Plan for a mistag group.
	Plan string
}

// BackupStep is §4.4 step 1: the verified database backup no --commit run is
// allowed to skip.
type BackupStep struct {
	Dir      string
	File     string
	Manifest string
	Bytes    int64
	Taken    bool
	Err      string
	// OnServer: the server backs up to its own disk (Cove), and ServerFile
	// is where; File and Manifest stay empty, as there is no local copy.
	OnServer   bool
	ServerFile string
}

// changesPath is where a run's changes JSON goes: beside the local backup,
// or in Dir under the server backup's name.
func (b BackupStep) changesPath() string {
	if b.File != "" {
		return b.File + ".changes.json"
	}
	return filepath.Join(b.Dir, path.Base(b.ServerFile)) + ".changes.json"
}

// GroupReport is one candidate group's outcome: the union, the losers moved
// to quarantine, and anything that stopped either.
type GroupReport struct {
	Signature string
	Keeper    string
	Skipped   bool
	Reason    string
	Union     *UnionStep
	Losers    []LoserReport
	Notes     []string
	Errs      []string
	Bytes     int64
	Done      bool
	// Recorded says the group went on record as quarantined under this run —
	// which happens before its first write, not after its last. A group that is
	// Recorded and not Done was left part-way, and `custodian undo` finds it.
	Recorded bool
	// Plan is a digest of everything apply does to the group, for an Approval.
	// Empty when it was left alone before that was worked out.
	Plan string
}

// UnionStep is the metadata carried onto the keeper before its losers are
// taken out of the way, plus the stash ids Union had to drop.
type UnionStep struct {
	Scene     string
	Fields    []string
	Conflicts []string
	// Dropped is Conflicts as data, for the report's opening lines.
	Dropped []StashIDDrop
	// Before and After are the keeper's values for exactly the fields in
	// Fields, pre- and post-union — what the mutation log and the changes
	// JSON both record, and what `custodian undo` restores.
	Before fieldSnapshot
	After  fieldSnapshot
	// Edits is the same in words, with the names behind the ids.
	Edits []FieldEdit
}

// LoserReport is one loser scene: the tag it took and the move its primary
// file made into quarantine.
type LoserReport struct {
	SceneID string
	FileID  string
	From    string
	To      string
	Tagged  bool
	// Moved is true once moveFiles answered for the file — in a group left
	// part-way, what tells the loser that reached quarantine from the one that
	// did not. A dry run moves nothing and leaves it false.
	Moved    bool
	Bytes    int64
	Sidecars []SidecarMove
	Notes    []string
}

// SidecarMove is one companion file following its video into quarantine.
type SidecarMove struct {
	From string
	To   string
	Done bool
	Note string
	// Failed: the move was tried and errored (Note says why), as opposed to
	// skipped on purpose.
	Failed bool
}

// sidecarLine renders one sidecar move: planned, done, skipped with its
// reason, or FAILED with its error.
func sidecarLine(s SidecarMove) string {
	line := fmt.Sprintf("sidecar: %s → %s", s.From, s.To)
	switch {
	case s.Failed:
		return line + " (FAILED: " + s.Note + ")"
	case s.Note != "":
		return line + " (" + s.Note + ")"
	case !s.Done:
		return line + " (planned)"
	}
	return line
}

// sidecarTally counts moves done and failed.
func sidecarTally(moves []SidecarMove, done, failed *int) {
	for _, s := range moves {
		switch {
		case s.Failed:
			*failed++
		case s.Done:
			*done++
		}
	}
}

// SidecarCounts counts the subtitle moves of the run: done and failed.
func (r Report) SidecarCounts() (done, failed int) {
	for _, g := range r.Groups {
		for _, l := range g.Losers {
			sidecarTally(l.Sidecars, &done, &failed)
		}
	}
	for _, g := range r.Multifiles {
		for _, m := range g.Moved {
			sidecarTally(m.Sidecars, &done, &failed)
		}
	}
	return done, failed
}

// writeSidecarFailures is the loud line under a run's counts when subtitle
// moves failed: the video went, its subtitles stayed.
func writeSidecarFailures(b *strings.Builder, done, failed int, where string) {
	if failed == 0 {
		return
	}
	fmt.Fprintf(b, "SIDECARS FAILED: %d of %d subtitle moves (each marked FAILED above).\n", failed, done+failed)
	fmt.Fprintf(b, "  Their videos moved; the subtitles are still %s.\n", where)
	b.WriteString("  `custodian undo` looks for a subtitle in both places.\n")
}

// MultifileReport is one multifile group's outcome (REBUILD.md's Phase 5b):
// the file kept as the scene's primary, and every other file in that same
// scene moved to quarantine. No union, no tag — multifile is cleanup within
// one scene, not a duplicate across two.
type MultifileReport struct {
	Signature string
	SceneID   string
	Skipped   bool
	Reason    string
	// Kept is the file id evidence.MultifileGenerator's file_choice step
	// named as the survivor, and KeptPath where it lives.
	Kept     string
	KeptPath string
	// PrimarySet is true when the chosen file was not already the scene's
	// primary and SetPrimaryFile had to run.
	PrimarySet bool
	Moved      []MovedFile
	Notes      []string
	Errs       []string
	Bytes      int64
	Done       bool
	// Recorded is GroupReport.Recorded for the multifile shape.
	Recorded bool
	// Plan is GroupReport.Plan for the multifile shape.
	Plan string
}

// MovedFile is one multifile file's move into quarantine.
type MovedFile struct {
	FileID string
	From   string
	To     string
	// Moved is LoserReport.Moved for a multifile file.
	Moved    bool
	Bytes    int64
	Sidecars []SidecarMove
	Notes    []string
}

// Counts summarises a Report: groups quarantined, skipped, failed, and the
// bytes those quarantines make reclaimable once `prune` runs.
func (r Report) Counts() (done, skipped, failed int, bytes int64) {
	for _, g := range r.Groups {
		switch {
		case g.Skipped:
			skipped++
		case len(g.Errs) > 0:
			failed++
		default:
			done++
			bytes += g.Bytes
		}
	}
	return done, skipped, failed, bytes
}

// MistagCounts summarises the mistag tagging: groups tagged and groups that
// failed.
func (r Report) MistagCounts() (tagged, failed int) {
	for _, m := range r.Mistags {
		switch {
		case m.Err != "":
			failed++
		case m.Tagged:
			tagged++
		}
	}
	return tagged, failed
}

// MultifileCounts summarises the multifile groups: scenes cleaned up,
// skipped, failed, and the bytes those moves make reclaimable once `prune`
// runs.
func (r Report) MultifileCounts() (done, skipped, failed int, bytes int64) {
	for _, g := range r.Multifiles {
		switch {
		case g.Skipped:
			skipped++
		case len(g.Errs) > 0:
			failed++
		default:
			done++
			bytes += g.Bytes
		}
	}
	return done, skipped, failed, bytes
}

// Summary is the one-line form recorded as the apply run's notes.
func (r Report) Summary() string {
	done, skipped, failed, bytes := r.Counts()
	s := fmt.Sprintf("quarantined %d, skipped %d, failed %d, %s",
		done, skipped, failed, confirm.HumanBytes(bytes))
	if len(r.Multifiles) > 0 {
		mdone, mskipped, mfailed, mbytes := r.MultifileCounts()
		s += fmt.Sprintf("; multifile %d, skipped %d, failed %d, %s",
			mdone, mskipped, mfailed, confirm.HumanBytes(mbytes))
	}
	if len(r.Mistags) > 0 {
		tagged, mistagFailed := r.MistagCounts()
		s += fmt.Sprintf("; mistagged %d groups, failed %d", tagged, mistagFailed)
	}
	if done, failed := r.SidecarCounts(); failed > 0 {
		s += fmt.Sprintf("; sidecars failed %d of %d", failed, done+failed)
	}
	return s
}

// String renders the report as the plain text `custodian apply` prints.
func (r Report) String() string {
	var b strings.Builder
	fmt.Fprintf(&b, "=== custodian apply (%s) ===\n", mode(r.DryRun))
	fmt.Fprintf(&b, "quarantine: %s\n", r.QuarantineDir)
	fmt.Fprintf(&b, "tag:        %s\n", r.Tag)
	writeBackup(&b, r.Backup, r.DryRun)
	r.writeUpFront(&b)
	b.WriteString("\n")

	for _, g := range r.Groups {
		writeGroup(&b, g, r.DryRun)
	}

	done, skipped, failed, bytes := r.Counts()
	verb := "quarantined"
	if r.DryRun {
		verb = "would quarantine"
	}
	fmt.Fprintf(&b, "%s: %d groups, %s reclaimable once pruned\n", verb, done, confirm.HumanBytes(bytes))
	fmt.Fprintf(&b, "skipped:    %d groups\n", skipped)
	fmt.Fprintf(&b, "failed:     %d groups\n", failed)
	if sdone, sfailed := r.SidecarCounts(); sfailed > 0 {
		writeSidecarFailures(&b, sdone, sfailed, "beside where they were, not in "+r.QuarantineDir+" — move them there by hand, or leave them for undo")
	}

	if len(r.Multifiles) > 0 {
		b.WriteString("\nmultifile:\n")
		for _, g := range r.Multifiles {
			writeMultifile(&b, g, r.DryRun)
		}
		mdone, mskipped, mfailed, mbytes := r.MultifileCounts()
		mverb := "cleaned up"
		if r.DryRun {
			mverb = "would clean up"
		}
		fmt.Fprintf(&b, "%s: %d scenes, %s reclaimable once pruned\n", mverb, mdone, confirm.HumanBytes(mbytes))
		fmt.Fprintf(&b, "skipped:    %d scenes\n", mskipped)
		fmt.Fprintf(&b, "failed:     %d scenes\n", mfailed)
	}

	if len(r.Mistags) > 0 {
		b.WriteString("\nmistags:\n")
		for _, m := range r.Mistags {
			writeMistag(&b, m, r.MistagTag, r.DryRun)
		}
		tagged, mistagFailed := r.MistagCounts()
		mistagVerb := "tagged"
		if r.DryRun {
			mistagVerb = "would tag"
		}
		fmt.Fprintf(&b, "%s: %d groups\n", mistagVerb, tagged)
		fmt.Fprintf(&b, "failed:     %d groups\n", mistagFailed)
	}

	switch {
	case r.ChangesErr != "":
		fmt.Fprintf(&b, "\nchanges JSON: FAILED — %s\n", r.ChangesErr)
	case r.ChangesFile != "":
		fmt.Fprintf(&b, "\nchanges JSON: %s\n", r.ChangesFile)
	}
	if r.BeyondLimit > 0 {
		fmt.Fprintf(&b, "\n--limit reached: %d more group(s) not looked at\n", r.BeyondLimit)
	}

	if r.DryRun {
		b.WriteString("\nDRY RUN — nothing was sent to Stash, nothing moved on disk, and the\n")
		b.WriteString("mutation log is untouched. Re-run with --commit to act on this plan.\n")
	}
	return b.String()
}

// writeUpFront leads the report with what apply does besides quarantining:
// the mistag tagging and the stash_ids the unions drop.
func (r Report) writeUpFront(b *strings.Builder) {
	groups, scenes := 0, 0
	for _, m := range r.Mistags {
		if m.Tagged {
			groups++
			scenes += len(m.SceneIDs)
		}
	}
	WriteMistagTagging(b, r.MistagTag, groups, scenes, !r.DryRun)
	WriteStashIDDrops(b, r.StashIDDrops(), !r.DryRun)
}

// StashIDDrops lists every stash_id the run's unions dropped, or would drop.
func (r Report) StashIDDrops() []StashIDDrop {
	var out []StashIDDrop
	for _, g := range r.Groups {
		if g.Union == nil {
			continue
		}
		for _, d := range g.Union.Dropped {
			d.Signature = g.Signature
			out = append(out, d)
		}
	}
	return out
}

func mode(dryRun bool) string {
	if dryRun {
		return "DRY RUN"
	}
	return "COMMIT"
}

func writeBackup(b *strings.Builder, bk BackupStep, dryRun bool) {
	switch {
	case bk.Err != "":
		fmt.Fprintf(b, "backup:     FAILED — %s\n", bk.Err)
	case bk.Taken && bk.OnServer:
		fmt.Fprintf(b, "backup:     %s on the server (%s) — Cove keeps it on its own disk and offers no download; restore it there\n", bk.ServerFile, confirm.HumanBytes(bk.Bytes))
	case bk.Taken:
		fmt.Fprintf(b, "backup:     %s (%s)\n", bk.File, confirm.HumanBytes(bk.Bytes))
		fmt.Fprintf(b, "manifest:   %s\n", bk.Manifest)
	case dryRun && bk.OnServer:
		fmt.Fprintf(b, "backup:     would have the server back its database up to its own disk first\n")
	case dryRun:
		fmt.Fprintf(b, "backup:     would download a verified backup to %s first\n", bk.Dir)
	default:
		fmt.Fprintf(b, "backup:     not taken\n")
	}
}

func writeGroup(b *strings.Builder, g GroupReport, dryRun bool) {
	fmt.Fprintf(b, "group %s keeper %s\n", shortSignature(g.Signature), g.Keeper)
	if g.Skipped {
		fmt.Fprintf(b, "  SKIPPED: %s\n\n", g.Reason)
		return
	}
	writeUnion(b, g.Union, dryRun)
	for _, l := range g.Losers {
		writeLoser(b, l, dryRun)
	}
	for _, n := range g.Notes {
		fmt.Fprintf(b, "  note: %s\n", n)
	}
	for _, e := range g.Errs {
		fmt.Fprintf(b, "  ERROR: %s\n", e)
	}
	fmt.Fprintf(b, "  reclaimable: %s\n\n", confirm.HumanBytes(g.Bytes))
}

func writeUnion(b *strings.Builder, u *UnionStep, dryRun bool) {
	if u == nil {
		return
	}
	if len(u.Fields) == 0 {
		b.WriteString("  union:   nothing to carry over\n")
	} else {
		fmt.Fprintf(b, "  union:   %s scene %s: %s\n",
			verb(dryRun, "sceneUpdate", "would sceneUpdate"), u.Scene, strings.Join(u.Fields, ", "))
	}
	for _, c := range u.Conflicts {
		fmt.Fprintf(b, "  conflict: %s\n", c)
	}
}

func writeLoser(b *strings.Builder, l LoserReport, dryRun bool) {
	fmt.Fprintf(b, "  loser %s (%s)\n", l.SceneID, confirm.HumanBytes(l.Bytes))
	fmt.Fprintf(b, "    tag:     %s\n", verb(dryRun, "added", "would add"))
	fmt.Fprintf(b, "    move:    %s → %s\n", l.From, l.To)
	for _, s := range l.Sidecars {
		fmt.Fprintf(b, "    %s\n", sidecarLine(s))
	}
	for _, n := range l.Notes {
		fmt.Fprintf(b, "    note:    %s\n", n)
	}
}

// writeMultifile renders one multifile group's section: the file kept as
// primary, every other file moved, and the bytes those moves reclaim.
func writeMultifile(b *strings.Builder, g MultifileReport, dryRun bool) {
	fmt.Fprintf(b, "group %s scene %s\n", shortSignature(g.Signature), g.SceneID)
	if g.Skipped {
		fmt.Fprintf(b, "  SKIPPED: %s\n\n", g.Reason)
		return
	}
	fmt.Fprintf(b, "  keep:    %s (%s)\n", g.Kept, g.KeptPath)
	if g.PrimarySet {
		fmt.Fprintf(b, "  primary: %s file %s\n", verb(dryRun, "set", "would set"), g.Kept)
	}
	for _, m := range g.Moved {
		fmt.Fprintf(b, "  move:    %s (%s) → %s\n", m.From, confirm.HumanBytes(m.Bytes), m.To)
		for _, s := range m.Sidecars {
			fmt.Fprintf(b, "    %s\n", sidecarLine(s))
		}
		for _, n := range m.Notes {
			fmt.Fprintf(b, "    note:    %s\n", n)
		}
	}
	for _, n := range g.Notes {
		fmt.Fprintf(b, "  note: %s\n", n)
	}
	for _, e := range g.Errs {
		fmt.Fprintf(b, "  ERROR: %s\n", e)
	}
	fmt.Fprintf(b, "  reclaimable: %s\n\n", confirm.HumanBytes(g.Bytes))
}

func writeMistag(b *strings.Builder, m MistagReport, tag string, dryRun bool) {
	fmt.Fprintf(b, "group %s: %s %s to %d scenes (%s)\n",
		shortSignature(m.Signature), verb(dryRun, "added", "would add"), tag, len(m.SceneIDs), m.Reason)
	if m.Err != "" {
		fmt.Fprintf(b, "  ERROR: %s\n", m.Err)
	}
}

func verb(dryRun bool, did, would string) string {
	if dryRun {
		return would
	}
	return did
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
