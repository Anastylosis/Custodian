package subs

import (
	"slices"
	"strings"

	"github.com/Anastylosis/Custodian/internal/pathmap"
	"github.com/Anastylosis/Custodian/internal/sidecar"
	submatch "github.com/Anastylosis/subtitlematch"
)

// Placement is one subtitle about to be moved next to its matched video.
type Placement struct {
	SrcStash string
	DstStash string
	SrcLocal string
	DstLocal string
	SceneID  string
	Verdict  Verdict
	Lang     string
}

// SkippedPlacement is a subtitle deliberately not placed.
type SkippedPlacement struct {
	SrcStash string
	Reason   string
}

// Plan is the full set of placements plus what was left alone.
type Plan struct {
	Moves   []Placement
	Skipped []SkippedPlacement
}

// PlannedMoves converts placements into the form sidecar.Mover.Apply consumes,
// so both features share one move implementation — including its never-
// overwrite guarantee and cross-filesystem fallback.
func (p Plan) PlannedMoves() []sidecar.PlannedMove {
	out := make([]sidecar.PlannedMove, 0, len(p.Moves))
	for _, m := range p.Moves {
		out = append(out, sidecar.PlannedMove{
			SrcStash: m.SrcStash, DstStash: m.DstStash,
			SrcLocal: m.SrcLocal, DstLocal: m.DstLocal,
		})
	}
	return out
}

// BuildPlacement turns matches into a move plan.
//
// The destination is always <video-stem>.<lang>.<ext>. Stamping the language
// is what allows several tracks on one scene: a bare <stem>.srt is filed by
// Stash as language "00", and a second unknown-language track would collide on
// the same filename. When the language could not be detected the subtitle is
// left alone rather than guessed at, since a wrong tag is worse than none.
//
// Two subtitles resolving to the same destination is a real case — duplicate
// downloads of one transcript. The larger file wins, on the grounds that a
// fuller transcript is the more useful one; the other is reported, not deleted.
//
// Two different transcripts for one video are not that: at most one belongs to
// it. The only confirmed one is placed. Without that all stay where they are.
func BuildPlacement(matches []Match, mp *pathmap.Mapper, includeLikely bool) Plan {
	var plan Plan
	held := heldBack(matches, includeLikely)
	claimed := map[string]int{} // dstStash -> index into plan.Moves

	for i, m := range matches {
		best := m.Best()
		switch {
		case best == nil:
			plan.Skipped = append(plan.Skipped, SkippedPlacement{m.Subtitle.Path, "no match"})
			continue
		case m.Verdict == Confirmed:
		case m.Verdict == Likely && includeLikely:
		default:
			plan.Skipped = append(plan.Skipped, SkippedPlacement{
				m.Subtitle.Path, strings.ToLower(string(m.Verdict))})
			continue
		}
		if m.Subtitle.Lang == "" {
			plan.Skipped = append(plan.Skipped, SkippedPlacement{
				m.Subtitle.Path, "language could not be detected"})
			continue
		}

		if why := unsureOfLanguage(m); why != "" {
			plan.Skipped = append(plan.Skipped, SkippedPlacement{m.Subtitle.Path, why})
			continue
		}

		if why := held[i]; why != "" {
			plan.Skipped = append(plan.Skipped, SkippedPlacement{m.Subtitle.Path, why})
			continue
		}

		ext := strings.ToLower(extOf(m.Subtitle.Path))
		videoStem := trimExtension(pathmap.Base(best.Scene.Path))
		dstDir := pathmap.Dir(best.Scene.Path)
		dstStash := pathmap.Join(dstDir, videoStem+"."+m.Subtitle.Lang+ext)
		if _, err := mp.ToLocal(dstStash); err != nil {
			// Not reachable from here: never moved to Stash's own path.
			plan.Skipped = append(plan.Skipped, SkippedPlacement{m.Subtitle.Path, err.Error()})
			continue
		}

		// Keyed ignoring case: on SMB a.SRT and a.srt are one file.
		key := strings.ToLower(dstStash)
		if prev, taken := claimed[key]; taken {
			// Duplicate transcripts of the same video: keep the fuller one.
			// A confirmed one is not given up for a likely one.
			old := plan.Moves[prev]
			better, why := m.Subtitle.Size > sizeOf(matches, old.SrcStash), "duplicate of a fuller transcript"
			if m.Verdict != old.Verdict {
				better, why = m.Verdict == Confirmed, "duplicate of a confirmed one"
			}
			if better {
				plan.Skipped = append(plan.Skipped, SkippedPlacement{
					plan.Moves[prev].SrcStash, why})
				plan.Moves[prev] = newPlacement(m, best, dstStash, mp)
			} else {
				plan.Skipped = append(plan.Skipped, SkippedPlacement{
					m.Subtitle.Path, why})
			}
			continue
		}
		claimed[key] = len(plan.Moves)
		plan.Moves = append(plan.Moves, newPlacement(m, best, dstStash, mp))
	}
	return plan
}

// unsureOfLanguage says why a subtitle cannot take the one place its language has.
func unsureOfLanguage(m Match) string {
	sub := m.Subtitle
	if isForced(sub.Stem) {
		return "forced subtitles hold only some of the lines"
	}
	if _, tag := submatch.SplitLang(sub.Stem); tag != "" && tag != sub.Lang && !titled(m) {
		return "its name says " + tag + ", its text " + sub.Lang
	}
	return ""
}

// titled reports that the tag is the end of the video's name as well: "Dr.No".
func titled(m Match) bool {
	best := m.Best()
	if best == nil {
		return false
	}
	base, _ := submatch.SplitLang(m.Subtitle.Stem)
	end := m.Subtitle.Stem[len(base):]
	return strings.HasSuffix(strings.ToLower(best.Scene.Stem), strings.ToLower(end))
}

// heldBack finds the matches, by position, that must not be placed because
// different transcripts claim their video.
func heldBack(matches []Match, includeLikely bool) map[int]string {
	const (
		unclear = "different transcripts claim this video"
		beaten  = "a different transcript is the confirmed one for this video"
	)
	byScene := map[string][]int{}
	for i, m := range matches {
		if m.Best() != nil && (m.Verdict == Confirmed || m.Verdict == Likely && includeLikely) {
			byScene[m.Best().Scene.ID] = append(byScene[m.Best().Scene.ID], i)
		}
	}
	held := map[int]string{}
	for _, claims := range byScene {
		var confirmed, likely []int
		for _, i := range claims {
			if matches[i].Verdict == Confirmed {
				confirmed = append(confirmed, i)
			} else {
				likely = append(likely, i)
			}
		}
		if len(confirmed) == 0 {
			confirmed, likely = likely, nil
		}
		clash := different(matches, confirmed)
		for _, i := range confirmed {
			if clash {
				held[i] = unclear
			}
		}
		for _, i := range likely {
			switch {
			case clash:
				held[i] = unclear
			case different(matches, append([]int{i}, confirmed...)):
				held[i] = beaten
			}
		}
	}
	return held
}

// different reports that these matches of one video cannot all be right. In one
// language their lengths count. Translations may end at different lines, but not
// be of different parts.
func different(matches []Match, at []int) bool {
	var same, across []Match
	for _, i := range at {
		m := matches[i]
		same = append(same, m)
		m.Subtitle.Lang, m.Subtitle.Runtime, m.Subtitle.VideoLength = "", 0, 0
		across = append(across, m)
	}
	return slices.ContainsFunc(append(submatch.Conflicts(same), submatch.Conflicts(across)...),
		func(c submatch.Conflict) bool { return c.Different })
}

func newPlacement(m Match, best *Candidate, dstStash string, mp *pathmap.Mapper) Placement {
	p := Placement{
		SrcStash: m.Subtitle.Path,
		DstStash: dstStash,
		SceneID:  best.Scene.ID,
		Verdict:  m.Verdict,
		Lang:     m.Subtitle.Lang,
	}
	// The scan listed files by local path already, so SrcStash IS local here;
	// the destination comes from Stash and must be translated.
	p.SrcLocal = m.Subtitle.Path
	p.DstLocal, _ = mp.ToLocal(dstStash) // checked by the caller
	return p
}

func sizeOf(matches []Match, path string) int64 {
	for _, m := range matches {
		if m.Subtitle.Path == path {
			return m.Subtitle.Size
		}
	}
	return 0
}

func trimExtension(name string) string {
	if i := strings.LastIndex(name, "."); i > 0 {
		return name[:i]
	}
	return name
}
