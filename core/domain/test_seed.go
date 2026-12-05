package domain

import (
	"context"
	"database/sql"
	"strconv"
)

// TestSeedStore provides the wire harness access to the v30 writer.
type TestSeedStore interface {
	SchemaVersion() (int, error)
	seedWrite(context.Context, func(*sql.Tx) error) error
}

func (s *UnifiedStore) seedWrite(ctx context.Context, f func(*sql.Tx) error) error {
	return s.WriteTx(ctx, f)
}
func (s *UnifiedStore) SchemaVersion() (int, error) {
	var v int
	err := s.Reader().QueryRow("PRAGMA user_version").Scan(&v)
	return v, err
}

func SeedArchivedMessagesForTest(ctx context.Context, store TestSeedStore, dataset string) (string, error) {
	var id string
	err := store.seedWrite(ctx, func(tx *sql.Tx) error {

		for i, fixture := range []struct{ entry, agent, question, answer string }{
			{"entry", "archive-agent", "private prompt", "target answer"},
			{"duplicate", "archive-agent", "duplicate prompt", "duplicate answer"},
			{"other", "other-agent", "other prompt", "other answer"},
		} {
			var row int64
			err := tx.QueryRowContext(ctx, `INSERT INTO messages(entry_id,dataset_id,project_id,session_id,agent_id,user_id,kind,capture_phase,event_at,updated_at,payload_json,meta_json)
 VALUES(?,?,'project','session',?,'user','capture_qa','saved','2026-12-03T01:00:00Z','2026-12-03T01:00:00Z',json_object('content',json_object('question',?,'answer',?)),json_object('message_id','message')) RETURNING row_id`, fixture.entry, dataset, fixture.agent, fixture.question, fixture.answer).Scan(&row)
			if err != nil {
				return err
			}
			if i == 0 {
				id = strconv.FormatInt(row, 10)
			}
		}
		return RecomputeSessionSummaryTx(ctx, tx, dataset, "session")
	})
	return id, err
}

func SeedUnconfirmedAttemptForTest(ctx context.Context, store TestSeedStore, projectID string) error {
	return store.seedWrite(ctx, func(tx *sql.Tx) error {

		return execSQL(ctx, tx, `INSERT INTO messages(task_id,kind,project_id,dataset_id,session_id,entry_id,extract_result_unknown,extract_batch_id,extract_attempt_id,event_at,updated_at,meta_json,payload_json)
 VALUES('next-unknown','capture_trace',?,'memlane-ds','another-session','next-entry',1,'next-batch','next-attempt',?,?,json_object('message_id','next-message','extract_target','session','extract_phase_at','9999-01-01'),'{}')`, projectID, NowUTCMicro(), NowUTCMicro())

	})
}

func SeedQueueWorkMatrixForTest(ctx context.Context, store TestSeedStore) error {
	return store.seedWrite(ctx, func(tx *sql.Tx) error {
		const matrix = `WITH RECURSIVE members(i) AS (
		SELECT 1 UNION ALL SELECT i+1 FROM members WHERE i<464
	), work(project_id,dataset_id,session_id,status,capture_phase,extract_target,extract_work_phase,extract_batch_id,extract_result_unknown) AS (
	SELECT 'p','ds','session','succeeded','saved','session',
		CASE i%4 WHEN 0 THEN 'claimed' WHEN 1 THEN 'dispatched' WHEN 2 THEN 'engine_waiting' ELSE 'engine_started' END,
		'batch',0 FROM members
	UNION ALL SELECT 'p','ds','session','succeeded','saved','session','engine_started','batch',1
	UNION ALL SELECT 'p','ds','session','succeeded','saved','session','claimed','',0
	UNION ALL SELECT 'p','ds','session','succeeded','saved','session','debouncing','waiting',0
	UNION ALL SELECT 'p','ds','session','pending','saved','message','queued','',0
	UNION ALL SELECT 'p','ds','session','processing','saved','message','engine_started','immediate',0
	UNION ALL SELECT 'p','ds','session','pending','pending','','awaiting_capture','',0
	UNION ALL SELECT 'p','ds','session','processing','claimed','','awaiting_capture','',0
	UNION ALL SELECT 'p2','ds2','session','succeeded','saved','session','engine_waiting','second-project-batch',0
	UNION ALL SELECT 'removed','ds','session','succeeded','saved','session','engine_started','removed-batch',0
	)`

		return execSQL(ctx, tx, matrix+`INSERT INTO messages(task_id,project_id,dataset_id,session_id,kind,archive_state,capture_phase,extract_phase,extract_batch_id,extract_result_unknown,payload_json,meta_json,event_at,updated_at)
 SELECT 'record-' || row_number() OVER (),project_id,dataset_id,session_id,'capture_qa','',capture_phase,extract_work_phase,extract_batch_id,extract_result_unknown,'{}',json_object('extract_target',extract_target,'legacy_status',status),'','' FROM work`)
	})
}

func SeedCodexAuxiliarySessionsForTest(ctx context.Context, store TestSeedStore, kindBySession map[string]string) error {
	return store.seedWrite(ctx, func(tx *sql.Tx) error {
		for id, kind := range kindBySession {

			now := NowUTCMicro()
			if err := execSQL(ctx, tx, `INSERT INTO messages(task_id,capture_key,project_id,dataset_id,agent_id,user_id,session_id,kind,auxiliary_kind,capture_phase,event_at,updated_at,payload_json,meta_json)
 VALUES(?,?,'project','dataset','agent','user',?,'capture_qa',?,'saved',?,?,'{}',json_object('archive_title',?,'message_id',?))`, id, id, id, kind, now, now, "Original "+id, id); err != nil {
				return err
			}
			if err := RecomputeSessionSummaryTx(ctx, tx, "dataset", id); err != nil {
				return err
			}
		}
		return nil
	})
}
