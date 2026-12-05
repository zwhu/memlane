package domain

import (
	"database/sql"
	"testing"
	"time"
)

func TestUnifiedGatewayWorkBackoff(t *testing.T) {
	s := openTestUnified(t)
	ctx := t.Context()
	must(t, s.WriteTx(ctx, func(tx *sql.Tx) error {
		return execSQL(ctx, tx, `INSERT INTO messages(task_id,dataset_id,project_id,session_id,kind,capture_phase,extract_phase,payload_json,event_at,updated_at)
			VALUES('task','d','p','s','capture_qa','saved','dispatched','{}','','')`)
	}))
	for i, delay := range []time.Duration{30 * time.Second, 2 * time.Minute, 10 * time.Minute, 0} {
		must(t, s.WriteTx(ctx, func(tx *sql.Tx) error {
			return execSQL(ctx, tx, `UPDATE messages SET extract_phase='dispatched',extract_attempt_id='attempt'`)
		}))
		started := time.Now()
		must(t, s.SettleGatewayExtraction(ctx, []UnifiedGatewayWork{{UnifiedMessageVersion: UnifiedMessageVersion{RowID: 1}}}, "attempt", "retry_backoff", "rate_limit", ""))
		var phase, ready string
		var tries int
		must(t, s.Reader().QueryRowContext(ctx, `SELECT extract_phase,extract_ready_at,json_extract(meta_json,'$.extract_attempts') FROM messages`).Scan(&phase, &ready, &tries))
		if delay == 0 {
			if phase != "failed_permanent" || ready != "" || tries != 3 {
				t.Fatalf("exhausted retry = %s, %q, %d", phase, ready, tries)
			}
		} else {
			due, ok := ParseUTCMicro(ready)
			if phase != "retry_backoff" || tries != i+1 || !ok || due.Before(started.Add(delay-time.Microsecond)) || due.After(time.Now().Add(delay)) {
				t.Fatalf("retry %d = %s, %q, %d", i+1, phase, ready, tries)
			}
		}
		work, err := s.NextGatewayWork(ctx)
		must(t, err)
		if len(work) != 0 {
			t.Fatal("work became claimable before its next eligible time")
		}
	}
}

func TestUnifiedGatewayCrashRecovery(t *testing.T) {
	s := openTestUnified(t)
	ctx := t.Context()
	must(t, s.WriteTx(ctx, func(tx *sql.Tx) error {
		return execSQL(ctx, tx, `INSERT INTO messages(task_id,entry_id,dataset_id,project_id,session_id,kind,capture_phase,
			extract_phase,extract_attempt_id,payload_json,meta_json,event_at,updated_at) VALUES
			('claimed','q1','d','p','safe','capture_qa','saved','claimed','a','{}','{}','',''),
			('dispatched','q2','d','p','uncertain','capture_qa','saved','dispatched','b','{}','{}','',''),
			('waiting','q3','d','p','waiting','capture_qa','saved','engine_waiting','c','{}','{}','',''),
			('started','q4','d','p','committed','capture_qa','saved','engine_started','d','{}','{}','',''),
			('next','q5','d','p','uncertain','capture_qa','saved','queued','','{}','{}','',''),
			('end','q6','d','p','end','capture_qa','saved','queued','','{}','{"session_end_result_unknown":1}','','');
			INSERT INTO ops_records(id,kind,scope_id,subject_id,ref_id,status,payload_json,created_at,updated_at)
			VALUES('receipt','extract_group_run','d','d','group','committed','{"entry_ids":["q4"],"document_ids":["m"]}','','')`)
	}))
	must(t, s.RecoverGatewayWork(ctx))
	for _, want := range []struct {
		task, phase string
		unknown     bool
	}{
		{"claimed", "queued", false}, {"dispatched", "dispatched", true}, {"waiting", "engine_waiting", true}, {"started", "succeeded", false},
	} {
		var phase string
		var unknown bool
		must(t, s.Reader().QueryRowContext(ctx, `SELECT extract_phase,extract_result_unknown FROM messages WHERE task_id=?`, want.task).Scan(&phase, &unknown))
		if phase != want.phase || unknown != want.unknown {
			t.Errorf("%s = %s, %t", want.task, phase, unknown)
		}
	}
	work, err := s.NextGatewayWork(ctx)
	must(t, err)
	if len(work) != 1 || work[0].TaskID != "claimed" {
		t.Fatal("unknown session work was claimable")
	}
}

func TestUnifiedGenerationValidationRevision(t *testing.T) {
	s := openTestUnified(t)
	ctx := t.Context()
	profile, err := s.SaveGenerationProfile(ctx, GenerationProfile{ProfileID: "p", Mode: "agent_bridge", BridgeKind: "codex", Model: "test"}, "save")
	must(t, err)
	first, err := s.RecordGenerationValidationAutoRevision(ctx, GenerationValidation{OperationID: "pass", ProfileID: profile.ProfileID,
		ProfileRevision: profile.Revision, Digest: profile.Digest, Status: "passed", PlainPassed: true, SchemaPassed: true, QualityPassed: true}, false)
	must(t, err)
	if first.RegisteredRevision != 1 {
		t.Fatal("first validation did not receive revision 1")
	}
	second, err := s.RecordGenerationValidationAutoRevision(ctx, GenerationValidation{OperationID: "cancel", ProfileID: profile.ProfileID,
		ProfileRevision: profile.Revision, Digest: profile.Digest, Status: "cancelled"}, true)
	must(t, err)
	if second.RegisteredRevision != 0 {
		t.Fatal("cancelled validation replaced the passing revision")
	}
	valid, err := s.IsGenerationDigestValidated(ctx, profile.Digest)
	must(t, err)
	if !valid {
		t.Fatal("passing validation was lost")
	}
	_, err = s.RecordGenerationValidationAutoRevision(ctx, GenerationValidation{OperationID: "fail", ProfileID: profile.ProfileID,
		ProfileRevision: profile.Revision, Digest: profile.Digest, Status: "failed"}, false)
	must(t, err)
	valid, err = s.IsGenerationDigestValidated(ctx, profile.Digest)
	must(t, err)
	if valid {
		t.Fatal("failed validation was accepted")
	}
}

func TestUnifiedGatewayQueryDialects(t *testing.T) {
	s := openUnifiedRepoTest(t)
	ctx := t.Context()
	row, err := s.InsertMessage(ctx, UnifiedMessage{TaskID: "task", EntryID: "entry", DatasetID: "d", ProjectID: "p", SessionID: "s", AgentID: "agent",
		UserID: "user", Kind: "capture_qa", ArchiveState: "available", CapturePhase: "saved", ExtractPhase: "queued", BatchID: "batch", AttemptID: "attempt",
		PayloadJSON: `{"content":{"question":"question","answer":"answer"}}`, MetaJSON: `{"policy_version":"v","manual_requested_at":"stamp"}`, EventAt: NowUTCMicro()})
	must(t, err)
	checkBool := func(want bool, call func() (bool, error)) {
		t.Helper()
		got, err := call()
		must(t, err)
		if got != want {
			t.Fatalf("got %t want %t", got, want)
		}
	}
	checkBool(false, func() (bool, error) { return s.SessionHasInFlightInbox(ctx, "d", "s") })
	checkBool(true, func() (bool, error) { return s.SessionNeedsConsolidation(ctx, "d", "s", "agent") })
	checkBool(false, func() (bool, error) { return s.FailPendingUnsupportedToolGraph(ctx) })
	checkBool(true, func() (bool, error) { return s.IsManagedProjectDataset(ctx, "d") })
	checkBool(true, func() (bool, error) { return s.HasClaimableRegularWork(ctx, time.Now()) })
	actors, err := s.ArchivedExtractionActors(ctx, "batch", "attempt")
	must(t, err)
	if len(actors) != 1 || actors[0].ID != "agent" || !actors[0].Manual {
		t.Fatal("archive extraction actor was lost")
	}
	archived, manual, err := s.ArchiveDeliveryFlags(ctx, "task")
	must(t, err)
	if !archived || !manual {
		t.Fatal("archive flags were lost")
	}
	tasks, batches, err := s.RetryableInboxWork(ctx, "p")
	must(t, err)
	if len(tasks)+len(batches) != 0 {
		t.Fatal("queued work should not appear as a failed retry")
	}
	work, err := s.ReadInboxWorkSnapshot(ctx, "p")
	must(t, err)
	if work.ExtractionPending != 1 {
		t.Fatal("missing queued extraction")
	}
	failures, err := s.ReadInboxFailures(ctx, "p")
	must(t, err)
	if len(failures) != 0 {
		t.Fatal("queued row reported as a failure")
	}
	var msgCount int
	must(t, s.Reader().QueryRowContext(ctx, `SELECT msg_count FROM `+s.RawSessionDirectory()+` WHERE session_id='s'`).Scan(&msgCount))
	if msgCount != 1 {
		t.Fatal("incorrect raw session projection")
	}
	scope := CaptureArchiveScope{DatasetID: "d", SessionID: "s", AgentID: "agent", UserID: "user"}
	upper, err := s.ArchivedSessionUpper(ctx, scope)
	must(t, err)
	qa, traces, err := s.ArchivedSessionCounts(ctx, scope, upper)
	must(t, err)
	page, err := s.ReadArchivedSessionPage(ctx, scope, "capture_qa", upper, 1, 0)
	must(t, err)
	recent, err := s.RecentArchivedQA(ctx, "d", "s", "agent", "user")
	must(t, err)
	if upper != row || qa != 1 || traces != 0 || len(page) != 1 || len(recent) != 1 {
		t.Fatal("archive count or paging mismatch")
	}
	id, body, err := s.ArchivedSessionMessage(ctx, "d", "s", "agent", "user", "capture_qa", page[0].ArchiveID)
	must(t, err)
	if id != "entry" || body != recent[0].Body {
		t.Fatal("archive point read disagrees with timeline")
	}
}

func TestRecoverGatewayWorkUpgradesRetiredPushRows(t *testing.T) {
	s := openTestUnified(t)
	ctx := t.Context()
	must(t, s.WriteTx(ctx, func(tx *sql.Tx) error {
		return execSQL(ctx, tx, `INSERT INTO messages(task_id,entry_id,dataset_id,project_id,session_id,kind,capture_phase,
			delivery_purpose,extract_phase,extract_ready_at,extract_attempt_id,payload_json,meta_json,event_at,updated_at)
			VALUES ('waiting','q1','d','p','s1','capture_qa','saved','in_session_pending','in_session_waiting','2099','','{}','{}','',''),
			       ('finished','q2','d','p','s2','capture_qa','saved','in_session_pending','in_session_committed','','','{}','{"in_session_receipt_id":"receipt"}','',''),
			       ('issued','q3','d','p','s3','capture_qa','saved','in_session_pending','dispatched','','attempt','{}','{}','','')`)
	}))
	for range 2 {
		must(t, s.RecoverGatewayWork(ctx))
	}
	for _, want := range []struct {
		task, phase, receipt string
		unknown              bool
	}{
		{"waiting", "queued", "", false},
		{"finished", "succeeded", "receipt", false},
		{"issued", "dispatched", "", true},
	} {
		var purpose, phase, ready, receipt string
		var unknown bool
		must(t, s.Reader().QueryRowContext(ctx, `SELECT delivery_purpose,extract_phase,extract_ready_at,
			coalesce(json_extract(meta_json,'$.in_session_receipt_id'),''),extract_result_unknown FROM messages WHERE task_id=?`, want.task).
			Scan(&purpose, &phase, &ready, &receipt, &unknown))
		if purpose != "qa" || phase != want.phase || ready != "" || receipt != want.receipt || unknown != want.unknown {
			t.Fatalf("%s: purpose=%s phase=%s ready=%s receipt=%s unknown=%t", want.task, purpose, phase, ready, receipt, unknown)
		}
	}
}
