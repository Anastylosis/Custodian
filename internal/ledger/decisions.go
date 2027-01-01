package ledger

import (
	"context"
	"database/sql"
	"fmt"
	"slices"
	"strings"
	"time"
)

// Decision is an operator override, keyed by a group's sorted file oshashes
// (falling back to a shared stash_id) and never by scene id — scene ids die
// on a merge and change on a rescan, so a decision keyed on one would not
// survive the thing it was made about. `custodian groups dismiss` and
// `confirm` write these; evidence.Run reads them back on every scan.
//
// The key is the whole group, and a group's membership changes — a new copy
// arriving is the normal workload. A positive decision is meant to lapse
// then. A negative one is not, so it is also kept pair by pair: see Vetoes
// and VetoedPair.
type Decision struct {
	Key       string
	Kind      string
	Value     string
	Keeper    string // the copy the operator chose to keep: KeeperRef, or ""
	DecidedAt string
	Notes     string
}

// DecisionPart is the Value of a confirmation that covers part of a group.
const DecisionPart = "part"

// decisionOut begins the Value of a dismissal of some of a group's copies; the
// tokens of those follow. The others are not ruled on.
const decisionOut = "out:"

// DismissOnly is the Value of a dismissal of these tokens alone.
func DismissOnly(out []string) string { return decisionOut + Signature(out) }

// Out is what DismissOnly was given, nil for a ruling on the whole group.
func (d Decision) Out() []string {
	out, ok := strings.CutPrefix(d.Value, decisionOut)
	if !ok {
		return nil
	}
	return SignatureTokens(out)
}

// KeeperRef names a copy in a decision: its signature token, and its path for
// when another copy in the group is byte-identical.
func KeeperRef(token, path string) string { return token + "@" + path }

// KeeperIn is the scene ref names among a group's, or "".
func KeeperIn(ref string, sceneIDs []string, files map[string]PrimaryFile) string {
	token, path, _ := strings.Cut(ref, "@")
	var same []string
	for _, id := range sceneIDs {
		if SceneToken(id, files[id].Oshash) == token {
			same = append(same, id)
		}
	}
	if len(same) == 1 {
		return same[0]
	}
	for _, id := range same {
		if files[id].Path == path {
			return id
		}
	}
	return ""
}

// SceneToken is what a scene adds to its group's signature: its primary file's
// oshash, or "scene:<id>" where that has none.
func SceneToken(sceneID, oshash string) string {
	if oshash != "" {
		return oshash
	}
	return "scene:" + sceneID
}

// Signature joins members' tokens the way every group's key is made.
func Signature(tokens []string) string {
	tokens = slices.Clone(tokens)
	slices.Sort(tokens)
	return strings.Join(tokens, "+")
}

// ConfirmedParts are the token sets confirmed as part of a larger group.
func (l *Ledger) ConfirmedParts(ctx context.Context) ([][]string, error) {
	rows, err := l.db.QueryContext(ctx, `SELECT key FROM decision WHERE kind = 'duplicate' AND value = ? ORDER BY key`, DecisionPart)
	if err != nil {
		return nil, fmt.Errorf("ledger: reading confirmed parts: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var out [][]string
	for rows.Next() {
		var key string
		if err := rows.Scan(&key); err != nil {
			return nil, fmt.Errorf("ledger: scanning a confirmed part: %w", err)
		}
		out = append(out, SignatureTokens(key))
	}
	return out, rows.Err()
}

// PartDismissals are the dismissals of only some of a group's copies.
func (l *Ledger) PartDismissals(ctx context.Context) ([]Decision, error) {
	rows, err := l.db.QueryContext(ctx, `SELECT key, kind, value FROM decision WHERE kind = 'not_duplicate' AND value LIKE ? ORDER BY key`, decisionOut+"%")
	if err != nil {
		return nil, fmt.Errorf("ledger: reading the dismissals of single copies: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var out []Decision
	for rows.Next() {
		var d Decision
		if err := rows.Scan(&d.Key, &d.Kind, &d.Value); err != nil {
			return nil, fmt.Errorf("ledger: scanning the dismissal of a copy: %w", err)
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

// Vetoes reports whether d rules the members of its group apart — "not a
// duplicate", in either spelling the ledger has used for it. Such a decision
// is also stored pair by pair (decision_pair), so it outlives the signature
// it was made on; a positive one deliberately is not (REBUILD.md §4.1): that
// these three files are one scene says nothing about a fourth.
func (d Decision) Vetoes() bool {
	return d.Kind == "not_duplicate" || d.Kind == "dismiss"
}

// SignatureTokens splits a group signature into its members' tokens — the
// primary-file oshashes, or "scene:<id>" where a file has none, that
// internal/evidence joins with "+". Order and repeats are kept: two scenes
// holding byte-identical files contribute the same token twice.
func SignatureTokens(signature string) []string {
	if signature == "" {
		return nil
	}
	return strings.Split(signature, "+")
}

// VetoReason is the reason a group carries when it is dismissed for a pair
// an earlier decision ruled apart rather than for a decision of its own: the
// operator's words, and the key to hand `groups restore` to lift it.
func VetoReason(d Decision) string {
	if d.Value == DecisionPart {
		return fmt.Sprintf("holds a copy left out when part of its group was confirmed (decision %s; `custodian groups restore` it to judge this group again)", d.Key)
	}
	why := d.Notes
	if why == "" && d.Out() == nil {
		why = d.Value
	}
	if why == "" {
		why = "no reason recorded"
	}
	return fmt.Sprintf("holds a pair already ruled not a duplicate — %s (decision %s; `custodian groups restore` it to judge this group again)", why, d.Key)
}

// PutDecision inserts or replaces the decision stored under d.Key, and with
// it the pairs it rules apart: all of them when d.Vetoes(), or those with a
// copy in d.Out() when that names any; none otherwise —
// so confirming a group that was once dismissed withdraws the old pairs in
// the same transaction.
//
// apart are tokens outside d.Key to rule apart from every one in it: the rest
// of a group only part of which was confirmed.
func (l *Ledger) PutDecision(ctx context.Context, d Decision, apart ...string) error {
	tx, err := l.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("ledger: beginning PutDecision transaction: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	if _, err := tx.ExecContext(ctx,
		`INSERT INTO decision(key, kind, value, keeper, decided_at, notes)
		 VALUES(?, ?, ?, ?, ?, ?)
		 ON CONFLICT(key) DO UPDATE SET
		   kind = excluded.kind, value = excluded.value, keeper = excluded.keeper,
		   decided_at = excluded.decided_at, notes = excluded.notes`,
		d.Key, d.Kind, d.Value, nullIfEmpty(d.Keeper), d.DecidedAt, d.Notes); err != nil {
		return fmt.Errorf("ledger: putting decision %s: %w", d.Key, err)
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM decision_pair WHERE decision_key = ?`, d.Key); err != nil {
		return fmt.Errorf("ledger: clearing the pairs of decision %s: %w", d.Key, err)
	}
	if d.Vetoes() {
		if apart = append(slices.Clone(apart), d.Out()...); d.Out() == nil {
			if err := putDecisionPairs(ctx, tx, d.Key); err != nil {
				return err
			}
		}
	}
	for _, out := range apart {
		for _, in := range SignatureTokens(d.Key) {
			if slices.Contains(apart, in) {
				continue
			}
			if _, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO decision_pair(a, b, decision_key) VALUES(?, ?, ?)`,
				min(in, out), max(in, out), d.Key); err != nil {
				return fmt.Errorf("ledger: storing a pair of decision %s: %w", d.Key, err)
			}
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("ledger: committing decision %s: %w", d.Key, err)
	}
	return nil
}

// putDecisionPairs stores every two tokens of key as a pair the decision
// under key rules apart, smaller token first. A one-token key — a scene's
// several files, or a stash_id — has no pair to store.
func putDecisionPairs(ctx context.Context, tx *sql.Tx, key string) error {
	tokens := SignatureTokens(key)
	for i := 0; i < len(tokens); i++ {
		for j := i + 1; j < len(tokens); j++ {
			a, b := tokens[i], tokens[j]
			if b < a {
				a, b = b, a
			}
			if _, err := tx.ExecContext(ctx,
				`INSERT OR IGNORE INTO decision_pair(a, b, decision_key) VALUES(?, ?, ?)`, a, b, key); err != nil {
				return fmt.Errorf("ledger: storing a pair of decision %s: %w", key, err)
			}
		}
	}
	return nil
}

// GetDecision returns the decision stored under key, and false if there is
// none.
func (l *Ledger) GetDecision(ctx context.Context, key string) (Decision, bool, error) {
	var d Decision
	var keeper sql.NullString
	err := l.db.QueryRowContext(ctx,
		`SELECT key, kind, value, keeper, decided_at, notes FROM decision WHERE key = ?`, key).
		Scan(&d.Key, &d.Kind, &d.Value, &keeper, &d.DecidedAt, &d.Notes)
	switch {
	case err == sql.ErrNoRows:
		return Decision{}, false, nil
	case err != nil:
		return Decision{}, false, fmt.Errorf("ledger: getting decision %s: %w", key, err)
	}
	d.Keeper = keeper.String
	return d, true, nil
}

// DeleteDecision removes the decision stored under key, and the pairs it
// ruled apart. Deleting one that was never there is not an error — the
// caller wanted no decision under this key, and there is none.
func (l *Ledger) DeleteDecision(ctx context.Context, key string) error {
	tx, err := l.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("ledger: beginning DeleteDecision transaction: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	if _, err := tx.ExecContext(ctx, `DELETE FROM decision_pair WHERE decision_key = ?`, key); err != nil {
		return fmt.Errorf("ledger: deleting the pairs of decision %s: %w", key, err)
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM decision WHERE key = ?`, key); err != nil {
		return fmt.Errorf("ledger: deleting decision %s: %w", key, err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("ledger: committing the deletion of decision %s: %w", key, err)
	}
	return nil
}

// VetoedPair reports the earliest decision that ruled two members of the
// group with this signature not duplicates of each other, made on ANOTHER
// group — the decision stored under the signature itself is GetDecision's to
// report. A group holding such a pair must not become something `apply`
// acts on, however the rest of its evidence reads: the operator looked at
// those two files and said no, and a third copy turning up beside them is
// not a reason to ask the generators again.
func (l *Ledger) VetoedPair(ctx context.Context, signature string) (Decision, bool, error) {
	tokens := SignatureTokens(signature)
	if len(tokens) < 2 {
		return Decision{}, false, nil
	}
	count := make(map[string]int, len(tokens))
	for _, t := range tokens {
		count[t]++
	}
	distinct := make([]string, 0, len(count))
	for t := range count {
		distinct = append(distinct, t)
	}
	placeholders, in := inClause(distinct)
	args := make([]any, 0, 2*len(in)+1)
	args = append(args, in...)
	args = append(args, in...)
	args = append(args, signature)

	rows, err := l.db.QueryContext(ctx, fmt.Sprintf(
		`SELECT p.a, p.b, d.key, d.kind, d.value, d.keeper, d.decided_at, d.notes
		 FROM decision_pair p JOIN decision d ON d.key = p.decision_key
		 WHERE p.a IN (%s) AND p.b IN (%s) AND d.key <> ?
		 ORDER BY d.decided_at, d.key, p.a, p.b`, placeholders, placeholders), args...)
	if err != nil {
		return Decision{}, false, fmt.Errorf("ledger: querying vetoed pairs of %s: %w", signature, err)
	}
	defer func() { _ = rows.Close() }()

	for rows.Next() {
		var a, b string
		var d Decision
		var keeper sql.NullString
		if err := rows.Scan(&a, &b, &d.Key, &d.Kind, &d.Value, &keeper, &d.DecidedAt, &d.Notes); err != nil {
			return Decision{}, false, fmt.Errorf("ledger: scanning a vetoed pair of %s: %w", signature, err)
		}
		// A pair of one token twice — two scenes holding byte-identical
		// files — is only here if the group holds that token twice as well.
		if a == b && count[a] < 2 {
			continue
		}
		d.Keeper = keeper.String
		return d, true, nil
	}
	return Decision{}, false, rows.Err()
}

// DismissVetoedGroups moves every live group holding a vetoed pair
// (VetoedPair) to `dismissed`, with VetoReason, and reports how many it
// moved. evidence.Run does the same for the groups a scan writes; this is
// for the ones already in the ledger — when a dismissal is recorded, since
// generators overlap and the pair can sit in a second group under another
// signature, and once when decision_pair is first filled. Groups `apply` or
// `prune` acted on are left alone, as everywhere.
func (l *Ledger) DismissVetoedGroups(ctx context.Context) (int, error) {
	groups, err := l.Groups(ctx, GroupFilter{})
	if err != nil {
		return 0, err
	}
	moved := 0
	for _, g := range groups {
		switch g.Verdict {
		case VerdictDismissed, VerdictQuarantined, VerdictReclaimed:
			continue
		}
		d, vetoed, err := l.VetoedPair(ctx, g.Signature)
		if err != nil {
			return moved, err
		}
		if !vetoed {
			continue
		}
		if err := l.UpdateVerdict(ctx, g.Signature, VerdictDismissed, VetoReason(d), nil); err != nil {
			return moved, err
		}
		moved++
	}
	return moved, nil
}

// migrateDecisionPairs fills decision_pair from the decisions a ledger
// already holds, and dismisses the live groups that turn out to hold a
// vetoed pair — the ones a ruling stopped reaching when a member joined, and
// which may be sitting there `certain` with a keeper chosen. Waiting for the
// next `scan` to find them would leave `apply` free to act first.
func (l *Ledger) migrateDecisionPairs(ctx context.Context) error {
	rows, err := l.db.QueryContext(ctx, `SELECT key, kind FROM decision ORDER BY key`)
	if err != nil {
		return fmt.Errorf("ledger: reading decisions to migrate: %w", err)
	}
	var keys []string
	for rows.Next() {
		var d Decision
		if err := rows.Scan(&d.Key, &d.Kind); err != nil {
			_ = rows.Close()
			return fmt.Errorf("ledger: scanning a decision to migrate: %w", err)
		}
		if d.Vetoes() {
			keys = append(keys, d.Key)
		}
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return fmt.Errorf("ledger: reading decisions to migrate: %w", err)
	}
	_ = rows.Close()
	if len(keys) == 0 {
		return nil
	}

	tx, err := l.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("ledger: beginning the decision_pair migration: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	for _, key := range keys {
		if err := putDecisionPairs(ctx, tx, key); err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("ledger: committing the decision_pair migration: %w", err)
	}

	if _, err := l.DismissVetoedGroups(ctx); err != nil {
		return fmt.Errorf("ledger: dismissing groups that hold a vetoed pair: %w", err)
	}
	return nil
}

// Mutation is one write Custodian made to Stash or the filesystem: what,
// when, from and to. OK is nil while the write is in flight, and true or
// false once the server has answered.
type Mutation struct {
	ID     int64
	RunID  int64
	At     string
	Kind   string
	Target string
	From   string
	To     string
	Note   string
	OK     *bool
}

// AppendMutation records one attempted write and returns its row id. Call it
// BEFORE sending the write, so a crash mid-way still leaves the attempt on
// record, then stamp the outcome with MarkMutation.
func (l *Ledger) AppendMutation(ctx context.Context, m Mutation) (int64, error) {
	at := m.At
	if at == "" {
		at = time.Now().UTC().Format(time.RFC3339)
	}
	res, err := l.db.ExecContext(ctx,
		`INSERT INTO mutation_log(run_id, at, kind, target, from_value, to_value, note, ok)
		 VALUES(?, ?, ?, ?, ?, ?, ?, ?)`,
		nullIfZero(m.RunID), at, m.Kind, m.Target, m.From, m.To, m.Note, nullableBool(m.OK))
	if err != nil {
		return 0, fmt.Errorf("ledger: appending mutation: %w", err)
	}
	id, err := res.LastInsertId()
	if err != nil {
		return 0, fmt.Errorf("ledger: reading new mutation id: %w", err)
	}
	return id, nil
}

// MarkMutation stamps the outcome of the write appended under id. A non-empty
// note is appended to whatever the row already carried, so the reason a write
// failed sits beside what it was trying to do.
func (l *Ledger) MarkMutation(ctx context.Context, id int64, ok bool, note string) error {
	_, err := l.db.ExecContext(ctx,
		`UPDATE mutation_log
		    SET ok = ?,
		        note = CASE WHEN ? = '' THEN note
		                    WHEN note = '' THEN ?
		                    ELSE note || ' — ' || ? END
		  WHERE id = ?`,
		boolToInt(ok), note, note, note, id)
	if err != nil {
		return fmt.Errorf("ledger: marking mutation %d: %w", id, err)
	}
	return nil
}

// Mutations returns the mutation log newest first, capped at limit (0 = all).
func (l *Ledger) Mutations(ctx context.Context, limit int) ([]Mutation, error) {
	query := `SELECT id, run_id, at, kind, target, from_value, to_value, note, ok
	          FROM mutation_log ORDER BY id DESC`
	var args []any
	if limit > 0 {
		query += ` LIMIT ?`
		args = append(args, limit)
	}
	rows, err := l.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("ledger: querying mutation_log: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var out []Mutation
	for rows.Next() {
		var m Mutation
		var runID sql.NullInt64
		var ok sql.NullBool
		if err := rows.Scan(&m.ID, &runID, &m.At, &m.Kind, &m.Target,
			&m.From, &m.To, &m.Note, &ok); err != nil {
			return nil, fmt.Errorf("ledger: scanning mutation_log row: %w", err)
		}
		m.RunID = runID.Int64
		if ok.Valid {
			v := ok.Bool
			m.OK = &v
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

func nullableBool(v *bool) any {
	if v == nil {
		return nil
	}
	return boolToInt(*v)
}

func nullIfZero(v int64) any {
	if v == 0 {
		return nil
	}
	return v
}
