package cli

import (
	"bytes"
	"cmp"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/Anastylosis/Custodian/internal/confirm"
	"github.com/Anastylosis/Custodian/internal/doctor"
	"github.com/Anastylosis/Custodian/internal/evidence"
	"github.com/Anastylosis/Custodian/internal/ledger"
	"github.com/Anastylosis/Custodian/internal/reclaim"
	"github.com/Anastylosis/Custodian/internal/server"
	"github.com/Anastylosis/Custodian/internal/sidecar"
	"github.com/spf13/cobra"
)

type mcpNoArgs struct{}

type mcpRun struct {
	At   string `json:"at" show:"yes"`
	Kind string `json:"kind,omitempty" show:"yes"`
	Age  string `json:"age,omitempty" show:"yes"`
}

type mcpTally struct {
	Groups int    `json:"groups" show:"yes"`
	Bytes  int64  `json:"bytes,omitempty" show:"yes"`
	Size   string `json:"size,omitempty" show:"yes" jsonschema:"space involved, for reading"`
}

func tally(groups int, bytes int64) mcpTally {
	t := mcpTally{Groups: groups, Bytes: bytes}
	if bytes > 0 {
		t.Size = confirm.HumanBytes(bytes)
	}
	return t
}

type mcpStatus struct {
	Server           string              `json:"server" show:"yes"`
	Scenes           int                 `json:"scenes" show:"yes"`
	Files            int                 `json:"files" show:"yes"`
	Size             string              `json:"size" show:"yes"`
	WithStashID      int                 `json:"scenes_with_stash_id" show:"yes"`
	WithoutPhash     int                 `json:"files_without_phash" show:"yes"`
	Verdicts         map[string]mcpTally `json:"verdicts" show:"yes" jsonschema:"groups by verdict"`
	Multifile        int                 `json:"scenes_with_several_files" show:"yes" jsonschema:"scenes holding more than one file, copies or not"`
	ReclaimableBytes int64               `json:"reclaimable_bytes" show:"yes"`
	Reclaimable      string              `json:"reclaimable" show:"yes" jsonschema:"what applying and later pruning would free, with the keepers planned now"`
	CutMarks         int                 `json:"incomplete_files" show:"yes" jsonschema:"files known to be cut short, never kept"`
	LastSync         *mcpRun             `json:"last_sync,omitempty"`
	LastScan         *mcpRun             `json:"last_scan,omitempty"`
	Notes            []string            `json:"notes,omitempty" show:"yes"`
}

func runOf(r *ledger.Run) *mcpRun {
	if r == nil {
		return nil
	}
	out := &mcpRun{At: r.StartedAt, Kind: r.Kind}
	if at, err := time.Parse(time.RFC3339, r.StartedAt); err == nil {
		out.Age = ageText(time.Since(at))
	}
	return out
}

func ageText(d time.Duration) string {
	switch {
	case d < time.Hour:
		return "under an hour"
	case d < 48*time.Hour:
		return fmt.Sprintf("%d hours", int(d.Hours()))
	default:
		return fmt.Sprintf("%d days", int(d.Hours()/24))
	}
}

func (m *mcpServer) status(ctx context.Context, _ mcpNoArgs) (mcpStatus, error) {
	l, err := m.open()
	if err != nil {
		return mcpStatus{}, err
	}
	defer func() { _ = l.Close() }()
	st, err := l.Stats(ctx)
	if err != nil {
		return mcpStatus{}, err
	}
	planned, _, err := applicable(ctx, l)
	if err != nil {
		return mcpStatus{}, err
	}
	var bytes int64
	for _, g := range planned {
		bytes += g.Reclaimable
	}
	out := mcpStatus{
		Server: serverName(m.cfg),
		Scenes: st.ScenesLive, Files: st.FilesLive, Size: confirm.HumanBytes(st.BytesLive),
		WithStashID: st.ScenesWithStashID, WithoutPhash: st.FilesWithoutPhash,
		Verdicts: map[string]mcpTally{
			ledger.VerdictCertain:     tally(st.GroupsCertain, 0),
			ledger.VerdictConflicted:  tally(st.GroupsConflicted, 0),
			ledger.VerdictDismissed:   tally(st.GroupsDismissed, 0),
			ledger.VerdictMistag:      tally(st.GroupsMistag, 0),
			ledger.VerdictPartial:     tally(st.GroupsPartial, st.PartialBytes),
			ledger.VerdictProbable:    tally(st.GroupsProbable, st.ProbableBytes),
			ledger.VerdictRejected:    tally(st.GroupsRejected, st.RejectedBytes),
			ledger.VerdictQuarantined: tally(st.GroupsQuarantined, st.QuarantinedBytes),
			ledger.VerdictReclaimed:   tally(st.GroupsReclaimed, st.ReclaimedBytes),
		},
		Multifile:        st.ScenesWithMultipleFiles,
		ReclaimableBytes: bytes, Reclaimable: confirm.HumanBytes(bytes),
		CutMarks: st.CutMarks,
		LastSync: runOf(st.LastSync), LastScan: runOf(st.LastScan),
	}
	if st.LastSync == nil {
		out.Notes = append(out.Notes, "never synced: the numbers say nothing yet")
	}
	if l.UpgradePending(ctx) {
		out.Notes = append(out.Notes, "this version adds marks that appear after the next command that writes, such as `custodian scan`")
	}
	return out, nil
}

// openVerdicts are the groups nothing has been decided or done about yet, and
// the verdicts list_duplicates shows by default.
var openVerdicts = []string{
	ledger.VerdictCertain, ledger.VerdictPartial, ledger.VerdictConflicted,
	ledger.VerdictProbable, ledger.VerdictMistag, ledger.VerdictRejected,
}

var allVerdicts = append(slices.Clone(openVerdicts),
	ledger.VerdictDismissed, ledger.VerdictQuarantined, ledger.VerdictReclaimed)

type mcpGroupsArgs struct {
	Verdict string `json:"verdict,omitempty" jsonschema:"only this verdict: certain, partial, conflicted, probable, mistag, rejected, dismissed, quarantined or reclaimed"`
	Limit   int    `json:"limit,omitempty" jsonschema:"how many groups, 25 by default and 100 at most"`
	Offset  int    `json:"offset,omitempty" jsonschema:"where to go on, from next_offset"`
}

type mcpFile struct {
	Scene    string `json:"scene" show:"yes" jsonschema:"the scene's id on the media server"`
	File     string `json:"file,omitempty" show:"yes" jsonschema:"the file's id, when one scene holds several"`
	Name     string `json:"name,omitempty" show:"no"`
	Path     string `json:"path,omitempty" show:"no"`
	Duration string `json:"duration,omitempty" show:"yes"`
	Seconds  int    `json:"seconds,omitempty" show:"yes"`
	Picture  string `json:"picture,omitempty" show:"yes"`
	Bitrate  string `json:"bitrate,omitempty" show:"yes"`
	Size     string `json:"size,omitempty" show:"yes"`
	Keeper   bool   `json:"keeper,omitempty" show:"yes" jsonschema:"the copy the plan keeps"`
	Missing  bool   `json:"missing,omitempty" show:"yes" jsonschema:"the ledger knows no file for this scene"`
}

type mcpGroup struct {
	ID          string    `json:"id" show:"yes"`
	Verdict     string    `json:"verdict" show:"yes"`
	Reason      string    `json:"reason,omitempty" show:"no"`
	Multifile   bool      `json:"one_scene_several_files,omitempty" show:"yes"`
	Reclaimable string    `json:"reclaimable,omitempty" show:"yes" jsonschema:"space to free, once a keeper is planned"`
	AppliedRun  int64     `json:"applied_run,omitempty" show:"yes" jsonschema:"the apply run that quarantined it"`
	Files       []mcpFile `json:"files"`
	MoreFiles   int       `json:"more_files,omitempty" show:"yes" jsonschema:"files after these; explain_group lists them, with files_offset"`
}

type mcpGroupsOut struct {
	Total      int        `json:"total" show:"yes" jsonschema:"groups that match, over all parts"`
	Groups     []mcpGroup `json:"groups"`
	NextOffset int        `json:"next_offset,omitempty" show:"yes"`
	Notes      []string   `json:"notes,omitempty" show:"yes"`
}

func (m *mcpServer) groups(ctx context.Context, in mcpGroupsArgs) (mcpGroupsOut, error) {
	verdicts := openVerdicts
	if in.Verdict != "" {
		if !slices.Contains(allVerdicts, in.Verdict) {
			return mcpGroupsOut{}, mcpInvalid("verdict must be one of: %s", strings.Join(allVerdicts, ", "))
		}
		verdicts = []string{in.Verdict}
	}
	if in.Limit < 0 || in.Offset < 0 {
		return mcpGroupsOut{}, mcpInvalid("limit and offset cannot be negative")
	}
	limit := mcpGroups
	if in.Limit > 0 {
		limit = min(in.Limit, mcpMostGroups)
	}
	l, err := m.open()
	if err != nil {
		return mcpGroupsOut{}, err
	}
	defer func() { _ = l.Close() }()

	var all []ledger.Group
	for _, v := range verdicts {
		g, err := l.Groups(ctx, ledger.GroupFilter{Verdict: v})
		if err != nil {
			return mcpGroupsOut{}, err
		}
		all = append(all, g...)
	}
	slices.SortFunc(all, func(a, b ledger.Group) int {
		return cmp.Or(cmp.Compare(b.Reclaimable, a.Reclaimable), cmp.Compare(a.Signature, b.Signature))
	})
	out := mcpGroupsOut{Total: len(all), Groups: []mcpGroup{}}
	page := firstN(all[min(in.Offset, len(all)):], limit)
	if in.Offset+len(page) < len(all) && len(page) > 0 {
		out.NextOffset = in.Offset + len(page)
	}
	files, multi, err := groupFiles(ctx, l, page)
	if err != nil {
		return mcpGroupsOut{}, err
	}
	ids, err := m.ids(ctx, l)
	if err != nil {
		return mcpGroupsOut{}, err
	}
	size := 0
	for i, g := range page {
		row := m.group(ids, g, files, multi, 0, mcpScenes, false)
		b, _ := json.Marshal(row)
		if size += len(b); size > mcpAnswer && i > 0 {
			out.NextOffset = in.Offset + i
			break
		}
		out.Groups = append(out.Groups, row)
	}
	if in.Verdict == ledger.VerdictMistag {
		out.Notes = append(out.Notes, "mistag groups have wrong metadata; apply only tags them")
	}
	return out, nil
}

func groupFiles(ctx context.Context, l *ledger.Ledger, groups []ledger.Group) (map[string]ledger.PrimaryFile, map[string][]ledger.SceneFile, error) {
	files, err := l.PrimaryFiles(ctx, allSceneIDs(groups))
	if err != nil {
		return nil, nil, err
	}
	if !slices.ContainsFunc(groups, reclaim.IsMultifileGroup) {
		return files, nil, nil
	}
	multi, err := l.MultiFileScenes(ctx)
	return files, multi, err
}

func (m *mcpServer) group(ids func(string) string, g ledger.Group, files map[string]ledger.PrimaryFile, multi map[string][]ledger.SceneFile, from, most int, paths bool) mcpGroup {
	out := mcpGroup{ID: ids(g.Signature), Verdict: g.Verdict, AppliedRun: g.AppliedRun, Files: []mcpFile{}}
	if !m.hideNames {
		out.Reason = m.text(g.Reason, mcpText)
	}
	if g.Reclaimable > 0 {
		out.Reclaimable = confirm.HumanBytes(g.Reclaimable)
	}
	if reclaim.IsMultifileGroup(g) && len(g.SceneIDs) == 1 {
		out.Multifile = true
		keep, _ := reclaim.FileChoice(g)
		for _, f := range multi[g.SceneIDs[0]] {
			out.Files = append(out.Files, m.named(mcpFile{
				Scene: g.SceneIDs[0], File: f.ID, Size: confirm.HumanBytes(f.Size),
				Duration: durationText(f.Duration), Seconds: int(f.Duration), Keeper: f.ID == keep,
			}, f.Basename, f.Path, paths))
		}
	} else {
		for _, id := range g.SceneIDs {
			f, ok := files[id]
			if !ok {
				out.Files = append(out.Files, mcpFile{Scene: id, Missing: true, Keeper: id == g.Keeper})
				continue
			}
			row := mcpFile{
				Scene: id, Size: confirm.HumanBytes(f.Size),
				Duration: durationText(f.Duration), Seconds: int(f.Duration), Keeper: id == g.Keeper,
			}
			if f.Width > 0 {
				row.Picture = strings.TrimSpace(fmt.Sprintf("%dx%d %s", f.Width, f.Height, f.VideoCodec))
			}
			if f.BitRate > 0 {
				row.Bitrate = formatBitrate(f.BitRate)
			}
			out.Files = append(out.Files, m.named(row, f.Basename, f.Path, paths))
		}
	}
	// The keeper is shown even when the list is cut.
	slices.SortStableFunc(out.Files, func(a, b mcpFile) int {
		switch {
		case a.Keeper == b.Keeper:
			return 0
		case a.Keeper:
			return -1
		default:
			return 1
		}
	})
	out.Files = out.Files[min(from, len(out.Files)):]
	out.MoreFiles = max(0, len(out.Files)-most)
	out.Files = firstN(out.Files, most)
	return out
}

func (m *mcpServer) named(f mcpFile, name, path string, paths bool) mcpFile {
	if m.hideNames {
		return f
	}
	f.Name = clipText(name, mcpText)
	if paths {
		f.Path = clipText(path, 2*mcpText)
	}
	return f
}

func durationText(seconds float64) string {
	if seconds <= 0 {
		return ""
	}
	return formatSceneDuration(seconds)
}

// groupID is a group's id as the AI sees it: its signature, which the commands
// take too. A signature is made of file hashes, which public databases turn
// into titles, so --hide-names replaces it.
func (m *mcpServer) groupID(signature string) string {
	if !m.hideNames {
		return signature
	}
	h := hmac.New(sha256.New, m.key)
	h.Write([]byte(signature))
	return "g" + hex.EncodeToString(h.Sum(nil))[:16]
}

// ids gives the groups' ids for one answer. The signature of a group of many
// files is long, so it is cut to a prefix no other group shares; the commands
// take one.
func (m *mcpServer) ids(ctx context.Context, l *ledger.Ledger) (func(string) string, error) {
	if m.hideNames {
		return m.groupID, nil
	}
	live, err := l.LiveVerdicts(ctx)
	if err != nil {
		return nil, err
	}
	return func(sig string) string {
		for n := mcpLongID; n < len(sig); n *= 2 {
			matches := 0
			for other := range live {
				if strings.HasPrefix(other, sig[:n]) {
					matches++
				}
			}
			if matches == 1 {
				return sig[:n]
			}
		}
		return sig
	}, nil
}

func (m *mcpServer) findGroup(ctx context.Context, l *ledger.Ledger, id string) (ledger.Group, error) {
	id = strings.TrimSuffix(strings.TrimSpace(id), "…")
	if id == "" {
		return ledger.Group{}, mcpInvalid("id is empty; list_duplicates gives them")
	}
	live, err := l.LiveVerdicts(ctx)
	if err != nil {
		return ledger.Group{}, err
	}
	var found []string
	for sig := range live {
		if m.groupID(sig) == id {
			found = []string{sig}
			break
		}
		if !m.hideNames && strings.HasPrefix(sig, id) {
			found = append(found, sig)
		}
	}
	switch len(found) {
	case 0:
		return ledger.Group{}, errNoGroup
	case 1:
	default:
		return ledger.Group{}, mcpInvalid("that matches %d groups; give the whole id", len(found))
	}
	g, ok, err := l.GroupBySignature(ctx, found[0])
	if err == nil && !ok {
		err = errNoGroup
	}
	return g, err
}

type mcpExplainArgs struct {
	ID          string `json:"id" jsonschema:"the group's id, from list_duplicates"`
	FilesOffset int    `json:"files_offset,omitempty" jsonschema:"for a group of over 50 files: how many to skip"`
}

type mcpEvidence struct {
	From   string   `json:"from" show:"yes" jsonschema:"what found it, such as stash_id or phash"`
	Kind   string   `json:"kind" show:"yes"`
	Detail string   `json:"detail,omitempty" show:"no"`
	Value  *float64 `json:"value,omitempty" show:"yes"`
}

type mcpStep struct {
	Rule    string `json:"rule" show:"yes"`
	Outcome string `json:"outcome,omitempty" show:"no"`
	Detail  string `json:"detail,omitempty" show:"no"`
}

type mcpRuntime struct {
	Scene    string `json:"scene" show:"yes"`
	Source   string `json:"source" show:"yes"`
	Duration string `json:"duration" show:"yes"`
	Seconds  int    `json:"seconds" show:"yes"`
	Title    string `json:"title,omitempty" show:"no"`
}

type mcpExplained struct {
	mcpGroup
	Evidence  []mcpEvidence `json:"evidence"`
	Runtimes  []mcpRuntime  `json:"known_runtimes,omitempty" jsonschema:"how long the scene should be, by a stash-box or a catalogue"`
	CutShort  []string      `json:"incomplete_scenes,omitempty" show:"yes" jsonschema:"scenes whose file is known to be cut short"`
	Steps     []mcpStep     `json:"keeper_rules,omitempty" jsonschema:"the rules in the order they ran; the last one decided"`
	AppliedAt string        `json:"applied_at,omitempty" show:"yes"`
	Commands  []string      `json:"commands,omitempty" show:"yes" jsonschema:"for the person to run, once they have looked"`
	Notes     []string      `json:"notes,omitempty" show:"yes"`
}

func (m *mcpServer) explainGroup(ctx context.Context, in mcpExplainArgs) (mcpExplained, error) {
	if in.FilesOffset < 0 {
		return mcpExplained{}, mcpInvalid("files_offset cannot be negative")
	}
	l, err := m.open()
	if err != nil {
		return mcpExplained{}, err
	}
	defer func() { _ = l.Close() }()
	g, err := m.findGroup(ctx, l, in.ID)
	if err != nil {
		return mcpExplained{}, err
	}
	files, multi, err := groupFiles(ctx, l, []ledger.Group{g})
	if err != nil {
		return mcpExplained{}, err
	}
	ids, err := m.ids(ctx, l)
	if err != nil {
		return mcpExplained{}, err
	}
	out := mcpExplained{
		mcpGroup: m.group(ids, g, files, multi, in.FilesOffset, mcpFiles, true),
		Evidence: []mcpEvidence{}, AppliedAt: g.AppliedAt,
	}
	var shown []string
	for _, f := range out.Files {
		if !slices.Contains(shown, f.Scene) {
			shown = append(shown, f.Scene)
		}
	}

	for _, e := range firstN(g.Evidence, mcpDetails) {
		row := mcpEvidence{From: e.Generator, Kind: e.Kind, Value: e.Value}
		if !m.hideNames {
			row.Detail = m.text(e.Detail, mcpText)
			if e.Kind == "phash_group" && strings.HasPrefix(e.Detail, "distance") {
				row.Detail += " (the most the scan allows, not what was measured)"
			}
		}
		if e.Kind == "multifile_mismatch" {
			out.Notes = append(out.Notes, "one scene holds different videos: split it or delete one in the media server, then sync")
		}
		out.Evidence = append(out.Evidence, row)
	}
	for _, s := range firstN(g.Steps, mcpDetails) {
		row := mcpStep{Rule: s.Rule}
		if !m.hideNames {
			row.Outcome, row.Detail = m.text(s.Outcome, mcpText), m.text(s.Detail, mcpText)
		}
		out.Steps = append(out.Steps, row)
	}
	known, err := l.Canonicals(ctx, shown)
	if err != nil {
		return mcpExplained{}, err
	}
	cuts, err := l.CutScenes(ctx, shown)
	if err != nil {
		return mcpExplained{}, err
	}
	for _, id := range shown {
		for _, c := range known[id] {
			if len(out.Runtimes) == mcpDetails {
				break
			}
			row := mcpRuntime{Scene: id, Source: c.Source, Duration: durationText(c.Duration), Seconds: int(c.Duration)}
			if !m.hideNames {
				row.Title = m.text(c.Title, mcpText)
			}
			out.Runtimes = append(out.Runtimes, row)
		}
		if _, cut := cuts[id]; cut {
			out.CutShort = append(out.CutShort, id)
		}
	}
	if len(g.Evidence) > mcpDetails || len(g.Steps) > mcpDetails {
		out.Notes = append(out.Notes, "long lists were cut")
	}
	return out, m.groupCommands(ctx, l, &out, g)
}

// groupCommands names what a person can do about a group. Under --hide-names
// the commands would carry the signature, so the review page stands in.
func (m *mcpServer) groupCommands(ctx context.Context, l *ledger.Ledger, out *mcpExplained, g ledger.Group) error {
	if m.flags != "" && m.hideNames {
		out.Notes = append(out.Notes, ownPathsNote)
	}
	if m.hideNames {
		out.Commands = []string{"custodian groups review --verdict " + g.Verdict}
		out.Notes = append(out.Notes, "names are hidden here; that page shows them side by side, 50 groups unless --limit says otherwise")
		return nil
	}
	id := out.ID
	switch g.Verdict {
	case ledger.VerdictQuarantined:
		out.Commands = []string{m.command("custodian undo " + g.Signature)}
	case ledger.VerdictReclaimed:
		out.Notes = append(out.Notes, "its other copies were deleted by prune; there is nothing left to do")
	case ledger.VerdictDismissed:
		_, own, err := l.GetDecision(ctx, g.Signature)
		if err != nil {
			return err
		}
		if own {
			out.Commands = []string{m.command("custodian groups restore " + id)}
			break
		}
		veto, vetoed, err := l.VetoedPair(ctx, g.Signature)
		if err != nil {
			return err
		}
		if vetoed {
			out.Commands = []string{m.command("custodian groups restore " + veto.Key)}
			out.Notes = append(out.Notes, "dismissed because two of its files were ruled apart in another group; the command lifts that ruling, for both groups")
		}
	default:
		switch g.Verdict {
		case ledger.VerdictConflicted, ledger.VerdictProbable, ledger.VerdictRejected:
			if len(g.SceneIDs) > 1 {
				out.Commands = append(out.Commands, m.command("custodian groups confirm "+id))
			}
		}
		out.Commands = append(out.Commands, m.command("custodian groups dismiss "+id))
	}
	return nil
}

const ownPathsNote = "this server was started with its own --config or --ledger; the commands need the same ones"

type mcpDrop struct {
	Group    string `json:"group" show:"no"`
	Endpoint string `json:"stash_box" show:"no"`
	Kept     string `json:"kept,omitempty" show:"no"`
	Dropped  string `json:"dropped" show:"no"`
	Why      string `json:"why,omitempty" show:"no" jsonschema:"set instead of kept for a link that looks wrong"`
}

type mcpEffects struct {
	Ready         int       `json:"groups_ready" show:"yes" jsonschema:"certain and partial groups with a keeper chosen"`
	Scenes        int       `json:"scenes_to_quarantine" show:"yes"`
	ExtraCopies   int       `json:"groups_of_copies_in_one_scene" show:"yes" jsonschema:"of the ready groups; only extra files move there, no scene"`
	Bytes         int64     `json:"bytes" show:"yes"`
	Size          string    `json:"size" show:"yes"`
	Unplanned     int       `json:"groups_without_a_keeper" show:"yes" jsonschema:"skipped by apply"`
	MistagGroups  int       `json:"mistag_groups" show:"yes"`
	MistagScenes  int       `json:"mistag_scenes" show:"yes" jsonschema:"scenes that get the review tag; their files stay"`
	DroppedLinks  int       `json:"stash_ids_dropped" show:"yes" jsonschema:"links that stay behind: one of two entries of one stash-box that meet in a group, or a link to a scene of another length than the kept file"`
	Dropped       []mcpDrop `json:"dropped,omitempty"`
	QuarantineDir string    `json:"quarantine_dir,omitempty" show:"no"`
	Notes         []string  `json:"notes,omitempty" show:"yes"`
}

// applicable splits the groups apply acts on into those with a keeper and
// those still without one, as confirmApply counts them.
func applicable(ctx context.Context, l *ledger.Ledger) (planned, unplanned []ledger.Group, err error) {
	for _, v := range []string{ledger.VerdictCertain, ledger.VerdictPartial} {
		groups, err := l.Groups(ctx, ledger.GroupFilter{Verdict: v})
		if err != nil {
			return nil, nil, err
		}
		for _, g := range groups {
			if g.Keeper != "" || reclaim.IsMultifileGroup(g) {
				planned = append(planned, g)
			} else {
				unplanned = append(unplanned, g)
			}
		}
	}
	return planned, unplanned, nil
}

// planPassed reports whether plan looked at a group and chose no keeper, so
// that planning it again changes nothing by itself.
func planPassed(g ledger.Group) bool {
	return len(g.Steps) > 0 && g.Steps[len(g.Steps)-1].Outcome == "no keeper"
}

func (m *mcpServer) effects(ctx context.Context, _ mcpNoArgs) (mcpEffects, error) {
	l, err := m.open()
	if err != nil {
		return mcpEffects{}, err
	}
	defer func() { _ = l.Close() }()
	planned, unplanned, err := applicable(ctx, l)
	if err != nil {
		return mcpEffects{}, err
	}
	out := mcpEffects{Unplanned: len(unplanned)}
	for _, g := range planned {
		if reclaim.IsMultifileGroup(g) {
			out.ExtraCopies++
		}
		out.Scenes += multifileSceneCount(g, reclaim.IsMultifileGroup(g))
		out.Bytes += g.Reclaimable
	}
	out.Ready, out.Size = len(planned), confirm.HumanBytes(out.Bytes)

	mistags, err := l.Groups(ctx, ledger.GroupFilter{Verdict: ledger.VerdictMistag})
	if err != nil {
		return mcpEffects{}, err
	}
	out.MistagGroups, out.MistagScenes = len(mistags), len(allSceneIDs(mistags))

	drops, err := reclaim.PlannedStashIDDrops(ctx, l, planned)
	if err != nil {
		return mcpEffects{}, err
	}
	out.DroppedLinks = len(drops)
	if !m.hideNames {
		out.QuarantineDir = m.cfg.Quarantine.Dir
		ids, err := m.ids(ctx, l)
		if err != nil {
			return mcpEffects{}, err
		}
		for _, d := range firstN(drops, mcpDetails) {
			out.Dropped = append(out.Dropped, mcpDrop{
				Group: ids(d.Signature), Endpoint: m.text(d.Endpoint, mcpText),
				Kept: clipText(d.Kept, mcpText), Dropped: clipText(d.Dropped, mcpText), Why: clipText(d.Why, mcpText),
			})
		}
	}
	out.Notes = append(out.Notes,
		"nothing is deleted by apply: files move to the quarantine folder and `custodian undo` brings them back; `custodian prune` deletes them later",
		"apply checks every group against the media server again and may skip some")
	return out, nil
}

type mcpCheck struct {
	Name string `json:"name" show:"yes"`
	OK   bool   `json:"ok" show:"yes"`
	// Skipped is a check that was not made; OK then says only that this is
	// no fault.
	Skipped bool   `json:"skipped,omitempty" show:"yes"`
	Detail  string `json:"detail,omitempty" show:"yes"`
}

type mcpGaps struct {
	NoPhash      int `json:"files_without_phash" show:"yes"`
	Foreign      int `json:"unknown_files_in_quarantine" show:"yes"`
	NoPrimary    int `json:"scenes_without_a_file" show:"yes"`
	GoneInGroups int `json:"gone_scenes_in_groups" show:"yes"`
	LedgerScenes int `json:"scenes_in_ledger" show:"yes"`
	ServerScenes int `json:"scenes_on_server,omitempty" show:"yes"`
}

type mcpSetup struct {
	OK     bool       `json:"ok" show:"yes"`
	Checks []mcpCheck `json:"checks"`
	Gaps   *mcpGaps   `json:"gaps,omitempty" jsonschema:"what the ledger lacks; not errors"`
	Report []string   `json:"report,omitempty" show:"no" jsonschema:"the same findings as custodian doctor prints them, with what to do"`
}

func (m *mcpServer) setup(ctx context.Context, _ mcpNoArgs) (mcpSetup, error) {
	select {
	case m.gate <- struct{}{}:
		defer func() { <-m.gate }()
	case <-ctx.Done():
		return mcpSetup{}, ctx.Err()
	}
	parent := ctx
	ctx, cancel := context.WithTimeout(ctx, mcpSetupTimeout)
	defer cancel()

	out := mcpSetup{OK: true}
	// Details may quote paths, so --hide-names keeps only the verdicts.
	add := func(name string, ok bool, detail string) {
		out.OK = out.OK && ok
		if m.hideNames {
			detail = ""
			if !ok {
				detail = "failed; `custodian doctor` in a terminal says why (--hide-names)"
			}
		}
		out.Checks = append(out.Checks, mcpCheck{Name: name, OK: ok, Detail: m.text(detail, 2000)})
	}
	// say is add for a detail written here, which names nothing.
	say := func(name string, ok, skipped bool, detail string) {
		out.OK = out.OK && ok
		out.Checks = append(out.Checks, mcpCheck{Name: name, OK: ok, Skipped: skipped, Detail: detail})
	}

	srv, err := m.server()
	if err != nil {
		add("server", false, err.Error())
		return out, nil
	}
	up := false
	asking, answered := context.WithTimeout(ctx, mcpAnswerWait)
	defer answered()
	if v, err := srv.ServerVersion(asking); err != nil {
		var down *url.Error
		if m.hideNames && errors.As(err, &down) {
			say("server", false, false, "it does not answer; it may be down, or its address in the config may be wrong")
		} else {
			add("server", false, "no answer: "+err.Error())
		}
	} else {
		up = true
		add("server", true, serverName(m.cfg)+" "+v.Version)
		if nr, ok := srv.(server.NoRename); ok {
			why, err := nr.UsableFolder(asking, m.cfg.Quarantine.Dir)
			if err != nil {
				why = "could not be checked: " + err.Error()
			}
			add("quarantine folder", why == "", why)
		}
	}

	l, err := m.open()
	if err != nil {
		var e *mcpError
		if errors.As(err, &e) {
			say("ledger", false, false, e.Message)
		} else if errors.Is(err, errOtherServer) && m.hideNames {
			say("ledger", false, false, "it is of another server than the config points at; `custodian doctor` in a terminal says which")
		} else {
			add("ledger", false, err.Error())
		}
		return out, nil
	}
	defer func() { _ = l.Close() }()
	add("ledger", true, "")

	mode := sidecar.ResolvedAccessMode(m.cfg)
	switch {
	case !m.cfg.Sidecars.Enabled || mode == "off" || mode == "none":
		say("library files", true, true, "not checked: sidecars are turned off, so subtitles do not follow moved videos; on Stash, prune also refuses to run")
	case !up && (mode == "stash" || mode == "cove"):
		say("library files", false, true, "not checked: it goes through the server, which does not answer")
	default:
		failed, report, err := m.checkLibrary(ctx, srv)
		if errors.Is(err, errLibraryStuck) {
			say("library files", false, false, err.Error())
		} else if err != nil {
			add("library files", false, err.Error())
		} else {
			add("library files", failed == 0, report)
		}
	}

	var asked server.Server // nil: do not wait for the server again
	if up {
		asked = srv
	}
	counting, counted := context.WithTimeout(context.WithoutCancel(ctx), 2*mcpAnswerWait)
	defer counted()
	stop := context.AfterFunc(parent, counted)
	defer stop()
	rep, err := doctor.Check(counting, asked, l, m.cfg)
	if err != nil {
		add("gaps", false, err.Error())
		return out, parent.Err()
	}
	if !up {
		rep.Age.StashErr = "it does not answer"
	}
	out.Gaps = &mcpGaps{
		NoPhash: rep.Phash.Count, Foreign: rep.Quarantine.Count,
		NoPrimary: len(rep.NoPrimary), GoneInGroups: len(rep.Tombstoned),
		LedgerScenes: rep.Age.LedgerScenes, ServerScenes: rep.Age.StashScenes,
	}
	if !m.hideNames {
		for _, line := range rep.Lines() {
			out.Report = append(out.Report, m.text(strings.Join(strings.Fields(line), " "), 1000))
		}
	}
	return out, parent.Err()
}

var errLibraryStuck = errors.New("no answer from the library's folder; a network folder may be offline, and restarting this server tries again")

// checkLibrary is doctor's look at the library's files. It gives up with ctx
// even when a read never returns; until that read does, later calls say so
// at once instead of piling up.
func (m *mcpServer) checkLibrary(ctx context.Context, srv server.Server) (failed int, report string, err error) {
	select {
	case m.library <- struct{}{}:
	default:
		return 0, "", errLibraryStuck
	}
	type result struct {
		failed int
		report string
		err    error
	}
	done := make(chan result, 1)
	go func() {
		var r result
		defer func() {
			if p := recover(); p != nil {
				r.err = fmt.Errorf("the check failed unexpectedly: %v", p)
			}
			<-m.library
			done <- r
		}()
		// Its own ledger: the call closes the other one when it gives up.
		var l *ledger.Ledger
		if l, r.err = m.open(); r.err != nil {
			return
		}
		defer func() { _ = l.Close() }()
		var b bytes.Buffer
		cmd := &cobra.Command{}
		cmd.SetOut(&b)
		r.failed = m.sidecars(ctx, cmd, m.cfg, l, srv)
		r.report = strings.TrimSpace(b.String())
	}()
	select {
	case r := <-done:
		return r.failed, r.report, r.err
	case <-ctx.Done():
		return 0, "", errLibraryStuck
	}
}

type mcpCommand struct {
	Tool    string `json:"tool,omitempty" show:"yes" jsonschema:"the tool here that does it, or its preview"`
	Command string `json:"command" show:"yes"`
	Why     string `json:"why" show:"yes"`
}

type mcpNext struct {
	Steps []mcpCommand `json:"steps" jsonschema:"in order; the first is next"`
	Notes []string     `json:"notes,omitempty" show:"yes"`
}

var toolOfCommand = map[string]string{
	"sync": toolSync, "scan": toolScan, "canon": toolRuntimes, "rejudge": toolRejudge, "plan": toolPlan, "apply": toolApplyPreview,
}

func (m *mcpServer) nextStep(command, why string) mcpCommand {
	step := mcpCommand{Command: m.command(command), Why: why}
	word, _, _ := strings.Cut(strings.TrimPrefix(command, "custodian "), " ")
	if tool := toolOfCommand[word]; m.offers(tool) {
		step.Tool = tool
	}
	return step
}

// staleSync is when a mirror is old enough to suggest a new one.
const staleSync = 7 * 24 * time.Hour

func (m *mcpServer) next(ctx context.Context, _ mcpNoArgs) (mcpNext, error) {
	out := mcpNext{Steps: []mcpCommand{}}
	add := func(command, why string, args ...any) {
		out.Steps = append(out.Steps, m.nextStep(command, fmt.Sprintf(why, args...)))
	}
	if m.flags != "" && m.hideNames {
		out.Notes = append(out.Notes, ownPathsNote)
	}
	l, err := m.open()
	if errors.Is(err, errNoLedger) {
		add("custodian sync", "there is no ledger yet: this mirrors the library into one")
		return out, nil
	} else if err != nil {
		return mcpNext{}, err
	}
	defer func() { _ = l.Close() }()

	synced, err := l.LastCompleteSync(ctx)
	if err != nil {
		return mcpNext{}, err
	}
	if synced == nil {
		add("custodian sync", "no sync has finished yet: this mirrors the library into the ledger")
		return out, nil
	}
	tried, err := l.LastRunOfKind(ctx, "full", "incremental")
	if err != nil {
		return mcpNext{}, err
	}
	if why := whySync(tried, synced); why != "" {
		add("custodian sync", "%s", why)
	}
	out.Notes = append(out.Notes, "it cannot see files added since the last sync at "+synced.StartedAt+"; if there are any, `custodian sync`, `custodian scan` and `custodian plan` come before these steps")
	scanned, err := l.LastFinishedRunOfKind(ctx, "scan")
	if err != nil {
		return mcpNext{}, err
	}
	if scanned == nil {
		add("custodian scan", "it has not been scanned for duplicates yet")
		return out, nil
	}
	if scanned.ID < synced.ID {
		add("custodian scan", "the library was synced again after the last scan")
	}
	if len(out.Steps) > 0 {
		out.Notes = append(out.Notes, "the steps after sync and scan are for the groups as they are now; ask again afterwards")
	}

	conflicted, err := l.Groups(ctx, ledger.GroupFilter{Verdict: ledger.VerdictConflicted})
	if err != nil {
		return mcpNext{}, err
	}
	lacking, unjudged, split, err := runtimeWork(ctx, l, conflicted)
	if err != nil {
		return mcpNext{}, err
	}
	asked, err := l.LastFinishedRunOfKind(ctx, "canon")
	if err != nil {
		return mcpNext{}, err
	}
	// Asked since the scan, the sources had no answer; they would have none now.
	if lacking > 0 && (asked == nil || asked.ID < scanned.ID) {
		add("custodian canon", "optional: in %d group(s) the copies disagree and it is not known how long the scene should be; this looks it up", lacking)
		add("custodian rejudge", "judges the groups again with the runtimes canon found")
	} else if unjudged > 0 {
		add("custodian rejudge", "%d group(s) have runtimes on file they were not judged by yet", unjudged)
	}
	if split > 0 {
		out.Notes = append(out.Notes, fmt.Sprintf("%d scene(s) hold different videos in one scene: split them or delete one in the media server, then sync", split))
	}

	planned, unplanned, err := applicable(ctx, l)
	if err != nil {
		return mcpNext{}, err
	}
	waiting, passed := map[string]int{}, 0
	for _, g := range unplanned {
		if planPassed(g) {
			passed++
		} else {
			waiting[g.Verdict]++
		}
	}
	for _, v := range []string{ledger.VerdictCertain, ledger.VerdictPartial} {
		if n := waiting[v]; n > 0 {
			add("custodian plan --verdict "+v, "%d %s group(s) have no keeper chosen; this only writes to the ledger", n, v)
		}
	}
	if passed > 0 {
		out.Notes = append(out.Notes, fmt.Sprintf("plan chose no keeper in %d group(s), for a reason explain_group shows; one that overlaps another group waits for that one to be applied", passed))
	}
	if len(planned) > 0 {
		var bytes int64
		for _, g := range planned {
			bytes += g.Reclaimable
		}
		add("custodian apply", "a dry run of quarantining the extra copies in %d planned group(s), %s; read it, then add --commit to do it", len(planned), confirm.HumanBytes(bytes))
	}
	count := func(f ledger.GroupFilter) (int, error) {
		groups, err := l.Groups(ctx, f)
		return len(groups), err
	}
	mistags, err := count(ledger.GroupFilter{Verdict: ledger.VerdictMistag})
	if err != nil {
		return mcpNext{}, err
	}
	if mistags > 0 {
		out.Notes = append(out.Notes, fmt.Sprintf("%d group(s) hold wrongly identified scenes: `custodian apply` tags them for review, and their metadata is then fixed in the media server", mistags))
	}
	review := len(conflicted)
	for _, v := range []string{ledger.VerdictProbable, ledger.VerdictRejected} {
		n, err := count(ledger.GroupFilter{Verdict: v})
		if err != nil {
			return mcpNext{}, err
		}
		review += n
	}
	if review > 0 {
		add("custodian groups review --verdict probable,conflicted,rejected", "%d group(s) need a person to look; this opens a page showing them side by side", review)
	}
	old, err := count(ledger.GroupFilter{Verdict: ledger.VerdictQuarantined, AppliedBefore: time.Now().Add(-reclaim.DefaultAge)})
	if err != nil {
		return mcpNext{}, err
	}
	if old > 0 {
		add("custodian prune", "a dry run of deleting the copies quarantined over 30 days ago, in %d group(s); --commit deletes them for good", old)
	}
	if len(out.Steps) == 0 && mistags+split+passed == 0 {
		out.Notes = append(out.Notes, "nothing to do: the ledger is recent and no group is waiting")
	}
	return out, nil
}

// whySync says why the mirror should be brought up to date, "" when it need not.
func whySync(tried, synced *ledger.Run) string {
	at, err := time.Parse(time.RFC3339, synced.StartedAt)
	switch {
	case tried != nil && tried.ID != synced.ID:
		return "the last sync did not finish, or is still running"
	case err == nil && time.Since(at) > staleSync:
		return "the last sync was " + ageText(time.Since(at)) + " ago"
	}
	return ""
}

// runtimeWork counts, among conflicted groups, those a known runtime could
// settle but some scene has none on file, those rejudge has yet to judge by
// the runtimes on file, and single scenes holding different videos.
func runtimeWork(ctx context.Context, l *ledger.Ledger, groups []ledger.Group) (lacking, unjudged, split int, err error) {
	known, err := l.Canonicals(ctx, allSceneIDs(groups))
	if err != nil {
		return 0, 0, 0, err
	}
	files, err := l.PrimaryFiles(ctx, allSceneIDs(groups))
	if err != nil {
		return 0, 0, 0, err
	}
	for _, g := range groups {
		if slices.ContainsFunc(g.Evidence, func(e ledger.Evidence) bool { return e.Kind == "multifile_mismatch" }) {
			split++
			continue
		}
		if len(g.SceneIDs) < 2 || !evidence.CanonicalMayDecide(g) {
			continue
		}
		judged := slices.ContainsFunc(g.Evidence, func(e ledger.Evidence) bool {
			return e.Generator == "canonical_duration" && e.Kind != "canonical_hold"
		})
		switch {
		case slices.ContainsFunc(g.SceneIDs, func(id string) bool { return len(known[id]) == 0 }):
			lacking++
		// rejudge leaves a group alone while a file's length is unknown.
		case !judged && !slices.ContainsFunc(g.SceneIDs, func(id string) bool { return files[id].Duration <= 0 }):
			unjudged++
		}
	}
	return lacking, unjudged, split, nil
}
