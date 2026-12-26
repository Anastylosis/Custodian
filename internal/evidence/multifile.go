package evidence

import (
	"context"
	"fmt"
	"sort"
	"strconv"
	"strings"

	"github.com/Anastylosis/Custodian/internal/keeper"
	"github.com/Anastylosis/Custodian/internal/ledger"
	stash "github.com/Anastylosis/stash-go"
)

// MultifileGenerator emits one group per live scene holding more than one
// live file (REBUILD.md §1.5; workflow B). Its groups are single-scene: not a
// cross-scene duplicate, just cleanup within one scene.
//
// Whether that cleanup is safe depends on how the files got there. Stash
// attaches a re-detected file to an existing scene by oshash/md5 at scan
// time, and those files are copies of each other. sceneMerge — from Stash's
// UI, from the old custodian merger, from `prune` when its merge succeeds
// and its deleteFiles does not — and sceneAssignFile put whatever they are
// given on one scene: another encode, another cut, another scene. So the
// generator checks (sameBytes) rather than assumes: files that are provably
// the same bytes make a `multifile` group, `certain`, with the file to keep
// already chosen; anything else makes a `multifile_mismatch` group, which
// Judge holds as `conflicted`, with no file chosen and nothing `apply` will
// act on.
//
// The zero value works, on keeper's default rules and with no quarantine
// directory; `scan` fills Rules from the configuration.
type MultifileGenerator struct {
	// Rules are the keeper rules `plan` runs with. The generator uses their
	// filed test (keeper.Rules.FiledPredicate) to rank a scene's files, so
	// a staging prefix, an organize template or a quarantine directory means
	// the same thing here as it does when `plan` ranks scenes.
	Rules keeper.Rules
}

// Name identifies this generator in evidence rows and logs.
func (MultifileGenerator) Name() string { return "multifile" }

// Find groups every live scene's files against each other, one group per
// scene.
func (m MultifileGenerator) Find(ctx context.Context, l *ledger.Ledger) ([]Group, error) {
	bySceneID, err := l.MultiFileScenes(ctx)
	if err != nil {
		return nil, fmt.Errorf("evidence: multifile: %w", err)
	}
	if len(bySceneID) == 0 {
		return nil, nil
	}

	sceneIDs := make([]string, 0, len(bySceneID))
	for id := range bySceneID {
		sceneIDs = append(sceneIDs, id)
	}
	sort.Strings(sceneIDs)

	primaries, err := l.PrimaryFiles(ctx, sceneIDs)
	if err != nil {
		return nil, fmt.Errorf("evidence: multifile: %w", err)
	}

	rules := m.Rules
	if rules.OldQuarantineDirs, err = l.QuarantineDirs(ctx); err != nil {
		return nil, fmt.Errorf("evidence: multifile: %w", err)
	}
	filed := rules.FiledPredicate()
	groups := make([]Group, 0, len(sceneIDs))
	for _, id := range sceneIDs {
		groups = append(groups, multifileGroup(id, bySceneID[id], primaries[id], filed))
	}
	return groups, nil
}

// multifileGroup builds one scene's group. Files that are the same bytes
// get evidence naming them, Reclaimable as the sum of every file but the
// winner, and a file_choice Step recording which file survives. Files that
// are not get evidence naming the fingerprints that differ, Reclaimable as
// the usual upper bound, and no Step at all: choosing between different
// files is a judgement about content, and this generator only ever ranked
// where a copy sits and what it is called.
func multifileGroup(sceneID string, files []ledger.SceneFile, primary ledger.PrimaryFile, filed func(string) bool) Group {
	paths := make([]string, len(files))
	sizes := make([]int64, len(files))
	for i, f := range files {
		paths[i] = f.Path
		sizes[i] = f.Size
	}
	total, largest := sumAndLargest(sizes)

	g := Group{
		Signature: groupSignature([]string{sceneID}, map[string]string{sceneID: primary.Oshash}),
		SceneIDs:  []string{sceneID},
	}

	if why, same := allSameBytes(files); !same {
		g.Evidence = []Evidence{{
			Generator: "multifile",
			Kind:      "multifile_mismatch",
			Detail:    why + ": " + strings.Join(paths, "; "),
			Value:     floatPtr(float64(len(files))),
		}}
		g.Reclaimable = total - largest
		return g
	}

	winner, reason := chooseMultifileWinner(files, filed)
	g.Evidence = []Evidence{{
		Generator: "multifile",
		Kind:      "multifile",
		Detail:    strings.Join(paths, "; "),
		Value:     floatPtr(float64(len(files))),
	}}
	g.Steps = []Step{{
		Rule:    "file_choice",
		Outcome: reason,
		Detail:  winner.ID,
	}}
	g.Reclaimable = total - winner.Size
	return g
}

// allSameBytes reports whether every file is provably the same bytes as
// every other, and for the first pair that is not, why. Every pair is
// checked rather than each file against the first: two files that both
// match a third on different fingerprints have nothing in common to compare,
// and that is a doubt, not a proof.
func allSameBytes(files []ledger.SceneFile) (why string, same bool) {
	for i := 0; i < len(files); i++ {
		for j := i + 1; j < len(files); j++ {
			if diff := differingFingerprints(files[i], files[j]); diff != "" {
				return fmt.Sprintf("file %s and file %s are not known to be the same bytes — %s",
					files[i].ID, files[j].ID, diff), false
			}
		}
	}
	return "", true
}

// differingFingerprints returns what says a and b are not the same bytes, or
// "" when they are. md5 is the proof when both files carry one (Stash only
// computes it with calculateMD5 on); oshash and size together are the
// fallback, and what Stash's own scan-time attach goes by. Every fingerprint
// the two share must agree, and they must share at least one: an oshash
// hashes 128 KiB of a file and its length, so files agreeing on it and
// disagreeing on md5 are different files, and a file with no fingerprint at
// all is one nobody has looked at.
func differingFingerprints(a, b ledger.SceneFile) string {
	var diffs []string
	compared := false
	if a.MD5 != "" && b.MD5 != "" {
		compared = true
		if a.MD5 != b.MD5 {
			diffs = append(diffs, fmt.Sprintf("md5 %s vs %s", a.MD5, b.MD5))
		}
	}
	if a.Oshash != "" && b.Oshash != "" {
		compared = true
		if a.Oshash != b.Oshash {
			diffs = append(diffs, fmt.Sprintf("oshash %s vs %s", a.Oshash, b.Oshash))
		}
	}
	if a.Size != b.Size {
		diffs = append(diffs, fmt.Sprintf("size %d vs %d bytes", a.Size, b.Size))
	}
	if !compared {
		diffs = append(diffs, "no fingerprint in common to compare")
	}
	return strings.Join(diffs, ", ")
}

// chooseMultifileWinner picks which of a scene's byte-equivalent files to
// keep: filed beats not filed, by the configured keeper rules' own test;
// among files tied on that, a structured basename (stash.ParseFilename ok)
// beats one that doesn't parse, and a readable one beats a hash or a counter
// (readableName); the remaining tie falls to the lowest file id, for a
// deterministic pick. Quality never enters into it because the files are the
// same bytes — which is why this is only ever called on files allSameBytes
// has passed.
func chooseMultifileWinner(files []ledger.SceneFile, filed func(string) bool) (ledger.SceneFile, string) {
	best := files[0]
	for _, f := range files[1:] {
		if betterMultifileFile(f, best, filed) {
			best = f
		}
	}
	return best, multifileWinReason(best, files, filed)
}

// betterMultifileFile reports whether a should be preferred over b.
func betterMultifileFile(a, b ledger.SceneFile, filed func(string) bool) bool {
	// The same bytes, but only a probed file gives the scene a length.
	if pa, pb := a.Duration > 0, b.Duration > 0; pa != pb {
		return pa
	}
	fa, fb := filed(a.Path), filed(b.Path)
	if fa != fb {
		return fa
	}
	_, pa := stash.ParseFilename(a.Basename)
	_, pb := stash.ParseFilename(b.Basename)
	if pa != pb {
		return pa
	}
	if ra, rb := readableName(a.Basename), readableName(b.Basename); ra != rb {
		return ra
	}
	return lowerFileID(a.ID, b.ID)
}

// lowerFileID reports whether file id a is lower than b. Stash's ids are
// integers and are compared as such — as strings "10" sorts before "9" and
// the newer file wins the tiebreak meant for the older. Ids that are not
// both numbers keep the string order, which is at least deterministic.
func lowerFileID(a, b string) bool {
	ai, aerr := strconv.ParseInt(a, 10, 64)
	bi, berr := strconv.ParseInt(b, 10, 64)
	if aerr == nil && berr == nil {
		return ai < bi
	}
	return a < b
}

func multifileWinReason(f ledger.SceneFile, files []ledger.SceneFile, filed func(string) bool) string {
	if filed(f.Path) {
		return "filed"
	}
	if _, ok := stash.ParseFilename(f.Basename); ok {
		return "structured basename"
	}
	if readableName(f.Basename) {
		for _, o := range files {
			if (o.Duration > 0) == (f.Duration > 0) && !readableName(o.Basename) {
				return "readable basename"
			}
		}
	}
	return "tie: lowest file id"
}
