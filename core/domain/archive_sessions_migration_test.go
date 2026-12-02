package domain

import (
	"database/sql"
	"testing"
)

func v23ArchiveStore(t *testing.T) (string, *sql.DB) {
	t.Helper()
	ctx := t.Context()
	path, db := openV21GlobalFixture(t)
	must(t, (&Store{db: db}).WithTx(ctx, func(tx *sql.Tx) error {
		if err := migrateRegistryGlobal(ctx, tx); err != nil {
			return err
		}
		if err := execSQL(ctx, tx, `DROP TABLE schema_meta;`); err != nil {
			return err
		}
		return publishStoreVersion(ctx, tx, 23, NowUTCNS())
	}))
	must(t, execSQL(ctx, db, `
		INSERT INTO conversation(message_row_id,record_kind,dataset_id,agent_id,user_id,session_id,started_at)
			VALUES (317,'session','ds','agent','u','sid','old date');
		INSERT INTO conversation(message_row_id,id,dataset_id,agent_id,user_id,session_id,archive_state,kind,event_at,archive_title,payload_json)
			VALUES (735,'message','ds','agent','u','sid','available','capture_qa','2026-12-01','Topic','{"content":{"question":"old?"}}'),
			       (928,'missing','ds','agent','u','sid','legacy_missing','capture_trace','2026-12-02','','{}');
	`))
	return path, db
}

func TestArchiveSessionsUpgradePreservesLiveIdentities(t *testing.T) {
	path, db := v23ArchiveStore(t)
	must(t, db.Close())
	store, err := OpenStore(path)
	must(t, err)
	defer store.Close()
	var rows, title, first, last string
	var count, qa, tools int
	must(t, store.DB().QueryRow(`SELECT group_concat(message_row_id), count(*) FROM
		(SELECT message_row_id FROM conversation WHERE record_kind<>'archive_session' ORDER BY message_row_id)`).Scan(&rows, &count))
	if rows != "317,735,928" || count != 3 {
		t.Fatalf("row identities changed: %s", rows)
	}
	var question string
	must(t, store.DB().QueryRow("SELECT json_extract(payload_json,'$.content.question') FROM capture_messages WHERE message_row_id=735").Scan(&question))
	if question != "old?" {
		t.Fatalf("archived question changed: %q", question)
	}
	must(t, store.DB().QueryRow(`SELECT archive_title,started_at,last_activity_at,archive_message_count,msg_count,tool_calls
		FROM conversation WHERE record_kind='archive_session' AND dataset_id='ds' AND agent_id='agent' AND user_id='u' AND session_id='sid'`).
		Scan(&title, &first, &last, &count, &qa, &tools))
	if title != "Topic" || first != "2026-12-01" || last != "2026-12-02" || count != 2 || qa != 1 || tools != 0 {
		t.Fatalf("unexpected summary %q %q %q counts %d/%d/%d", title, first, last, count, qa, tools)
	}
	var errors int
	must(t, store.DB().QueryRow("SELECT count(*) FROM pragma_foreign_key_check").Scan(&errors))
	if errors != 0 {
		t.Fatalf("%d foreign key errors", errors)
	}
}

func TestArchiveSessionUpgradeRollsBackTableAndMarkerTogether(t *testing.T) {
	path, db := v23ArchiveStore(t)
	// A name collision after copying the table forces SQLite to roll back the
	// rebuild, before the new version or any partial summary becomes visible.
	must(t, execSQL(t.Context(), db, "CREATE INDEX idx_archive_session_identity ON registry(name)"))
	must(t, db.Close())
	if store, err := OpenStore(path); err == nil {
		store.Close()
		t.Fatal("migration with a conflicting index succeeded")
	}
	old := openReadOnlyTestDB(t, path)
	var version, marker, oldQAs, newColumns int
	must(t, old.QueryRow(`SELECT (SELECT user_version FROM pragma_user_version),schema_version,
		(SELECT count(*) FROM capture_messages WHERE message_row_id IN (735,928)),
		(SELECT count(*) FROM pragma_table_info('conversation') WHERE name='archive_message_count') FROM schema_meta`).
		Scan(&version, &marker, &oldQAs, &newColumns))
	if version != 23 || marker != 23 || oldQAs != 2 || newColumns != 0 {
		t.Fatalf("incomplete rollback version=%d marker=%d rows=%d new columns=%d", version, marker, oldQAs, newColumns)
	}
}
