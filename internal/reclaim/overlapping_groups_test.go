package reclaim

import (
	"strings"
	"testing"
	"time"

	stash "github.com/Anastylosis/stash-go"
)

func TestOverlappingGroupsApplyOneAtATime(t *testing.T) {
	scenes := []stash.Scene{
		scene("10", "/data/keep/a.mp4", 8<<30, withOshash("aaaaaaaaaaaaaaaa"), withDur(3500)),
		scene("11", "/data/keep/b.mp4", 4<<30, withOshash("bbbbbbbbbbbbbbbb"), withDur(3570)),
		scene("12", "/data/keep/c.mp4", 1<<30, withOshash("0000000000000000"), withDur(3640)),
	}
	scenes[0].Files[0].Width, scenes[0].Files[0].Height = 3840, 2160
	scenes[2].Files[0].Width, scenes[2].Files[0].Height = 1280, 720
	f, c := newFakeStash(t, scenes...)
	l := newLedger(t)
	ab, bc := "aaaaaaaaaaaaaaaa+bbbbbbbbbbbbbbbb", "0000000000000000+bbbbbbbbbbbbbbbb"
	seedGroups(t, l, planned{ab, "10", scenes[:2]}, planned{bc, "11", scenes[1:]})
	rep, err := Apply(t.Context(), c, l, Options{Commit: true, BackupDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	for _, g := range rep.Groups {
		t.Logf("apply %s keeper=%s done=%v reason=%q", g.Signature, g.Keeper, g.Done, g.Reason)
	}
	back := time.Now().UTC().Add(-90 * 24 * time.Hour).Format(time.RFC3339)
	if _, err := l.DB().Exec(`UPDATE run SET started_at = ?`, back); err != nil {
		t.Fatal(err)
	}
	prep, err := Prune(t.Context(), c, l, PruneOptions{Commit: true, BackupDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	for _, g := range prep.Groups {
		t.Logf("prune %s done=%v reason=%q", g.Signature, g.Done, g.Reason)
	}
	f.mu.Lock()
	for _, id := range []string{"10", "11", "12"} {
		if sc, ok := f.scenes[id]; ok {
			t.Logf("scene %s: %s %.0fs", id, sc.Files[0].Path, sc.Files[0].Duration)
		} else {
			t.Logf("scene %s: gone", id)
		}
	}
	sc12, ok := f.scenes["12"]
	cIn := ok && strings.Contains(sc12.Files[0].Path, "_quarantine")
	f.mu.Unlock()
	if cIn {
		t.Errorf("3640 s copy C quarantined while 3500 s copy A is kept")
	}
}

func TestAKeeperIsHeldToWhatWasMergedIntoAnother(t *testing.T) {
	scenes := []stash.Scene{
		scene("10", "/data/keep/a.mp4", 8<<30, withOshash("aaaaaaaaaaaaaaaa"), withDur(3500)),
		scene("11", "/data/keep/b.mp4", 4<<30, withOshash("bbbbbbbbbbbbbbbb"), withDur(3570)),
		scene("12", "/data/keep/c.mp4", 1<<30, withOshash("0000000000000000"), withDur(3640)),
	}
	scenes[0].Files[0].Width, scenes[0].Files[0].Height = 3840, 2160
	scenes[2].Files[0].Width, scenes[2].Files[0].Height = 1280, 720
	f, c := newFakeStash(t, scenes...)
	l := newLedger(t)
	ab, bc := "aaaaaaaaaaaaaaaa+bbbbbbbbbbbbbbbb", "0000000000000000+bbbbbbbbbbbbbbbb"
	seedGroups(t, l, planned{ab, "10", scenes[:2]}, planned{bc, "11", scenes[1:]})
	back := func() {
		if _, err := l.DB().Exec(`UPDATE run SET started_at = ?`, time.Now().UTC().Add(-90*24*time.Hour).Format(time.RFC3339)); err != nil {
			t.Fatal(err)
		}
	}
	for round := 0; round < 2; round++ {
		rep, err := Apply(t.Context(), c, l, Options{Commit: true, BackupDir: t.TempDir(), Limit: 1})
		if err != nil {
			t.Fatal(err)
		}
		for _, g := range rep.Groups {
			t.Logf("round %d apply %s keeper=%s done=%v reason=%q", round, g.Signature, g.Keeper, g.Done, g.Reason)
		}
		back()
		prep, err := Prune(t.Context(), c, l, PruneOptions{Commit: true, BackupDir: t.TempDir()})
		if err != nil {
			t.Fatal(err)
		}
		for _, g := range prep.Groups {
			t.Logf("round %d prune %s done=%v reason=%q", round, g.Signature, g.Done, g.Reason)
		}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, id := range []string{"10", "11", "12"} {
		if sc, ok := f.scenes[id]; ok {
			t.Logf("scene %s: files %+v", id, sc.Files)
		} else {
			t.Logf("scene %s: gone", id)
		}
	}
	if sc, ok := f.scenes["11"]; !ok || strings.Contains(sc.Files[0].Path, "_quarantine") {
		t.Errorf("the 3570 s copy B, which absorbed the 3640 s C, is not kept: %+v", sc)
	}
}
