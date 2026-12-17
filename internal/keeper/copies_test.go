package keeper

import (
	"strings"
	"testing"

	"github.com/Anastylosis/Custodian/internal/ledger"
)

func TestChooseLeavesOutACopyShorterThanAnother(t *testing.T) {
	files := map[string]ledger.PrimaryFile{
		"1": {Path: "/lib/a.mp4", Width: 1920, Height: 1080, Size: 4_000_000, Duration: 3520},
		"2": {Path: "/lib/b.mp4", Width: 1280, Height: 720, Size: 2_000_000, Duration: 3680},
	}
	r := DefaultRules()
	r.QuarantineDir = "/q"
	got := Choose(group("1", "2"), files, r)
	if got.Keeper != "2" {
		t.Fatalf("Keeper = %q, want 2 (1 is 160 s short of it)", got.Keeper)
	}
	for _, s := range got.Steps {
		if s.Rule == "location" && strings.HasPrefix(s.Outcome, "excluded: ") {
			t.Errorf("location step %+v with nothing in quarantine: apply reads it as a moved scene", s)
		}
	}
}

func TestChooseAfterACutWritesNoEmptyLocationStep(t *testing.T) {
	files := map[string]ledger.PrimaryFile{
		"1": {Path: "/lib/a.mp4", Width: 1920, Height: 1080, Size: 4_000_000, Duration: 1800},
		"2": {Path: "/lib/b.mp4", Width: 1920, Height: 1080, Size: 2_000_000, Duration: 1800},
	}
	r := DefaultRules()
	r.QuarantineDir = "/q"
	r.Cuts = map[string]string{"1": "short of a runtime"}
	got := Choose(group("1", "2"), files, r)
	for _, s := range got.Steps {
		if s.Rule == "location" && strings.HasPrefix(s.Outcome, "excluded: ") {
			t.Errorf("location step %+v with nothing in quarantine", s)
		}
	}
	if got.Keeper != "2" {
		t.Errorf("Keeper = %q, want 2", got.Keeper)
	}
}
