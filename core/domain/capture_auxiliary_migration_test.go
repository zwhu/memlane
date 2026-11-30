package domain

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"testing"
)

func TestMigrateAuxiliaryArchiveFromV10(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "memlane.sqlite3")
	db, err := OpenPrivateSQLite(path)
	must(t, err)
	store := &Store{db: db}
	must(t, store.WithTx(ctx, func(tx *sql.Tx) error {
		if err := execSQL(ctx, tx, schemaDDL); err != nil {
			return err
		}
		return migrateCaptureArchive(ctx, tx)
	}))
	const oldPayload = `{"content":{"question":"original question","answer":"original answer","time":"2026-11-30T08:29:00Z"}}`
	_, err = db.Exec(`
		INSERT INTO schema_meta VALUES(1,10,'','');
		INSERT INTO projects(id,name,dataset_id) VALUES('p','p','ds');
		CREATE TABLE capture_candidates (
			capture_key TEXT NOT NULL, project_id TEXT NOT NULL, dataset_id TEXT NOT NULL, agent_id TEXT NOT NULL, user_id TEXT NOT NULL,
			session_id TEXT NOT NULL, turn_id TEXT NOT NULL, message_id TEXT NOT NULL, rule_id TEXT NOT NULL, status TEXT NOT NULL,
			created_at TEXT NOT NULL, archive_id TEXT NOT NULL, payload_json TEXT NOT NULL, payload_hash TEXT NOT NULL, receipt_hash TEXT NOT NULL,
			stop_hash TEXT NOT NULL, answer_hash TEXT NOT NULL, question_hash TEXT NOT NULL);
		CREATE VIEW held_historical_sessions AS SELECT session_id FROM capture_candidates WHERE status='pending';
		CREATE VIEW capture_work_messages AS SELECT * FROM capture_messages WHERE session_id NOT IN (SELECT session_id FROM held_historical_sessions);
	`)
	must(t, err)
	for _, row := range []struct{ key, archiveState, captureStatus, purpose, phase string }{
		{"history", "", "succeeded", "qa", "failed"},
		{"restored", "available", "pending", "qa", "awaiting_capture"},
		{"cleared-archive", "deleted", "succeeded", "archive_only", "not_required"},
	} {
		body := oldPayload
		if row.archiveState == "deleted" {
			body = "{}"
		}
		_, err := db.Exec(`INSERT INTO capture_messages(id,capture_key,project_id,dataset_id,agent_id,user_id,session_id,message_id,kind,
			payload_json,created_at,updated_at,archive_state,status,delivery_purpose,extract_work_phase,archive_title,extract_attempt_id,extract_error)
			VALUES(?,?,'p','ds','agent','agent',?,?,'capture_qa',?,'','',?,?,?,?,?,'original-attempt','original-error')`,
			row.key, row.key, row.key, row.key, body, row.archiveState, row.captureStatus, row.purpose, row.phase, "original title")
		must(t, err)
	}
	for _, row := range []struct{ key, status, kind string }{
		{"history", "pending", "codex_title"},
		{"pending-new", "pending", "codex_summary"},
		{"restored", "restored", "codex_title"},
		{"cleared-archive", "cleared", "codex_title"},
		{"cleared-new", "cleared", "codex_summary"},
	} {
		body := ""
		if row.status == "pending" {
			body = oldPayload
		}
		_, err := db.Exec(`INSERT INTO capture_candidates VALUES(?,'p','ds','agent','agent',?,?,?,? ,?,'2026-11-30T08:29:01.000000+00:00',
			COALESCE((SELECT CAST(message_row_id AS TEXT) FROM capture_messages WHERE capture_key=?),''),?,?,'original-receipt','stop',?,?)`,
			row.key, row.key, row.key, row.key, row.kind, row.status, row.key, body, auxiliaryArchiveDigest(oldPayload), auxiliaryArchiveDigest("original answer"), auxiliaryArchiveDigest("original question"))
		must(t, err)
	}
	// Corrupt legacy fingerprints or conflicting identities fail atomically.
	assertRollback := func() {
		t.Helper()
		if opened, err := OpenStore(path); err == nil {
			_ = opened.Close()
			t.Fatal("invalid fixture was migrated")
		}
		var version, legacy int
		must(t, db.QueryRow(`SELECT schema_version FROM schema_meta WHERE singleton=1`).Scan(&version))
		must(t, db.QueryRow(`SELECT count(*) FROM capture_candidates`).Scan(&legacy))
		if version != 10 || legacy != 5 {
			t.Fatalf("migration rollback left version %d and %d candidates", version, legacy)
		}
	}
	_, err = db.Exec(`UPDATE capture_candidates SET payload_hash='corrupt' WHERE capture_key='history'`)
	must(t, err)
	assertRollback()
	_, err = db.Exec(`UPDATE capture_candidates SET payload_hash=? WHERE capture_key='history'`, auxiliaryArchiveDigest(oldPayload))
	must(t, err)
	_, err = db.Exec(`INSERT INTO capture_messages(capture_key,project_id,dataset_id,agent_id,user_id,session_id,message_id,kind,payload_json,created_at,updated_at,archive_state)
		VALUES('cleared-new','p','ds','different-agent','agent','different-session','cleared-new','capture_qa',?,'','','available')`, oldPayload)
	must(t, err)
	assertRollback()
	var intact string
	must(t, db.QueryRow(`SELECT payload_json FROM capture_messages WHERE capture_key='cleared-new'`).Scan(&intact))
	if intact != oldPayload {
		t.Fatal("identity mismatch changed the original archive")
	}
	_, err = db.Exec(`DELETE FROM capture_messages WHERE capture_key='cleared-new'`)
	must(t, err)
	must(t, db.Close())
	for range 2 {
		store, err := OpenStore(path)
		must(t, err)
		checkMigratedAuxiliaryArchive(t, ctx, store, oldPayload)
		must(t, store.Close())
	}
}

func checkMigratedAuxiliaryArchive(t *testing.T, ctx context.Context, s *Store, oldPayload string) {
	t.Helper()
	var legacy, visible int
	must(t, s.db.QueryRow(`SELECT count(*) FROM sqlite_schema WHERE name IN ('capture_candidates','held_historical_sessions')`).Scan(&legacy))
	must(t, s.db.QueryRow(`SELECT count(*) FROM capture_messages WHERE archive_state='available'`).Scan(&visible))
	if legacy != 0 || visible != 3 {
		t.Fatalf("legacy objects %d, visible archives %d", legacy, visible)
	}
	for _, row := range []struct{ key, state, status, purpose, phase, body string }{
		{"history", "available", "succeeded", "archive_only", "failed", oldPayload},
		{"pending-new", "available", "succeeded", "archive_only", "not_required", oldPayload},
		{"restored", "available", "pending", "qa", "awaiting_capture", oldPayload},
		{"cleared-archive", "deleted", "succeeded", "archive_only", "not_required", "{}"},
		{"cleared-new", "", "", "", "historical_unknown", "{}"},
	} {
		var state, status, purpose, phase, body string
		must(t, s.db.QueryRow(`SELECT archive_state,status,delivery_purpose,extract_work_phase,payload_json FROM capture_messages WHERE capture_key=?`, row.key).
			Scan(&state, &status, &purpose, &phase, &body))
		if state != row.state || status != row.status || purpose != row.purpose || phase != row.phase || body != row.body {
			t.Fatalf("%s migrated to %q %q %q %q %q", row.key, state, status, purpose, phase, body)
		}
		receipt, err := s.GetAuxiliaryCaptureReceipt(ctx, row.key)
		must(t, err)
		if receipt.TurnID != row.key || receipt.StopHash != "stop" || (receipt.ArchiveID != "") != (state == "available") {
			t.Fatalf("%s lost its replay identity: %+v", row.key, receipt)
		}
	}
	work, err := s.ListInboxItems(ctx, "p", "pending", 10)
	must(t, err)
	if len(work) != 1 || work[0].ID != "restored" {
		t.Fatalf("migration altered work eligibility: %+v", work)
	}
	if _, err := s.RetryInboxItem(ctx, "history"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("archived historical failure retry returned %v", err)
	}
	var attempt, failure string
	must(t, s.db.QueryRow(`SELECT extract_attempt_id,extract_error FROM capture_messages WHERE capture_key='history'`).Scan(&attempt, &failure))
	if attempt != "original-attempt" || failure != "original-error" {
		t.Fatal("migration changed historical work evidence")
	}
}
