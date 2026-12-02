package agents

import (
	"database/sql"
	"os"
	"path/filepath"
	"testing"
)

func TestReadHostSessionDBReopensWhenClosedWALBecomesActive(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "state_5.sqlite")
	exec := func(db *sql.DB, query string) {
		t.Helper()
		if _, err := db.Exec(query); err != nil {
			t.Fatal(err)
		}
	}
	open := func() *sql.DB {
		t.Helper()
		db, err := sql.Open("sqlite", path)
		if err != nil {
			t.Fatal(err)
		}
		return db
	}
	writer := open()
	exec(writer, "PRAGMA journal_mode=WAL")
	exec(writer, "CREATE TABLE data(value TEXT)")
	exec(writer, "INSERT INTO data VALUES ('before')")
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	// Any path that copies a closed database to a temporary directory must fail.
	t.Setenv("TMPDIR", filepath.Join(dir, "absent"))
	check := func(fn func(*sql.DB) (string, error), want string) {
		t.Helper()
		got, err := ReadHostSessionDB(path, fn)
		if err != nil || got != want {
			t.Fatalf("read %q: %q, %v", want, got, err)
		}
	}
	read := func(db *sql.DB) (string, error) {
		var value string
		err := db.QueryRow("SELECT value FROM data").Scan(&value)
		return value, err
	}
	check(read, "before")
	for _, suffix := range []string{"-wal", "-shm"} {
		if _, err := os.Stat(path + suffix); !os.IsNotExist(err) {
			t.Fatalf("closed read left %s", suffix)
		}
	}
	calls := 0
	check(func(db *sql.DB) (string, error) {
		v, err := read(db)
		calls++
		if calls == 1 {
			writer = open()
			t.Cleanup(func() { writer.Close() })
			exec(writer, "UPDATE data SET value='after'")
		}
		return v, err
	}, "after")
	if calls != 2 {
		t.Fatalf("read callbacks %d", calls)
	}
	check(read, "after")
}
