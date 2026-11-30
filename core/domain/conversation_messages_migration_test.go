package domain

import (
	"database/sql"
	"path/filepath"
	"testing"
)

func TestConversationMessageUpgradePreservesArchiveAndRuntimeWrites(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "conversation-v16.sqlite3")
	old, err := OpenPrivateSQLite(path)
	must(t, err)
	_, err = old.Exec(storeBaseDDL)
	must(t, err)
	prepareCaptureV11Fixture(t, old)
	source := Store{db: old}
	must(t, source.WithTx(ctx, func(tx *sql.Tx) error {
		if err := migrateAgentModelSelection(ctx, tx); err != nil {
			return err
		}
		return execSQL(ctx, tx, `
			ALTER TABLE capture_messages ADD COLUMN extract_reminder_ignored_at TEXT NOT NULL DEFAULT '';
			ALTER TABLE capture_messages ADD COLUMN extract_reminder_ignored_fingerprint TEXT NOT NULL DEFAULT '';
			INSERT INTO schema_meta VALUES (1,16,'original','previous');
			INSERT INTO projects(id,name,dataset_id) VALUES ('p','Project','ds');
			INSERT INTO conversation(record_kind,dataset_id,session_id,session_key,removed_at)
			 VALUES ('removed_binding','retired','literal','["agent","literal"]','removed-time');
			INSERT INTO capture_messages(message_row_id,id,project_id,dataset_id,agent_id,session_id,message_id,kind,
			 status,attempts,created_at,updated_at,archive_state,payload_json,extract_reminder_ignored_at,extract_reminder_ignored_fingerprint,
			 extract_target,extract_work_phase,extract_batch_id,extract_attempt_id,extract_attempts,extract_result_unknown,extract_work_phase_at)
			VALUES
			 (9001,'archived','p','ds','agent','s','m1','capture_qa','succeeded',0,'first','first','available','{"v":"original"}','ignored','old-fingerprint',
			  'session','succeeded','archived-batch','archived-attempt',3,0,'first'),
			 (9002,'reminder','p','ds','agent','s','m2','capture_qa','unconfirmed',0,'second','second','available','{}','','',
			  'session','engine_started','reminder-batch','reminder-attempt',1,1,'second'),
			 (9010,'deferred','p','ds','agent','s','m3','capture_qa','processing',2,'third','third','available','{}','','',
			  'session','claimed','job-batch','job-attempt',2,0,'third');
		`)
	}))
	must(t, old.Close())

	store, err := OpenStore(path)
	must(t, err)
	defer store.Close()
	var object, rawKey, removedAt, body, oldReminder, archiveBatch, archiveAttempt string
	must(t, store.DB().QueryRow(`SELECT type FROM sqlite_schema WHERE name='capture_messages'`).Scan(&object))
	must(t, store.DB().QueryRow(`SELECT session_key,removed_at FROM conversation
		WHERE record_kind='removed_binding' AND dataset_id='retired' AND session_id='literal'`).Scan(&rawKey, &removedAt))
	must(t, store.DB().QueryRow(`SELECT payload_json,extract_reminder_ignored_fingerprint,extract_batch_id,extract_attempt_id
		FROM capture_messages WHERE message_row_id=9001 AND id='archived'`).Scan(&body, &oldReminder, &archiveBatch, &archiveAttempt))
	if object != "view" || rawKey != `["agent","literal"]` || removedAt != "removed-time" ||
		body != `{"v":"original"}` || oldReminder != "old-fingerprint" || archiveBatch != "archived-batch" || archiveAttempt != "archived-attempt" {
		t.Fatalf("upgrade changed the projection or stored identities: object=%q key=%q removed=%q body=%q reminder=%q batch=%q attempt=%q",
			object, rawKey, removedAt, body, oldReminder, archiveBatch, archiveAttempt)
	}

	reminder, err := store.ReadExtractionReminder(ctx, "p")
	must(t, err)
	if reminder == nil || reminder.Count != 1 {
		t.Fatalf("expected one new reminder, got %+v", reminder)
	}
	for range 2 {
		must(t, store.DismissExtractionReminder(ctx, "p", reminder.Fingerprint))
	}
	remaining, err := store.ReadExtractionReminder(ctx, "p")
	must(t, err)
	if remaining != nil {
		t.Fatalf("dismissed reminder returned: %+v", remaining)
	}

	must(t, store.DeferToolGraphBlockedInboxItem(ctx, "deferred"))
	inbox, err := store.GetInboxItem(ctx, "deferred")
	must(t, err)
	if inbox.Status != "pending" || inbox.Attempts != 1 {
		t.Fatalf("blocked inbox did not restore its attempt: %+v", inbox)
	}
	must(t, store.DeferToolGraphBlockedExtraction(ctx, SessionFlushJob{ID: "job-batch", AttemptID: "job-attempt", ProjectID: "p", DatasetID: "ds"}))
	var phase, attemptID string
	var attempts int
	must(t, store.DB().QueryRow(`SELECT extract_work_phase,extract_attempt_id,extract_attempts
		FROM capture_messages WHERE message_row_id=9010`).Scan(&phase, &attemptID, &attempts))
	if phase != "queued" || attemptID != "" || attempts != 1 {
		t.Fatalf("blocked extraction did not preserve its batch while requeueing: %q %q %d", phase, attemptID, attempts)
	}
}
