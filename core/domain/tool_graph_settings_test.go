package domain

import (
	"fmt"
	"slices"
	"testing"
	"time"
)

func TestToolGraphEffectiveFollowsAValidProjectOverride(t *testing.T) {
	for _, raw := range []string{"", " {}", "null", "{", `{"enabled":"true"}`, `{"enabled":null}`} {
		if ParseToolGraphEnabled(raw) != nil || !ToolGraphEffective(`{"enabled":true}`, raw) || ToolGraphEffective(raw, "") {
			t.Errorf("unexpected fallback for %q", raw)
		}
	}
	if ToolGraphEffective(`{"enabled":true}`, `{"enabled":false}`) ||
		!ToolGraphEffective(`{"enabled":false}`, `{"enabled":true}`) {
		t.Fatal("explicit project override did not take precedence")
	}
}

func TestDisableToolGraphPreservesUnstoredTracesAndArchiveSummary(t *testing.T) {
	s := newTestStore(t)
	ctx := t.Context()
	must(t, s.UpsertProject(ctx, Project{ID: "p", Name: "Project", DatasetID: "ds"}))
	const original = `{"content":{"origin_function":"Read"},"extract_mode":"tool_graph"}`
	const created = "2026-11-01T01:00:00.000000Z"
	must(t, execSQL(ctx, s.DB(), `INSERT INTO conversation
	 (id,project_id,dataset_id,agent_id,user_id,session_id,kind,status,extract_work_phase,payload_json,created_at)
	 VALUES ('legacy','p','ds','agent','user','session','capture_trace','pending','queued',?,?),
	 ('default','p','ds','agent','user','session','capture_trace','pending','not_required','{"content":"raw","extract_mode":"default"}',?),
	 ('unarchived','p','ds','agent','user','session','capture_trace','succeeded','not_required','{"content":"last copy"}',?)`,
		original, created, created, created))
	off := false
	must(t, s.UpdateToolGraphSettings(ctx, "", &off, "off"))
	must(t, s.UpdateToolGraphSettings(ctx, "", &off, "off-again"))
	assertArchivedToolTrace(t, s, "legacy")
	var status, phase, phaseAt, state, archivedAt, eventAt, payload string
	must(t, s.DB().QueryRowContext(ctx, `SELECT status,capture_phase,capture_phase_at,archive_state,archived_at,event_at,payload_json
	 FROM capture_messages WHERE id='legacy'`).Scan(&status, &phase, &phaseAt, &state, &archivedAt, &eventAt, &payload))
	if status != "succeeded" || phase != "historical_unknown" || phaseAt == "" || state != "available" ||
		archivedAt == "" || eventAt != created || payload != original {
		t.Fatalf("legacy archive: status=%s phase=%s phaseAt=%q state=%s archivedAt=%q eventAt=%q payload=%s",
			status, phase, phaseAt, state, archivedAt, eventAt, payload)
	}
	var count, traces int
	var start string
	must(t, s.DB().QueryRowContext(ctx, `SELECT archive_message_count,tool_calls,started_at FROM conversation
	 WHERE record_kind='archive_session' AND dataset_id='ds' AND agent_id='agent' AND user_id='user' AND session_id='session'`).Scan(&count, &traces, &start))
	if count != 1 || traces != 1 || start != created {
		t.Fatalf("archive summary: messages=%d traces=%d started=%s", count, traces, start)
	}
	var purpose string
	must(t, s.DB().QueryRowContext(ctx, `SELECT status,delivery_purpose,archive_state FROM capture_messages WHERE id='default'`).
		Scan(&status, &purpose, &state))
	if status != "pending" || purpose != "" || state != "" {
		t.Fatalf("default trace lost raw delivery: status=%s purpose=%q archive=%q", status, purpose, state)
	}
	for _, cutoff := range []string{"", "9999-01-01"} {
		pruned, err := s.PruneSucceededInboxPayloads(ctx, cutoff)
		must(t, err)
		must(t, s.DB().QueryRowContext(ctx, `SELECT payload_json FROM capture_messages WHERE id='unarchived'`).Scan(&payload))
		if pruned != 0 || payload != `{"content":"last copy"}` {
			t.Fatalf("prune cutoff %q discarded a sole trace copy: pruned=%d payload=%s", cutoff, pruned, payload)
		}
	}
}

func TestUpdateToolGraphSettingsDowngradesOnlyUnconfirmedEligibleTraces(t *testing.T) {
	s := newTestStore(t)
	ctx := t.Context()
	on, off := true, false
	must(t, s.UpsertProject(ctx, Project{ID: "p", Name: "Project", DatasetID: "ds"}))
	must(t, s.UpsertProject(ctx, Project{ID: "override", Name: "Override", DatasetID: "other", ToolGraphJSON: `{"enabled":true}`}))
	defaults, err := s.GetRegistryDefaults(ctx)
	must(t, err)

	type trace struct {
		id, project, status, phase, purpose, payload, archive string
		unknown                                               bool
	}
	for _, row := range []trace{
		{"pending", "p", "pending", "queued", "tool_evidence", "{}", "available", false},
		{"failed", "p", "failed", "failed", "tool_evidence", "{}", "available", false},
		{"running-ingest", "p", "processing", "awaiting_capture", "tool_evidence", "{}", "available", false},
		{"running-extraction", "p", "succeeded", "engine_started", "tool_evidence", "{}", "available", false},
		{"success", "p", "succeeded", "succeeded", "tool_evidence", "{}", "available", false},
		{"unknown", "p", "succeeded", "engine_started", "tool_evidence", "{}", "available", true},
		{"deleted", "p", "succeeded", "queued", "tool_evidence", "{}", "deleted", false},
		{"override-trace", "override", "succeeded", "queued", "tool_evidence", "{}", "available", false},
		{"legacy", "p", "failed", "queued", "", `{"extract_mode":"TOOL_GRAPH"}`, "available", false},
		{"invalid-json", "p", "pending", "queued", "", "{", "available", false},
	} {
		must(t, execSQL(ctx, s.DB(), `INSERT INTO conversation(
		 id,project_id,kind,status,capture_phase,capture_phase_at,receipt_status,extract_work_phase,delivery_purpose,payload_json,archive_state,
		 extract_result_unknown,extract_batch_id,extract_attempt_id,extract_target,extract_error,last_error,last_error_at)
		 VALUES(?,?,'capture_trace',?,'saved','saved-at','saved',?,?,?,?,?, 'batch','attempt','session','extract error','inbox error','failed-at')`,
			row.id, row.project, row.status, row.phase, row.purpose, row.payload, row.archive, row.unknown))
	}
	must(t, execSQL(ctx, s.DB(), `UPDATE conversation SET receipt_status='',entry_id='legacy-entry' WHERE id='legacy'`))
	must(t, s.UpdateToolGraphSettings(ctx, "", &off, "changed-at"))
	got, err := s.GetRegistryDefaults(ctx)
	must(t, err)
	if got.Revision != defaults.Revision+1 || ParseToolGraphConfig(got.ToolGraphJSON).ChangedAt != "changed-at" {
		t.Fatalf("atomic settings update: %+v", got)
	}
	for _, id := range []string{"pending", "failed", "legacy", "running-ingest"} {
		assertArchivedToolTrace(t, s, id)
		var status, capturePhase, at, lastError string
		must(t, s.DB().QueryRowContext(ctx, `SELECT status,capture_phase,capture_phase_at,last_error FROM conversation WHERE id=?`,
			id).Scan(&status, &capturePhase, &at, &lastError))
		wantStatus, wantError := "succeeded", ""
		if id == "running-ingest" {
			wantStatus, wantError = "processing", "inbox error"
		}
		if status != wantStatus || capturePhase != "saved" || at != "saved-at" || lastError != wantError {
			t.Errorf("%s: status=%s capture=%s at=%s error=%q", id, status, capturePhase, at, lastError)
		}
	}
	for _, row := range []struct{ id, purpose, phase string }{
		{"running-extraction", "archive_only", "engine_started"}, {"success", "tool_evidence", "succeeded"},
		{"unknown", "tool_evidence", "engine_started"}, {"deleted", "tool_evidence", "queued"},
		{"override-trace", "tool_evidence", "queued"}, {"invalid-json", "", "queued"},
	} {
		var purpose, phase, attempt string
		must(t, s.DB().QueryRowContext(ctx, `SELECT delivery_purpose,extract_work_phase,extract_attempt_id FROM conversation WHERE id=?`,
			row.id).Scan(&purpose, &phase, &attempt))
		if purpose != row.purpose || phase != row.phase || attempt != "attempt" {
			t.Errorf("%s: purpose=%s phase=%s attempt=%s", row.id, purpose, phase, attempt)
		}
	}
	must(t, s.UpdateToolGraphSettings(ctx, "", &off, "same-value"))
	same, err := s.GetRegistryDefaults(ctx)
	must(t, err)
	if same.Revision != got.Revision || same.ToolGraphJSON != got.ToolGraphJSON {
		t.Fatalf("same-value save changed defaults: %+v", same)
	}
	for project, want := range map[string]bool{"p": false, "override": true, "missing": false} {
		enabled, err := s.IsProjectToolGraphEnabled(ctx, project)
		must(t, err)
		if enabled != want {
			t.Errorf("project %s enabled=%v, want %v", project, enabled, want)
		}
	}
	wantError(t, s.UpdateToolGraphSettings(ctx, "", nil, ""), ErrInvalidArgument)
	wantError(t, s.UpdateToolGraphSettings(ctx, "missing", &on, ""), ErrNotFound)
	must(t, s.UpdateToolGraphSettings(ctx, "override", nil, "reset-at"))
	assertArchivedToolTrace(t, s, "override-trace")
}

func assertArchivedToolTrace(t *testing.T, s *Store, id string) {
	t.Helper()
	var purpose, phase, batch, attempt, target, errText string
	must(t, s.DB().QueryRowContext(t.Context(), `SELECT delivery_purpose,extract_work_phase,extract_batch_id,extract_attempt_id,extract_target,extract_error
	  FROM conversation WHERE id=?`, id).Scan(&purpose, &phase, &batch, &attempt, &target, &errText))
	if purpose != "archive_only" || phase != "not_required" || batch+attempt+target+errText != "" {
		t.Errorf("%s: purpose=%s phase=%s batch=%q attempt=%q target=%q error=%q", id, purpose, phase, batch, attempt, target, errText)
	}
}

func seedToolGraphGuardTrace(t *testing.T, s *Store, id, session, status, phase, batch string) CaptureInboxItem {
	t.Helper()
	item := CaptureInboxItem{ID: id, ProjectID: "p", DatasetID: "ds", SessionID: session, AgentID: "agent", Kind: "capture_trace"}
	must(t, execSQL(t.Context(), s.DB(), `INSERT INTO conversation
	 (id,project_id,dataset_id,session_id,agent_id,kind,entry_id,status,capture_phase,receipt_status,user_id,archive_state,
	  extract_work_phase,delivery_purpose,extract_batch_id,extract_target,extract_first_queued_at)
	 VALUES(?,?,?,?,?,?,?,?,'saved','saved','u','available',?,'tool_evidence',?,CASE WHEN ?='' THEN '' ELSE 'session' END,'2000-01-01')`,
		id, item.ProjectID, item.DatasetID, session, item.AgentID, item.Kind, id+"-entry", status, phase, batch, batch))
	return item
}

func TestDisabledToolGraphIgnoresStaleEvidenceAtSchedulePinAndClaim(t *testing.T) {
	s := newTestStore(t)
	ctx := t.Context()
	off := false
	must(t, s.UpsertProject(ctx, Project{ID: "p", Name: "Project", DatasetID: "ds"}))
	must(t, s.UpdateToolGraphSettings(ctx, "", &off, "disabled"))

	// Seed evidence after disabling, to exercise the live checks independently
	// of the settings write's cleanup.
	trace := seedToolGraphGuardTrace(t, s, "late", "mixed", "processing", "not_required", "")
	qa := seedCaptureQA(t, s, "p", "ds", "mixed", "qa")
	must(t, execSQL(ctx, s.DB(), `UPDATE conversation SET archive_state='available',payload_json='{"content":{"answer":"a"}}' WHERE id=?`, qa.ID))
	now := time.Now()
	ready, err := s.ScheduleSessionMaterial(ctx, qa, now, time.Hour, 2)
	must(t, err)
	if ready {
		t.Fatal("stale tool evidence counted toward automatic threshold")
	}
	ready, err = s.ScheduleSessionMaterial(ctx, trace, now, time.Hour, 1)
	must(t, err)
	if ready {
		t.Fatal("stale tool evidence scheduled the batch")
	}
	must(t, execSQL(ctx, s.DB(), `UPDATE conversation SET extract_work_phase='queued' WHERE id='late'`))
	_, err = s.ClaimMessageExtraction(ctx, []CaptureInboxItem{trace})
	wantError(t, err, ErrNotFound)
	must(t, s.MarkInboxSucceeded(ctx, trace.ID))
	must(t, s.MarkInboxSucceeded(ctx, qa.ID))

	seedToolGraphGuardTrace(t, s, "only", "only", "succeeded", "queued", "old-trace-only")
	must(t, execSQL(ctx, s.DB(), `UPDATE conversation SET extract_first_queued_at='1999-01-01' WHERE id='only'`))
	j, queued, err := s.EnqueueSessionFlushJob(ctx, "p", "ds", "mixed")
	must(t, err)
	if !queued {
		t.Fatal("QA batch not queued")
	}
	must(t, execSQL(ctx, s.DB(), `UPDATE conversation SET extract_batch_id=?,extract_target='session' WHERE id='late'`, j.ID))
	seedToolGraphGuardTrace(t, s, "unattached", "mixed", "succeeded", "not_required", "")
	claimed, err := s.ClaimNextSessionFlushExcludingDatasetsAt(ctx, nil, now.Add(time.Minute))
	must(t, err)
	if claimed.ID != j.ID || len(claimed.EntryIDs) != 1 || len(claimed.ToolEvidenceIDs) != 0 {
		t.Fatalf("claim should skip the trace-only batch and claim only QA: %+v", claimed)
	}
	assertArchivedToolTrace(t, s, "only")
	assertArchivedToolTrace(t, s, "late")
	var batch string
	must(t, s.DB().QueryRowContext(ctx, `SELECT extract_batch_id FROM conversation WHERE id='unattached'`).Scan(&batch))
	if batch != "" {
		t.Fatal("stale unbatched trace was pinned")
	}
	must(t, execSQL(ctx, s.DB(), `UPDATE conversation SET delivery_purpose='',extract_work_phase='historical_unknown',
	 archive_manual_requested_at='manual' WHERE id='only'`))
	_, queued, err = s.EnqueueSessionFlushJob(ctx, "p", "ds", "only")
	must(t, err)
	if queued {
		t.Fatal("closed settings queued a pure trace session-end")
	}
}

func TestDisabledToolGraphRetryCommitsTraceCleanupEvenWithoutQA(t *testing.T) {
	s := newTestStore(t)
	ctx := t.Context()
	off := false
	must(t, s.UpsertProject(ctx, Project{ID: "p", Name: "Project", DatasetID: "ds"}))
	must(t, s.UpdateToolGraphSettings(ctx, "", &off, "disabled"))
	seedToolGraphGuardTrace(t, s, "only", "only", "succeeded", "failed", "trace-only")
	_, err := s.RetrySessionFlushJob(ctx, "trace-only")
	wantError(t, err, ErrNotFound)
	assertArchivedToolTrace(t, s, "only")

	seedToolGraphGuardTrace(t, s, "mixed-trace", "mixed", "succeeded", "failed", "mixed")
	qa := seedCaptureQA(t, s, "p", "ds", "mixed", "mixed-qa")
	must(t, s.MarkInboxSucceeded(ctx, qa.ID))
	must(t, execSQL(ctx, s.DB(), `UPDATE conversation SET extract_work_phase='failed',extract_target='session',
	 extract_batch_id='mixed' WHERE id=?`, qa.ID))
	j, err := s.RetrySessionFlushJob(ctx, "mixed")
	must(t, err)
	if j.ID != "mixed" || j.Status != "pending" {
		t.Fatalf("QA did not retry: %+v", j)
	}
	assertArchivedToolTrace(t, s, "mixed-trace")
	claimed, err := s.ClaimNextSessionFlushExcludingDatasets(ctx, nil)
	must(t, err)
	hasWork, err := s.BeginSessionExtractionAttempt(ctx, &claimed)
	must(t, err)
	if !hasWork || !slices.Equal(claimed.EntryIDs, []string{"entry-mixed-qa"}) || len(claimed.ToolEvidenceIDs) != 0 {
		t.Fatalf("retry attempted unexpected members: %+v", claimed)
	}
}

func TestBeginSessionExtractionDetachesTraceAndEmptyAnchor(t *testing.T) {
	s := newTestStore(t)
	ctx := t.Context()
	off := false
	must(t, s.UpsertProject(ctx, Project{ID: "p", Name: "Project", DatasetID: "ds"}))
	seedToolGraphGuardTrace(t, s, "trace", "mixed", "succeeded", "queued", "mixed")
	must(t, execSQL(ctx, s.DB(), `INSERT INTO conversation
	 (id,project_id,dataset_id,session_id,kind,status,extract_batch_id,extract_work_phase,extract_target)
	 VALUES('anchor','p','ds','mixed','capture_qa','succeeded','mixed','queued','session_end')`))
	j, err := s.ClaimNextSessionFlushExcludingDatasets(ctx, nil)
	must(t, err)
	if len(j.EntryIDs) != 1 || len(j.ToolEvidenceIDs) != 1 {
		t.Fatalf("trace was not claimed: %+v", j)
	}
	must(t, s.UpdateToolGraphSettings(ctx, "p", &off, "disabled"))
	hasWork, err := s.BeginSessionExtractionAttempt(ctx, &j)
	must(t, err)
	if hasWork || len(j.EntryIDs) != 0 || len(j.ToolEvidenceIDs) != 0 {
		t.Fatalf("empty extraction was authorized: %+v", j)
	}
	assertArchivedToolTrace(t, s, "trace")
	_, err = getSessionFlushJobByID(ctx, s.DB(), j.ID)
	wantError(t, err, ErrNotFound)
	var phase, started string
	must(t, s.DB().QueryRowContext(ctx, `SELECT extract_work_phase,extract_request_started_at FROM conversation WHERE id='anchor'`).
		Scan(&phase, &started))
	if phase != "not_required" || started != "" {
		t.Fatalf("empty anchor left active: %s, %s", phase, started)
	}
}

func TestInFlightArchivedToolTraceDoesNotReenterFailedOrQueuedBatch(t *testing.T) {
	for _, result := range []string{"failed", "queued"} {
		t.Run(result, func(t *testing.T) {
			s := newTestStore(t)
			ctx := t.Context()
			off := false
			must(t, s.UpsertProject(ctx, Project{ID: "p", Name: "Project", DatasetID: "ds"}))
			seedToolGraphGuardTrace(t, s, "active", "s", "succeeded", "queued", "batch")
			job, err := s.ClaimNextSessionFlushExcludingDatasets(ctx, nil)
			must(t, err)
			must(t, s.BeginSessionExtractionRequest(ctx, job))
			must(t, s.MarkSessionExtractionDispatched(ctx, job))
			must(t, s.UpdateToolGraphSettings(ctx, "", &off, "disabled"))
			must(t, s.CompleteSessionExtraction(ctx, job, result, "failed operation", "", nil))
			assertArchivedToolTrace(t, s, "active")
		})
	}
}

func TestQueuedExtractionDetachesEvidenceWhenSettingsAreOff(t *testing.T) {
	s := newTestStore(t)
	ctx := t.Context()
	must(t, s.UpsertProject(ctx, Project{ID: "p", Name: "Project", DatasetID: "ds"}))
	seedToolGraphGuardTrace(t, s, "trace", "mixed", "succeeded", "queued", "mixed")
	qa := seedCaptureQA(t, s, "p", "ds", "mixed", "qa")
	must(t, s.MarkInboxSucceeded(ctx, qa.ID))
	must(t, execSQL(ctx, s.DB(), `UPDATE conversation SET extract_batch_id='mixed',extract_target='session',
	 extract_work_phase='queued' WHERE id=?`, qa.ID))
	job, err := s.ClaimNextSessionFlushExcludingDatasets(ctx, nil)
	must(t, err)
	ok, err := s.BeginSessionExtractionAttempt(ctx, &job)
	must(t, err)
	if !ok || !slices.Equal(job.ToolEvidenceIDs, []string{"trace-entry"}) {
		t.Fatalf("attempt did not pin tool evidence: %+v", job)
	}
	must(t, s.MarkSessionExtractionDispatched(ctx, job))
	must(t, s.MarkSessionExtractionEnginePhase(ctx, job, "engine_waiting"))
	must(t, execSQL(ctx, s.DB(), `UPDATE registry SET tool_graph_json='{"enabled":false}' WHERE record_kind='global'`))
	wantError(t, s.MarkSessionExtractionEnginePhase(ctx, job, "engine_started"), ErrToolGraphScopeRevoked)
	must(t, s.CompleteSessionExtraction(ctx, job, "queued", "", "", nil))
	assertArchivedToolTrace(t, s, "trace")
	var phase, attempt string
	must(t, s.DB().QueryRowContext(ctx, `SELECT extract_work_phase,extract_attempt_id FROM capture_messages WHERE id=?`, qa.ID).Scan(&phase, &attempt))
	if phase != "queued" || attempt != "" {
		t.Fatalf("QA was not requeued: phase=%s attempt=%q", phase, attempt)
	}
}

func TestUnknownImmediateToolTraceSurvivesArchiveDowngrade(t *testing.T) {
	s := newTestStore(t)
	ctx := t.Context()
	must(t, s.UpsertProject(ctx, Project{ID: "p", Name: "Project", DatasetID: "ds"}))
	trace := seedToolGraphGuardTrace(t, s, "trace", "mixed", "succeeded", "not_required", "")
	qa := seedCaptureQA(t, s, "p", "ds", "mixed", "qa")
	must(t, execSQL(ctx, s.DB(), `UPDATE conversation SET archive_state='available',payload_json='{"content":{"answer":"a"}}' WHERE id=?`, qa.ID))
	must(t, execSQL(ctx, s.DB(), `UPDATE conversation SET payload_json='{"extract_mode":"default"}' WHERE id=?`, trace.ID))
	job, err := s.ClaimMessageExtraction(ctx, []CaptureInboxItem{qa})
	must(t, err)
	ok, err := s.BeginSessionExtractionAttempt(ctx, &job)
	must(t, err)
	if !ok || !slices.Equal(job.ToolEvidenceIDs, []string{"trace-entry"}) {
		t.Fatalf("immediate attempt did not pin trace: %+v", job)
	}
	must(t, s.MarkSessionExtractionDispatched(ctx, job))
	must(t, s.MarkSessionExtractionEnginePhase(ctx, job, "engine_started"))
	off := false
	must(t, s.UpdateToolGraphSettings(ctx, "", &off, "off"))
	_, _, err = s.RecoverStaleProcessing(ctx)
	must(t, err)
	items, err := s.ListUnknownSessionExtractions(ctx, "p")
	must(t, err)
	index := slices.IndexFunc(items, func(item UnknownExtraction) bool { return item.EntryID == "trace-entry" })
	if len(items) != 2 || index < 0 {
		t.Fatalf("archived trace missing from recovery: %+v", items)
	}
	item := items[index]
	if item.BatchID != job.ID || item.AttemptID != job.AttemptID || item.Target != "message" || item.Mode != "default" {
		t.Fatalf("wrong persisted extraction membership: %+v", item)
	}
	must(t, s.ReconcileUnknownSessionExtraction(ctx, item, true, false))
	var purpose, phase, status string
	var unknown bool
	must(t, s.DB().QueryRowContext(ctx, `SELECT delivery_purpose,extract_work_phase,status,extract_result_unknown
	 FROM capture_messages WHERE id=?`, trace.ID).Scan(&purpose, &phase, &status, &unknown))
	if purpose != "archive_only" || phase != "succeeded" || status != "succeeded" || unknown {
		t.Fatalf("trace reconciliation: purpose=%s phase=%s status=%s unknown=%t", purpose, phase, status, unknown)
	}
}

func TestQueuedLegacyToolGraphChecksPolicyAtRequestBoundary(t *testing.T) {
	s := newTestStore(t)
	ctx := t.Context()
	off, on := false, true
	must(t, s.UpsertProject(ctx, Project{ID: "p", Name: "Project", DatasetID: "ds"}))
	item := seedToolGraphGuardTrace(t, s, "legacy", "s", "processing", "queued", "")
	must(t, execSQL(ctx, s.DB(), `UPDATE conversation SET delivery_purpose='',payload_json='{"extract_mode":"tool_graph"}' WHERE id=?`, item.ID))
	job, err := s.ClaimMessageExtraction(ctx, []CaptureInboxItem{item})
	must(t, err)
	must(t, s.UpdateToolGraphSettings(ctx, "", &off, "disabled"))
	must(t, s.UpdateToolGraphSettings(ctx, "", &on, "reenabled"))
	wantError(t, s.BeginSessionExtractionRequest(ctx, job), ErrToolGraphExtractionSkipped)
	assertArchivedToolTrace(t, s, item.ID)
}

func TestClaimedLegacyDefaultTraceStaysArchivedAfterReenable(t *testing.T) {
	s := newTestStore(t)
	ctx := t.Context()
	off, on := false, true
	must(t, s.UpsertProject(ctx, Project{ID: "p", Name: "Project", DatasetID: "ds"}))
	item := seedToolGraphGuardTrace(t, s, "legacy-default", "s", "succeeded", "queued", "legacy-batch")
	must(t, execSQL(ctx, s.DB(), `UPDATE conversation SET delivery_purpose='',payload_json='{"extract_mode":"default"}' WHERE id=?`, item.ID))
	j, err := s.ClaimNextSessionFlushExcludingDatasets(ctx, nil)
	must(t, err)
	if len(j.EntryIDs) != 1 {
		t.Fatalf("legacy trace was not claimed: %+v", j)
	}
	must(t, s.UpdateToolGraphSettings(ctx, "", &off, "disabled"))
	must(t, s.UpdateToolGraphSettings(ctx, "", &on, "reenabled"))
	hasWork, err := s.BeginSessionExtractionAttempt(ctx, &j)
	must(t, err)
	if hasWork || len(j.EntryIDs) != 0 {
		t.Fatalf("old trace returned to extraction: %+v", j)
	}
	assertArchivedToolTrace(t, s, item.ID)
}

func TestEnableToolGraphArchivesStaleTraceFromPreviouslyDisabledStore(t *testing.T) {
	s := newTestStore(t)
	ctx := t.Context()
	on := true
	must(t, s.UpsertProject(ctx, Project{ID: "p", Name: "Project", DatasetID: "ds"}))
	defaults, err := s.GetRegistryDefaults(ctx)
	must(t, err)
	defaults.ToolGraphJSON = `{"enabled":false}`
	must(t, s.UpsertRegistryDefaults(ctx, defaults))
	item := seedToolGraphGuardTrace(t, s, "legacy", "s", "succeeded", "queued", "old-batch")
	must(t, execSQL(ctx, s.DB(), `UPDATE conversation SET delivery_purpose='',payload_json='{"extract_mode":"default"}' WHERE id=?`, item.ID))
	_, err = s.ClaimNextSessionFlushExcludingDatasets(ctx, nil)
	wantError(t, err, ErrNotFound)
	must(t, s.UpdateToolGraphSettings(ctx, "", &on, "reenabled"))
	assertArchivedToolTrace(t, s, item.ID)
	_, queued, err := s.EnqueueSessionFlushJob(ctx, "p", "ds", "s")
	must(t, err)
	if queued {
		t.Fatal("enabling the setting resurrected a legacy trace-only batch")
	}
}

func TestToolGraphBackfillsLegacySkippedArchive(t *testing.T) {
	s := newTestStore(t)
	ctx := t.Context()
	must(t, s.UpsertProject(ctx, Project{ID: "p", Name: "Project", DatasetID: "ds"}))
	const payload = `{"content":{"origin_function":"Read"},"extract_mode":"tool_graph"}`
	const created = "2026-11-01T01:00:00.000000Z"
	must(t, execSQL(ctx, s.DB(), `INSERT INTO conversation
	 (id,project_id,dataset_id,agent_id,user_id,session_id,kind,status,delivery_purpose,
	  archive_state,receipt_status,capture_phase,entry_id,payload_json,created_at)
	 VALUES ('legacy','p','ds','agent','user','session','capture_trace','succeeded','archive_only','','','historical_unknown','',?,?),
	        ('pruned','p','ds','agent','user','session','capture_trace','succeeded','archive_only','','','historical_unknown','','{}',?),
	        ('empty','p','ds','agent','user','session','capture_trace','succeeded','archive_only','','','historical_unknown','','',?),
	        ('saved','p','ds','agent','user','session','capture_trace','succeeded','archive_only','','saved','saved','saved-entry',?,?),
	        ('deleted','p','ds','agent','user','session','capture_trace','succeeded','archive_only','deleted','','historical_unknown','',?,?)`,
		payload, created, created, created, payload, created, payload, created))

	type archiveSnapshot struct{ state, archivedAt, eventAt, phase, phaseAt, payload string }
	read := func(id string) (row archiveSnapshot) {
		t.Helper()
		must(t, s.DB().QueryRowContext(ctx, `SELECT archive_state,archived_at,event_at,capture_phase,capture_phase_at,payload_json
		 FROM capture_messages WHERE id=?`, id).Scan(&row.state, &row.archivedAt, &row.eventAt, &row.phase, &row.phaseAt, &row.payload))
		return
	}
	untouched := map[string]archiveSnapshot{}
	for _, id := range []string{"pruned", "empty", "saved", "deleted"} {
		untouched[id] = read(id)
	}
	off := false
	must(t, s.UpdateToolGraphSettings(ctx, "", &off, "off"))
	archived := read("legacy")
	if archived.state != "available" || archived.archivedAt == "" || archived.eventAt != created ||
		archived.phase != "historical_unknown" || archived.phaseAt == "" || archived.payload != payload {
		t.Fatalf("legacy trace backfill: %+v", archived)
	}
	must(t, s.UpdateToolGraphSettings(ctx, "", &off, "off-again"))
	for id, want := range untouched {
		if got := read(id); got != want {
			t.Errorf("ineligible trace %s changed: got %+v, want %+v", id, got, want)
		}
	}
	var messages, traces int
	must(t, s.DB().QueryRowContext(ctx, `SELECT archive_message_count,tool_calls FROM conversation
	 WHERE record_kind='archive_session' AND dataset_id='ds' AND agent_id='agent' AND user_id='user' AND session_id='session'`).Scan(&messages, &traces))
	if messages != 1 || traces != 1 {
		t.Fatalf("archive summary: messages=%d traces=%d", messages, traces)
	}
	_, err := s.PruneSucceededInboxPayloads(ctx, "9999-01-01")
	must(t, err)
	if got := read("legacy"); got != archived {
		t.Fatalf("legacy trace changed after a repeated update and pruning: got %+v, want %+v", got, archived)
	}
}

func TestToolGraphSessionEndRevokesLegacySavedTraceAtEngineStart(t *testing.T) {
	s := newTestStore(t)
	ctx := t.Context()
	must(t, s.UpsertProject(ctx, Project{ID: "p", Name: "Project", DatasetID: "ds"}))
	item := seedToolGraphGuardTrace(t, s, "legacy", "session", "succeeded", "not_required", "")
	must(t, execSQL(ctx, s.DB(), `UPDATE conversation SET delivery_purpose='',payload_json='{"extract_mode":"default"}' WHERE id=?`, item.ID))
	_, queued, err := s.EnqueueSessionFlushJob(ctx, "p", "ds", item.SessionID)
	must(t, err)
	if !queued {
		t.Fatal("legacy trace was not queued at session end")
	}
	job, err := s.ClaimNextSessionFlushExcludingDatasets(ctx, nil)
	must(t, err)
	hasWork, err := s.BeginSessionExtractionAttempt(ctx, &job)
	must(t, err)
	if !hasWork || !slices.Equal(job.EntryIDs, []string{"legacy-entry"}) || len(job.ToolEvidenceIDs) != 0 {
		t.Fatalf("expected a legacy trace outside ToolEvidenceIDs: %+v", job)
	}
	must(t, s.MarkSessionExtractionDispatched(ctx, job))
	must(t, s.MarkSessionExtractionEnginePhase(ctx, job, "engine_waiting"))
	off := false
	must(t, s.UpdateToolGraphSettings(ctx, "p", &off, "off"))
	wantError(t, s.MarkSessionExtractionEnginePhase(ctx, job, "engine_started"), ErrToolGraphScopeRevoked)
	must(t, s.CompleteSessionExtraction(ctx, job, "queued", "", "", nil))
	assertArchivedToolTrace(t, s, item.ID)
	var receipt, startedAt string
	must(t, s.DB().QueryRowContext(ctx, `SELECT receipt_status,extract_engine_started_at FROM capture_messages WHERE id=?`, item.ID).
		Scan(&receipt, &startedAt))
	if receipt != "saved" || startedAt != "" {
		t.Fatalf("legacy trace receipt=%s started=%q", receipt, startedAt)
	}
}

func TestSkipInboxToolGraphExtractionLeavesDeletedTraceUntouched(t *testing.T) {
	s := newTestStore(t)
	ctx := t.Context()
	must(t, execSQL(ctx, s.DB(), `INSERT INTO conversation
	 (id,kind,status,attempts,archive_state,delivery_purpose,extract_work_phase,capture_phase)
	 VALUES ('deleted-trace','capture_trace','processing',1,'deleted','tool_evidence','awaiting_capture','claimed')`))
	must(t, s.SkipInboxToolGraphExtraction(ctx, CaptureInboxItem{ID: "deleted-trace", Attempts: 1}))
	var archive, purpose, extractPhase, capturePhase string
	must(t, s.DB().QueryRowContext(ctx, `SELECT archive_state,delivery_purpose,extract_work_phase,capture_phase
	 FROM capture_messages WHERE id='deleted-trace'`).Scan(&archive, &purpose, &extractPhase, &capturePhase))
	if archive != "deleted" || purpose != "tool_evidence" || extractPhase != "awaiting_capture" || capturePhase != "claimed" {
		t.Fatalf("deleted trace changed: archive=%q purpose=%q extraction=%q capture=%q", archive, purpose, extractPhase, capturePhase)
	}
}

func TestMessageExtractionTransientBackoffAfterTraceDetaches(t *testing.T) {
	s := newTestStore(t)
	ctx := t.Context()
	must(t, s.UpsertProject(ctx, Project{ID: "p", Name: "Project", DatasetID: "ds"}))
	trace := seedToolGraphGuardTrace(t, s, "trace", "mixed", "succeeded", "not_required", "")
	qa := seedCaptureQA(t, s, "p", "ds", "mixed", "qa")
	must(t, execSQL(ctx, s.DB(), `UPDATE conversation SET archive_state='available',payload_json='{"content":{"answer":"a"}}' WHERE id=?`, qa.ID))
	must(t, execSQL(ctx, s.DB(), `UPDATE conversation SET payload_json='{"extract_mode":"default"}' WHERE id=?`, trace.ID))
	job, err := s.ClaimMessageExtraction(ctx, []CaptureInboxItem{qa})
	must(t, err)
	if !slices.Equal(job.ToolEvidenceIDs, []string{"trace-entry"}) {
		t.Fatal(job)
	}
	now := time.Now().UTC().Truncate(time.Microsecond)
	for i, delay := range []time.Duration{30 * time.Second, 2 * time.Minute, 10 * time.Minute} {
		ok, err := s.BeginSessionExtractionAttempt(ctx, &job)
		must(t, err)
		if !ok {
			t.Fatal(job)
		}
		must(t, s.MarkSessionExtractionDispatched(ctx, job))
		if i == 0 {
			off := false
			must(t, s.UpdateToolGraphSettings(ctx, "", &off, "off"))
		}
		deferred, err := s.DeferTransientSessionExtraction(ctx, job, now, "502", "")
		must(t, err)
		if !deferred {
			t.Fatal(job)
		}
		assertArchivedToolTrace(t, s, trace.ID)
		var ready string
		must(t, s.DB().QueryRowContext(ctx, `SELECT extract_ready_at FROM conversation WHERE id=?`, qa.ID).Scan(&ready))
		if ready != FormatUTCMicro(now.Add(delay)) {
			t.Fatalf("retry %d ready at %s, expected %s", i+1, ready, FormatUTCMicro(now.Add(delay)))
		}
		must(t, execSQL(ctx, s.DB(), `UPDATE conversation SET extract_ready_at=? WHERE id=?`, FormatUTCMicro(now.Add(-time.Minute)), qa.ID))
		qa, err = s.ClaimNextInboxItem(ctx)
		must(t, err)
		prior := job
		job, err = s.ClaimMessageExtraction(ctx, []CaptureInboxItem{qa})
		must(t, err)
		if job.ID != prior.ID || job.PreviousAttemptID != prior.AttemptID || job.LastError != fmt.Sprintf("transient_retry_%d: 502", i+1) ||
			len(job.ToolEvidenceIDs) != 0 || !slices.Equal(job.EntryIDs, []string{"entry-qa"}) {
			t.Fatal(job)
		}
	}
	deferred, err := s.DeferTransientSessionExtraction(ctx, job, now, "502", "")
	must(t, err)
	if deferred {
		t.Fatal("retry budget was extended")
	}
}

func TestMessageExtractionTransientBackoffCancelsRemovedProject(t *testing.T) {
	s := newTestStore(t)
	ctx := t.Context()
	must(t, s.UpsertProject(ctx, Project{ID: "p", Name: "Project", DatasetID: "ds"}))
	qa := seedCaptureQA(t, s, "p", "ds", "mixed", "qa")
	job, err := s.ClaimMessageExtraction(ctx, []CaptureInboxItem{qa})
	must(t, err)
	must(t, s.BeginSessionExtractionRequest(ctx, job))
	must(t, s.MarkSessionExtractionDispatched(ctx, job))
	must(t, s.DeleteProject(ctx, "p"))
	deferred, err := s.DeferTransientSessionExtraction(ctx, job, time.Now(), "502", "")
	must(t, err)
	var status, phase, ready string
	must(t, s.DB().QueryRowContext(ctx, `SELECT status,extract_work_phase,extract_ready_at FROM conversation WHERE id=?`, qa.ID).
		Scan(&status, &phase, &ready))
	if !deferred || status != "cancelled_project_removed" || phase != status || ready != "" {
		t.Fatal(deferred, status, phase, ready)
	}
}

func TestSessionBatchTransientBackoffCancelsRemovedProject(t *testing.T) {
	s, base := openSchedulerRegressionStore(t)
	ctx := t.Context()
	qa := seedSchedulerQA(t, s, base, "qa", "answer")
	now := base.Add(25 * time.Hour)
	job, err := s.ClaimNextSessionFlushExcludingDatasetsAt(ctx, nil, now)
	must(t, err)
	must(t, s.BeginSessionExtractionRequest(ctx, job))
	must(t, s.MarkSessionExtractionDispatched(ctx, job))

	readState := func() (target, status, phase, ready string) {
		t.Helper()
		must(t, s.DB().QueryRowContext(ctx, `SELECT extract_target,status,extract_work_phase,extract_ready_at
			FROM conversation WHERE id=?`, qa.ID).Scan(&target, &status, &phase, &ready))
		return
	}
	target, status, phase, ready := readState()
	if target != "session" || status != "succeeded" || phase != "dispatched" || ready == "" {
		t.Fatalf("before removal: target=%q status=%q phase=%q ready=%q", target, status, phase, ready)
	}

	must(t, s.DeleteProject(ctx, qa.ProjectID))
	deferred, err := s.DeferTransientSessionExtraction(ctx, job, now, "502", "")
	must(t, err)
	_, status, phase, ready = readState()
	if !deferred || status != "succeeded" || phase != "cancelled_project_removed" || ready != "" {
		t.Fatalf("after removal: deferred=%t status=%q phase=%q ready=%q", deferred, status, phase, ready)
	}
}
