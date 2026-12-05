package legacymigrate

import (
	"database/sql"
	"path/filepath"
	"testing"

	"github.com/zwhu/memlane/core/domain/internal/privatesqlite"
)

func TestMigratePendingAuxiliaryWithoutArchiveID(t *testing.T) {
	ctx := t.Context()
	db, err := privatesqlite.Open(filepath.Join(t.TempDir(), "legacy.sqlite3"), true)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	const payload = `{"content":{"question":"Title","answer":"Summary","time":"2026-12-01T02:00:00Z"}}`
	const created = "2026-12-01T02:01:00.000000+00:00"
	err = transact(ctx, db, nil, func(tx *sql.Tx) error {
		if err := execSQL(ctx, tx, registryDDL+conversationUnifiedDDL+captureConversationViews); err != nil {
			return err
		}
		return migrateAuxiliaryRecord(ctx, tx, legacyAuxiliaryRecord{
			CaptureKey: "key", ProjectID: "project", DatasetID: "dataset", AgentID: "agent",
			UserID: "user", SessionID: "session", MessageID: "message", TurnID: "turn",
			Kind: "codex_title", Status: "pending", CreatedAt: created, PayloadJSON: payload,
			PayloadHash: auxiliaryArchiveDigest(payload), ReceiptHash: "receipt",
			QuestionHash: auxiliaryArchiveDigest("Title"), AnswerHash: auxiliaryArchiveDigest("Summary"),
		})
	})
	if err != nil {
		t.Fatal(err)
	}

	var ok bool
	err = db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM conversation
		WHERE id='auxiliary:key' AND capture_key='key' AND payload_json=? AND payload_sha256='receipt'
		AND status='succeeded' AND receipt_status='pending' AND receipt_updated_at=?
		AND archive_state='available' AND delivery_purpose='archive_only'
		AND capture_phase='historical_unknown' AND extract_phase='not_required'
		AND archive_title='Title' AND event_at='2026-12-01T02:00:00.000000+00:00'
		AND archive_auxiliary_kind='codex_title' AND auxiliary_turn_id='turn')`, payload, created).Scan(&ok)
	if err != nil || !ok {
		t.Fatalf("legacy title was not preserved as archive-only evidence: match=%v err=%v", ok, err)
	}
}
