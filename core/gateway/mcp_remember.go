package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/zwhu/memlane/core/domain"
	"github.com/zwhu/memlane/core/engine"
	"github.com/zwhu/memlane/core/gateway/mcp"
)

const (
	mcpQueuedMessage          = "已接收，等待保存"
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
}

func (s *Server) MCPRememberService() mcp.RememberService {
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
		remaining := time.Until(deadline) - mcpFastPathDeadlineMargin
		if remaining < budget {
			if remaining < 50*time.Millisecond {
				remaining = 50 * time.Millisecond
			}
			budget = remaining
		}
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

func (m *mcpRememberService) fastPathModelDigest(ctx context.Context) (string, bool) {
	s := m.server
	if !s.generationMu.TryLock() {
		return "", false
	}
	s.generationMu.Unlock()
	if hasPending, err := s.hasPendingGenerationHandoffs(ctx); err != nil || hasPending {
		return "", false
	}
	modelDigest, err := s.expectedActiveModelDigest(ctx)
	if err != nil || strings.TrimSpace(modelDigest) == "" {
		return "", false
	}
	return modelDigest, true
}

func (m *mcpRememberService) Remember(ctx context.Context, req mcp.RememberRequest) (mcp.RememberResult, error) {
	s := m.server
	if req.Project.ID == "" || req.Project.DatasetID == "" || req.IdempotencyKey == "" || req.ReceiptUser == "" || req.Kind == "" {
		return mcp.RememberResult{}, domain.ErrInvalidArgument
	}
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

	modelDigest, canFastPath := m.fastPathModelDigest(ctx)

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
		reply := mcp.RememberResult{
			OK:             true,
			Status:         "queued",
			TaskID:         taskID,
			EntryID:        result.Receipt.EntryID,
			DocumentID:     rememberDocumentID(req.Kind, "", result.Receipt.EntryID),
			IdempotencyKey: req.IdempotencyKey,
			DatasetID:      req.Project.DatasetID,
			Deduplicated:   result.Deduplicated,
			Message:        mcpQueuedMessage,
		}
		if result.InboxItem.Status == "unconfirmed" {
			reply.Status, reply.Message = "unconfirmed", "原文已保存，提炼结果待核对"
			if docID, err := s.cfg.Store.CaptureDocumentID(ctx, taskID); err == nil {
				reply.DocumentID = rememberDocumentID(req.Kind, docID, result.Receipt.EntryID)
			}
		}
		if result.Receipt.Status == "saved" && result.InboxItem.Status == "succeeded" {
			reply.Status, reply.Saved, reply.Message = "saved", true, ""
		}
		return reply, nil
	}

	requeue := func(entryID, docID string) (mcp.RememberResult, error) {
		finish, cancel := m.newFinalizeContext(ctx)
		defer cancel()
		status, err := s.cfg.Store.RequeueInboxItemWithStatus(finish, taskID)
		if err != nil {
			return mcp.RememberResult{}, err
		}
		switch status {
		case "cancelled_project_removed":
			return mcp.RememberResult{}, domain.ErrForbidden
		case "pending":
		default:
			return mcp.RememberResult{}, domain.ErrConflict
		}
		s.inbox.Notify()
		return mcp.RememberResult{
			OK:             true,
			Status:         "queued",
			Saved:          false,
			TaskID:         taskID,
			EntryID:        entryID,
			DocumentID:     rememberDocumentID(req.Kind, docID, entryID),
			IdempotencyKey: req.IdempotencyKey,
			DatasetID:      req.Project.DatasetID,
			Message:        mcpQueuedMessage,
		}, nil
	}

	fastCtx, cancelFast := m.fastPathContext(ctx)
	defer cancelFast()

	ingestRes, err := s.cfg.Engine.Ingest(fastCtx, legacyIngestReq)
	if err != nil {
		if isMCPClientRejection(err) {
			abortCtx, cancel := m.newFinalizeContext(ctx)
			defer cancel()
			cleanupErr := s.cfg.Store.AbortInlineCapture(abortCtx, taskID, req.IdempotencyKey)
			return mcp.RememberResult{}, errors.Join(err, cleanupErr)
		}
		return requeue("", "")
	}
	entryID := ingestRes.EntryID
	if entryID == "" {
		entryID = ingestRes.DocumentID
	}
	resultDocID := rememberDocumentID(req.Kind, ingestRes.DocumentID, entryID)
	if !ingestRes.OK || strings.TrimSpace(entryID) == "" {
		return requeue("", "")
	}

	saveCtx, cancelSave := m.newFinalizeContext(ctx)
	saveErr := s.cfg.Store.ConfirmCaptureStored(saveCtx, result.InboxItem, entryID, ingestRes.DocumentID)
	cancelSave()
	if saveErr != nil {
		return requeue(entryID, resultDocID)
	}

	if req.Kind != engine.IngestKindCaptureTrace {
		extractReq := engine.ExtractRequest{
			Scope:               engine.Scope{DatasetID: req.Project.DatasetID, UserID: req.UserID},
			ExpectedModelDigest: modelDigest,
			OutputLanguage:      s.cfg.OutputLanguage,
		}
		targetCaptureExtraction(&extractReq, req.Kind, sessionID, resultDocID)
		_, err := runImmediateCaptureExtraction(fastCtx, s.cfg.Store, s.cfg.Engine, []domain.CaptureInboxItem{result.InboxItem}, extractReq, s.cfg.Projector != nil)
		if errors.Is(err, errExtractionResultUnconfirmed) {
			return mcp.RememberResult{OK: true, Status: "unconfirmed", TaskID: taskID, EntryID: entryID,
				DocumentID: resultDocID, IdempotencyKey: req.IdempotencyKey, DatasetID: req.Project.DatasetID, Message: "原文已保存，提炼结果待核对"}, nil
		}
		if err != nil {
			return requeue(entryID, resultDocID)
		}
	}

	if s.cfg.Projector != nil {
		syncErrCh := make(chan error, 1)
		go func() {
			var syncErr error
			if req.Kind == engine.IngestKindCaptureTrace {
				_, syncErr = s.SyncDatasetSessions(fastCtx, req.Project.DatasetID)
			} else {
				_, syncErr = s.SyncDatasetCatalog(fastCtx, req.Project.DatasetID)
			}
			syncErrCh <- syncErr
		}()
		var publishFailed bool
		select {
		case err := <-syncErrCh:
			publishFailed = err != nil
		case <-fastCtx.Done():
			publishFailed = true
		}
		if publishFailed {
			// Extract already succeeded: never requeue capture_inbox (which would re-invoke LLM).
			// Atomically mark inbox succeeded and enqueue independent catalog publish retry.
			finishCtx, cancelFinish := m.newFinalizeContext(ctx)
			defer cancelFinish()
			if err := s.cfg.Store.CompleteInboxWithCatalogPublishState(finishCtx, taskID, req.Project.DatasetID, req.Project.ID, "pending", ""); err != nil {
				return mcp.RememberResult{}, err
			}
			s.inbox.Notify()
			return mcp.RememberResult{
				OK:             true,
				Status:         "queued",
				Saved:          false,
				TaskID:         taskID,
				EntryID:        entryID,
				DocumentID:     resultDocID,
				IdempotencyKey: req.IdempotencyKey,
				DatasetID:      req.Project.DatasetID,
				Message:        "记忆已生成，目录待更新",
			}, nil
		}
	}

	doneCtx, cancelDone := m.newFinalizeContext(ctx)
	doneErr := s.cfg.Store.MarkInboxSucceeded(doneCtx, taskID)
	cancelDone()
	if doneErr != nil {
		return mcp.RememberResult{}, doneErr
	}
	return mcp.RememberResult{
		OK:             true,
		Status:         "saved",
		Saved:          true,
		TaskID:         taskID,
		EntryID:        entryID,
		DocumentID:     resultDocID,
		IdempotencyKey: req.IdempotencyKey,
		DatasetID:      req.Project.DatasetID,
		Deduplicated:   ingestRes.Deduplicated,
	}, nil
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
	result, err := s.cfg.Store.SubmitRememberCapture(ctx, in, legacyDigests, claimInline)
	if errors.Is(err, domain.ErrNotFound) {
		return domain.EnqueueCaptureResult{}, domain.ErrForbidden
	}
	return result, err
}

func (m *mcpRememberService) LookupTask(ctx context.Context, agent domain.Agent, taskID string) (mcp.TaskStatusResult, error) {
	s := m.server
	item, err := s.cfg.Store.GetInboxItem(ctx, taskID)
	if err != nil {
		return mcp.TaskStatusResult{}, err
	}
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
	var entryID string
	saved := item.Status == "succeeded"
	if item.CaptureKey != "" {
		receipt, err := s.cfg.Store.GetCaptureReceipt(ctx, item.CaptureKey)
		if err != nil && !errors.Is(err, domain.ErrNotFound) {
			return mcp.TaskStatusResult{}, err
		}
		entryID = receipt.EntryID
		saved = saved && receipt.Status == "saved"
	}
	docID, _ := s.cfg.Store.CaptureDocumentID(ctx, taskID)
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
		DocumentID:     rememberDocumentID(engine.IngestKind(item.Kind), docID, entryID),
		IdempotencyKey: item.CaptureKey,
		LastError:      lastError,
		UpdatedAt:      item.UpdatedAt,
	}, nil
}
