package privatesqlite

import (
	"context"
	"database/sql"
	"errors"
)

type Scanner interface{ Scan(...any) error }

type Reader interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}

type Execer interface {
	ExecContext(context.Context, string, ...any) (sql.Result, error)
}

func Exec(ctx context.Context, db Execer, query string, args ...any) error {
	_, err := db.ExecContext(ctx, query, args...)
	return err
}

func QueryEach(ctx context.Context, db Reader, visit func(Scanner) error, query string, args ...any) error {
	rows, err := db.QueryContext(ctx, query, args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	return visitRows(rows, visit)
}

func visitRows(rows *sql.Rows, visit func(Scanner) error) error {
	for rows.Next() {
		if err := visit(rows); err != nil {
			return err
		}
	}
	return rows.Err()
}

func QueryList[T any](ctx context.Context, db Reader, scan func(Scanner) (T, error), empty []T, query string, args ...any) ([]T, error) {
	rows, err := db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	items := empty
	err = visitRows(rows, func(row Scanner) error {
		item, err := scan(row)
		if err != nil {
			items = nil
			return err
		}
		items = append(items, item)
		return nil
	})
	return items, err
}

func Transact(ctx context.Context, db *sql.DB, options *sql.TxOptions, fn func(tx *sql.Tx) error) (err error) {
	tx, err := db.BeginTx(ctx, options)
	if err != nil {
		return err
	}
	defer func() {
		if rollbackErr := tx.Rollback(); rollbackErr != nil && !errors.Is(rollbackErr, sql.ErrTxDone) {
			err = errors.Join(err, rollbackErr)
		}
	}()
	if err = fn(tx); err != nil {
		return err
	}
	return tx.Commit()
}
