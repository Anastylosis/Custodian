package ledger

import (
	"context"
	"fmt"
	"strings"
)

// Canonical is one source's authoritative duration and title for a scene —
// evidence.Rejudge classifies the scene's own file duration against it.
type Canonical struct {
	SceneID   string
	Source    string // "stash-box" | "fss"
	Origin    string // endpoint URL or catalogue path
	Duration  float64
	Title     string
	MatchedBy string
	// ReleaseDate is the source's own release date for the entry, "" when
	// it has none. Comparing two entries' release dates is how a stash_id
	// conflict picks the original over a re-release.
	ReleaseDate string
	// Richness counts the metadata an entry carries. It breaks a release
	// date tie, and scores a stash-box entry that was merged away — those
	// come back stripped of performers, tags and urls — below the live one.
	Richness int
	// LookupKey is what the row was fetched FOR, as opposed to what came
	// back: for a stash-box, the stash_id the scene carried for Origin at the
	// time; for an FSS catalogue, TitleDateKey of the scene's title and date.
	// Canonicals only returns a row whose key still describes the scene.
	LookupKey  string
	FetchedRun int64
}

// TitleDateKey is the LookupKey of a row that was matched on the scene's own
// title and date — an FSS catalogue has no id to be linked by. The date is
// part of it even when the title alone picked the row: a retitled or redated
// scene is looked up again, which costs a local read, rather than judged
// against the runtime of whatever it used to be called. canonicalTrusted
// spells the same thing in SQL.
func TitleDateKey(title, date string) string {
	if len(date) > 10 {
		date = date[:10]
	}
	return title + "\x1f" + date
}

// canonicalTrusted is the SQL condition, over a canonical row aliased c, that
// the row can still be tied to the scene it is filed under: the scene's
// CURRENT stash_id on the row's endpoint is the one the row was fetched for,
// or its current title and date still make the key an FSS match was made on
// (TitleDateKey). Anything else is not evidence about this scene — a row
// with no key (written before lookup_key existed), a key the scene has moved
// away from, a source this build cannot verify.
//
// It is evaluated on every read rather than maintained on every write, so
// no sync path has to remember to invalidate anything: correcting a stash_id
// in Stash and syncing is enough to retire the row fetched for the old one.
const canonicalTrusted = `(CASE c.source
	WHEN 'stash-box' THEN c.lookup_key <> '' AND EXISTS (
		SELECT 1 FROM scene_stash_id x
		WHERE x.scene_id = c.scene_id AND x.endpoint = c.origin AND x.stash_id = c.lookup_key)
	WHEN 'fss' THEN c.lookup_key <> '' AND EXISTS (
		SELECT 1 FROM scene s
		WHERE s.id = c.scene_id AND c.lookup_key = s.title || char(31) || substr(s.date, 1, 10))
	ELSE 0 END)`

// PutCanonical inserts or replaces the canonical row for (scene_id, source,
// origin). A row with no LookupKey is refused: Canonicals would never return
// it, and its scene would be looked up again on every `canon` for nothing.
func (l *Ledger) PutCanonical(ctx context.Context, c Canonical) error {
	if c.LookupKey == "" {
		return fmt.Errorf("ledger: putting canonical for scene %s: %s row has no lookup key", c.SceneID, c.Source)
	}
	_, err := l.db.ExecContext(ctx,
		`INSERT INTO canonical(scene_id, source, origin, duration, title, matched_by,
		                      release_date, richness, lookup_key, fetched_run)
		 VALUES(?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		 ON CONFLICT(scene_id, source, origin) DO UPDATE SET
		   duration = excluded.duration, title = excluded.title,
		   matched_by = excluded.matched_by, release_date = excluded.release_date,
		   richness = excluded.richness, lookup_key = excluded.lookup_key,
		   fetched_run = excluded.fetched_run`,
		c.SceneID, c.Source, c.Origin, c.Duration, c.Title, c.MatchedBy,
		c.ReleaseDate, c.Richness, c.LookupKey, c.FetchedRun)
	if err != nil {
		return fmt.Errorf("ledger: putting canonical for scene %s: %w", c.SceneID, err)
	}
	return nil
}

// DeleteCanonicals removes the rows filed under (source, origin) for the
// given scenes and reports how many there were — what `canon` does for a
// scene it asked that source about again and got no match for, so an answer
// the source no longer gives cannot linger.
//
// This is the one table the ledger deletes from. The rest mirror the library
// and are tombstoned so the mutation log keeps its referent; this one caches
// what an outside authority said, nothing points at it, and a row nobody can
// vouch for is worth less than no row.
func (l *Ledger) DeleteCanonicals(ctx context.Context, source, origin string, sceneIDs []string) (int, error) {
	if len(sceneIDs) == 0 {
		return 0, nil
	}
	placeholders, ids := inClause(sceneIDs)
	args := append([]any{source, origin}, ids...)
	res, err := l.db.ExecContext(ctx, fmt.Sprintf(
		`DELETE FROM canonical WHERE source = ? AND origin = ? AND scene_id IN (%s)`, placeholders), args...)
	if err != nil {
		return 0, fmt.Errorf("ledger: deleting %s canonicals: %w", source, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return 0, fmt.Errorf("ledger: counting deleted %s canonicals: %w", source, err)
	}
	return int(n), nil
}

// Canonicals returns the canonical rows for the given scene ids that can
// still be tied to their scene (canonicalTrusted), keyed by scene id. A
// scene with no such row is simply absent from the map — including one whose
// only rows were fetched for a stash_id it no longer carries. Callers judge
// files against what this returns, so it never returns a row on trust.
func (l *Ledger) Canonicals(ctx context.Context, sceneIDs []string) (map[string][]Canonical, error) {
	out := make(map[string][]Canonical, len(sceneIDs))
	if len(sceneIDs) == 0 {
		return out, nil
	}
	placeholders, args := inClause(sceneIDs)
	rows, err := l.db.QueryContext(ctx, fmt.Sprintf(
		`SELECT scene_id, source, origin, duration, title, matched_by,
		        release_date, richness, lookup_key, fetched_run
		 FROM canonical c WHERE scene_id IN (%s) AND `+canonicalTrusted+`
		 ORDER BY scene_id, source, origin`, placeholders), args...)
	if err != nil {
		return nil, fmt.Errorf("ledger: querying canonical: %w", err)
	}
	defer func() { _ = rows.Close() }()

	for rows.Next() {
		var c Canonical
		if err := rows.Scan(&c.SceneID, &c.Source, &c.Origin, &c.Duration, &c.Title,
			&c.MatchedBy, &c.ReleaseDate, &c.Richness, &c.LookupKey, &c.FetchedRun); err != nil {
			return nil, fmt.Errorf("ledger: scanning canonical row: %w", err)
		}
		out[c.SceneID] = append(out[c.SceneID], c)
	}
	return out, rows.Err()
}

// ScenesInLiveGroups returns the ids of every scene belonging to a live
// candidate_group with the given verdict, whether or not it already has a
// canonical row — what `custodian canon --refresh` looks up, to replace
// rows an older custodian stored without a release date or richness.
func (l *Ledger) ScenesInLiveGroups(ctx context.Context, verdict string) ([]string, error) {
	rows, err := l.db.QueryContext(ctx, `
		SELECT DISTINCT cs.scene_id
		FROM candidate_scene cs
		JOIN candidate_group g ON g.signature = cs.signature AND g.gone_run IS NULL
		WHERE g.verdict = ?
		ORDER BY cs.scene_id`, verdict)
	if err != nil {
		return nil, fmt.Errorf("ledger: querying scenes in live groups: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var out []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("ledger: scanning scene id in live group: %w", err)
		}
		out = append(out, id)
	}
	return out, rows.Err()
}

// ScenesNeedingCanonical returns the ids of scenes belonging to a live
// candidate_group with the given verdict that either have no canonical row
// Canonicals would return, or hold one it would not — what `custodian canon`
// looks up. The second half matters when a scene has a good row from one
// source and a stale one from another: the stale source is asked again, and
// canon drops the row if it has no answer any more, so the scene stops
// being listed either way.
func (l *Ledger) ScenesNeedingCanonical(ctx context.Context, verdict string) ([]string, error) {
	rows, err := l.db.QueryContext(ctx, `
		SELECT DISTINCT cs.scene_id
		FROM candidate_scene cs
		JOIN candidate_group g ON g.signature = cs.signature AND g.gone_run IS NULL
		WHERE g.verdict = ?
		  AND (NOT EXISTS (SELECT 1 FROM canonical c WHERE c.scene_id = cs.scene_id AND `+canonicalTrusted+`)
		       OR EXISTS (SELECT 1 FROM canonical c WHERE c.scene_id = cs.scene_id AND NOT `+canonicalTrusted+`))
		ORDER BY cs.scene_id`, verdict)
	if err != nil {
		return nil, fmt.Errorf("ledger: querying scenes needing canonical: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var out []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("ledger: scanning scene id needing canonical: %w", err)
		}
		out = append(out, id)
	}
	return out, rows.Err()
}

// ScenesHoldingUntrustedCanonical lists scenes of open groups, any verdict,
// holding a row Canonicals would not return: their group may have stood on it.
func (l *Ledger) ScenesHoldingUntrustedCanonical(ctx context.Context) ([]string, error) {
	rows, err := l.db.QueryContext(ctx, `
		SELECT DISTINCT cs.scene_id
		FROM candidate_scene cs
		JOIN candidate_group g ON g.signature = cs.signature AND g.gone_run IS NULL
		WHERE g.verdict NOT IN ('`+VerdictDismissed+`', `+terminalVerdictList+`)
		  AND EXISTS (SELECT 1 FROM canonical c WHERE c.scene_id = cs.scene_id AND NOT `+canonicalTrusted+`)
		ORDER BY cs.scene_id`)
	if err != nil {
		return nil, fmt.Errorf("ledger: querying scenes holding untrusted canonicals: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var out []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("ledger: scanning scene id holding untrusted canonical: %w", err)
		}
		out = append(out, id)
	}
	return out, rows.Err()
}

// ScenesAwaitingCanonical lists every scene holding a row canon has yet to refetch.
func (l *Ledger) ScenesAwaitingCanonical(ctx context.Context) (map[string]bool, error) {
	rows, err := l.db.QueryContext(ctx,
		`SELECT DISTINCT scene_id FROM canonical c WHERE NOT `+canonicalTrusted)
	if err != nil {
		return nil, fmt.Errorf("ledger: querying scenes awaiting a canonical: %w", err)
	}
	defer func() { _ = rows.Close() }()

	out := map[string]bool{}
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("ledger: scanning scene awaiting a canonical: %w", err)
		}
		out[id] = true
	}
	return out, rows.Err()
}

// HeldGroups maps each live group carrying a canonical_hold row to that
// row's detail: groups kept in review until judged against canonicals again.
func (l *Ledger) HeldGroups(ctx context.Context) (map[string]string, error) {
	rows, err := l.db.QueryContext(ctx, `
		SELECT e.signature, e.detail FROM candidate_evidence e
		JOIN candidate_group g ON g.signature = e.signature AND g.gone_run IS NULL
		WHERE e.kind = 'canonical_hold'`)
	if err != nil {
		return nil, fmt.Errorf("ledger: querying held groups: %w", err)
	}
	defer func() { _ = rows.Close() }()
	out := map[string]string{}
	for rows.Next() {
		var sig, detail string
		if err := rows.Scan(&sig, &detail); err != nil {
			return nil, fmt.Errorf("ledger: scanning held group: %w", err)
		}
		out[sig] = detail
	}
	return out, rows.Err()
}

// DeleteUntrustedCanonicals removes the scenes' rows Canonicals would not
// return; only safe once every configured source has answered for them.
//
// Only rows of the given source kinds go: a stash-box answer nobody asked a
// stash-box about this run still marks its scene as awaiting a refetch.
func (l *Ledger) DeleteUntrustedCanonicals(ctx context.Context, sceneIDs, sources []string) (int, error) {
	if len(sceneIDs) == 0 || len(sources) == 0 {
		return 0, nil
	}
	placeholders, ids := inClause(sceneIDs)
	srcPlaceholders, srcArgs := inClause(sources)
	res, err := l.db.ExecContext(ctx, fmt.Sprintf(
		`DELETE FROM canonical AS c WHERE scene_id IN (%s) AND source IN (%s) AND NOT `+canonicalTrusted, placeholders, srcPlaceholders), append(ids, srcArgs...)...)
	if err != nil {
		return 0, fmt.Errorf("ledger: deleting untrusted canonicals: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return 0, fmt.Errorf("ledger: counting deleted untrusted canonicals: %w", err)
	}
	return int(n), nil
}

// StashIDRef is one stash-box link on a SceneRef.
type StashIDRef struct {
	Endpoint string
	StashID  string
}

// SceneRef is the scene identity internal/canonical's sources match
// against: title, date, studio, stash ids, and the scene's own primary
// file duration.
type SceneRef struct {
	ID     string
	Title  string
	Date   string
	Studio string
	// Performers are the scene's performer names: a store may put one in
	// front of the title ("Name - Title").
	Performers []string
	StashIDs   []StashIDRef
	Duration   float64
}

// SceneRefs builds a SceneRef for each of the given scene ids, from the
// scene, scene_stash_id and primary file tables. A scene id with no
// matching scene row is simply absent from the result; the returned order
// follows the underlying scan, not the input order.
func (l *Ledger) SceneRefs(ctx context.Context, sceneIDs []string) ([]SceneRef, error) {
	if len(sceneIDs) == 0 {
		return nil, nil
	}
	placeholders, args := inClause(sceneIDs)

	rows, err := l.db.QueryContext(ctx, fmt.Sprintf(
		`SELECT s.id, s.title, s.date, s.studio_name, COALESCE(f.duration, 0)
		 FROM scene s
		 LEFT JOIN file f ON f.scene_id = s.id AND f.is_primary = 1 AND f.gone_run IS NULL
		 WHERE s.id IN (%s)`, placeholders), args...)
	if err != nil {
		return nil, fmt.Errorf("ledger: querying scene refs: %w", err)
	}
	refs := make(map[string]*SceneRef, len(sceneIDs))
	var order []string
	for rows.Next() {
		var r SceneRef
		if err := rows.Scan(&r.ID, &r.Title, &r.Date, &r.Studio, &r.Duration); err != nil {
			_ = rows.Close()
			return nil, fmt.Errorf("ledger: scanning scene ref row: %w", err)
		}
		cp := r
		refs[r.ID] = &cp
		order = append(order, r.ID)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return nil, fmt.Errorf("ledger: reading scene ref rows: %w", err)
	}
	_ = rows.Close()

	sidRows, err := l.db.QueryContext(ctx, fmt.Sprintf(
		`SELECT scene_id, endpoint, stash_id FROM scene_stash_id WHERE scene_id IN (%s)`, placeholders), args...)
	if err != nil {
		return nil, fmt.Errorf("ledger: querying scene ref stash_ids: %w", err)
	}
	defer func() { _ = sidRows.Close() }()
	for sidRows.Next() {
		var sceneID, endpoint, stashID string
		if err := sidRows.Scan(&sceneID, &endpoint, &stashID); err != nil {
			return nil, fmt.Errorf("ledger: scanning scene ref stash_id row: %w", err)
		}
		if r, ok := refs[sceneID]; ok {
			r.StashIDs = append(r.StashIDs, StashIDRef{Endpoint: endpoint, StashID: stashID})
		}
	}
	if err := sidRows.Err(); err != nil {
		return nil, fmt.Errorf("ledger: reading scene ref stash_id rows: %w", err)
	}

	perfRows, err := l.db.QueryContext(ctx, fmt.Sprintf(
		`SELECT scene_id, name FROM scene_performer WHERE scene_id IN (%s) ORDER BY rowid`, placeholders), args...)
	if err != nil {
		return nil, fmt.Errorf("ledger: querying scene ref performers: %w", err)
	}
	defer func() { _ = perfRows.Close() }()
	for perfRows.Next() {
		var sceneID, name string
		if err := perfRows.Scan(&sceneID, &name); err != nil {
			return nil, fmt.Errorf("ledger: scanning scene ref performer row: %w", err)
		}
		if r, ok := refs[sceneID]; ok {
			r.Performers = append(r.Performers, name)
		}
	}
	if err := perfRows.Err(); err != nil {
		return nil, fmt.Errorf("ledger: reading scene ref performer rows: %w", err)
	}

	out := make([]SceneRef, 0, len(order))
	for _, id := range order {
		out = append(out, *refs[id])
	}
	return out, nil
}

// inClause builds a "?,?,?" placeholder string and the matching args slice
// for an IN (...) clause over ids.
func inClause(ids []string) (string, []any) {
	placeholders := make([]string, len(ids))
	args := make([]any, len(ids))
	for i, id := range ids {
		placeholders[i] = "?"
		args[i] = id
	}
	return strings.Join(placeholders, ","), args
}
