package canonical

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/Anastylosis/Custodian/internal/ledger"
)

// newFSSDB builds a minimal FSS-schema sqlite db (the `scenes` table's
// title/date/duration/deleted_at columns — see fss/docs/usage.md) at path,
// with one row per given fixture.
func newFSSDB(t *testing.T, rows ...fssRow) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "fss.db")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatalf("opening fss test db: %v", err)
	}
	defer func() { _ = db.Close() }()

	if _, err := db.Exec(`CREATE TABLE scenes (
		title TEXT, date TEXT, duration INTEGER, deleted_at TEXT
	)`); err != nil {
		t.Fatalf("creating scenes table: %v", err)
	}
	for _, r := range rows {
		var duration any
		if r.HasDuration {
			duration = r.Duration
		}
		if _, err := db.Exec(`INSERT INTO scenes(title, date, duration, deleted_at) VALUES(?, ?, ?, NULL)`,
			r.Title, r.Date, duration); err != nil {
			t.Fatalf("inserting fss row: %v", err)
		}
	}
	return path
}

// newFSSJSONDir writes one FSS JSON export file wrapping scenes.
func newFSSJSONDir(t *testing.T, scenes ...fssJSONScene) string {
	t.Helper()
	dir := t.TempDir()
	doc := fssJSONFile{Scenes: scenes}
	b, err := json.Marshal(doc)
	if err != nil {
		t.Fatalf("marshalling fss json fixture: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "studio.json"), b, 0o644); err != nil {
		t.Fatalf("writing fss json fixture: %v", err)
	}
	return dir
}

func intp(n int) *int { return &n }

func TestFSSSourceDBMatchByTitleAlone(t *testing.T) {
	db := newFSSDB(t, fssRow{Title: "A Unique Scene Title", Date: "2024-03-01T00:00:00Z", Duration: 612, HasDuration: true})

	src := &FSSSource{DBPath: db}
	got, err := src.Lookup(context.Background(), []ledger.SceneRef{
		{ID: "1", Title: "A Unique Scene Title", Date: "2024-03-01"},
	})
	if err != nil {
		t.Fatalf("Lookup: %v", err)
	}
	if len(got) != 1 {
		t.Fatalf("got %d canonicals, want 1", len(got))
	}
	c := got[0]
	if c.Duration != 612 || c.MatchedBy != "title" || c.Source != "fss" || c.Origin != db {
		t.Errorf("canonical = %+v", c)
	}
	if src.Ambiguous() != 0 {
		t.Errorf("Ambiguous() = %d, want 0", src.Ambiguous())
	}
}

func TestFSSSourceDisambiguatesSharedTitleByDate(t *testing.T) {
	db := newFSSDB(t,
		fssRow{Title: "Common Title", Date: "2023-01-01T00:00:00Z", Duration: 500, HasDuration: true},
		fssRow{Title: "Common Title", Date: "2024-06-15T00:00:00Z", Duration: 700, HasDuration: true},
	)
	src := &FSSSource{DBPath: db}
	got, err := src.Lookup(context.Background(), []ledger.SceneRef{
		{ID: "1", Title: "Common Title", Date: "2024-06-15"},
	})
	if err != nil {
		t.Fatalf("Lookup: %v", err)
	}
	if len(got) != 1 || got[0].Duration != 700 || got[0].MatchedBy != "title+date" {
		t.Fatalf("got %+v, want the 2024-06-15 row via title+date", got)
	}
}

// TestFSSSourceUndatedRowActsAsAWildcardAmongSharedTitles: when several rows
// share a title key, an undated FSS row still counts as agreeing with the
// scene's date, so it can be the one that survives disambiguation.
func TestFSSSourceUndatedRowActsAsAWildcardAmongSharedTitles(t *testing.T) {
	db := newFSSDB(t,
		fssRow{Title: "Common Title", Date: "2023-01-01T00:00:00Z", Duration: 500, HasDuration: true}, // wrong date, excluded
		fssRow{Title: "Common Title", Date: "", Duration: 900, HasDuration: true},                     // undated, survives
	)
	src := &FSSSource{DBPath: db}
	got, err := src.Lookup(context.Background(), []ledger.SceneRef{
		{ID: "1", Title: "Common Title", Date: "2024-06-15"},
	})
	if err != nil {
		t.Fatalf("Lookup: %v", err)
	}
	if len(got) != 1 || got[0].Duration != 900 || got[0].MatchedBy != "title+date" {
		t.Fatalf("got %+v, want the undated row picked as the sole date-agreeing candidate", got)
	}
}

// TestFSSSourceSameDayRowBeatsAnUndatedOne: two rows survive date filtering
// (one dated the scene's day, one undated) and disagree on the runtime; the
// one dated that very day is the scene.
func TestFSSSourceSameDayRowBeatsAnUndatedOne(t *testing.T) {
	db := newFSSDB(t,
		fssRow{Title: "Common Title", Date: "2024-06-15T00:00:00Z", Duration: 500, HasDuration: true},
		fssRow{Title: "Common Title", Date: "", Duration: 900, HasDuration: true},
	)
	src := &FSSSource{DBPath: db}
	got, err := src.Lookup(context.Background(), []ledger.SceneRef{
		{ID: "1", Title: "Common Title", Date: "2024-06-15"},
	})
	if err != nil {
		t.Fatalf("Lookup: %v", err)
	}
	if len(got) != 1 || got[0].Duration != 500 || got[0].MatchedBy != "title+date" {
		t.Fatalf("got %+v, want the row dated the scene's day", got)
	}
}

func TestFSSSourceAmbiguousSharedTitleIsSkippedAndCounted(t *testing.T) {
	db := newFSSDB(t,
		fssRow{Title: "Common Title", Date: "2024-06-15T00:00:00Z", Duration: 500, HasDuration: true},
		fssRow{Title: "Common Title", Date: "2024-06-15T09:00:00Z", Duration: 900, HasDuration: true},
		fssRow{Title: "Common Title", Date: "", Duration: 700, HasDuration: true},
	)
	src := &FSSSource{DBPath: db}
	got, err := src.Lookup(context.Background(), []ledger.SceneRef{
		{ID: "1", Title: "Common Title", Date: "2024-06-15"},
	})
	if err != nil {
		t.Fatalf("Lookup: %v", err)
	}
	if len(got) != 0 {
		t.Fatalf("got %+v, want no canonical (two rows dated that day, disagreeing)", got)
	}
	if src.Ambiguous() != 1 {
		t.Errorf("Ambiguous() = %d, want 1", src.Ambiguous())
	}
}

func TestFSSSourceNoTitleMatchIsUnmatchedNotAmbiguous(t *testing.T) {
	db := newFSSDB(t, fssRow{Title: "Something Else Entirely", Date: "2024-01-01T00:00:00Z", Duration: 500, HasDuration: true})
	src := &FSSSource{DBPath: db}
	got, err := src.Lookup(context.Background(), []ledger.SceneRef{{ID: "1", Title: "No Relation", Date: "2024-01-01"}})
	if err != nil {
		t.Fatalf("Lookup: %v", err)
	}
	if len(got) != 0 {
		t.Errorf("got %+v, want none", got)
	}
	if src.Ambiguous() != 0 {
		t.Errorf("Ambiguous() = %d, want 0 (never matched a title at all)", src.Ambiguous())
	}
}

func TestFSSSourceSkipsARowWithNoDuration(t *testing.T) {
	db := newFSSDB(t, fssRow{Title: "Undurationed Scene", Date: "2024-01-01T00:00:00Z"}) // HasDuration false
	src := &FSSSource{DBPath: db}
	got, err := src.Lookup(context.Background(), []ledger.SceneRef{{ID: "1", Title: "Undurationed Scene", Date: "2024-01-01"}})
	if err != nil {
		t.Fatalf("Lookup: %v", err)
	}
	if len(got) != 0 {
		t.Errorf("got %+v, want none: a row with no duration has nothing to be canonical", got)
	}
}

func TestFSSSourceDeletedRowsAreExcluded(t *testing.T) {
	path := filepath.Join(t.TempDir(), "fss.db")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatalf("opening: %v", err)
	}
	if _, err := db.Exec(`CREATE TABLE scenes (title TEXT, date TEXT, duration INTEGER, deleted_at TEXT)`); err != nil {
		t.Fatalf("creating: %v", err)
	}
	if _, err := db.Exec(`INSERT INTO scenes(title, date, duration, deleted_at) VALUES('Gone Scene', '2024-01-01T00:00:00Z', 500, '2024-02-01T00:00:00Z')`); err != nil {
		t.Fatalf("inserting: %v", err)
	}
	_ = db.Close()

	src := &FSSSource{DBPath: path}
	got, err := src.Lookup(context.Background(), []ledger.SceneRef{{ID: "1", Title: "Gone Scene", Date: "2024-01-01"}})
	if err != nil {
		t.Fatalf("Lookup: %v", err)
	}
	if len(got) != 0 {
		t.Errorf("got %+v, want none: deleted_at rows are excluded", got)
	}
}

func TestFSSSourceJSONDirMatchesAndSkipsDeleted(t *testing.T) {
	dir := newFSSJSONDir(t,
		fssJSONScene{Title: "JSON Scene", Date: "2024-05-05T00:00:00Z", Duration: intp(300)},
		fssJSONScene{Title: "Removed Scene", Date: "2024-05-05T00:00:00Z", Duration: intp(400), DeletedAt: "2024-06-01T00:00:00Z"},
	)
	src := &FSSSource{JSONDir: dir}
	got, err := src.Lookup(context.Background(), []ledger.SceneRef{
		{ID: "1", Title: "JSON Scene", Date: "2024-05-05"},
		{ID: "2", Title: "Removed Scene", Date: "2024-05-05"},
	})
	if err != nil {
		t.Fatalf("Lookup: %v", err)
	}
	if len(got) != 1 || got[0].SceneID != "1" || got[0].Duration != 300 {
		t.Fatalf("got %+v, want only scene 1 matched (scene 2's row is deleted)", got)
	}
	if got[0].Origin != dir {
		t.Errorf("Origin = %q, want %q", got[0].Origin, dir)
	}
}

func TestFSSSourceReadsBothDBAndJSONWhenBothConfigured(t *testing.T) {
	db := newFSSDB(t, fssRow{Title: "From DB", Date: "2024-01-01T00:00:00Z", Duration: 111, HasDuration: true})
	dir := newFSSJSONDir(t, fssJSONScene{Title: "From JSON", Date: "2024-02-02T00:00:00Z", Duration: intp(222)})

	src := &FSSSource{DBPath: db, JSONDir: dir}
	got, err := src.Lookup(context.Background(), []ledger.SceneRef{
		{ID: "1", Title: "From DB", Date: "2024-01-01"},
		{ID: "2", Title: "From JSON", Date: "2024-02-02"},
	})
	if err != nil {
		t.Fatalf("Lookup: %v", err)
	}
	if len(got) != 2 {
		t.Fatalf("got %d canonicals, want 2 (one from each source)", len(got))
	}
}

func TestFSSSourceRequiresADBOrJSONDir(t *testing.T) {
	src := &FSSSource{}
	if _, err := src.Lookup(context.Background(), []ledger.SceneRef{{ID: "1", Title: "x"}}); err == nil {
		t.Fatal("Lookup should fail with neither DBPath nor JSONDir set")
	}
}

// TestFSSSourceMatchingIsKeyEqualityOnly documents the deliberate
// performance trade-off: candidatesByTitle is an index lookup by
// textmatch.Key alone, not full textmatch.Equivalent, so a plural/singular
// difference that changes the key ("Scene Titles" vs "Scene Title") does
// not match — a catalogue-wide linear scan per scene doesn't scale to an
// FSS db with hundreds of thousands of rows.
func TestFSSSourceMatchingIsKeyEqualityOnly(t *testing.T) {
	db := newFSSDB(t, fssRow{Title: "Scene Titles", Date: "2024-01-01T00:00:00Z", Duration: 480, HasDuration: true})
	src := &FSSSource{DBPath: db}
	got, err := src.Lookup(context.Background(), []ledger.SceneRef{{ID: "1", Title: "Scene Title", Date: "2024-01-01"}})
	if err != nil {
		t.Fatalf("Lookup: %v", err)
	}
	if len(got) != 0 {
		t.Fatalf("got %+v, want no match: differing keys are never compared", got)
	}
}

func TestFSSSourceName(t *testing.T) {
	if (&FSSSource{}).Name() != "fss" {
		t.Errorf("Name() = %q, want fss", (&FSSSource{}).Name())
	}
}

// TestFSSSourceDropsALeadingNameOnEitherSide: a store listing the clip as
// "Name - Title" and a scene titled that way both match the plain title, but
// only for a name that is the row's or the scene's own.
func TestFSSSourceDropsALeadingNameOnEitherSide(t *testing.T) {
	dir := newFSSJSONDir(t,
		fssJSONScene{Title: "Jane Eyre - Lakeside Weekend", Date: "2024-03-01T00:00:00Z", Duration: intp(1521), Studio: "Jane Eyre"},
		fssJSONScene{Title: "Thornfield Nights", Date: "2024-04-01T00:00:00Z", Duration: intp(900), Performers: []string{"Jane Eyre"}},
		fssJSONScene{Title: "Blanche Ingram - Garden Party", Date: "2024-05-01T00:00:00Z", Duration: intp(700), Studio: "Jane Eyre"},
	)
	src := &FSSSource{JSONDir: dir}
	got, err := src.Lookup(context.Background(), []ledger.SceneRef{
		{ID: "1", Title: "Lakeside Weekend", Date: "2024-03-01"},
		{ID: "2", Title: "Jane Eyre - Thornfield Nights", Date: "2024-04-01", Performers: []string{"Jane Eyre"}},
		{ID: "3", Title: "Garden Party", Date: "2024-05-01", Performers: []string{"Jane Eyre"}},
		{ID: "4", Title: "Rochester - Thornfield Nights", Date: "2024-04-01", Performers: []string{"Jane Eyre"}},
	})
	if err != nil {
		t.Fatalf("Lookup: %v", err)
	}
	byID := map[string]float64{}
	for _, c := range got {
		byID[c.SceneID] = c.Duration
	}
	if byID["1"] != 1521 || byID["2"] != 900 {
		t.Errorf("matches = %v, want scene 1 at 1521 and scene 2 at 900", byID)
	}
	if _, ok := byID["3"]; ok {
		t.Errorf("scene 3 matched a row prefixed with somebody else's name")
	}
	if _, ok := byID["4"]; ok {
		t.Errorf("scene 4 matched although its prefix is not its own performer")
	}
}

// TestFSSSourceDBReadsNamesWhenItHasThem: FSS's own schema carries studio and
// a JSON performer list; a db without them still loads.
func TestFSSSourceDBReadsNamesWhenItHasThem(t *testing.T) {
	path := filepath.Join(t.TempDir(), "fss.db")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{
		`CREATE TABLE scenes (title TEXT, date TEXT, duration INTEGER, deleted_at TEXT, studio TEXT, performers TEXT)`,
		`INSERT INTO scenes VALUES ('Jane Eyre - Lakeside Weekend', NULL, 1521, NULL, 'Thornfield', '["Jane Eyre"]')`,
	} {
		if _, err := db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	_ = db.Close()

	src := &FSSSource{DBPath: path}
	got, err := src.Lookup(context.Background(), []ledger.SceneRef{{ID: "1", Title: "Lakeside Weekend", Date: "2024-03-01"}})
	if err != nil {
		t.Fatalf("Lookup: %v", err)
	}
	if len(got) != 1 || got[0].Duration != 1521 {
		t.Fatalf("got %+v, want the row through its performer prefix (and its NULL date read as undated)", got)
	}
}

// writeFSSExport adds one studio export to dir.
func writeFSSExport(t *testing.T, dir, name, studioURL string, scenes ...fssJSONScene) {
	t.Helper()
	b, err := json.Marshal(fssJSONFile{StudioURL: studioURL, Scenes: scenes})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, name), b, 0o644); err != nil {
		t.Fatal(err)
	}
}

// minuteFiller is a catalog's other listings, all whole minutes, so the
// catalog reads as one that lists minutes.
func minuteFiller(site string) []fssJSONScene {
	var out []fssJSONScene
	for i := 1; i <= 5; i++ {
		out = append(out, fssJSONScene{Title: fmt.Sprintf("Filler %d", i), Date: "2020-01-01T00:00:00Z", Duration: intp(600 * i), SiteID: site})
	}
	return out
}

// TestFSSSourceStoresAgreeOnOneRuntime is the shape of a creator selling
// each clip on several stores: one store twice (the original and a later
// re-upload, both in whole minutes), three more with their own dates, and a
// site listing titles only. Every runtime agrees, so the shared one counts.
func TestFSSSourceStoresAgreeOnOneRuntime(t *testing.T) {
	dir := t.TempDir()
	writeFSSExport(t, dir, "clipmarket.json", "https://clipmarket.example/studio/1",
		append(minuteFiller("clipmarket"),
			fssJSONScene{Title: "Lakeside Weekend", Date: "2024-03-01T18:00:00Z", Duration: intp(1560), SiteID: "clipmarket"},
			fssJSONScene{Title: "Lakeside Weekend [1080p]", Date: "2025-02-10T18:00:00Z", Duration: intp(1500), SiteID: "clipmarket"},
		)...)
	writeFSSExport(t, dir, "vidstore.json", "https://vidstore.example/jane",
		fssJSONScene{Title: "Lakeside Weekend", Date: "2024-03-02T01:00:00Z", Duration: intp(1521), SiteID: "vidstore"})
	writeFSSExport(t, dir, "wantshop.json", "https://wantshop.example/jane",
		fssJSONScene{Title: "Lakeside Weekend", Date: "2024-05-20T00:00:00Z", Duration: intp(1521), SiteID: "wantshop"})
	writeFSSExport(t, dir, "fanloyal.json", "https://fanloyal.example/jane",
		fssJSONScene{Title: "Lakeside Weekend", Date: "2024-06-01T00:00:00Z", Duration: intp(1522), SiteID: "fanloyal"})
	writeFSSExport(t, dir, "ownsite.json", "https://ownsite.example",
		fssJSONScene{Title: "Lakeside Weekend", SiteID: "ownsite"})

	src := &FSSSource{JSONDir: dir}
	got, err := src.Lookup(context.Background(), []ledger.SceneRef{{ID: "1", Title: "Lakeside Weekend", Date: "2024-03-01"}})
	if err != nil {
		t.Fatalf("Lookup: %v", err)
	}
	if len(got) != 1 {
		t.Fatalf("got %+v (ambiguous %d), want one canonical", got, src.Ambiguous())
	}
	if got[0].Duration != 1521 || got[0].MatchedBy != "title, 4 stores agree" {
		t.Errorf("canonical = %v (%s), want 1521 from the exact listings, 4 stores", got[0].Duration, got[0].MatchedBy)
	}
}

func TestFSSSourceStoresDisagreeingStayAmbiguous(t *testing.T) {
	dir := t.TempDir()
	writeFSSExport(t, dir, "vidstore.json", "", fssJSONScene{Title: "Lakeside Weekend", Date: "2024-03-02T00:00:00Z", Duration: intp(1521), SiteID: "vidstore"})
	writeFSSExport(t, dir, "wantshop.json", "", fssJSONScene{Title: "Lakeside Weekend", Date: "2024-05-20T00:00:00Z", Duration: intp(1300), SiteID: "wantshop"})
	src := &FSSSource{JSONDir: dir}
	got, err := src.Lookup(context.Background(), []ledger.SceneRef{{ID: "1", Title: "Lakeside Weekend", Date: "2024-03-01"}})
	if err != nil {
		t.Fatalf("Lookup: %v", err)
	}
	if len(got) != 0 || src.Ambiguous() != 1 {
		t.Fatalf("got %+v, ambiguous %d; want nothing and one ambiguous", got, src.Ambiguous())
	}
}

// TestFSSSourceStoreAgreementLine: within min(2%, 30s) agrees, past it not.
func TestFSSSourceStoreAgreementLine(t *testing.T) {
	for _, c := range []struct {
		a, b int
		want bool
	}{
		{1500, 1530, true},  // 30s, under 2% of 1530
		{1500, 1531, false}, // 31s
		{600, 612, true},    // 2% of 612 is 12.2s
		{600, 613, false},
	} {
		dir := t.TempDir()
		writeFSSExport(t, dir, "a.json", "", fssJSONScene{Title: "Lakeside Weekend", Date: "2024-03-01T00:00:00Z", Duration: intp(c.a), SiteID: "a"})
		writeFSSExport(t, dir, "b.json", "", fssJSONScene{Title: "Lakeside Weekend", Date: "2024-03-01T00:00:00Z", Duration: intp(c.b), SiteID: "b"})
		src := &FSSSource{JSONDir: dir}
		got, err := src.Lookup(context.Background(), []ledger.SceneRef{{ID: "1", Title: "Lakeside Weekend", Date: "2024-03-01"}})
		if err != nil {
			t.Fatal(err)
		}
		if (len(got) == 1) != c.want {
			t.Errorf("%d vs %d: got %+v, want matched=%v", c.a, c.b, got, c.want)
		}
	}
}

// TestFSSSourceWholeMinutesAreARange: a whole-minute listing can sit a minute
// or more from the real runtime either way; read as a range it agrees with
// the exact listings and gives way to them.
func TestFSSSourceWholeMinutesAreARange(t *testing.T) {
	dir := t.TempDir()
	writeFSSExport(t, dir, "clipmarket.json", "", append(minuteFiller("clipmarket"),
		fssJSONScene{Title: "Lakeside Weekend", Date: "2024-03-01T00:00:00Z", Duration: intp(660), SiteID: "clipmarket"},
		fssJSONScene{Title: "Lakeside Weekend", Date: "2024-09-01T00:00:00Z", Duration: intp(600), SiteID: "clipmarket"},
	)...)
	writeFSSExport(t, dir, "vidstore.json", "", fssJSONScene{Title: "Lakeside Weekend", Date: "2024-03-02T00:00:00Z", Duration: intp(603), SiteID: "vidstore"})
	writeFSSExport(t, dir, "wantshop.json", "", fssJSONScene{Title: "Lakeside Weekend", Date: "2024-03-05T00:00:00Z", Duration: intp(604), SiteID: "wantshop"})
	src := &FSSSource{JSONDir: dir}
	got, err := src.Lookup(context.Background(), []ledger.SceneRef{{ID: "1", Title: "Lakeside Weekend", Date: "2024-03-01"}})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].Duration != 603.5 {
		t.Fatalf("got %+v, want 603.5, the exact listings' median", got)
	}
}

// TestFSSSourceWholeMinutesNeedAWholeCatalog: a store whose listings are not
// all whole minutes gives exact values, so 600 against 545 disagrees.
func TestFSSSourceWholeMinutesNeedAWholeCatalog(t *testing.T) {
	dir := t.TempDir()
	writeFSSExport(t, dir, "vidstore.json", "", append(minuteFiller("vidstore"),
		fssJSONScene{Title: "Other", Date: "2020-01-01T00:00:00Z", Duration: intp(601), SiteID: "vidstore"},
		fssJSONScene{Title: "Lakeside Weekend", Date: "2024-03-01T00:00:00Z", Duration: intp(600), SiteID: "vidstore"},
	)...)
	writeFSSExport(t, dir, "wantshop.json", "", fssJSONScene{Title: "Lakeside Weekend", Date: "2024-03-05T00:00:00Z", Duration: intp(545), SiteID: "wantshop"})
	src := &FSSSource{JSONDir: dir}
	got, err := src.Lookup(context.Background(), []ledger.SceneRef{{ID: "1", Title: "Lakeside Weekend", Date: "2024-03-09"}})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 0 {
		t.Fatalf("got %+v, want none: 600 is exact in a catalog that lists seconds", got)
	}
}

// TestFSSSourceOneStoresListingsAgree: only whole-minute listings on one
// store; the runtime is where their ranges meet.
func TestFSSSourceOneStoresListingsAgree(t *testing.T) {
	dir := t.TempDir()
	writeFSSExport(t, dir, "clipmarket.json", "", append(minuteFiller("clipmarket"),
		fssJSONScene{Title: "Lakeside Weekend", Date: "2024-03-01T00:00:00Z", Duration: intp(1080), SiteID: "clipmarket"},
		fssJSONScene{Title: "Lakeside Weekend", Date: "2025-03-01T00:00:00Z", Duration: intp(1020), SiteID: "clipmarket"},
	)...)
	src := &FSSSource{JSONDir: dir}
	got, err := src.Lookup(context.Background(), []ledger.SceneRef{{ID: "1", Title: "Lakeside Weekend", Date: "2024-03-01"}})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].Duration != 1050 || got[0].MatchedBy != "title, 2 listings agree" {
		t.Fatalf("got %+v, want 1050 from two listings", got)
	}
}

// TestFSSSourceAgreementNeedsADateNearTheScene: listings that agree but are
// all dated far from the scene are another release of the title.
func TestFSSSourceAgreementNeedsADateNearTheScene(t *testing.T) {
	dir := t.TempDir()
	writeFSSExport(t, dir, "vidstore.json", "", fssJSONScene{Title: "Lakeside Weekend", Date: "2019-03-02T00:00:00Z", Duration: intp(1521), SiteID: "vidstore"})
	writeFSSExport(t, dir, "wantshop.json", "", fssJSONScene{Title: "Lakeside Weekend", Date: "2019-05-20T00:00:00Z", Duration: intp(1521), SiteID: "wantshop"})
	src := &FSSSource{JSONDir: dir}
	got, err := src.Lookup(context.Background(), []ledger.SceneRef{
		{ID: "1", Title: "Lakeside Weekend", Date: "2024-03-01"},
		{ID: "2", Title: "Lakeside Weekend"},
		{ID: "3", Title: "Lakeside Weekend", Date: "2019-03-01"},
	})
	if err != nil {
		t.Fatal(err)
	}
	ids := map[string]bool{}
	for _, c := range got {
		ids[c.SceneID] = true
	}
	if ids["1"] || !ids["2"] || !ids["3"] {
		t.Fatalf("matched %v, want 2 (undated) and 3 (a day from a listing), not 1", ids)
	}
}

// TestFSSSourceDBMinutesPerStudio: in FSS's db the catalog is the studio
// URL and the store its site id.
func TestFSSSourceDBMinutesPerStudio(t *testing.T) {
	path := filepath.Join(t.TempDir(), "fss.db")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`CREATE TABLE scenes (title TEXT, date TEXT, duration INTEGER, deleted_at TEXT, site_id TEXT, studio_url TEXT)`); err != nil {
		t.Fatal(err)
	}
	ins := func(title, date string, d int, site, studio string) {
		if _, err := db.Exec(`INSERT INTO scenes VALUES (?, ?, ?, NULL, ?, ?)`, title, date, d, site, studio); err != nil {
			t.Fatal(err)
		}
	}
	for i := 1; i <= 5; i++ {
		ins(fmt.Sprintf("Filler %d", i), "2020-01-01T00:00:00Z", 60*i, "clipmarket", "https://clipmarket.example/1")
	}
	ins("Lakeside Weekend", "2024-03-01T00:00:00Z", 660, "clipmarket", "https://clipmarket.example/1")
	ins("Lakeside Weekend", "2024-03-02T00:00:00Z", 603, "vidstore", "https://vidstore.example/jane")
	_ = db.Close()

	src := &FSSSource{DBPath: path}
	got, err := src.Lookup(context.Background(), []ledger.SceneRef{{ID: "1", Title: "Lakeside Weekend", Date: "2024-03-01"}})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].Duration != 603 || got[0].MatchedBy != "title, 2 stores agree" {
		t.Fatalf("got %+v, want 603 with 2 stores", got)
	}
}
