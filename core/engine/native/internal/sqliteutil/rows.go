package sqliteutil

import (
	"context"
	"database/sql"
)

type Queryer interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}

type RowQueryer interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

func Value[T any](ctx context.Context, db RowQueryer, query string, args ...any) (value T, err error) {
	err = db.QueryRowContext(ctx, query, args...).Scan(&value)
	return
}

func Exec(ctx context.Context, tx *sql.Tx, query string, args ...any) error {
	_, err := tx.ExecContext(ctx, query, args...)
	return err
}

func Query[T any](ctx context.Context, db Queryer, scan func(*sql.Rows) (T, error), query string, args ...any) ([]T, error) {
	rows, err := db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	return CollectRows(rows, scan)
}

func Strings(ctx context.Context, db Queryer, query string, args ...any) ([]string, error) {
	return Query(ctx, db, func(row *sql.Rows) (value string, err error) {
		err = row.Scan(&value)
		return
	}, query, args...)
}

// FinishTx commits after fn succeeds and rolls back on all other exits.
func FinishTx(tx *sql.Tx, fn func(*sql.Tx) error) error {
	defer tx.Rollback()
	if err := fn(tx); err != nil {
		return err
	}
	return tx.Commit()
}

// CollectRows closes rows after collecting the scanned values.
func CollectRows[T any](rows *sql.Rows, scan func(*sql.Rows) (T, error)) ([]T, error) {
	defer rows.Close()
	out := []T{}
	for rows.Next() {
		entry, err := scan(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, entry)
	}
	return out, rows.Err()
}
