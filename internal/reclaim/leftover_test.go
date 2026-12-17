package reclaim

import (
	"context"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/Anastylosis/Custodian/internal/ledger"
	"github.com/Anastylosis/Custodian/internal/pathmap"
	"github.com/Anastylosis/Custodian/internal/sidecar"
	"github.com/Anastylosis/Custodian/internal/vfs"
	stash "github.com/Anastylosis/stash-go"
)

// mergedNotDeleted runs a prune whose sceneMerge goes through and whose
// deleteFiles does not, and returns the fixtures in the state that leaves: the
// loser scene gone, its file hanging off the keeper inside quarantine, the
// group still `quarantined`.
func mergedNotDeleted(t *testing.T, opts PruneOptions) (*fakeStash, *stash.Client, *ledger.Ledger) {
	t.Helper()
	f, c, l := oldQuarantine(t)
	f.failOn["deleteFiles"] = "context deadline exceeded"

	opts.Commit, opts.BackupDir = true, t.TempDir()
	rep, err := Prune(t.Context(), c, l, opts)
	if err != nil {
		t.Fatalf("Prune: %v", err)
	}
	if _, _, failed, _ := rep.Counts(); failed != 1 {
		t.Fatalf("first prune = %s\nwant the group failed on its delete", rep.String())
	}
	if !containsSubstring(rep.Groups[0].Errs, "the next `custodian prune`") {
		t.Errorf("Errs = %v, want the report to say the next prune finishes the job", rep.Groups[0].Errs)
	}
	if _, found := f.scene("11"); found {
		t.Fatal("fixture: the loser scene should be gone after the merge")
	}
	kept, _ := f.scene("10")
	if file := findFile(kept.Files, "f11"); file == nil || file.Path != "/data/_quarantine/worse.mp4" {
		t.Fatalf("fixture: keeper files = %+v, want the loser's file on it, in quarantine", kept.Files)
	}
	assertVerdict(t, l, sig1, ledger.VerdictQuarantined)

	f.mu.Lock()
	delete(f.failOn, "deleteFiles")
	f.mu.Unlock()
	return f, c, l
}

// The merge cannot be taken back, so when the delete after it fails the loser
// scenes are gone for good. Every later prune used to find no loser, call the
// group "already gone" and skip it: the bytes were never freed, and the keeper
// stayed a scene holding two different videos.
func TestPruneDeletesWhatAnEarlierMergeLeftOnTheKeeper(t *testing.T) {
	f, c, l := mergedNotDeleted(t, PruneOptions{})

	// A file of the keeper's own that apply never logged is not prune's, even
	// inside quarantine.
	f.mu.Lock()
	kept := f.scenes["10"]
	kept.Files = append(kept.Files, stash.File{ID: "f99", Basename: "stray.mp4", Path: "/data/_quarantine/stray.mp4", Size: 1 << 20})
	f.scenes["10"] = kept
	f.mu.Unlock()
	mergesBefore := countOf(f.writes(), "sceneMerge")

	dry, err := Prune(t.Context(), c, l, PruneOptions{})
	if err != nil {
		t.Fatalf("dry Prune: %v", err)
	}
	if out := dry.String(); !strings.Contains(out, "/data/_quarantine/worse.mp4") || !strings.Contains(out, "left on the keeper") {
		t.Errorf("dry run does not show the leftover:\n%s", out)
	}

	rep, err := Prune(t.Context(), c, l, PruneOptions{Commit: true, BackupDir: t.TempDir()})
	if err != nil {
		t.Fatalf("second Prune: %v", err)
	}
	if done, _, failed, bytes := rep.Counts(); done != 1 || failed != 0 || bytes != 2<<30 {
		t.Fatalf("second prune = %s\nwant the group reclaimed, 2 GiB freed", rep.String())
	}
	if got := countOf(f.writes(), "sceneMerge"); got != mergesBefore {
		t.Errorf("sceneMerge was sent again: %v", f.writes())
	}
	if ids := toStrings(f.input(t, "deleteFiles", 1)["ids"]); !slices.Equal(ids, []string{"f11"}) {
		t.Errorf("deleteFiles ids = %v, want exactly the file apply logged", ids)
	}
	kept, _ = f.scene("10")
	if findFile(kept.Files, "f10") == nil || findFile(kept.Files, "f99") == nil || findFile(kept.Files, "f11") != nil {
		t.Errorf("keeper files = %+v, want its own two and not the loser's", kept.Files)
	}
	assertVerdict(t, l, sig1, ledger.VerdictReclaimed)
}

// The leftover's subtitles are settled like any deleted video's.
func TestPruneSettlesTheSidecarsOfALeftover(t *testing.T) {
	mover, mem := newRetiringMover(t,
		"/mnt/lib/keep/best.mp4", "/mnt/lib/_quarantine/worse.mp4", "/mnt/lib/_quarantine/worse.en.srt")
	_, c, l := mergedNotDeleted(t, PruneOptions{Sidecars: mover})

	rep, err := Prune(t.Context(), c, l, PruneOptions{Commit: true, BackupDir: t.TempDir(), Sidecars: mover})
	if err != nil {
		t.Fatalf("second Prune: %v", err)
	}
	if !rep.Groups[0].Done || len(rep.Groups[0].SidecarsRescued) != 1 {
		t.Fatalf("group = %+v, want it done with the caption rescued", rep.Groups[0])
	}
	if !mem.Files["/mnt/lib/keep/best.en.srt"] || mem.Files["/mnt/lib/_quarantine/worse.en.srt"] {
		t.Errorf("the caption did not follow the keeper. Have:\n%s", mem)
	}
}

// Whatever is not exactly that state is reported, never guessed at.
func TestPruneLeavesALeftoverItCannotAccountFor(t *testing.T) {
	tests := []struct {
		name  string
		setup func(t *testing.T, f *fakeStash, l *ledger.Ledger)
		want  string
	}{
		{
			name: "the file was moved out of quarantine",
			setup: func(_ *testing.T, f *fakeStash, _ *ledger.Ledger) {
				kept := f.scenes["10"]
				for i := range kept.Files {
					if kept.Files[i].ID == "f11" {
						kept.Files[i].Path = "/data/keep/worse.mp4"
					}
				}
				f.scenes["10"] = kept
			},
			want: "not inside /data/_quarantine",
		},
		{
			name: "the merge is not one custodian logged",
			setup: func(t *testing.T, _ *fakeStash, l *ledger.Ledger) {
				if _, err := l.DB().ExecContext(t.Context(), `DELETE FROM mutation_log WHERE kind = 'merge'`); err != nil {
					t.Fatalf("dropping the merge rows: %v", err)
				}
			},
			want: "no merge of scene 11",
		},
		{
			name: "the leftover has become the keeper's primary file",
			setup: func(_ *testing.T, f *fakeStash, _ *ledger.Ledger) {
				kept := f.scenes["10"]
				reorderPrimary(&kept, "f11")
				f.scenes["10"] = kept
			},
			want: "is inside /data/_quarantine",
		},
		{
			name: "the keeper's own file is in quarantine too",
			setup: func(_ *testing.T, f *fakeStash, _ *ledger.Ledger) {
				kept := f.scenes["10"]
				kept.Files[0].Path = "/data/_quarantine/best.mp4"
				f.scenes["10"] = kept
			},
			want: "is inside /data/_quarantine",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			f, c, l := mergedNotDeleted(t, PruneOptions{})
			f.mu.Lock()
			tc.setup(t, f, l)
			f.mu.Unlock()
			deletesBefore := countOf(f.writes(), "deleteFiles")

			rep, err := Prune(t.Context(), c, l, PruneOptions{Commit: true, BackupDir: t.TempDir()})
			if err != nil {
				t.Fatalf("Prune: %v", err)
			}
			if len(rep.Groups) != 1 || !rep.Groups[0].Skipped || !strings.Contains(rep.Groups[0].Reason, tc.want) {
				t.Fatalf("groups = %+v, want the group skipped with %q", rep.Groups, tc.want)
			}
			if got := countOf(f.writes(), "deleteFiles"); got != deletesBefore {
				t.Errorf("deleteFiles was sent for a leftover that could not be accounted for: %v", f.writes())
			}
			assertVerdict(t, l, sig1, ledger.VerdictQuarantined)
		})
	}
}

// readCountingFS counts the looks a run takes at the library.
type readCountingFS struct {
	*vfs.Mem
	mu    sync.Mutex
	reads int
}

func (r *readCountingFS) count() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.reads
}

func (r *readCountingFS) ReadDir(ctx context.Context, dir string) ([]vfs.Entry, error) {
	r.mu.Lock()
	r.reads++
	r.mu.Unlock()
	return r.Mem.ReadDir(ctx, dir)
}

func (r *readCountingFS) Exists(ctx context.Context, p string) (bool, error) {
	r.mu.Lock()
	r.reads++
	r.mu.Unlock()
	return r.Mem.Exists(ctx, p)
}

// Nothing but the delete sits after the merge: the sidecar plan, which goes
// over the library backend and can fail or hang, is made before it.
func TestPruneLooksAtTheLibraryBeforeTheMergeNotAfter(t *testing.T) {
	f, c, l := oldQuarantine(t)
	fs := &readCountingFS{Mem: vfs.NewMem("/data/keep/best.mp4", "/data/_quarantine/worse.mp4")}
	mp, err := pathmap.New(nil)
	if err != nil {
		t.Fatalf("pathmap.New: %v", err)
	}
	mover, err := sidecar.NewMover(fs, mp, nil)
	if err != nil {
		t.Fatalf("sidecar.NewMover: %v", err)
	}

	var atMerge, atDelete int
	f.onCall = func(op string, _ int) {
		switch op {
		case "sceneMerge":
			atMerge = fs.count()
		case "deleteFiles":
			atDelete = fs.count()
		}
	}

	rep, err := Prune(t.Context(), c, l, PruneOptions{Commit: true, BackupDir: t.TempDir(), Sidecars: mover})
	if err != nil {
		t.Fatalf("Prune: %v", err)
	}
	if !rep.Groups[0].Done {
		t.Fatalf("group = %+v, want it reclaimed", rep.Groups[0])
	}
	if atMerge == 0 {
		t.Error("the library was not looked at before the merge")
	}
	if atDelete != atMerge {
		t.Errorf("the library was read between the merge and the delete (%d reads, then %d)", atMerge, atDelete)
	}
}

// A keeper holding a file apply quarantined while every loser still exists is
// not the state a failed delete leaves — it is, for one, what a keeper that is
// another group's loser looks like — and the group is held.
func TestPruneHoldsAKeeperThatIsItselfQuarantined(t *testing.T) {
	f, c, l := oldQuarantine(t)
	logRows(t, l, groupOf(t, l, sig1).AppliedRun, ledger.Mutation{
		Kind: "move", Target: "file f10", From: "/data/tmp/best.mp4", To: "/data/keep/best.mp4"})

	rep, err := Prune(t.Context(), c, l, PruneOptions{Commit: true, BackupDir: t.TempDir()})
	if err != nil {
		t.Fatalf("Prune: %v", err)
	}
	if !rep.Groups[0].Skipped || !strings.Contains(rep.Groups[0].Reason, "every loser scene still exists") {
		t.Fatalf("group = %+v, want it held", rep.Groups[0])
	}
	if w := f.writes(); slices.Contains(w, "sceneMerge") || slices.Contains(w, "deleteFiles") {
		t.Errorf("writes = %v, want neither a merge nor a delete", w)
	}
}

// A keeper quarantined by another run, with no row of this group's run behind
// it, is held all the same: prune never deletes losers for a kept copy in quarantine.
func TestPruneHoldsAKeeperQuarantinedByAnotherRun(t *testing.T) {
	f, c, l := oldQuarantine(t)
	f.mu.Lock()
	kept := f.scenes["10"]
	kept.Files[0].Path = "/data/_quarantine/best.mp4"
	f.scenes["10"] = kept
	f.mu.Unlock()

	rep, err := Prune(t.Context(), c, l, PruneOptions{Commit: true, BackupDir: t.TempDir()})
	if err != nil {
		t.Fatalf("Prune: %v", err)
	}
	if !rep.Groups[0].Skipped || !strings.Contains(rep.Groups[0].Reason, "is inside /data/_quarantine") {
		t.Fatalf("group = %+v, want it held", rep.Groups[0])
	}
	if w := f.writes(); slices.Contains(w, "sceneMerge") || slices.Contains(w, "deleteFiles") {
		t.Errorf("writes = %v, want neither a merge nor a delete", w)
	}
}
