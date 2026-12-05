package legacymigrate

import (
	"bytes"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"modernc.org/sqlite"
	sqlite3 "modernc.org/sqlite/lib"
)

func TestRepairPublishedWorkspaceNullStatus(t *testing.T) {
	ctx := t.Context()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	const (
		legacyPath = "/tmp/null-status"
		stamp      = "2026-12-02T00:01:00Z"
		payload    = `{"name":"legacy-null","agent_kind":"codex","seen_count":3,"last_session_id":"sess-null"}`
	)
	path := filepath.Join(t.TempDir(), "memlane.sqlite3")
	db, err := OpenV29ForTest(path)
	must(err)
	defer db.Close()

	oldDDL := strings.Replace(operationsDiscoveredWorkspaceDDL, discoveredWorkspaceStatusCheck,
		"op_status IN ('pending','linked','dismissed')", 1)
	must(transact(ctx, db, nil, func(tx *sql.Tx) error {
		if err := execSQL(ctx, tx, `DROP TABLE operations;`+oldDDL); err != nil {
			return err
		}
		if err := execSQL(ctx, tx, `INSERT INTO operations
			(kind,operation_id,op_status,agent_id,reason,event_at,created_at,updated_at,payload_json)
			VALUES('discovered_workspace',?,NULL,'codex-legacy','hook_ingest',?,?,?,?),
			      ('discovered_workspace','/tmp/already-pending','pending','codex-legacy','hook_ingest',?,?,?,'{}')`,
			legacyPath, stamp, stamp, stamp, payload, stamp, stamp, stamp); err != nil {
			return err
		}
		return execSQL(ctx, tx, `INSERT INTO operations(rid,kind,agent_id,event_id,channel,event_at,request_hash)
			VALUES(10,'recall','codex-1','evt-1','automatic','2026-12-02','hash');
			INSERT INTO operations(rid,kind,agent_id,event_id,dataset_id,document_id)
			VALUES(0,'hit','codex-1','evt-1','ds-1','doc-1');`)
	}))
	var rid int64
	var publishedAt string
	must(db.QueryRowContext(ctx, `SELECT rid FROM operations WHERE operation_id=?`, legacyPath).Scan(&rid))
	must(db.QueryRowContext(ctx, `SELECT schema_updated_at FROM registry WHERE record_kind='global'`).Scan(&publishedAt))
	must(db.Close())

	db, err = OpenV29ForTest(path)
	must(err)
	defer db.Close()
	var version, hits, violations, pending int
	var updatedAt string
	must(db.QueryRowContext(ctx, `PRAGMA user_version`).Scan(&version))
	must(db.QueryRowContext(ctx, `SELECT schema_updated_at FROM registry WHERE record_kind='global'`).Scan(&updatedAt))
	if version != SchemaVersion || updatedAt != publishedAt {
		t.Fatalf("repair changed publication metadata to (%d, %q)", version, updatedAt)
	}
	must(db.QueryRowContext(ctx, `SELECT count(*) FROM recall_events JOIN recall_hits USING(agent_id,event_id)
		WHERE agent_id='codex-1' AND event_id='evt-1' AND dataset_id='ds-1' AND document_id='doc-1'`).Scan(&hits))
	must(db.QueryRowContext(ctx, `SELECT count(*) FROM pragma_foreign_key_check`).Scan(&violations))
	must(db.QueryRowContext(ctx, `SELECT count(*) FROM discovered_workspaces WHERE status='pending'`).Scan(&pending))
	if hits != 1 || violations != 0 || pending != 2 {
		t.Fatalf("repair left %d recall pairs, %d FK violations and %d pending workspaces", hits, violations, pending)
	}
	var repairedRID int64
	var status, agent, reason, event, created, updated, raw string
	must(db.QueryRowContext(ctx, `SELECT rid,op_status,agent_id,reason,event_at,created_at,updated_at,payload_json
		FROM operations WHERE operation_id=?`, legacyPath).Scan(&repairedRID, &status, &agent, &reason, &event, &created, &updated, &raw))
	if repairedRID != rid || status != "pending" || agent != "codex-legacy" || reason != "hook_ingest" ||
		event != stamp || created != stamp || updated != stamp || raw != payload {
		t.Fatalf("unexpected repaired workspace %d %q %q %q %q %q %q %s", repairedRID, status, agent, reason, event, created, updated, raw)
	}
	err = execSQL(ctx, db, `INSERT INTO operations(kind,operation_id,op_status) VALUES('discovered_workspace','/tmp/new-null',NULL)`)
	var sqliteErr *sqlite.Error
	if !errors.As(err, &sqliteErr) || sqliteErr.Code() != sqlite3.SQLITE_CONSTRAINT_CHECK {
		t.Fatalf("inserting NULL workspace status returned %v", err)
	}
	must(db.Close())

	before, err := os.ReadFile(path)
	must(err)
	db, err = OpenV29ForTest(path)
	must(err)
	must(db.Close())
	after, err := os.ReadFile(path)
	must(err)
	if !bytes.Equal(before, after) {
		t.Fatal("opening the repaired store changed the database")
	}
}
