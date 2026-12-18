package evidence

import (
	"context"
	"strings"
	"testing"

	"github.com/Anastylosis/Custodian/internal/keeper"
	"github.com/Anastylosis/Custodian/internal/ledger"
	stash "github.com/Anastylosis/stash-go"
)

// fp builds a file's fingerprint list; an empty value leaves that
// fingerprint off the file altogether.
func fp(oshash, md5 string) []stash.Fingerprint {
	var out []stash.Fingerprint
	if oshash != "" {
		out = append(out, stash.Fingerprint{Type: "oshash", Value: oshash})
	}
	if md5 != "" {
		out = append(out, stash.Fingerprint{Type: "md5", Value: md5})
	}
	return out
}

// oneScene seeds a single scene holding files, the first of them primary.
func oneScene(t *testing.T, l *ledger.Ledger, files ...stash.File) {
	t.Helper()
	seedScenes(t, l, []stash.Scene{{ID: "1", UpdatedAt: "2024-01-01", Files: files}})
}

func findOne(t *testing.T, l *ledger.Ledger, gen MultifileGenerator) Group {
	t.Helper()
	groups, err := gen.Find(context.Background(), l)
	if err != nil {
		t.Fatalf("Find: %v", err)
	}
	if len(groups) != 1 {
		t.Fatalf("Find = %d groups, want 1", len(groups))
	}
	return groups[0]
}

func TestMultifileGeneratorFindsAScenesWithTwoFiles(t *testing.T) {
	l := newTestLedger(t)
	oneScene(t, l,
		stash.File{ID: "f1", Basename: "junk1.mp4", Path: "/data/tmp/junk1.mp4", Size: 100, Fingerprints: fp("h1", "m1")},
		stash.File{ID: "f2", Basename: "2024-01-01_Some.Performer-Some.Title_1080p.mp4",
			Path: "/lib/some performer/2024-01-01_Some.Performer-Some.Title_1080p.mp4", Size: 100, Fingerprints: fp("h1", "m1")})

	g := findOne(t, l, MultifileGenerator{})
	if len(g.SceneIDs) != 1 || g.SceneIDs[0] != "1" {
		t.Errorf("SceneIDs = %v, want [1]", g.SceneIDs)
	}
	if g.Signature != "h1" {
		t.Errorf("Signature = %q, want h1 (the primary file's oshash)", g.Signature)
	}
	if len(g.Evidence) != 1 || g.Evidence[0].Kind != "multifile" {
		t.Fatalf("Evidence = %+v, want one multifile entry", g.Evidence)
	}
	if g.Evidence[0].Value == nil || *g.Evidence[0].Value != 2 {
		t.Errorf("Evidence[0].Value = %v, want 2", g.Evidence[0].Value)
	}
	// f2 is filed (not under /data/tmp) and f1 is staging, so f2 wins.
	if g.Reclaimable != 100 {
		t.Errorf("Reclaimable = %d, want 100 (f1's size, the loser)", g.Reclaimable)
	}
	if len(g.Steps) != 1 || g.Steps[0].Rule != "file_choice" || g.Steps[0].Detail != "f2" || g.Steps[0].Outcome != "filed" {
		t.Errorf("Steps = %+v, want file_choice keeping f2 because it's filed", g.Steps)
	}
}

func TestMultifileGeneratorPrefersStructuredBasenameWhenBothStaging(t *testing.T) {
	l := newTestLedger(t)
	oneScene(t, l,
		stash.File{ID: "f1", Basename: "junk.mp4", Path: "/data/tmp/junk.mp4", Size: 100, Fingerprints: fp("h1", "")},
		stash.File{ID: "f2", Basename: "2024-01-01_Some.Performer-Some.Title_1080p.mp4",
			Path: "/data/tmp/2024-01-01_Some.Performer-Some.Title_1080p.mp4", Size: 100, Fingerprints: fp("h1", "")})

	steps := findOne(t, l, MultifileGenerator{}).Steps
	if len(steps) != 1 || steps[0].Detail != "f2" || steps[0].Outcome != "structured basename" {
		t.Errorf("Steps = %+v, want file_choice keeping f2 for its structured basename", steps)
	}
}

func TestMultifileGeneratorFallsBackToLowestFileID(t *testing.T) {
	l := newTestLedger(t)
	oneScene(t, l,
		stash.File{ID: "f2", Basename: "b.mp4", Path: "/data/tmp/b.mp4", Size: 100, Fingerprints: fp("h1", "")},
		stash.File{ID: "f1", Basename: "a.mp4", Path: "/data/tmp/a.mp4", Size: 100, Fingerprints: fp("h1", "")})

	steps := findOne(t, l, MultifileGenerator{}).Steps
	if len(steps) != 1 || steps[0].Detail != "f1" || steps[0].Outcome != "tie: lowest file id" {
		t.Errorf("Steps = %+v, want file_choice keeping f1 (lowest id)", steps)
	}
}

// Stash's file ids are integers. Compared as strings "10" sorts before "9",
// and the newer file won the tiebreak that says the older one does.
func TestMultifileGeneratorComparesFileIDsAsNumbers(t *testing.T) {
	l := newTestLedger(t)
	oneScene(t, l,
		stash.File{ID: "10", Basename: "b.mp4", Path: "/data/tmp/b.mp4", Size: 100, Fingerprints: fp("h1", "")},
		stash.File{ID: "9", Basename: "a.mp4", Path: "/data/tmp/a.mp4", Size: 100, Fingerprints: fp("h1", "")})

	steps := findOne(t, l, MultifileGenerator{}).Steps
	if len(steps) != 1 || steps[0].Detail != "9" {
		t.Errorf("Steps = %+v, want file_choice keeping 9, the lower id", steps)
	}
}

func TestLowerFileID(t *testing.T) {
	cases := []struct {
		a, b string
		want bool
	}{
		{"9", "10", true},
		{"10", "9", false},
		{"7", "7", false},
		{"f1", "f2", true}, // not numbers: fall back to the string order
		{"f2", "f1", false},
		{"9", "f1", true}, // a mixed pair has no numeric order either
	}
	for _, tc := range cases {
		if got := lowerFileID(tc.a, tc.b); got != tc.want {
			t.Errorf("lowerFileID(%q, %q) = %v, want %v", tc.a, tc.b, got, tc.want)
		}
	}
}

// The staging prefixes and the filed test are the operator's, not
// keeper.DefaultRules': a library that stages under /mnt/inbox has nothing
// under /data/tmp, and DefaultRules called both of these files filed.
func TestMultifileGeneratorRanksFilesByTheConfiguredKeeperRules(t *testing.T) {
	l := newTestLedger(t)
	oneScene(t, l,
		stash.File{ID: "1", Basename: "clip.mp4", Path: "/mnt/inbox/clip.mp4", Size: 100, Fingerprints: fp("h1", "m1")},
		stash.File{ID: "2", Basename: "clip.mp4", Path: "/mnt/library/Some Performer/clip.mp4", Size: 100, Fingerprints: fp("h1", "m1")})

	rules := keeper.DefaultRules()
	rules.StagingPrefixes = []string{"/mnt/inbox"}
	rules.Filed = func(p string) bool { return strings.HasPrefix(p, "/mnt/") }

	steps := findOne(t, l, MultifileGenerator{Rules: rules}).Steps
	if len(steps) != 1 || steps[0].Detail != "2" || steps[0].Outcome != "filed" {
		t.Errorf("Steps = %+v, want file_choice keeping 2, the one outside the configured staging prefix", steps)
	}
}

// A file already parked in the quarantine directory is under the library
// root, so a plain "is it in the library?" test calls it filed — and the
// generator would keep the copy custodian had set aside to delete.
func TestMultifileGeneratorNeverCallsTheQuarantineDirectoryFiled(t *testing.T) {
	l := newTestLedger(t)
	oneScene(t, l,
		stash.File{ID: "1", Basename: "clip.mp4", Path: "/data/_quarantine/clip.mp4", Size: 100, Fingerprints: fp("h1", "m1")},
		stash.File{ID: "2", Basename: "clip.mp4", Path: "/data/Some Performer/clip.mp4", Size: 100, Fingerprints: fp("h1", "m1")})

	rules := keeper.DefaultRules()
	rules.QuarantineDir = "/data/_quarantine"
	steps := findOne(t, l, MultifileGenerator{Rules: rules}).Steps
	if len(steps) != 1 || steps[0].Detail != "2" || steps[0].Outcome != "filed" {
		t.Errorf("Steps = %+v, want file_choice keeping 2: file 1 sits in quarantine", steps)
	}
}

func TestMultifileGeneratorIgnoresSingleFileScenes(t *testing.T) {
	ctx := context.Background()
	l := newTestLedger(t)
	seedScenes(t, l, []stash.Scene{fixtureScene("1", 100, 1000, "h1")})

	groups, err := MultifileGenerator{}.Find(ctx, l)
	if err != nil {
		t.Fatalf("Find: %v", err)
	}
	if len(groups) != 0 {
		t.Errorf("Find = %d groups, want 0", len(groups))
	}
}

func TestMultifileGeneratorVerdictIsCertainForByteEquivalentFiles(t *testing.T) {
	ctx := context.Background()
	cases := []struct {
		name string
		a, b []stash.Fingerprint
	}{
		{"md5 and oshash agree", fp("h1", "m1"), fp("h1", "m1")},
		{"no md5 on the server: oshash and size", fp("h1", ""), fp("h1", "")},
		{"md5 on one file only: oshash and size still agree", fp("h1", "m1"), fp("h1", "")},
		{"md5 alone", fp("", "m1"), fp("", "m1")},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			l := newTestLedger(t)
			oneScene(t, l,
				stash.File{ID: "1", Basename: "a.mp4", Path: "/lib/a.mp4", Size: 100, Fingerprints: tc.a},
				stash.File{ID: "2", Basename: "a.dup.mp4", Path: "/lib/a.dup.mp4", Size: 100, Fingerprints: tc.b})

			summary, err := Run(ctx, l, []Generator{MultifileGenerator{}}, Policy{Tolerance: DefaultTolerance})
			if err != nil {
				t.Fatalf("Run: %v", err)
			}
			if summary.Certain != 1 || summary.MultifileMismatch != 0 {
				t.Errorf("summary = %+v, want one certain group", summary)
			}
		})
	}
}

// Files also land on one scene through sceneMerge and sceneAssignFile, which
// take whatever they are given. Those are two encodes of a scene, or two
// scenes: nothing a lowest-file-id tiebreak should be deleting one of.
func TestMultifileGeneratorHoldsASceneWhoseFilesDifferForReview(t *testing.T) {
	ctx := context.Background()
	cases := []struct {
		name         string
		a, b         stash.File
		wantInReason string
	}{
		{"different md5",
			stash.File{Size: 100, Fingerprints: fp("h1", "m1")}, stash.File{Size: 100, Fingerprints: fp("h1", "m2")},
			"md5 m1 vs m2"},
		{"different oshash, no md5",
			stash.File{Size: 100, Fingerprints: fp("h1", "")}, stash.File{Size: 100, Fingerprints: fp("h2", "")},
			"oshash h1 vs h2"},
		{"same md5 but the oshash disagrees",
			stash.File{Size: 100, Fingerprints: fp("h1", "m1")}, stash.File{Size: 100, Fingerprints: fp("h2", "m1")},
			"oshash h1 vs h2"},
		{"same oshash, different size",
			stash.File{Size: 100, Fingerprints: fp("h1", "")}, stash.File{Size: 90, Fingerprints: fp("h1", "")},
			"size 100 vs 90 bytes"},
		{"one file carries no fingerprint",
			stash.File{Size: 100, Fingerprints: fp("h1", "m1")}, stash.File{Size: 100},
			"no fingerprint in common"},
		{"md5 on one, oshash on the other",
			stash.File{Size: 100, Fingerprints: fp("", "m1")}, stash.File{Size: 100, Fingerprints: fp("h1", "")},
			"no fingerprint in common"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			l := newTestLedger(t)
			tc.a.ID, tc.a.Basename, tc.a.Path = "1", "a.mp4", "/lib/a.mp4"
			tc.b.ID, tc.b.Basename, tc.b.Path = "2", "b.mp4", "/lib/b.mp4"
			oneScene(t, l, tc.a, tc.b)

			summary, err := Run(ctx, l, []Generator{MultifileGenerator{}}, Policy{Tolerance: DefaultTolerance})
			if err != nil {
				t.Fatalf("Run: %v", err)
			}
			if summary.Certain != 0 || summary.Conflicted != 1 || summary.MultifileMismatch != 1 {
				t.Fatalf("summary = %+v, want the group conflicted and counted as a mismatch, never certain", summary)
			}

			groups, err := l.Groups(ctx, ledger.GroupFilter{})
			if err != nil || len(groups) != 1 {
				t.Fatalf("Groups = %+v, %v", groups, err)
			}
			g := groups[0]
			if g.Verdict != Conflicted {
				t.Fatalf("Verdict = %q, want conflicted", g.Verdict)
			}
			if !strings.Contains(g.Reason, "file 1 and file 2") || !strings.Contains(g.Reason, tc.wantInReason) {
				t.Errorf("Reason = %q, want it to name both files and %q", g.Reason, tc.wantInReason)
			}
			if hasEvidenceKind(&g, "multifile") {
				t.Errorf("Evidence = %+v, want no `multifile` row: apply reads that kind as files safe to delete", g.Evidence)
			}
			if !hasEvidenceKind(&g, "multifile_mismatch") {
				t.Errorf("Evidence = %+v, want a multifile_mismatch row", g.Evidence)
			}
			if !strings.Contains(g.Evidence[0].Detail, "/lib/a.mp4") || !strings.Contains(g.Evidence[0].Detail, "/lib/b.mp4") {
				t.Errorf("Evidence detail = %q, want both paths", g.Evidence[0].Detail)
			}
			if len(g.Steps) != 0 {
				t.Errorf("Steps = %+v, want no file_choice: nobody chose between different files", g.Steps)
			}
			if g.Reclaimable != 100 && g.Reclaimable != 90 {
				t.Errorf("Reclaimable = %d, want everything but the largest file", g.Reclaimable)
			}
		})
	}
}

// Every file must match every other: two copies and a third, different file
// is still a scene holding different content.
func TestMultifileGeneratorOneOddFileOutOfThreeIsAMismatch(t *testing.T) {
	l := newTestLedger(t)
	oneScene(t, l,
		stash.File{ID: "1", Basename: "a.mp4", Path: "/lib/a.mp4", Size: 100, Fingerprints: fp("h1", "m1")},
		stash.File{ID: "2", Basename: "a.dup.mp4", Path: "/lib/a.dup.mp4", Size: 100, Fingerprints: fp("h1", "m1")},
		stash.File{ID: "3", Basename: "b.mp4", Path: "/lib/b.mp4", Size: 300, Fingerprints: fp("h3", "m3")})

	g := findOne(t, l, MultifileGenerator{})
	if !hasEvidenceKind(&g, "multifile_mismatch") || len(g.Steps) != 0 {
		t.Fatalf("group = %+v, want a mismatch with no file_choice", g)
	}
	if g.Reclaimable != 200 {
		t.Errorf("Reclaimable = %d, want 200 (all but the largest)", g.Reclaimable)
	}
}

// A scene that was a clean multifile group and then gained a different file
// — a sceneMerge between two scans — must lose the file_choice the earlier
// scan stored, not only its verdict.
func TestRunClearsAnEarlierFileChoiceWhenTheFilesStopMatching(t *testing.T) {
	ctx := context.Background()
	l := newTestLedger(t)
	a := stash.File{ID: "1", Basename: "a.mp4", Path: "/lib/a.mp4", Size: 100, Fingerprints: fp("h1", "m1")}
	b := stash.File{ID: "2", Basename: "a.dup.mp4", Path: "/lib/a.dup.mp4", Size: 100, Fingerprints: fp("h1", "m1")}
	oneScene(t, l, a, b)
	if _, err := Run(ctx, l, []Generator{MultifileGenerator{}}, Policy{Tolerance: DefaultTolerance}); err != nil {
		t.Fatalf("Run: %v", err)
	}
	groups, _ := l.Groups(ctx, ledger.GroupFilter{Verdict: Certain})
	if len(groups) != 1 || len(groups[0].Steps) != 1 {
		t.Fatalf("after the first scan: %+v, want one certain group with its file_choice", groups)
	}

	b.Fingerprints = fp("h2", "m2")
	b.Size = 250
	oneScene(t, l, a, b)
	if _, err := Run(ctx, l, []Generator{MultifileGenerator{}}, Policy{Tolerance: DefaultTolerance}); err != nil {
		t.Fatalf("Run again: %v", err)
	}
	groups, err := l.Groups(ctx, ledger.GroupFilter{})
	if err != nil || len(groups) != 1 {
		t.Fatalf("Groups = %+v, %v", groups, err)
	}
	if groups[0].Verdict != Conflicted || len(groups[0].Steps) != 0 {
		t.Errorf("group = %s with steps %+v, want conflicted and no file_choice left to apply", groups[0].Verdict, groups[0].Steps)
	}
}

// Nothing downstream may turn a mismatch into `certain`: not an operator
// decision recorded against the same signature, and not the canonical
// judgement, which would otherwise see one scene matching its own runtime.
func TestAMultifileMismatchIsNeverPromotedToCertain(t *testing.T) {
	ctx := context.Background()
	l := newTestLedger(t)
	oneScene(t, l,
		stash.File{ID: "1", Basename: "a.mp4", Path: "/lib/a.mp4", Size: 100, Duration: 1000, Fingerprints: fp("h1", "m1")},
		stash.File{ID: "2", Basename: "b.mp4", Path: "/lib/b.mp4", Size: 300, Duration: 400, Fingerprints: fp("h2", "m2")})
	putCanonical(t, l, "1", "stash-box", "https://sb", 1000)
	if err := l.PutDecision(ctx, ledger.Decision{
		Key: "h1", Kind: "duplicate", DecidedAt: "2024-01-01T00:00:00Z", Notes: "confirmed",
	}); err != nil {
		t.Fatalf("PutDecision: %v", err)
	}

	summary, err := Run(ctx, l, []Generator{MultifileGenerator{}}, Policy{Tolerance: DefaultTolerance})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if summary.Certain != 0 || summary.Conflicted != 1 {
		t.Fatalf("summary = %+v, want the mismatch conflicted", summary)
	}
	sum, err := Rejudge(ctx, l, DefaultTrimmed)
	if err != nil {
		t.Fatalf("Rejudge: %v", err)
	}
	if sum.ToCertain+sum.ToPartial+sum.ToMistag != 0 {
		t.Errorf("Rejudge moved a one-scene group: %+v", sum)
	}
	groups, _ := l.Groups(ctx, ledger.GroupFilter{Verdict: Conflicted})
	if len(groups) != 1 {
		t.Errorf("conflicted groups = %d, want the mismatch still held", len(groups))
	}
}

// A clean multifile group is one scene too, and a canonical runtime says
// nothing about whether its files are copies of each other.
func TestACleanMultifileGroupIsNotJudgedAgainstCanonicals(t *testing.T) {
	ctx := context.Background()
	l := newTestLedger(t)
	oneScene(t, l,
		stash.File{ID: "1", Basename: "a.mp4", Path: "/lib/a.mp4", Size: 100, Duration: 1400, Fingerprints: fp("h1", "m1")},
		stash.File{ID: "2", Basename: "a.dup.mp4", Path: "/lib/a.dup.mp4", Size: 100, Duration: 1400, Fingerprints: fp("h1", "m1")})
	putCanonical(t, l, "1", "stash-box", "https://sb", 1000)

	summary, err := Run(ctx, l, []Generator{MultifileGenerator{}}, Policy{Tolerance: DefaultTolerance})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if summary.Certain != 1 || summary.Mistag != 0 {
		t.Errorf("summary = %+v, want the copies still certain", summary)
	}
}
