package domain

import (
	"context"
	"errors"
	"testing"
	"time"
)

func captureHandoffFixture(t *testing.T, s *Store, id, kind, payload string, inline bool) CaptureInboxItem {
	t.Helper()
	item := CaptureInboxItem{
		ID: id, ProjectID: "p1", DatasetID: "ds1", AgentID: "agent",
		SessionID: "session", MessageID: id, CaptureKey: "key-" + id, Kind: kind, PayloadJSON: payload,
	}
	out, err := s.SubmitRememberCapture(t.Context(), EnqueueCaptureInput{
		Inbox: item,
		Receipt: CaptureReceipt{
			CaptureKey: item.CaptureKey, DatasetID: item.DatasetID, SessionID: item.SessionID, MessageID: item.MessageID,
			UserID: "owner", PayloadSHA256: "digest-" + id, EntryType: kind,
		},
	}, nil, inline)
	must(t, err)
	if out.ClaimedInline != inline || !out.HasInboxItem {
		t.Fatalf("unexpected reservation: %+v", out)
	}
	return out.InboxItem
}

func TestConfirmCaptureAndHandoff(t *testing.T) {
	const payload = `{"content":{"question":"q","answer":"a"}}`
	t.Run("saved receipt and pending inbox", func(t *testing.T) {
		s, _ := openSchedulerRegressionStore(t)
		ctx := t.Context()
		item := captureHandoffFixture(t, s, "handoff", "capture_qa", payload, true)
		must(t, s.ConfirmCaptureAndHandoff(ctx, item, "entry", "document"))
		detail, err := s.GetCaptureTaskDetail(ctx, item.ID)
		must(t, err)
		var phase string
		must(t, s.DB().QueryRowContext(ctx, `SELECT capture_phase FROM capture_messages WHERE id=?`, item.ID).Scan(&phase))
		if !detail.HasReceipt || detail.Receipt.Status != "saved" || detail.Receipt.EntryID != "entry" ||
			detail.DocumentID != "document" || detail.Item.Status != "pending" || detail.Item.Attempts != item.Attempts || phase != "saved" {
			t.Fatalf("handoff = %+v, capture phase = %q", detail, phase)
		}
		claimed, err := s.ClaimNextInboxItem(ctx)
		must(t, err)
		if claimed.ID != item.ID || claimed.Attempts != item.Attempts+1 {
			t.Fatalf("worker claim = %+v", claimed)
		}
	})
	for _, tc := range []struct {
		name, mutation string
		change         func(*CaptureInboxItem)
		want           error
	}{
		{name: "stale attempt", mutation: "UPDATE conversation SET attempts=attempts+1 WHERE id=?", want: ErrConflict},
		{name: "wrong actor", change: func(item *CaptureInboxItem) { item.AgentID = "other" }, want: ErrConflict},
		{name: "different entry", mutation: "UPDATE conversation SET entry_id='prior-entry' WHERE id=?", want: ErrConflict},
		{name: "deleted row", mutation: "UPDATE conversation SET archive_state='deleted' WHERE id=?", want: ErrConflict},
		{name: "started extraction", mutation: "UPDATE conversation SET extract_request_started_at=updated_at WHERE id=?", want: ErrConflict},
		{name: "unknown extraction", mutation: "UPDATE conversation SET extract_result_unknown=1 WHERE id=?", want: ErrConflict},
		{name: "removed project", want: ErrForbidden},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, _ := openSchedulerRegressionStore(t)
			ctx := t.Context()
			item := captureHandoffFixture(t, s, "handoff", "capture_qa", payload, true)
			if tc.change != nil {
				tc.change(&item)
			}
			if tc.mutation != "" {
				_, err := s.DB().ExecContext(ctx, tc.mutation, item.ID)
				must(t, err)
			}
			if tc.want == ErrForbidden {
				must(t, s.DeleteProject(ctx, item.ProjectID))
			}
			if err := s.ConfirmCaptureAndHandoff(ctx, item, "entry", "document"); !errors.Is(err, tc.want) {
				t.Fatalf("handoff error = %v, want %v", err, tc.want)
			}
			if tc.want != ErrForbidden {
				detail, err := s.GetCaptureTaskDetail(ctx, item.ID)
				must(t, err)
				if detail.Item.Status != "processing" || detail.Receipt.Status != "pending" || detail.DocumentID != "" {
					t.Fatalf("rejected handoff changed task: %+v", detail)
				}
			}
		})
	}
	t.Run("separate session tombstone", func(t *testing.T) {
		s, _ := openSchedulerRegressionStore(t)
		ctx := t.Context()
		item := captureHandoffFixture(t, s, "handoff", "capture_qa", payload, true)
		other := captureHandoffFixture(t, s, "other", "capture_qa", payload, false)
		_, err := s.DB().ExecContext(ctx, `UPDATE conversation SET archive_state='deleted' WHERE id=?`, other.ID)
		must(t, err)
		if err := s.ConfirmCaptureAndHandoff(ctx, item, "entry", "document"); !errors.Is(err, ErrConflict) {
			t.Fatalf("handoff with session tombstone: %v", err)
		}
	})
}

func TestCaptureTaskDetailReadsLegacyAlias(t *testing.T) {
	s, _ := openSchedulerRegressionStore(t)
	ctx := t.Context()
	item := captureHandoffFixture(t, s, "canonical", "capture_qa", `{"content":{"question":"q"}}`, true)
	must(t, s.ConfirmCaptureAndHandoff(ctx, item, "entry", "document"))
	_, err := s.DB().ExecContext(ctx, `UPDATE conversation SET legacy_task_aliases='[{"id":"legacy","agent_id":"agent"}]'
		WHERE id=?`, item.ID)
	must(t, err)
	detail, err := s.GetCaptureTaskDetail(ctx, "legacy")
	must(t, err)
	if detail.Item.ID != "legacy" || detail.Item.Status != "succeeded" || detail.Item.AgentID != "agent" ||
		!detail.HasReceipt || detail.Receipt.EntryID != "entry" || detail.DocumentID != "document" || detail.ArchiveState != "available" {
		t.Fatalf("legacy task detail = %+v", detail)
	}
}

func TestInlineCaptureAttemptMutationsFenceNewerOwner(t *testing.T) {
	s, _ := openSchedulerRegressionStore(t)
	ctx := t.Context()
	old := captureHandoffFixture(t, s, "attempt", "capture_qa", `{"content":{"question":"q"}}`, true)
	status, err := s.RequeueInboxItemAttemptWithStatus(ctx, old)
	must(t, err)
	if status != "pending" {
		t.Fatalf("requeue status = %q", status)
	}
	newer, err := s.ClaimNextInboxItem(ctx)
	must(t, err)
	status, err = s.RequeueInboxItemAttemptWithStatus(ctx, old)
	if status != "processing" || !errors.Is(err, ErrConflict) {
		t.Fatalf("stale requeue = (%q, %v)", status, err)
	}
	if err := s.AbortInlineCaptureAttempt(ctx, old); !errors.Is(err, ErrConflict) {
		t.Fatalf("stale abort = %v", err)
	}
	current, err := s.GetInboxItem(ctx, old.ID)
	must(t, err)
	if current != newer {
		t.Fatalf("newer owner changed: got %+v, want %+v", current, newer)
	}
	must(t, s.AbortInlineCaptureAttempt(ctx, newer))
	if _, err := s.GetInboxItem(ctx, newer.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("aborted attempt lookup = %v", err)
	}
}

func TestFastInboxClaimExcludesExplicitRememberQA(t *testing.T) {
	s, _ := openSchedulerRegressionStore(t)
	ctx := t.Context()
	explicit := captureHandoffFixture(t, s, "explicit", "capture_qa", `{"engine_user_id":"","content":{"question":"q"}}`, false)
	hook, err := s.EnqueueInboxItem(ctx, CaptureInboxItem{
		ID: "hook", ProjectID: "p1", DatasetID: "ds1", AgentID: "agent", SessionID: "session", MessageID: "hook-message",
		Kind: "capture_qa", PayloadJSON: `{"engine_user_id":"","content":{}}`,
	})
	must(t, err)
	trace := captureHandoffFixture(t, s, "trace", "capture_trace", `{"content":{"tool_name":"read"}}`, false)
	onlyTrace, err := s.ClaimNextFastInboxItemExcludingDatasets(ctx, nil, false)
	must(t, err)
	if onlyTrace.ID != trace.ID {
		t.Fatalf("fast trace = %q, want %q", onlyTrace.ID, trace.ID)
	}
	deferredQA, err := s.ClaimNextFastInboxItemExcludingDatasets(ctx, nil, true)
	must(t, err)
	if deferredQA.ID != hook.ID {
		t.Fatalf("deferred QA = %q, want %q", deferredQA.ID, hook.ID)
	}
	if _, err := s.ClaimNextFastInboxItemExcludingDatasets(ctx, nil, true); !errors.Is(err, ErrNotFound) {
		t.Fatalf("explicit QA entered fast lane: %v", err)
	}
	heavy, err := s.ClaimNextInboxItem(ctx)
	must(t, err)
	if heavy.ID != explicit.ID {
		t.Fatalf("heavy claim = %q, want %q", heavy.ID, explicit.ID)
	}
}

func documentAuthorizationFixture(t *testing.T) (*Store, CaptureInboxItem, SessionFlushJob) {
	t.Helper()
	s, _ := openSchedulerRegressionStore(t)
	ctx := t.Context()
	must(t, s.ConnectAgent(ctx, Agent{ID: "agent", Name: "Agent", Kind: "codex"}))
	must(t, s.SetACLOverride(ctx, documentAccess(AccessMaintain)))
	item := captureHandoffFixture(t, s, "document", "document", `{"content":"document content"}`, true)
	must(t, s.ConfirmCaptureStored(ctx, item, "entry", "document"))
	job, err := s.ClaimMessageExtraction(ctx, []CaptureInboxItem{item})
	must(t, err)
	return s, item, job
}

func documentAccess(access AccessLevel) ACLOverride {
	return ACLOverride{TargetKind: "project", TargetID: "p1", AgentID: "agent", Access: &access}
}

func TestDocumentExtractionWorkRequiresLiveLeaseAndACL(t *testing.T) {
	s, item, job := documentAuthorizationFixture(t)
	ctx := t.Context()
	docIDs := []string{"document"}
	must(t, s.CheckDocumentExtractionWork(ctx, job, docIDs))
	requireForbidden := func(ids []string) {
		t.Helper()
		if err := s.CheckDocumentExtractionWork(ctx, job, ids); !errors.Is(err, ErrForbidden) {
			t.Fatalf("document authorization for %q: %v, want forbidden", ids, err)
		}
		if err := s.WithDocumentPublicationAuthorization(ctx, job, ids, func() error {
			t.Error("unauthorized publication ran")
			return nil
		}); !errors.Is(err, ErrForbidden) {
			t.Fatalf("publication authorization for %q: %v, want forbidden", ids, err)
		}
	}
	requireForbidden(nil)
	requireForbidden([]string{"document", "missing"})
	for _, access := range []AccessLevel{AccessRead, AccessNone} {
		must(t, s.SetACLOverride(ctx, documentAccess(access)))
		requireForbidden(docIDs)
	}
	must(t, s.SetACLOverride(ctx, documentAccess(AccessMaintain)))
	_, err := s.DB().ExecContext(ctx, `UPDATE conversation SET agent_id='' WHERE id=?`, item.ID)
	must(t, err)
	requireForbidden(docIDs)
	_, err = s.DB().ExecContext(ctx, `UPDATE conversation SET agent_id='agent',delivery_policy_version='test' WHERE id=?`, item.ID)
	must(t, err)
	acl := documentAccess(AccessMaintain)
	autoProcess := false
	acl.AutoProcess = &autoProcess
	must(t, s.SetACLOverride(ctx, acl))
	requireForbidden(docIDs)
	_, err = s.DB().ExecContext(ctx, `UPDATE conversation SET archive_manual_requested_at=updated_at WHERE id=?`, item.ID)
	must(t, err)
	must(t, s.CheckDocumentExtractionWork(ctx, job, docIDs))
	_, err = s.DB().ExecContext(ctx, `UPDATE conversation SET archive_state='deleted' WHERE id=?`, item.ID)
	must(t, err)
	requireForbidden(docIDs)
	_, err = s.DB().ExecContext(ctx, `UPDATE conversation SET archive_state='' WHERE id=?`, item.ID)
	must(t, err)
	must(t, s.CheckDocumentExtractionWork(ctx, job, docIDs))
	must(t, s.DeleteProject(ctx, item.ProjectID))
	requireForbidden(docIDs)
}

func TestDocumentPublicationAuthorizationSerializesACLMutation(t *testing.T) {
	s, _, job := documentAuthorizationFixture(t)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	docIDs := []string{"document"}
	publishing, release := make(chan struct{}), make(chan struct{})
	result, update := make(chan error, 1), make(chan error, 1)
	go func() {
		result <- s.WithDocumentPublicationAuthorization(ctx, job, docIDs, func() error {
			close(publishing)
			<-release
			return s.CheckDocumentExtractionWork(ctx, job, docIDs)
		})
	}()
	defer func() { close(release) }()
	select {
	case <-publishing:
	case err := <-result:
		t.Fatalf("publication exited early: %v", err)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	if s.mu.TryLock() {
		s.mu.Unlock()
		t.Fatal("publication ran without mutation lock")
	}
	updating := make(chan struct{})
	go func() {
		close(updating)
		update <- s.SetACLOverride(ctx, documentAccess(AccessRead))
	}()
	<-updating
	select {
	case err := <-update:
		t.Fatalf("ACL mutation returned during publication: %v", err)
	default:
	}
	// Release once verification of the held lock is complete.
	release <- struct{}{}
	must(t, <-result)
	must(t, <-update)
	if err := s.CheckDocumentExtractionWork(ctx, job, docIDs); !errors.Is(err, ErrForbidden) {
		t.Fatalf("post-publication authorization: %v, want forbidden", err)
	}
}
