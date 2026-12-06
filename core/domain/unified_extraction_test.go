package domain

import (
	"database/sql"
	"fmt"
	"testing"
)

func TestReconcileUnknownAttemptSettlesTrimmedTraceGroupAsReviewedEmpty(t *testing.T) {
	s := openUnifiedRepoTest(t)
	ctx := t.Context()

	qaRow, err := s.InsertMessage(ctx, UnifiedMessage{
		DatasetID: "d", ProjectID: "p", SessionID: "s-high-trace", EntryID: "qa-1",
		Kind: "capture_qa", DeliveryPurpose: "qa", ArchiveState: "available",
		CapturePhase: "saved", ExtractPhase: "engine_started", AttemptID: "att-1", BatchID: "att-1",
		PayloadJSON: `{"content":{"question":"q","answer":"a"}}`, EventAt: "2026-12-06T10:00:05Z",
	})
	must(t, err)

	var traceRows []int64
	var trimmedIDs []string
	for i := range 5 {
		entryID := fmt.Sprintf("trace-trimmed-%d", i)
		trimmedIDs = append(trimmedIDs, entryID)
		row, err := s.InsertMessage(ctx, UnifiedMessage{
			DatasetID: "d", ProjectID: "p", SessionID: "s-high-trace", EntryID: entryID,
			Kind: "capture_trace", DeliveryPurpose: "tool_evidence", ArchiveState: "available",
			CapturePhase: "saved", ExtractPhase: "engine_started", AttemptID: "att-1", BatchID: "att-1",
			PayloadJSON: `{"content":{"origin_function":"read_file"}}`, EventAt: fmt.Sprintf("2026-12-06T10:00:%02dZ", i),
		})
		must(t, err)
		traceRows = append(traceRows, row)
	}

	must(t, s.WriteTx(ctx, func(tx *sql.Tx) error {
		if err := execSQL(ctx, tx, `UPDATE messages SET extract_result_unknown=1 WHERE session_id='s-high-trace'`); err != nil {
			return err
		}
		if err := execSQL(ctx, tx, `INSERT INTO ops_records(id,kind,scope_id,subject_id,ref_id,status,payload_json,created_at,updated_at) VALUES
			('qa-group','extract_group_run','d','att-1','qa-key','committed','{"entry_ids":["qa-1"],"document_ids":["mem-1"]}','',''),
			('trimmed-group','extract_group_run','d','att-1','trimmed-key','committed',json_object('entry_ids',json(?),'document_ids',json('[]')),'','')`,
			stringListJSON(trimmedIDs)); err != nil {
			return err
		}
		return nil
	}))

	qaRes, err := s.ReconcileUnknownAttempt(ctx, "d", qaRow)
	must(t, err)
	if qaRes.Extraction != "succeeded" {
		t.Fatalf("qa reconciliation = %+v, want succeeded", qaRes)
	}
	for _, row := range traceRows {
		res, err := s.ReconcileUnknownAttempt(ctx, "d", row)
		must(t, err)
		if res.Extraction != "reviewed_empty" {
			t.Fatalf("trimmed trace row %d reconciliation = %+v, want reviewed_empty", row, res)
		}
	}

	var unsettled int
	must(t, s.Reader().QueryRowContext(ctx, `SELECT count(*) FROM messages
		WHERE session_id='s-high-trace' AND (extract_phase NOT IN ('succeeded','reviewed_empty') OR extract_result_unknown<>0)`).Scan(&unsettled))
	if unsettled != 0 {
		t.Fatalf("leaked %d unsettled rows after reconciliation", unsettled)
	}
}
