package domain

import (
	"database/sql"
	"encoding/json"
	"testing"
)

func TestEraseCaptureArchiveRemovesReadPathMetadataKeys(t *testing.T) {
	store := openTestUnified(t)
	ctx := t.Context()

	err := store.WriteTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `INSERT INTO projects(dataset_id,id,kind,name,created_at,updated_at)
			VALUES('ds-1','p-1','project','Demo','2026-12-15T00:00:00Z','2026-12-15T00:00:00Z')`); err != nil {
			return err
		}
		meta := `{
			"archive_title":"Demo",
			"read_paths":["AGENTS.md","docs/architecture/boundaries.md"],
			"post_error_read_paths":["docs/architecture/boundaries.md"],
			"subagent_read_paths":["core/AGENTS.md"],
			"read_paths_truncated":3,
			"capture_origin":"live"
		}`
		if _, err := tx.ExecContext(ctx, `INSERT INTO messages(
			dataset_id,project_id,session_id,agent_id,user_id,kind,delivery_purpose,
			archive_state,capture_phase,extract_phase,payload_json,meta_json,event_at,updated_at
		) VALUES(
			'ds-1','p-1','s-1','ag-1','u-1','capture_qa','archive_only',
			'available','saved','not_required',
			'{"question":"q","answer":"a"}',?,
			'2026-12-15T00:00:00Z','2026-12-15T00:00:00Z'
		)`, meta); err != nil {
			return err
		}
		return RecomputeSessionSummaryTx(ctx, tx, "ds-1", "s-1")
	})
	must(t, err)

	state, err := store.EraseCaptureArchive(ctx, CaptureArchiveScope{
		DatasetID: "ds-1",
		SessionID: "s-1",
		AgentID:   "ag-1",
		UserID:    "u-1",
	})
	must(t, err)
	if state != "complete" {
		t.Fatalf("EraseCaptureArchive state = %q, want complete", state)
	}

	var metaRaw, archiveState string
	must(t, store.Reader().QueryRowContext(ctx, `SELECT meta_json, archive_state FROM messages
		WHERE dataset_id='ds-1' AND session_id='s-1' AND agent_id='ag-1' AND user_id='u-1'`).Scan(&metaRaw, &archiveState))
	if archiveState != "deleted" {
		t.Fatalf("archive_state = %q, want deleted", archiveState)
	}

	var meta map[string]any
	must(t, json.Unmarshal([]byte(metaRaw), &meta))
	for _, removedKey := range []string{
		"archive_title",
		"read_paths",
		"post_error_read_paths",
		"subagent_read_paths",
		"read_paths_truncated",
	} {
		if _, exists := meta[removedKey]; exists {
			t.Errorf("expected key %q to be removed from meta_json, got %s", removedKey, metaRaw)
		}
	}
	if meta["archive_cleanup_state"] != "complete" {
		t.Errorf("archive_cleanup_state = %v, want complete", meta["archive_cleanup_state"])
	}
	if meta["capture_origin"] != "live" {
		t.Errorf("capture_origin = %v, want live", meta["capture_origin"])
	}
}
