package domain

import (
	"database/sql"
	"errors"
	"os"
	"path/filepath"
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
	checkBool(true, func() (bool, error) { return s.IsManagedProjectDataset(ctx, "d") })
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

func TestClampDeferredExtractionsAndBackoffIsolation(t *testing.T) {
	s := openTestUnified(t)
	ctx := t.Context()
	now := time.Date(2026, 12, 6, 15, 0, 0, 0, time.UTC)
	fmtTime := func(d time.Duration) string { return FormatUTCMicro(now.Add(d)) }

	must(t, s.WriteTx(ctx, func(tx *sql.Tx) error {
		return execSQL(ctx, tx, `INSERT INTO messages(task_id,entry_id,dataset_id,project_id,session_id,agent_id,user_id,
			kind,delivery_purpose,archive_state,capture_phase,extract_phase,extract_ready_at,payload_json,meta_json,event_at,updated_at) VALUES
			('idle-expired','e1','d','p','s-idle','a','u','capture_qa','qa','available','saved','queued',?,'{}','{"automatic":1}',?,?),
			('trace-recent-qa','e2','d','p','s-trace','a','u','capture_qa','qa','available','saved','queued',?,'{}','{"automatic":1}',?,?),
			('trace-recent-tr','e3','d','p','s-trace','a','u','capture_trace','tool_evidence','available','saved','reviewed_empty','','{}','{"automatic":1}',?,?),
			('fallback-qa1','e4','d','p','s-fallback','a','u','capture_qa','qa','available','saved','queued',?,'{}','{"automatic":1}',?,?),
			('fallback-qa2','e5','d','p','s-fallback','a','u','capture_qa','qa','available','saved','queued',?,'{}','{"automatic":1}',?,?),
			('batch-1','e6','d','p','s-batch','a','u','capture_qa','qa','available','saved','queued',?,'{}','{"automatic":1}',?,?),
			('batch-2','e7','d','p','s-batch','a','u','capture_qa','qa','available','saved','queued',?,'{}','{"automatic":1}',?,?),
			('batch-3','e8','d','p','s-batch','a','u','capture_qa','qa','available','saved','queued',?,'{}','{"automatic":1}',?,?),
			('backoff-row','e9','d','p','s-backoff','a','u','capture_qa','qa','available','saved','retry_backoff',?,'{}','{"automatic":1}',?,?),
			('manual-row','e10','d','p','s-manual','a','u','capture_qa','qa','available','saved','queued',?,'{}','{"automatic":1,"manual_requested_at":"2026-12-06T14:00:00.000000Z"}',?,?)`,
			fmtTime(23*time.Hour), fmtTime(-40*time.Minute), fmtTime(-40*time.Minute),
			fmtTime(23*time.Hour), fmtTime(-10*time.Minute), fmtTime(-10*time.Minute),
			fmtTime(-5*time.Minute), fmtTime(-5*time.Minute),
			fmtTime(22*time.Hour), fmtTime(-110*time.Minute), fmtTime(-110*time.Minute),
			fmtTime(22*time.Hour), fmtTime(-5*time.Minute), fmtTime(-5*time.Minute),
			fmtTime(23*time.Hour), fmtTime(-3*time.Minute), fmtTime(-3*time.Minute),
			fmtTime(23*time.Hour), fmtTime(-2*time.Minute), fmtTime(-2*time.Minute),
			fmtTime(23*time.Hour), fmtTime(-1*time.Minute), fmtTime(-1*time.Minute),
			fmtTime(10*time.Minute), fmtTime(-60*time.Minute), fmtTime(-60*time.Minute),
			fmtTime(5*time.Hour), fmtTime(-60*time.Minute), fmtTime(-60*time.Minute),
		)
	}))

	policy := SessionExtractPolicy{Idle: 30 * time.Minute, Fallback: 2 * time.Hour, BatchQAs: 3}
	clamped, released, err := s.ClampDeferredExtractions(ctx, policy, now)
	must(t, err)
	if clamped != 3 || released != 4 {
		t.Fatalf("first clamp = (clamped=%d, released=%d), want (3, 4)", clamped, released)
	}

	readReady := func(task string) (string, string) {
		t.Helper()
		var phase, ready string
		must(t, s.Reader().QueryRowContext(ctx, `SELECT extract_phase, extract_ready_at FROM messages WHERE task_id=?`, task).Scan(&phase, &ready))
		return phase, ready
	}
	if _, ready := readReady("idle-expired"); ready != "" {
		t.Fatalf("idle-expired ready = %q, want empty", ready)
	}
	if _, ready := readReady("trace-recent-qa"); ready != fmtTime(25*time.Minute) {
		t.Fatalf("trace-recent-qa ready = %q, want %q (last trace + 30m)", ready, fmtTime(25*time.Minute))
	}
	for _, id := range []string{"fallback-qa1", "fallback-qa2"} {
		if _, ready := readReady(id); ready != fmtTime(10*time.Minute) {
			t.Fatalf("%s ready = %q, want %q (first QA + 2h cap)", id, ready, fmtTime(10*time.Minute))
		}
	}
	for _, id := range []string{"batch-1", "batch-2", "batch-3"} {
		if _, ready := readReady(id); ready != "" {
			t.Fatalf("%s ready = %q, want empty (batch threshold)", id, ready)
		}
	}
	if phase, ready := readReady("backoff-row"); phase != "retry_backoff" || ready != fmtTime(10*time.Minute) {
		t.Fatalf("retry_backoff row modified: phase=%q ready=%q", phase, ready)
	}
	if _, ready := readReady("manual-row"); ready != fmtTime(5*time.Hour) {
		t.Fatalf("manual row modified: ready=%q", ready)
	}

	// Second call at the same timestamp must be idempotent.
	clamped2, released2, err := s.ClampDeferredExtractions(ctx, policy, now)
	must(t, err)
	if clamped2 != 0 || released2 != 0 {
		t.Fatalf("second clamp not idempotent: (%d, %d)", clamped2, released2)
	}
}

func TestResolveGatewayProjectSymlinksAndSessionBindingIsolation(t *testing.T) {
	s := openTestUnified(t)
	ctx := t.Context()

	base := t.TempDir()
	realProj := filepath.Join(base, "real-proj")
	must(t, os.MkdirAll(filepath.Join(realProj, "nested"), 0o700))
	symProj := filepath.Join(base, "sym-proj")
	must(t, os.Symlink(realProj, symProj))
	unmanaged := filepath.Join(base, "unmanaged")
	must(t, os.MkdirAll(unmanaged, 0o700))

	must(t, s.UpsertProject(ctx, Project{
		ID: "proj-real", DatasetID: "ds-real", Name: "Real Project", Aliases: []string{realProj},
	}))
	// Also test synthetic non-existent paths like /workspace/a and /tmp/proj-synth.
	must(t, s.UpsertProject(ctx, Project{
		ID: "proj-synth", DatasetID: "ds-synth", Name: "Synth Project", Aliases: []string{"/workspace/a", "/tmp/proj-synth"},
	}))
	// Seed a legacy un-canonicalized row directly via SQL (e.g. symlink stored in root_path).
	legacyReal := filepath.Join(base, "legacy-real")
	must(t, os.MkdirAll(legacyReal, 0o700))
	legacySym := filepath.Join(base, "legacy-sym")
	must(t, os.Symlink(legacyReal, legacySym))
	must(t, execSQL(ctx, s.Writer(), `INSERT INTO projects(dataset_id,id,kind,name,root_path,aliases_json,status,created_at,updated_at)
		VALUES('ds-legacy','proj-legacy','project','Legacy',?,'[]','active','','')`, legacySym))

	// Seed an active session_binding to proj-real.
	const bindingKey = `["agent-1", "sess-1"]`
	const sessionID = "sess-1"
	must(t, s.UpsertSessionBinding(ctx, bindingKey, "proj-real", 100))

	// 1. Symlinked workspace (including non-existent descendant) resolves to proj-real.
	for _, queryPath := range []string{
		symProj,
		filepath.Join(symProj, "nested"),
		filepath.Join(symProj, "does-not-exist", "leaf"),
	} {
		got, err := s.ResolveGatewayProject(ctx, "", queryPath, bindingKey, sessionID)
		must(t, err)
		if got.ID != "proj-real" {
			t.Fatalf("ResolveGatewayProject(%q) = %q, want proj-real", queryPath, got.ID)
		}
	}

	// 2. Legacy symlinked root_path matches when queried by real path.
	gotLegacy, err := s.MatchProjectByPath(ctx, filepath.Join(legacyReal, "child"))
	must(t, err)
	if gotLegacy.ID != "proj-legacy" {
		t.Fatalf("legacy real path resolved to %q, want proj-legacy", gotLegacy.ID)
	}

	// 3. Synthetic non-existent paths remain matchable.
	for _, queryPath := range []string{"/workspace/a", "/workspace/a/sub", "/tmp/proj-synth/sub"} {
		got, err := s.MatchProjectByPath(ctx, queryPath)
		must(t, err)
		if got.ID != "proj-synth" {
			t.Fatalf("MatchProjectByPath(%q) = %q, want proj-synth", queryPath, got.ID)
		}
	}

	// 4. Non-empty unmanaged or relative workspace MUST NOT fall back to session_binding.
	for _, unmatched := range []string{unmanaged, "/unmanaged/other", "relative/path"} {
		if got, err := s.ResolveGatewayProject(ctx, "", unmatched, bindingKey, sessionID); !errors.Is(err, ErrNotFound) {
			t.Fatalf("ResolveGatewayProject(workspace=%q) = (%q, %v), want ErrNotFound without session_binding fallback", unmatched, got.ID, err)
		}
	}

	// 5. Empty or whitespace-only workspace with empty id DOES fall back to session_binding.
	for _, emptyWS := range []string{"", "   "} {
		got, err := s.ResolveGatewayProject(ctx, "", emptyWS, bindingKey, sessionID)
		must(t, err)
		if got.ID != "proj-real" {
			t.Fatalf("ResolveGatewayProject(empty workspace=%q) = %q, want proj-real via session_binding", emptyWS, got.ID)
		}
	}
}
