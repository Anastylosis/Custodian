package subs

import (
	"strings"
	"testing"
	"time"

	"github.com/Anastylosis/Custodian/internal/pathmap"
)

// BuildPlacement decides where a subtitle file is moved to. Every decision it
// makes is destructive in the sense that matters: the file leaves where the
// user put it. These tests pin the refusals as hard as the moves, because a
// wrong placement is worse than no placement.

func mapper(t *testing.T) *pathmap.Mapper {
	t.Helper()
	mp, err := pathmap.New([]pathmap.Rule{{StashPrefix: "/stash/video", LocalPrefix: "/mnt/video"}})
	if err != nil {
		t.Fatalf("pathmap.New: %v", err)
	}
	return mp
}

// match builds a Match whose best candidate points at scenePath.
func match(subPath, lang string, size int64, verdict Verdict, sceneID, scenePath string) Match {
	return Match{
		Subtitle: Subtitle{Path: subPath, Lang: lang, Size: size},
		Verdict:  verdict,
		Candidates: []Candidate{{
			Scene: SceneRef{ID: sceneID, Path: scenePath},
		}},
	}
}

func TestBuildPlacementNamesDestinationAfterTheVideo(t *testing.T) {
	m := match("/mnt/loose/whatever.srt", "en", 100, Confirmed, "42", "/stash/video/Show/Ep01.1080p.mkv")

	plan := BuildPlacement([]Match{m}, mapper(t), false)

	if len(plan.Moves) != 1 {
		t.Fatalf("moves = %d, want 1 (skipped: %+v)", len(plan.Moves), plan.Skipped)
	}
	got := plan.Moves[0]

	// <video-stem>.<lang>.<ext>. The language is what allows a second track on
	// the same scene: a bare <stem>.srt is filed by Stash as language "00", so
	// two undetected tracks would collide on one filename.
	if want := "/stash/video/Show/Ep01.1080p.en.srt"; got.DstStash != want {
		t.Errorf("DstStash = %q, want %q", got.DstStash, want)
	}
	if got.SceneID != "42" {
		t.Errorf("SceneID = %q, want 42", got.SceneID)
	}
}

// The destination comes from Stash and has to be translated before anything
// touches the disk. Getting this wrong writes outside the library.
func TestBuildPlacementTranslatesDestinationToALocalPath(t *testing.T) {
	m := match("/mnt/loose/x.srt", "en", 100, Confirmed, "1", "/stash/video/A/B.mkv")

	plan := BuildPlacement([]Match{m}, mapper(t), false)

	if want := "/mnt/video/A/B.en.srt"; plan.Moves[0].DstLocal != want {
		t.Errorf("DstLocal = %q, want %q", plan.Moves[0].DstLocal, want)
	}
	// The scan listed files by local path already, so the source needs no
	// translation.
	if plan.Moves[0].SrcLocal != "/mnt/loose/x.srt" {
		t.Errorf("SrcLocal = %q, should be the path as scanned", plan.Moves[0].SrcLocal)
	}
}

func TestBuildPlacementSkipsAnUnmappedDestination(t *testing.T) {
	m := match("/mnt/loose/x.srt", "en", 100, Confirmed, "1", "/elsewhere/A/B.mkv")

	plan := BuildPlacement([]Match{m}, mapper(t), false)

	if len(plan.Moves) != 0 || len(plan.Skipped) != 1 || !strings.Contains(plan.Skipped[0].Reason, "path_map") {
		t.Fatalf("plan = %+v; want the subtitle skipped, naming path_map", plan)
	}
}

// A wrong language tag is worse than none: Stash files the caption under it,
// and the user sees a track claiming to be a language it is not.
func TestBuildPlacementRefusesWhenLanguageIsUnknown(t *testing.T) {
	m := match("/mnt/loose/x.srt", "", 100, Confirmed, "1", "/stash/video/A/B.mkv")

	plan := BuildPlacement([]Match{m}, mapper(t), false)

	if len(plan.Moves) != 0 {
		t.Fatalf("moved a subtitle with no detected language: %+v", plan.Moves)
	}
	if len(plan.Skipped) != 1 || plan.Skipped[0].Reason != "language could not be detected" {
		t.Errorf("skipped = %+v, want one entry naming the language", plan.Skipped)
	}
}

// Ambiguous exists so the caller can decline to act. Treating it as a match
// would move a subtitle onto a video it may not belong to.
func TestBuildPlacementRefusesAmbiguousAndUnmatched(t *testing.T) {
	for _, v := range []Verdict{Ambiguous, Unmatched} {
		plan := BuildPlacement(
			[]Match{match("/mnt/loose/x.srt", "en", 100, v, "1", "/stash/video/A/B.mkv")},
			mapper(t), true /* even with likely included */)

		if len(plan.Moves) != 0 {
			t.Errorf("verdict %s produced a move", v)
		}
		if len(plan.Skipped) != 1 {
			t.Fatalf("verdict %s: skipped = %+v, want one entry", v, plan.Skipped)
		}
		if plan.Skipped[0].Reason == "" {
			t.Errorf("verdict %s skipped with no reason", v)
		}
	}
}

// Likely is opt-in. Defaulting it on would act on the weaker evidence without
// the caller asking.
func TestBuildPlacementLikelyIsOptIn(t *testing.T) {
	m := match("/mnt/loose/x.srt", "en", 100, Likely, "1", "/stash/video/A/B.mkv")

	if plan := BuildPlacement([]Match{m}, mapper(t), false); len(plan.Moves) != 0 {
		t.Error("Likely moved without includeLikely")
	}
	if plan := BuildPlacement([]Match{m}, mapper(t), true); len(plan.Moves) != 1 {
		t.Error("Likely did not move with includeLikely")
	}
}

func TestBuildPlacementSkipsWhenThereIsNoCandidate(t *testing.T) {
	m := Match{
		Subtitle: Subtitle{Path: "/mnt/loose/x.srt", Lang: "en"},
		Verdict:  Confirmed, // verdict says yes, but nothing to point at
	}

	plan := BuildPlacement([]Match{m}, mapper(t), false)

	if len(plan.Moves) != 0 {
		t.Fatal("moved a match with no candidate")
	}
	if len(plan.Skipped) != 1 || plan.Skipped[0].Reason != "no match" {
		t.Errorf("skipped = %+v", plan.Skipped)
	}
}

// Duplicate downloads of one transcript are a real case. Both resolve to the
// same destination, and only one can have it.
func TestBuildPlacementKeepsTheFullerOfTwoDuplicates(t *testing.T) {
	small := match("/mnt/loose/small.srt", "en", 100, Confirmed, "1", "/stash/video/A/B.mkv")
	large := match("/mnt/loose/large.srt", "en", 900, Confirmed, "1", "/stash/video/A/B.mkv")

	// Whichever order they arrive in, the larger file must win.
	for _, tc := range []struct {
		name    string
		matches []Match
	}{
		{"smaller first", []Match{small, large}},
		{"larger first", []Match{large, small}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			plan := BuildPlacement(tc.matches, mapper(t), false)

			if len(plan.Moves) != 1 {
				t.Fatalf("moves = %d, want 1 — both claimed the same destination", len(plan.Moves))
			}
			if plan.Moves[0].SrcStash != "/mnt/loose/large.srt" {
				t.Errorf("kept %q, want the larger transcript", plan.Moves[0].SrcStash)
			}
			// The loser is reported, never deleted.
			if len(plan.Skipped) != 1 || plan.Skipped[0].SrcStash != "/mnt/loose/small.srt" {
				t.Errorf("skipped = %+v, want the smaller file reported", plan.Skipped)
			}
		})
	}
}

// Two different transcripts for one video: one of them belongs elsewhere, and
// calling it a duplicate would hide that.
func TestBuildPlacementTellsDifferentTranscriptsFromDuplicates(t *testing.T) {
	sub := func(name string, verdict Verdict, minutes int) Match {
		m := match("/mnt/loose/"+name+".srt", "en", 100, verdict, "1", "/stash/video/A/B.mkv")
		m.Subtitle.Stem, m.Subtitle.Runtime = name, time.Duration(minutes)*time.Minute
		return m
	}
	larger := func(m Match) Match { m.Subtitle.Size = 900; return m }
	german := func(m Match) Match { m.Subtitle.Lang = "de"; return m }
	for _, tc := range []struct {
		name          string
		matches       []Match
		includeLikely bool
		moved         string
		skipped       int
	}{
		{"two parts, both confirmed", []Match{sub("Harbor Part 1", Confirmed, 20), sub("Harbor Part 2", Confirmed, 20)}, false, "", 2},
		{"two lengths, one confirmed", []Match{sub("Harbor x", Likely, 12), sub("Harbor", Confirmed, 20)}, true, "Harbor", 1},
		{"two likely ones", []Match{sub("Harbor x", Likely, 12), sub("Harbor", Likely, 20)}, true, "", 2},
		{"likely ones are not asked for", []Match{sub("Harbor x", Likely, 12), sub("Harbor", Confirmed, 20)}, false, "Harbor", 1},
		{"two copies and another", []Match{sub("Harbor", Confirmed, 20), sub("Harbor (1)", Confirmed, 20), sub("Harbor x", Likely, 12)}, true, "Harbor", 2},
		{"a likely copy of the confirmed one", []Match{sub("Harbor", Confirmed, 20), larger(sub("Harbor (1)", Likely, 20)), sub("Harbor x", Likely, 12)}, true, "Harbor", 2},
		{"parts in two languages", []Match{sub("Harbor Part 1", Confirmed, 20), german(sub("Harbor Part 2", Confirmed, 20))}, false, "", 2},
		{"translations of two lengths", []Match{sub("Harbor", Confirmed, 20), german(sub("Harbor", Confirmed, 16))}, false, "HarborHarbor", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			plan := BuildPlacement(tc.matches, mapper(t), tc.includeLikely)
			moved := ""
			for _, m := range plan.Moves {
				moved += strings.TrimSuffix(strings.TrimPrefix(m.SrcStash, "/mnt/loose/"), ".srt")
			}
			if moved != tc.moved || len(plan.Skipped) != tc.skipped {
				t.Errorf("moved %q, skipped %+v; want %q and %d skipped", moved, plan.Skipped, tc.moved, tc.skipped)
			}
		})
	}
}

// Different languages for one video are not duplicates — that is the whole
// reason the language is stamped into the filename.
func TestBuildPlacementKeepsBothWhenLanguagesDiffer(t *testing.T) {
	en := match("/mnt/loose/a.srt", "en", 100, Confirmed, "1", "/stash/video/A/B.mkv")
	es := match("/mnt/loose/b.srt", "es", 100, Confirmed, "1", "/stash/video/A/B.mkv")

	plan := BuildPlacement([]Match{en, es}, mapper(t), false)

	if len(plan.Moves) != 2 {
		t.Fatalf("moves = %d, want 2 (skipped: %+v)", len(plan.Moves), plan.Skipped)
	}
	seen := map[string]bool{}
	for _, m := range plan.Moves {
		seen[m.DstStash] = true
	}
	for _, want := range []string{"/stash/video/A/B.en.srt", "/stash/video/A/B.es.srt"} {
		if !seen[want] {
			t.Errorf("missing destination %q", want)
		}
	}
}

// The source extension is preserved: a .vtt must not become a .srt, because
// the file's contents are still WebVTT.
func TestBuildPlacementPreservesTheSubtitleExtension(t *testing.T) {
	m := match("/mnt/loose/x.vtt", "en", 100, Confirmed, "1", "/stash/video/A/B.mkv")

	plan := BuildPlacement([]Match{m}, mapper(t), false)

	if want := "/stash/video/A/B.en.vtt"; plan.Moves[0].DstStash != want {
		t.Errorf("DstStash = %q, want %q", plan.Moves[0].DstStash, want)
	}
}

// PlannedMoves is the handover to the shared mover, which owns the
// never-overwrite guarantee. Dropping a field here would move a file to an
// empty path.
func TestPlannedMovesCarriesEveryPath(t *testing.T) {
	plan := BuildPlacement(
		[]Match{match("/mnt/loose/x.srt", "en", 100, Confirmed, "1", "/stash/video/A/B.mkv")},
		mapper(t), false)

	moves := plan.PlannedMoves()
	if len(moves) != 1 {
		t.Fatalf("PlannedMoves = %d, want 1", len(moves))
	}
	got := moves[0]
	if got.SrcStash == "" || got.DstStash == "" || got.SrcLocal == "" || got.DstLocal == "" {
		t.Errorf("PlannedMove has an empty path: %+v", got)
	}
	if got.DstLocal != plan.Moves[0].DstLocal {
		t.Errorf("DstLocal = %q, want %q", got.DstLocal, plan.Moves[0].DstLocal)
	}
}

func TestTrimExtension(t *testing.T) {
	for in, want := range map[string]string{
		"Ep01.1080p.mkv": "Ep01.1080p",
		"noext":          "noext",
		// A leading dot is the whole name, not an extension.
		".hidden": ".hidden",
	} {
		if got := trimExtension(in); got != want {
			t.Errorf("trimExtension(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestBuildPlacementLeavesUnsureLanguages(t *testing.T) {
	for stem, moved := range map[string]bool{
		"clip": true, "clip.en": true, "clip.eng": true, "clip.en.sdh": true,
		"clip.en.forced": false, "clip.forced": false, "clip.fr": false,
		"clip.forced.en": false, "clip (forced)": false, "The Forced March": true, "clip - Forced Landing": true,
	} {
		m := match("/mnt/loose/"+stem+".srt", "en", 100, Confirmed, "1", "/stash/video/A/B.mkv")
		m.Subtitle.Stem = stem
		if plan := BuildPlacement([]Match{m}, mapper(t), false); (len(plan.Moves) == 1) != moved {
			t.Errorf("%s: moves %v, skipped %v", stem, plan.Moves, plan.Skipped)
		}
	}
}

func TestBuildPlacementTitleLikeALanguage(t *testing.T) {
	m := match("/mnt/loose/Dr.no.srt", "en", 100, Confirmed, "1", "/stash/video/A/Dr.No.mkv")
	m.Subtitle.Stem, m.Candidates[0].Scene.Stem = "Dr.no", "Dr.No"
	if plan := BuildPlacement([]Match{m}, mapper(t), false); len(plan.Moves) != 1 {
		t.Errorf("skipped %v", plan.Skipped)
	}
}

func TestBuildPlacementSaysWhyTheConfirmedOneWins(t *testing.T) {
	small := match("/mnt/loose/a.srt", "en", 100, Confirmed, "1", "/stash/video/A/B.mkv")
	large := match("/mnt/loose/b.srt", "en", 900, Likely, "1", "/stash/video/A/B.mkv")
	plan := BuildPlacement([]Match{large, small}, mapper(t), true)
	if len(plan.Moves) != 1 || plan.Moves[0].SrcStash != "/mnt/loose/a.srt" || len(plan.Skipped) != 1 || plan.Skipped[0].Reason != "duplicate of a confirmed one" {
		t.Errorf("moves %v, skipped %v", plan.Moves, plan.Skipped)
	}
}
