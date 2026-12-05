package domain

import (
	"crypto/sha256"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

const retireFileReadCount = 2180

func restoreV27FileReadObjects(t *testing.T, tx *sql.Tx, version int) error {
	t.Helper()
	ddl, err := os.ReadFile("testdata/v27_file_read_objects.sql")
	if err != nil {
		return err
	}
	if err := execSQL(t.Context(), tx, string(ddl)); err != nil {
		return err
	}
	return publishStoreVersion(t.Context(), tx, version, NowUTCNS())
}

func retirementStore(t *testing.T, path string) *Store {
	t.Helper()
	s, err := OpenStore(path)
	must(t, err)
	t.Cleanup(func() { must(t, s.Close()) })
	return s
}

func retirementVersion(t *testing.T, db *sql.DB, want int) {
	t.Helper()
	version, published, err := inspectStoreVersion(t.Context(), db)
	must(t, err)
	if !published || version != want {
		t.Fatalf("version=%d, published=%t, want published v%d", version, published, want)
	}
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

func TestRetireFileReadsFreshAndHistoricalUpgrades(t *testing.T) {
	ctx := t.Context()
	fresh := retirementStore(t, filepath.Join(t.TempDir(), "fresh.sqlite3"))
	retirementVersion(t, fresh.db, SchemaVersion)
	retirementEqual(t, [][]any{{"catalog"}, {"conversation"}, {"operations"}, {"registry"}},
		retirementSnapshot(t, fresh.db, `SELECT name FROM sqlite_schema WHERE type='table' ORDER BY name`))
	retirementEqual(t, [][]any{{"archive_session_delete"}, {"archive_session_gain"}, {"archive_session_insert"}, {"archive_session_repair"}},
		retirementSnapshot(t, fresh.db, `SELECT name FROM sqlite_schema WHERE type='trigger' ORDER BY name`))

	const layout = `SELECT type,name,tbl_name,sql FROM sqlite_schema ORDER BY type,name`
	want := retirementSnapshot(t, fresh.db, layout)
	for _, version := range []int{25, 26, 27, 28} {
		t.Run(fmt.Sprint(version), func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "historical.sqlite3")
			s := retirementStore(t, path)
			must(t, s.WithTx(t.Context(), func(tx *sql.Tx) error {
				if version >= 27 {
					return restoreV27FileReadObjects(t, tx, version)
				}
				// Restore the physical v25 conversation, then apply the historical
				// scheduler migration only when preparing v26.
				if err := migrateArchiveSessions(ctx, tx); err != nil {
					return err
				}
				if version == 26 {
					if err := migrateSessionSchedulerColumns(ctx, tx); err != nil {
						return err
					}
				}
				return publishStoreVersion(ctx, tx, version, NowUTCNS())
			}))
			retirementVersion(t, s.db, version)
			must(t, s.Close())

			upgraded := retirementStore(t, path)
			retirementVersion(t, upgraded.db, SchemaVersion)
			retirementEqual(t, want, retirementSnapshot(t, upgraded.db, layout))
		})
	}
}

const retirementReadPayload = `{"content":{"tool_name":"Read","status":"success","result":"original contents"}}`

func seedRetirementV28(t *testing.T) *Store {
	t.Helper()
	s := retirementStore(t, filepath.Join(t.TempDir(), "v28.sqlite3"))
	ctx := t.Context()
	must(t, s.UpsertProject(ctx, Project{ID: "p", Name: "Project", DatasetID: "ds"}))
	must(t, s.WithTx(ctx, func(tx *sql.Tx) error { return restoreV27FileReadObjects(t, tx, 28) }))
	retirementExec(t, s.db, `
		INSERT INTO conversation(message_row_id,record_kind,id,project_id,dataset_id,session_id,agent_id,user_id,
			kind,archive_state,archive_title,event_at,payload_json,entry_id,status)
		VALUES (1,'message','read','p','ds','shared','agent-a','user-a','capture_trace','available','','2026-12-01T01:00:00Z',?,'entry-read','succeeded'),
		       (2,'message','qa','p','ds','shared','agent-b','user-b','capture_qa','available','A title','2026-12-01T02:00:00Z','{"content":{"question":"A title","answer":"An answer"}}','entry-qa','succeeded'),
		       (3,'message','deleted','p','ds','erased','agent-b','user-b','capture_qa','deleted','','2026-12-01T03:00:00Z','{}','','succeeded');
		INSERT INTO conversation(record_kind,dataset_id,project_id,agent_id,user_id,session_id,filter_id,rule)
		VALUES ('session','ds','p','agent-a','user-a','shared',NULL,''),
		       ('filter','ds','p','agent-b','user-b','shared','filter-1','private_path');
		INSERT INTO catalog(record_kind,dataset_id,project_id,doc_id,kind,visible)
		VALUES ('document','ds','p','doc','knowledge',1);
		INSERT INTO operations(kind,operation_id,op_status,event_at,created_at,updated_at)
		VALUES ('discovered_workspace','/tmp/v29-retirement-fixture','pending','2026-12-01','2026-12-01','2026-12-01');
	`, retirementReadPayload)

	// This receipt/task would be modified if v28's backfill ran a second time.
	taskID := fmt.Sprintf("%x", sha256.Sum256([]byte(`["mcp","agent-a","ds","kept-task"]`)))
	retirementExec(t, s.db, `
		INSERT INTO conversation(record_kind,id,project_id,dataset_id,session_id,agent_id,user_id,kind,capture_key,
			receipt_status,payload_sha256,status,payload_json)
		VALUES ('message',?,'p','ds','draft','agent-a','user-a','capture_qa','kept-task',
			'pending','original-digest','pending','{"content":{"question":"Queued task","answer":"Pending"}}');
	`, taskID)
	retirementExec(t, s.db, `
		WITH RECURSIVE seq(n) AS (VALUES(1) UNION ALL SELECT n+1 FROM seq WHERE n<?)
		INSERT INTO conversation(record_kind,dataset_id,project_id,session_id,agent_id,user_id,source_message_row_id,file_rel_path,event_at)
		SELECT 'file_read','ds','p','shared','agent-a','user-a',1,printf('src/file-%04d.go',n),'2026-12-01T01:00:00Z' FROM seq
	`, retireFileReadCount)
	retirementVersion(t, s.db, 28)
	return s
}

func TestRetireFileReadsV28PreservesEveryOtherRow(t *testing.T) {
	s := seedRetirementV28(t)
	count := `SELECT count(*) FROM conversation WHERE record_kind='file_read'`
	retirementEqual(t, [][]any{{int64(retireFileReadCount)}}, retirementSnapshot(t, s.db, count))
	retirementEqual(t, [][]any{{int64(2)}}, retirementSnapshot(t, s.db,
		`SELECT count(*) FROM conversation WHERE record_kind='archive_session' AND message_row_id<0`))

	queries := []string{
		`SELECT * FROM conversation WHERE record_kind<>'file_read' ORDER BY message_row_id`,
		`SELECT * FROM catalog ORDER BY rid`,
		`SELECT * FROM operations ORDER BY rid`,
		`SELECT * FROM registry WHERE record_kind<>'global' ORDER BY rid`,
		`SELECT sql,rootpage FROM sqlite_schema WHERE name='conversation' AND type='table'`,
	}
	snapshots := make([][][]any, len(queries))
	for i, query := range queries {
		snapshots[i] = retirementSnapshot(t, s.db, query)
	}
	global := retirementSnapshot(t, s.db, `SELECT * FROM registry WHERE record_kind='global'`)
	oldMarker, err := readStoreVersionMarker(t.Context(), s.db)
	must(t, err)
	must(t, s.Close())

	upgraded := retirementStore(t, s.Path())
	db := upgraded.db
	retirementVersion(t, db, SchemaVersion)
	retirementEqual(t, [][]any{{int64(0)}}, retirementSnapshot(t, db, count))
	for i, query := range queries {
		t.Run(query, func(t *testing.T) {
			retirementEqual(t, snapshots[i], retirementSnapshot(t, db, query))
		})
	}
	marker, err := readStoreVersionMarker(t.Context(), db)
	must(t, err)
	if marker.updatedAt <= oldMarker.updatedAt {
		t.Fatalf("schema publication time did not advance: %s -> %s", oldMarker.updatedAt, marker.updatedAt)
	}
	var timestampColumn int
	must(t, db.QueryRow(`SELECT cid FROM pragma_table_xinfo('registry') WHERE name='schema_updated_at'`).Scan(&timestampColumn))
	global[0][timestampColumn] = marker.updatedAt
	retirementEqual(t, global, retirementSnapshot(t, db, `SELECT * FROM registry WHERE record_kind='global'`))

	retirementEqual(t, [][]any{{int64(1), retirementReadPayload}}, retirementSnapshot(t, db,
		`SELECT message_row_id,payload_json FROM capture_messages WHERE entry_id=? AND entry_id<>'' AND archive_state='available'`, "entry-read"))
	retirementEqual(t, [][]any{{"ok"}}, retirementSnapshot(t, db, `PRAGMA integrity_check`))
	retirementEqual(t, nil, retirementSnapshot(t, db, `PRAGMA foreign_key_check`))
	plan := retirementSnapshot(t, db, `EXPLAIN QUERY PLAN SELECT message_row_id FROM capture_messages WHERE entry_id=? AND entry_id<>''`, "entry-read")
	if !strings.Contains(fmt.Sprint(plan), "idx_capture_messages_entry_id") {
		t.Fatalf("entry lookup plan = %v", plan)
	}

	// Insert into a new scope, gain a second available message, update the
	// title to force a repair, then delete both messages and their summary.
	summary := `SELECT archive_message_count,msg_count,tool_calls,archive_title FROM conversation
		WHERE record_kind='archive_session' AND session_id='live' AND message_row_id<0`
	retirementExec(t, db, `
		INSERT INTO conversation(record_kind,id,dataset_id,agent_id,user_id,session_id,kind,archive_state,archive_title)
		VALUES ('message','live-qa','ds','agent-a','user-a','live','capture_qa','available','First title'),
		       ('message','live-trace','ds','agent-a','user-a','live','capture_trace','','')
	`)
	retirementEqual(t, [][]any{{int64(1), int64(1), int64(0), "First title"}}, retirementSnapshot(t, db, summary))
	retirementExec(t, db, `UPDATE conversation SET archive_state='available' WHERE id='live-trace'`)
	retirementEqual(t, [][]any{{int64(2), int64(1), int64(1), "First title"}}, retirementSnapshot(t, db, summary))
	retirementExec(t, db, `UPDATE conversation SET archive_title='Repaired title' WHERE id='live-qa'`)
	retirementEqual(t, [][]any{{int64(2), int64(1), int64(1), "Repaired title"}}, retirementSnapshot(t, db, summary))
	retirementExec(t, db, `DELETE FROM conversation WHERE id IN ('live-qa','live-trace')`)
	retirementEqual(t, nil, retirementSnapshot(t, db, summary))
}

func TestRetireFileReadsRollback(t *testing.T) {
	for _, tc := range []struct{ name, trigger string }{
		{"after-delete", `CREATE TRIGGER retire_test_fault AFTER DELETE ON conversation
			WHEN OLD.record_kind='file_read'
				AND NOT EXISTS(SELECT 1 FROM conversation WHERE record_kind='file_read')
				AND NOT EXISTS(SELECT 1 FROM sqlite_schema WHERE name='file_read_index')
			BEGIN SELECT RAISE(FAIL,'retire test injection'); END;`},
		{"before-publish", `CREATE TRIGGER retire_test_fault BEFORE UPDATE OF schema_updated_at ON registry
			WHEN OLD.record_kind='global' AND NOT EXISTS(SELECT 1 FROM conversation WHERE record_kind='file_read')
				AND NOT EXISTS(SELECT 1 FROM sqlite_schema WHERE name='file_read_index' OR name GLOB 'idx_file_read_*')
			BEGIN SELECT RAISE(FAIL,'retire test injection'); END;`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := seedRetirementV28(t)
			retirementExec(t, s.db, tc.trigger)
			const rows = `SELECT * FROM conversation ORDER BY message_row_id`
			const objects = `SELECT type,name,sql,rootpage FROM sqlite_schema ORDER BY type,name`
			before := retirementSnapshot(t, s.db, rows)
			oldObjects := retirementSnapshot(t, s.db, objects)
			oldMarker := retirementSnapshot(t, s.db, `SELECT * FROM schema_meta`)
			if opened, err := OpenStore(s.Path()); err == nil {
				must(t, opened.Close())
				t.Fatal("upgrade succeeded despite the injected failure")
			} else if !strings.Contains(err.Error(), "retire test injection") {
				t.Fatalf("unexpected upgrade error: %v", err)
			}
			retirementVersion(t, s.db, 28)
			retirementEqual(t, before, retirementSnapshot(t, s.db, rows))
			retirementEqual(t, oldObjects, retirementSnapshot(t, s.db, objects))
			retirementEqual(t, oldMarker, retirementSnapshot(t, s.db, `SELECT * FROM schema_meta`))
		})
	}
}

func TestRetireFileReadsConcurrentOpenAndIdempotentReopen(t *testing.T) {
	s := seedRetirementV28(t)
	must(t, s.Close())
	const openers = 8
	start := make(chan struct{})
	results := make(chan error, openers)
	for range openers {
		go func() {
			<-start
			opened, err := OpenStore(s.Path())
			if err == nil {
				version, readErr := opened.SchemaVersion()
				err = errors.Join(readErr, opened.Close())
				if err == nil && version != SchemaVersion {
					err = fmt.Errorf("opened version %d", version)
				}
			}
			results <- err
		}()
	}
	close(start)
	for range openers {
		if err := <-results; err != nil {
			t.Error(err)
		}
	}
	if t.Failed() {
		return
	}

	upgraded := retirementStore(t, s.Path())
	retirementVersion(t, upgraded.db, SchemaVersion)
	retirementEqual(t, [][]any{{int64(0)}}, retirementSnapshot(t, upgraded.db,
		`SELECT count(*) FROM conversation WHERE record_kind='file_read'`))
	retirementExec(t, upgraded.db, `CREATE TRIGGER retire_test_no_republish BEFORE UPDATE OF schema_updated_at ON registry
		WHEN OLD.record_kind='global' BEGIN SELECT RAISE(ABORT,'unexpected republication'); END;`)
	marker := retirementSnapshot(t, upgraded.db, `SELECT * FROM schema_meta`)
	schemaCookie := retirementSnapshot(t, upgraded.db, `PRAGMA schema_version`)
	dataVersion := retirementSnapshot(t, upgraded.db, `PRAGMA data_version`)
	reopened := retirementStore(t, s.Path())
	retirementVersion(t, reopened.db, SchemaVersion)
	retirementEqual(t, marker, retirementSnapshot(t, reopened.db, `SELECT * FROM schema_meta`))
	retirementEqual(t, schemaCookie, retirementSnapshot(t, reopened.db, `PRAGMA schema_version`))
	retirementEqual(t, dataVersion, retirementSnapshot(t, upgraded.db, `PRAGMA data_version`))
}

func TestRetireFileReadsRejectsIncompatibleStores(t *testing.T) {
	for _, tc := range []struct {
		name, sql, wantError string
		old                  bool
	}{
		{"future", fmt.Sprintf("PRAGMA user_version=%d", SchemaVersion+1), "exceeds supported version", false},
		{"missing-v28-view", "DROP VIEW file_read_index", "file read index objects missing", true},
		{"unexpected-v29-view", "CREATE VIEW file_read_index AS SELECT 1", "retired file read objects", false},
		{"unexpected-v29-index", "CREATE INDEX idx_file_read_by_path ON conversation(file_rel_path)", "retired file read objects", false},
		{"missing-v29-entry-index", "DROP INDEX idx_capture_messages_entry_id", "archive entry index missing", false},
		{"wrong-v29-entry-table", "DROP INDEX idx_capture_messages_entry_id; CREATE INDEX idx_capture_messages_entry_id ON operations(kind)", "archive entry index missing", false},
		{"mismatched-markers", "PRAGMA user_version=27", "disagrees with schema_meta version", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var s *Store
			if tc.old {
				s = seedRetirementV28(t)
			} else {
				s = retirementStore(t, filepath.Join(t.TempDir(), "v29.sqlite3"))
			}
			retirementExec(t, s.db, tc.sql)
			version := retirementSnapshot(t, s.db, `PRAGMA user_version`)
			marker := retirementSnapshot(t, s.db, `SELECT * FROM schema_meta`)
			rows := retirementSnapshot(t, s.db, `SELECT * FROM conversation ORDER BY message_row_id`)
			opened, err := OpenStore(s.Path())
			if opened != nil {
				must(t, opened.Close())
			}
			if !errors.Is(err, ErrConflict) || !strings.Contains(err.Error(), tc.wantError) {
				t.Fatalf("OpenStore error = %v, want conflict containing %q", err, tc.wantError)
			}
			retirementEqual(t, version, retirementSnapshot(t, s.db, `PRAGMA user_version`))
			retirementEqual(t, marker, retirementSnapshot(t, s.db, `SELECT * FROM schema_meta`))
			retirementEqual(t, rows, retirementSnapshot(t, s.db, `SELECT * FROM conversation ORDER BY message_row_id`))
		})
	}
}
