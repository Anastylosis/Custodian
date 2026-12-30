package ledger

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
)

// Scratch returns a copy of the ledger at path that lives in memory only: for
// a preview, which runs the same code as the real thing and must leave the
// ledger as it is. Like OpenNoUpgrade it refuses a ledger at an older schema.
func Scratch(ctx context.Context, path string) (*Ledger, error) {
	src, err := OpenNoUpgrade(path)
	if err != nil {
		return nil, err
	}
	defer func() { _ = src.Close() }()
	image, err := src.image(ctx)
	if err != nil {
		return nil, fmt.Errorf("ledger: copying %s: %w", path, err)
	}

	db, err := sql.Open("sqlite", ":memory:?_pragma=foreign_keys(on)")
	if err != nil {
		return nil, fmt.Errorf("ledger: opening a copy: %w", err)
	}
	// The copy is the connection: a second one would be another, empty database.
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)
	db.SetConnMaxLifetime(0)
	db.SetConnMaxIdleTime(0)
	l := &Ledger{db: db}
	if err := l.load(ctx, image); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("ledger: filling a copy of %s: %w", path, err)
	}
	return l, nil
}

func (l *Ledger) image(ctx context.Context) ([]byte, error) {
	var image []byte
	err := l.raw(ctx, func(c any) error {
		s, ok := c.(interface{ Serialize() ([]byte, error) })
		if !ok {
			return errors.New("the sqlite driver cannot copy a database")
		}
		var err error
		image, err = s.Serialize()
		return err
	})
	if err == nil && len(image) < 100 {
		err = errors.New("it is empty")
	}
	return image, err
}

func (l *Ledger) load(ctx context.Context, image []byte) error {
	// The header's read and write version: 2 asks for a write-ahead log, which
	// a database in memory cannot have.
	image[18], image[19] = 1, 1
	if err := l.raw(ctx, func(c any) error {
		d, ok := c.(interface{ Deserialize([]byte) error })
		if !ok {
			return errors.New("the sqlite driver cannot copy a database")
		}
		return d.Deserialize(image)
	}); err != nil {
		return err
	}
	var n int
	return l.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM schema_version`).Scan(&n)
}

func (l *Ledger) raw(ctx context.Context, f func(any) error) error {
	c, err := l.db.Conn(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = c.Close() }()
	return c.Raw(f)
}
