package domain

import (
	"bytes"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestStoreVersionUsesFourPhysicalTablesAndTrustedLegacyView(t *testing.T) {
	ctx := t.Context()
	path, legacy := openV21GlobalFixture(t)
	must(t, legacy.Close())

	store, err := OpenStore(path)
	must(t, err)
	defer store.Close()
	var tables, markerType string
	must(t, store.DB().QueryRow(`SELECT group_concat(name,',') FROM (
		SELECT name FROM sqlite_schema WHERE type='table' AND name NOT LIKE 'sqlite_%' ORDER BY name)`).Scan(&tables))
	must(t, store.DB().QueryRow(`SELECT type FROM sqlite_schema WHERE name='schema_meta'`).Scan(&markerType))
	if tables != "catalog,conversation,operations,registry" || markerType != "view" {
		t.Fatalf("business tables=%s schema_meta type=%s", tables, markerType)
	}
	// An older binary issues this DDL before loading its version marker.
	must(t, execSQL(ctx, store.DB(), "PRAGMA trusted_schema=OFF;"+schemaMetaDDL))
	var version, compatibility int
	var created, updated, storedUpdated string
	version, err = store.SchemaVersion()
	must(t, err)
	must(t, store.DB().QueryRow(`SELECT schema_version,created_at,updated_at,(SELECT schema_updated_at FROM registry WHERE record_kind='global')
		FROM schema_meta WHERE singleton=1`).Scan(&compatibility, &created, &updated, &storedUpdated))
	if version != SchemaVersion || compatibility != version || created != "original-created" ||
		updated == "" || updated == "previous-update" || updated != storedUpdated {
		t.Fatalf("inconsistent metadata version=%d legacy=%d created=%q updated=%q stored=%q", version, compatibility, created, updated, storedUpdated)
	}
	if _, err := store.DB().Exec(`UPDATE schema_meta SET schema_version=1`); err == nil {
		t.Fatal("legacy metadata view accepted a write")
	}
}

func TestStoreVersionRejectsMarkerMismatchesWithoutChangingTheDatabase(t *testing.T) {
	for _, tc := range []struct {
		name, sql, message string
	}{
		{
			name:    "adjusted compatibility constant",
			sql:     `DROP VIEW schema_meta; CREATE VIEW schema_meta AS SELECT 1 singleton,22 schema_version,'' created_at,'' updated_at;`,
			message: fmt.Sprintf("user_version %d disagrees with schema_meta version 22", SchemaVersion),
		},
		{
			name:    "missing compatibility view",
			sql:     `DROP VIEW schema_meta;`,
			message: fmt.Sprintf("user_version %d has incompatible schema_meta marker", SchemaVersion),
		},
		{
			name:    "compatibility view disagrees with real global times",
			sql:     fmt.Sprintf(`DROP VIEW schema_meta; CREATE VIEW schema_meta AS SELECT 1 singleton,%d schema_version,'false' created_at,'false' updated_at;`, SchemaVersion),
			message: "schema_meta disagrees with global schema metadata",
		},
		{
			name:    "unexpected fifth table",
			sql:     `CREATE TABLE unrelated(value TEXT);`,
			message: "published store has incompatible business tables",
		},
		{
			name:    "missing archive maintenance trigger",
			sql:     `DROP TRIGGER archive_session_repair;`,
			message: "published archive session indexes or triggers missing",
		},
		{
			name:    "missing archive tombstone lookup",
			sql:     `DROP INDEX idx_capture_messages_deleted_session;`,
			message: "published archive session indexes or triggers missing",
		},
		{
			name:    "reset pragma",
			sql:     `PRAGMA user_version=0;`,
			message: "schema_meta view requires a published user_version",
		},
		{
			name:    "future pragma wins before any compatibility lookup",
			sql:     fmt.Sprintf(`PRAGMA user_version=%d; DROP VIEW schema_meta;`, SchemaVersion+1),
			message: fmt.Sprintf("schema version %d exceeds supported version %d", SchemaVersion+1, SchemaVersion),
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "mismatch.sqlite3")
			store, err := OpenStore(path)
			must(t, err)
			must(t, execSQL(t.Context(), store.DB(), tc.sql))
			must(t, store.Close())
			before, err := os.ReadFile(path)
			must(t, err)
			_, err = OpenStore(path)
			if !errors.Is(err, ErrConflict) || !strings.Contains(err.Error(), tc.message) {
				t.Fatalf("mismatched version returned %v", err)
			}
			after, err := os.ReadFile(path)
			must(t, err)
			if !bytes.Equal(before, after) {
				t.Fatal("rejected open changed the database")
			}
		})
	}
}

func TestStoreVersionCommitsAndRollsBackBothMarkersTogether(t *testing.T) {
	ctx := t.Context()
	store := newTestStore(t)
	interrupted := errors.New("simulated upgrade interrupted")
	const publishedAt = "next-schema-time"
	future := SchemaVersion + 1
	err := store.WithTx(ctx, func(tx *sql.Tx) error {
		if err := publishStoreVersion(ctx, tx, future, publishedAt); err != nil {
			return err
		}
		return interrupted
	})
	if !errors.Is(err, interrupted) {
		t.Fatal(err)
	}
	check := func(want int) {
		t.Helper()
		var compatibility int
		var updated string
		pragma, err := store.SchemaVersion()
		must(t, err)
		must(t, store.DB().QueryRow("SELECT schema_version,updated_at FROM schema_meta WHERE singleton=1").Scan(&compatibility, &updated))
		if pragma != want || compatibility != want || (updated == publishedAt) != (want == future) {
			t.Fatalf("want %d got pragma=%d legacy=%d updated=%s", want, pragma, compatibility, updated)
		}
	}
	check(SchemaVersion)
	must(t, store.WithTx(ctx, func(tx *sql.Tx) error {
		return publishStoreVersion(ctx, tx, future, publishedAt)
	}))
	must(t, execSQL(ctx, store.DB(), "PRAGMA trusted_schema=OFF;"+schemaMetaDDL))
	check(future)
	_, published, err := inspectStoreVersion(ctx, store.DB())
	if !published || !errors.Is(err, ErrConflict) || !strings.Contains(err.Error(), fmt.Sprintf("schema version %d", future)) {
		t.Fatalf("current reader accepted a future atomic publication: published=%v err=%v", published, err)
	}
}

func TestStoreRejectsInvalidMetadataWithoutWriting(t *testing.T) {
	for _, tc := range []struct{ name, ddl string }{
		{"unrelated schema", "CREATE TABLE unrelated(value TEXT);"},
		{"empty legacy marker", schemaMetaDDL},
		{"multiple legacy markers", "CREATE TABLE schema_meta(singleton, schema_version, created_at, updated_at); INSERT INTO schema_meta VALUES(1,22,'c','u'),(2,22,'c','u');"},
		{"invalid legacy marker", schemaMetaDDL + "INSERT INTO schema_meta VALUES(1,0,'c','u');"},
		{"future delete-mode file", fmt.Sprintf("PRAGMA user_version=%d; CREATE TABLE future(value TEXT);", SchemaVersion+1)},
		{"forged published compatibility view without business tables", "PRAGMA user_version=23; CREATE VIEW schema_meta AS SELECT 1 singleton,23 schema_version;"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "invalid.sqlite3")
			db, err := openMigrationSQLite(path, "rwc")
			must(t, err)
			must(t, execSQL(t.Context(), db, tc.ddl))
			must(t, db.Close())
			before, err := os.ReadFile(path)
			must(t, err)
			if store, err := OpenStore(path); !errors.Is(err, ErrConflict) {
				if store != nil {
					store.Close()
				}
				t.Errorf("OpenStore returned %v", err)
			}
			info, err := os.Stat(path)
			must(t, err)
			if err := checkMigratedTarget(path, info); !errors.Is(err, ErrConflict) {
				t.Errorf("legacy target check returned %v", err)
			}
			after, err := os.ReadFile(path)
			must(t, err)
			var mode string
			must(t, openReadOnlyTestDB(t, path).QueryRow("PRAGMA journal_mode").Scan(&mode))
			if !bytes.Equal(before, after) || mode != "delete" {
				t.Errorf("rejected open changed bytes or journal mode (mode=%s)", mode)
			}
		})
	}
}

func TestConcurrentOpenStorePublishesOnce(t *testing.T) {
	for _, name := range []string{"empty", "legacy"} {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "concurrent.sqlite3")
			if name == "legacy" {
				legacyPath, db := openV21GlobalFixture(t)
				must(t, db.Close())
				path = legacyPath
				// The existing-target check must observe one consistent version
				// even while another connection is publishing the upgrade.
				info, err := os.Stat(path)
				must(t, err)
				targetChecks := make(chan error, 16)
				for range cap(targetChecks) {
					go func() { targetChecks <- checkMigratedTarget(path, info) }()
				}
				defer func() {
					for range cap(targetChecks) {
						if err := <-targetChecks; err != nil {
							t.Error(err)
						}
					}
				}()
			}
			const attempts = 16
			start := make(chan struct{})
			type outcome struct {
				updated string
				err     error
			}
			outcomes := make(chan outcome, attempts)
			for range attempts {
				go func() {
					<-start
					store, err := OpenStore(path)
					if err != nil {
						outcomes <- outcome{err: err}
						return
					}
					var updated string
					err = store.DB().QueryRow("SELECT updated_at FROM schema_meta").Scan(&updated)
					outcomes <- outcome{updated, errors.Join(err, store.Close())}
				}()
			}
			close(start)
			var first string
			for range attempts {
				got := <-outcomes
				if got.err != nil {
					t.Error(got.err)
					continue
				}
				if first == "" {
					first = got.updated
				}
				if got.updated == "" || got.updated != first {
					t.Errorf("inconsistent publication timestamp %q vs %q", got.updated, first)
				}
			}
		})
	}
}

func TestStorePreflightsHotRollbackJournalWithoutWriting(t *testing.T) {
	for _, version := range []int{SchemaVersion, SchemaVersion + 1} {
		t.Run(fmt.Sprint(version), func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "hot.sqlite3")
			store, err := OpenStore(path)
			must(t, err)
			var published string
			must(t, store.DB().QueryRow("SELECT updated_at FROM schema_meta").Scan(&published))
			must(t, store.Close())
			db, err := openMigrationSQLite(path, "rw")
			must(t, err)
			must(t, execSQL(t.Context(), db, fmt.Sprintf("PRAGMA journal_mode=DELETE; PRAGMA user_version=%d;", version)))
			must(t, db.Close())

			cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestLeaveHotStoreJournal$")
			cmd.Env = append(os.Environ(), "MEMLANE_TEST_HOT_STORE="+path)
			if output, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("prepare a crashed SQLite writer: %v %s", err, output)
			}
			journal := path + "-journal"
			before, err := os.ReadFile(path)
			must(t, err)
			beforeJournal, err := os.ReadFile(journal)
			must(t, err)
			if len(beforeJournal) < 512 || bytes.Equal(beforeJournal[:8], make([]byte, 8)) {
				t.Fatal("crashed writer did not leave a hot rollback journal")
			}
			info, err := os.Stat(path)
			must(t, err)
			targetErr := checkMigratedTarget(path, info)
			after, err := os.ReadFile(path)
			must(t, err)
			afterJournal, err := os.ReadFile(journal)
			must(t, err)
			if !bytes.Equal(before, after) || !bytes.Equal(beforeJournal, afterJournal) {
				t.Fatal("read-only target check changed original database or journal")
			}
			store, openErr := OpenStore(path)
			if version > SchemaVersion {
				if !errors.Is(targetErr, ErrConflict) || !errors.Is(openErr, ErrConflict) ||
					!strings.Contains(openErr.Error(), fmt.Sprintf("schema version %d exceeds supported version %d", SchemaVersion+1, SchemaVersion)) {
					t.Fatalf("future target: %v; open: %v", targetErr, openErr)
				}
				after, err = os.ReadFile(path)
				must(t, err)
				afterJournal, err = os.ReadFile(journal)
				must(t, err)
				if !bytes.Equal(before, after) || !bytes.Equal(beforeJournal, afterJournal) {
					t.Fatal("rejected open changed original database or journal")
				}
				return
			}
			must(t, targetErr)
			must(t, openErr)
			defer store.Close()
			var updated string
			var uncommitted int
			must(t, store.DB().QueryRow("SELECT updated_at FROM schema_meta").Scan(&updated))
			must(t, store.DB().QueryRow("SELECT count(*) FROM operations").Scan(&uncommitted))
			if updated != published || uncommitted != 0 {
				t.Fatalf("failed native rollback: updated_at=%q, uncommitted rows=%d", updated, uncommitted)
			}
		})
	}
}

func TestLeaveHotStoreJournal(t *testing.T) {
	path := os.Getenv("MEMLANE_TEST_HOT_STORE")
	if path == "" {
		t.Skip("crashed SQLite writer subprocess")
	}
	db, err := openMigrationSQLite(path, "rw")
	must(t, err)
	must(t, execSQL(t.Context(), db, `PRAGMA cache_size=8; PRAGMA cache_spill=ON;
		BEGIN IMMEDIATE;
		UPDATE registry SET schema_updated_at='uncommitted' WHERE record_kind='global';
		WITH RECURSIVE rows(i) AS (VALUES(1) UNION ALL SELECT i+1 FROM rows WHERE i<150)
		INSERT INTO operations(kind,namespace,operation_id,op_status,payload_json)
		SELECT 'model_receipt','generation','crash-'||i,'legacy_other',json_quote(hex(randomblob(5000))) FROM rows;`))
	os.Exit(0) // Leave the SQLite connection, write transaction, and journal unclosed.
}
