package reclaim

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Anastylosis/Custodian/internal/ledger"
	"github.com/Anastylosis/Custodian/internal/server"
	"github.com/Anastylosis/Custodian/internal/vfs"
	stash "github.com/Anastylosis/stash-go"
)

// approvalWorld is one group of scenes with a subtitle, one multifile group and
// one mistag group, all ready for apply.
func approvalWorld(t *testing.T) (*fakeStash, *stash.Client, *ledger.Ledger, *vfs.Mem) {
	t.Helper()
	keeper := scene("10", "/data/keep/best.mp4", 4<<30, withTag("Kept"))
	loser := scene("11", "/data/tmp/worse.mp4", 2<<30, withTitle("Market Day"), withDirector("Hester Prynne"))
	loser.URLs = []string{"https://shop.example/market-day"}
	loser.Performers = []stash.Performer{{ID: "p1", Name: "Pearl Prynne"}}
	two := multifileScene("50",
		sameBytes(stash.File{ID: "f50a", Basename: "take1.mp4", Path: "/data/keep/take1.mp4"}),
		sameBytes(stash.File{ID: "f50b", Basename: "take2.mp4", Path: "/data/keep/take2.mp4"}))
	odd := []stash.Scene{scene("60", "/data/keep/a.mp4", 1), scene("61", "/data/keep/b.mp4", 1)}
	f, c := newFakeStash(t, append(odd, keeper, loser, two)...)
	l := newLedger(t)

	ctx := t.Context()
	run, err := l.BeginRun(ctx, "full", "")
	if err != nil {
		t.Fatal(err)
	}
	if err := l.UpsertScenes(ctx, run, append(odd, keeper, loser, two)); err != nil {
		t.Fatal(err)
	}
	if err := l.ReplaceGroups(ctx, run, []ledger.Group{
		{Signature: sig1, SceneIDs: []string{"10", "11"}, Verdict: ledger.VerdictCertain},
		{Signature: sigMF, SceneIDs: []string{"50"}, Verdict: ledger.VerdictCertain,
			Evidence: []ledger.Evidence{{Generator: "multifile", Kind: "multifile", Detail: "50"}},
			Steps:    []ledger.Step{{Rule: "file_choice", Outcome: "filed", Detail: "f50b"}}},
		{Signature: "scene:60+scene:61", SceneIDs: []string{"60", "61"}, Verdict: ledger.VerdictMistag},
	}); err != nil {
		t.Fatal(err)
	}
	if err := l.SetChoice(ctx, sig1, "10", []string{"11"}, nil); err != nil {
		t.Fatal(err)
	}
	mem := vfs.NewMem("/data/keep/best.mp4", "/data/tmp/worse.mp4", "/data/tmp/worse.en.srt",
		"/data/keep/take1.mp4", "/data/keep/take2.mp4")
	f.disk = mem
	return f, c, l, mem
}

func approve(t *testing.T, rep Report) map[string]Approval {
	t.Helper()
	out := map[string]Approval{}
	for _, g := range rep.Groups {
		if a, ok := g.Approval(); ok {
			out[g.Signature] = a
		}
	}
	for _, g := range rep.Multifiles {
		if a, ok := g.Approval(); ok {
			out[g.Signature] = a
		}
	}
	for _, g := range rep.Mistags {
		if a, ok := g.Approval(); ok {
			out[g.Signature] = a
		}
	}
	return out
}

func (f *fakeStash) all(t *testing.T) string {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	b, err := json.Marshal(f.scenes)
	if err != nil {
		t.Fatal(err)
	}
	return strings.ReplaceAll(string(b), ":[]", ":null")
}

func TestApplyDoesWhatWasApproved(t *testing.T) {
	f, c, l, mem := approvalWorld(t)
	dry, err := Apply(t.Context(), c, l, Options{Sidecars: memMover(t, mem)})
	if err != nil {
		t.Fatal(err)
	}
	if w := f.writes(); len(w) != 0 {
		t.Fatalf("the dry run sent %v", w)
	}
	ok := approve(t, dry)
	if len(ok) != 3 {
		t.Fatalf("approved %v", ok)
	}
	edits := fmt.Sprintf("%+v", dry.Groups[0].Union.Edits)
	for _, want := range []string{"Field:title From: To:Market Day", "Added:[Pearl Prynne (p1)]", "Added:[https://shop.example/market-day]", "To:Hester Prynne"} {
		if !strings.Contains(edits, want) {
			t.Errorf("the edits lack %q: %s", want, edits)
		}
	}

	// Only one of the three.
	delete(ok, sigMF)
	delete(ok, "scene:60+scene:61")
	seen := 0
	rep, err := Apply(t.Context(), c, l, Options{Sidecars: memMover(t, mem), Commit: true, BackupDir: t.TempDir(), Approved: ok, Each: func() { seen++ }})
	if err != nil || len(rep.Groups) != 1 || !rep.Groups[0].Done || len(rep.Multifiles)+len(rep.Mistags) != 0 || seen != 1 {
		t.Fatalf("%v %d\n%s", err, seen, rep)
	}
	if rep.Groups[0].Plan != dry.Groups[0].Plan || rep.Groups[0].Losers[0].To != dry.Groups[0].Losers[0].To {
		t.Error("the commit did something else than the dry run said")
	}
	if sc, _ := f.scene("50"); sc.Files[0].ID != "f50a" {
		t.Error("a group nobody approved was changed")
	}

	// Approved of nothing: a backup and no more.
	rep, err = Apply(t.Context(), c, l, Options{Commit: true, BackupDir: t.TempDir(), Approved: map[string]Approval{}})
	if err != nil || len(rep.Groups)+len(rep.Multifiles)+len(rep.Mistags) != 0 {
		t.Errorf("%v\n%s", err, rep)
	}
}

func TestApplyLeavesAChangedGroupAlone(t *testing.T) {
	change := func(id string, how func(*stash.Scene)) func(*fakeStash, *ledger.Ledger, *vfs.Mem) {
		return func(f *fakeStash, _ *ledger.Ledger, _ *vfs.Mem) {
			f.mu.Lock()
			defer f.mu.Unlock()
			sc := f.scenes[id]
			sc.Files = slices.Clone(sc.Files)
			how(&sc)
			f.scenes[id] = sc
		}
	}
	for name, do := range map[string]func(*fakeStash, *ledger.Ledger, *vfs.Mem){
		"title of the loser":  change("11", func(s *stash.Scene) { s.Title = "Night Market" }),
		"title of the keeper": change("10", func(s *stash.Scene) { s.Title = "Mine" }),
		"size of the loser":   change("11", func(s *stash.Scene) { s.Files[0].Size++ }),
		"tag on the keeper":   change("10", func(s *stash.Scene) { s.Tags = append(s.Tags, stash.Tag{ID: "q", Name: DefaultTag}) }),
		"a new subtitle": func(_ *fakeStash, _ *ledger.Ledger, m *vfs.Mem) {
			w, err := m.Create(context.Background(), "/data/tmp/worse.de.srt")
			if err != nil {
				t.Fatal(err)
			}
			_ = w.Close()
		},
		"another keeper": func(_ *fakeStash, l *ledger.Ledger, _ *vfs.Mem) {
			if err := l.SetChoice(context.Background(), sig1, "11", []string{"10"}, nil); err != nil {
				t.Error(err)
			}
		},
		"dismissed": func(_ *fakeStash, l *ledger.Ledger, _ *vfs.Mem) {
			if err := l.SetOutcome(context.Background(), sig1, ledger.VerdictDismissed, 0); err != nil {
				t.Error(err)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			f, c, l, mem := approvalWorld(t)
			dry, err := Apply(t.Context(), c, l, Options{Sidecars: memMover(t, mem)})
			if err != nil {
				t.Fatal(err)
			}
			do(f, l, mem)
			before := f.all(t)
			ok := approve(t, dry)
			delete(ok, sigMF)
			delete(ok, "scene:60+scene:61")
			rep, err := Apply(t.Context(), c, l, Options{Sidecars: memMover(t, mem), Commit: true, BackupDir: t.TempDir(), Approved: ok})
			if err != nil {
				t.Fatal(err)
			}
			if len(rep.Groups) == 1 && (!rep.Groups[0].Skipped || rep.Groups[0].Recorded) {
				t.Errorf("%s", rep)
			}
			if f.all(t) != before {
				t.Error("something was changed")
			}
		})
	}
}

func TestUndoDoesWhatWasApproved(t *testing.T) {
	f, c, l, mem := approvalWorld(t)
	rep, err := Apply(t.Context(), c, l, Options{Commit: true, BackupDir: t.TempDir(), Sidecars: memMover(t, mem)})
	if err != nil {
		t.Fatal(err)
	}
	opts := UndoOptions{RunID: rep.RunID, Sidecars: memMover(t, mem)}
	dry, err := Undo(t.Context(), c, l, opts)
	if err != nil || dry.Groups[0].Plan == "" || dry.Multifiles[0].Plan == "" {
		t.Fatalf("%v %+v", err, dry)
	}
	if e := fmt.Sprintf("%+v", dry.Groups[0].KeeperEdits); !strings.Contains(e, "Field:title From:Market Day To:") || !strings.Contains(e, "Removed:[p1]") {
		t.Errorf("edits %s", e)
	}
	opts.Commit = true
	opts.Approved = map[string]string{sig1: dry.Groups[0].Plan, sigMF: dry.Multifiles[0].Plan}

	// Edited since: that group stays, the other one goes back.
	f.mu.Lock()
	sc := f.scenes["10"]
	sc.Title = "Mine now"
	f.scenes["10"] = sc
	f.mu.Unlock()
	got, err := Undo(t.Context(), c, l, opts)
	if err != nil || !got.Groups[0].Skipped || !got.Multifiles[0].Done {
		t.Fatalf("%v\n%s", err, got)
	}
	if sc, _ := f.scene("11"); sc.Files[0].Path != "/data/_quarantine/worse.mp4" {
		t.Error("the changed group was undone all the same")
	}
	if applied, err := l.AppliedFiles(t.Context(), sigMF); err != nil || len(applied) != 0 {
		t.Errorf("an undone multifile group still claims %v (%v)", applied, err)
	}

	// Seen again, it goes back, and the later edit stays.
	opts.Commit, opts.Approved = false, nil
	if dry, err = Undo(t.Context(), c, l, opts); err != nil {
		t.Fatal(err)
	}
	opts.Commit, opts.Approved = true, map[string]string{sig1: dry.Groups[0].Plan}
	if got, err = Undo(t.Context(), c, l, opts); err != nil || !got.Groups[0].Done {
		t.Fatalf("%v\n%s", err, got)
	}
	if sc, _ := f.scene("10"); sc.Title != "Mine now" || sc.Director != "" {
		t.Errorf("keeper %+v", sc)
	}
	if ok, _ := mem.Exists(t.Context(), "/data/tmp/worse.en.srt"); !ok {
		t.Error("the subtitle did not come back")
	}
}

// The process dies with any one request sent, answered or not: undo, from a
// process of its own, puts everything back.
func TestUndoAfterAKillAtAnyWrite(t *testing.T) {
	for _, answered := range []bool{false, true} {
		for n := 1; ; n++ {
			f, c, l, mem := approvalWorld(t)
			dry, err := Apply(t.Context(), c, l, Options{Sidecars: memMover(t, mem)})
			if err != nil {
				t.Fatal(err)
			}
			ok := approve(t, dry)
			delete(ok, "scene:60+scene:61")
			before := f.all(t)

			killed, release := make(chan string), make(chan struct{})
			writes := 0
			die := func(op string, _ int) {
				if !writeOps[op] || op == "tagCreate" {
					return
				}
				f.mu.Lock()
				writes++
				now := writes == n
				f.mu.Unlock()
				if now {
					killed <- op
					<-release
				}
			}
			f.mu.Lock()
			if answered {
				f.afterCall = die
			} else {
				f.onCall = die
			}
			f.mu.Unlock()
			finished := make(chan struct{})
			go func() {
				defer close(finished)
				_, _ = Apply(context.Background(), c, l, Options{Commit: true, BackupDir: t.TempDir(), Sidecars: memMover(t, mem), Approved: ok})
			}()
			var op string
			select {
			case op = <-killed:
			case <-finished:
			case <-time.After(30 * time.Second):
				t.Fatal("hangs")
			}
			f.mu.Lock()
			f.afterCall, f.onCall = nil, nil
			f.mu.Unlock()

			undoKilled(t, c, l, mem, fmt.Sprintf("write %d (%s), answered %v", n, op, answered))
			if f.all(t) != before {
				t.Errorf("write %d (%s), answered %v: not as it was\n%s\n%s", n, op, answered, before, f.all(t))
			}
			if back, _ := mem.Exists(t.Context(), "/data/tmp/worse.en.srt"); !back {
				t.Errorf("write %d (%s), answered %v: the subtitle is gone", n, op, answered)
			}
			_ = l.Close() // the dead process writes nothing more
			close(release)
			<-finished
			if op == "" {
				if n < 6 {
					t.Fatalf("only %d writes", n-1)
				}
				break
			}
		}
	}
}

func undoKilled(t *testing.T, c server.Server, l *ledger.Ledger, mem *vfs.Mem, what string) {
	t.Helper()
	for _, sig := range []string{sig1, sigMF} {
		g, found, err := l.GroupBySignature(t.Context(), sig)
		if err != nil || !found {
			t.Fatal(err)
		}
		if g.Verdict != ledger.VerdictQuarantined {
			continue
		}
		dry, err := Undo(t.Context(), c, l, UndoOptions{Signature: sig, Sidecars: memMover(t, mem)})
		if err != nil {
			t.Fatal(err)
		}
		plan := ""
		if len(dry.Groups) > 0 {
			plan = dry.Groups[0].Plan
		} else {
			plan = dry.Multifiles[0].Plan
		}
		rep, err := Undo(t.Context(), c, l, UndoOptions{Signature: sig, Sidecars: memMover(t, mem), Commit: true, Approved: map[string]string{sig: plan}})
		if err != nil {
			t.Fatal(err)
		}
		if done, _, _ := rep.Counts(); done != 1 {
			t.Errorf("%s: undo of %s\n%s", what, sig, rep)
		}
		assertVerdict(t, l, sig, ledger.VerdictCertain)
	}
}
