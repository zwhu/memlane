package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"slices"
	"time"

	"github.com/google/uuid"
	"github.com/zwhu/memlane/core/domain"
	"github.com/zwhu/memlane/core/engine"
)

type toolGraphBatchReceipt struct {
	Intent       engine.ToolGraphBatchRequest `json:"intent"`
	Result       engine.ToolGraphBatchResult  `json:"result"`
	SkippedKnown bool                         `json:"skipped_known,omitempty"`
}

func (s *Server) persistToolGraphPayload(ctx context.Context, job domain.ToolGraphJob, payload toolGraphJobPayload, publish bool) error {
	raw, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	job.PayloadJSON = string(raw)
	return s.cfg.Store.SaveToolGraphJob(ctx, job, publish && s.cfg.Projector != nil)
}

func checkedToolGraphBatch(ctx context.Context, runner engine.ToolGraphBatchEngine, req engine.ToolGraphBatchRequest) (engine.ToolGraphBatchResult, error) {
	res, err := runner.ToolGraphBatch(ctx, req)
	if err != nil {
		return res, err
	}
	if res.Token != req.Token || res.DatasetID != req.Scope.DatasetID ||
		(req.Batch != nil && res.DocumentID != req.Batch.DocumentID) {
		return res, errors.New("tool_graph_batch_receipt_mismatch")
	}
	return res, nil
}

func (s *Server) runBatchedToolGraph(ctx context.Context, job domain.ToolGraphJob, plan toolGraphPreviewPlan, digest string, runner engine.ToolGraphBatchEngine, beforeStart func(context.Context) error) error {
	for _, reviewed := range plan.Scope {
		start, offset := reviewed.Persisted, 0
		for ctx.Err() == nil {
			if beforeStart != nil {
				if err := beforeStart(ctx); err != nil {
					return err
				}
			}
			req := engine.ToolGraphBatchRequest{
				Scope: engine.Scope{DatasetID: job.DatasetID, UserID: job.UserID}, OperationID: job.OperationID, Token: uuid.NewString(),
				Review: reviewed, ExcludedEntryIDs: plan.ExcludedEntryIDs, Start: start, Offset: offset, Action: "prepare",
			}
			prepared, err := checkedToolGraphBatch(ctx, runner, req)
			if err != nil {
				return err
			}
			if prepared.Outcome == "exhausted" && prepared.Batch == nil {
				break
			}
			batch := prepared.Batch
			if prepared.Outcome != "prepared" || batch == nil || batch.SessionID != reviewed.SessionID ||
				batch.Start < reviewed.Persisted || batch.Offset != offset || batch.End > reviewed.Total ||
				batch.End < batch.Start || batch.End == batch.Start && batch.NextOffset <= offset ||
				batch.End > batch.Start && batch.NextOffset != 0 ||
				(batch.DocumentID == "") != (batch.ContentSHA256 == "" && batch.ContentMD5 == "") {
				return errors.New("tool_graph_batch_scope_unverified")
			}
			req.Action, req.Batch = "run", batch
			req.Text, req.NodeSet = prepared.Text, prepared.NodeSet
			req.ExpectedModelDigest, req.OutputLanguage = digest, s.cfg.OutputLanguage
			if beforeStart != nil {
				if err := beforeStart(ctx); err != nil {
					return err
				}
			}
			if err := s.updateToolGraphBatch(ctx, job.OperationID, req, nil); err != nil {
				return err
			}
			req.BeforeStart = beforeStart
			batchCtx, stop := context.WithTimeout(context.WithoutCancel(ctx), 20*time.Minute)
			receipt, err := checkedToolGraphBatch(batchCtx, runner, req)
			stop()
			if err != nil {
				return err
			}
			if receipt.Outcome != "completed" || batch.End > batch.Start && !receipt.WatermarkConfirmed {
				return errors.New("tool_graph_batch_completion_unverified")
			}
			finish, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
			err = s.updateToolGraphBatch(finish, job.OperationID, req, &receipt)
			cancel()
			if err != nil {
				return err
			}
			start, offset = batch.End, batch.NextOffset
			if batch.End == reviewed.Total {
				break
			}
		}
	}
	return ctx.Err()
}

func (s *Server) updateToolGraphBatch(ctx context.Context, operationID string, req engine.ToolGraphBatchRequest, receipt *engine.ToolGraphBatchResult) error {
	s.toolGraph.mu.Lock()
	defer s.toolGraph.mu.Unlock()
	job, err := s.cfg.Store.GetToolGraphJob(ctx, toolGraphJobScopeControl, operationID)
	if err != nil {
		return err
	}
	if job.Status != "running" && (job.Status != "stopping" || receipt == nil) {
		return context.Canceled
	}
	var payload toolGraphJobPayload
	if err := json.Unmarshal([]byte(job.PayloadJSON), &payload); err != nil {
		return err
	}
	if receipt == nil {
		payload.CurrentBatch = &req
		return s.persistToolGraphPayload(ctx, job, payload, false)
	}
	if payload.CurrentBatch == nil || payload.CurrentBatch.Token != req.Token {
		return errors.New("tool_graph_batch_intent_changed")
	}
	payload.BatchReceipts = append(payload.BatchReceipts, toolGraphBatchReceipt{Intent: req, Result: *receipt, SkippedKnown: true})
	payload.CurrentBatch = nil
	return s.persistToolGraphPayload(ctx, job, payload, false)
}

func hasPublishedToolGraphBatch(receipts []toolGraphBatchReceipt) bool {
	return slices.ContainsFunc(receipts, func(batch toolGraphBatchReceipt) bool {
		return batch.Result.Outcome == "completed" && batch.Result.DocumentID != "" && !batch.Result.Skipped
	})
}

func (s *Server) hasPublishedToolGraphBatches(ctx context.Context, scope engine.Scope, receipts []toolGraphBatchReceipt) bool {
	_, batched := s.cfg.Engine.(engine.ToolGraphBatchEngine)
	for _, batch := range receipts {
		if batch.Result.Outcome != "completed" || batch.Result.DocumentID == "" || batch.Result.Skipped {
			continue
		}
		if batch.SkippedKnown || !batched {
			return true
		}
		// Legacy receipts can carry a reserved document ID for an empty graph.
		itemScope := scope
		if batch.Intent.Scope.DatasetID != "" {
			itemScope = batch.Intent.Scope
		}
		_, err := s.cfg.Engine.GetItem(ctx, itemScope, batch.Result.DocumentID)
		if errors.Is(err, engine.ErrNotFound) || errors.Is(err, engine.ErrDatasetNotProvisioned) {
			continue
		}
		return true
	}
	return false
}

func toolGraphScopeSettled(payload toolGraphJobPayload) bool {
	return len(payload.Scope) > 0 && !slices.ContainsFunc(payload.Scope, func(scope engine.ToolGraphSessionPreview) bool {
		return !slices.ContainsFunc(payload.BatchReceipts, func(receipt toolGraphBatchReceipt) bool {
			return receipt.Intent.Review == scope && receipt.Intent.Batch != nil &&
				receipt.Intent.Batch.End == scope.Total && receipt.Result.Outcome == "completed" &&
				receipt.Result.WatermarkConfirmed
		})
	})
}

func (s *Server) finishToolGraphBatch(ctx context.Context, operationID string, runErr error) error {
	s.toolGraph.mu.Lock()
	defer s.toolGraph.mu.Unlock()
	job, err := s.cfg.Store.GetToolGraphJob(ctx, toolGraphJobScopeControl, operationID)
	if err != nil {
		return err
	}
	var payload toolGraphJobPayload
	if err := json.Unmarshal([]byte(job.PayloadJSON), &payload); err != nil {
		return err
	}
	scope := engine.Scope{DatasetID: job.DatasetID, UserID: job.UserID}
	revoked := errors.Is(runErr, domain.ErrToolGraphScopeRevoked)
	if job.Status == "queued" || job.Status == "running" {
		if payload.CurrentBatch == nil && (runErr == nil || !revoked && toolGraphScopeSettled(payload)) {
			job.Status, job.EndedAt = "completed", toolGraphNowUTC()
			return s.persistToolGraphPayload(ctx, job, payload, s.hasPublishedToolGraphBatches(ctx, scope, payload.BatchReceipts))
		}
		job.Status, job.ErrorCode = "stopping", sanitizeError(runErr)
		payload.StopOutcome = "failed"
	}
	if job.Status != "stopping" {
		return nil
	}
	if revoked {
		job.ErrorCode, payload.StopOutcome = "", "cancelled"
	} else if payload.StopOutcome == "" {
		payload.StopOutcome = "failed"
	}
	if payload.CurrentBatch == nil {
		job.Status, job.EndedAt = payload.StopOutcome, toolGraphNowUTC()
		return s.persistToolGraphPayload(ctx, job, payload, s.hasPublishedToolGraphBatches(ctx, scope, payload.BatchReceipts))
	}
	return s.persistToolGraphPayload(ctx, job, payload, false)
}

func (s *Server) cleanupToolGraphBatch(ctx context.Context, operationID string, runner engine.ToolGraphBatchEngine) error {
	job, err := s.cfg.Store.GetToolGraphJob(ctx, toolGraphJobScopeControl, operationID)
	if err != nil || job.Status != "stopping" {
		return err
	}
	var payload toolGraphJobPayload
	if err := json.Unmarshal([]byte(job.PayloadJSON), &payload); err != nil {
		return err
	}
	req := payload.CurrentBatch
	var receipt engine.ToolGraphBatchResult
	if req != nil {
		cleanup := *req
		cleanup.Action, cleanup.ExpectedModelDigest, cleanup.OutputLanguage = "cleanup", "", ""
		receipt, err = checkedToolGraphBatch(ctx, runner, cleanup)
		if err != nil {
			return err
		}
		switch receipt.Outcome {
		case "completed", "shared", "absent":
		case "deleted":
			if len(receipt.CleanupReceipt) == 0 {
				return errors.New("tool_graph_cleanup_receipt_missing")
			}
		default:
			return errors.New("tool_graph_cleanup_receipt_unverified")
		}
	}
	s.toolGraph.mu.Lock()
	defer s.toolGraph.mu.Unlock()
	job, err = s.cfg.Store.GetToolGraphJob(ctx, toolGraphJobScopeControl, operationID)
	if err != nil || job.Status != "stopping" {
		return err
	}
	payload = toolGraphJobPayload{}
	if err := json.Unmarshal([]byte(job.PayloadJSON), &payload); err != nil {
		return err
	}
	if req != nil {
		if payload.CurrentBatch == nil || payload.CurrentBatch.Token != req.Token {
			return errors.New("tool_graph_batch_intent_changed")
		}
		payload.BatchReceipts = append(payload.BatchReceipts, toolGraphBatchReceipt{Intent: *req, Result: receipt, SkippedKnown: true})
		payload.CurrentBatch = nil
	} else if payload.CurrentBatch != nil {
		return errors.New("tool_graph_batch_intent_changed")
	}
	job.Status, job.EndedAt = payload.StopOutcome, toolGraphNowUTC()
	if job.Status == "" {
		job.Status = "failed"
	}
	if job.Status == "failed" && toolGraphScopeSettled(payload) {
		job.Status, job.ErrorCode = "completed", ""
	}
	scope := engine.Scope{DatasetID: job.DatasetID, UserID: job.UserID}
	if err := s.persistToolGraphPayload(ctx, job, payload, s.hasPublishedToolGraphBatches(ctx, scope, payload.BatchReceipts)); err != nil {
		return err
	}
	if s.inbox != nil {
		s.inbox.Notify()
	}
	return nil
}

func (s *Server) recoverToolGraphBatches(ctx context.Context) {
	runner, ok := s.cfg.Engine.(engine.ToolGraphBatchEngine)
	if !ok {
		return
	}
	ticker := time.NewTicker(5 * time.Second)
	defer ticker.Stop()
	for {
		s.retryToolGraphCleanup(ctx, runner)
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func (s *Server) retryToolGraphCleanup(ctx context.Context, runner engine.ToolGraphBatchEngine) {
	jobs, err := s.cfg.Store.ListToolGraphJobs(ctx, toolGraphJobScopeControl)
	if err != nil {
		return
	}
	for _, job := range jobs {
		if job.Status != "queued" && job.Status != "stopping" && job.Status != "running" {
			continue
		}
		var payload toolGraphJobPayload
		if json.Unmarshal([]byte(job.PayloadJSON), &payload) != nil || !payload.Batched {
			continue
		}
		s.toolGraph.mu.Lock()
		if s.toolGraph.dispatchContext().Err() != nil || s.toolGraph.cancels[job.OperationID] != nil {
			s.toolGraph.mu.Unlock()
			continue
		}
		cleanupCtx, cancel := context.WithTimeout(ctx, time.Minute)
		if s.toolGraph.cancels == nil {
			s.toolGraph.cancels = map[string]context.CancelFunc{}
		}
		s.toolGraph.cancels[job.OperationID] = cancel
		s.toolGraph.mu.Unlock()
		err := s.finishToolGraphBatch(cleanupCtx, job.OperationID, errors.New("tool_graph_interrupted"))
		if err == nil {
			err = s.cleanupToolGraphBatch(cleanupCtx, job.OperationID, runner)
		}
		cancel()
		s.toolGraph.mu.Lock()
		delete(s.toolGraph.cancels, job.OperationID)
		s.toolGraph.mu.Unlock()
		if err != nil && ctx.Err() == nil {
			log.Printf("gateway tool graph cleanup: operation=%s err=%s", job.OperationID, sanitizeError(err))
		}
	}
}

func isToolGraphCleanupPending(err error) bool {
	var engineErr *engine.EngineError
	return errors.As(err, &engineErr) && engineErr.Code == "tool_graph_cleanup_pending"
}

func guardToolGraphCleanup(ctx context.Context, store *domain.Store, datasetID string) error {
	pending, err := store.ToolGraphCleanupPending(ctx, datasetID)
	if err != nil {
		return fmt.Errorf("read tool graph journal: %w", err)
	}
	if pending {
		return &engine.EngineError{Code: "tool_graph_cleanup_pending", StatusCode: 503}
	}
	return nil
}

// Previously persisted tool-graph inbox entries use the same durable job
// and owner scope as reviewed jobs. They have no native preview token.
func (s *Server) runQueuedToolGraph(ctx context.Context, projectID string, req engine.ExtractRequest, runner engine.ToolGraphBatchEngine) (engine.ExtractResult, error) {
	enabled, err := s.cfg.Store.IsProjectToolGraphEnabled(ctx, projectID)
	if err != nil {
		return engine.ExtractResult{}, err
	}
	if !enabled {
		return engine.ExtractResult{}, errExtractionSkippedNoEntries
	}
	excluded, err := s.cfg.Store.ArchivedToolGraphEntryIDs(ctx, projectID, req.Scope.DatasetID, req.SessionIDs)
	if err != nil {
		return engine.ExtractResult{}, err
	}
	beforeStart := func(ctx context.Context) error {
		return s.cfg.Store.CheckQueuedToolGraphScope(ctx, projectID, req.Scope.DatasetID, req.AttemptID, req.SessionIDs, excluded)
	}
	previewer, ok := engine.AsToolGraphPreviewer(s.cfg.Engine)
	if !ok {
		return engine.ExtractResult{}, engine.ErrUnavailable
	}
	prior, err := s.projectToolGraphJobs(ctx, projectID, req.Scope.DatasetID)
	if err != nil {
		return engine.ExtractResult{}, err
	}
	var reviewed []engine.ToolGraphSessionPreview
	for _, old := range prior {
		if old.Status == "result_unknown" {
			var payload toolGraphJobPayload
			if json.Unmarshal([]byte(old.PayloadJSON), &payload) == nil {
				reviewed = append(reviewed, payload.Scope...)
			}
		}
	}
	expected := req.ExpectedEntryIDs
	if len(expected) > 0 && len(req.SessionIDs) != 1 {
		return engine.ExtractResult{}, toolGraphTraceCoverageError()
	}
	preview, err := previewer.PreviewToolGraph(ctx, engine.ToolGraphPreviewRequest{
		Scope: req.Scope, SessionIDs: req.SessionIDs, ReviewedScope: reviewed, RequireSources: true,
		ExpectedEntryIDs: expected, ExcludedEntryIDs: excluded,
	})
	if err != nil {
		return engine.ExtractResult{}, err
	}
	if !preview.OK {
		return engine.ExtractResult{}, engine.ErrUnavailable
	}
	if slices.ContainsFunc(expected, func(id string) bool {
		_, present := preview.EntryCoverage[id]
		return !present
	}) {
		return engine.ExtractResult{}, toolGraphTraceCoverageError()
	}
	pending, err := verifiedQueuedToolGraphScope(req.SessionIDs, preview.Sessions)
	if err != nil {
		return engine.ExtractResult{}, err
	}
	operationID, now := uuid.NewString(), toolGraphNowUTC()
	job := domain.ToolGraphJob{Scope: toolGraphJobScopeControl, OperationID: operationID,
		DatasetID: req.Scope.DatasetID, UserID: req.Scope.UserID, Status: "running", CreatedAt: now, StartedAt: now}
	payload := toolGraphJobPayload{ProjectID: projectID, SessionIDs: req.SessionIDs, Scope: pending,
		ToolSteps: preview.ToolSteps, Batched: true}
	jobCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	dispatchCtx := s.toolGraph.dispatchContext()
	stopDispatch := context.AfterFunc(dispatchCtx, cancel)
	defer stopDispatch()
	s.toolGraph.mu.Lock()
	if dispatchCtx.Err() != nil {
		s.toolGraph.mu.Unlock()
		return engine.ExtractResult{}, errExtractionNotStarted
	}
	jobs, err := s.projectToolGraphJobs(ctx, projectID, req.Scope.DatasetID)
	if err == nil && slices.ContainsFunc(req.SessionIDs, func(session string) bool {
		return traceSessionBlocked(session, jobs, preview.CoveredReviewed)
	}) {
		err = &engine.EngineError{Code: "tool_graph_scope_changed", StatusCode: 409}
	}
	if err == nil {
		for _, existing := range jobs {
			if existing.Status == "queued" || existing.Status == "running" || existing.Status == "stopping" {
				err = &engine.EngineError{Code: "tool_graph_cleanup_pending", StatusCode: 503}
				break
			}
		}
	}
	if err == nil && len(pending) == 0 {
		s.toolGraph.mu.Unlock()
		covered, coverageErr := confirmedQueuedToolGraphEntries(expected, preview.EntryCoverage)
		return engine.ExtractResult{OK: coverageErr == nil, ModelDigest: req.ExpectedModelDigest, CoveredEntryIDs: covered}, coverageErr
	}
	if err == nil {
		err = s.persistToolGraphPayload(ctx, job, payload, false)
	}
	if err == nil {
		if s.toolGraph.cancels == nil {
			s.toolGraph.cancels = map[string]context.CancelFunc{}
		}
		s.toolGraph.cancels[operationID] = cancel
	}
	s.toolGraph.mu.Unlock()
	if err != nil {
		return engine.ExtractResult{}, err
	}

	scope := toolGraphPreviewPlan{Scope: pending, ExcludedEntryIDs: excluded}
	runErr := s.runBatchedToolGraph(jobCtx, job, scope, req.ExpectedModelDigest, runner, beforeStart)
	finish, stop := context.WithTimeout(context.Background(), time.Minute)
	defer stop()
	defer func() {
		s.toolGraph.mu.Lock()
		delete(s.toolGraph.cancels, operationID)
		s.toolGraph.mu.Unlock()
	}()
	if err := s.finishToolGraphBatch(finish, operationID, runErr); err != nil {
		return engine.ExtractResult{}, errors.Join(errExtractionResultUnconfirmed, runErr, err)
	}
	if runErr != nil {
		if err := s.cleanupToolGraphBatch(finish, operationID, runner); err != nil {
			return engine.ExtractResult{}, errors.Join(errExtractionResultUnconfirmed, runErr, err)
		}
	}
	finished, err := s.cfg.Store.GetToolGraphJob(finish, toolGraphJobScopeControl, operationID)
	if err != nil {
		return engine.ExtractResult{}, errors.Join(errExtractionResultUnconfirmed, err)
	}
	if err := json.Unmarshal([]byte(finished.PayloadJSON), &payload); err != nil {
		return engine.ExtractResult{}, errors.Join(errExtractionResultUnconfirmed, err)
	}
	result := engine.ExtractResult{OK: finished.Status == "completed", ModelDigest: req.ExpectedModelDigest}
	for _, batch := range payload.BatchReceipts {
		if batch.Result.PipelineRunID != "" {
			result.PipelineRunID = batch.Result.PipelineRunID
		}
	}
	if finished.Status != "completed" && runErr == nil {
		runErr = errExtractionResultUnconfirmed
	}
	if errors.Is(runErr, domain.ErrToolGraphScopeRevoked) {
		if !slices.ContainsFunc(payload.BatchReceipts, func(batch toolGraphBatchReceipt) bool {
			return batch.Result.Outcome == "completed"
		}) {
			return engine.ExtractResult{}, errExtractionSkippedNoEntries
		}
		if s.hasPublishedToolGraphBatches(finish, req.Scope, payload.BatchReceipts) {
			for _, batch := range payload.BatchReceipts {
				if batch.Result.Outcome == "completed" && batch.Result.DocumentID != "" && !batch.Result.Skipped &&
					!slices.Contains(result.TouchedDocIDs, batch.Intent.Review.SessionID) {
					result.TouchedDocIDs = append(result.TouchedDocIDs, batch.Intent.Review.SessionID)
				}
			}
		}
		if len(expected) > 0 {
			checked, err := previewer.PreviewToolGraph(finish, engine.ToolGraphPreviewRequest{
				Scope: req.Scope, SessionIDs: req.SessionIDs, RequireSources: true, ExpectedEntryIDs: expected, ExcludedEntryIDs: excluded,
			})
			if err == nil && checked.OK {
				covered, coverageErr := confirmedQueuedToolGraphEntries(expected, checked.EntryCoverage)
				if coverageErr == nil {
					result.OK, result.CoveredEntryIDs = true, covered
					return result, nil
				}
			}
		}
		return result, errExtractionSkippedNoEntries
	}
	if runErr != nil {
		if len(expected) > 0 {
			checked, err := previewer.PreviewToolGraph(finish, engine.ToolGraphPreviewRequest{
				Scope: req.Scope, SessionIDs: req.SessionIDs, RequireSources: true, ExpectedEntryIDs: expected, ExcludedEntryIDs: excluded,
			})
			if err != nil || !checked.OK {
				return result, errors.Join(errExtractionResultUnconfirmed, runErr, err)
			}
			result.CoveredEntryIDs, _ = confirmedQueuedToolGraphEntries(expected, checked.EntryCoverage)
			result.OK = len(result.CoveredEntryIDs) > 0
		}
		return result, runErr
	}
	if len(expected) > 0 {
		checked, err := previewer.PreviewToolGraph(finish, engine.ToolGraphPreviewRequest{
			Scope: req.Scope, SessionIDs: req.SessionIDs, ReviewedScope: preview.Sessions,
			RequireSources: true, ExpectedEntryIDs: expected, ExcludedEntryIDs: excluded,
		})
		if err != nil {
			return engine.ExtractResult{}, errors.Join(errExtractionResultUnconfirmed, err)
		}
		if !checked.OK {
			return engine.ExtractResult{}, toolGraphTraceCoverageError()
		}
		result.CoveredEntryIDs, err = confirmedQueuedToolGraphEntries(expected, checked.EntryCoverage)
		if err == nil && slices.ContainsFunc(preview.Sessions, func(scope engine.ToolGraphSessionPreview) bool {
			return !graphScopeCovered(scope, checked.CoveredReviewed)
		}) {
			err = toolGraphTraceCoverageError()
		}
		if err != nil {
			result.OK = len(result.CoveredEntryIDs) > 0
			return result, err
		}
	}
	if s.hasPublishedToolGraphBatches(finish, req.Scope, payload.BatchReceipts) {
		for _, reviewed := range payload.Scope {
			result.TouchedDocIDs = append(result.TouchedDocIDs, reviewed.SessionID)
		}
	}
	return result, nil
}

// Strict preview only accounts for an existing authorized source with a
// nonempty trace prefix. A zero pending count is evidence of a persisted
// watermark covering that whole prefix.
func verifiedQueuedToolGraphScope(requested []string, sources []engine.ToolGraphSessionPreview) ([]engine.ToolGraphSessionPreview, error) {
	want := make(map[string]bool, len(requested))
	for _, id := range requested {
		want[id] = true
	}
	unverified := &engine.EngineError{Code: "tool_graph_session_scope_unverified", StatusCode: 409}
	if len(want) == 0 || len(sources) != len(want) {
		return nil, unverified
	}
	var pending []engine.ToolGraphSessionPreview
	for _, source := range sources {
		if !want[source.SessionID] || source.SessionID == "" || source.Total <= 0 || source.Prefix == "" ||
			source.Persisted < 0 || source.Persisted > source.Total || source.Pending != source.Total-source.Persisted {
			return nil, unverified
		}
		delete(want, source.SessionID)
		if source.Pending > 0 {
			pending = append(pending, source)
		}
	}
	return pending, nil
}

func toolGraphTraceCoverageError() error {
	return &engine.EngineError{Code: "tool_graph_trace_coverage_unverified", StatusCode: 409}
}

func confirmedQueuedToolGraphEntries(expected []string, coverage map[string]bool) ([]string, error) {
	var covered []string
	for _, id := range expected {
		if coverage[id] {
			covered = append(covered, id)
		}
	}
	if len(covered) != len(expected) {
		return covered, toolGraphTraceCoverageError()
	}
	return covered, nil
}
