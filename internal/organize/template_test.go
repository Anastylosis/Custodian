package organize

import (
	"path"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/Anastylosis/Custodian/internal/config"
	stash "github.com/Anastylosis/stash-go"
)

func defaultCfg() *config.OrganizeConfig {
	return &config.OrganizeConfig{
		BaseDir:                 "/data",
		PathTemplate:            "{performer}/{date}_{performers}-{title}_{resolution}.{ext}",
		SpaceChar:               ".",
		FolderSpaceChar:         " ",
		PerformerStrategy:       "first_alphabetical",
		MaxPerformersInFilename: 3,
		RequiredFields:          []string{"performer", "date"},
		RenameInPlace:           true,
	}
}

func TestComputeTargetPathSinglePerformer(t *testing.T) {
	scene := &stash.Scene{
		ID:         "42",
		Title:      "A Long Scene Title With Words",
		Date:       "2024-12-15",
		Performers: []stash.Performer{{Name: "Some Performer"}},
	}
	file := &stash.File{Basename: "junk.mp4", Height: 1080}
	target, reason := ComputeTargetPath(scene, file, defaultCfg())
	if reason != "" {
		t.Fatalf("unexpected skip: %s", reason)
	}
	want := "/data/Some Performer/2024-12-15_Some.Performer-A.Long.Scene.Title.With.Words_1080p.mp4"
	if target != want {
		t.Errorf("got:  %s\nwant: %s", target, want)
	}
}

func TestComputeTargetPathTwoPerformers(t *testing.T) {
	scene := &stash.Scene{
		ID: "42", Title: "PPPD-488", Date: "2016-07-19",
		Performers: []stash.Performer{{Name: "AIKA"}, {Name: "Alice Otsu"}},
	}
	file := &stash.File{Basename: "x.mp4", Height: 720}
	target, _ := ComputeTargetPath(scene, file, defaultCfg())
	// Both performers in filename, alphabetical, underscore-joined, dots for spaces.
	want := "/data/AIKA/2016-07-19_AIKA_Alice.Otsu-PPPD-488_720p.mp4"
	if target != want {
		t.Errorf("got:  %s\nwant: %s", target, want)
	}
}

func TestComputeTargetPathThreePerformers(t *testing.T) {
	scene := &stash.Scene{
		ID: "42", Title: "Title", Date: "2024-01-01",
		Performers: []stash.Performer{{Name: "Charlie"}, {Name: "Alice"}, {Name: "Bob Smith"}},
	}
	file := &stash.File{Basename: "x.mp4", Height: 1080}
	target, _ := ComputeTargetPath(scene, file, defaultCfg())
	// 3 performers = still included (max is 3).
	want := "/data/Alice/2024-01-01_Alice_Bob.Smith_Charlie-Title_1080p.mp4"
	if target != want {
		t.Errorf("got:  %s\nwant: %s", target, want)
	}
}

func TestComputeTargetPathFourPerformersOmitted(t *testing.T) {
	scene := &stash.Scene{
		ID: "42", Title: "Group Scene", Date: "2024-01-01",
		Performers: []stash.Performer{{Name: "A"}, {Name: "B"}, {Name: "C"}, {Name: "D"}},
	}
	file := &stash.File{Basename: "x.mp4", Height: 1080}
	target, _ := ComputeTargetPath(scene, file, defaultCfg())
	// >3 performers: {performers} is empty, so filename starts with date_-title
	want := "/data/A/2024-01-01_-Group.Scene_1080p.mp4"
	if target != want {
		t.Errorf("got:  %s\nwant: %s", target, want)
	}
}

func TestComputeTargetPathTrailingDashInTitleTrimmed(t *testing.T) {
	scene := &stash.Scene{
		ID: "42", Title: "EP101 - Scene Title -", Date: "2012-10-03",
		Performers: []stash.Performer{{Name: "Some Performer"}},
	}
	file := &stash.File{Basename: "EP101.mp4", Height: 540}
	target, _ := ComputeTargetPath(scene, file, defaultCfg())
	want := "/data/Some Performer/2012-10-03_Some.Performer-EP101.-.Scene.Title_540p.mp4"
	if target != want {
		t.Errorf("got:  %s\nwant: %s", target, want)
	}
}

func TestComputeTargetPathEmptyTitleKeepsGrammar(t *testing.T) {
	scene := &stash.Scene{
		ID: "42", Title: " - ", Date: "2025-12-09",
		Performers: []stash.Performer{{Name: "Some Performer"}},
	}
	file := &stash.File{Basename: "VID_0001.mp4", Height: 2160}
	target, _ := ComputeTargetPath(scene, file, defaultCfg())
	// A title that is only separators is no title: the "-_" empty-field
	// marker stays, so stash.ParseFilename still reads the performer.
	want := "/data/Some Performer/2025-12-09_Some.Performer-_4k.mp4"
	if target != want {
		t.Errorf("got:  %s\nwant: %s", target, want)
	}
}

func TestComputeTargetPath4K(t *testing.T) {
	scene := &stash.Scene{
		Title: "Some Title", Date: "2022-08-24",
		Performers: []stash.Performer{{Name: "Angel The Dreamgirl"}},
	}
	file := &stash.File{Basename: "x.mp4", Height: 2160}
	target, _ := ComputeTargetPath(scene, file, defaultCfg())
	want := "/data/Angel The Dreamgirl/2022-08-24_Angel.The.Dreamgirl-Some.Title_4k.mp4"
	if target != want {
		t.Errorf("got:  %s\nwant: %s", target, want)
	}
}

func TestComputeTargetPathMultiPerformerAlphabetical(t *testing.T) {
	scene := &stash.Scene{
		ID: "42", Title: "Title", Date: "2024-01-01",
		Performers: []stash.Performer{
			{Name: "Zeta Performer"},
			{Name: "Some Performer"},
		},
	}
	file := &stash.File{Basename: "x.mp4", Height: 1080}
	target, _ := ComputeTargetPath(scene, file, defaultCfg())
	// Folder = first alphabetical performer.
	if !strings.Contains(target, "Some Performer/") {
		t.Errorf("expected folder to be Some Performer, got: %s", target)
	}
	// Filename = both performers, alphabetical.
	if !strings.Contains(target, "Some.Performer_Zeta.Performer") {
		t.Errorf("expected both performers in filename, got: %s", target)
	}
}

func TestComputeTargetPathMissingPerformer(t *testing.T) {
	scene := &stash.Scene{Title: "Title", Date: "2024-01-01"}
	file := &stash.File{Basename: "x.mp4", Height: 1080}
	_, reason := ComputeTargetPath(scene, file, defaultCfg())
	if reason == "" {
		t.Error("expected skip reason for missing performer")
	}
}

func TestComputeTargetPathMissingDate(t *testing.T) {
	scene := &stash.Scene{
		Title:      "Title",
		Performers: []stash.Performer{{Name: "Foo"}},
	}
	file := &stash.File{Basename: "x.mp4", Height: 1080}
	_, reason := ComputeTargetPath(scene, file, defaultCfg())
	if reason == "" {
		t.Error("expected skip reason for missing date")
	}
}

func TestComputeTargetPathSanitizesFilename(t *testing.T) {
	scene := &stash.Scene{
		Title:      "What? Why: Because!",
		Date:       "2024-01-01",
		Performers: []stash.Performer{{Name: "Test"}},
	}
	file := &stash.File{Basename: "x.mp4", Height: 1080}
	target, _ := ComputeTargetPath(scene, file, defaultCfg())
	// ? should be stripped, : should become -
	if contains(target, "?") || contains(target, ":") {
		t.Errorf("target contains unsafe chars: %s", target)
	}
}

func TestComputeTargetPathStudioTemplate(t *testing.T) {
	cfg := defaultCfg()
	cfg.PathTemplate = "{studio}/{date} - {title}/{date}_{performers}-{title}_{resolution}.{ext}"
	scene := &stash.Scene{
		Title:      "Blonde MILF Dogging",
		Date:       "2016-10-14",
		Studio:     &stash.Studio{Name: "On A Dogging Mission"},
		Performers: []stash.Performer{{Name: "Gemma Gold"}},
	}
	file := &stash.File{Basename: "x.mp4", Height: 1080}
	target, _ := ComputeTargetPath(scene, file, cfg)
	want := "/data/On A Dogging Mission/2016-10-14 - Blonde MILF Dogging/2016-10-14_Gemma.Gold-Blonde.MILF.Dogging_1080p.mp4"
	if target != want {
		t.Errorf("got:  %s\nwant: %s", target, want)
	}
}

func TestComputeTargetPathSlashInTitle(t *testing.T) {
	scene := &stash.Scene{
		ID: "42", Title: "Step-Mom/Step-Son Fantasy", Date: "2024-01-01",
		Performers: []stash.Performer{{Name: "Test Performer"}},
	}
	file := &stash.File{Basename: "x.mp4", Height: 1080}
	target, _ := ComputeTargetPath(scene, file, defaultCfg())
	// Slash should be replaced with dash, not create a subdirectory.
	// Expected: /data/Test Performer/...Step-Mom-Step-Son... (3 slashes total)
	if strings.Contains(target, "Step-Mom/Step-Son") {
		t.Errorf("raw slash survived in path: %s", target)
	}
	if !strings.Contains(target, "Step-Mom-Step-Son") {
		t.Errorf("expected slash replaced with dash, got: %s", target)
	}
}

func TestComputeTargetPathEmojiStripped(t *testing.T) {
	scene := &stash.Scene{
		ID: "42", Title: "🎄 No PPV 🎄 Holiday Special", Date: "2024-12-25",
		Performers: []stash.Performer{{Name: "Test"}},
	}
	file := &stash.File{Basename: "x.mp4", Height: 1080}
	target, _ := ComputeTargetPath(scene, file, defaultCfg())
	if strings.ContainsRune(target, '🎄') {
		t.Errorf("emoji survived in path: %s", target)
	}
	// Should still have the text content.
	if !strings.Contains(target, "Holiday") {
		t.Errorf("expected 'Holiday' in path, got: %s", target)
	}
}

func TestComputeTargetPathLongTitleTruncated(t *testing.T) {
	longTitle := strings.Repeat("A Very Long Title ", 20) // ~360 chars
	scene := &stash.Scene{
		ID: "42", Title: longTitle, Date: "2024-01-01",
		Performers: []stash.Performer{{Name: "Test"}},
	}
	file := &stash.File{Basename: "x.mp4", Height: 1080}
	target, _ := ComputeTargetPath(scene, file, defaultCfg())
	if len(target) > 255 {
		t.Errorf("path too long (%d chars): %s", len(target), target)
	}
	// Should contain the scene ID for uniqueness.
	if !strings.Contains(target, "42") {
		t.Errorf("truncated path should contain scene ID for uniqueness: %s", target)
	}
}

func TestComputeTargetPathBackslashInPerformer(t *testing.T) {
	scene := &stash.Scene{
		ID: "42", Title: "Title", Date: "2024-01-01",
		Performers: []stash.Performer{{Name: "Performer\\Name"}},
	}
	file := &stash.File{Basename: "x.mp4", Height: 1080}
	target, _ := ComputeTargetPath(scene, file, defaultCfg())
	// The backslash must be sanitised to a dash, so it never becomes a
	// directory boundary. Asserting the whole path keeps that OS-independent:
	// on Windows a surviving backslash would split the performer into two
	// components instead.
	want := "/data/Performer-Name/2024-01-01_Performer-Name-Title_1080p.mp4"
	if target != want {
		t.Errorf("got:  %s\nwant: %s", target, want)
	}
}

func unicodeCfg() *config.OrganizeConfig {
	cfg := defaultCfg()
	cfg.UnicodeNames = true
	return cfg
}

// With unicode_names, a name entirely outside Latin script files under its
// own folder.
func TestComputeTargetPathNonLatinPerformerFilesUnderItsOwnFolder(t *testing.T) {
	scene := &stash.Scene{
		ID: "42", Title: "Title", Date: "2024-01-01",
		Performers: []stash.Performer{{Name: "田中さくら"}},
	}
	file := &stash.File{Basename: "x.mp4", Height: 1080}
	target, reason := ComputeTargetPath(scene, file, unicodeCfg())
	if reason != "" {
		t.Fatalf("reason = %q, want the scene to file", reason)
	}
	want := "/data/田中さくら/2024-01-01_田中さくら-Title_1080p.mp4"
	if target != want {
		t.Errorf("got:  %s\nwant: %s", target, want)
	}
	// The regression this guards: a scene must never end up filed directly
	// under base_dir when its template has a directory component — that is
	// what a silently-emptied folder component looks like.
	if path.Dir(target) == cleanBase {
		t.Errorf("scene filed directly under base_dir: %s", target)
	}
}

// A partially non-ASCII name is preserved too, not mangled down to only its
// ASCII half.
func TestComputeTargetPathPartiallyNonLatinPerformerIsNotMangled(t *testing.T) {
	scene := &stash.Scene{
		ID: "42", Title: "Title", Date: "2024-01-01",
		Performers: []stash.Performer{{Name: "José García"}},
	}
	file := &stash.File{Basename: "x.mp4", Height: 1080}
	target, reason := ComputeTargetPath(scene, file, unicodeCfg())
	if reason != "" {
		t.Fatalf("reason = %q, want the scene to file", reason)
	}
	if !strings.Contains(target, "José.García") {
		t.Errorf("name was mangled: %s", target)
	}
}

// A required field that is present but sanitises away to nothing — here, a
// performer name made entirely of characters Windows/SMB disallow — must
// refuse the scene with a reason that says so, rather than compute a target
// one level up in the tree.
func TestComputeTargetPathRequiredFieldEmptyAfterSanitising(t *testing.T) {
	scene := &stash.Scene{
		ID: "42", Title: "Title", Date: "2024-01-01",
		Performers: []stash.Performer{{Name: "???"}},
	}
	file := &stash.File{Basename: "x.mp4", Height: 1080}
	target, reason := ComputeTargetPath(scene, file, defaultCfg())
	if target != "" {
		t.Errorf("target = %q, want no target for an unfileable performer", target)
	}
	if !strings.Contains(reason, "performer") || !strings.Contains(reason, "empty after sanitising") {
		t.Errorf("reason = %q, want it to name performer and say empty after sanitising", reason)
	}
}

// No template with a directory component may ever produce a target that is a
// direct child of base_dir — that is indistinguishable from a folder
// component that silently sanitised away.
func TestComputeTargetPathNeverFilesDirectlyUnderBaseDir(t *testing.T) {
	names := []string{"田中さくら", "José García", "Some Performer", "★彡", "  ...  "}
	for _, name := range names {
		t.Run(name, func(t *testing.T) {
			scene := &stash.Scene{
				ID: "42", Title: "Title", Date: "2024-01-01",
				Performers: []stash.Performer{{Name: name}},
			}
			file := &stash.File{Basename: "x.mp4", Height: 1080}
			target, reason := ComputeTargetPath(scene, file, defaultCfg())
			if target == "" {
				return // refused outright, which is fine: reason must say why
			}
			if reason != "" {
				t.Errorf("target %q returned alongside a reason %q", target, reason)
			}
			if path.Dir(target) == cleanBase {
				t.Errorf("name %q filed directly under base_dir: %s", name, target)
			}
		})
	}
}

const cleanBase = "/data"

func contains(s, sub string) bool {
	return len(s) > 0 && len(sub) > 0 && s != sub && indexOf(s, sub) >= 0
}

func indexOf(s, sub string) int {
	for i := 0; i <= len(s)-len(sub); i++ {
		if s[i:i+len(sub)] == sub {
			return i
		}
	}
	return -1
}

// Off by default: an already-filed library keeps its ASCII spelling, and a
// name with no ASCII left is refused rather than filed under base_dir.
func TestComputeTargetPathStaysASCIIByDefault(t *testing.T) {
	file := &stash.File{Basename: "x.mp4", Height: 1080}
	target, reason := ComputeTargetPath(&stash.Scene{ID: "42", Title: "Café", Date: "2024-01-01",
		Performers: []stash.Performer{{Name: "Zoë Bloom"}}}, file, defaultCfg())
	if reason != "" || target != "/data/Zo Bloom/2024-01-01_Zo.Bloom-Caf_1080p.mp4" {
		t.Errorf("target = %q (%s), want the ASCII spelling", target, reason)
	}
	if _, reason := ComputeTargetPath(&stash.Scene{ID: "42", Title: "T", Date: "2024-01-01",
		Performers: []stash.Performer{{Name: "田中さくら"}}}, file, defaultCfg()); reason == "" {
		t.Error("a name with nothing ASCII filed, want it refused")
	}
}

// One name in two normalisations files to one folder, and the vowel signs
// many scripts spell with survive.
func TestComputeTargetPathKeepsMarksAndNormalises(t *testing.T) {
	file := &stash.File{Basename: "x.mp4", Height: 1080}
	nfc, _ := ComputeTargetPath(&stash.Scene{ID: "1", Title: "T", Date: "2024-01-01",
		Performers: []stash.Performer{{Name: "Zo\u00eb"}}}, file, unicodeCfg())
	nfd, _ := ComputeTargetPath(&stash.Scene{ID: "1", Title: "T", Date: "2024-01-01",
		Performers: []stash.Performer{{Name: "Zoe\u0308"}}}, file, unicodeCfg())
	if nfc != nfd {
		t.Errorf("NFC %q and NFD %q file apart", nfc, nfd)
	}
	hindi, _ := ComputeTargetPath(&stash.Scene{ID: "1", Title: "नमस्ते", Date: "2024-01-01",
		Performers: []stash.Performer{{Name: "P"}}}, file, unicodeCfg())
	if !strings.Contains(hindi, "नमस्ते") {
		t.Errorf("target = %q, want the title's vowel signs kept", hindi)
	}
}

// A long non-ASCII title is cut on a rune boundary, whatever base_dir's length.
func TestTruncatePathKeepsValidUTF8(t *testing.T) {
	title := strings.Repeat("花子さくら", 20)
	for _, base := range []string{"/data", "/data1", "/data12", "/d"} {
		cfg := unicodeCfg()
		cfg.BaseDir = base
		target, reason := ComputeTargetPath(&stash.Scene{ID: "4242", Title: title, Date: "2024-01-01",
			Performers: []stash.Performer{{Name: "Some Performer"}}}, &stash.File{Basename: "x.mp4", Height: 1080}, cfg)
		if reason != "" || !utf8.ValidString(target) || len(target) > maxPathLen {
			t.Errorf("base %s: target %q (%d bytes, valid %v, %s)", base, target, len(target), utf8.ValidString(target), reason)
		}
	}
}

// A required field that sanitises away is refused only where it is a folder:
// in the filename alone it cannot refile the scene, and files as before.
func TestComputeTargetPathRefusesAnEmptiedFieldOnlyAsAFolder(t *testing.T) {
	cfg := defaultCfg()
	cfg.PathTemplate = "{studio}/{date}_{performer}-{title}_{resolution}.{ext}"
	cfg.RequiredFields = []string{"studio", "performer"}
	sc := &stash.Scene{ID: "42", Title: "T", Date: "2024-01-01", Studio: &stash.Studio{Name: "Studio"},
		Performers: []stash.Performer{{Name: "田中さくら"}}}
	if _, reason := ComputeTargetPath(sc, &stash.File{Basename: "x.mp4", Height: 1080}, cfg); reason != "" {
		t.Errorf("reason = %q, want a performer only in the filename not to refuse the scene", reason)
	}
}

func TestComputeTargetPathRenormalisesAfterStripping(t *testing.T) {
	target, _ := ComputeTargetPath(&stash.Scene{ID: "1", Title: "Cafe?\u0301", Date: "2024-01-01",
		Performers: []stash.Performer{{Name: "P"}}}, &stash.File{Basename: "x.mp4", Height: 1080}, unicodeCfg())
	if !strings.Contains(target, "Caf\u00e9") {
		t.Errorf("target = %q, want the letter and its mark composed", target)
	}
}

func TestComputeTargetPathCapsALongFolderName(t *testing.T) {
	cfg := unicodeCfg()
	cfg.PathTemplate = "{studio}/{date}_{title}.{ext}"
	cfg.RequiredFields = nil
	target, _ := ComputeTargetPath(&stash.Scene{ID: "7", Title: "T", Date: "2024-01-01",
		Studio: &stash.Studio{Name: strings.Repeat("花子", 60)}}, &stash.File{Basename: "x.mp4", Height: 1080}, cfg)
	for _, part := range strings.Split(target, "/") {
		if len(part) > 255 || !utf8.ValidString(part) {
			t.Errorf("component %q is %d bytes, valid %v", part, len(part), utf8.ValidString(part))
		}
	}
}

// Sanitising can empty a folder through a derived placeholder ({performers},
// {year}), or leave a file named only by its extension; both are refused.
func TestComputeTargetPathRefusesALostFolderOrName(t *testing.T) {
	for _, tc := range []struct{ tmpl, title, perf string }{
		{"{performers}/{date}_{title}.{ext}", "Clip", "田中さくら"},
		{"{performer}/{title}.{ext}", "さくら", "P"},
	} {
		cfg := defaultCfg()
		cfg.PathTemplate = tc.tmpl
		cfg.RequiredFields = nil
		target, reason := ComputeTargetPath(&stash.Scene{ID: "1", Title: tc.title, Date: "2024-01-02",
			Performers: []stash.Performer{{Name: tc.perf}}}, &stash.File{Basename: "x.mp4", Height: 1080}, cfg)
		if reason == "" {
			t.Errorf("%s: target %q, want it refused", tc.tmpl, target)
		}
	}
}

func TestComputeTargetPathNamesAMissingFolderField(t *testing.T) {
	cfg := defaultCfg()
	cfg.PathTemplate = "{studio}/{date}_{title}.{ext}"
	cfg.RequiredFields = nil
	_, reason := ComputeTargetPath(&stash.Scene{ID: "1", Title: "T", Date: "2024-01-02"}, &stash.File{Basename: "x.mp4", Height: 1080}, cfg)
	if !strings.Contains(reason, "{studio} is missing") {
		t.Errorf("reason = %q, want it to name the missing field", reason)
	}
}
