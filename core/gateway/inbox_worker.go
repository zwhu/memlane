package gateway

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
	"github.com/zwhu/memlane/core/domain"
	"github.com/zwhu/memlane/core/engine"
	"github.com/zwhu/memlane/kit/agents/bridge"
)

var errExtractionPausedModelUnverified = errors.New("extraction paused: active model unverified")
var errExtractionNotStarted = errors.New("extraction request not started")
var errRetryEngine = errors.New("project retry engine operation")
var errExtractionResultUnconfirmed = errors.New("extraction result unconfirmed")

const (
	stopCancelBarrierTimeout       = 7 * time.Second
	DefaultConflictReviewInterval  = time.Hour
	DefaultConflictReviewIdleDelay = 2 * time.Minute
)

var ErrWorkersStillActive = errors.New("inbox workers still active after shutdown barrier")

type InboxWorker struct {
	store              *domain.Store
	workMu             sync.Mutex
	now                func() time.Time
	conflictReviews    map[string]time.Time
	deliveryMu         sync.Mutex
	active             atomic.Bool
	stopBarrierTimeout time.Duration
	cfg                Config
	server             *Server
	wake               chan struct{}
	mu                 sync.Mutex
	run                *inboxRun
}

type inboxRun struct {
	cancel   context.CancelFunc
	drain    chan struct{}
	done     chan struct{}
	stopping bool
}

// InboxWorkCounts separates capture delivery from extraction of saved records.
type InboxWorkCounts struct {
	CapturePending      int `json:"capture_pending"`
	CaptureProcessing   int `json:"capture_processing"`
	ExtractionPending   int `json:"extraction_pending"`
	ExtractionBatches   int `json:"extraction_batches"`
	ExtractionRecords   int `json:"extraction_records"`
	ExtractionUnbatched int `json:"extraction_unbatched"`
	ExtractionUnknown   int `json:"extraction_unknown"`
}

type InboxSummary struct {
	Work                      *InboxWorkCounts           `json:"work,omitempty"`
	Running                   bool                       `json:"running"`
	Pending                   int                        `json:"pending"`
	Processing                int                        `json:"processing"`
	Succeeded                 int                        `json:"succeeded"`
	Failed                    int                        `json:"failed"`
	RecentFailures            []InboxFailure             `json:"recent_failures"`
	ExtractionUnconfirmed     int                        `json:"extraction_unconfirmed,omitempty"`
	ExtractionChecked         int                        `json:"extraction_checked,omitempty"`
	ExtractionCheckedArchived int                        `json:"extraction_checked_archived,omitempty"`
	ExtractionReminder        *domain.ExtractionReminder `json:"extraction_reminder,omitempty"`

	FilteredCount  int                      `json:"filtered_count,omitempty"`
	RecentFiltered []CaptureFilterEventView `json:"recent_filtered,omitempty"`
}
type InboxFailure struct {
	ID        string `json:"id"`
	ProjectID string `json:"project_id"`
	LastError string `json:"last_error"`
	Attempts  int    `json:"attempts"`
	UpdatedAt string `json:"updated_at"`

	ExtractAttemptID   string `json:"extract_attempt_id,omitempty"`
	ExtractFailedPhase string `json:"extract_failed_phase,omitempty"`
	LastErrorAt        string `json:"last_error_at,omitempty"`
	ErrorCode          string `json:"error_code,omitempty"`
	Summary            string `json:"summary,omitempty"`
	NextAction         string `json:"next_action,omitempty"`
}

func (w *InboxWorker) Notify() {
	for range w.cfg.InboxWorkers {
		select {
		case w.wake <- struct{}{}:
		default:
			return
		}
	}
}

func (w *InboxWorker) Start(ctx context.Context) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.run != nil {
		select {
		case <-w.run.done:
		default:
			return
		}
	}
	ctx, cancel := context.WithCancel(ctx)
	run := &inboxRun{cancel: cancel, drain: make(chan struct{}), done: make(chan struct{})}
	w.run = run
	go func() {
		defer close(run.done)
		defer cancel()
		var group sync.WaitGroup
		for range w.cfg.InboxWorkers {
			group.Go(func() { w.runLoop(ctx, run.drain) })
		}
		group.Wait()
	}()
}

func (w *InboxWorker) runLoop(ctx context.Context, drain <-chan struct{}) {
	timer := time.NewTicker(w.cfg.InboxPollInterval)
	defer timer.Stop()
	for ctx.Err() == nil {
		select {
		case <-drain:
			return
		default:
		}
		worked, err := w.ProcessOnce(ctx)
		if err != nil {
			log.Printf("gateway inbox: %s", sanitizeError(err))
		}
		if worked {
			continue
		}
		select {
		case <-ctx.Done():
			return
		case <-drain:
			return
		case <-timer.C:
		case <-w.wake:
		}
	}
}

func (w *InboxWorker) Stop(ctx context.Context) error {
	w.mu.Lock()
	run := w.run
	if run != nil && !run.stopping {
		run.stopping = true
		close(run.drain)
	}
	w.mu.Unlock()
	if run == nil {
		return nil
	}
	select {
	case <-run.done:
		return nil
	default:
	}
	barrierTimeout := w.stopBarrierTimeout
	if barrierTimeout <= 0 {
		barrierTimeout = stopCancelBarrierTimeout
	}
	var drainC <-chan time.Time
	if deadline, ok := ctx.Deadline(); ok {
		if rem := time.Until(deadline); rem > barrierTimeout+time.Second {
			drainTimer := time.NewTimer(rem - barrierTimeout)
			defer drainTimer.Stop()
			drainC = drainTimer.C
		}
	}
	var joinErr error
	select {
	case <-run.done:
		return nil
	case <-drainC:
	case <-ctx.Done():
		joinErr = ctx.Err()
	}
	run.cancel()
	barrier := time.NewTimer(barrierTimeout)
	defer barrier.Stop()
	select {
	case <-run.done:
		return joinErr
	case <-barrier.C:
		select {
		case <-run.done:
			return joinErr
		default:
			return errors.Join(ErrWorkersStillActive, context.DeadlineExceeded, joinErr)
		}
	}
}

func sessionExtractionRetryClass(err error) (code string, transient bool) {
	if err == nil || errors.Is(err, errExtractionNotStarted) || errors.Is(err, context.Canceled) {
		return "", false
	}
	var status int
	var remote *engine.EngineError
	var bridged *bridge.BridgeError
	if errors.As(err, &remote) {
		status = remote.StatusCode
	} else if errors.As(err, &bridged) {
		status = bridged.HTTPStatus()
	}
	structuredCode := extractionErrorCode(err)
	if code, transient := engine.ExtractionCompletionClass(structuredCode, status); code != "" || structuredCode != "" {
		return code, transient
	}
	switch {
	case errors.Is(err, bridge.ErrRemoteInterrupted):
		return "temporary_disconnect", true
	case errors.Is(err, context.DeadlineExceeded) && isPreDispatchError(err):
		return "deadline_exceeded", true
	}
	return "", false
}

type completionPhaseError interface {
	CompletionPhase() string
}

func errorCompletionPhase(err error) string {
	var phased completionPhaseError
	if errors.As(err, &phased) {
		return phased.CompletionPhase()
	}
	return ""
}

func extractionErrorCode(err error) string {
	var engineErr *engine.EngineError
	if errors.As(err, &engineErr) && engineErr.Code != "" {
		return engineErr.Code
	}
	var bridgeErr *bridge.BridgeError
	if errors.As(err, &bridgeErr) {
		return bridgeErr.Code
	}
	return ""
}

func isCleanupUnknownError(err error) bool {
	return errors.Is(err, bridge.ErrCleanupUnknown) || strings.HasSuffix(extractionErrorCode(err), "_process_cleanup_unknown")
}

func isPreDispatchError(err error) bool {
	return !isCleanupUnknownError(err) && errorCompletionPhase(err) == string(bridge.DispatchPhasePreDispatch)
}

func isPreDispatchCancellation(err error) bool {
	return isPreDispatchError(err) && (errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded))
}

func extractionTransportUnconfirmed(err error) bool {
	if isCleanupUnknownError(err) || errors.Is(err, errExtractionResultUnconfirmed) {
		return true
	}
	if isPreDispatchError(err) {
		return false
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	switch extractionErrorCode(err) {
	case "engine_timeout", "extract_timeout", "provider_timeout", "session_materials_expired":
		return true
	}
	return false
}

func targetCaptureExtraction(req *engine.ExtractRequest, kind engine.IngestKind, sessionID, docID string) {
	if kind == engine.IngestKindDocument {
		req.Mode, req.DocIDs = engine.ExtractModeDocuments, []string{docID}
	} else {
		req.Mode, req.SessionIDs = engine.ExtractModeSessions, []string{sessionID}
	}
}

func (w *InboxWorker) reconcileUnknownExtractions(ctx context.Context, projectID string) ([]string, error) {
	reader, ok := w.cfg.Engine.(interface {
		ConfirmSessionEntryCoverage(context.Context, engine.ExtractRequest) ([]string, error)
	})
	previewer, canPreview := engine.AsToolGraphPreviewer(w.cfg.Engine)
	items, err := w.store.ListUnknownSessionExtractions(ctx, projectID)
	if err != nil {
		return nil, err
	}
	defer w.Notify()
	var confirmed []string
	var resultErr error
	for _, item := range items {
		covered := false
		if item.EntryID != "" && item.Kind == string(engine.IngestKindCaptureTrace) && item.Mode == string(captureExtractToolGraph) {
			if !canPreview {
				continue
			}
			proof, err := previewer.PreviewToolGraph(ctx, engine.ToolGraphPreviewRequest{
				Scope: engine.Scope{DatasetID: item.DatasetID, UserID: item.UserID}, SessionIDs: []string{item.SessionID},
				ExpectedEntryIDs: []string{item.EntryID}, RequireSources: true,
			})
			if err != nil {
				resultErr = errors.Join(resultErr, fmt.Errorf("%w: %w", errRetryEngine, err))
				continue
			}
			covered = proof.OK && proof.EntryCoverage[item.EntryID]
		} else if item.EntryID != "" {
			if !ok {
				continue
			}
			entries, err := reader.ConfirmSessionEntryCoverage(ctx, engine.ExtractRequest{
				Mode: engine.ExtractModeSessions, Scope: engine.Scope{DatasetID: item.DatasetID, UserID: item.UserID},
				SessionIDs: []string{item.SessionID}, ExpectedEntryIDs: []string{item.EntryID},
			})
			if err != nil {
				resultErr = errors.Join(resultErr, fmt.Errorf("%w: %w", errRetryEngine, err))
				continue
			}
			covered = slices.Contains(entries, item.EntryID)
		}
		if err := w.store.ReconcileUnknownSessionExtraction(ctx, item, covered); err != nil {
			if !errors.Is(err, domain.ErrNotFound) {
				resultErr = errors.Join(resultErr, err)
			}
			continue
		}
		if covered {
			confirmed = append(confirmed, item.BatchID)
		}
	}
	return confirmed, resultErr
}

func (w *InboxWorker) RetryFailed(ctx context.Context, projectID string) ([]string, error) {
	checked, checkErr := w.reconcileUnknownExtractions(ctx, projectID)
	retried, retryErr := w.retryKnownFailures(ctx, projectID)
	ids := checked
	for _, id := range retried {
		if !slices.Contains(checked, id) {
			ids = append(ids, id)
		}
	}
	return ids, errors.Join(checkErr, retryErr)
}

func (w *InboxWorker) retryKnownFailures(ctx context.Context, projectID string) ([]string, error) {
	var retried []string
	ids, flushIDs, err := w.store.RetryableInboxWork(ctx, projectID)
	if err != nil {
		return retried, err
	}
	defer w.Notify()
	for _, id := range ids {
		if _, err := w.store.RetryInboxItem(ctx, id); err != nil {
			if errors.Is(err, domain.ErrConflict) || errors.Is(err, domain.ErrNotFound) {
				continue
			}
			return retried, err
		}
		retried = append(retried, id)
	}
	for _, id := range flushIDs {
		if _, err := w.store.RetrySessionFlushJob(ctx, id); err != nil {
			if errors.Is(err, domain.ErrConflict) || errors.Is(err, domain.ErrNotFound) {
				continue
			}
			return retried, err
		}
		retried = append(retried, id)
	}
	return retried, nil
}

func (w *InboxWorker) PruneSucceededPayloads(ctx context.Context, retention time.Duration) (int64, error) {
	olderThan := ""
	if retention > 0 {
		olderThan = time.Now().UTC().Add(-retention).Format("2006-01-02T15:04:05.000000+00:00")
	}
	return w.store.PruneSucceededInboxPayloads(ctx, olderThan)
}

func (w *InboxWorker) Summary(ctx context.Context, projectID string) (InboxSummary, error) {
	out, err := w.summary(ctx, w.store.Reader(), projectID)
	if err == nil && projectID != "" {
		if out.ExtractionUnconfirmed > 0 {
			out.ExtractionReminder, err = w.store.ReadExtractionReminder(ctx, projectID)
		}
		if err == nil && out.ExtractionReminder == nil {
			out.ExtractionReminder = &domain.ExtractionReminder{}
		}
	}
	return out, err
}

func (w *InboxWorker) summary(ctx context.Context, db sqlRead, projectID string) (InboxSummary, error) {
	w.mu.Lock()
	run := w.run
	w.mu.Unlock()
	out := InboxSummary{Running: run != nil}
	if run != nil {
		select {
		case <-run.done:
			out.Running = false
		default:
		}
	}
	counts, err := domain.ReadInboxWorkSnapshot(ctx, db, projectID)
	if err != nil {
		return out, err
	}
	out.Pending = counts.Pending
	out.Processing = counts.Processing
	out.Succeeded = counts.Succeeded
	out.Failed = counts.Failed
	out.ExtractionUnconfirmed = counts.Unconfirmed
	out.ExtractionChecked = counts.Checked
	out.ExtractionCheckedArchived = counts.CheckedArchived
	out.Work = &InboxWorkCounts{
		CapturePending: counts.CapturePending, CaptureProcessing: counts.CaptureProcessing,
		ExtractionPending: counts.ExtractionPending, ExtractionUnknown: counts.Unconfirmed,
		ExtractionBatches: counts.ExtractionBatches, ExtractionRecords: counts.ExtractionRecords,
		ExtractionUnbatched: counts.ExtractionUnbatched,
	}

	failures, err := domain.ReadInboxFailures(ctx, db, projectID)
	if err != nil {
		return out, err
	}
	out.RecentFailures = inboxFailureViews(failures)
	out.FilteredCount, err = domain.ReadCaptureFilterCount(ctx, db, projectID)
	if err != nil {
		return out, err
	}
	if out.FilteredCount > 0 {
		out.RecentFiltered, err = domain.ReadCaptureFilterEvents(ctx, db, projectID, 10)
	}
	return out, err
}

func (w *InboxWorker) ProcessOnce(ctx context.Context) (bool, error) {
	if !w.workMu.TryLock() {
		return false, nil
	}
	defer w.workMu.Unlock()
	w.active.Store(true)
	defer w.active.Store(false)
	if cleaned, err := w.server.retryDueRawSessionCleanup(ctx, time.Now()); cleaned || err != nil {
		return cleaned, err
	}
	store := w.store
	w.deliveryMu.Lock()
	work, err := store.NextGatewayWork(ctx)
	if err != nil || len(work) == 0 {
		w.deliveryMu.Unlock()
		if err != nil {
			return false, err
		}
		return w.reviewConflicts(ctx)
	}
	item := work[0]
	scope := engine.Scope{DatasetID: item.DatasetID, UserID: item.EngineUserID}
	delivered := item.CapturePhase == "pending"
	if delivered {
		delivered, err := w.deliver(ctx, item, scope)
		w.deliveryMu.Unlock()
		if err != nil || !delivered {
			return delivered, err
		}
		if item.Kind == string(engine.IngestKindCaptureTrace) && item.ExtractMode != string(captureExtractToolGraph) {
			return true, nil
		}
		if item.Kind == string(engine.IngestKindDocument) {
			work, err = store.GatewayExtractionForDelivery(ctx, item.RowID)
		} else {
			// Keep the zero-fallback fast path for a lone capture. Let the queue
			// finish pending deliveries and give session batches their own turn.
			work, err = store.NextGatewayWork(ctx)
			if err == nil && (len(work) != 1 || work[0].RowID != item.RowID) {
				return true, nil
			}
		}
		if err != nil || len(work) == 0 {
			return true, err
		}
		item = work[0]
	} else {
		w.deliveryMu.Unlock()
	}
	scope = engine.Scope{DatasetID: item.DatasetID, UserID: item.EngineUserID}
	if w.server.startupModelError() != "" {
		return delivered, nil
	}
	if w.cfg.Models != nil && item.ExtractMode != string(captureExtractToolGraph) {
		model, err := w.cfg.Models.ModelStatus(ctx)
		if err != nil {
			return delivered, err
		}
		if model.Mode == engine.HealthModeSetupReady {
			return delivered, nil
		}
	}
	attempt := uuid.NewString()
	lease, err := store.ClaimGatewayExtraction(ctx, work, attempt)
	if errors.Is(err, domain.ErrForbidden) {
		return true, store.SettleGatewayExtraction(ctx, work, "", "failed_permanent", "forbidden", "")
	}
	if errors.Is(err, domain.ErrConflict) {
		return true, nil
	}
	if err != nil {
		return false, err
	}
	req := engine.ExtractRequest{Scope: scope, AttemptID: attempt, OutputLanguage: w.cfg.OutputLanguage}
	targetCaptureExtraction(&req, engine.IngestKind(item.Kind), item.SessionID, item.DocumentID)
	if item.Kind == string(engine.IngestKindDocument) {
		req.OnDocCommitTx = domain.BuildDocCommitHook(lease, map[string]domain.UnifiedDocCommit{
			item.DocumentID: {ContentHash: item.ContentHash, Member: work[0].UnifiedMessageVersion},
		})
	} else {
		req.Mode = engine.ExtractModeSessions
		req.CaptureAgentID, req.CaptureArchiveUserID = item.AgentID, item.UserID
		req.SessionIDs = []string{item.SessionID}
		members := make(map[string]domain.UnifiedMessageVersion, len(work))
		for _, entry := range work {
			req.ExpectedEntryIDs = append(req.ExpectedEntryIDs, entry.EntryID)
			members[entry.EntryID] = entry.UnifiedMessageVersion
		}
		groups := map[string]domain.UnifiedGroupCommit{}
		req.PrepareGroupCommit = func(key string, ids []string) error {
			group := domain.UnifiedGroupCommit{}
			for _, id := range ids {
				member, ok := members[id]
				if !ok {
					return domain.ErrConflict
				}
				group.Members = append(group.Members, member)
			}
			groups[key] = group
			return nil
		}
		req.OnGroupCommitTx = domain.BuildGroupCommitHook(lease, groups)
	}
	req.AuthorizeWork = func(ctx context.Context) error {
		acl, revision, err := store.GatewayAccess(ctx, item.ProjectID, item.DatasetID, item.AgentID)
		if err == nil && (acl.Access != domain.AccessMaintain || item.Automatic && !acl.CanAutoProcess) {
			return domain.ErrForbidden
		}
		if err == nil && (revision != lease.RegistryRevision || acl.AutoCaptureVersion != lease.AutoCaptureVersion) {
			return domain.ErrConflict
		}
		return err
	}
	if err := guardToolGraphCleanup(ctx, w.store, item.DatasetID); err != nil {
		return delivered, w.store.SettleGatewayExtraction(ctx, work, attempt, "retry_backoff", "tool_graph_cleanup_pending", "")
	}
	switch captureExtractMode(item.ExtractMode) {
	case captureExtractConflictReview:
		req.Mode = engine.ExtractModeConflictReview
	case captureExtractToolGraph:
		req.Mode = engine.ExtractModeToolGraph
	}
	req.AuthorizeResult = req.AuthorizeWork
	req.OnDispatched = func() error { return store.AdvanceGatewayExtraction(ctx, attempt, "dispatched") }
	req.OnEnginePhase = func(phase string) error { return store.AdvanceGatewayExtraction(ctx, attempt, phase) }
	result, err := w.cfg.Engine.Extract(ctx, req)
	if err == nil && !result.OK {
		err = engine.ErrUnavailable
	}
	finish, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	phase, code := unifiedExtractionOutcome(ctx, result, err)
	if req.Mode == engine.ExtractModeToolGraph && err == nil {
		if slices.ContainsFunc(req.ExpectedEntryIDs, func(id string) bool { return !slices.Contains(result.CoveredEntryIDs, id) }) {
			phase, code = "unknown", "result_unconfirmed"
		} else {
			phase = "succeeded"
		}
	}
	if err == nil {
		w.markConflictReviewDirty(item.DatasetID)
	}
	var detail string
	if phase == "failed_permanent" {
		if _, _, _, validation := describeNativeValidationFailure(code); validation {
			detail = formatExtractionDiagnostic(result, code, err)
		}
	}
	persistErr := store.SettleGatewayExtraction(finish, work, attempt, phase, code, detail)
	if errors.Is(err, domain.ErrForbidden) {
		return true, errors.Join(err, persistErr)
	}
	return true, persistErr
}

func unifiedExtractionOutcome(ctx context.Context, result engine.ExtractResult, err error) (phase, code string) {
	if err == nil {
		if result.PendingGroups == 0 {
			return "reviewed_empty", ""
		}
		return "queued", ""
	}
	code = extractionErrorCode(err)
	switch {
	case code == "codex_timeout" || code == "pi_timeout" || code == "antigravity_timeout" || code == "traex_timeout":
		return "failed_permanent", code
	case isPreDispatchCancellation(err):
		return "queued", ""
	case ctx.Err() != nil || extractionTransportUnconfirmed(err) || errors.Is(err, context.Canceled):
		return "unknown", "result_unconfirmed"
	}
	if validationCode := extractionValidationCode(result, err, code); validationCode != "" {
		return "failed_permanent", validationCode
	}
	switch {
	case result.PendingGroups > 0 && code == "" && !errors.Is(err, domain.ErrForbidden):
		return "unknown", "result_unconfirmed"
	case isRetryableEnginePause(err):
		return "retry_backoff", code
	case errors.Is(err, engine.ErrUnsupportedCapability):
		return "failed_permanent", "unsupported_capability"
	case errors.Is(err, domain.ErrForbidden):
		return "failed_permanent", "authorization_failed"
	case code == "engine_internal_error" || errors.Is(err, engine.ErrInternal):
		detail := strings.ToLower(err.Error())
		if strings.Contains(detail, "fd_limit_exceeded") || strings.Contains(detail, "too many open files") {
			return "failed_permanent", "fd_limit_exceeded"
		}
		return "failed_permanent", "engine_internal_error"
	case code == "evidence_rejected":
		return "failed_permanent", code
	}
	if retryCode, transient := sessionExtractionRetryClass(err); transient {
		return "retry_backoff", retryCode
	}
	switch code {
	case "generation_not_configured", "bridge_inactive", "model_not_found", "codex_model_unavailable", "unauthorized", "auth_failed",
		"codex_authentication_required", "antigravity_authentication_required", "pi_authentication_required", "traex_authentication_required":
	default:
		code = "processing_failed"
		if errors.Is(err, domain.ErrForbidden) || errors.Is(err, engine.ErrForbidden) || errors.Is(err, engine.ErrUnauthorized) {
			code = "authorization_failed"
		}
	}
	return "failed_permanent", code
}

func extractionValidationCode(result engine.ExtractResult, err error, structuredCode string) string {
	if structuredCode != "" {
		code, _, _, _ := describeNativeValidationFailure(structuredCode)
		return code
	}
	code, _, _, ok := describeNativeValidationFailure(strings.ToLower(err.Error()))
	if ok || result.Failure == nil || errors.Is(err, engine.ErrUnavailable) {
		return code
	}
	switch kind, _, _ := describeInboxFailure(err.Error()); kind {
	case "engine_timeout", "extract_timeout", "engine_unavailable":
		return ""
	}
	code, _, _, _ = describeNativeValidationFailure(result.Failure.Code)
	return code
}

var extractionDiagnosticField = regexp.MustCompile(`^(lessons|entities|edges)(\[[0-9]+\])?(\.[a-z_]+(\[[0-9]+\])?)*$`)

func formatExtractionDiagnostic(result engine.ExtractResult, code string, err error) string {
	message := code
	if receipt := bridgeFailureReceipt.FindStringSubmatch(err.Error()); len(receipt) != 0 && receipt[1] == code {
		message = strings.TrimPrefix(receipt[0], ": ")
	}
	detail := result.Failure
	if detail == nil || detail.Group <= 0 || detail.Code != code {
		return message
	}
	location := fmt.Sprintf("group %d", detail.Group)
	if extractionDiagnosticField.MatchString(detail.Field) {
		location += " " + detail.Field
	}
	if detail.SourcePosition > 0 {
		location += fmt.Sprintf(" source %d", detail.SourcePosition)
	}
	if detail.OtherPosition > 0 {
		location += fmt.Sprintf(" matched source %d", detail.OtherPosition)
	}
	return sanitizeError(fmt.Errorf("%s %s (%d pending, %d reused, %d model calls): %s",
		location, code, result.PendingGroups, result.ReusedGroups, result.ModelCalls, message))
}

func inboxFailureViews(failures []domain.InboxFailureRow) []InboxFailure {
	out := make([]InboxFailure, 0, len(failures))
	for _, row := range failures {
		f := InboxFailure{ID: row.ID, ProjectID: row.ProjectID, LastError: row.LastError, Attempts: row.Attempts, UpdatedAt: row.UpdatedAt, LastErrorAt: row.LastErrorAt, ExtractAttemptID: row.ExtractAttemptID, ExtractFailedPhase: row.ExtractFailedPhase}
		archiveAvailable, saved := row.ArchiveAvailable, row.Saved
		if f.LastError != "" {
			f.LastError = sanitizeError(errors.New(f.LastError))
			f.ErrorCode, f.Summary, f.NextAction = describeInboxFailure(f.LastError)
			if archiveAvailable && isInboxDeliveryTimeout(f.LastError) || f.ExtractAttemptID != "" && (saved || archiveAvailable) {
				f.Summary += "。原文已保存在本机"
			}
		}
		out = append(out, f)
	}
	return out
}

func (w *InboxWorker) ActiveWorkCount() int {
	if w.active.Load() {
		return 1
	}
	return 0
}

func (w *InboxWorker) deliver(ctx context.Context, item domain.UnifiedGatewayWork, scope engine.Scope) (bool, error) {
	store := w.store
	var payload inboxPayload
	if err := json.Unmarshal([]byte(item.PayloadJSON), &payload); err != nil {
		return true, errors.Join(err, store.FailGatewayDelivery(ctx, item, "invalid_argument"))
	}
	if item.Automatic && item.Kind == string(engine.IngestKindCaptureQA) {
		var manual bool
		if err := store.Reader().QueryRowContext(ctx, `SELECT coalesce(json_extract(meta_json,'$.manual_requested_at'),'')<>''
			FROM messages WHERE row_id=?`, item.RowID).Scan(&manual); err != nil {
			return false, err
		}
		if manual {
			// Archive selection promotes the existing capture. Persist its manual policy
			// before delivery so extraction uses the same policy and can run immediately.
			if err := store.WriteTx(ctx, func(tx *sql.Tx) error {
				_, err := tx.ExecContext(ctx, `UPDATE messages SET extract_ready_at='',meta_json=json_set(meta_json,'$.automatic',0)
					WHERE row_id=? AND capture_phase='pending' AND archive_state='available'`, item.RowID)
				return err
			}); err != nil {
				return false, err
			}
			item.Automatic = false
		}
	}
	acl, _, err := store.GatewayAccess(ctx, item.ProjectID, item.DatasetID, item.AgentID)
	if err == nil && (acl.Access != domain.AccessMaintain || item.Automatic && !acl.CanCapture) {
		err = domain.ErrForbidden
	}
	if errors.Is(err, domain.ErrForbidden) {
		return true, store.FailGatewayDelivery(ctx, item, "authorization_failed")
	}
	if err != nil {
		return false, err
	}
	result, err := w.cfg.Engine.Ingest(ctx, engine.IngestRequest{Scope: scope, Kind: engine.IngestKind(item.Kind),
		IdempotencyKey: item.NativeIdempotencyKey, Content: payload.Content, SourceMeta: payload.SourceMeta})
	if errors.Is(err, engine.ErrInvalidArgument) || errors.Is(err, engine.ErrConflict) {
		return true, store.FailGatewayDelivery(ctx, item, extractionErrorCode(err))
	}
	if err != nil {
		if ctx.Err() != nil {
			return false, err
		}
		code := extractionErrorCode(err)
		if errors.Is(err, context.DeadlineExceeded) && code == "" {
			code = "engine_timeout"
		}
		if code == "" {
			return false, err
		}
		return true, store.FailGatewayDelivery(ctx, item, code)
	}
	if !result.OK {
		return false, engine.ErrUnavailable
	}
	finish, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	if err := store.FinishGatewayDelivery(finish, item, result.EntryID, result.DocumentID, result.ContentHash); err != nil {
		return true, err
	}

	return true, nil
}

func (w *InboxWorker) clock() time.Time {
	if w.now != nil {
		return w.now()
	}
	return time.Now()
}

func (w *InboxWorker) markConflictReviewDirty(dataset string) {
	if w.cfg.ConflictReviewInterval <= 0 || dataset == "" {
		return
	}
	if w.conflictReviews == nil {
		w.conflictReviews = map[string]time.Time{}
	}
	delay := w.cfg.ConflictReviewIdleDelay
	if delay <= 0 {
		delay = min(DefaultConflictReviewIdleDelay, w.cfg.ConflictReviewInterval)
	}
	w.conflictReviews[dataset] = w.clock().Add(delay)
}

func (w *InboxWorker) reviewConflicts(ctx context.Context) (bool, error) {
	if w.server.startupModelError() != "" {
		return false, nil
	}
	now := w.clock()
	for dataset, due := range w.conflictReviews {
		if now.Before(due) {
			continue
		}
		managed, err := w.store.IsManagedProjectDataset(ctx, dataset)
		if err != nil {
			return false, err
		}
		if !managed {
			delete(w.conflictReviews, dataset)
			continue
		}
		result, err := w.cfg.Engine.Extract(ctx, engine.ExtractRequest{
			Scope: engine.Scope{DatasetID: dataset}, Mode: engine.ExtractModeConflictReview,
			AutomaticConflictReview: true, OutputLanguage: w.cfg.OutputLanguage,
		})
		if err == nil && result.OK || errors.Is(err, engine.ErrUnsupportedCapability) || errors.Is(err, engine.ErrInvalidArgument) {
			delete(w.conflictReviews, dataset)
		} else {
			w.conflictReviews[dataset] = now.Add(w.cfg.ConflictReviewInterval)
		}
		return err == nil && result.OK, nil
	}
	return false, nil
}

func isRetryableEnginePause(err error) bool {
	if err == nil || isCleanupUnknownError(err) || errors.Is(err, engine.ErrUnsupportedCapability) {
		return false
	}
	if errors.Is(err, errExtractionNotStarted) {
		return true
	}
	// A dispatched extraction with no confirmed result goes through read-only reconciliation.
	if errors.Is(err, errExtractionResultUnconfirmed) || (errors.Is(err, context.DeadlineExceeded) && !isPreDispatchError(err)) {
		return false
	}
	if errors.Is(err, bridge.ErrPoolClosing) {
		return isPreDispatchError(err)
	}
	if errors.Is(err, bridge.ErrRemoteInterrupted) || errors.Is(err, bridge.ErrIdleTimeout) || errors.Is(err, bridge.ErrTurnTimeout) {
		return false
	}
	switch extractionErrorCode(err) {
	case "bridge_busy", "bridge_inactive", "generation_not_configured", "generation_handoff_in_progress",
		"codex_process_unavailable", "pi_process_unavailable", "antigravity_process_unavailable", "tool_graph_cleanup_pending":
		return true
	case "codex_model_unavailable", "official_extract_failed", "bridge_turn_timeout_invalid", "codex_authentication_required",
		"traex_tools_not_isolated", "codex_timeout", "pi_timeout", "antigravity_timeout", "traex_timeout", "codex_schema_failed":
		return false
	}
	if isPreDispatchCancellation(err) || isRetryableModelConflict(err) {
		return true
	}
	var engErr *engine.EngineError
	if errors.As(err, &engErr) && engErr != nil {
		if engErr.StatusCode == http.StatusTooManyRequests && engErr.Code == "rate_or_quota_limit" {
			return true
		}
		if engErr.Code == "engine_unavailable" {
			return true
		}
		// HTTP 500 (e.g. CogneeSystemError during extraction) and other non-503 HTTP errors
		// must transition the item to failed rather than spinning forever in pending.
		if engErr.StatusCode > 0 {
			return false
		}
	}
	if errors.Is(err, engine.ErrUnavailable) {
		return true
	}
	return strings.Contains(err.Error(), "generation_not_configured")
}
func isRetryableModelConflict(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, engine.ErrModelDigestMismatch) {
		return true
	}
	var engErr *engine.EngineError
	if errors.As(err, &engErr) && engErr != nil {
		switch engErr.Code {
		case "model_digest_mismatch", "generation_handoff_in_progress", "generation_handoff_busy":
			return true
		case "idempotency_key_conflict", "operation_id_conflict", "generation_stop_unconfirmed":
			return false
		}
	}
	msg := err.Error()
	return strings.Contains(msg, "generation_handoff_in_progress") ||
		strings.Contains(msg, "generation_handoff_busy") ||
		strings.Contains(msg, "model_digest_mismatch")
}
