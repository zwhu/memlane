package agents

import (
	"database/sql"
	"errors"
	"net/url"
	"os"
)

func openSessionDB(path string, immutable bool) (*sql.DB, error) {
	flags := "mode=ro&_pragma=query_only(ON)&_pragma=busy_timeout(1000)"
	if immutable {
		flags += "&immutable=1"
	}
	uri := url.URL{Scheme: "file", Path: path, RawQuery: flags}
	return sql.Open("sqlite", uri.String())
}

// ReadHostSessionDB opens a host's SQLite database for a bounded read without
// copying its contents. The callback may run twice if an inactive WAL changes.
func ReadHostSessionDB[T any](path string, read func(*sql.DB) (T, error)) (T, error) {
	var zero T
	query := func(path string, immutable bool) (T, error) {
		db, err := openSessionDB(path, immutable)
		if err != nil {
			return zero, err
		}
		defer db.Close()
		return read(db)
	}
	// An active WAL requires normal SQLite locking to observe committed changes.
	// For a closed WAL database, immutable mode avoids creating sidecars. If a
	// writer wakes during the read, discard its result and reopen in the new mode.
	for range 2 {
		checked, closed, err := sqliteSessionPath(path)
		if err != nil {
			return zero, err
		}
		if !closed {
			return query(checked, false)
		}
		before, err := os.Lstat(checked)
		if err != nil {
			return zero, err
		}
		result, readErr := query(checked, true)
		after, err := os.Lstat(checked)
		if err != nil {
			return zero, err
		}
		active, err := hasSessionSidecars(checked)
		if err != nil {
			return zero, err
		}
		if !active && os.SameFile(before, after) && before.Size() == after.Size() && before.ModTime().Equal(after.ModTime()) {
			return result, readErr
		}
	}
	return zero, errors.New("host state database changed during read")
}
