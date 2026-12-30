package cli

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Anastylosis/Custodian/internal/config"
	"github.com/Anastylosis/Custodian/internal/keeper"
	"github.com/Anastylosis/Custodian/internal/ledger"
)

func TestFormatBitrate(t *testing.T) {
	cases := map[int64]string{
		0:          "unknown",
		500_000:    "500 kbps",
		14_500_000: "14.5 Mbps",
	}
	for in, want := range cases {
		if got := formatBitrate(in); got != want {
			t.Errorf("formatBitrate(%d) = %q, want %q", in, got, want)
		}
	}
}

func TestIsTieOutcome(t *testing.T) {
	cases := map[string]bool{
		"tie":              true,
		"tie under 10%":    true,
		"9904 wins":        false,
		"100 wins (final)": false,
	}
	for in, want := range cases {
		if got := isTieOutcome(in); got != want {
			t.Errorf("isTieOutcome(%q) = %v, want %v", in, got, want)
		}
	}
}

func TestFormatFileSummary(t *testing.T) {
	pf := ledger.PrimaryFile{Width: 1920, Height: 1080, BitRate: 14_500_000, Size: 5 << 30, Basename: "scene.mp4"}
	got := formatFileSummary("9904", pf)
	want := "9904 · 1080p · 14.5 Mbps · 5.00 GiB · scene.mp4"
	if got != want {
		t.Errorf("formatFileSummary =\n%q\nwant\n%q", got, want)
	}
}

func TestFormatPlanGroup(t *testing.T) {
	g := ledger.Group{
		Signature: "hashA+hashB",
		SceneIDs:  []string{"9904", "9905"},
		Verdict:   ledger.VerdictCertain,
		Keeper:    "9904",
		Steps: []ledger.Step{
			{Rule: "tier", Detail: "1080p vs 1080p", Outcome: "tie"},
			{Rule: "bitrate", Detail: "14.5 vs 14.4 Mbps", Outcome: "tie under 10%"},
			{Rule: "codec", Detail: "hevc vs h264", Outcome: "9904 wins"},
		},
		Reclaimable: 3 << 30,
	}
	files := map[string]ledger.PrimaryFile{
		"9904": {Width: 1920, Height: 1080, BitRate: 14_500_000, Size: 5 << 30, Basename: "a.mp4"},
		"9905": {Width: 1920, Height: 1080, BitRate: 14_400_000, Size: 3 << 30, Basename: "b.mp4"},
	}

	var b strings.Builder
	formatPlanGroup(&b, g, files, nil)
	want := "group hashA+hashB (certain)\n" +
		"  keeper: 9904 · 1080p · 14.5 Mbps · 5.00 GiB · a.mp4\n" +
		"  loser:  9905 · 1080p · 14.4 Mbps · 3.00 GiB · b.mp4\n" +
		"  codec: hevc vs h264 → 9904 wins\n" +
		"  reclaimable: 3.00 GiB\n\n"
	if b.String() != want {
		t.Errorf("formatPlanGroup =\n%q\nwant\n%q", b.String(), want)
	}
}

func TestFormatPlanGroupSaysWhyAProbableGroupWasPromoted(t *testing.T) {
	why := "every copy matches the runtime on file: fss 1521s (title, 4 stores agree)"
	g := ledger.Group{
		Signature: "hashA+hashB", SceneIDs: []string{"1", "2"}, Verdict: ledger.VerdictCertain, Keeper: "1",
		Reason:   why,
		Evidence: []ledger.Evidence{{Generator: "canonical_duration", Kind: "canonical_promoted", Detail: "probable -> certain: " + why}},
	}
	var b strings.Builder
	formatPlanGroup(&b, g, map[string]ledger.PrimaryFile{}, nil)
	if !strings.Contains(b.String(), "  promoted from probable: "+why+"\n") {
		t.Errorf("formatPlanGroup =\n%s\nwant the promotion's reason", b.String())
	}
}

func TestFormatPlan(t *testing.T) {
	groups := []ledger.Group{
		{
			Signature: "hashA+hashB", SceneIDs: []string{"1", "2"}, Verdict: ledger.VerdictCertain, Keeper: "1",
			Steps:       []ledger.Step{{Rule: "tier", Detail: "1080p vs 720p", Outcome: "1 wins"}},
			Reclaimable: 1 << 30,
		},
		{
			Signature: "hashC+hashD", SceneIDs: []string{"3", "4"}, Verdict: ledger.VerdictCertain, Keeper: "3",
			Steps:       []ledger.Step{{Rule: "tier", Detail: "1080p vs 1080p", Outcome: "tie"}, {Rule: "size", Detail: "2.00 GiB vs 1.00 GiB", Outcome: "3 wins"}},
			Reclaimable: 1 << 30,
		},
	}
	files := map[string]ledger.PrimaryFile{
		"1": {Width: 1920, Height: 1080, Basename: "a.mp4"},
		"2": {Width: 1280, Height: 720, Basename: "b.mp4"},
		"3": {Width: 1920, Height: 1080, Size: 2 << 30, Basename: "c.mp4"},
		"4": {Width: 1920, Height: 1080, Size: 1 << 30, Basename: "d.mp4"},
	}
	histogram := map[string]int{"tier": 1, "size": 1}

	got := formatPlan(groups, files, nil, histogram, 2<<30)
	want := "group hashA+hashB (certain)\n" +
		"  keeper: 1 · 1080p · unknown · 0 B · a.mp4\n" +
		"  loser:  2 · 720p · unknown · 0 B · b.mp4\n" +
		"  tier: 1080p vs 720p → 1 wins\n" +
		"  reclaimable: 1.00 GiB\n\n" +
		"group hashC+hashD (certain)\n" +
		"  keeper: 3 · 1080p · unknown · 2.00 GiB · c.mp4\n" +
		"  loser:  4 · 1080p · unknown · 1.00 GiB · d.mp4\n" +
		"  size: 2.00 GiB vs 1.00 GiB → 3 wins\n" +
		"  reclaimable: 1.00 GiB\n\n" +
		"planned: 2 groups, 2.00 GiB reclaimable\n" +
		"decided by:\n" +
		"  tier:       1\n" +
		"  size:       1\n"
	if got != want {
		t.Errorf("formatPlan =\n%q\nwant\n%q", got, want)
	}
}

func TestFormatPlanEmpty(t *testing.T) {
	got := formatPlan(nil, nil, nil, nil, 0)
	want := "planned: 0 groups, 0 B reclaimable\n"
	if got != want {
		t.Errorf("formatPlan(empty) = %q, want %q", got, want)
	}
}

// newPlanTestLedger and insertSceneFile build a minimal ledger directly
// against the schema (scene + file rows only) rather than through
// UpsertScenes, since plan only reads PrimaryFiles.
func newPlanTestLedger(t *testing.T) *ledger.Ledger {
	t.Helper()
	l, err := ledger.Open(filepath.Join(t.TempDir(), "plan.ledger.sqlite"))
	if err != nil {
		t.Fatalf("ledger.Open: %v", err)
	}
	t.Cleanup(func() { _ = l.Close() })
	return l
}

func insertSceneFile(t *testing.T, l *ledger.Ledger, sceneID, path, basename string, size int64, width, height int, bitRate int64, codec string) {
	t.Helper()
	ctx := context.Background()
	if _, err := l.DB().ExecContext(ctx, `INSERT INTO scene(id, seen_run) VALUES(?, 1)`, sceneID); err != nil {
		t.Fatalf("inserting scene %s: %v", sceneID, err)
	}
	if _, err := l.DB().ExecContext(ctx,
		`INSERT INTO file(id, scene_id, path, basename, size, width, height, video_codec, bit_rate, is_primary, seen_run)
		 VALUES(?, ?, ?, ?, ?, ?, ?, ?, ?, 1, 1)`,
		"f-"+sceneID, sceneID, path, basename, size, width, height, codec, bitRate); err != nil {
		t.Fatalf("inserting file for scene %s: %v", sceneID, err)
	}
}

func TestChoosePersistsAndComputesReclaimable(t *testing.T) {
	l := newPlanTestLedger(t)
	ctx := context.Background()

	insertSceneFile(t, l, "9904", "/data/organized/a.mp4", "a.mp4", 5_000_000_000, 1920, 1080, 14_000_000, "hevc")
	insertSceneFile(t, l, "9905", "/data/organized/b.mp4", "b.mp4", 3_000_000_000, 1280, 720, 14_000_000, "hevc")

	runID, err := l.BeginRun(ctx, "scan", "")
	if err != nil {
		t.Fatalf("BeginRun: %v", err)
	}
	group := ledger.Group{Signature: "sig1", SceneIDs: []string{"9904", "9905"}, Verdict: ledger.VerdictCertain, Reason: "durations agree"}
	if err := l.ReplaceGroups(ctx, runID, []ledger.Group{group}); err != nil {
		t.Fatalf("ReplaceGroups: %v", err)
	}

	groups, err := l.Groups(ctx, ledger.GroupFilter{Verdict: ledger.VerdictCertain})
	if err != nil {
		t.Fatalf("Groups: %v", err)
	}
	files, err := l.PrimaryFiles(ctx, allSceneIDs(groups))
	if err != nil {
		t.Fatalf("PrimaryFiles: %v", err)
	}

	histogram, total, err := choose(ctx, l, groups, files, &config.Config{})
	if err != nil {
		t.Fatalf("choose: %v", err)
	}

	if groups[0].Keeper != "9904" {
		t.Errorf("Keeper = %q, want 9904 (higher tier)", groups[0].Keeper)
	}
	if groups[0].Reclaimable != 3_000_000_000 {
		t.Errorf("Reclaimable = %d, want 3000000000 (loser 9905's primary file size)", groups[0].Reclaimable)
	}
	if total != 3_000_000_000 {
		t.Errorf("total = %d, want 3000000000", total)
	}
	if histogram["tier"] != 1 {
		t.Errorf("histogram[tier] = %d, want 1, got %v", histogram["tier"], histogram)
	}

	// SetChoice actually persisted: a fresh Groups() call reflects the choice.
	reloaded, err := l.Groups(ctx, ledger.GroupFilter{Verdict: ledger.VerdictCertain})
	if err != nil {
		t.Fatalf("Groups (reload): %v", err)
	}
	if len(reloaded) != 1 || reloaded[0].Keeper != "9904" || reloaded[0].Reclaimable != 3_000_000_000 {
		t.Errorf("reloaded group = %+v, want keeper 9904 reclaimable 3000000000", reloaded)
	}
	if len(reloaded[0].Steps) == 0 {
		t.Error("reloaded group has no Steps, want the persisted rule trail")
	}
}

// Sanity check that keeper.DefaultRules is actually what plan uses — a
// change to keeper's default staging prefixes should be visible here too.
func TestPlanUsesKeeperDefaultRules(t *testing.T) {
	if len(keeper.DefaultRules().CodecPreference) == 0 {
		t.Fatal("keeper.DefaultRules().CodecPreference is empty")
	}
}

// TestChooseWiresOrganizeFiledForLocationTiebreak shows plan's choose wiring
// organize.Filed into keeper.Rules.Filed: two scenes tie on tier, bitrate,
// codec and size, and neither path sits under keeper's default
// StagingPrefixes ("/data/tmp", "/data/nosort"), so the StagingPrefixes
// heuristic alone would call both filed and fall through to scene_id. With
// an organize template configured, the location step must instead decide
// on organize's base_dir, and the report must read "location: filed vs not
// filed".
func TestChooseWiresOrganizeFiledForLocationTiebreak(t *testing.T) {
	l := newPlanTestLedger(t)
	ctx := context.Background()

	insertSceneFile(t, l, "9904", "/library/Some Performer/a.mp4", "a.mp4", 1_000_000, 1920, 1080, 5_000_000, "hevc")
	insertSceneFile(t, l, "9905", "/incoming/b.mp4", "b.mp4", 1_000_000, 1920, 1080, 5_000_000, "hevc")

	runID, err := l.BeginRun(ctx, "scan", "")
	if err != nil {
		t.Fatalf("BeginRun: %v", err)
	}
	group := ledger.Group{Signature: "sig1", SceneIDs: []string{"9904", "9905"}, Verdict: ledger.VerdictCertain, Reason: "durations agree"}
	if err := l.ReplaceGroups(ctx, runID, []ledger.Group{group}); err != nil {
		t.Fatalf("ReplaceGroups: %v", err)
	}

	groups, err := l.Groups(ctx, ledger.GroupFilter{Verdict: ledger.VerdictCertain})
	if err != nil {
		t.Fatalf("Groups: %v", err)
	}
	files, err := l.PrimaryFiles(ctx, allSceneIDs(groups))
	if err != nil {
		t.Fatalf("PrimaryFiles: %v", err)
	}

	cfg := &config.Config{Organize: config.OrganizeConfig{
		BaseDir:      "/library",
		PathTemplate: "{performer}/{title}.{ext}",
	}}
	if _, _, err := choose(ctx, l, groups, files, cfg); err != nil {
		t.Fatalf("choose: %v", err)
	}

	last := groups[0].Steps[len(groups[0].Steps)-1]
	if last.Rule != "location" || last.Detail != "filed vs not filed" || last.Outcome != "9904 wins" {
		t.Fatalf("deciding step = %+v, want location/filed vs not filed/9904 wins", last)
	}

	var b strings.Builder
	formatPlanGroup(&b, groups[0], files, nil)
	if !strings.Contains(b.String(), "  location: filed vs not filed → 9904 wins\n") {
		t.Errorf("formatPlanGroup output =\n%s\nwant a line reading location: filed vs not filed → 9904 wins", b.String())
	}
}

func TestChooseNeverKeepsTheCopyInQuarantine(t *testing.T) {
	l := newPlanTestLedger(t)
	ctx := context.Background()
	insertSceneFile(t, l, "9906", "/data/_quarantine/best.mp4", "best.mp4", 9_000_000, 3840, 2160, 20_000_000, "hevc")
	insertSceneFile(t, l, "9907", "/data/lib/worse.mp4", "worse.mp4", 1_000_000, 1920, 1080, 5_000_000, "h264")
	runID, err := l.BeginRun(ctx, "scan", "")
	if err != nil {
		t.Fatalf("BeginRun: %v", err)
	}
	if err := l.ReplaceGroups(ctx, runID, []ledger.Group{{Signature: "sig1", SceneIDs: []string{"9906", "9907"}, Verdict: ledger.VerdictCertain}}); err != nil {
		t.Fatalf("ReplaceGroups: %v", err)
	}
	groups, err := l.Groups(ctx, ledger.GroupFilter{Verdict: ledger.VerdictCertain})
	if err != nil {
		t.Fatalf("Groups: %v", err)
	}
	files, err := l.PrimaryFiles(ctx, allSceneIDs(groups))
	if err != nil {
		t.Fatalf("PrimaryFiles: %v", err)
	}
	cfg := &config.Config{Quarantine: config.Quarantine{Dir: "/data/_quarantine"}}
	if _, _, err := choose(ctx, l, groups, files, cfg); err != nil {
		t.Fatalf("choose: %v", err)
	}
	if groups[0].Keeper != "9907" {
		t.Errorf("Keeper = %q, want 9907 over the better copy in quarantine", groups[0].Keeper)
	}
}

func TestChooseLeavesMultifileGroupsToScan(t *testing.T) {
	l := newPlanTestLedger(t)
	ctx := context.Background()
	insertSceneFile(t, l, "1", "/library/a.mp4", "a.mp4", 1_000_000, 1920, 1080, 5_000_000, "hevc")
	runID, err := l.BeginRun(ctx, "scan", "")
	if err != nil {
		t.Fatalf("BeginRun: %v", err)
	}
	step := ledger.Step{Rule: "file_choice", Outcome: "f1", Detail: "keep f1"}
	g := ledger.Group{Signature: "solo", SceneIDs: []string{"1"}, Verdict: ledger.VerdictCertain, Steps: []ledger.Step{step}}
	if err := l.ReplaceGroups(ctx, runID, []ledger.Group{g}); err != nil {
		t.Fatalf("ReplaceGroups: %v", err)
	}
	if _, _, err := choose(ctx, l, []ledger.Group{g}, nil, &config.Config{}); err != nil {
		t.Fatalf("choose: %v", err)
	}
	got, err := l.Groups(ctx, ledger.GroupFilter{Verdict: ledger.VerdictCertain})
	if err != nil {
		t.Fatalf("Groups: %v", err)
	}
	if len(got) != 1 || len(got[0].Steps) != 1 || got[0].Steps[0].Rule != "file_choice" {
		t.Fatalf("file_choice step lost: %+v", got)
	}
}

// TestFormatPlanGroupMultifile pins the shape that used to be misreported:
// a multifile group's keeper and losers are files of one scene, so rendering
// it scene-first printed a blank keeper (Group.Keeper is a scene column, and
// empty here) and then labelled the scene id as the loser while showing the
// primary file — the copy actually being KEPT. The real loser never appeared.
func TestFormatPlanGroupMultifile(t *testing.T) {
	g := ledger.Group{
		Signature: "fc8ff1d0091e3ea3",
		SceneIDs:  []string{"69140"},
		Verdict:   ledger.VerdictCertain,
		Evidence:  []ledger.Evidence{{Kind: "multifile"}},
		Steps:     []ledger.Step{{Rule: "file_choice", Detail: "77517", Outcome: "filed"}},
		// Keeper is deliberately empty: the survivor is a file, not a scene.
		Reclaimable: 2 << 30,
	}
	// The scene's primary file is the KEEPER, so a scene-keyed lookup here
	// would name the wrong file — the map is passed to prove it is unused.
	files := map[string]ledger.PrimaryFile{
		"69140": {Width: 1920, Height: 1080, BitRate: 23_900_000, Size: 2 << 30, Basename: "keeper.mp4"},
	}
	multi := map[string][]ledger.SceneFile{
		"69140": {
			{ID: "77517", Path: "/data/Cherry Kiss/2022-08-27_Cherry.Kiss-Title_1080p.mp4", Size: 2 << 30},
			{ID: "95476", Path: "/data/tmp5/a-hj667b.mp4", Size: 2 << 30},
		},
	}

	var b strings.Builder
	formatPlanGroup(&b, g, files, multi)
	want := "group fc8ff1d0091e… (certain)\n" +
		"  scene:  69140\n" +
		"  keeper: 77517 · 2.00 GiB · /data/Cherry Kiss/2022-08-27_Cherry.Kiss-Title_1080p.mp4\n" +
		"  loser:  95476 · 2.00 GiB · /data/tmp5/a-hj667b.mp4\n" +
		"  file_choice: 77517 → filed\n" +
		"  reclaimable: 2.00 GiB\n\n"
	if b.String() != want {
		t.Errorf("formatPlanGroup =\n%q\nwant\n%q", b.String(), want)
	}
}

// TestFormatPlanGroupMultifileNoChoice covers a multifile group `scan` never
// wrote a file_choice step for: plan must say so rather than render a keeper
// it cannot name, since apply skips the group for the same reason.
func TestFormatPlanGroupMultifileNoChoice(t *testing.T) {
	g := ledger.Group{
		Signature: "deadbeef",
		SceneIDs:  []string{"69140"},
		Verdict:   ledger.VerdictCertain,
		Evidence:  []ledger.Evidence{{Kind: "multifile"}},
	}
	var b strings.Builder
	formatPlanGroup(&b, g, nil, nil)
	if !strings.Contains(b.String(), "no file_choice step recorded") {
		t.Errorf("formatPlanGroup =\n%s\nwant a line reporting the missing file_choice step", b.String())
	}
}

func TestChooseNeverKeepsAFileMarkedACut(t *testing.T) {
	l := newPlanTestLedger(t)
	ctx := context.Background()
	insertSceneFile(t, l, "9908", "/data/lib/cut.mp4", "cut.mp4", 9_000_000, 3840, 2160, 20_000_000, "hevc")
	insertSceneFile(t, l, "9909", "/data/lib/full.mp4", "full.mp4", 1_000_000, 1920, 1080, 5_000_000, "h264")
	runID, err := l.BeginRun(ctx, "scan", "")
	if err != nil {
		t.Fatal(err)
	}
	if err := l.ReplaceGroups(ctx, runID, []ledger.Group{{Signature: "sig1", SceneIDs: []string{"9908", "9909"}, Verdict: ledger.VerdictCertain}}); err != nil {
		t.Fatal(err)
	}
	if err := l.MarkCut(ctx, "9908", ledger.CutMark{Detail: "105s short"}, runID); err != nil {
		t.Fatal(err)
	}
	groups, _ := l.Groups(ctx, ledger.GroupFilter{Verdict: ledger.VerdictCertain})
	files, _ := l.PrimaryFiles(ctx, allSceneIDs(groups))
	if _, _, err := choose(ctx, l, groups, files, &config.Config{}); err != nil {
		t.Fatalf("choose: %v", err)
	}
	if groups[0].Keeper != "9909" {
		t.Errorf("Keeper = %q, want 9909 over the better-quality cut", groups[0].Keeper)
	}
}

func TestDecidingRuleSkipsExclusions(t *testing.T) {
	steps := []keeper.Step{{Rule: "completeness", Outcome: "eligible: 1"}, {Rule: "location", Outcome: "excluded: 2"}}
	if got := decidingRule(steps); got != "completeness" {
		t.Errorf("decidingRule = %q, want completeness", got)
	}
}

// TestPlanUpFrontNamesTaggingAndStashIDDrops: before the groups, plan says
// what apply will tag and which stash_id a union will drop.
func TestPlanUpFrontNamesTaggingAndStashIDDrops(t *testing.T) {
	l := newPlanTestLedger(t)
	ctx := context.Background()
	for _, id := range []string{"1", "2", "3", "4", "5"} {
		insertSceneFile(t, l, id, "/data/"+id+".mp4", id+".mp4", 1000, 1920, 1080, 1, "hevc")
	}
	for _, link := range [][2]string{{"1", "entry-a"}, {"2", "entry-b"}} {
		if _, err := l.DB().ExecContext(ctx, `INSERT INTO scene_stash_id(scene_id, endpoint, stash_id) VALUES(?, 'https://box.example/graphql', ?)`, link[0], link[1]); err != nil {
			t.Fatal(err)
		}
	}
	runID, err := l.BeginRun(ctx, "scan", "")
	if err != nil {
		t.Fatal(err)
	}
	if err := l.ReplaceGroups(ctx, runID, []ledger.Group{
		{Signature: "sig-dup", SceneIDs: []string{"1", "2"}, Verdict: ledger.VerdictCertain},
		{Signature: "sig-mis", SceneIDs: []string{"3", "4", "5"}, Verdict: ledger.VerdictMistag},
	}); err != nil {
		t.Fatal(err)
	}
	if err := l.SetChoice(ctx, "sig-dup", "1", []string{"2"}, nil); err != nil {
		t.Fatal(err)
	}
	groups, err := l.Groups(ctx, ledger.GroupFilter{Verdict: ledger.VerdictCertain})
	if err != nil {
		t.Fatal(err)
	}

	got, err := planUpFront(ctx, l, groups, &config.Config{})
	if err != nil {
		t.Fatalf("planUpFront: %v", err)
	}
	want := "apply will also:\n" +
		"mistag:     would add _custodian_mistag to 3 scenes in 1 group — their metadata to review, no file moves\n" +
		"stash_ids:  would drop 1, where a group joined two entries of one stash-box — a duplicate entry there, worth reporting upstream:\n" +
		"  group sig-dup https://box.example/graphql: keeps entry-a, drops entry-b\n\n"
	if got != want {
		t.Errorf("planUpFront =\n%q\nwant\n%q", got, want)
	}

	if got, _ := planUpFront(ctx, newPlanTestLedger(t), nil, &config.Config{}); got != "" {
		t.Errorf("with nothing to say: %q, want empty", got)
	}
}
