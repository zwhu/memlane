package domain

import (
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
)

func TestRememberArchiveV28MigrationRollbackAndScopes(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "previous.sqlite3")
	s, err := OpenStore(path)
	must(t, err)
	must(t, s.UpsertProject(ctx, Project{ID: "p", Name: "Project", DatasetID: "ds"}))
	const original = `{ "content" : { "question": " First question ", "answer":"original", "time":"2026-12-01T14:53:00.123456789+08:00", "ext": 12.00 }, "extract_mode":"default" }`
	type expectation struct {
		key, agent, session, kind, body, state, purpose string
		official                                        bool
	}
	rows := []expectation{
		{"readable", "agent", "session", "capture_qa", original, "available", "", true},
		{"pruned", "agent", "session", "capture_trace", `{}`, "legacy_missing", "", true},
		{"null-qa", "agent", "session", "capture_qa", `{"content":{"question":null,"answer":null},"engine_user_id":""}`, "legacy_missing", "", true},
		{"corrupt-content", "agent", "bad", "capture_qa", `{"content":{"question":3}}`, "legacy_missing", "", true},
		{"mcp:forged", "agent", "session", "capture_qa", original, "", "", false},
		{"ordinary-hook", "agent", "hook", "capture_trace", `{"content":{"origin_function":"read"}}`, "", "", false},
		{"archive-only", "agent", "old", "capture_qa", original, "available", "archive_only", false},
		{"tombstone", "agent", "erase", "capture_qa", original, "deleted", "archive_only", false},
		{"same-scope", "agent", "erase", "capture_qa", original, "deleted", "", true},
		{"other-scope", "other", "erase", "capture_qa", original, "available", "", true},
	}
	stableRowIDs := make(map[string]int64)
	for _, row := range rows {
		taskID := "legacy-" + row.key
		if row.official {
			identity, _ := json.Marshal([]string{"mcp", row.agent, "ds", row.key})
			hash := sha256.Sum256(identity)
			taskID = hex.EncodeToString(hash[:])
		}
		in := EnqueueCaptureInput{
			Receipt: CaptureReceipt{CaptureKey: row.key, UserID: "user", DatasetID: "ds", SessionID: row.session, MessageID: row.key, PayloadSHA256: "old-digest", EntryType: row.kind},
			Inbox:   CaptureInboxItem{ID: taskID, ProjectID: "p", DatasetID: "ds", AgentID: row.agent, SessionID: row.session, MessageID: row.key, CaptureKey: row.key, Kind: row.kind, PayloadJSON: row.body},
		}
		if row.purpose != "" {
			in.Archive = &CaptureArchiveInput{DeliveryPurpose: row.purpose}
		}
		_, err := s.ReserveAndEnqueueCapture(ctx, in)
		must(t, err)
		must(t, s.MarkCaptureReceiptSaved(ctx, row.key, "entry-"+row.key))
		if row.key == "tombstone" {
			_, err := s.EraseCaptureArchive(ctx, CaptureArchiveScope{DatasetID: "ds", SessionID: row.session, AgentID: row.agent, UserID: "user"})
			must(t, err)
		}
		var rowID int64
		must(t, s.db.QueryRowContext(ctx, `SELECT message_row_id FROM capture_messages WHERE capture_key=?`, row.key).Scan(&rowID))
		stableRowIDs[row.key] = rowID
	}
	_, _, err = s.ReserveCaptureReceipt(ctx, CaptureReceipt{CaptureKey: "alias", UserID: "user", DatasetID: "ds", SessionID: "alias-session", MessageID: "alias", PayloadSHA256: "old-digest", EntryType: "capture_qa"})
	must(t, err)
	must(t, s.MarkCaptureReceiptSaved(ctx, "alias", "entry-alias"))
	_, err = s.SubmitRememberCapture(ctx, EnqueueCaptureInput{
		Receipt: CaptureReceipt{CaptureKey: "alias", UserID: "user", DatasetID: "ds", SessionID: "alias-session", MessageID: "alias", PayloadSHA256: "old-digest", EntryType: "capture_qa"},
		Inbox:   CaptureInboxItem{ID: "alias-task", ProjectID: "p", DatasetID: "ds", AgentID: "agent", SessionID: "alias-session", MessageID: "alias", CaptureKey: "alias", Kind: "capture_qa", PayloadJSON: original},
	}, nil, false)
	must(t, err)
	must(t, s.WithTx(ctx, func(tx *sql.Tx) error {
		if err := execSQL(ctx, tx, `CREATE TRIGGER test_fail_migration BEFORE UPDATE OF archive_state ON conversation
			WHEN old.capture_key='pruned' BEGIN SELECT RAISE(ABORT,'migration injection'); END;`); err != nil {
			return err
		}
		return restoreV27FileReadObjects(t, tx, 27)
	}))
	if opened, err := OpenStore(path); err == nil {
		_ = opened.Close()
		t.Fatal("injected migration unexpectedly succeeded")
	}
	version, err := s.SchemaVersion()
	must(t, err)
	var rollbackState, rollbackPayload string
	must(t, s.db.QueryRowContext(ctx, `SELECT archive_state,payload_json FROM capture_messages WHERE capture_key='readable'`).Scan(&rollbackState, &rollbackPayload))
	if version != 27 || rollbackState != "" || rollbackPayload != original {
		t.Fatalf("migration rollback leaked a write or version: %d %s", version, rollbackState)
	}
	_, err = s.db.ExecContext(ctx, `DROP TRIGGER test_fail_migration`)
	must(t, err)
	must(t, s.Close())
	for range 2 {
		s, err = OpenStore(path)
		must(t, err)
		version, err = s.SchemaVersion()
		must(t, err)
		if version != SchemaVersion {
			t.Fatalf("version %d", version)
		}
		for _, row := range rows {
			var state, body, entry, phase, purpose, title, event string
			var id int64
			var attempts int
			must(t, s.db.QueryRowContext(ctx, `SELECT archive_state,payload_json,entry_id,capture_phase,delivery_purpose,archive_title,event_at,message_row_id,attempts
				FROM capture_messages WHERE capture_key=?`, row.key).Scan(&state, &body, &entry, &phase, &purpose, &title, &event, &id, &attempts))
			if state != row.state || id != stableRowIDs[row.key] || entry != "entry-"+row.key || phase != "saved" || purpose != row.purpose || attempts != 0 {
				t.Fatalf("%s state %s, row %d, entry %s, phase %s, purpose %s, attempts %d", row.key, state, id, entry, phase, purpose, attempts)
			}
			if row.official && row.state == "available" {
				if strings.Replace(body, `,"capture_origin":"mcp_remember"`, "", 1) != row.body || title != "First question" || event != "2026-12-01T06:53:00.123456+00:00" {
					t.Fatalf("%s historical fields changed: %s / %s / %s", row.key, body, title, event)
				}
			} else if row.state != "deleted" && body != row.body {
				t.Fatalf("%s body changed: %s", row.key, body)
			}
		}
		var tableCount, triggerCount, qaCount, traceCount int
		must(t, s.db.QueryRowContext(ctx, `SELECT count(*) FROM sqlite_schema WHERE type='table' AND name NOT GLOB 'sqlite_*'`).Scan(&tableCount))
		must(t, s.db.QueryRowContext(ctx, `SELECT count(*) FROM sqlite_schema WHERE type='trigger' AND name GLOB 'archive_session_*'`).Scan(&triggerCount))
		must(t, s.db.QueryRowContext(ctx, `SELECT msg_count,tool_calls FROM conversation WHERE record_kind='archive_session' AND session_id='session'`).Scan(&qaCount, &traceCount))
		if tableCount != 4 || triggerCount != 4 || qaCount != 1 || traceCount != 0 {
			t.Fatalf("tables=%d triggers=%d QA=%d Trace=%d", tableCount, triggerCount, qaCount, traceCount)
		}
		var unsafePending int
		must(t, s.db.QueryRowContext(ctx, `SELECT count(*) FROM capture_messages WHERE session_id='erase' AND agent_id='agent'
			AND archive_state='deleted' AND archive_cleanup_state='needs_review'`).Scan(&unsafePending))
		if unsafePending != 2 {
			t.Fatalf("pending cleanup did not inherit the historical MCP ownership uncertainty: %d", unsafePending)
		}
		var unknownCleanup, knownCleanup string
		must(t, s.db.QueryRowContext(ctx, `SELECT archive_cleanup_state FROM capture_messages WHERE capture_key='pruned'`).Scan(&unknownCleanup))
		must(t, s.db.QueryRowContext(ctx, `SELECT archive_cleanup_state FROM capture_messages WHERE capture_key='null-qa'`).Scan(&knownCleanup))
		if unknownCleanup != "needs_review" || knownCleanup != "" {
			t.Fatalf("migration lost engine ownership evidence: unknown=%q known empty=%q", unknownCleanup, knownCleanup)
		}
		alias, err := s.GetInboxItem(ctx, "alias-task")
		must(t, err)
		if alias.PayloadJSON != "{}" {
			t.Fatal("receipt-only alias acquired a body")
		}
		must(t, s.Close())
	}
}
