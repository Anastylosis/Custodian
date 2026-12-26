package evidence

import (
	"testing"

	stash "github.com/Anastylosis/stash-go"
)

func TestReadableName(t *testing.T) {
	cases := map[string]bool{
		"Some Performer - Real Title.mp4":          true,
		"some.title.1080p.mp4":                     true,
		"Title2.mp4":                               true,
		"Don't.mp4":                                true,
		"日本語タイトル.mp4":                              true,
		"Zażółć.mp4":                               true,
		"a1b2c3d4e5f6.mp4":                         false,
		"deadbeefcafedeadbeefcafe.mp4":             false,
		"0f8fad5b-d9cb-469f-a165-70867728950e.mp4": false,
		"cafe1234.mp4":                             false,
		"1080p.mp4":                                false,
		"video_1080p_hevc.mp4":                     false,
		"IMG_0042.mp4":                             false,
		"12345.mp4":                                false,
		".mp4":                                     false,
		"":                                         false,
	}
	for name, want := range cases {
		if got := readableName(name); got != want {
			t.Errorf("readableName(%q) = %v, want %v", name, got, want)
		}
	}
}

func TestMultifileGeneratorPrefersReadableBasename(t *testing.T) {
	l := newTestLedger(t)
	oneScene(t, l,
		stash.File{ID: "1", Basename: "a1b2c3d4e5f6.mp4", Path: "/data/tmp/a1b2c3d4e5f6.mp4", Size: 100, Fingerprints: fp("h1", "")},
		stash.File{ID: "2", Basename: "Some Performer - Real Title.mp4", Path: "/data/tmp/Some Performer - Real Title.mp4", Size: 100, Fingerprints: fp("h1", "")})

	steps := findOne(t, l, MultifileGenerator{}).Steps
	if len(steps) != 1 || steps[0].Detail != "2" || steps[0].Outcome != "readable basename" {
		t.Errorf("Steps = %+v, want file_choice keeping 2 for its readable basename", steps)
	}
}

// A structured name still beats a merely readable one, and two readable
// names are a tie the file id decides.
func TestMultifileGeneratorReadableBasenameRanksBelowStructured(t *testing.T) {
	l := newTestLedger(t)
	oneScene(t, l,
		stash.File{ID: "1", Basename: "Real Title.mp4", Path: "/data/tmp/Real Title.mp4", Size: 100, Fingerprints: fp("h1", "")},
		stash.File{ID: "2", Basename: "2024-01-01_Some.Performer-Some.Title_1080p.mp4",
			Path: "/data/tmp/2024-01-01_Some.Performer-Some.Title_1080p.mp4", Size: 100, Fingerprints: fp("h1", "")})
	if steps := findOne(t, l, MultifileGenerator{}).Steps; steps[0].Detail != "2" || steps[0].Outcome != "structured basename" {
		t.Errorf("Steps = %+v, want the structured basename kept", steps)
	}

	l = newTestLedger(t)
	oneScene(t, l,
		stash.File{ID: "1", Basename: "Real Title.mp4", Path: "/data/tmp/Real Title.mp4", Size: 100, Fingerprints: fp("h1", "")},
		stash.File{ID: "2", Basename: "Another Title.mp4", Path: "/data/tmp/Another Title.mp4", Size: 100, Fingerprints: fp("h1", "")})
	if steps := findOne(t, l, MultifileGenerator{}).Steps; steps[0].Detail != "1" || steps[0].Outcome != "tie: lowest file id" {
		t.Errorf("Steps = %+v, want the lowest file id kept", steps)
	}
}
