package domain

import (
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
