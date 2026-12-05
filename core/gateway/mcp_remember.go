package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	"github.com/zwhu/memlane/core/domain"
	"github.com/zwhu/memlane/core/engine"
	"github.com/zwhu/memlane/core/gateway/mcp"
)

const (
	mcpQueuedMessage          = "已接收，等待保存"
	mcpPublishDeferredMessage = "记忆已生成，目录待更新"
	defaultMCPMaxObservers    = 64
	defaultMCPFastPathTimeout = 3 * time.Second
	defaultMCPFinalizeTimeout = 5 * time.Second
	mcpFastPathDeadlineMargin = 500 * time.Millisecond
)

// mcpInboxPayload aligns with Wave 2A's inboxPayload contract: user_id stays
// for v4 receipt metadata compatibility while engine_user_id is the trusted
// server-side identity forwarded to Engine.Scope.UserID on inbox replay.
type mcpInboxPayload struct {
	Content        json.RawMessage    `json:"content"`
	SourceMeta     engine.SourceMeta  `json:"source_meta"`
	UserID         string             `json:"user_id,omitempty"`
	EngineUserID   string             `json:"engine_user_id,omitempty"`
	ExtractMode    captureExtractMode `json:"extract_mode"`
	IdempotencyKey string             `json:"idempotency_key,omitempty"`
}

type mcpRememberService struct {
	server          *Server
	fastPathTimeout time.Duration
	finalizeTimeout time.Duration
	maxObservers    int
	activeObservers atomic.Int32
}

func (s *Server) MCPRememberService() mcp.RememberService {
	if s.cfg.Unified != nil {
		return unifiedRememberService{s}
	}
	return &mcpRememberService{
		server:          s,
		fastPathTimeout: defaultMCPFastPathTimeout,
		finalizeTimeout: defaultMCPFinalizeTimeout,
	}
}

func (m *mcpRememberService) fastPathContext(ctx context.Context) (context.Context, context.CancelFunc) {
	budget := m.fastPathTimeout
	if budget <= 0 {
		budget = defaultMCPFastPathTimeout
	}
	if deadline, ok := ctx.Deadline(); ok {
		until := time.Until(deadline)
		// Preserve a short ingest window for callers already inside the margin.
		// The completion observer separately skips waiting inside that margin.
		budget = min(budget, until, max(until-mcpFastPathDeadlineMargin, 50*time.Millisecond))
	}
	return context.WithTimeout(ctx, budget)
}

func (m *mcpRememberService) newFinalizeContext(ctx context.Context) (context.Context, context.CancelFunc) {
	timeout := m.finalizeTimeout
	if timeout <= 0 {
		timeout = defaultMCPFinalizeTimeout
	}
	return context.WithTimeout(context.WithoutCancel(ctx), timeout)
}

func rememberDocumentID(kind engine.IngestKind, docID, entryID string) string {
	if strings.TrimSpace(docID) != "" {
		return docID
	}
	if kind == engine.IngestKindDocument {
		return entryID
	}
	return ""
}

func isMCPClientRejection(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, domain.ErrInvalidArgument) || errors.Is(err, domain.ErrForbidden) ||
		errors.Is(err, engine.ErrInvalidArgument) || errors.Is(err, engine.ErrNotUTF8Text) ||
		errors.Is(err, engine.ErrContentTooLarge) || errors.Is(err, engine.ErrForbidden) ||
		errors.Is(err, engine.ErrUnauthorized) || errors.Is(err, engine.ErrPathDenied) {
		return true
	}
	var engErr *engine.EngineError
	if errors.As(err, &engErr) && engErr != nil {
		code := engErr.StatusCode
		return code >= http.StatusBadRequest && code < http.StatusInternalServerError &&
			code != http.StatusRequestTimeout && code != http.StatusConflict && code != http.StatusTooManyRequests
	}
	return false
}

func (m *mcpRememberService) canIngestInline(ctx context.Context) bool {
	s := m.server
	if !s.generationMu.TryLock() {
		return false
	}
	s.generationMu.Unlock()
	if hasPending, err := s.hasPendingGenerationHandoffs(ctx); err != nil || hasPending {
		return false
	}
	modelDigest, err := s.expectedActiveModelDigest(ctx)
	return err == nil && strings.TrimSpace(modelDigest) != ""
}

func (m *mcpRememberService) Remember(ctx context.Context, req mcp.RememberRequest) (mcp.RememberResult, error) {
	s := m.server
	if req.Project.ID == "" || req.Project.DatasetID == "" || req.IdempotencyKey == "" || req.ReceiptUser == "" || req.Kind == "" {
		return mcp.RememberResult{}, domain.ErrInvalidArgument
	}
	fastCtx, cancelFast := m.fastPathContext(ctx)
	defer cancelFast()
	sessionID := req.SessionID
	if sessionID == "" && req.Kind != engine.IngestKindDocument {
		sessionID = req.IdempotencyKey
	}
	receiptSessionID := req.SessionID
	if receiptSessionID == "" {
		receiptSessionID = req.IdempotencyKey
	}
	receiptMessageID := req.MessageID
	if receiptMessageID == "" {
		receiptMessageID = req.IdempotencyKey
	}
	contentRaw, err := json.Marshal(req.Content)
	if err != nil {
		return mcp.RememberResult{}, err
	}
	sourceMeta := engine.SourceMeta{
		SessionID:        sessionID,
		ContextDate:      req.ContextDate,
		ExternalMetadata: req.Metadata,
	}
	payload := mcpInboxPayload{
		Content:        contentRaw,
		SourceMeta:     sourceMeta,
		UserID:         req.UserID,
		EngineUserID:   req.UserID,
		ExtractMode:    captureExtractDefault,
		IdempotencyKey: req.IdempotencyKey,
	}
	payloadJSON, err := json.Marshal(payload)
	if err != nil {
		return mcp.RememberResult{}, err
	}
	payloadSHA := digest(payloadJSON)
	storedContent := req.Content
	if req.Kind == engine.IngestKindCaptureTrace && domain.ValidRememberContent(string(req.Kind), contentRaw) {
		if fields, ok := decodeTraceContainer(string(contentRaw)).(map[string]any); ok {
			storedContent = retainTrace(fields)
			payload.Content, err = json.Marshal(storedContent)
			if err != nil {
				return mcp.RememberResult{}, err
			}
			payloadJSON, err = json.Marshal(payload)
			if err != nil {
				return mcp.RememberResult{}, err
			}
		}
	}
	legacyIngestReq := engine.IngestRequest{
		Scope:          engine.Scope{DatasetID: req.Project.DatasetID, UserID: req.UserID},
		Kind:           req.Kind,
		IdempotencyKey: req.IdempotencyKey,
		Content:        req.Content,
		SourceMeta:     sourceMeta,
	}
	legacyCanonicalRaw, err := json.Marshal(legacyIngestReq)
	if err != nil {
		return mcp.RememberResult{}, err
	}
	legacyCanonicalSHA := digest(legacyCanonicalRaw)
	var legacyRawSHA string
	if req.RawContent != nil {
		legacyRawReq := legacyIngestReq
		legacyRawReq.Content = req.RawContent
		if legacyRawBytes, err := json.Marshal(legacyRawReq); err == nil {
			legacyRawSHA = digest(legacyRawBytes)
		}
	}
	taskID := tupleDigest("mcp", req.Agent.ID, req.Project.DatasetID, req.IdempotencyKey)

	canFastPath := m.canIngestInline(fastCtx)

	legacyDigests := []string{legacyCanonicalSHA}
	if legacyRawSHA != "" {
		legacyDigests = append(legacyDigests, legacyRawSHA)
	}
	result, err := m.submitCapture(ctx, req, domain.EnqueueCaptureInput{
		Receipt: domain.CaptureReceipt{
			CaptureKey: req.IdempotencyKey, UserID: req.ReceiptUser, DatasetID: req.Project.DatasetID,
			SessionID: receiptSessionID, MessageID: receiptMessageID, PayloadSHA256: payloadSHA, EntryType: string(req.Kind),
		},
		Inbox: domain.CaptureInboxItem{
			ID: taskID, ProjectID: req.Project.ID, DatasetID: req.Project.DatasetID, AgentID: req.Agent.ID,
			SessionID: receiptSessionID, MessageID: receiptMessageID, CaptureKey: req.IdempotencyKey,
			Kind: string(req.Kind), PayloadJSON: string(payloadJSON),
		},
		Limits: s.captureLimits(),
	}, legacyDigests, canFastPath)
	if err != nil {
		return mcp.RememberResult{}, err
	}
	if result.NeedsInboxWake {
		s.inbox.Notify()
	}
	taskID = result.InboxItem.ID
	if !result.ClaimedInline {
		return m.durableRememberReply(ctx, req, taskID, result.Deduplicated)
	}

	holdArchiveSlots := rememberUsesArchive(req.Kind)
	var released atomic.Bool
	releaseInline := func() {
		if holdArchiveSlots && released.CompareAndSwap(false, true) {
			s.inbox.releaseDatasetAll(req.Project.DatasetID)
		}
	}
	defer releaseInline()

	checkDeleted := func(ctx context.Context) error {
		if !holdArchiveSlots {
			return nil
		}
		deleted, err := s.cfg.Store.RememberTaskDeleted(ctx, result.InboxItem)
		if deleted {
			return domain.ErrConflict
		}
		return err
	}
	requeue := func() (mcp.RememberResult, error) {
		finish, cancel := m.newFinalizeContext(ctx)
		defer cancel()
		status, err := s.cfg.Store.RequeueInboxItemAttemptWithStatus(finish, result.InboxItem)
		releaseInline()
		if deletedErr := checkDeleted(finish); deletedErr != nil {
			return mcp.RememberResult{}, deletedErr
		}
		if errors.Is(err, domain.ErrConflict) {
			return m.durableRememberReply(finish, req, taskID, false)
		}
		if err != nil {
			return mcp.RememberResult{}, err
		}
		switch status {
		case "cancelled_project_removed":
			return mcp.RememberResult{}, domain.ErrForbidden
		case "pending":
			s.inbox.Notify()
			return mcp.RememberResult{
				OK: true, Status: "queued", TaskID: taskID, DatasetID: req.Project.DatasetID,
				IdempotencyKey: req.IdempotencyKey, Message: mcpQueuedMessage,
			}, nil
		default:
			return mcp.RememberResult{}, domain.ErrConflict
		}
	}

	ingestReq := legacyIngestReq
	ingestReq.Content = storedContent
	ingestRes, err := s.cfg.Engine.Ingest(fastCtx, ingestReq)
	if isMCPClientRejection(err) {
		finish, cancel := m.newFinalizeContext(ctx)
		defer cancel()
		abortErr := s.cfg.Store.AbortInlineCaptureAttempt(finish, result.InboxItem)
		releaseInline()
		if deletedErr := checkDeleted(finish); deletedErr != nil {
			return mcp.RememberResult{}, deletedErr
		}
		if errors.Is(abortErr, domain.ErrConflict) {
			return m.durableRememberReply(finish, req, taskID, false)
		}
		return mcp.RememberResult{}, errors.Join(err, abortErr)
	}
	entryID := ingestRes.EntryID
	if entryID == "" {
		entryID = ingestRes.DocumentID
	}
	if err != nil || !ingestRes.OK || strings.TrimSpace(entryID) == "" {
		return requeue()
	}

	changed, drain, unsub := s.inbox.SubscribeTask(taskID, req.Project.DatasetID)
	defer unsub()
	saveCtx, cancelSave := m.newFinalizeContext(ctx)
	saveErr := s.cfg.Store.ConfirmCaptureAndHandoff(saveCtx, result.InboxItem, entryID, ingestRes.DocumentID)
	releaseInline()
	cancelSave()
	if saveErr != nil {
		if errors.Is(saveErr, domain.ErrForbidden) {
			return mcp.RememberResult{}, domain.ErrForbidden
		}
		finish, cancel := m.newFinalizeContext(ctx)
		defer cancel()
		if deletedErr := checkDeleted(finish); deletedErr != nil {
			return mcp.RememberResult{}, deletedErr
		}
		if errors.Is(saveErr, domain.ErrConflict) {
			return m.durableRememberReply(finish, req, taskID, false)
		}
		return mcp.RememberResult{}, saveErr
	}
	s.inbox.Notify()
	return m.observeCompletion(ctx, fastCtx, req, taskID, ingestRes.Deduplicated, changed, drain)
}

func (m *mcpRememberService) observeCompletion(ctx, fastCtx context.Context, req mcp.RememberRequest, taskID string, deduplicated bool, changed, drain <-chan struct{}) (mcp.RememberResult, error) {
	s := m.server
	finalReply := func() (mcp.RememberResult, error) {
		finish, cancel := m.newFinalizeContext(ctx)
		defer cancel()
		return m.durableRememberReply(finish, req, taskID, deduplicated)
	}
	deadline, hasDeadline := ctx.Deadline()
	if !s.inbox.IsRunning() || s.isObserverShuttingDown() || fastCtx.Err() != nil ||
		(hasDeadline && time.Until(deadline) <= mcpFastPathDeadlineMargin) {
		return finalReply()
	}

	limit := m.maxObservers
	if limit <= 0 {
		limit = defaultMCPMaxObservers
	}
	if m.activeObservers.Add(1) > int32(limit) {
		m.activeObservers.Add(-1)
		return finalReply()
	}
	defer m.activeObservers.Add(-1)

	stop := s.observerStopChan()
	ticker := time.NewTicker(25 * time.Millisecond)
	defer ticker.Stop()
	for {
		reply, done, err := m.observeStep(fastCtx, req, taskID, deduplicated)
		if err != nil && fastCtx.Err() != nil && errors.Is(err, fastCtx.Err()) {
			return finalReply()
		}
		if err != nil || done {
			return reply, err
		}
		select {
		case <-changed:
		case <-ticker.C:
		case <-drain:
			return finalReply()
		case <-stop:
			return finalReply()
		case <-fastCtx.Done():
			return finalReply()
		}
	}
}

func (m *mcpRememberService) durableRememberReply(ctx context.Context, req mcp.RememberRequest, taskID string, deduplicated bool) (mcp.RememberResult, error) {
	reply, _, err := m.readRememberReply(ctx, req, taskID, deduplicated, false)
	return reply, err
}

func (m *mcpRememberService) observeStep(ctx context.Context, req mcp.RememberRequest, taskID string, deduplicated bool) (mcp.RememberResult, bool, error) {
	return m.readRememberReply(ctx, req, taskID, deduplicated, true)
}

func (m *mcpRememberService) readRememberReply(ctx context.Context, req mcp.RememberRequest, taskID string, deduplicated, observing bool) (mcp.RememberResult, bool, error) {
	s := m.server
	if err := s.registryMu.LockContext(ctx); err != nil {
		return mcp.RememberResult{}, true, err
	}
	defer s.registryMu.Unlock()
	proj, err := s.cfg.Store.GetProject(ctx, req.Project.ID)
	if errors.Is(err, domain.ErrNotFound) {
		return mcp.RememberResult{}, true, domain.ErrForbidden
	}
	if err != nil {
		return mcp.RememberResult{}, true, err
	}
	if proj.DatasetID != req.Project.DatasetID {
		return mcp.RememberResult{}, true, domain.ErrForbidden
	}
	acl, err := s.cfg.Store.EvaluateProjectACL(ctx, proj.ID, req.Agent.ID)
	if err != nil {
		return mcp.RememberResult{}, true, err
	}
	if acl.Access != domain.AccessMaintain {
		return mcp.RememberResult{}, true, domain.ErrForbidden
	}
	detail, err := s.cfg.Store.GetCaptureTaskDetail(ctx, taskID)
	if errors.Is(err, domain.ErrNotFound) {
		return mcp.RememberResult{}, true, domain.ErrConflict
	}
	if err != nil {
		return mcp.RememberResult{}, true, err
	}
	deleted, err := m.taskDeleted(ctx, detail)
	if err != nil {
		return mcp.RememberResult{}, true, err
	}
	if deleted {
		return mcp.RememberResult{}, true, domain.ErrConflict
	}
	reply := mcp.RememberResult{
		OK: true, Status: "queued", TaskID: taskID, EntryID: detail.Receipt.EntryID,
		DocumentID:     rememberDocumentID(req.Kind, detail.DocumentID, detail.Receipt.EntryID),
		IdempotencyKey: req.IdempotencyKey, DatasetID: req.Project.DatasetID,
		Deduplicated: deduplicated, Message: mcpQueuedMessage,
	}
	switch detail.Item.Status {
	case "cancelled_project_removed":
		return mcp.RememberResult{}, true, domain.ErrForbidden
	case "unconfirmed":
		reply.Status, reply.Message = "unconfirmed", "原文已保存，提炼结果待核对"
		return reply, true, nil
	case "failed":
		reply.OK, reply.Status = false, "failed"
		_, reply.Message, _ = describeInboxFailure(detail.Item.LastError)
		return reply, true, nil
	case "succeeded":
		if hasSavedReceipt(detail) {
			if m.taskPublished(ctx, detail) {
				reply.Status, reply.Saved, reply.Message = "saved", true, ""
				return reply, true, nil
			}
			reply.Message = mcpPublishDeferredMessage
			return reply, !observing || m.taskPublishFailedOrDeferred(ctx, detail), nil
		}
	}
	return reply, !observing, nil
}

func hasSavedReceipt(detail domain.CaptureTaskDetail) bool {
	return detail.Item.CaptureKey == "" || (detail.HasReceipt && detail.Receipt.Status == "saved")
}

func (m *mcpRememberService) taskDeleted(ctx context.Context, detail domain.CaptureTaskDetail) (bool, error) {
	if !rememberUsesArchive(engine.IngestKind(detail.Item.Kind)) {
		return false, nil
	}
	if detail.ArchiveState == "deleted" {
		return true, nil
	}
	return m.server.cfg.Store.RememberTaskDeleted(ctx, detail.Item)
}

func (m *mcpRememberService) taskPublished(ctx context.Context, detail domain.CaptureTaskDetail) bool {
	s := m.server
	item := detail.Item
	if s.cfg.Projector == nil || item.Attempts == 0 {
		return true
	}
	published, known := s.inbox.taskPublicationState(item.ID)
	if published {
		return true
	}
	st, err := s.cfg.Store.GetCatalogPublishState(ctx, item.DatasetID)
	if item.Kind == string(engine.IngestKindCaptureTrace) {
		return !known && ctx.Err() == nil && !(err == nil && st.Status == "failed" && st.UpdatedAt >= item.UpdatedAt)
	}
	if err != nil || st.Status != "ok" || st.UpdatedAt == "" {
		return false
	}
	if known {
		return st.UpdatedAt >= item.UpdatedAt && st.UpdatedAt >= detail.ExtractEngineResultAt
	}
	// The catalog commit precedes the inbox success write.
	if detail.ExtractEngineResultAt != "" {
		return st.UpdatedAt >= detail.ExtractEngineResultAt
	}
	return detail.ExtractWorkPhase == "not_required" || st.UpdatedAt >= detail.Receipt.UpdatedAt
}

func (m *mcpRememberService) taskPublishFailedOrDeferred(ctx context.Context, detail domain.CaptureTaskDetail) bool {
	published, known := m.server.inbox.taskPublicationState(detail.Item.ID)
	if known {
		return !published
	}
	st, err := m.server.cfg.Store.GetCatalogPublishState(ctx, detail.Item.DatasetID)
	return err == nil && st.Status == "failed"
}

func rememberUsesArchive(kind engine.IngestKind) bool {
	return kind == engine.IngestKindCaptureQA || kind == engine.IngestKindCaptureTrace
}

func (m *mcpRememberService) submitCapture(ctx context.Context, req mcp.RememberRequest, in domain.EnqueueCaptureInput, legacyDigests []string, claimInline bool) (domain.EnqueueCaptureResult, error) {
	s := m.server
	s.registryMu.Lock()
	defer s.registryMu.Unlock()
	proj, err := s.cfg.Store.GetProject(ctx, req.Project.ID)
	if errors.Is(err, domain.ErrNotFound) {
		return domain.EnqueueCaptureResult{}, domain.ErrForbidden
	}
	if err != nil {
		return domain.EnqueueCaptureResult{}, err
	}
	if proj.DatasetID != req.Project.DatasetID ||
		domain.IsProtectedProject(proj.Name, proj.DatasetName) ||
		domain.IsProtectedProject(proj.ID, proj.DatasetID) {
		return domain.EnqueueCaptureResult{}, domain.ErrForbidden
	}
	acl, err := s.cfg.Store.EvaluateProjectACL(ctx, proj.ID, req.Agent.ID)
	if err != nil {
		return domain.EnqueueCaptureResult{}, err
	}
	if acl.Access != domain.AccessMaintain {
		return domain.EnqueueCaptureResult{}, domain.ErrForbidden
	}
	// Cleanup and worker claims use the same registry -> claim ordering.
	// Hold claimMu until the database claim and active slots are both visible.
	claimInline = claimInline && !s.isObserverShuttingDown()
	archiveInline := claimInline && rememberUsesArchive(req.Kind)
	if archiveInline {
		s.inbox.claimMu.Lock()
		defer s.inbox.claimMu.Unlock()
		dataset := domain.CatalogIdentityKey(req.Project.DatasetID)
		busy := slices.ContainsFunc(s.inbox.allActiveDatasetsSnapshot(), func(active string) bool {
			return domain.CatalogIdentityKey(active) == dataset
		})
		claimInline = !busy && s.inbox.heavySlotsAvailableLocked()
	}
	result, err := s.cfg.Store.SubmitRememberCapture(ctx, in, legacyDigests, claimInline)
	if err == nil && archiveInline && result.ClaimedInline {
		s.inbox.markDatasetAllActive(req.Project.DatasetID)
	}
	if errors.Is(err, domain.ErrNotFound) {
		return domain.EnqueueCaptureResult{}, domain.ErrForbidden
	}
	return result, err
}

func (m *mcpRememberService) LookupTask(ctx context.Context, agent domain.Agent, taskID string) (mcp.TaskStatusResult, error) {
	s := m.server
	s.registryMu.Lock()
	defer s.registryMu.Unlock()
	detail, err := s.cfg.Store.GetCaptureTaskDetail(ctx, taskID)
	if err != nil {
		return mcp.TaskStatusResult{}, err
	}
	item := detail.Item
	if item.AgentID != agent.ID {
		return mcp.TaskStatusResult{}, domain.ErrForbidden
	}
	project, err := s.cfg.Store.GetProject(ctx, item.ProjectID)
	if err != nil {
		return mcp.TaskStatusResult{}, domain.ErrForbidden
	}
	if domain.IsProtectedProject(project.Name, project.DatasetName) ||
		domain.IsProtectedProject(project.ID, project.DatasetID) {
		return mcp.TaskStatusResult{}, domain.ErrForbidden
	}
	acl, err := s.cfg.Store.EvaluateProjectACL(ctx, project.ID, agent.ID)
	if err != nil {
		return mcp.TaskStatusResult{}, err
	}
	if acl.Access != domain.AccessRead && acl.Access != domain.AccessMaintain {
		return mcp.TaskStatusResult{}, domain.ErrForbidden
	}
	deleted, err := m.taskDeleted(ctx, detail)
	if err != nil {
		return mcp.TaskStatusResult{}, err
	}
	if deleted {
		return mcp.TaskStatusResult{
			OK: true, TaskID: item.ID, ProjectID: item.ProjectID, DatasetID: item.DatasetID,
			Status: "deleted", IdempotencyKey: item.CaptureKey, UpdatedAt: item.UpdatedAt,
		}, nil
	}
	entryID := detail.Receipt.EntryID
	saved := item.Status == "succeeded" && hasSavedReceipt(detail) && m.taskPublished(ctx, detail)
	lastError := ""
	if item.LastError != "" {
		lastError = sanitizeError(errors.New(item.LastError))
	}
	return mcp.TaskStatusResult{
		OK:             true,
		TaskID:         item.ID,
		ProjectID:      item.ProjectID,
		DatasetID:      item.DatasetID,
		Status:         item.Status,
		Saved:          saved,
		EntryID:        entryID,
		DocumentID:     rememberDocumentID(engine.IngestKind(item.Kind), detail.DocumentID, entryID),
		IdempotencyKey: item.CaptureKey,
		LastError:      lastError,
		UpdatedAt:      item.UpdatedAt,
	}, nil
}
