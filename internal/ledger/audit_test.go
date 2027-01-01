package ledger

import (
	"context"
	"reflect"
	"testing"
)

func auditLedger(t *testing.T) *Ledger {
	t.Helper()
	l := newTestLedger(t)
	for _, q := range []string{
		`INSERT INTO run(id, started_at, kind) VALUES(1, 'x', 'full')`,
		`INSERT INTO scene(id, title, studio_id, studio_name, updated_at, seen_run) VALUES('2', 'Two', 's', 'Studio', '', 1), ('10', 'Ten', '', '', '', 1)`,
		`INSERT INTO scene(id, title, updated_at, seen_run, gone_run) VALUES('3', 'Gone', '', 1, 1)`,
		`INSERT INTO scene_performer(scene_id, performer_id, name) VALUES('2', 'p', 'Ada'), ('3', 'p', 'Ada')`,
		`INSERT INTO scene_stash_id(scene_id, endpoint, stash_id) VALUES('2', 'box', 'a'), ('10', 'box', 'b'), ('3', 'box', 'c'), ('10', 'other', 'd')`,
		`INSERT INTO file(id, scene_id, path, basename, size, mod_time, duration, oshash, is_primary, seen_run) VALUES
			('f1', '2', '/b', 'b', 5, 'm', 60, 'hash', 1, 1), ('f2', '2', '/a', 'a', 6, 'm', 61, NULL, 0, 1)`,
	} {
		if _, err := l.db.Exec(q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	return l
}

func TestEntriesFollowTheLink(t *testing.T) {
	l, ctx := auditLedger(t), context.Background()
	todo := func(endpoint, before string) []string {
		ids, err := l.ScenesWithoutEntry(ctx, endpoint, before)
		if err != nil {
			t.Fatal(err)
		}
		return ids
	}
	if got := todo("box", ""); !reflect.DeepEqual(got, []string{"2", "10"}) {
		t.Errorf("to ask about: %v", got)
	}
	e := Entry{SceneID: "2", Endpoint: "box", EntryID: "a", Found: true, Title: "T", Date: "2020-01-01", Duration: 60, StudioID: "s", Studio: "S",
		ParentID: "n", Parent: "N", Performers: []EntryPerson{{ID: "x", Name: "Ada", Gender: "FEMALE", Aliases: []string{"A"}, LocalID: "p"}},
		Lengths: []EntryLength{{Seconds: 60, Submissions: 2}}, AskedAt: "2027-01-01T00:00:00Z"}
	if err := l.PutEntry(ctx, e); err != nil {
		t.Fatal(err)
	}
	all, err := l.Entries(ctx)
	if err != nil || !reflect.DeepEqual(all, map[string][]Entry{"2": {e}}) {
		t.Errorf("got %+v %v", all, err)
	}
	if got := todo("box", ""); !reflect.DeepEqual(got, []string{"10"}) {
		t.Errorf("one asked: %v", got)
	}
	if got := todo("box", "2027-01-02T00:00:00Z"); !reflect.DeepEqual(got, []string{"2", "10"}) {
		t.Errorf("asked too long ago: %v", got)
	}
	// Another link makes the answer one about something else.
	if _, err := l.db.Exec(`UPDATE scene_stash_id SET stash_id = 'z' WHERE scene_id = '2'`); err != nil {
		t.Fatal(err)
	}
	if all, err := l.Entries(ctx); err != nil || len(all) != 0 {
		t.Errorf("an answer for the old link counts: %+v %v", all, err)
	}
	if got := todo("box", ""); len(got) != 2 {
		t.Errorf("the new link is not asked about: %v", got)
	}
}

func TestAuditScenes(t *testing.T) {
	l := auditLedger(t)
	ss, err := l.AuditScenes(context.Background())
	if err != nil || len(ss) != 2 || ss[0].ID != "2" || ss[1].ID != "10" {
		t.Fatalf("%+v %v", ss, err)
	}
	two := ss[0]
	if two.Studio != "Studio" || len(two.Performers) != 1 || two.Performers[0].Name != "Ada" || len(two.Files) != 2 ||
		two.Files[0].ID != "f1" || !two.Files[0].Primary || two.Files[1].Oshash != "" || two.Files[1].Duration != 61 || two.Subject() != "hash" {
		t.Errorf("%+v", two)
	}
	if len(ss[1].StashIDs) != 2 || ss[1].Subject() != "scene:10" {
		t.Errorf("%+v", ss[1])
	}
}

func TestFileChecksHoldWhileTheFileIsTheSame(t *testing.T) {
	l, ctx := auditLedger(t), context.Background()
	quick := FileCheck{FileID: "f1", Size: 5, ModTime: "m", Result: FileOK, CheckedAt: "t"}
	full := FileCheck{FileID: "f1", Full: true, Size: 5, ModTime: "m", Result: FileDamaged, Detail: "d", CheckedAt: "t"}
	for _, c := range []FileCheck{quick, full, {FileID: "f2", Size: 1, ModTime: "m", Result: FileOK}} {
		if err := l.PutFileCheck(ctx, c); err != nil {
			t.Fatal(err)
		}
	}
	got, err := l.FileChecks(ctx)
	if err != nil || !reflect.DeepEqual(got, map[string][]FileCheck{"f1": {full, quick}}) {
		t.Errorf("%+v %v", got, err)
	}
	if _, err := l.db.Exec(`UPDATE file SET mod_time = 'later'`); err != nil {
		t.Fatal(err)
	}
	if got, err := l.FileChecks(ctx); err != nil || len(got) != 0 {
		t.Errorf("a changed file is still checked: %+v %v", got, err)
	}
}

func TestAuditOKs(t *testing.T) {
	l, ctx := auditLedger(t), context.Background()
	o := AuditOK{Subject: "hash", Check: "length", Facts: "1|2", Label: "2 length: 1", DecidedAt: "t"}
	for range 2 {
		if err := l.PutAuditOK(ctx, o); err != nil {
			t.Fatal(err)
		}
	}
	if got, err := l.AuditOKs(ctx); err != nil || !reflect.DeepEqual(got, []AuditOK{o}) {
		t.Errorf("%+v %v", got, err)
	}
	for _, want := range []bool{true, false} {
		if was, err := l.DeleteAuditOK(ctx, o); err != nil || was != want {
			t.Errorf("taking back: %v %v", was, err)
		}
	}
}
