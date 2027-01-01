package ledger

import (
	"context"
	"fmt"
)

// BoxAnswer is what a stash-box said about something of the library linked to
// it: Kind is video, performer, studio or tag.
type BoxAnswer struct {
	Kind, ID, Endpoint, EntryID string
	Found                       bool
	Answer, AskedAt             string
	// Base is the part of an earlier answer the library was made to agree
	// with, "" before the first time.
	Base string
}

// PutAnswers stores answers in place of the earlier ones. The base stays as
// long as the link is the same.
func (l *Ledger) PutAnswers(ctx context.Context, answers []BoxAnswer) error {
	return l.eachAnswer(ctx, answers, `INSERT INTO refresh(kind, item_id, endpoint, entry_id, found, answer, asked_at)
		VALUES(?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(kind, item_id, endpoint) DO UPDATE SET
		  base = CASE WHEN entry_id = excluded.entry_id THEN base ELSE '' END,
		  entry_id = excluded.entry_id, found = excluded.found, answer = excluded.answer, asked_at = excluded.asked_at`,
		func(a BoxAnswer) []any {
			if a.AskedAt == "" {
				a.AskedAt = now()
			}
			return []any{a.Kind, a.ID, a.Endpoint, a.EntryID, a.Found, a.Answer, a.AskedAt}
		})
}

// PutBases stores what the library now agrees with.
func (l *Ledger) PutBases(ctx context.Context, answers []BoxAnswer) error {
	return l.eachAnswer(ctx, answers, `UPDATE refresh SET base = ? WHERE kind = ? AND item_id = ? AND endpoint = ? AND entry_id = ?`,
		func(a BoxAnswer) []any { return []any{a.Base, a.Kind, a.ID, a.Endpoint, a.EntryID} })
}

func (l *Ledger) eachAnswer(ctx context.Context, answers []BoxAnswer, query string, args func(BoxAnswer) []any) error {
	if len(answers) == 0 {
		return nil
	}
	tx, err := l.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("ledger: storing answers: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	for _, a := range answers {
		if _, err := tx.ExecContext(ctx, query, args(a)...); err != nil {
			return fmt.Errorf("ledger: storing the answer for %s %s: %w", a.Kind, a.ID, err)
		}
	}
	return tx.Commit()
}

// Answers returns everything the stash-boxes said.
func (l *Ledger) Answers(ctx context.Context) ([]BoxAnswer, error) {
	rows, err := l.db.QueryContext(ctx, `SELECT kind, item_id, endpoint, entry_id, found, answer, asked_at, base FROM refresh`)
	if err != nil {
		return nil, fmt.Errorf("ledger: reading answers: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var out []BoxAnswer
	for rows.Next() {
		var a BoxAnswer
		if err := rows.Scan(&a.Kind, &a.ID, &a.Endpoint, &a.EntryID, &a.Found, &a.Answer, &a.AskedAt, &a.Base); err != nil {
			return nil, fmt.Errorf("ledger: reading an answer: %w", err)
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

// NameMutation sets what a logged write was about, for one that made it.
func (l *Ledger) NameMutation(ctx context.Context, id int64, target string) error {
	if _, err := l.db.ExecContext(ctx, `UPDATE mutation_log SET target = ? WHERE id = ?`, target, id); err != nil {
		return fmt.Errorf("ledger: naming mutation %d: %w", id, err)
	}
	return nil
}
