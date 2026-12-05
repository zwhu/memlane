package domain

import (
	"context"
	"database/sql"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func insertSavedCaptureForScheduler(t *testing.T, s *Store, projectID, datasetID, sessionID, msgID, kind, purpose, eventAt, payload string) CaptureInboxItem {
	t.Helper()
	ctx := context.Background()
	entryID := "entry-" + sessionID + "-" + msgID
	item := CaptureInboxItem{
		ID:          "inbox-" + sessionID + "-" + msgID,
		ProjectID:   projectID,
		DatasetID:   datasetID,
		AgentID:     "claude-code",
		SessionID:   sessionID,
		MessageID:   msgID,
		CaptureKey:  "ck-" + sessionID + "-" + msgID,
		Kind:        kind,
		PayloadJSON: payload,
		Status:      "pending",
		CreatedAt:   eventAt,
		UpdatedAt:   eventAt,
	}
	res, err := s.ReserveAndEnqueueCapture(ctx, EnqueueCaptureInput{
		Receipt: CaptureReceipt{
			CaptureKey:    item.CaptureKey,
			UserID:        "u1",
			DatasetID:     datasetID,
			SessionID:     sessionID,
			MessageID:     msgID,
			PayloadSHA256: "sha-" + msgID,
			EntryType:     kind,
			Status:        "pending",
			UpdatedAt:     eventAt,
		},
		Inbox: item,
		Archive: &CaptureArchiveInput{
			EventAt:         eventAt,
			DeliveryPurpose: purpose,
		},
	})
	if err != nil {
		t.Fatalf("ReserveAndEnqueueCapture(%s): %v", msgID, err)
	}
	claimed, err := s.ClaimNextInboxItemExcludingDatasets(ctx, nil)
	if err != nil {
		t.Fatalf("ClaimNextInboxItem(%s): %v", msgID, err)
	}
	if claimed.ID != res.InboxItem.ID {
		t.Fatalf("claimed %q, want %q", claimed.ID, res.InboxItem.ID)
	}
	if err := s.ConfirmCaptureStored(ctx, claimed, entryID, ""); err != nil {
		t.Fatalf("ConfirmCaptureStored(%s): %v", msgID, err)
	}
	return claimed
}

func finishScheduledInboxItem(t *testing.T, s *Store, item CaptureInboxItem) {
	t.Helper()
	if _, err := s.transitionInboxItem(context.Background(), item.ID, "processing", "succeeded", ""); err != nil {
		t.Fatalf("transitionInboxItem(%s): %v", item.ID, err)
	}
}

func TestSessionFlushSchedulerPureRankingAndQuantumSlicing(t *testing.T) {
	now := time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)
	policy := DefaultSessionFlushQuantum()

	// Size tiers: S (<=4 QA, <=20 entries, <=24KiB), M (<=16 QA, <=48 entries, <=48KiB), L (above)
	tierS := flushCandidate{
		Job:     SessionFlushJob{ID: "s", QueuedAt: FormatUTCMicro(now.Add(-1 * time.Minute)), CreatedAt: FormatUTCMicro(now.Add(-1 * time.Minute))},
		QACount: 2, QABytes: 4096,
	}
	tierM := flushCandidate{
		Job:     SessionFlushJob{ID: "m", QueuedAt: FormatUTCMicro(now.Add(-2 * time.Minute)), CreatedAt: FormatUTCMicro(now.Add(-2 * time.Minute))},
		QACount: 10, QABytes: 16384,
	}
	tierL := flushCandidate{
		Job:     SessionFlushJob{ID: "l", FirstQueuedAt: FormatUTCMicro(now.Add(-3 * time.Hour)), QueuedAt: FormatUTCMicro(now.Add(-1 * time.Minute)), CreatedAt: FormatUTCMicro(now.Add(-3 * time.Hour))},
		QACount: 40, QABytes: 64 * 1024,
	}
	if got := candidateSizeTier(tierS, policy); got != 0 {
		t.Fatalf("tierS=%d, want 0", got)
	}
	if got := candidateSizeTier(tierM, policy); got != 1 {
		t.Fatalf("tierM=%d, want 1", got)
	}
	if got := candidateSizeTier(tierL, policy); got != 2 {
		t.Fatalf("tierL=%d, want 2", got)
	}
	// Long session started 3h ago but queued only 1m ago MUST NOT age into starvationClass 0.
	if got := candidateStarvationClass(tierL, now, policy); got != 1 {
		t.Fatalf("recently queued long session starvationClass=%d, want 1", got)
	}
	best, ok := selectBestFlushCandidate([]flushCandidate{tierL, tierM, tierS}, now, policy)
	if !ok || best.Job.ID != "s" {
		t.Fatalf("selectBestFlushCandidate got %q (ok=%v), want s", best.Job.ID, ok)
	}

	// Continuation aging: in-progress batch with LastProgressAt >= 5m ago preempts Tier S.
	agedCont := flushCandidate{
		Job: SessionFlushJob{
			ID:             "cont",
			QueuedAt:       FormatUTCMicro(now.Add(-10 * time.Minute)),
			LastProgressAt: FormatUTCMicro(now.Add(-6 * time.Minute)),
			CreatedAt:      FormatUTCMicro(now.Add(-20 * time.Minute)),
		},
		BatchMaxSliceIndex: 1,
		QACount:            32, QABytes: 64 * 1024,
	}
	best, ok = selectBestFlushCandidate([]flushCandidate{tierS, agedCont}, now, policy)
	if !ok || best.Job.ID != "cont" {
		t.Fatalf("aged continuation should preempt tierS, got %q", best.Job.ID)
	}

	// Turn-atomic quantum slicing: first row always selected even if oversized.
	oversized := []quantumRow{
		{RowID: 1, Kind: "capture_qa", AgentID: "a", UserID: "u", EventAt: "t1", PayloadBytes: 100 * 1024},
		{RowID: 2, Kind: "capture_qa", AgentID: "a", UserID: "u", EventAt: "t2", PayloadBytes: 1024},
	}
	sel := selectQuantumRows(oversized, nil, policy)
	if len(sel) != 1 || sel[0].RowID != 1 {
		t.Fatalf("oversized first turn selection got %v, want [row 1]", sel)
	}
}

func TestSessionFlushStrictFIFOWithInterleavedOtherSession(t *testing.T) {
	ctx := context.Background()
	s, err := OpenStore(filepath.Join(t.TempDir(), "memlane.sqlite3"))
	if err != nil {
		t.Fatalf("OpenStore: %v", err)
	}
	defer s.Close()

	if err := s.UpsertProject(ctx, Project{ID: "p1", Name: "P1", DatasetID: "ds1", ToolGraphJSON: `{"enabled":true}`}); err != nil {
		t.Fatalf("UpsertProject: %v", err)
	}

	base := time.Date(2026, 12, 3, 10, 0, 0, 0, time.UTC)
	qaPayload := func(i int) string {
		return fmt.Sprintf(`{"content":{"question":"q%d","answer":"a%d"}}`, i, i)
	}
	tracePayload := func(i int) string {
		return fmt.Sprintf(`{"content":{"origin_function":"Read","idx":%d}}`, i)
	}

	// 1) Long session B1: 40 QAs + 2 tool_evidence traces before QA 1 and QA 20.
	tr1 := insertSavedCaptureForScheduler(t, s, "p1", "ds1", "sess-long", "tr-b1-1", "capture_trace", "tool_evidence", FormatUTCMicro(base.Add(1*time.Second)), tracePayload(1))
	finishScheduledInboxItem(t, s, tr1)
	for i := 1; i <= 40; i++ {
		if i == 20 {
			tr2 := insertSavedCaptureForScheduler(t, s, "p1", "ds1", "sess-long", "tr-b1-20", "capture_trace", "tool_evidence", FormatUTCMicro(base.Add(time.Duration(i*10-1)*time.Second)), tracePayload(20))
			finishScheduledInboxItem(t, s, tr2)
		}
		item := insertSavedCaptureForScheduler(t, s, "p1", "ds1", "sess-long", fmt.Sprintf("b1-qa-%02d", i), "capture_qa", "qa", FormatUTCMicro(base.Add(time.Duration(i*10)*time.Second)), qaPayload(i))
		if _, err := s.ScheduleSessionMaterial(ctx, item, base.Add(time.Duration(i*10)*time.Second), 24*time.Hour, 150); err != nil {
			t.Fatalf("ScheduleSessionMaterial B1-%d: %v", i, err)
		}
		finishScheduledInboxItem(t, s, item)
	}

	// Trigger SessionEnd so B1 is queued and claim slice 1 to seal B1.
	tStart := base.Add(10 * time.Minute)
	if _, _, err := s.EnqueueSessionFlushJob(ctx, "p1", "ds1", "sess-long"); err != nil {
		t.Fatalf("EnqueueSessionFlushJob B1: %v", err)
	}
	quantum := SessionFlushQuantum{MaxQAs: 16, MaxEntries: 48, MaxBytes: 48 * 1024, AgingThreshold: 15 * time.Minute, ContinuationAgingThreshold: 5 * time.Minute}
	job1, err := s.ClaimNextSessionFlushExcludingDatasetsWithQuantum(ctx, nil, tStart, quantum)
	if err != nil {
		t.Fatalf("claim B1 slice 1: %v", err)
	}
	if job1.SessionID != "sess-long" || job1.SliceIndex != 1 || job1.PendingQACount != 16 {
		t.Fatalf("B1 slice 1 got session=%s slice=%d qa=%d, want sess-long slice=1 qa=16", job1.SessionID, job1.SliceIndex, job1.PendingQACount)
	}
	if !slices.Contains(job1.ToolEvidenceIDs, "entry-sess-long-tr-b1-1") {
		t.Fatalf("B1 slice 1 should include tr-b1-1, got %v", job1.ToolEvidenceIDs)
	}
	if slices.Contains(job1.ToolEvidenceIDs, "entry-sess-long-tr-b1-20") {
		t.Fatalf("B1 slice 1 must not steal tr-b1-20, got %v", job1.ToolEvidenceIDs)
	}

	// 2) While B1 is sealed/running, new QAs + trace arrive for sess-long -> must open new batch B2.
	trB2 := insertSavedCaptureForScheduler(t, s, "p1", "ds1", "sess-long", "tr-b2-1", "capture_trace", "tool_evidence", FormatUTCMicro(base.Add(500*time.Second)), tracePayload(99))
	finishScheduledInboxItem(t, s, trB2)
	for i := 1; i <= 2; i++ {
		item := insertSavedCaptureForScheduler(t, s, "p1", "ds1", "sess-long", fmt.Sprintf("b2-qa-%d", i), "capture_qa", "qa", FormatUTCMicro(base.Add(time.Duration(500+i*10)*time.Second)), qaPayload(100+i))
		if _, err := s.ScheduleSessionMaterial(ctx, item, tStart.Add(time.Duration(i)*time.Second), 24*time.Hour, 150); err != nil {
			t.Fatalf("ScheduleSessionMaterial B2-%d: %v", i, err)
		}
		finishScheduledInboxItem(t, s, item)
	}

	// Complete B1 slice 1.
	if err := s.CompleteSessionExtraction(ctx, job1, "succeeded", "", "run-1", job1.EntryIDs); err != nil {
		t.Fatalf("CompleteSessionExtraction B1 slice 1: %v", err)
	}

	// SessionEnd promotes both B1 remaining slices and B2 to queued.
	if _, _, err := s.EnqueueSessionFlushJob(ctx, "p1", "ds1", "sess-long"); err != nil {
		t.Fatalf("EnqueueSessionFlushJob B1+B2: %v", err)
	}

	// 3) Another short session S_other arrives in the same project/dataset.
	for i := 1; i <= 2; i++ {
		item := insertSavedCaptureForScheduler(t, s, "p1", "ds1", "sess-short", fmt.Sprintf("s-qa-%d", i), "capture_qa", "qa", FormatUTCMicro(tStart.Add(time.Duration(20+i)*time.Second)), qaPayload(200+i))
		if _, err := s.ScheduleSessionMaterial(ctx, item, tStart.Add(time.Duration(20+i)*time.Second), 24*time.Hour, 150); err != nil {
			t.Fatalf("ScheduleSessionMaterial S_other-%d: %v", i, err)
		}
		finishScheduledInboxItem(t, s, item)
	}
	if _, _, err := s.EnqueueSessionFlushJob(ctx, "p1", "ds1", "sess-short"); err != nil {
		t.Fatalf("EnqueueSessionFlushJob S_other: %v", err)
	}

	// Next claim MUST pick S_other (cross-session interleaving allowed; B2 blocked by strict FIFO behind B1).
	tNext := tStart.Add(30 * time.Second)
	jobShort, err := s.ClaimNextSessionFlushExcludingDatasetsWithQuantum(ctx, nil, tNext, quantum)
	if err != nil {
		t.Fatalf("claim S_other: %v", err)
	}
	if jobShort.SessionID != "sess-short" {
		t.Fatalf("expected S_other to interleave before B1 slice 2 / B2, got session=%s batch=%s", jobShort.SessionID, jobShort.ID)
	}
	if err := s.CompleteSessionExtraction(ctx, jobShort, "succeeded", "", "run-short", jobShort.EntryIDs); err != nil {
		t.Fatalf("CompleteSessionExtraction S_other: %v", err)
	}

	// Next claims MUST finish B1 slices 2 and 3 before B2!
	job2, err := s.ClaimNextSessionFlushExcludingDatasetsWithQuantum(ctx, nil, tNext.Add(10*time.Second), quantum)
	if err != nil {
		t.Fatalf("claim B1 slice 2: %v", err)
	}
	if job2.ID != job1.ID || job2.SliceIndex != 2 || job2.PendingQACount != 16 {
		t.Fatalf("expected B1 slice 2, got batch=%s (want %s) slice=%d qa=%d", job2.ID, job1.ID, job2.SliceIndex, job2.PendingQACount)
	}
	if !slices.Contains(job2.ToolEvidenceIDs, "entry-sess-long-tr-b1-20") {
		t.Fatalf("B1 slice 2 should include tr-b1-20, got %v", job2.ToolEvidenceIDs)
	}
	if slices.Contains(job2.ToolEvidenceIDs, "entry-sess-long-tr-b2-1") {
		t.Fatalf("B1 slice 2 must not steal B2 trace, got %v", job2.ToolEvidenceIDs)
	}
	if err := s.CompleteSessionExtraction(ctx, job2, "succeeded", "", "run-2", job2.EntryIDs); err != nil {
		t.Fatalf("CompleteSessionExtraction B1 slice 2: %v", err)
	}

	job3, err := s.ClaimNextSessionFlushExcludingDatasetsWithQuantum(ctx, nil, tNext.Add(20*time.Second), quantum)
	if err != nil {
		t.Fatalf("claim B1 slice 3: %v", err)
	}
	if job3.ID != job1.ID || job3.SliceIndex != 3 || job3.PendingQACount != 8 {
		t.Fatalf("expected B1 slice 3 (8 QA), got batch=%s slice=%d qa=%d", job3.ID, job3.SliceIndex, job3.PendingQACount)
	}
	if err := s.CompleteSessionExtraction(ctx, job3, "succeeded", "", "run-3", job3.EntryIDs); err != nil {
		t.Fatalf("CompleteSessionExtraction B1 slice 3: %v", err)
	}

	// Finally B2 is unblocked and claims its own trace tr-b2-1.
	jobB2, err := s.ClaimNextSessionFlushExcludingDatasetsWithQuantum(ctx, nil, tNext.Add(30*time.Second), quantum)
	if err != nil {
		t.Fatalf("claim B2: %v", err)
	}
	if jobB2.ID == job1.ID || jobB2.SessionID != "sess-long" || jobB2.PendingQACount != 2 {
		t.Fatalf("expected B2 (2 QA), got batch=%s session=%s qa=%d", jobB2.ID, jobB2.SessionID, jobB2.PendingQACount)
	}
	if !slices.Contains(jobB2.ToolEvidenceIDs, "entry-sess-long-tr-b2-1") {
		t.Fatalf("B2 should include tr-b2-1, got %v", jobB2.ToolEvidenceIDs)
	}
}

func TestSessionFlushThreeStateSliceAggregation(t *testing.T) {
	ctx := context.Background()
	s, err := OpenStore(filepath.Join(t.TempDir(), "memlane.sqlite3"))
	if err != nil {
		t.Fatalf("OpenStore: %v", err)
	}
	defer s.Close()

	if err := s.UpsertProject(ctx, Project{ID: "p1", Name: "P1", DatasetID: "ds1"}); err != nil {
		t.Fatalf("UpsertProject: %v", err)
	}

	base := time.Date(2026, 12, 3, 11, 0, 0, 0, time.UTC)
	for i := 1; i <= 6; i++ {
		item := insertSavedCaptureForScheduler(t, s, "p1", "ds1", "sess-3state", fmt.Sprintf("qa-%d", i), "capture_qa", "qa", FormatUTCMicro(base.Add(time.Duration(i)*time.Second)), fmt.Sprintf(`{"content":{"question":"q%d","answer":"a%d"}}`, i, i))
		if _, err := s.ScheduleSessionMaterial(ctx, item, base.Add(time.Duration(i)*time.Second), 24*time.Hour, 150); err != nil {
			t.Fatalf("ScheduleSessionMaterial %d: %v", i, err)
		}
		finishScheduledInboxItem(t, s, item)
	}
	if _, _, err := s.EnqueueSessionFlushJob(ctx, "p1", "ds1", "sess-3state"); err != nil {
		t.Fatalf("EnqueueSessionFlushJob: %v", err)
	}

	q := SessionFlushQuantum{MaxQAs: 2, MaxEntries: 10, MaxBytes: 64 * 1024}
	// Slice 1: claim & succeed
	s1, err := s.ClaimNextSessionFlushExcludingDatasetsWithQuantum(ctx, nil, base.Add(1*time.Minute), q)
	if err != nil {
		t.Fatalf("claim slice 1: %v", err)
	}
	if s1.SliceIndex != 1 || s1.PendingQACount != 2 {
		t.Fatalf("slice 1 got slice=%d qa=%d, want 1, 2", s1.SliceIndex, s1.PendingQACount)
	}
	if err := s.CompleteSessionExtraction(ctx, s1, "succeeded", "", "run-1", s1.EntryIDs); err != nil {
		t.Fatalf("complete slice 1: %v", err)
	}

	// Slice 2: claim (now batch has succeeded + claimed + queued simultaneously)
	s2, err := s.ClaimNextSessionFlushExcludingDatasetsWithQuantum(ctx, nil, base.Add(2*time.Minute), q)
	if err != nil {
		t.Fatalf("claim slice 2: %v", err)
	}
	if s2.ID != s1.ID || s2.SliceIndex != 2 || s2.AttemptID == s1.AttemptID || s2.PendingQACount != 2 {
		t.Fatalf("slice 2 got batch=%s slice=%d attempt=%s qa=%d", s2.ID, s2.SliceIndex, s2.AttemptID, s2.PendingQACount)
	}
	// Direct verification of getSessionFlushJobByAttempt under 3-state coexistence
	byAttempt, err := getSessionFlushJobByAttempt(ctx, s.DB(), s2.ID, s2.AttemptID)
	if err != nil {
		t.Fatalf("getSessionFlushJobByAttempt: %v", err)
	}
	if byAttempt.AttemptID != s2.AttemptID || byAttempt.SliceIndex != 2 || byAttempt.PendingQACount != 2 {
		t.Fatalf("getSessionFlushJobByAttempt mismatch: %+v", byAttempt)
	}

	// Complete slice 2 -> claim slice 3 must get slice_index=3 and non-empty LastProgressAt
	if err := s.CompleteSessionExtraction(ctx, s2, "succeeded", "", "run-2", s2.EntryIDs); err != nil {
		t.Fatalf("complete slice 2: %v", err)
	}
	s3, err := s.ClaimNextSessionFlushExcludingDatasetsWithQuantum(ctx, nil, base.Add(3*time.Minute), q)
	if err != nil {
		t.Fatalf("claim slice 3: %v", err)
	}
	if s3.ID != s1.ID || s3.SliceIndex != 3 || s3.LastProgressAt == "" || s3.AttemptID == s2.AttemptID {
		t.Fatalf("slice 3 mismatch: slice=%d lastProgress=%q attempt=%s", s3.SliceIndex, s3.LastProgressAt, s3.AttemptID)
	}
}

func TestSessionFlushBatchSealingAndCooldownExemption(t *testing.T) {
	ctx := context.Background()
	s, err := OpenStore(filepath.Join(t.TempDir(), "memlane.sqlite3"))
	if err != nil {
		t.Fatalf("OpenStore: %v", err)
	}
	defer s.Close()

	if err := s.UpsertProject(ctx, Project{ID: "p1", Name: "P1", DatasetID: "ds1"}); err != nil {
		t.Fatalf("UpsertProject: %v", err)
	}

	base := time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)
	for i := 1; i <= 4; i++ {
		item := insertSavedCaptureForScheduler(t, s, "p1", "ds1", "sess-seal", fmt.Sprintf("b1-%d", i), "capture_qa", "qa", FormatUTCMicro(base.Add(time.Duration(i)*time.Second)), fmt.Sprintf(`{"content":{"question":"q%d","answer":"a%d"}}`, i, i))
		if _, err := s.ScheduleSessionMaterial(ctx, item, base.Add(time.Duration(i)*time.Second), 24*time.Hour, 4); err != nil {
			t.Fatalf("ScheduleSessionMaterial %d: %v", i, err)
		}
		finishScheduledInboxItem(t, s, item)
	}
	q := SessionFlushQuantum{MaxQAs: 2, MaxEntries: 10, MaxBytes: 64 * 1024}
	s1, err := s.ClaimNextSessionFlushExcludingDatasetsWithQuantum(ctx, nil, base.Add(10*time.Second), q)
	if err != nil {
		t.Fatalf("claim B1 slice 1: %v", err)
	}

	// New QA arrives while B1 is sealed -> must create B2.
	b2Item := insertSavedCaptureForScheduler(t, s, "p1", "ds1", "sess-seal", "b2-1", "capture_qa", "qa", FormatUTCMicro(base.Add(15*time.Second)), `{"content":{"question":"q5","answer":"a5"}}`)
	if _, err := s.ScheduleSessionMaterial(ctx, b2Item, base.Add(15*time.Second), 24*time.Hour, 1); err != nil {
		t.Fatalf("ScheduleSessionMaterial B2: %v", err)
	}
	finishScheduledInboxItem(t, s, b2Item)

	var b2BatchID string
	if err := s.DB().QueryRowContext(ctx, `SELECT extract_batch_id FROM capture_messages WHERE id=?`, b2Item.ID).Scan(&b2BatchID); err != nil {
		t.Fatalf("query B2 batch id: %v", err)
	}
	if b2BatchID == "" || b2BatchID == s1.ID {
		t.Fatalf("B2 must open a new batch, got %q (B1=%q)", b2BatchID, s1.ID)
	}

	// Complete B1 slice 1 -> B1 remaining stays queued (exempt from cooldown), B2 enters 24h cooldown!
	if err := s.CompleteSessionExtraction(ctx, s1, "succeeded", "", "run-seal", s1.EntryIDs); err != nil {
		t.Fatalf("CompleteSessionExtraction: %v", err)
	}
	var b1RemPhase, b2Phase, b2Reason string
	if err := s.DB().QueryRowContext(ctx, `SELECT extract_work_phase FROM capture_messages WHERE extract_batch_id=? AND extract_attempt_id='' LIMIT 1`, s1.ID).Scan(&b1RemPhase); err != nil {
		t.Fatalf("query B1 remaining: %v", err)
	}
	if b1RemPhase != "queued" {
		t.Fatalf("B1 remaining phase=%q, want queued (exempt from 24h cooldown)", b1RemPhase)
	}
	if err := s.DB().QueryRowContext(ctx, `SELECT extract_work_phase,extract_trigger_reason FROM capture_messages WHERE extract_batch_id=? LIMIT 1`, b2BatchID).Scan(&b2Phase, &b2Reason); err != nil {
		t.Fatalf("query B2 phase: %v", err)
	}
	if b2Phase != "debouncing" || b2Reason != "cooldown_24h" {
		t.Fatalf("B2 phase=%q reason=%q, want debouncing/cooldown_24h", b2Phase, b2Reason)
	}
}

func TestSessionSchedulerMigrationThreePaths(t *testing.T) {
	ctx := context.Background()

	// Path A: fresh empty store -> current version directly, idempotent reopen.
	freshPath := filepath.Join(t.TempDir(), "fresh.sqlite3")
	s, err := OpenStore(freshPath)
	if err != nil {
		t.Fatalf("OpenStore fresh: %v", err)
	}
	ver, err := s.SchemaVersion()
	if err != nil || ver != SchemaVersion {
		t.Fatalf("fresh SchemaVersion=%d err=%v, want %d", ver, err, SchemaVersion)
	}
	if err := s.Close(); err != nil {
		t.Fatalf("close fresh: %v", err)
	}
	s2, err := OpenStore(freshPath)
	if err != nil {
		t.Fatalf("reopen fresh store: %v", err)
	}
	if err := s2.Close(); err != nil {
		t.Fatalf("close reopened fresh: %v", err)
	}

	// Path B: published v25 store -> upgrades to the current version, backfills queued/debouncing, preserves 4 archive_session triggers.
	v25Path := filepath.Join(t.TempDir(), "v25.sqlite3")
	sV25, err := OpenStore(v25Path)
	if err != nil {
		t.Fatalf("OpenStore base for v25: %v", err)
	}
	if err := sV25.UpsertProject(ctx, Project{ID: "p1", Name: "P1", DatasetID: "ds1"}); err != nil {
		t.Fatalf("UpsertProject: %v", err)
	}
	// Rebuild the empty conversation table with the v25-era physical DDL.
	if err := sV25.WithTx(ctx, func(tx *sql.Tx) error {
		if err := execSQL(ctx, tx, `DROP VIEW IF EXISTS file_read_index`); err != nil {
			return err
		}
		if err := migrateArchiveSessions(ctx, tx); err != nil {
			return err
		}
		if err := execSQL(ctx, tx, `
			INSERT INTO conversation(record_kind,id,project_id,dataset_id,session_id,capture_key,kind,extract_target,extract_work_phase,extract_first_queued_at,created_at,updated_at)
			VALUES('message','m-q','p1','ds1','s1','ck-q','capture_qa','session','queued','2026-12-01T00:00:00.000000+00:00','2026-12-01T00:00:00.000000+00:00','2026-12-01T00:00:00.000000+00:00'),
			      ('message','m-d','p1','ds1','s2','ck-d','capture_qa','session','debouncing','2026-12-01T00:00:00.000000+00:00','2026-12-01T00:00:00.000000+00:00','2026-12-01T00:00:00.000000+00:00');
		`); err != nil {
			return err
		}
		weakOperationsDDL := strings.Replace(operationsDiscoveredWorkspaceDDL,
			discoveredWorkspaceStatusCheck, "op_status IN ('pending','linked','dismissed')", 1)
		if err := execSQL(ctx, tx, `DROP TABLE operations;`+weakOperationsDDL+`
			INSERT INTO operations(kind,operation_id,op_status,event_at,created_at,updated_at)
			VALUES('discovered_workspace','/tmp/v25-null-status',NULL,'2026-12-01','2026-12-01','2026-12-01');`); err != nil {
			return err
		}
		return publishStoreVersion(ctx, tx, 25, NowUTCNS())
	}); err != nil {
		t.Fatalf("simulate v25: %v", err)
	}
	if err := sV25.Close(); err != nil {
		t.Fatalf("close simulated v25: %v", err)
	}

	upgraded, err := OpenStore(v25Path)
	if err != nil {
		t.Fatalf("OpenStore upgrade from v25: %v", err)
	}
	defer upgraded.Close()
	if v, err := upgraded.SchemaVersion(); err != nil || v != SchemaVersion {
		t.Fatalf("upgraded version=%d err=%v, want %d", v, err, SchemaVersion)
	}
	var workspaceStatus string
	must(t, upgraded.DB().QueryRowContext(ctx, `SELECT status FROM discovered_workspaces WHERE workspace_path='/tmp/v25-null-status'`).Scan(&workspaceStatus))
	if workspaceStatus != "pending" {
		t.Fatalf("v25 NULL status after first open = %q, want pending", workspaceStatus)
	}
	if _, err := upgraded.DB().ExecContext(ctx, `UPDATE operations SET op_status=NULL WHERE kind='discovered_workspace' AND operation_id='/tmp/v25-null-status'`); err == nil || !strings.Contains(err.Error(), "CHECK constraint failed") {
		t.Fatalf("v27 must reject NULL status on first open, got %v", err)
	}
	var queuedAt, reasonQ, reasonD string
	if err := upgraded.DB().QueryRowContext(ctx, `SELECT extract_queued_at,extract_trigger_reason FROM capture_messages WHERE id='m-q'`).Scan(&queuedAt, &reasonQ); err != nil {
		t.Fatalf("query backfilled queued row: %v", err)
	}
	if queuedAt == "" || reasonQ != "legacy" {
		t.Fatalf("backfilled queued row got queued_at=%q reason=%q", queuedAt, reasonQ)
	}
	if err := upgraded.DB().QueryRowContext(ctx, `SELECT extract_trigger_reason FROM capture_messages WHERE id='m-d'`).Scan(&reasonD); err != nil {
		t.Fatalf("query backfilled debouncing row: %v", err)
	}
	if reasonD != "debouncing" {
		t.Fatalf("backfilled debouncing row got reason=%q, want debouncing", reasonD)
	}
	var triggers int
	if err := upgraded.DB().QueryRowContext(ctx, `SELECT count(*) FROM sqlite_schema WHERE type='trigger' AND name IN ('archive_session_insert','archive_session_gain','archive_session_repair','archive_session_delete')`).Scan(&triggers); err != nil || triggers != 4 {
		t.Fatalf("archive_session triggers=%d err=%v, want 4", triggers, err)
	}

	// Path C: verify v17/v24 shared constants are untouched (zero pollution).
	if strings.Contains(conversationColumns, "extract_queued_at") || strings.Contains(captureConversationTrailingColumns, "extract_queued_at") {
		t.Fatalf("v17/v24 shared constants must not be modified by v26 migration")
	}
}

func TestSessionFlushFailedBatchBlocksNewerSameSessionBatch(t *testing.T) {
	ctx := context.Background()
	s, err := OpenStore(filepath.Join(t.TempDir(), "memlane.sqlite3"))
	if err != nil {
		t.Fatalf("OpenStore: %v", err)
	}
	defer s.Close()

	if err := s.UpsertProject(ctx, Project{ID: "p1", Name: "P1", DatasetID: "ds1"}); err != nil {
		t.Fatalf("UpsertProject: %v", err)
	}

	base := time.Date(2026, 12, 3, 15, 0, 0, 0, time.UTC)
	// B1: 4 QAs in sess-A; claim slice 1 (2 QAs) and fail it permanently.
	for i := 1; i <= 4; i++ {
		item := insertSavedCaptureForScheduler(t, s, "p1", "ds1", "sess-A", fmt.Sprintf("b1-%d", i), "capture_qa", "qa", FormatUTCMicro(base.Add(time.Duration(i)*time.Second)), fmt.Sprintf(`{"content":{"question":"q%d","answer":"a%d"}}`, i, i))
		if _, err := s.ScheduleSessionMaterial(ctx, item, base.Add(time.Duration(i)*time.Second), 24*time.Hour, 4); err != nil {
			t.Fatalf("ScheduleSessionMaterial B1-%d: %v", i, err)
		}
		finishScheduledInboxItem(t, s, item)
	}
	q := SessionFlushQuantum{MaxQAs: 2, MaxEntries: 10, MaxBytes: 64 * 1024}
	s1, err := s.ClaimNextSessionFlushExcludingDatasetsWithQuantum(ctx, nil, base.Add(10*time.Second), q)
	if err != nil {
		t.Fatalf("claim B1 slice 1: %v", err)
	}
	if err := s.CompleteSessionExtraction(ctx, s1, "failed", "permanent error", "run-fail", nil); err != nil {
		t.Fatalf("fail B1 slice 1: %v", err)
	}

	// B2: newer 2 QAs in same sess-A, promoted to queued via SessionEnd.
	for i := 1; i <= 2; i++ {
		item := insertSavedCaptureForScheduler(t, s, "p1", "ds1", "sess-A", fmt.Sprintf("b2-%d", i), "capture_qa", "qa", FormatUTCMicro(base.Add(time.Duration(20+i)*time.Second)), fmt.Sprintf(`{"content":{"question":"q%d","answer":"a%d"}}`, 10+i, 10+i))
		if _, err := s.ScheduleSessionMaterial(ctx, item, base.Add(time.Duration(20+i)*time.Second), 24*time.Hour, 150); err != nil {
			t.Fatalf("ScheduleSessionMaterial B2-%d: %v", i, err)
		}
		finishScheduledInboxItem(t, s, item)
	}
	if _, _, err := s.EnqueueSessionFlushJob(ctx, "p1", "ds1", "sess-A"); err != nil {
		t.Fatalf("EnqueueSessionFlushJob sess-A: %v", err)
	}

	// S_other: another session in the same project/dataset.
	otherItem := insertSavedCaptureForScheduler(t, s, "p1", "ds1", "sess-other", "o-1", "capture_qa", "qa", FormatUTCMicro(base.Add(30*time.Second)), `{"content":{"question":"oq","answer":"oa"}}`)
	if _, err := s.ScheduleSessionMaterial(ctx, otherItem, base.Add(30*time.Second), 24*time.Hour, 150); err != nil {
		t.Fatalf("ScheduleSessionMaterial S_other: %v", err)
	}
	finishScheduledInboxItem(t, s, otherItem)
	if _, _, err := s.EnqueueSessionFlushJob(ctx, "p1", "ds1", "sess-other"); err != nil {
		t.Fatalf("EnqueueSessionFlushJob S_other: %v", err)
	}

	// S_other MUST still be claimable without being blocked by sess-A's failed B1.
	gotOther, err := s.ClaimNextSessionFlushExcludingDatasetsWithQuantum(ctx, nil, base.Add(40*time.Second), q)
	if err != nil {
		t.Fatalf("claim S_other: %v", err)
	}
	if gotOther.SessionID != "sess-other" {
		t.Fatalf("expected sess-other, got %s", gotOther.SessionID)
	}
	if err := s.CompleteSessionExtraction(ctx, gotOther, "succeeded", "", "run-other", gotOther.EntryIDs); err != nil {
		t.Fatalf("complete S_other: %v", err)
	}

	// B2 in sess-A MUST be strictly blocked while earlier B1 has a failed slice.
	if blocked, err := s.ClaimNextSessionFlushExcludingDatasetsWithQuantum(ctx, nil, base.Add(50*time.Second), q); err != ErrNotFound {
		t.Fatalf("expected ErrNotFound (B2 blocked by failed B1), got job=%+v err=%v", blocked, err)
	}
}

func TestSessionFlushFailedFinalSliceKeepsEvidence(t *testing.T) {
	for _, tc := range []struct {
		name       string
		waitingQAs int
	}{
		{name: "terminal failure"},
		{name: "partial failure", waitingQAs: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, base := openSchedulerRegressionStore(t)
			ctx := t.Context()
			trace := insertSavedCaptureForScheduler(t, s, "p1", "ds1", "session", "trace", "capture_trace", "tool_evidence", FormatUTCMicro(base), `{"content":{"origin_function":"Read"}}`)
			finishScheduledInboxItem(t, s, trace)
			seedSchedulerQA(t, s, base.Add(time.Second), "qa1", "first")
			if tc.waitingQAs > 0 {
				seedSchedulerQA(t, s, base.Add(2*time.Second), "qa1-tail", "still waiting")
			}
			flush := func() {
				t.Helper()
				_, _, err := s.EnqueueSessionFlushJob(ctx, "p1", "ds1", "session")
				must(t, err)
			}
			flush()
			quantum := SessionFlushQuantum{MaxQAs: 1, MaxEntries: 10, MaxBytes: 64 * 1024}
			b1, err := s.ClaimNextSessionFlushExcludingDatasetsWithQuantum(ctx, nil, base.Add(3*time.Second), quantum)
			must(t, err)
			if len(b1.EntryIDs) != 2 || len(b1.ToolEvidenceIDs) != 1 {
				t.Fatalf("B1 members=%v evidence=%v", b1.EntryIDs, b1.ToolEvidenceIDs)
			}
			must(t, s.CompleteSessionExtraction(ctx, b1, "failed", "permanent error", "", nil))

			qa2 := seedSchedulerQA(t, s, base.Add(4*time.Second), "qa2", "second")
			flush()

			var failed, queued, unresolved int
			must(t, s.DB().QueryRowContext(ctx, `SELECT SUM(extract_work_phase='failed'), SUM(extract_work_phase='queued'),
				SUM(extract_work_phase IN ('queued','debouncing','claimed','dispatched','engine_waiting','engine_started') OR extract_result_unknown<>0)
				FROM capture_messages WHERE extract_batch_id=?`, b1.ID).Scan(&failed, &queued, &unresolved))
			if failed != 2 || queued != tc.waitingQAs || unresolved != tc.waitingQAs {
				t.Fatalf("B1 failed=%d queued=%d unresolved=%d, want 2, %d, %d", failed, queued, unresolved, tc.waitingQAs, tc.waitingQAs)
			}

			var b2ID, phase string
			must(t, s.DB().QueryRowContext(ctx, `SELECT extract_batch_id,extract_work_phase FROM capture_messages WHERE id=?`, qa2.ID).Scan(&b2ID, &phase))
			if b2ID == b1.ID || b2ID == "" || phase != "queued" {
				t.Fatalf("B2 batch=%q phase=%q", b2ID, phase)
			}

			next, err := s.ClaimNextSessionFlushExcludingDatasetsAt(ctx, nil, base.Add(5*time.Second))
			if tc.waitingQAs > 0 {
				if err != ErrNotFound {
					t.Fatalf("expected B1's queued slice to block B2, got job=%+v err=%v", next, err)
				}
				return
			}
			must(t, err)
			if next.ID != b2ID || len(next.EntryIDs) != 1 || len(next.ToolEvidenceIDs) != 0 {
				t.Fatalf("expected B2 with only its own QA, got %+v", next)
			}
			must(t, s.CompleteSessionExtraction(ctx, next, "succeeded", "", "", next.EntryIDs))

			var owner string
			must(t, s.DB().QueryRowContext(ctx, `SELECT extract_batch_id,extract_work_phase FROM capture_messages WHERE id=?`, trace.ID).Scan(&owner, &phase))
			if owner != b1.ID || phase != "failed" {
				t.Fatalf("B1 trace moved or changed phase: batch=%q phase=%q", owner, phase)
			}

			_, err = s.RetrySessionFlushJob(ctx, b1.ID)
			must(t, err)
			retry, err := s.ClaimNextSessionFlushExcludingDatasetsAt(ctx, nil, base.Add(6*time.Second))
			must(t, err)
			if retry.ID != b1.ID || !slices.Equal(retry.EntryIDs, b1.EntryIDs) || !slices.Equal(retry.ToolEvidenceIDs, b1.ToolEvidenceIDs) {
				t.Fatalf("retry did not reclaim B1 with its original entries and evidence: %+v", retry)
			}
			must(t, s.CompleteSessionExtraction(ctx, retry, "succeeded", "", "", retry.EntryIDs))
		})
	}
}

func openSchedulerRegressionStore(t *testing.T) (*Store, time.Time) {
	t.Helper()
	s, err := OpenStore(filepath.Join(t.TempDir(), "memlane.sqlite3"))
	must(t, err)
	t.Cleanup(func() { must(t, s.Close()) })
	must(t, s.UpsertProject(t.Context(), Project{ID: "p1", Name: "P1", DatasetID: "ds1", ToolGraphJSON: `{"enabled":true}`}))
	return s, time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)
}

func seedSchedulerQA(t *testing.T, s *Store, at time.Time, id, answer string) CaptureInboxItem {
	t.Helper()
	payload := fmt.Sprintf(`{"content":{"question":"q","answer":%q}}`, answer)
	item := insertSavedCaptureForScheduler(t, s, "p1", "ds1", "session", id, "capture_qa", "qa", FormatUTCMicro(at), payload)
	_, err := s.ScheduleSessionMaterial(t.Context(), item, at, 24*time.Hour, 150)
	must(t, err)
	finishScheduledInboxItem(t, s, item)
	return item
}

func TestSessionFlushQuantumCountsUTF8AndRecoveredEvidence(t *testing.T) {
	for _, tc := range []struct {
		name, firstAnswer, secondAnswer string
		recoverTrace                    bool
	}{
		{"UTF-8", strings.Repeat("字", 9000), strings.Repeat("字", 9000), false},
		{"bound evidence", strings.Repeat("x", 1024), strings.Repeat("x", 20*1024), true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, base := openSchedulerRegressionStore(t)
			ctx := t.Context()
			if tc.recoverTrace {
				payload := fmt.Sprintf(`{"content":{"origin_function":"Read","output":%q}}`, strings.Repeat("x", 32*1024))
				trace := insertSavedCaptureForScheduler(t, s, "p1", "ds1", "session", "trace", "capture_trace", "tool_evidence", FormatUTCMicro(base), payload)
				finishScheduledInboxItem(t, s, trace)
			}
			seedSchedulerQA(t, s, base.Add(time.Second), "qa1", tc.firstAnswer)
			seedSchedulerQA(t, s, base.Add(2*time.Second), "qa2", tc.secondAnswer)
			_, _, err := s.EnqueueSessionFlushJob(ctx, "p1", "ds1", "session")
			must(t, err)

			if tc.recoverTrace {
				original, err := s.ClaimNextSessionFlushExcludingDatasetsWithQuantum(ctx, nil, base, SessionFlushQuantum{MaxQAs: 1})
				must(t, err)
				if len(original.ToolEvidenceIDs) != 1 || len(original.EntryIDs) != 2 {
					t.Fatalf("expected one bound trace before recovery: %+v", original)
				}
				_, recovered, err := s.RecoverStaleProcessing(ctx)
				must(t, err)
				if recovered != 2 {
					t.Fatalf("recovered=%d, want QA and bound trace", recovered)
				}
			}

			for i := 1; i <= 2; i++ {
				job, err := s.ClaimNextSessionFlushExcludingDatasetsAt(ctx, nil, base.Add(3*time.Second))
				must(t, err)
				wantQA := fmt.Sprintf("entry-session-qa%d", i)
				wantTrace := tc.recoverTrace && i == 1
				if job.PendingQACount != 1 || !slices.Contains(job.EntryIDs, wantQA) || (len(job.ToolEvidenceIDs) == 1) != wantTrace {
					t.Fatalf("slice %d wrong members: %+v", i, job)
				}
				payloads, err := queryList(ctx, s.DB(), func(row scanner) (string, error) {
					var payload string
					err := row.Scan(&payload)
					return payload, err
				}, `SELECT payload_json FROM capture_messages WHERE extract_batch_id=? AND extract_attempt_id=?`, job.ID, job.AttemptID)
				must(t, err)
				var total int
				for _, payload := range payloads {
					total += len(payload)
				}
				if total > DefaultSessionFlushQuantum().MaxBytes {
					t.Fatalf("slice %d payload size=%d exceeds 48 KiB", i, total)
				}
				must(t, s.CompleteSessionExtraction(ctx, job, "succeeded", "", "", job.EntryIDs))
			}
		})
	}
}

func TestSessionFlushBatchMaxSliceUsesPartialIndex(t *testing.T) {
	s, _ := openSchedulerRegressionStore(t)
	plan, err := queryList(t.Context(), s.DB(), func(row scanner) (string, error) {
		var id, parent, unused int
		var detail string
		err := row.Scan(&id, &parent, &unused, &detail)
		return detail, err
	}, `EXPLAIN QUERY PLAN `+batchMaxSliceSQL+`?`, "batch")
	must(t, err)
	for _, detail := range plan {
		if strings.Contains(detail, "idx_capture_messages_batch (extract_batch_id=?)") {
			return
		}
	}
	t.Fatalf("MAX slice lookup did not use a batch index search: %v", plan)
}

func TestSessionFlushFirstClaimSealsBatchAcrossRetryAndRecovery(t *testing.T) {
	for _, recovery := range []string{"retry", "recover unstarted claim"} {
		t.Run(recovery, func(t *testing.T) {
			s, base := openSchedulerRegressionStore(t)
			ctx := t.Context()
			seedSchedulerQA(t, s, base, "qa1", "first")
			seedSchedulerQA(t, s, base.Add(time.Second), "qa2", "second")
			flush := func() {
				t.Helper()
				_, _, err := s.EnqueueSessionFlushJob(ctx, "p1", "ds1", "session")
				must(t, err)
			}
			flush()
			first, err := s.ClaimNextSessionFlushExcludingDatasetsAt(ctx, nil, base.Add(2*time.Second))
			must(t, err)
			if recovery == "retry" {
				must(t, s.CompleteSessionExtraction(ctx, first, "failed", "initial failure", "", nil))
				_, err := s.RetrySessionFlushJob(ctx, first.ID)
				must(t, err)
			} else {
				_, count, err := s.RecoverStaleProcessing(ctx)
				must(t, err)
				if count != 2 {
					t.Fatalf("recovered %d claimed QA rows, want 2", count)
				}
			}
			var attempts, sliceIndex int
			must(t, s.DB().QueryRowContext(ctx, `SELECT MIN(extract_attempts), MAX(extract_slice_index)
				FROM capture_work_messages WHERE extract_batch_id=?`, first.ID).Scan(&attempts, &sliceIndex))
			if attempts != 1 || sliceIndex != 0 {
				t.Fatalf("requeued batch attempts=%d slice=%d, want 1 and 0", attempts, sliceIndex)
			}
			trace := insertSavedCaptureForScheduler(t, s, "p1", "ds1", "session", "trace3", "capture_trace", "tool_evidence",
				FormatUTCMicro(base.Add(3*time.Second)), `{"content":{"origin_function":"Read"}}`)
			finishScheduledInboxItem(t, s, trace)
			qa3 := seedSchedulerQA(t, s, base.Add(4*time.Second), "qa3", "late")
			var secondID string
			must(t, s.DB().QueryRowContext(ctx, `SELECT extract_batch_id FROM capture_messages WHERE id=?`, qa3.ID).Scan(&secondID))
			if secondID == "" || secondID == first.ID {
				t.Fatalf("QA3 batch=%q, expected a new batch after %q", secondID, first.ID)
			}

			retry, err := s.ClaimNextSessionFlushExcludingDatasetsAt(ctx, nil, base.Add(5*time.Second))
			must(t, err)
			if retry.ID != first.ID || !slices.Equal(retry.EntryIDs, first.EntryIDs) || len(retry.ToolEvidenceIDs) != 0 {
				t.Fatalf("B1 changed members or acquired late evidence: %+v", retry)
			}
			must(t, s.CompleteSessionExtraction(ctx, retry, "succeeded", "", "", retry.EntryIDs))
			flush()
			second, err := s.ClaimNextSessionFlushExcludingDatasetsAt(ctx, nil, base.Add(6*time.Second))
			must(t, err)
			if second.ID != secondID || !slices.Equal(second.ToolEvidenceIDs, []string{"entry-session-trace3"}) ||
				!slices.Contains(second.EntryIDs, "entry-session-qa3") {
				t.Fatalf("B2 did not claim QA3 and trace3: %+v", second)
			}
		})
	}
}
