// Package legacyupgrade handles the offline native schema conversion used by migrate-v30.
package legacyupgrade

import (
	"context"
	"database/sql"
	_ "embed"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
)

//go:embed schema.sql
var schemaSQL string

//go:embed session_work.sql
var sessionWorkSQL string

const schemaVersion = 8

// Upgrade converts an isolated, stopped v0–v7 database to v8 in one transaction.
// An existing v8 schema is validated and left intact.
func Upgrade(ctx context.Context, path string) (err error) {
	path, err = filepath.Abs(path)
	if err != nil {
		return err
	}
	info, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("legacy native database must be a regular file")
	}
	dsn := (&url.URL{Scheme: "file", Path: path}).String()
	// Schema rewrites disable foreign keys on this private connection. A snapshot
	// can retain WAL mode, so keep the journal size bounded on open.
	db, err := sql.Open("sqlite", dsn+"?mode=rw&_txlock=immediate&_pragma=busy_timeout(5000)&_pragma=foreign_keys(0)&_pragma=journal_size_limit(4194304)")
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, db.Close()) }()
	db.SetMaxOpenConns(1)
	return upgradeSchema(ctx, db)
}

func finishTx(tx *sql.Tx, fn func(*sql.Tx) error) error {
	defer tx.Rollback()
	if err := fn(tx); err != nil {
		return err
	}
	return tx.Commit()
}
func collectRows[T any](rows *sql.Rows, scan func(*sql.Rows) (T, error)) ([]T, error) {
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
