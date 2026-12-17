package ledger

import (
	"context"
	"database/sql"
	"reflect"
	"sort"
	"testing"

	stash "github.com/Anastylosis/stash-go"
)

func TestMultiFileScenesFindsOnlyScenesWithMoreThanOneFile(t *testing.T) {
	ctx := context.Background()
	l := newTestLedger(t)

	runID, err := l.BeginRun(ctx, "full", "")
	if err != nil {
		t.Fatalf("BeginRun: %v", err)
	}
	if err := l.UpsertScenes(ctx, runID, twoScenes()); err != nil {
		t.Fatalf("UpsertScenes: %v", err)
	}

	got, err := l.MultiFileScenes(ctx)
	if err != nil {
		t.Fatalf("MultiFileScenes: %v", err)
	}
	if len(got) != 1 {
		t.Fatalf("MultiFileScenes = %d scenes, want 1 (only scene 1 has >1 file)", len(got))
	}
	files, ok := got["1"]
	if !ok {
		t.Fatalf("MultiFileScenes missing scene 1: %+v", got)
	}
	if len(files) != 2 {
		t.Fatalf("scene 1 files = %d, want 2", len(files))
	}
	if files[0].ID != "f1" || files[0].Path != "/lib/a.mp4" || files[0].Size != 100 {
		t.Errorf("files[0] = %+v", files[0])
	}
	if files[1].ID != "f2" || files[1].Size != 90 {
		t.Errorf("files[1] = %+v", files[1])
	}
}

func TestMultiFileScenesIgnoresGoneFiles(t *testing.T) {
	ctx := context.Background()
	l := newTestLedger(t)

	run1, err := l.BeginRun(ctx, "full", "")
	if err != nil {
		t.Fatalf("BeginRun 1: %v", err)
	}
	if err := l.UpsertScenes(ctx, run1, twoScenes()); err != nil {
		t.Fatalf("UpsertScenes: %v", err)
	}

	// A second full sync that only re-sees scene 1's first file tombstones
	// the second — scene 1 should drop out of MultiFileScenes.
	run2, err := l.BeginRun(ctx, "full", "")
	if err != nil {
		t.Fatalf("BeginRun 2: %v", err)
	}
	solo := twoScenes()
	solo[0].Files = solo[0].Files[:1]
	if err := l.UpsertScenes(ctx, run2, solo); err != nil {
		t.Fatalf("UpsertScenes 2: %v", err)
	}
	if _, _, err := l.TombstoneUnseen(ctx, run2); err != nil {
		t.Fatalf("TombstoneUnseen: %v", err)
	}

	got, err := l.MultiFileScenes(ctx)
	if err != nil {
		t.Fatalf("MultiFileScenes: %v", err)
	}
	if len(got) != 0 {
		t.Errorf("MultiFileScenes = %v, want none (the second file is now gone)", got)
	}
}

func TestLiveSceneSignals(t *testing.T) {
	ctx := context.Background()
	l := newTestLedger(t)

	runID, err := l.BeginRun(ctx, "full", "")
	if err != nil {
		t.Fatalf("BeginRun: %v", err)
	}
	if err := l.UpsertScenes(ctx, runID, twoScenes()); err != nil {
		t.Fatalf("UpsertScenes: %v", err)
	}

	got, err := l.LiveSceneSignals(ctx)
	if err != nil {
		t.Fatalf("LiveSceneSignals: %v", err)
	}
	if len(got) != 2 {
		t.Fatalf("LiveSceneSignals = %d, want 2", len(got))
	}
	sort.Slice(got, func(i, j int) bool { return got[i].SceneID < got[j].SceneID })

	if got[0].SceneID != "1" || got[0].Title != "First" || got[0].Date != "2024-01-01" ||
		got[0].StudioID != "s1" || got[0].Basename != "a.mp4" || got[0].Oshash != "hash1" || got[0].Size != 100 {
		t.Errorf("LiveSceneSignals[0] = %+v", got[0])
	}
	if got[1].SceneID != "2" || got[1].Title != "Second" || got[1].StudioID != "" || got[1].Oshash != "" {
		t.Errorf("LiveSceneSignals[1] = %+v", got[1])
	}
}

func TestLiveSceneSignalsExcludesGoneScenes(t *testing.T) {
	ctx := context.Background()
	l := newTestLedger(t)

	run1, err := l.BeginRun(ctx, "full", "")
	if err != nil {
		t.Fatalf("BeginRun 1: %v", err)
	}
	if err := l.UpsertScenes(ctx, run1, twoScenes()); err != nil {
		t.Fatalf("UpsertScenes: %v", err)
	}

	run2, err := l.BeginRun(ctx, "full", "")
	if err != nil {
		t.Fatalf("BeginRun 2: %v", err)
	}
	if err := l.UpsertScenes(ctx, run2, twoScenes()[:1]); err != nil {
		t.Fatalf("UpsertScenes 2: %v", err)
	}
	if _, _, err := l.TombstoneUnseen(ctx, run2); err != nil {
		t.Fatalf("TombstoneUnseen: %v", err)
	}

	got, err := l.LiveSceneSignals(ctx)
	if err != nil {
		t.Fatalf("LiveSceneSignals: %v", err)
	}
	if len(got) != 1 || got[0].SceneID != "1" {
		t.Errorf("LiveSceneSignals = %+v, want just scene 1", got)
	}
}

func TestMultiFileScenesFailsWhenFileTableIsMissing(t *testing.T) {
	ctx := context.Background()
	l := newTestLedger(t)
	if _, err := l.DB().ExecContext(ctx, `DROP TABLE file`); err != nil {
		t.Fatalf("dropping file: %v", err)
	}
	if _, err := l.MultiFileScenes(ctx); err == nil {
		t.Error("MultiFileScenes should fail when file is missing")
	}
}

func TestLiveSceneSignalsFailsWhenSceneTableIsMissing(t *testing.T) {
	ctx := context.Background()
	l := newTestLedger(t)
	if _, err := l.DB().ExecContext(ctx, `DROP TABLE scene`); err != nil {
		t.Fatalf("dropping scene: %v", err)
	}
	if _, err := l.LiveSceneSignals(ctx); err == nil {
		t.Error("LiveSceneSignals should fail when scene is missing")
	}
}

func TestLiveSceneSignalsSkipsAScenesWithoutAPrimaryFile(t *testing.T) {
	ctx := context.Background()
	l := newTestLedger(t)

	runID, err := l.BeginRun(ctx, "full", "")
	if err != nil {
		t.Fatalf("BeginRun: %v", err)
	}
	noFiles := stash.Scene{ID: "9", Title: "No Files", UpdatedAt: "2024-01-01"}
	if err := l.UpsertScenes(ctx, runID, []stash.Scene{noFiles}); err != nil {
		t.Fatalf("UpsertScenes: %v", err)
	}

	got, err := l.LiveSceneSignals(ctx)
	if err != nil {
		t.Fatalf("LiveSceneSignals: %v", err)
	}
	if len(got) != 0 {
		t.Errorf("LiveSceneSignals = %+v, want none (no primary file)", got)
	}
}

// fileRow reads the columns a file's retirement turns on.
type fileRow struct {
	SceneID   string
	IsPrimary int
	GoneRun   int64 // 0 when the row is live
}

func readFileRow(t *testing.T, l *Ledger, id string) fileRow {
	t.Helper()
	var r fileRow
	var gone sql.NullInt64
	if err := l.DB().QueryRow(`SELECT scene_id, is_primary, gone_run FROM file WHERE id = ?`, id).
		Scan(&r.SceneID, &r.IsPrimary, &gone); err != nil {
		t.Fatalf("reading file %s: %v", id, err)
	}
	r.GoneRun = gone.Int64
	return r
}

// swappedScene is scene 1 of twoScenes after its file was replaced in Stash:
// same scene, same stash_id, one new file.
func swappedScene() stash.Scene {
	sc := twoScenes()[0]
	sc.Files = []stash.File{{
		ID: "f9", Basename: "clip.mp4", Path: "/lib/clip.mp4", Size: 70, Duration: 60,
		Fingerprints: []stash.Fingerprint{{Type: "oshash", Value: "hash9"}},
	}}
	sc.UpdatedAt = "2024-03-03 00:00:00"
	return sc
}

// An incremental sync never tombstones, so the upsert itself has to retire
// the files a scene no longer holds. Left live they give the scene a second
// is_primary row, and every query joining on the live primary returns the
// scene twice.
func TestUpsertScenesRetiresFilesThatLeftTheScene(t *testing.T) {
	ctx := context.Background()
	l := newTestLedger(t)

	run1, err := l.BeginRun(ctx, "full", "")
	if err != nil {
		t.Fatalf("BeginRun 1: %v", err)
	}
	// Scene 2 shares scene 1's stash_id so SharedStashIDs has a cluster.
	scenes := twoScenes()
	scenes[1].StashIDs = scenes[0].StashIDs
	if err := l.UpsertScenes(ctx, run1, scenes); err != nil {
		t.Fatalf("UpsertScenes 1: %v", err)
	}

	run2, err := l.BeginRun(ctx, "incremental", "2024-02-02 00:00:00")
	if err != nil {
		t.Fatalf("BeginRun 2: %v", err)
	}
	if err := l.UpsertScenes(ctx, run2, []stash.Scene{swappedScene()}); err != nil {
		t.Fatalf("UpsertScenes 2: %v", err)
	}

	for _, id := range []string{"f1", "f2"} {
		if r := readFileRow(t, l, id); r.GoneRun != run2 || r.IsPrimary != 0 {
			t.Errorf("file %s = %+v, want gone_run %d and is_primary 0", id, r, run2)
		}
	}
	if r := readFileRow(t, l, "f9"); r.GoneRun != 0 || r.IsPrimary != 1 || r.SceneID != "1" {
		t.Errorf("file f9 = %+v, want scene 1's live primary", r)
	}
	// Scene 2 was not part of this run and keeps its file.
	if r := readFileRow(t, l, "f3"); r.GoneRun != 0 || r.IsPrimary != 1 {
		t.Errorf("file f3 = %+v, want untouched", r)
	}

	signals, err := l.LiveSceneSignals(ctx)
	if err != nil {
		t.Fatalf("LiveSceneSignals: %v", err)
	}
	if len(signals) != 2 || signals[0].SceneID != "1" || signals[0].Basename != "clip.mp4" {
		t.Errorf("LiveSceneSignals = %+v, want scene 1 once, on clip.mp4", signals)
	}

	clusters, err := l.SharedStashIDs(ctx)
	if err != nil {
		t.Fatalf("SharedStashIDs: %v", err)
	}
	if len(clusters) != 1 || len(clusters[0].Scenes) != 2 {
		t.Fatalf("SharedStashIDs = %+v, want one cluster of two scenes", clusters)
	}

	files, err := l.PrimaryFiles(ctx, []string{"1"})
	if err != nil {
		t.Fatalf("PrimaryFiles: %v", err)
	}
	if files["1"].Path != "/lib/clip.mp4" {
		t.Errorf("PrimaryFiles[1] = %+v, want /lib/clip.mp4", files["1"])
	}

	// The stale second file would otherwise read as a multifile scene, and
	// apply deletes a multifile group's other files.
	multi, err := l.MultiFileScenes(ctx)
	if err != nil {
		t.Fatalf("MultiFileScenes: %v", err)
	}
	if len(multi) != 0 {
		t.Errorf("MultiFileScenes = %+v, want none", multi)
	}
}

// Stash moves a file between scenes on a merge or a reassign. Both scenes
// change, so both arrive in the same sync — in either order — and the file
// must end up live under its new scene.
func TestUpsertScenesLeavesAFileThatMovedToAnotherScene(t *testing.T) {
	moved := func() (from, to stash.Scene) {
		scenes := twoScenes()
		from, to = scenes[0], scenes[1]
		to.Files = append(to.Files, from.Files[1]) // f2 now sits on scene 2
		from.Files = from.Files[:1]
		return from, to
	}
	from, to := moved()

	cases := []struct {
		name   string
		scenes []stash.Scene
	}{
		{"new scene first", []stash.Scene{to, from}},
		{"old scene first", []stash.Scene{from, to}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			ctx := context.Background()
			l := newTestLedger(t)
			run1, err := l.BeginRun(ctx, "full", "")
			if err != nil {
				t.Fatalf("BeginRun 1: %v", err)
			}
			if err := l.UpsertScenes(ctx, run1, twoScenes()); err != nil {
				t.Fatalf("UpsertScenes 1: %v", err)
			}

			run2, err := l.BeginRun(ctx, "incremental", "2024-02-02 00:00:00")
			if err != nil {
				t.Fatalf("BeginRun 2: %v", err)
			}
			if err := l.UpsertScenes(ctx, run2, c.scenes); err != nil {
				t.Fatalf("UpsertScenes 2: %v", err)
			}

			if r := readFileRow(t, l, "f2"); r.SceneID != "2" || r.GoneRun != 0 || r.IsPrimary != 0 {
				t.Errorf("file f2 = %+v, want live under scene 2, not primary", r)
			}
			for _, id := range []string{"f1", "f3"} {
				if r := readFileRow(t, l, id); r.GoneRun != 0 || r.IsPrimary != 1 {
					t.Errorf("file %s = %+v, want a live primary", id, r)
				}
			}
		})
	}
}

// A scene Stash reports with no files at all has lost every one it had.
func TestUpsertScenesRetiresEveryFileOfASceneLeftWithNone(t *testing.T) {
	ctx := context.Background()
	l := newTestLedger(t)
	run1, err := l.BeginRun(ctx, "full", "")
	if err != nil {
		t.Fatalf("BeginRun 1: %v", err)
	}
	if err := l.UpsertScenes(ctx, run1, twoScenes()); err != nil {
		t.Fatalf("UpsertScenes 1: %v", err)
	}

	run2, err := l.BeginRun(ctx, "incremental", "2024-02-02 00:00:00")
	if err != nil {
		t.Fatalf("BeginRun 2: %v", err)
	}
	empty := twoScenes()[1]
	empty.Files = nil
	if err := l.UpsertScenes(ctx, run2, []stash.Scene{empty}); err != nil {
		t.Fatalf("UpsertScenes 2: %v", err)
	}
	if r := readFileRow(t, l, "f3"); r.GoneRun != run2 || r.IsPrimary != 0 {
		t.Errorf("file f3 = %+v, want retired", r)
	}
}

func TestUpsertScenesFailsWhenRetiringAFileIsBlocked(t *testing.T) {
	ctx := context.Background()
	l := newTestLedger(t)
	run1, err := l.BeginRun(ctx, "full", "")
	if err != nil {
		t.Fatalf("BeginRun 1: %v", err)
	}
	if err := l.UpsertScenes(ctx, run1, twoScenes()); err != nil {
		t.Fatalf("UpsertScenes 1: %v", err)
	}
	// Narrower than blockWith: the file upsert is itself an UPDATE, and only
	// the retirement sets gone_run to a value.
	if _, err := l.DB().Exec(`CREATE TRIGGER blk_retire BEFORE UPDATE ON file
		WHEN NEW.gone_run IS NOT NULL BEGIN SELECT RAISE(ABORT, 'blocked'); END`); err != nil {
		t.Fatalf("creating trigger: %v", err)
	}

	run2, err := l.BeginRun(ctx, "incremental", "")
	if err != nil {
		t.Fatalf("BeginRun 2: %v", err)
	}
	if err := l.UpsertScenes(ctx, run2, []stash.Scene{swappedScene()}); err == nil {
		t.Fatal("UpsertScenes should fail when a file cannot be retired")
	}
	// Rolled back whole: the scene did not take its new file without the
	// old ones being retired.
	var n int
	if err := l.DB().QueryRow(`SELECT COUNT(*) FROM file WHERE id = 'f9'`).Scan(&n); err != nil {
		t.Fatalf("counting: %v", err)
	}
	if n != 0 {
		t.Errorf("file f9 was written despite the failed retirement")
	}
}

// A ledger synced before retirement existed can still hold a tombstoned row
// flagged is_primary, and — until the scene is next synced — a live one the
// scene no longer has.
func TestPrimaryFilesAndReclaimableIgnoreStalePrimaryRows(t *testing.T) {
	ctx := context.Background()
	l := newTestLedger(t)
	run1, err := l.BeginRun(ctx, "full", "")
	if err != nil {
		t.Fatalf("BeginRun: %v", err)
	}
	if err := l.UpsertScenes(ctx, run1, twoScenes()); err != nil {
		t.Fatalf("UpsertScenes: %v", err)
	}
	run2, err := l.BeginRun(ctx, "full", "")
	if err != nil {
		t.Fatalf("BeginRun 2: %v", err)
	}
	// Scene 2's rows as an older build left them: a gone primary, and a
	// stale live primary seen before the current one.
	for _, row := range []struct {
		id, path string
		size     int64
		seen     int64
		gone     any
	}{
		{"f-gone", "/lib/gone.mp4", 4000, run1, run1},
		{"f-stale", "/lib/stale.mp4", 700, run1, nil},
		{"f-now", "/lib/now.mp4", 60, run2, nil},
	} {
		if _, err := l.DB().Exec(`INSERT INTO file(id, scene_id, path, basename, size, is_primary, seen_run, gone_run)
			VALUES(?, '2', ?, 'x.mp4', ?, 1, ?, ?)`, row.id, row.path, row.size, row.seen, row.gone); err != nil {
			t.Fatalf("seeding %s: %v", row.id, err)
		}
	}
	if _, err := l.DB().Exec(`DELETE FROM file WHERE id = 'f3'`); err != nil {
		t.Fatalf("dropping f3: %v", err)
	}

	files, err := l.PrimaryFiles(ctx, []string{"2"})
	if err != nil {
		t.Fatalf("PrimaryFiles: %v", err)
	}
	if files["2"].Path != "/lib/now.mp4" {
		t.Errorf("PrimaryFiles[2] = %+v, want the most recently seen live row, /lib/now.mp4", files["2"])
	}

	if err := l.ReplaceGroups(ctx, run2, []Group{{
		Signature: "sig-1", SceneIDs: []string{"1", "2"}, Verdict: VerdictCertain,
	}}); err != nil {
		t.Fatalf("ReplaceGroups: %v", err)
	}
	if err := l.SetChoice(ctx, "sig-1", "1", []string{"2"}, nil); err != nil {
		t.Fatalf("SetChoice: %v", err)
	}
	g := groupBySig(t, l, "sig-1")
	if g.Reclaimable != 60 {
		t.Errorf("Reclaimable = %d, want 60: scene 2's current primary alone, neither the gone row nor the stale one", g.Reclaimable)
	}
}

// A scene listed twice in one group used to trip candidate_scene's primary
// key and abort the whole scan, every other group with it.
func TestReplaceGroupsToleratesARepeatedSceneID(t *testing.T) {
	ctx := context.Background()
	l := newTestLedger(t)
	runID, err := l.BeginRun(ctx, "scan", "")
	if err != nil {
		t.Fatalf("BeginRun: %v", err)
	}
	if err := l.ReplaceGroups(ctx, runID, []Group{
		{Signature: "sig-dup", SceneIDs: []string{"1", "2", "1"}, Verdict: VerdictConflicted},
		{Signature: "sig-ok", SceneIDs: []string{"3", "4"}, Verdict: VerdictCertain},
	}); err != nil {
		t.Fatalf("ReplaceGroups: %v", err)
	}
	if g := groupBySig(t, l, "sig-dup"); !reflect.DeepEqual(g.SceneIDs, []string{"1", "2"}) {
		t.Errorf("SceneIDs = %v, want [1 2]", g.SceneIDs)
	}
	if g := groupBySig(t, l, "sig-ok"); len(g.SceneIDs) != 2 {
		t.Errorf("sig-ok SceneIDs = %v, want both", g.SceneIDs)
	}
}

// The multifile generator decides whether a scene's files are the same bytes
// from these, so a fingerprint a file does not carry must read as absent —
// never as one that happens to equal another file's absent one.
func TestMultiFileScenesReturnsEachFilesFingerprints(t *testing.T) {
	ctx := context.Background()
	l := newTestLedger(t)
	runID, err := l.BeginRun(ctx, "full", "")
	if err != nil {
		t.Fatalf("BeginRun: %v", err)
	}
	if err := l.UpsertScenes(ctx, runID, []stash.Scene{{
		ID: "1", UpdatedAt: "2024-01-01 00:00:00",
		Files: []stash.File{
			{ID: "10", Path: "/lib/clip.mp4", Basename: "clip.mp4", Size: 100, Fingerprints: []stash.Fingerprint{
				{Type: "oshash", Value: "os-a"}, {Type: "md5", Value: "md5-a"}, {Type: "phash", Value: "ph-a"}}},
			{ID: "9", Path: "/lib/clip.copy.mp4", Basename: "clip.copy.mp4", Size: 100},
		},
	}}); err != nil {
		t.Fatalf("UpsertScenes: %v", err)
	}

	got, err := l.MultiFileScenes(ctx)
	if err != nil {
		t.Fatalf("MultiFileScenes: %v", err)
	}
	byID := map[string]SceneFile{}
	for _, f := range got["1"] {
		byID[f.ID] = f
	}
	if f := byID["10"]; f.Oshash != "os-a" || f.MD5 != "md5-a" || f.Size != 100 {
		t.Errorf("file 10 = %+v, want oshash os-a, md5 md5-a, size 100", f)
	}
	if f := byID["9"]; f.Oshash != "" || f.MD5 != "" {
		t.Errorf("file 9 = %+v, want no fingerprints", f)
	}
}

func TestSetFilePathRecordsWhereCustodianMovedAFile(t *testing.T) {
	l := newTestLedger(t)
	ctx := context.Background()
	runID, err := l.BeginRun(ctx, "full", "")
	if err != nil {
		t.Fatal(err)
	}
	scenes := twoScenes()
	if err := l.UpsertScenes(ctx, runID, scenes); err != nil {
		t.Fatal(err)
	}
	id := scenes[0].Files[0].ID
	if err := l.SetFilePath(ctx, id, "/data/P/filed.mp4"); err != nil {
		t.Fatalf("SetFilePath: %v", err)
	}
	var p, base string
	if err := l.DB().QueryRowContext(ctx, `SELECT path, basename FROM file WHERE id = ?`, id).Scan(&p, &base); err != nil {
		t.Fatal(err)
	}
	if p != "/data/P/filed.mp4" || base != "filed.mp4" {
		t.Errorf("file row = %s, %s", p, base)
	}
}

// Only a failed, unskipped move of this video's own subtitles, in the run that
// last moved the file and not moved since, counts as left behind.
func TestFailedSidecarsFromCountsOnlyThisVideosFailures(t *testing.T) {
	ctx := context.Background()
	l := newTestLedger(t)
	runID, _ := l.BeginRun(ctx, "file", "")
	log := func(kind, target, from string, ok *bool, note string) {
		id, err := l.AppendMutation(ctx, Mutation{RunID: runID, Kind: kind, Target: target, From: from})
		if err != nil {
			t.Fatal(err)
		}
		if ok != nil {
			_ = l.MarkMutation(ctx, id, *ok, note)
		}
	}
	yes, no := true, false
	log("move", "file f1", "/in/T.mp4", &yes, "")
	log("sidecar", "T2.en.srt", "/in/T2.en.srt", &no, "permission denied") // another video
	log("sidecar", "T.fr.srt", "/in/T.fr.srt", nil, "")                    // moved, never stamped
	log("sidecar", "T.de.srt", "/in/T.de.srt", &no, "skipped: destination exists")
	if n, err := l.FailedSidecarsFrom(ctx, "/in/T.mp4", "f1"); err != nil || n != 0 {
		t.Errorf("count = %d, %v; want 0", n, err)
	}
	log("sidecar", "T.en.srt", "/in/T.en.srt", &no, "permission denied")
	if n, _ := l.FailedSidecarsFrom(ctx, "/in/T.mp4", "f1"); n != 1 {
		t.Errorf("count = %d; want the one real failure", n)
	}
}
