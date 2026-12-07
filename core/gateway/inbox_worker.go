package gateway

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log"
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

const stopCancelBarrierTimeout = 7 * time.Second

var ErrWorkersStillActive = errors.New("inbox workers still active after shutdown barrier")

type InboxWorker struct {
	store              *domain.Store
	workMu             sync.Mutex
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
		if w.server != nil {
			if policy := w.server.sessionExtractPolicy(); policy.Idle > 0 || policy.Fallback > 0 || policy.BatchQAs > 0 {
				if _, released, err := w.store.ClampDeferredExtractions(ctx, policy, time.Now()); err != nil {
					log.Printf("gateway inbox clamp: %s", sanitizeError(err))
				} else if released > 0 {
					w.Notify()
				}
			}
		}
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
	code, _ := extractionErrorDetails(err)
	return code
}

func extractionErrorDetails(err error) (code string, status int) {
	var engineErr *engine.EngineError
	hasEngineStatus := errors.As(err, &engineErr) && engineErr != nil
	if hasEngineStatus {
		code, status = engineErr.Code, engineErr.StatusCode
	}
	var bridgeErr *bridge.BridgeError
	if code == "" && errors.As(err, &bridgeErr) && bridgeErr != nil {
		code = bridgeErr.Code
		if !hasEngineStatus {
			status = bridgeErr.HTTPStatus()
		}
	}
	return code, status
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
		var covered bool
		scope := engine.Scope{DatasetID: item.DatasetID, UserID: item.UserID}
		sessions, entries := []string{item.SessionID}, []string{item.EntryID}
		var proofErr error
		switch {
		case item.EntryID == "":
		case item.Kind == string(engine.IngestKindCaptureTrace) && item.Mode == string(captureExtractToolGraph):
			if !canPreview {
				continue
			}
			proof, err := previewer.PreviewToolGraph(ctx, engine.ToolGraphPreviewRequest{
				Scope: scope, SessionIDs: sessions, ExpectedEntryIDs: entries, RequireSources: true,
			})
			covered, proofErr = proof.OK && proof.EntryCoverage[item.EntryID], err
		default:
			if !ok {
				continue
			}
			confirmed, err := reader.ConfirmSessionEntryCoverage(ctx, engine.ExtractRequest{
				Mode: engine.ExtractModeSessions, Scope: scope, SessionIDs: sessions, ExpectedEntryIDs: entries,
			})
			covered, proofErr = slices.Contains(confirmed, item.EntryID), err
		}
		if proofErr != nil {
			resultErr = errors.Join(resultErr, fmt.Errorf("%w: %w", errRetryEngine, proofErr))
			continue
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
	retried = slices.DeleteFunc(retried, func(id string) bool { return slices.Contains(checked, id) })
	return append(checked, retried...), errors.Join(checkErr, retryErr)
}

func (w *InboxWorker) retryKnownFailures(ctx context.Context, projectID string) ([]string, error) {
	var retried []string
	ids, batchIDs, err := w.store.RetryableInboxWork(ctx, projectID)
	if err != nil {
		return retried, err
	}
	defer w.Notify()
	for _, batch := range []struct {
		ids   []string
		retry func(context.Context, string) error
	}{
		{ids, func(ctx context.Context, id string) error { _, err := w.store.RetryInboxItem(ctx, id); return err }},
		{batchIDs, w.store.RetryGatewayExtractionBatch},
	} {
		for _, id := range batch.ids {
			err := batch.retry(ctx, id)
			switch {
			case err == nil:
				retried = append(retried, id)
			case !errors.Is(err, domain.ErrConflict) && !errors.Is(err, domain.ErrNotFound):
				return retried, err
			}
		}
	}
	return retried, nil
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

func (w *InboxWorker) currentRun() *inboxRun {
	w.mu.Lock()
	defer w.mu.Unlock()
	if run := w.run; run != nil && !run.stopping {
		select {
		case <-run.done:
		default:
			return run
		}
	}
	return nil
}

func (w *InboxWorker) summary(ctx context.Context, db sqlRead, projectID string) (InboxSummary, error) {
	out := InboxSummary{Running: w.currentRun() != nil}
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
	store := w.store
	w.deliveryMu.Lock()
	work, err := store.NextGatewayWork(ctx)
	var delivered bool
	if err == nil && len(work) > 0 && work[0].CapturePhase == "pending" {
		delivered, err = w.deliver(ctx, work[0], false)
	}
	w.deliveryMu.Unlock()
	if delivered && len(work) > 0 {
		// Delivery settled the capture (saved, kept local or failed).
		w.server.PublishEvent("queue_updated", work[0].ProjectID, work[0].DatasetID)
	}
	if err != nil {
		return delivered, err
	}
	if len(work) == 0 {
		return false, nil
	}
	item := work[0]
	if item.CapturePhase == "pending" {
		if !delivered {
			return false, nil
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
			if err == nil && !inlineCaptureExtraction(work, item.RowID) {
				return true, nil
			}
		}
		if err != nil || len(work) == 0 {
			return true, err
		}
		item = work[0]
	}
	if w.server.startupModelError() != "" {
		return delivered, nil
	}
	if w.cfg.Models != nil {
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
	switch {
	case errors.Is(err, domain.ErrForbidden):
		err = store.SettleGatewayExtraction(ctx, work, "", "failed_permanent", "forbidden", "")
		if err == nil {
			w.server.PublishEvent("queue_updated", item.ProjectID, item.DatasetID)
		}
		return true, err
	case errors.Is(err, domain.ErrConflict):
		return true, nil
	case err != nil:
		return false, err
	}
	w.server.PublishEvent("queue_updated", item.ProjectID, item.DatasetID)
	req := engine.ExtractRequest{
		Scope: inboxEngineScope(item), AttemptID: attempt, OutputLanguage: w.cfg.OutputLanguage,
	}
	if item.Kind == string(engine.IngestKindDocument) {
		req.Mode, req.DocIDs = engine.ExtractModeDocuments, []string{item.DocumentID}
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
	if item.Kind != string(engine.IngestKindDocument) && item.ExtractMode == string(captureExtractToolGraph) {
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
	decision := DecideSettlement(ctx, result, err)
	phase, code := decision.NextPhase, decision.ReasonCode
	if req.Mode == engine.ExtractModeDocuments && err == nil && !slices.Contains(result.TouchedDocIDs, item.DocumentID) {
		phase, code = "unknown", "result_unconfirmed"
	}
	if req.Mode == engine.ExtractModeToolGraph && err == nil {
		if slices.ContainsFunc(req.ExpectedEntryIDs, func(id string) bool { return !slices.Contains(result.CoveredEntryIDs, id) }) {
			phase, code = "unknown", "result_unconfirmed"
		} else {
			phase = "succeeded"
		}
	}
	var detail string
	if decision.IncludeDiagnostic {
		detail = formatExtractionDiagnostic(result, code, err)
	}
	persistErr := store.SettleGatewayExtraction(finish, work, attempt, phase, code, detail)
	if persistErr == nil {
		w.server.PublishEvent("queue_updated", item.ProjectID, item.DatasetID)
	}
	// Groups commit atomically during Extract, so memories may be published
	// even when the attempt as a whole does not succeed.
	if len(result.TouchedDocIDs) > 0 || phase == "succeeded" {
		w.server.PublishEvent("memory_updated", item.ProjectID, item.DatasetID)
	}
	if errors.Is(err, domain.ErrForbidden) {
		return true, errors.Join(err, persistErr)
	}
	return true, persistErr
}

func inlineCaptureExtraction(work []domain.UnifiedGatewayWork, delivered int64) bool {
	found := false
	for _, entry := range work {
		if entry.RowID == delivered {
			found = true
		} else if entry.Kind != string(engine.IngestKindCaptureTrace) || entry.CapturePhase != "saved" {
			return false
		}
	}
	return found
}

// SettlementDecision specifies the persisted state and safe diagnostic for a Pull attempt.
type SettlementDecision struct {
	NextPhase         string
	ReasonCode        string
	IncludeDiagnostic bool
}

const (
	settlementPermanent = "failed_permanent"
	settlementBackoff   = "retry_backoff"
)

type settlementInput struct {
	err             error
	callerCancelled bool
	result          engine.ExtractResult
	code            string
	status          int
	fault           bridge.FaultClass
}

// Rules are evaluated in order. In particular, an ambiguous result must be
// reconciled before retry, even when its accompanying status looks transient.
type settlementRule struct {
	matches       func(settlementInput) bool
	phase, reason string
}

var settlementTransportRules = []settlementRule{
	{func(in settlementInput) bool { return in.err == nil && in.result.PendingGroups == 0 }, "reviewed_empty", ""},
	{func(in settlementInput) bool { return in.err == nil }, "queued", ""},
	{func(in settlementInput) bool { return isCleanupUnknownError(in.err) }, "unknown", "result_unconfirmed"},
	{func(in settlementInput) bool { return bridge.IsWatchdogTimeout(in.code, in.err) }, settlementPermanent, "timeout"},
	{func(in settlementInput) bool { return isPreDispatchCancellation(in.err) }, "queued", ""},
	{func(in settlementInput) bool { return in.callerCancelled || extractionTransportUnconfirmed(in.err) }, "unknown", "result_unconfirmed"},
}

var settlementErrorRules = []settlementRule{
	{func(in settlementInput) bool { return errors.Is(in.err, engine.ErrUnsupportedCapability) }, settlementPermanent, "unsupported_capability"},
	{func(in settlementInput) bool {
		return errors.Is(in.err, domain.ErrForbidden) || errors.Is(in.err, engine.ErrForbidden) || errors.Is(in.err, engine.ErrUnauthorized)
	}, settlementPermanent, "authorization_failed"},
	{func(in settlementInput) bool {
		return in.result.PendingGroups > 0 && in.code == ""
	}, "unknown", "result_unconfirmed"},
	{func(in settlementInput) bool { return errors.Is(in.err, errExtractionNotStarted) }, settlementBackoff, "extraction_not_started"},
	{func(in settlementInput) bool { return errors.Is(in.err, engine.ErrModelDigestMismatch) }, settlementBackoff, "model_digest_mismatch"},
	{func(in settlementInput) bool {
		return errors.Is(in.err, bridge.ErrPoolClosing) && isPreDispatchError(in.err)
	}, settlementBackoff, "bridge_pool_closing"},
	{func(in settlementInput) bool {
		return in.code == "" && errors.Is(in.err, bridge.ErrRemoteInterrupted)
	}, settlementBackoff, "temporary_disconnect"},
	{func(in settlementInput) bool {
		return in.code == "" && in.status == 0 && errors.Is(in.err, engine.ErrUnavailable)
	}, settlementBackoff, "engine_unavailable"},
	{func(in settlementInput) bool {
		return (in.code == "engine_internal_error" || errors.Is(in.err, engine.ErrInternal)) &&
			(strings.Contains(strings.ToLower(in.err.Error()), "fd_limit_exceeded") ||
				strings.Contains(strings.ToLower(in.err.Error()), "too many open files"))
	}, settlementPermanent, "fd_limit_exceeded"},
	{func(in settlementInput) bool {
		return in.code == "engine_internal_error" || errors.Is(in.err, engine.ErrInternal)
	}, settlementPermanent, "engine_internal_error"},
}

var settlementCodePhases = map[string]string{
	"generation_not_configured":      settlementPermanent,
	"bridge_inactive":                settlementPermanent,
	"evidence_rejected":              settlementPermanent,
	"model_not_found":                settlementPermanent,
	"generation_handoff_in_progress": settlementBackoff,
	"generation_handoff_busy":        settlementBackoff,
	"model_digest_mismatch":          settlementBackoff,
	"tool_graph_cleanup_pending":     settlementBackoff,
	"timeout":                        settlementBackoff,
	"deadline_exceeded":              settlementBackoff,
}

// DecideSettlement maps a completion outcome to the next durable inbox state.
func DecideSettlement(ctx context.Context, result engine.ExtractResult, err error) SettlementDecision {
	code, status := extractionErrorDetails(err)
	in := settlementInput{err: err, callerCancelled: ctx.Err() != nil, result: result, code: code, status: status, fault: engine.CompletionFault(err)}
	if decision, matched := matchSettlement(in, settlementTransportRules); matched {
		return decision
	}
	if validation := extractionValidationCode(result, err, code); validation != "" {
		return SettlementDecision{NextPhase: settlementPermanent, ReasonCode: validation, IncludeDiagnostic: true}
	}
	if decision, matched := matchSettlement(in, settlementErrorRules); matched {
		return decision
	}
	if phase, ok := settlementCodePhases[code]; ok {
		return SettlementDecision{NextPhase: phase, ReasonCode: code}
	}
	return settleCompletionFault(in)
}

func matchSettlement(in settlementInput, rules []settlementRule) (SettlementDecision, bool) {
	for _, rule := range rules {
		if !rule.matches(in) {
			continue
		}
		reason := rule.reason
		if reason == "timeout" && bridge.IsHTTPDiagnosticCode(in.code) {
			reason = in.code
		}
		return SettlementDecision{NextPhase: rule.phase, ReasonCode: reason}, true
	}
	return SettlementDecision{}, false
}

func settleCompletionFault(in settlementInput) SettlementDecision {
	code := in.code
	switch in.fault {
	case bridge.FaultRateLimited:
		if !bridge.IsProviderRateLimit(code) && code != "bridge_busy" {
			code = "429"
		}
		return SettlementDecision{NextPhase: settlementBackoff, ReasonCode: code}
	case bridge.FaultUnavailable:
		if bridge.IsTransientUnavailable(code) || code == "" && (in.status == 502 || in.status == 503 || in.status == 529) {
			if code == "" {
				code = fmt.Sprint(in.status)
			}
			return SettlementDecision{NextPhase: settlementBackoff, ReasonCode: code}
		}
	case bridge.FaultAuthRequired:
		if code != "auth_failed" && !bridge.IsHTTPDiagnosticCode(code) {
			code = "unauthorized"
		}
		return SettlementDecision{NextPhase: settlementPermanent, ReasonCode: code}
	}
	if !bridge.IsHTTPDiagnosticCode(code) {
		code = "processing_failed"
	}
	return SettlementDecision{NextPhase: settlementPermanent, ReasonCode: code,
		IncludeDiagnostic: in.fault == bridge.FaultSchemaInvalid && code != "processing_failed"}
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
	if err != nil {
		if receipt := bridgeFailureReceipt.FindStringSubmatch(err.Error()); len(receipt) != 0 && receipt[1] == code {
			message = strings.TrimPrefix(receipt[0], ": ")
		}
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

// deliverNewArchive uses the regular delivery lock for a synchronous admission
// when no background worker has been started.
func (w *InboxWorker) deliverNewArchive(ctx context.Context, task string) error {
	if !w.workMu.TryLock() {
		return nil
	}
	defer w.workMu.Unlock()
	w.mu.Lock()
	started := w.run != nil
	w.mu.Unlock()
	if started {
		return nil
	}
	w.deliveryMu.Lock()
	defer w.deliveryMu.Unlock()
	work, err := w.store.GatewayDeliveryForTask(ctx, task)
	if err != nil || len(work) == 0 {
		return err
	}
	_, err = w.deliver(ctx, work[0], true)
	if errors.Is(err, engine.ErrInvalidArgument) {
		return err
	}
	// The durable task remains inspectable if delivery could not be confirmed.
	return nil
}

func inboxEngineScope(item domain.UnifiedGatewayWork) engine.Scope {
	return engine.Scope{DatasetID: item.DatasetID, UserID: item.EngineUserID}
}

func (w *InboxWorker) deliver(ctx context.Context, item domain.UnifiedGatewayWork, abortInvalid bool) (bool, error) {
	store := w.store
	var payload inboxPayload
	if err := decodeJSONWithNumbers([]byte(item.PayloadJSON), &payload); err != nil {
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
	if local, err := store.KeepGatewayDeliveryLocal(ctx, item, item.Automatic && !acl.CanAutoProcess); local || err != nil {
		return local, err
	}
	if item.Kind != string(engine.IngestKindDocument) {
		// Documents carry their real source session (if any) from admission; the
		// archive grouping key is not conversation provenance.
		payload.SourceMeta.SessionID = firstNonEmptyString(payload.SourceMeta.SessionID, item.SessionID)
	}
	if payload.SourceMeta.ExternalMetadata == nil {
		payload.SourceMeta.ExternalMetadata = map[string]any{}
	}
	if _, ok := payload.SourceMeta.ExternalMetadata["agent_id"]; !ok && item.AgentID != "" {
		payload.SourceMeta.ExternalMetadata["agent_id"] = item.AgentID
	}
	result, err := w.cfg.Engine.Ingest(ctx, engine.IngestRequest{Scope: inboxEngineScope(item), Kind: engine.IngestKind(item.Kind),
		IdempotencyKey: firstNonEmptyString(item.NativeIdempotencyKey, payload.IdempotencyKey, item.TaskID), Content: payload.Content, SourceMeta: payload.SourceMeta})
	if err != nil {
		code := extractionErrorCode(err)
		switch {
		case abortInvalid && errors.Is(err, engine.ErrInvalidArgument):
			finish, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
			defer cancel()
			return true, errors.Join(engine.ErrInvalidArgument, store.AbortGatewayDelivery(finish, item))
		case errors.Is(err, engine.ErrInvalidArgument), errors.Is(err, engine.ErrConflict):
			return true, store.FailGatewayDelivery(ctx, item, code)
		case ctx.Err() != nil:
			return false, err
		case code == "" && errors.Is(err, context.DeadlineExceeded):
			code = "engine_timeout"
		case code == "":
			code, _, _ = describeInboxFailure(err.Error())
		}
		return true, store.FailGatewayDelivery(ctx, item, code)
	}
	if !result.OK {
		return false, engine.ErrUnavailable
	}
	finish, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	err = store.FinishGatewayDelivery(finish, item, result.EntryID, result.DocumentID, result.ContentHash)
	if err == nil && item.Kind == string(engine.IngestKindDocument) {
		// Document ingest writes the memory directly.
		w.server.PublishEvent("memory_updated", item.ProjectID, item.DatasetID)
	}
	return true, err
}
