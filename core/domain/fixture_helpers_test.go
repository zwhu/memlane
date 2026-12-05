package domain

import (
	"database/sql"
	"errors"
	"github.com/zwhu/memlane/core/domain/legacymigrate"
	"os"
	"reflect"
	"testing"
)

func restoreV27FileReadObjects(t *testing.T, tx *sql.Tx, version int) error {
	t.Helper()
	ddl, err := os.ReadFile("testdata/v27_file_read_objects.sql")
	if err != nil {
		return err
	}
	if err := execSQL(t.Context(), tx, string(ddl)); err != nil {
		return err
	}
	return legacymigrate.PublishVersion(t.Context(), tx, version, NowUTCNS())
}

func retirementSnapshot(t *testing.T, db *sql.DB, query string, args ...any) [][]any {
	t.Helper()
	rows, err := db.QueryContext(t.Context(), query, args...)
	must(t, err)
	defer rows.Close()
	columns, err := rows.Columns()
	must(t, err)
	var snapshot [][]any
	for rows.Next() {
		values := make([]any, len(columns))
		dest := make([]any, len(columns))
		for i := range values {
			dest[i] = &values[i]
		}
		must(t, rows.Scan(dest...))
		snapshot = append(snapshot, values)
	}
	must(t, rows.Err())
	return snapshot
}

func retirementEqual(t *testing.T, before, after [][]any) {
	t.Helper()
	if len(before) != len(after) {
		t.Fatalf("row count changed from %d to %d", len(before), len(after))
	}
	for i := range before {
		if !reflect.DeepEqual(before[i], after[i]) {
			t.Fatalf("row %d changed\nbefore: %v\nafter:  %v", i, before[i], after[i])
		}
	}
}

func retirementExec(t *testing.T, db *sql.DB, query string, args ...any) {
	t.Helper()
	_, err := db.ExecContext(t.Context(), query, args...)
	must(t, err)
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func wantError(t *testing.T, err, want error) {
	t.Helper()
	if !errors.Is(err, want) {
		t.Fatalf("error = %v, want %v", err, want)
	}
}
