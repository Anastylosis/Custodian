package subs

import "testing"

func TestDestinationsDifferingInCaseAreOne(t *testing.T) {
	a := match("/mnt/loose/a.SRT", "en", 100, Confirmed, "42", "/stash/video/Show/Ep01.mkv")
	b := match("/mnt/loose/b.srt", "en", 900, Confirmed, "42", "/stash/video/Show/Ep01.mkv")
	plan := BuildPlacement([]Match{a, b}, mapper(t), false)
	if len(plan.Moves) == 2 {
		t.Errorf("both planned: %s and %s", plan.Moves[0].DstLocal, plan.Moves[1].DstLocal)
	}
}

func TestAnUnmappedDestinationIsSkipped(t *testing.T) {
	m := match("/mnt/loose/a.srt", "en", 100, Confirmed, "42", "/other/Show/Ep01.mkv")
	plan := BuildPlacement([]Match{m}, mapper(t), false)
	if len(plan.Moves) == 1 {
		t.Errorf("planned to %q on the library backend with no path_map rule for it", plan.Moves[0].DstLocal)
	}
}
