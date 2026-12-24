package canonical

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/Anastylosis/Custodian/internal/ledger"
	"github.com/Anastylosis/Custodian/internal/textmatch"

	// Registers the "sqlite" driver used to open an FSS db read-only.
	// internal/ledger already imports this; re-importing it here keeps
	// this package buildable and testable on its own.
	_ "modernc.org/sqlite"
)

// FSSSource looks up canonical durations from an FSS catalogue: its SQLite
// db, its JSON export directory, or both. Matching is stash-catalog-sync's
// tested rule (PITFALLS.md, "Matching"): title, corroborated by date — never
// by duration, since the FSS duration is the very canonical being fetched.
type FSSSource struct {
	// DBPath is FSS's sqlite database (schema's `scenes` table). Empty
	// skips it.
	DBPath string
	// JSONDir holds FSS's *.json exports, one file per studio, each
	// {"scenes": [...]}. Empty skips it.
	JSONDir string

	// ambiguous counts, from the most recent Lookup, the scenes whose
	// title matched more than one FSS row and could not be disambiguated
	// by date — read via Ambiguous() after Lookup returns. Pointer
	// receivers throughout so this survives past the call.
	ambiguous int
}

// Name identifies this source in a Fetch report.
func (s *FSSSource) Name() string { return "fss" }

// Identity is the (source, origin) every row from this catalogue is filed
// under.
func (s *FSSSource) Identity() (source, origin string) { return "fss", s.origin() }

// Ambiguous reports how many scenes the most recent Lookup skipped because
// several FSS rows shared a title key and date could not pick one.
func (s *FSSSource) Ambiguous() int { return s.ambiguous }

// Lookup matches each scene's title (and, when several FSS rows share that
// title, its date) against the catalogue and returns a canonical for every
// scene it could place unambiguously.
func (s *FSSSource) Lookup(ctx context.Context, scenes []ledger.SceneRef) ([]ledger.Canonical, error) {
	s.ambiguous = 0
	rows, err := s.loadRows(ctx)
	if err != nil {
		return nil, err
	}
	index := indexByTitle(rows)
	origin := s.origin()

	var out []ledger.Canonical
	for _, sc := range scenes {
		row, matchedBy, ok := s.matchOne(sc, index)
		if !ok || !row.HasDuration {
			continue
		}
		out = append(out, ledger.Canonical{
			SceneID: sc.ID, Source: "fss", Origin: origin,
			Duration: float64(row.Duration), Title: row.Title, MatchedBy: matchedBy,
			// A catalogue has no id to be linked by: the scene's own title
			// and date are what picked this row, so they are what the ledger
			// checks before reading it back.
			LookupKey: ledger.TitleDateKey(sc.Title, sc.Date),
		})
	}
	return out, nil
}

// matchOne finds the FSS row for one scene: every row sharing its
// textmatch.Key(title), disambiguated by date when there is more than one.
// Exactly one title match needs no other row ruled out (matched_by "title"),
// but its date must still agree when both are dated; several need exactly one
// whose date agrees — equal, or the row undated — else the match is
// ambiguous and skipped.
func (s *FSSSource) matchOne(sc ledger.SceneRef, index map[string][]fssRow) (fssRow, string, bool) {
	titleMatches := candidatesByTitle(sc, index)
	switch len(titleMatches) {
	case 0:
		return fssRow{}, "", false
	case 1:
		if sc.Date != "" && len(filterByDate(titleMatches, sc.Date)) == 0 {
			return fssRow{}, "", false // the same title, another release
		}
		return titleMatches[0], "title", true
	}

	dateMatches := filterByDate(titleMatches, sc.Date)
	if len(dateMatches) == 1 {
		return dateMatches[0], "title+date", true
	}
	s.ambiguous++
	return fssRow{}, "", false
}

// origin is the ledger.Canonical.Origin recorded for a match: the
// catalogue location(s) actually read.
func (s *FSSSource) origin() string {
	switch {
	case s.DBPath != "" && s.JSONDir != "":
		return s.DBPath + ";" + s.JSONDir
	case s.DBPath != "":
		return s.DBPath
	default:
		return s.JSONDir
	}
}

func (s *FSSSource) loadRows(ctx context.Context) ([]fssRow, error) {
	if s.DBPath == "" && s.JSONDir == "" {
		return nil, errors.New("canonical: FSSSource needs DBPath or JSONDir")
	}
	var rows []fssRow
	if s.DBPath != "" {
		dbRows, err := loadFromDB(ctx, s.DBPath)
		if err != nil {
			return nil, err
		}
		rows = append(rows, dbRows...)
	}
	if s.JSONDir != "" {
		jsonRows, err := loadFromJSON(s.JSONDir)
		if err != nil {
			return nil, err
		}
		rows = append(rows, jsonRows...)
	}
	return dedupeRows(rows), nil
}

// dedupeRows drops a scene both the db and its JSON export list, which would
// otherwise make every title ambiguous.
func dedupeRows(rows []fssRow) []fssRow {
	type key struct {
		title, day, date string
		dur              int
		has              bool
	}
	seen := make(map[key]bool, len(rows))
	out := rows[:0]
	for _, r := range rows {
		// Both days: one instant in two zones collapses, one across midnight does not.
		k := key{textmatch.KeyWithout(r.Title, r.names()...), utcDay(r.Date), dateOnly(r.Date), r.Duration, r.HasDuration}
		if !seen[k] {
			seen[k] = true
			out = append(out, r)
		}
	}
	return out
}

// fssRow is one FSS scene as matching needs it: title, date (RFC3339,
// possibly empty — "undated") and duration (seconds, possibly absent), and
// the names a store may put in front of the title.
type fssRow struct {
	Title       string
	Date        string
	Duration    int
	HasDuration bool
	Studio      string
	Performers  []string
}

// names is what StripNamePrefix may drop from the row's title.
func (r fssRow) names() []string {
	return append([]string{r.Studio}, r.Performers...)
}

func loadFromDB(ctx context.Context, path string) ([]fssRow, error) {
	// mode=ro: a mistyped path fails here instead of creating an empty db.
	db, err := sql.Open("sqlite", "file:"+ledger.URIPath(path)+"?mode=ro")
	if err != nil {
		return nil, fmt.Errorf("canonical: opening fss db %s: %w", path, err)
	}
	defer func() { _ = db.Close() }()

	var total int
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM scenes`).Scan(&total); err != nil {
		return nil, fmt.Errorf("canonical: querying fss db %s: %w", path, err)
	}
	if total == 0 {
		return nil, fmt.Errorf("canonical: fss db %s holds no scenes", path)
	}

	cols, err := columns(ctx, db, "scenes")
	if err != nil {
		return nil, fmt.Errorf("canonical: querying fss db %s: %w", path, err)
	}
	// Older or trimmed dbs lack the newer columns; they read as empty.
	optional := func(col string) string {
		if cols[col] {
			return "COALESCE(" + col + ", '')"
		}
		return "''"
	}
	rows, err := db.QueryContext(ctx, `SELECT title, COALESCE(date, ''), duration, `+
		optional("studio")+`, `+optional("performers")+
		` FROM scenes WHERE deleted_at IS NULL`)
	if err != nil {
		return nil, fmt.Errorf("canonical: querying fss db %s: %w", path, err)
	}
	defer func() { _ = rows.Close() }()

	var out []fssRow
	for rows.Next() {
		var title, date, studio, performers string
		var duration sql.NullInt64
		if err := rows.Scan(&title, &date, &duration, &studio, &performers); err != nil {
			return nil, fmt.Errorf("canonical: scanning fss db row: %w", err)
		}
		r := fssRow{Title: title, Date: date, Duration: int(duration.Int64), HasDuration: duration.Valid, Studio: studio}
		// FSS stores performers as a JSON array; anything else names nobody.
		_ = json.Unmarshal([]byte(performers), &r.Performers)
		out = append(out, r)
	}
	return out, rows.Err()
}

// columns lists a table's column names.
func columns(ctx context.Context, db *sql.DB, table string) (map[string]bool, error) {
	rows, err := db.QueryContext(ctx, `SELECT name FROM pragma_table_info(?)`, table)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	out := map[string]bool{}
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, err
		}
		out[name] = true
	}
	return out, rows.Err()
}

// fssJSONFile is the wrapper FSS's JSON export uses: {"studioUrl": ...,
// "scenes": [...]}.
type fssJSONFile struct {
	Scenes []fssJSONScene `json:"scenes"`
}

type fssJSONScene struct {
	Title      string   `json:"title"`
	Date       string   `json:"date"`
	Duration   *int     `json:"duration"`
	DeletedAt  string   `json:"deletedAt"`
	Studio     string   `json:"studio,omitempty"`
	Performers []string `json:"performers,omitempty"`
}

func loadFromJSON(dir string) ([]fssRow, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, fmt.Errorf("canonical: reading fss json dir %s: %w", dir, err)
	}

	var out []fssRow
	files := 0
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".json") {
			continue
		}
		files++
		path := filepath.Join(dir, e.Name())
		data, err := os.ReadFile(path)
		if err != nil {
			return nil, fmt.Errorf("canonical: reading %s: %w", path, err)
		}
		var doc fssJSONFile
		if err := json.Unmarshal(data, &doc); err != nil {
			return nil, fmt.Errorf("canonical: parsing %s: %w", path, err)
		}
		for _, sc := range doc.Scenes {
			if sc.DeletedAt != "" {
				continue
			}
			row := fssRow{Title: sc.Title, Date: sc.Date, Studio: sc.Studio, Performers: sc.Performers}
			if sc.Duration != nil {
				row.Duration, row.HasDuration = *sc.Duration, true
			}
			out = append(out, row)
		}
	}
	// An empty export dir (a share not mounted) is no catalogue, not an empty one.
	if files == 0 {
		return nil, fmt.Errorf("canonical: fss json dir %s holds no *.json export", dir)
	}
	return out, nil
}

// indexByTitle buckets rows by their title key — the fast path for
// candidatesByTitle. The key leaves out a leading studio or performer name
// of the row's own, the "Name - Title" some stores list a clip under.
func indexByTitle(rows []fssRow) map[string][]fssRow {
	idx := make(map[string][]fssRow, len(rows))
	for _, r := range rows {
		k := textmatch.KeyWithout(r.Title, r.names()...)
		if k == "" {
			continue // folds to nothing: it would match every such title
		}
		idx[k] = append(idx[k], r)
	}
	return idx
}

// candidatesByTitle returns the rows sharing the scene's title key, a
// leading studio or performer name of the scene's own left out — an index
// lookup, O(1) per scene.
//
// Exact key equality only: Equivalent's plural/truncation classes need a
// linear scan per miss, which a 128k-row catalogue turns into minutes.
func candidatesByTitle(sc ledger.SceneRef, index map[string][]fssRow) []fssRow {
	k := textmatch.KeyWithout(sc.Title, append([]string{sc.Studio}, sc.Performers...)...)
	if k == "" {
		return nil
	}
	return index[k]
}

// filterByDate keeps the rows whose date agrees with sceneDate: equal (by
// the date portion alone — an FSS date is RFC3339, a Stash scene date is
// not), or the row itself is undated.
func filterByDate(rows []fssRow, sceneDate string) []fssRow {
	want := dateOnly(sceneDate)
	var out []fssRow
	for _, r := range rows {
		if r.Date == "" || dateOnly(r.Date) == want {
			out = append(out, r)
		}
	}
	return out
}

// utcDay is a date's day in UTC: the db and an export may write one instant
// in two zones.
func utcDay(s string) string {
	if t, err := time.Parse(time.RFC3339, s); err == nil {
		return t.UTC().Format(time.DateOnly)
	}
	return dateOnly(s)
}

func dateOnly(s string) string {
	if len(s) >= 10 {
		return s[:10]
	}
	return s
}
