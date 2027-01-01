package organize

import (
	"context"
	"errors"
	"fmt"
	"path"
	"strings"

	"github.com/Anastylosis/Custodian/internal/config"
	"github.com/Anastylosis/Custodian/internal/confirm"
	"github.com/Anastylosis/Custodian/internal/ledger"
	"github.com/Anastylosis/Custodian/internal/server"
	stash "github.com/Anastylosis/stash-go"
)

// Entry is one file's proposed move, held in memory. The ledger is the
// record of what actually moved (mutation_log); Entry is never persisted —
// re-run `custodian file` to see the plan again.
type Entry struct {
	SceneID     string
	FileID      string
	CurrentPath string
	TargetPath  string
	Size        int64  // the file's size as the ledger has it, 0 if unknown
	Status      string // move|rename|already_correct|skip_no_metadata|conflict|not_possible
	Reason      string
}

// ScanOptions configures one invocation of `custodian file`.
type ScanOptions struct {
	// Limit caps how many live scenes are considered (0 = no limit).
	Limit int
	// Fixed is the server when it cannot rename a file or create a folder
	// (Cove): a move that needs either is "not_possible", with the reason.
	Fixed server.NoRename
	// Disk is set instead of Fixed when custodian reaches such a server's disk
	// and renames the files there itself.
	Disk server.FollowsDisk
	// ServerName names that server in the reason.
	ServerName string
	// Studios is every studio's folder names for {studio_path}, by studio id:
	// see StudioPaths.
	Studios map[string][]string
}

// ScanResult summarizes the scan for the CLI and carries the per-scene entries.
type ScanResult struct {
	ScenesProcessed  int
	Moves            int
	Renames          int
	AlreadyCorrect   int
	SkipNoMetadata   int
	Conflicts        int
	MultiFileWarning int // scenes with >1 file where only the primary gets moved
	SkippedDuplicate int // losers of a quarantined/partial group, left alone: about to leave
	NotPossible      int // moves the server cannot make (ScanOptions.Fixed)
	Entries          []Entry
}

// Scan reads every live scene from the ledger, computes its ideal path per
// the template, and returns the plan in memory. Scenes that are the
// non-keeper side of a quarantined or partial duplicate group are skipped
// outright: they are about to leave the library, so filing them is wasted
// work (REBUILD.md §7 phase 5a).
func Scan(ctx context.Context, l *ledger.Ledger, cfg *config.Config, opts ScanOptions) (*ScanResult, error) {
	if l == nil {
		return nil, errors.New("organize.Scan: a ledger is required")
	}
	orgCfg := &cfg.Organize
	if orgCfg.BaseDir == "" {
		return nil, errors.New("organize.base_dir must be set in config")
	}
	if orgCfg.PathTemplate == "" {
		return nil, errors.New("organize.path_template must be set in config")
	}

	scenes, err := l.FilingInputs(ctx, ledger.FilingFilter{Limit: opts.Limit})
	if err != nil {
		return nil, fmt.Errorf("organize: reading filing inputs: %w", err)
	}
	losers, err := l.DuplicateLoserSceneIDs(ctx)
	if err != nil {
		return nil, fmt.Errorf("organize: reading duplicate loser scenes: %w", err)
	}
	multi, err := l.MultiFileScenes(ctx)
	if err != nil {
		return nil, fmt.Errorf("organize: reading multi-file scenes: %w", err)
	}
	existing, err := l.LiveFilePaths(ctx)
	if err != nil {
		return nil, fmt.Errorf("organize: reading live file paths: %w", err)
	}

	// Compared case-folded: on SMB and Windows shares, where most libraries
	// live, two paths differing only in case are one file.
	folded := map[string][]ledger.FileAt{}
	stems := map[string][]ledger.FileAt{}
	for p, f := range existing {
		k := strings.ToLower(p)
		folded[k] = append(folded[k], f)
		stem := strings.TrimSuffix(k, path.Ext(k))
		stems[stem] = append(stems[stem], f)
	}

	res := &ScanResult{}
	folders := map[string]string{}    // target folder → why the server cannot take a file there
	targetSeen := map[string]*Entry{} // folded target_path → first entry that claimed it
	var entries []*Entry              // pointers: a later conflict can still flip an earlier entry

	for _, fs := range scenes {
		if losers[fs.SceneID] {
			res.SkippedDuplicate++
			continue
		}
		res.ScenesProcessed++
		if _, ok := multi[fs.SceneID]; ok {
			res.MultiFileWarning++
		}

		scene, file := filingScene(fs, opts.Studios)
		target, skipReason := ComputeTargetPath(scene, file, orgCfg)

		e := &Entry{SceneID: fs.SceneID, FileID: fs.FileID, CurrentPath: fs.Path, Size: fs.Size}
		switch {
		case skipReason != "":
			e.Status, e.Reason, e.TargetPath = "skip_no_metadata", skipReason, fs.Path
			res.SkipNoMetadata++
		case strings.EqualFold(target, fs.Path):
			// On SMB a case-only rename is the same path, and Stash refuses a
			// move onto a file that already exists.
			e.Status, e.TargetPath = "already_correct", fs.Path
			res.AlreadyCorrect++
		case path.Dir(target) == path.Dir(fs.Path) && orgCfg.RenameInPlace:
			e.Status, e.TargetPath = "rename", target
			res.Renames++
		case path.Dir(target) == path.Dir(fs.Path):
			e.Status, e.TargetPath, e.Reason = "already_correct", fs.Path, "in correct folder; rename_in_place is off"
			res.AlreadyCorrect++
		default:
			e.Status, e.TargetPath = "move", target
			res.Moves++
		}

		if (e.Status == "move" || e.Status == "rename") && (opts.Fixed != nil || opts.Disk != nil) {
			why, err := opts.cannot(ctx, e, folders)
			if err != nil {
				return nil, err
			}
			if why != "" {
				notPossible(e, res, opts.ServerName, why)
			}
		}

		// Conflict detection: a target already occupied by a different
		// scene's file on disk, or by another entry claimed earlier in
		// this same scan.
		if e.Status == "move" || e.Status == "rename" {
			claimTarget(e, target, fs.SceneID, folded, stems, targetSeen, res)
		}

		entries = append(entries, e)
	}

	res.Entries = make([]Entry, len(entries))
	for i, e := range entries {
		res.Entries[i] = *e
	}
	return res, nil
}

// claimTarget resolves target-path collisions, converting e (and, if it was
// the first claimant, the entry that got there first) to "conflict" and
// correcting the move/rename counts it had already been added to.
func claimTarget(e *Entry, target, sceneID string, existing, stems map[string][]ledger.FileAt, targetSeen map[string]*Entry, res *ScanResult) {
	key := strings.ToLower(target)
	// Two videos with one stem in one folder share every subtitle name.
	stem := strings.TrimSuffix(key, path.Ext(key))
	// Any other file there is in the way, the same scene's other file too.
	for _, occupant := range existing[key] {
		if occupant.FileID == e.FileID {
			continue
		}
		what := "scene " + occupant.SceneID
		if occupant.SceneID == sceneID {
			what = "this scene's other file " + occupant.FileID
		}
		conflict(e, res, fmt.Sprintf("target path already occupied by %s (paths are compared ignoring case)", what))
		return
	}
	for _, occupant := range stems[stem] {
		if occupant.FileID != e.FileID {
			conflict(e, res, fmt.Sprintf("file %s (scene %s) already has this name with another extension", occupant.FileID, occupant.SceneID))
			return
		}
	}
	if first, ok := targetSeen[stem]; ok {
		if first.Status != "conflict" {
			conflict(first, res, fmt.Sprintf("conflicts with file %s (scene %s)", e.FileID, e.SceneID))
		}
		conflict(e, res, fmt.Sprintf("conflicts with file %s (scene %s)", first.FileID, first.SceneID))
		return
	}
	targetSeen[stem] = e
}

// cannot says why the server cannot make e's move, or "" when it can.
func (o *ScanOptions) cannot(ctx context.Context, e *Entry, folders map[string]string) (string, error) {
	if o.Disk == nil {
		return fixedReason(ctx, o.Fixed, e, folders)
	}
	dir := path.Dir(e.TargetPath)
	why, ok := folders[dir]
	if !ok {
		var err error
		if why, err = o.Disk.FollowsInto(ctx, dir); err != nil {
			return "", fmt.Errorf("organize: checking folder %s: %w", dir, err)
		}
		folders[dir] = why
	}
	if least := o.Disk.SmallestFollowed(); why == "" && e.Size > 0 && e.Size < least {
		why = fmt.Sprintf("the server does not recognise a file under %s under another name", confirm.HumanBytes(least))
	}
	return why, nil
}

// fixedReason says why a server that keeps names and creates no folder
// cannot make e's move, or "" when it can. Folder answers are kept in
// folders, one question per folder.
func fixedReason(ctx context.Context, nr server.NoRename, e *Entry, folders map[string]string) (string, error) {
	if path.Base(e.TargetPath) != path.Base(e.CurrentPath) {
		return fmt.Sprintf("it would have to be renamed %s, and the server cannot rename a file", path.Base(e.TargetPath)), nil
	}
	dir := path.Dir(e.TargetPath)
	why, ok := folders[dir]
	if !ok {
		var err error
		if why, err = nr.UsableFolder(ctx, dir); err != nil {
			return "", fmt.Errorf("organize: checking folder %s: %w", dir, err)
		}
		folders[dir] = why
	}
	return why, nil
}

// notPossible flips e to "not_possible", undoing its move/rename count.
func notPossible(e *Entry, res *ScanResult, serverName, why string) {
	switch e.Status {
	case "move":
		res.Moves--
	case "rename":
		res.Renames--
	}
	if serverName == "" {
		serverName = "this server"
	}
	e.Status, e.Reason = "not_possible", "not possible on "+serverName+" ("+why+")"
	res.NotPossible++
}

// conflict flips e to "conflict", undoing whichever move/rename count it was
// already tallied into.
func conflict(e *Entry, res *ScanResult, reason string) {
	switch e.Status {
	case "move":
		res.Moves--
	case "rename":
		res.Renames--
	}
	e.Status, e.Reason = "conflict", reason
	res.Conflicts++
}

// filingScene builds the stash-go Scene/File pair ComputeTargetPath expects
// out of one ledger.FilingScene. Only the fields extractVars (template.go)
// reads are populated.
func filingScene(fs ledger.FilingScene, studios map[string][]string) (*stash.Scene, *stash.File) {
	var studio *stash.Studio
	if fs.StudioName != "" {
		studio = &stash.Studio{Name: fs.StudioName}
		if names := studios[fs.StudioID]; len(names) > 0 {
			// The parents, each above the last.
			for st, i := studio, len(names)-2; i >= 0; i-- {
				st.ParentStudio = &stash.Studio{Name: names[i]}
				st = st.ParentStudio
			}
		}
	}
	performers := make([]stash.Performer, len(fs.Performers))
	for i, name := range fs.Performers {
		performers[i] = stash.Performer{Name: name}
	}
	scene := &stash.Scene{ID: fs.SceneID, Title: fs.Title, Date: fs.Date, Studio: studio, Performers: performers}
	file := &stash.File{Basename: fs.Basename, Height: fs.Height}
	return scene, file
}
