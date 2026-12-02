package gateway

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/zwhu/memlane/core/domain"
	"github.com/zwhu/memlane/core/engine"
)

var errExtractionPausedModelUnverified = errors.New("extraction paused: active model unverified")

type catalogPublishError struct {
	datasetID string
	projectID string
	err       error
}

func (e *catalogPublishError) Error() string {
	return fmt.Sprintf("publish catalog: %v", e.err)
}

func (e *catalogPublishError) Unwrap() error {
	return e.err
}

type FlushScheduleStatus string

const (
	FlushScheduled    FlushScheduleStatus = "queued"
	FlushDeduplicated FlushScheduleStatus = "deduplicated"
	FlushStopping     FlushScheduleStatus = "stopping"
	FlushInvalid      FlushScheduleStatus = "invalid"
)

const (
	captureCacheRetention          = 7 * 24 * time.Hour
	maxDirectSessionQABatch        = 32
	shortExtractCooldownThreshold  = 30 * time.Second
	stopCancelBarrierTimeout       = 7 * time.Second
	DefaultConflictReviewInterval  = time.Hour
	DefaultConflictReviewIdleDelay = 2 * time.Minute
)

type conflictReviewState struct {
	dirty                bool
	dirtyGen             uint64
	dirtySince           time.Time
	lastDirtyAt          time.Time
	lastConflictReviewAt time.Time
	retryAfter           time.Time
	retryBackoffDur      time.Duration
}

type InboxWorker struct {
	cfg                    Config
	server                 *Server
	now                    func() time.Time
	wake                   chan struct{}
	mu                     sync.Mutex
	claimMu                sync.Mutex
	preferFlush            map[string]bool
	run                    *inboxRun
	activeIngestDatasets   map[string]bool
	activeExtractDatasets  map[string]bool
	activeModelProbes      int
	datasetExtractCooldown map[string]time.Time
	conflictReviews        map[string]*conflictReviewState
	startedAt              string
	needsRecovery          atomic.Bool
	completedSincePrune    atomic.Int64
	nextArchiveCleanupScan atomic.Int64
	extractBackoffMu       sync.Mutex
	extractBackoffNext     time.Time
	extractBackoffDur      time.Duration
	ingestBackoffMu        sync.Mutex
	ingestBackoffNext      time.Time
	ingestBackoffDur       time.Duration
}

func (w *InboxWorker) clock() time.Time {
	if w.now != nil {
		return w.now()
	}
	return time.Now()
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

	CatalogPublishPending int    `json:"catalog_publish_pending,omitempty"`
	CatalogPublishFailed  int    `json:"catalog_publish_failed,omitempty"`
	CatalogPublishError   string `json:"catalog_publish_error,omitempty"`
	CatalogPublishErrorAt string `json:"catalog_publish_error_at,omitempty"`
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

func (w *InboxWorker) isStopping() bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.run == nil || !w.run.stopping {
		return false
	}
	select {
	case <-w.run.done:
		return false
	default:
		return true
	}
}

func (w *InboxWorker) Start(ctx context.Context) {
	w.mu.Lock()
	if w.run != nil {
		select {
		case <-w.run.done:
		default:
			w.mu.Unlock()
			return
		}
	}
	if w.activeIngestDatasets == nil {
		w.activeIngestDatasets = make(map[string]bool)
	}
	if w.activeExtractDatasets == nil {
		w.activeExtractDatasets = make(map[string]bool)
	}
	startedAt := domain.NowUTCMicro()
	w.startedAt = startedAt
	w.mu.Unlock()

	if inboxRec, flushRec, err := w.cfg.Store.RecoverStaleProcessingBefore(context.Background(), startedAt); err != nil {
		w.needsRecovery.Store(true)
		log.Printf("gateway inbox recover stale processing: %s", sanitizeError(err))
	} else {
		w.needsRecovery.Store(false)
		if inboxRec > 0 || flushRec > 0 {
			log.Printf("gateway inbox recovered stale processing items: inbox=%d session_flush=%d", inboxRec, flushRec)
		}
	}
	if pruned, err := w.PruneSucceededPayloads(context.Background(), w.pruneRetention()); err != nil {
		log.Printf("gateway inbox prune succeeded payloads: %s", sanitizeError(err))
	} else if pruned > 0 {
		log.Printf("gateway inbox pruned succeeded payloads: count=%d", pruned)
	}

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
	var drainC <-chan time.Time
	if deadline, ok := ctx.Deadline(); ok {
		if rem := time.Until(deadline); rem > stopCancelBarrierTimeout+time.Second {
			drainTimer := time.NewTimer(rem - stopCancelBarrierTimeout)
			defer drainTimer.Stop()
			drainC = drainTimer.C
		}
	}
	select {
	case <-run.done:
		return nil
	case <-drainC:
		// Cancel in-flight RPCs early enough so workers complete SQLite requeues
		// before Shutdown returns and before store.Close() executes.
		run.cancel()
		barrier := time.NewTimer(stopCancelBarrierTimeout)
		defer barrier.Stop()
		select {
		case <-run.done:
			return nil
		case <-barrier.C:
			return context.DeadlineExceeded
		}
	case <-ctx.Done():
		run.cancel()
		barrier := time.NewTimer(stopCancelBarrierTimeout)
		defer barrier.Stop()
		select {
		case <-run.done:
		case <-barrier.C:
		}
		return ctx.Err()
	}
}

func (w *InboxWorker) ScheduleSessionFlushJob(ctx context.Context, projectID, datasetID, sessionID string) (FlushScheduleStatus, error) {
	datasetID = strings.TrimSpace(datasetID)
	sessionID = strings.TrimSpace(sessionID)
	if datasetID == "" || sessionID == "" {
		return FlushInvalid, nil
	}
	if w.isStopping() {
		return FlushStopping, nil
	}
	_, queued, err := w.cfg.Store.EnqueueSessionFlushJob(ctx, projectID, datasetID, sessionID)
	if err != nil {
		return "", err
	}
	if !queued {
		return FlushDeduplicated, nil
	}
	w.Notify()
	return FlushScheduled, nil
}

func (w *InboxWorker) ScheduleSessionFlush(datasetID, sessionID string) bool {
	status, err := w.ScheduleSessionFlushJob(context.Background(), "", datasetID, sessionID)
	return err == nil && status == FlushScheduled
}

func (w *InboxWorker) hasQueuedSessionFlushes() bool {
	has, err := w.cfg.Store.HasReadySessionFlushJobs(context.Background(), w.clock())
	return err == nil && has
}

// recordDatasetExtract applies smart per-dataset cooldown: short extracts (<30s)
// space out consecutive Ladybug CHECKPOINT bursts; long extracts (>=30s) chain immediately.
func (w *InboxWorker) recordDatasetExtract(datasetID string, elapsed time.Duration) time.Duration {
	if w.cfg.DatasetExtractCooldown <= 0 || datasetID == "" {
		return 0
	}
	if elapsed >= shortExtractCooldownThreshold {
		w.clearDatasetExtractCooldown(datasetID)
		return 0
	}
	w.mu.Lock()
	if w.datasetExtractCooldown == nil {
		w.datasetExtractCooldown = make(map[string]time.Time)
	}
	w.datasetExtractCooldown[datasetID] = w.clock().Add(w.cfg.DatasetExtractCooldown)
	w.mu.Unlock()
	return w.cfg.DatasetExtractCooldown
}

func (w *InboxWorker) clearDatasetExtractCooldown(datasetID string) {
	w.mu.Lock()
	if datasetID == "" {
		clear(w.datasetExtractCooldown)
	} else {
		delete(w.datasetExtractCooldown, datasetID)
	}
	w.mu.Unlock()
}

func (w *InboxWorker) coolingDatasetsSnapshot() []string {
	if w.cfg.DatasetExtractCooldown <= 0 {
		return nil
	}
	now := w.clock()
	w.mu.Lock()
	defer w.mu.Unlock()
	if len(w.datasetExtractCooldown) == 0 {
		return nil
	}
	var out []string
	for ds, until := range w.datasetExtractCooldown {
		if now.Before(until) {
			out = append(out, ds)
		} else {
			delete(w.datasetExtractCooldown, ds)
		}
	}
	slices.Sort(out)
	return out
}

func mergeDatasetSets(a, b []string) []string {
	if len(b) == 0 {
		return a
	}
	if len(a) == 0 {
		return b
	}
	seen := make(map[string]struct{}, len(a)+len(b))
	out := make([]string, 0, len(a)+len(b))
	for _, s := range a {
		if _, ok := seen[s]; !ok {
			seen[s] = struct{}{}
			out = append(out, s)
		}
	}
	for _, s := range b {
		if _, ok := seen[s]; !ok {
			seen[s] = struct{}{}
			out = append(out, s)
		}
	}
	slices.Sort(out)
	return out
}

func (w *InboxWorker) allActiveDatasetsSnapshot() []string {
	w.mu.Lock()
	defer w.mu.Unlock()
	if len(w.activeIngestDatasets) == 0 && len(w.activeExtractDatasets) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(w.activeIngestDatasets)+len(w.activeExtractDatasets))
	out := make([]string, 0, len(w.activeIngestDatasets)+len(w.activeExtractDatasets))
	for ds := range w.activeIngestDatasets {
		seen[ds] = struct{}{}
		out = append(out, ds)
	}
	for ds := range w.activeExtractDatasets {
		if _, ok := seen[ds]; !ok {
			out = append(out, ds)
		}
	}
	slices.Sort(out)
	return out
}

func (w *InboxWorker) fastIngestEligibleDatasetsSnapshot() []string {
	w.mu.Lock()
	defer w.mu.Unlock()
	if len(w.activeExtractDatasets) == 0 {
		return nil
	}
	var out []string
	for ds := range w.activeExtractDatasets {
		if !w.activeIngestDatasets[ds] {
			out = append(out, ds)
		}
	}
	slices.Sort(out)
	return out
}

func (w *InboxWorker) activeIngestDatasetsSnapshot() []string {
	w.mu.Lock()
	defer w.mu.Unlock()
	if len(w.activeIngestDatasets) == 0 {
		return nil
	}
	out := make([]string, 0, len(w.activeIngestDatasets))
	for ds := range w.activeIngestDatasets {
		out = append(out, ds)
	}
	slices.Sort(out)
	return out
}

func (w *InboxWorker) activeExtractCount() int {
	w.mu.Lock()
	defer w.mu.Unlock()
	return len(w.activeExtractDatasets)
}

// ActiveWorkCount reports how many dataset ingest or extract RPCs are currently in flight.
func (w *InboxWorker) ActiveWorkCount() int {
	w.mu.Lock()
	defer w.mu.Unlock()
	return len(w.activeIngestDatasets) + len(w.activeExtractDatasets)
}

func (w *InboxWorker) markIngestActive(datasetID string) {
	w.mu.Lock()
	if w.activeIngestDatasets == nil {
		w.activeIngestDatasets = make(map[string]bool)
	}
	w.activeIngestDatasets[datasetID] = true
	w.mu.Unlock()
}

func (w *InboxWorker) releaseIngest(datasetID string) {
	w.mu.Lock()
	delete(w.activeIngestDatasets, datasetID)
	stopping := w.run != nil && w.run.stopping
	w.mu.Unlock()
	if !stopping {
		w.Notify()
	}
}

func (w *InboxWorker) markExtractActive(datasetID string) {
	w.mu.Lock()
	if w.activeExtractDatasets == nil {
		w.activeExtractDatasets = make(map[string]bool)
	}
	w.activeExtractDatasets[datasetID] = true
	w.mu.Unlock()
}

func (w *InboxWorker) releaseExtract(datasetID string) {
	w.mu.Lock()
	delete(w.activeExtractDatasets, datasetID)
	stopping := w.run != nil && w.run.stopping
	w.mu.Unlock()
	if !stopping {
		w.Notify()
	}
}

func (w *InboxWorker) markDatasetAllActive(datasetID string) {
	w.mu.Lock()
	if w.activeIngestDatasets == nil {
		w.activeIngestDatasets = make(map[string]bool)
	}
	if w.activeExtractDatasets == nil {
		w.activeExtractDatasets = make(map[string]bool)
	}
	w.activeIngestDatasets[datasetID] = true
	w.activeExtractDatasets[datasetID] = true
	w.mu.Unlock()
}

func (w *InboxWorker) releaseDatasetAll(datasetID string) {
	w.mu.Lock()
	delete(w.activeIngestDatasets, datasetID)
	delete(w.activeExtractDatasets, datasetID)
	stopping := w.run != nil && w.run.stopping
	w.mu.Unlock()
	if !stopping {
		w.Notify()
	}
}

func classifyFastIngestInboxItem(item domain.CaptureInboxItem, allowDeferredQA bool) (fast bool, decodeErr error) {
	var payload inboxPayload
	if err := json.Unmarshal([]byte(item.PayloadJSON), &payload); err != nil {
		return false, err
	}
	mode := payload.ExtractMode
	if mode == "" {
		mode = captureExtractDefault
	}
	if mode != captureExtractDefault {
		return false, nil
	}
	if item.Kind == string(engine.IngestKindCaptureTrace) {
		return true, nil
	}
	return allowDeferredQA && item.Kind == string(engine.IngestKindCaptureQA) && item.SessionID != "" && payload.EngineUserID == "", nil
}

func isFastIngestInboxItem(item domain.CaptureInboxItem, allowDeferredQA bool) bool {
	fast, err := classifyFastIngestInboxItem(item, allowDeferredQA)
	return err == nil && fast
}

func (w *InboxWorker) sessionHasInFlightInbox(ctx context.Context, datasetID, sessionID string) (bool, error) {
	var exists bool
	err := w.cfg.Store.DB().QueryRowContext(ctx,
		`SELECT EXISTS(SELECT 1 FROM capture_messages WHERE dataset_id=? AND session_id=? AND status IN ('pending','processing','failed'))`,
		datasetID, sessionID).Scan(&exists)
	return exists, err
}

func (w *InboxWorker) sessionNeedsConsolidation(ctx context.Context, datasetID, sessionID, agentID string) (bool, error) {
	var exists bool
	err := w.cfg.Store.DB().QueryRowContext(ctx,
		`SELECT EXISTS(SELECT 1 FROM capture_work_messages WHERE dataset_id=? AND session_id=?
			AND (agent_id='' OR agent_id=?) AND archive_state<>'deleted'
			AND (delivery_purpose<>'archive_only' OR archive_manual_requested_at<>'')
			AND (receipt_status<>'' OR status IN ('pending','processing','succeeded')))`,
		datasetID, sessionID, agentID).Scan(&exists)
	return exists, err
}

func (w *InboxWorker) flushSession(ctx context.Context, job domain.SessionFlushJob) (engine.ExtractResult, time.Duration, error) {
	model, err := w.expectedDigest(ctx)
	if err != nil {
		return engine.ExtractResult{}, 0, extractionBeforeRequest(err)
	}
	request := engine.ExtractRequest{
		Scope:               engine.Scope{DatasetID: job.DatasetID},
		SessionIDs:          []string{job.SessionID},
		ExpectedModelDigest: model,
		OutputLanguage:      w.cfg.OutputLanguage,
		Mode:                engine.ExtractModeSessions,
	}
	start := w.clock()
	result, err := runCaptureExtraction(ctx, w.cfg.Store, w.cfg.Engine, job, request, w.server)
	return result, w.clock().Sub(start), err
}

var errExtractionResultUnconfirmed = errors.New("extraction result unconfirmed")
var errExtractionNotStarted = errors.New("extraction request not started")
var errExtractionSkippedNoEntries = errors.New("extraction skipped: no entries")
var errArchiveDeliveryUnconfirmed = errors.New("capture delivery result unconfirmed")

func authorizeArchivedExtraction(ctx context.Context, store *domain.Store, job domain.SessionFlushJob) error {
	type actor struct {
		ID     string
		Manual bool
	}
	actors, err := readRows(ctx, store.DB(), `SELECT DISTINCT agent_id,archive_manual_requested_at<>''
		FROM capture_messages WHERE extract_batch_id=? AND extract_attempt_id=? AND delivery_policy_version<>''
		AND archive_state='available'`, []any{job.ID, job.AttemptID}, func(row rowScanner) (actor, error) {
		var item actor
		err := row.Scan(&item.ID, &item.Manual)
		return item, err
	})
	if err != nil {
		return err
	}
	for _, actor := range actors {
		acl, err := store.EvaluateProjectACL(ctx, job.ProjectID, actor.ID)
		if err != nil {
			return err
		}
		if acl.Access != domain.AccessMaintain || !actor.Manual && !acl.CanAutoProcess {
			return domain.ErrForbidden
		}
	}
	return nil
}

func runCaptureExtraction(ctx context.Context, store *domain.Store, runner engine.MemoryEngine, job domain.SessionFlushJob, req engine.ExtractRequest, coordinator ...*Server) (engine.ExtractResult, error) {
	if req.Mode == engine.ExtractModeToolGraph && !supportsToolGraphExtraction(runner) {
		return engine.ExtractResult{}, engine.ErrUnsupportedCapability
	}
	if err := guardToolGraphCleanup(ctx, store, req.Scope.DatasetID); err != nil {
		return engine.ExtractResult{}, extractionBeforeRequest(err)
	}
	if err := authorizeArchivedExtraction(ctx, store, job); err != nil {
		return engine.ExtractResult{}, extractionBeforeRequest(err)
	}
	if req.Mode == engine.ExtractModeSessions {
		hasWork, err := store.BeginSessionExtractionAttempt(ctx, &job)
		if err != nil {
			return engine.ExtractResult{}, extractionBeforeRequest(err)
		}
		if !hasWork || len(job.EntryIDs) == 0 {
			return engine.ExtractResult{}, errExtractionSkippedNoEntries
		}
		req.ExpectedEntryIDs = job.EntryIDs
	} else if err := store.BeginSessionExtractionRequest(ctx, job); err != nil {
		if errors.Is(err, domain.ErrToolGraphExtractionSkipped) {
			return engine.ExtractResult{}, errExtractionSkippedNoEntries
		}
		return engine.ExtractResult{}, extractionBeforeRequest(err)
	}
	req.AttemptID = job.AttemptID
	req.OnEnginePhase = func(phase string) error {
		finish, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		return store.MarkSessionExtractionEnginePhase(finish, job, phase)
	}
	var dispatched atomic.Bool
	req.OnDispatched = func() error {
		dispatched.Store(true)
		finish, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		return store.MarkSessionExtractionDispatched(finish, job)
	}
	if req.Mode == engine.ExtractModeToolGraph {
		if batched, ok := runner.(engine.ToolGraphBatchEngine); ok {
			if len(coordinator) == 0 || coordinator[0] == nil {
				return engine.ExtractResult{}, engine.ErrUnavailable
			}
			result, err := coordinator[0].runQueuedToolGraph(ctx, job.ProjectID, req, batched)
			if errors.Is(err, errExtractionSkippedNoEntries) {
				finish, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
				defer cancel()
				if err := store.SkipClaimedToolGraphExtraction(finish, job); err != nil {
					return engine.ExtractResult{}, err
				}
			}
			return result, err
		}
	}
	result, err := runner.Extract(ctx, req)
	if errors.Is(err, domain.ErrToolGraphScopeRevoked) {
		return result, errors.Join(errExtractionNotStarted, err)
	}
	if err == nil && result.OK && req.Mode == engine.ExtractModeSessions {
		for _, id := range job.ToolEvidenceIDs {
			if !slices.Contains(result.CoveredEntryIDs, id) {
				return result, fmt.Errorf("tool evidence coverage unconfirmed: %w", errExtractionResultUnconfirmed)
			}
		}
	}
	var failure *engine.EngineError
	if dispatched.Load() && errors.As(err, &failure) && failure.StatusCode == 0 && failure.Code == "unavailable" {
		err = errors.Join(errExtractionResultUnconfirmed, err)
	}
	return result, err
}

func extractionBeforeRequest(err error) error {
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return errors.Join(errExtractionNotStarted, err)
	}
	return err
}

func runImmediateCaptureExtraction(ctx context.Context, store *domain.Store, runner engine.MemoryEngine, items []domain.CaptureInboxItem, req engine.ExtractRequest, publish bool, coordinator ...*Server) ([]domain.CaptureInboxItem, error) {
	confirmed, _, err := runImmediateCaptureExtractionWithPublished(ctx, store, runner, items, req, publish, coordinator...)
	return confirmed, err
}

func runImmediateCaptureExtractionWithPublished(ctx context.Context, store *domain.Store, runner engine.MemoryEngine, items []domain.CaptureInboxItem, req engine.ExtractRequest, publish bool, coordinator ...*Server) ([]domain.CaptureInboxItem, bool, error) {
	confirmed, published, err := runImmediateCaptureExtractionAttempt(ctx, store, runner, items, req, publish, coordinator...)
	if errors.Is(err, domain.ErrToolGraphScopeRevoked) {
		return runImmediateCaptureExtractionAttempt(ctx, store, runner, items, req, publish, coordinator...)
	}
	return confirmed, published, err
}

func runImmediateCaptureExtractionAttempt(ctx context.Context, store *domain.Store, runner engine.MemoryEngine, items []domain.CaptureInboxItem, req engine.ExtractRequest, publish bool, coordinator ...*Server) ([]domain.CaptureInboxItem, bool, error) {
	job, err := store.ClaimMessageExtraction(ctx, items)
	if errors.Is(err, domain.ErrNotFound) {
		if req.Mode == engine.ExtractModeToolGraph && len(items) == 1 {
			phase, err := store.MessageExtractionOutcome(ctx, items[0])
			if err != nil || phase == "not_required" {
				return items, false, err
			}
		}
		confirmed, err := confirmedImmediateMembers(ctx, store, items)
		return confirmed, false, err
	}
	if err != nil {
		return nil, false, err
	}
	historicalTrace := req.Mode == engine.ExtractModeToolGraph && items[0].Kind == string(engine.IngestKindCaptureTrace)
	var result engine.ExtractResult
	if historicalTrace {
		req.ExpectedEntryIDs = job.EntryIDs
	}
	if historicalTrace && len(req.ExpectedEntryIDs) != job.PendingQACount {
		err = toolGraphTraceCoverageError()
	} else {
		result, err = runCaptureExtraction(ctx, store, runner, job, req, coordinator...)
	}
	if errors.Is(err, errExtractionSkippedNoEntries) {
		return items, false, nil
	}
	if isToolGraphCleanupPending(err) {
		finish, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		return nil, false, errors.Join(err, store.DeferToolGraphBlockedExtraction(finish, job))
	}
	if historicalTrace && err == nil && result.OK {
		if len(req.ExpectedEntryIDs) == 0 || slices.ContainsFunc(req.ExpectedEntryIDs, func(id string) bool {
			return !slices.Contains(result.CoveredEntryIDs, id)
		}) {
			err = toolGraphTraceCoverageError()
		}
	}
	var covered []string
	if result.OK {
		covered = result.CoveredEntryIDs
	}
	if err == nil && result.OK && req.Mode == engine.ExtractModeDocuments {
		covered = result.TouchedDocIDs
	} else if err == nil && result.OK && (req.Mode == engine.ExtractModeConflictReview || req.Mode == engine.ExtractModeToolGraph && !historicalTrace) {
		covered = job.EntryIDs
	}
	state, message := extractionCompletion(result, err, covered)
	effectivePublish := publish
	if req.Mode == engine.ExtractModeToolGraph {
		effectivePublish = publish && len(result.TouchedDocIDs) > 0
	}
	finish, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	if errors.Is(err, domain.ErrToolGraphScopeRevoked) {
		if _, persistErr := store.CompleteExtractionWithCatalog(finish, job, "queued", "", "", nil, false); persistErr != nil {
			return nil, false, fmt.Errorf("requeue revoked extraction: %w", persistErr)
		}
		return nil, false, err
	}
	allConfirmed, persistErr := store.CompleteExtractionWithCatalog(finish, job, state, message, result.PipelineRunID, covered, effectivePublish)
	if persistErr != nil {
		return nil, false, errors.Join(err, persistErr)
	}
	if state == "unknown" {
		confirmed, resultErr := confirmedImmediateMembers(finish, store, items)
		if allConfirmed && len(confirmed) == len(items) && resultErr == nil {
			return confirmed, false, nil
		}
		return confirmed, false, errors.Join(errExtractionResultUnconfirmed, resultErr, err)
	}
	if state == "succeeded" {
		confirmed, resultErr := confirmedImmediateMembers(finish, store, items)
		return confirmed, effectivePublish, resultErr
	}
	if err == nil {
		err = errors.New(message)
	}
	return nil, false, err
}

func confirmedImmediateMembers(ctx context.Context, store *domain.Store, items []domain.CaptureInboxItem) ([]domain.CaptureInboxItem, error) {
	var confirmed []domain.CaptureInboxItem
	var unknown bool
	for _, item := range items {
		phase, err := store.MessageExtractionOutcome(ctx, item)
		if err != nil {
			return nil, err
		}
		switch phase {
		case "succeeded":
			confirmed = append(confirmed, item)
		case "unknown":
			unknown = true
		default:
			return nil, domain.ErrConflict
		}
	}
	if unknown && len(confirmed) == 0 {
		return nil, errExtractionResultUnconfirmed
	}
	return confirmed, nil
}

func (w *InboxWorker) syncDatasetCatalog(ctx context.Context, datasetID string) error {
	if w.cfg.Projector == nil {
		return nil
	}
	if w.server != nil {
		_, err := w.server.SyncDatasetCatalog(ctx, datasetID)
		return err
	}
	return nil
}

func (w *InboxWorker) syncDatasetSessions(ctx context.Context, datasetID string) error {
	if w.cfg.Projector == nil {
		return nil
	}
	if w.server != nil {
		_, err := w.server.SyncDatasetSessions(ctx, datasetID)
		return err
	}
	return nil
}

func (w *InboxWorker) startedAtSnapshot() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.startedAt
}

func (w *InboxWorker) heavySlotsAvailableLocked() bool {
	return w.cfg.InboxWorkers <= 1 || w.activeExtractCount()+w.activeModelProbes < w.cfg.InboxWorkers-1
}

// Claim and fail in one statement so an interrupted sweep cannot leave a
// locally rejected item in processing or alter its capture payload.
func (w *InboxWorker) failPendingUnsupportedToolGraph(ctx context.Context) (bool, error) {
	now := domain.NowUTCMicro()
	res, err := w.cfg.Store.DB().ExecContext(ctx, `UPDATE conversation SET status='failed',
		attempts=attempts+1,last_error='unsupported_capability',last_error_at=?,updated_at=?,
		capture_phase=CASE WHEN capture_phase='saved' THEN 'saved' ELSE 'failed' END,
		capture_phase_at=CASE WHEN capture_phase='saved' THEN capture_phase_at ELSE ? END
		WHERE record_kind='message' AND id=(
			SELECT ci.id FROM capture_work_messages ci
			WHERE ci.status='pending'
			  AND EXISTS (SELECT 1 FROM json_each(CASE WHEN json_valid(ci.payload_json)
			    THEN ci.payload_json ELSE '{}' END) WHERE LOWER(key)='extract_mode' AND value='tool_graph')
			  AND EXISTS (SELECT 1 FROM registered_projects p WHERE p.id=ci.project_id
			    AND memlane_catalog_identity(p.dataset_id)=memlane_catalog_identity(ci.dataset_id))
			ORDER BY ci.created_at,ci.message_row_id LIMIT 1
		)`, now, now, now)
	if err != nil {
		return false, err
	}
	count, err := res.RowsAffected()
	return count != 0, err
}

func (w *InboxWorker) ProcessOnce(ctx context.Context) (bool, error) {
	if err := w.cfg.Store.PromoteDueSessionExtractions(ctx, w.clock()); err != nil {
		return false, err
	}
	// Pending catalog publishes read local store only (zero LLM calls), so process them
	// before checking model verification gate or extract backoff — unless all heavy slots
	// are saturated and this worker must remain reserved exclusively for fast ingest.
	w.claimMu.Lock()
	heavyAllowed := w.heavySlotsAvailableLocked()
	if heavyAllowed {
		excluded := w.allActiveDatasetsSnapshot()
		pendingPub, pubErr := w.cfg.Store.NextPendingCatalogPublishExcludingDatasets(ctx, excluded)
		if pubErr == nil {
			w.markDatasetAllActive(pendingPub.DatasetID)
			w.claimMu.Unlock()
			defer w.releaseDatasetAll(pendingPub.DatasetID)
			return w.finishPendingCatalogPublish(ctx, pendingPub)
		}
		if !errors.Is(pubErr, domain.ErrNotFound) {
			w.claimMu.Unlock()
			return false, pubErr
		}
	}
	w.claimMu.Unlock()

	if w.server != nil && !w.server.managedEngineGateOpen() {
		return false, nil
	}
	if w.server != nil {
		if _, supported := w.cfg.Engine.(engine.SessionCacheCleaner); supported {
			now := w.clock()
			next := w.nextArchiveCleanupScan.Load()
			if now.UnixNano() >= next && w.nextArchiveCleanupScan.CompareAndSwap(next, now.Add(5*time.Second).UnixNano()) {
				if worked, err := w.server.retryDueRawSessionCleanup(ctx, now); worked || err != nil {
					return worked, err
				}
			}
		}
	}

	if !supportsToolGraphExtraction(w.cfg.Engine) {
		if worked, err := w.failPendingUnsupportedToolGraph(ctx); worked || err != nil {
			return worked, err
		}
	}

	allowDeferredQA := w.cfg.SessionExtractFallback > 0
	runFastItem := func(fastItem domain.CaptureInboxItem) (bool, error) {
		fast, decodeErr := classifyFastIngestInboxItem(fastItem, allowDeferredQA)
		if decodeErr != nil {
			// Un-decodable payloads fail locally with zero engine calls; fail immediately so
			// a poisoned row at queue head can never spin-lock the fast lane.
			w.claimMu.Unlock()
			finish, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
			defer cancel()
			err := fmt.Errorf("decode inbox: %w", decodeErr)
			if persistErr := w.cfg.Store.MarkInboxFailed(finish, fastItem.ID, sanitizeError(err)); persistErr != nil {
				return true, errors.Join(err, persistErr)
			}
			return true, nil
		}
		if !fast {
			w.claimMu.Unlock()
			requeueCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
			defer cancel()
			if err := w.cfg.Store.RequeueInboxItem(requeueCtx, fastItem.ID); err != nil {
				return true, err
			}
			return false, nil
		}
		w.markIngestActive(fastItem.DatasetID)
		w.claimMu.Unlock()
		defer w.releaseIngest(fastItem.DatasetID)
		return w.finishInboxItem(ctx, fastItem, true)
	}

	// QI04 invariant: fast ingest (capture_trace & deferred capture_qa) MUST be claimed
	// BEFORE any blocking expectedDigest / generationMu reconciliation when heavy slots
	// are saturated, extractBackoff is active, datasets are mid-extract, or a model switch
	// / unverified state is present.
	modelBusy, modelUnverified := w.probeModelGateNonBlocking(ctx)
	w.claimMu.Lock()
	if w.needsRecovery.Load() && len(w.allActiveDatasetsSnapshot()) == 0 {
		if _, _, err := w.cfg.Store.RecoverStaleProcessingBefore(ctx, w.startedAtSnapshot()); err == nil {
			w.needsRecovery.Store(false)
		}
	}
	heavyAllowed = w.heavySlotsAvailableLocked()
	extractPaused := w.inExtractBackoff()
	if !heavyAllowed || extractPaused || modelBusy || modelUnverified {
		if !w.inIngestBackoff() {
			fastItem, fastErr := w.cfg.Store.ClaimNextFastInboxItemExcludingDatasets(ctx, w.activeIngestDatasetsSnapshot(), allowDeferredQA)
			if fastErr == nil {
				return runFastItem(fastItem)
			}
			if !errors.Is(fastErr, domain.ErrNotFound) {
				w.claimMu.Unlock()
				return false, fastErr
			}
		}
		if !heavyAllowed || extractPaused || modelBusy {
			w.claimMu.Unlock()
			return false, nil
		}
	} else if !w.inIngestBackoff() {
		// Prioritize fast ingest-only items for datasets currently blocked in slow extraction so
		// they never starve behind heavy work on other datasets.
		if fastEligible := w.fastIngestEligibleDatasetsSnapshot(); len(fastEligible) > 0 {
			fastItem, fastErr := w.cfg.Store.ClaimNextFastInboxItemInDatasets(ctx, fastEligible, allowDeferredQA)
			if fastErr == nil {
				return runFastItem(fastItem)
			}
			if !errors.Is(fastErr, domain.ErrNotFound) {
				w.claimMu.Unlock()
				return false, fastErr
			}
		}
	}
	// Reserve a model-probe slot under claimMu so at least one fast-lane worker
	// (when InboxWorkers > 1) can never fall into blocking expectedDigest/generationMu.
	probingModelGate := false
	if !extractPaused && !modelBusy && w.heavySlotsAvailableLocked() {
		w.activeModelProbes++
		probingModelGate = true
	}
	w.claimMu.Unlock()
	if probingModelGate {
		defer func() {
			if probingModelGate {
				w.claimMu.Lock()
				w.activeModelProbes--
				w.claimMu.Unlock()
			}
		}()
	}

	var heavyGateErr error
	heavyGateOpen := probingModelGate && !w.inExtractBackoff()
	if heavyGateOpen {
		if _, gateErr := w.expectedDigest(ctx); errors.Is(gateErr, errExtractionPausedModelUnverified) {
			heavyGateOpen = false
		} else if gateErr != nil {
			heavyGateOpen = false
			heavyGateErr = gateErr
		}
	}

	w.claimMu.Lock()
	if probingModelGate {
		w.activeModelProbes--
		probingModelGate = false
	}
	excluded := w.allActiveDatasetsSnapshot()
	now := w.clock()
	heavyAllowed = w.heavySlotsAvailableLocked()
	if !heavyAllowed || !heavyGateOpen {
		if !w.inIngestBackoff() {
			fastItem, fastErr := w.cfg.Store.ClaimNextFastInboxItemExcludingDatasets(ctx, w.activeIngestDatasetsSnapshot(), allowDeferredQA)
			if fastErr == nil {
				return runFastItem(fastItem)
			}
			if !errors.Is(fastErr, domain.ErrNotFound) {
				w.claimMu.Unlock()
				return false, fastErr
			}
		}
		w.claimMu.Unlock()
		return false, heavyGateErr
	}

	cleanupDatasets, cleanupErr := w.cfg.Store.ToolGraphCleanupDatasets(ctx)
	if cleanupErr != nil {
		w.claimMu.Unlock()
		return false, cleanupErr
	}
	excluded = mergeDatasetSets(excluded, cleanupDatasets)
	flushExcluded := mergeDatasetSets(excluded, w.coolingDatasetsSnapshot())
	var flushPreferred []string
	if len(w.preferFlush) > 0 {
		excludedSet := make(map[string]bool, len(flushExcluded))
		for _, ds := range flushExcluded {
			excludedSet[ds] = true
		}
		for ds := range w.preferFlush {
			if !excludedSet[ds] {
				flushPreferred = append(flushPreferred, ds)
			}
		}
		slices.Sort(flushPreferred)
	}
	if len(flushPreferred) > 0 {
		job, flushErr := w.cfg.Store.ClaimNextSessionFlushInDatasetsAt(ctx, flushPreferred, now)
		if flushErr == nil {
			delete(w.preferFlush, job.DatasetID)
			w.markExtractActive(job.DatasetID)
			w.claimMu.Unlock()
			w.Notify()
			defer w.releaseExtract(job.DatasetID)
			return w.finishSessionFlushJob(ctx, job)
		}
		if errors.Is(flushErr, domain.ErrNotFound) {
			for _, ds := range flushPreferred {
				delete(w.preferFlush, ds)
			}
		} else {
			w.claimMu.Unlock()
			return false, flushErr
		}
	}

	if !w.inIngestBackoff() {
		item, err := w.cfg.Store.ClaimNextInboxItemExcludingDatasets(ctx, excluded)
		if err == nil {
			if w.preferFlush == nil {
				w.preferFlush = make(map[string]bool)
			}
			w.preferFlush[item.DatasetID] = true
			fastLane := isFastIngestInboxItem(item, allowDeferredQA)
			if fastLane {
				w.markIngestActive(item.DatasetID)
				w.claimMu.Unlock()
				defer w.releaseIngest(item.DatasetID)
			} else {
				// Heavy inbox items (document / tool_graph / non-deferred capture_qa) serialize
				// on the extract lane so fast traces/QAs on the same dataset never starve.
				w.markExtractActive(item.DatasetID)
				w.claimMu.Unlock()
				w.Notify()
				defer w.releaseExtract(item.DatasetID)
			}
			return w.finishInboxItem(ctx, item, fastLane)
		}
		if !errors.Is(err, domain.ErrNotFound) {
			w.claimMu.Unlock()
			return false, err
		}
	}

	job, flushErr := w.cfg.Store.ClaimNextSessionFlushExcludingDatasetsAt(ctx, flushExcluded, now)
	if flushErr == nil {
		delete(w.preferFlush, job.DatasetID)
		w.markExtractActive(job.DatasetID)
		w.claimMu.Unlock()
		w.Notify()
		defer w.releaseExtract(job.DatasetID)
		return w.finishSessionFlushJob(ctx, job)
	}
	if !errors.Is(flushErr, domain.ErrNotFound) {
		w.claimMu.Unlock()
		return false, flushErr
	}
	// Use remaining capacity for raw capture on a cleanup-blocked dataset
	// after ordinary work on other datasets had a chance to run.
	if !w.inIngestBackoff() && len(cleanupDatasets) > 0 {
		activeIngest := w.activeIngestDatasetsSnapshot()
		eligible := slices.DeleteFunc(slices.Clone(cleanupDatasets), func(ds string) bool {
			return slices.Contains(activeIngest, ds)
		})
		if len(eligible) > 0 {
			fastItem, fastErr := w.cfg.Store.ClaimNextFastInboxItemInDatasets(ctx, eligible, allowDeferredQA)
			if fastErr == nil {
				return runFastItem(fastItem)
			}
			if !errors.Is(fastErr, domain.ErrNotFound) {
				w.claimMu.Unlock()
				return false, fastErr
			}
		}
	}
	if w.heavySlotsAvailableLocked() && !w.inExtractBackoff() && !w.isStopping() {
		candidates := w.eligibleConflictReviewCandidates(now)
		if len(candidates) > 0 {
			hasRegular, regErr := w.hasClaimableRegularWork(ctx, now)
			if regErr != nil {
				w.claimMu.Unlock()
				return false, regErr
			}
			if !hasRegular {
				for _, candDS := range candidates {
					if slices.Contains(cleanupDatasets, candDS) {
						continue
					}
					managed, mgErr := w.isManagedProjectDataset(ctx, candDS)
					if mgErr != nil {
						w.claimMu.Unlock()
						return false, mgErr
					}
					if !managed {
						w.dropConflictReview(candDS)
						continue
					}
					if dirtyGen, ok := w.claimConflictReviewDatasetLocked(candDS, now); ok {
						w.claimMu.Unlock()
						w.Notify()
						defer w.releaseExtract(candDS)
						return w.runConflictReview(ctx, candDS, dirtyGen)
					}
				}
			}
		}
	}
	w.claimMu.Unlock()
	return false, nil
}

func (w *InboxWorker) conflictReviewIdleDelay() time.Duration {
	if w.cfg.ConflictReviewIdleDelay > 0 {
		return w.cfg.ConflictReviewIdleDelay
	}
	if w.cfg.ConflictReviewInterval > 0 && w.cfg.ConflictReviewInterval < DefaultConflictReviewIdleDelay {
		return w.cfg.ConflictReviewInterval
	}
	return DefaultConflictReviewIdleDelay
}

func (w *InboxWorker) markConflictReviewDirty(datasetID string) {
	if w.cfg.ConflictReviewInterval <= 0 || datasetID == "" {
		return
	}
	now := w.clock()
	w.mu.Lock()
	if w.conflictReviews == nil {
		w.conflictReviews = make(map[string]*conflictReviewState)
	}
	st := w.conflictReviews[datasetID]
	if st == nil {
		st = &conflictReviewState{}
		w.conflictReviews[datasetID] = st
	}
	st.dirtyGen++
	st.lastDirtyAt = now
	if !st.dirty {
		st.dirty = true
		st.dirtySince = now
	}
	w.mu.Unlock()
}

func (w *InboxWorker) isConflictReviewEligibleLocked(ds string, st *conflictReviewState, now time.Time, idleDelay time.Duration) bool {
	if st == nil || !st.dirty || w.activeExtractDatasets[ds] || w.activeIngestDatasets[ds] {
		return false
	}
	if until, cooling := w.datasetExtractCooldown[ds]; cooling && now.Before(until) {
		return false
	}
	if !st.retryAfter.IsZero() && now.Before(st.retryAfter) {
		return false
	}
	if now.Sub(st.lastDirtyAt) < idleDelay {
		return false
	}
	if !st.lastConflictReviewAt.IsZero() && now.Sub(st.lastConflictReviewAt) < w.cfg.ConflictReviewInterval {
		return false
	}
	return true
}

func (w *InboxWorker) eligibleConflictReviewCandidates(now time.Time) []string {
	if w.cfg.ConflictReviewInterval <= 0 {
		return nil
	}
	idleDelay := w.conflictReviewIdleDelay()
	type candidate struct {
		ds         string
		dirtySince time.Time
	}
	w.mu.Lock()
	var list []candidate
	for ds, st := range w.conflictReviews {
		if w.isConflictReviewEligibleLocked(ds, st, now, idleDelay) {
			list = append(list, candidate{ds: ds, dirtySince: st.dirtySince})
		}
	}
	w.mu.Unlock()
	if len(list) == 0 {
		return nil
	}
	slices.SortFunc(list, func(a, b candidate) int {
		if a.dirtySince.Before(b.dirtySince) {
			return -1
		}
		if a.dirtySince.After(b.dirtySince) {
			return 1
		}
		return strings.Compare(a.ds, b.ds)
	})
	out := make([]string, len(list))
	for i, c := range list {
		out[i] = c.ds
	}
	return out
}

func (w *InboxWorker) claimConflictReviewDatasetLocked(ds string, now time.Time) (uint64, bool) {
	if w.cfg.ConflictReviewInterval <= 0 {
		return 0, false
	}
	idleDelay := w.conflictReviewIdleDelay()
	w.mu.Lock()
	defer w.mu.Unlock()
	st := w.conflictReviews[ds]
	if !w.isConflictReviewEligibleLocked(ds, st, now, idleDelay) {
		return 0, false
	}
	if w.activeExtractDatasets == nil {
		w.activeExtractDatasets = make(map[string]bool)
	}
	w.activeExtractDatasets[ds] = true
	return st.dirtyGen, true
}

func (w *InboxWorker) dropConflictReview(datasetID string) {
	w.mu.Lock()
	delete(w.conflictReviews, datasetID)
	w.mu.Unlock()
}

func (w *InboxWorker) isManagedProjectDataset(ctx context.Context, datasetID string) (bool, error) {
	var exists bool
	err := w.cfg.Store.DB().QueryRowContext(ctx,
		`SELECT EXISTS(SELECT 1 FROM registered_projects WHERE memlane_catalog_identity(dataset_id)=memlane_catalog_identity(?))`,
		datasetID).Scan(&exists)
	return exists, err
}

func (w *InboxWorker) completeConflictReview(datasetID string, gen uint64) {
	now := w.clock()
	w.mu.Lock()
	if st := w.conflictReviews[datasetID]; st != nil {
		st.lastConflictReviewAt = now
		st.retryAfter = time.Time{}
		st.retryBackoffDur = 0
		if st.dirtyGen == gen {
			st.dirty = false
		}
	}
	w.mu.Unlock()
}

func (w *InboxWorker) deferConflictReview(datasetID string) {
	now := w.clock()
	w.mu.Lock()
	if st := w.conflictReviews[datasetID]; st != nil {
		st.lastConflictReviewAt = now
		st.retryAfter = time.Time{}
		st.retryBackoffDur = 0
	}
	w.mu.Unlock()
}

func (w *InboxWorker) advanceConflictReviewBackoff(datasetID string) {
	now := w.clock()
	w.mu.Lock()
	if st := w.conflictReviews[datasetID]; st != nil {
		if st.retryBackoffDur <= 0 {
			st.retryBackoffDur = time.Second
		} else {
			st.retryBackoffDur = min(st.retryBackoffDur*2, 15*time.Second)
		}
		if w.cfg.ConflictReviewInterval > 0 && st.retryBackoffDur > w.cfg.ConflictReviewInterval {
			st.retryBackoffDur = w.cfg.ConflictReviewInterval
		}
		st.retryAfter = now.Add(st.retryBackoffDur)
	}
	w.mu.Unlock()
}

func (w *InboxWorker) hasClaimableRegularWork(ctx context.Context, now time.Time) (bool, error) {
	if now.IsZero() {
		now = time.Now()
	}
	nowStr := domain.FormatUTCMicro(now)
	var exists bool
	err := w.cfg.Store.DB().QueryRowContext(ctx, `SELECT (
		EXISTS (
			SELECT 1 FROM capture_messages ci
			WHERE ci.status='pending'
			  AND EXISTS (
				  SELECT 1 FROM registered_projects p
				  WHERE p.id=ci.project_id AND memlane_catalog_identity(p.dataset_id)=memlane_catalog_identity(ci.dataset_id)
			  )
		)
		OR EXISTS (
			SELECT 1 FROM capture_messages sf
			WHERE sf.extract_target IN ('session','session_end') AND sf.extract_work_phase IN ('queued','debouncing')
			  AND (sf.extract_ready_at='' OR sf.extract_ready_at<=?)
			  AND EXISTS (
				  SELECT 1 FROM registered_projects p
				  WHERE p.id=sf.project_id AND memlane_catalog_identity(p.dataset_id)=memlane_catalog_identity(sf.dataset_id)
			  )
			  AND NOT EXISTS (
				  SELECT 1 FROM capture_messages ci
				  WHERE ci.dataset_id=sf.dataset_id AND ci.session_id=sf.session_id
					AND ci.status IN ('pending','processing','failed') AND ci.receipt_status<>'saved'
					AND EXISTS (SELECT 1 FROM registered_projects p2 WHERE p2.id=ci.project_id AND memlane_catalog_identity(p2.dataset_id)=memlane_catalog_identity(ci.dataset_id))
			  )
		)
		OR EXISTS (
			SELECT 1 FROM catalog_dataset_states cps
			WHERE cps.publish_phase='pending' AND (
				memlane_catalog_identity(cps.dataset_id) IN (SELECT memlane_catalog_identity(dataset_id) FROM registered_projects WHERE dataset_id<>'')
				OR memlane_catalog_identity(cps.dataset_id) IN (SELECT memlane_catalog_identity(code_dataset_id) FROM registered_projects WHERE code_dataset_id<>'')
				OR memlane_catalog_identity(cps.dataset_id) IN (SELECT memlane_catalog_identity(dataset_id) FROM common_config WHERE dataset_id<>'')
			)
		)
	)`, nowStr).Scan(&exists)
	return exists, err
}

func (w *InboxWorker) runConflictReview(ctx context.Context, datasetID string, dirtyGen uint64) (bool, error) {
	model, err := w.expectedDigest(ctx)
	if err != nil {
		if errors.Is(err, context.Canceled) && w.isStopping() {
			return false, nil
		}
		if errors.Is(err, errExtractionPausedModelUnverified) {
			w.advanceConflictReviewBackoff(datasetID)
			return false, nil
		}
		w.deferConflictReview(datasetID)
		log.Printf("gateway inbox conflict review failed: dataset=%s duration_ms=0 err=%s", datasetID, sanitizeError(err))
		return true, nil
	}
	managed, mgErr := w.isManagedProjectDataset(ctx, datasetID)
	if mgErr != nil {
		return false, mgErr
	}
	if !managed {
		w.dropConflictReview(datasetID)
		return false, nil
	}
	if err := guardToolGraphCleanup(ctx, w.cfg.Store, datasetID); err != nil {
		w.advanceConflictReviewBackoff(datasetID)
		return false, nil
	}
	started := w.clock()
	extracted, err := w.cfg.Engine.Extract(ctx, engine.ExtractRequest{
		Scope:               engine.Scope{DatasetID: datasetID},
		DocIDs:              nil,
		ExpectedModelDigest: model,
		OutputLanguage:      w.cfg.OutputLanguage,
		Mode:                engine.ExtractModeConflictReview,
	})
	dur := w.clock().Sub(started)
	if err != nil {
		if errors.Is(err, context.Canceled) && w.isStopping() {
			return false, nil
		}
		if errors.Is(err, engine.ErrDatasetNotProvisioned) || errors.Is(err, engine.ErrNotFound) {
			if stillManaged, checkErr := w.isManagedProjectDataset(ctx, datasetID); checkErr == nil {
				if !stillManaged {
					w.dropConflictReview(datasetID)
				} else {
					w.completeConflictReview(datasetID, dirtyGen)
					log.Printf("gateway inbox conflict review skipped: dataset=%s reason=dataset_not_provisioned", datasetID)
				}
				return false, nil
			}
		}
		if isRetryableEnginePause(err) {
			w.advanceConflictReviewBackoff(datasetID)
			return false, nil
		}
		// Non-pause failures (including 503 official_extract_failed from Stage 8 partial entity
		// failures) defer by ConflictReviewInterval while keeping dirty=true so Cognee retries
		// retry_entity_ids next cycle without hammering a failing model or global extractBackoff.
		w.deferConflictReview(datasetID)
		log.Printf("gateway inbox conflict review failed: dataset=%s duration_ms=%d err=%s", datasetID, dur.Milliseconds(), sanitizeError(err))
		return true, nil
	}
	if !extracted.OK {
		w.deferConflictReview(datasetID)
		log.Printf("gateway inbox conflict review failed: dataset=%s duration_ms=%d err=engine_incomplete", datasetID, dur.Milliseconds())
		return true, nil
	}
	w.completeConflictReview(datasetID, dirtyGen)
	log.Printf("gateway inbox conflict review: dataset=%s duration_ms=%d", datasetID, dur.Milliseconds())
	return true, nil
}

func (w *InboxWorker) finishPendingCatalogPublish(ctx context.Context, st domain.CatalogPublishState) (bool, error) {
	err := w.syncDatasetCatalog(ctx, st.DatasetID)
	if err == nil {
		return true, nil
	}
	if errors.Is(err, context.Canceled) && w.isStopping() {
		return false, nil
	}
	finish, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	if markErr := w.cfg.Store.FinishCatalogPublishAttempt(finish, st.DatasetID, st.ProjectID, "failed", sanitizeError(err), catalogAttemptFromError(err)); markErr != nil {
		return true, errors.Join(err, markErr)
	}
	return true, nil
}

func (w *InboxWorker) pruneInterval() int {
	if w.cfg.InboxPruneInterval > 0 {
		return w.cfg.InboxPruneInterval
	}
	return 64
}

func (w *InboxWorker) pruneRetention() time.Duration {
	if w.cfg.InboxPruneRetention > 0 {
		return w.cfg.InboxPruneRetention
	}
	return 24 * time.Hour
}

func (w *InboxWorker) finishInboxItem(ctx context.Context, item domain.CaptureInboxItem, fastLane bool) (bool, error) {
	started := time.Now()
	lane := "heavy"
	if fastLane {
		lane = "fast"
	}
	if w.cfg.SessionExtractFallback <= 0 &&
		item.Kind == string(engine.IngestKindCaptureQA) && item.SessionID != "" {
		var primary inboxPayload
		if json.Unmarshal([]byte(item.PayloadJSON), &primary) == nil &&
			(primary.ExtractMode == "" || primary.ExtractMode == captureExtractDefault) {
			if siblings, claimErr := w.cfg.Store.ClaimPendingSessionQAItems(ctx, item.DatasetID, item.SessionID, maxDirectSessionQABatch-1); claimErr == nil && len(siblings) > 0 {
				var matching []domain.CaptureInboxItem
				for _, sib := range siblings {
					var p inboxPayload
					if json.Unmarshal([]byte(sib.PayloadJSON), &p) == nil &&
						(p.ExtractMode == "" || p.ExtractMode == captureExtractDefault) &&
						p.EngineUserID == primary.EngineUserID {
						matching = append(matching, sib)
					} else {
						requeueCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
						_ = w.cfg.Store.RequeueInboxItem(requeueCtx, sib.ID)
						cancel()
					}
				}
				if len(matching) > 0 {
					return w.finishCoalescedSessionQABatch(ctx, append([]domain.CaptureInboxItem{item}, matching...), primary)
				}
			}
		}
	}
	cooldownDur, err := w.process(ctx, item, fastLane)
	finish, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	if errors.Is(err, errExtractionResultUnconfirmed) || errors.Is(err, errArchiveDeliveryUnconfirmed) {
		return true, nil
	}
	var pubErr *catalogPublishError
	if errors.As(err, &pubErr) {
		status := "failed"
		errText := sanitizeError(pubErr.err)
		if errors.Is(pubErr.err, context.Canceled) && w.isStopping() {
			status = "pending"
			errText = ""
		}
		if persistErr := w.cfg.Store.CompleteInboxAfterCatalogAttempt(finish, item.ID, pubErr.datasetID, pubErr.projectID, status, errText, catalogAttemptFromError(pubErr.err)); persistErr != nil {
			return true, errors.Join(pubErr, persistErr)
		}
		log.Printf("gateway inbox finish item=%s lane=%s kind=%s dataset=%s session=%s status=catalog_%s elapsed_ms=%d cooldown_ms=%d",
			item.ID, lane, item.Kind, item.DatasetID, item.SessionID, status, time.Since(started).Milliseconds(), cooldownDur.Milliseconds())
		if status == "pending" {
			return false, nil
		}
		if w.hasQueuedSessionFlushes() {
			w.Notify()
		}
		return true, nil
	}
	if isToolGraphCleanupPending(err) {
		return false, w.cfg.Store.DeferToolGraphBlockedInboxItem(finish, item.ID)
	}
	if errors.Is(err, errExtractionPausedModelUnverified) || (errors.Is(err, context.Canceled) && w.isStopping()) {
		if requeueErr := w.cfg.Store.RequeueInboxItem(finish, item.ID); requeueErr != nil {
			return true, requeueErr
		}
		log.Printf("gateway inbox finish item=%s lane=%s kind=%s dataset=%s session=%s status=requeued elapsed_ms=%d",
			item.ID, lane, item.Kind, item.DatasetID, item.SessionID, time.Since(started).Milliseconds())
		return false, nil
	}
	if err != nil {
		sanitized := sanitizeError(err)
		if errors.Is(err, engine.ErrUnsupportedCapability) {
			sanitized = "unsupported_capability"
		}
		if persistErr := w.cfg.Store.MarkInboxFailed(finish, item.ID, sanitized); persistErr != nil {
			return true, errors.Join(err, persistErr)
		}
		log.Printf("gateway inbox finish item=%s lane=%s kind=%s dataset=%s session=%s status=failed elapsed_ms=%d err=%s",
			item.ID, lane, item.Kind, item.DatasetID, item.SessionID, time.Since(started).Milliseconds(), sanitized)
		if w.hasQueuedSessionFlushes() {
			w.Notify()
		}
		return true, nil
	}
	if err := w.cfg.Store.MarkInboxSucceeded(finish, item.ID); err != nil {
		return true, err
	}
	if !fastLane {
		log.Printf("gateway inbox finish item=%s lane=%s kind=%s dataset=%s session=%s status=succeeded elapsed_ms=%d cooldown_ms=%d",
			item.ID, lane, item.Kind, item.DatasetID, item.SessionID, time.Since(started).Milliseconds(), cooldownDur.Milliseconds())
	}
	if n := w.completedSincePrune.Add(1); n%int64(w.pruneInterval()) == 0 {
		if _, pruneErr := w.PruneSucceededPayloads(finish, w.pruneRetention()); pruneErr != nil {
			log.Printf("gateway inbox auto prune succeeded payloads: %s", sanitizeError(pruneErr))
		}
	}
	if w.hasQueuedSessionFlushes() {
		w.Notify()
	}
	return true, nil
}

func (w *InboxWorker) finishCoalescedSessionQABatch(ctx context.Context, batch []domain.CaptureInboxItem, primary inboxPayload) (bool, error) {
	started := time.Now()
	newFinish := func() (context.Context, context.CancelFunc) {
		return context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	}
	requeueAll := func(items []domain.CaptureInboxItem) (bool, error) {
		finish, cancel := newFinish()
		defer cancel()
		var combined error
		for _, it := range items {
			combined = errors.Join(combined, w.cfg.Store.RequeueInboxItem(finish, it.ID))
		}
		return combined != nil, combined
	}
	deferBlocked := func(items []domain.CaptureInboxItem) (bool, error) {
		finish, cancel := newFinish()
		defer cancel()
		var combined error
		for _, it := range items {
			combined = errors.Join(combined, w.cfg.Store.DeferToolGraphBlockedInboxItem(finish, it.ID))
		}
		return false, combined
	}
	markFailedOne := func(id, reason string) {
		finish, cancel := newFinish()
		defer cancel()
		_ = w.cfg.Store.MarkInboxFailed(finish, id, reason)
	}

	ingested := make([]domain.CaptureInboxItem, 0, len(batch))
	for i, it := range batch {
		var payload inboxPayload
		if err := json.Unmarshal([]byte(it.PayloadJSON), &payload); err != nil {
			markFailedOne(it.ID, sanitizeError(fmt.Errorf("decode inbox: %w", err)))
			continue
		}
		if len(payload.Content) == 0 || string(payload.Content) == "null" {
			markFailedOne(it.ID, sanitizeError(errors.New("inbox content missing")))
			continue
		}
		if _, err := w.ingestInboxItem(ctx, it, payload, false); err != nil {
			if isToolGraphCleanupPending(err) {
				return deferBlocked(append(ingested, batch[i:]...))
			}
			if errors.Is(err, errExtractionPausedModelUnverified) || (errors.Is(err, context.Canceled) && w.isStopping()) {
				return requeueAll(append(ingested, batch[i:]...))
			}
			if !errors.Is(err, errArchiveDeliveryUnconfirmed) {
				markFailedOne(it.ID, sanitizeError(err))
			}
			continue
		}
		ingested = append(ingested, it)
	}
	if len(ingested) == 0 {
		if w.hasQueuedSessionFlushes() {
			w.Notify()
		}
		return true, nil
	}
	model, err := w.expectedDigest(ctx)
	if err != nil {
		if errors.Is(err, errExtractionPausedModelUnverified) || (errors.Is(err, context.Canceled) && w.isStopping()) {
			return requeueAll(ingested)
		}
		finish, cancel := newFinish()
		defer cancel()
		var combined error
		for _, it := range ingested {
			combined = errors.Join(combined, w.cfg.Store.MarkInboxFailed(finish, it.ID, sanitizeError(err)))
		}
		return true, combined
	}
	head := ingested[0]
	extractStart := w.clock()
	confirmed, err := runImmediateCaptureExtraction(ctx, w.cfg.Store, w.cfg.Engine, ingested, engine.ExtractRequest{
		Scope:               engine.Scope{DatasetID: head.DatasetID, UserID: primary.EngineUserID},
		SessionIDs:          []string{head.SessionID},
		ExpectedModelDigest: model,
		OutputLanguage:      w.cfg.OutputLanguage,
		Mode:                engine.ExtractModeSessions,
	}, w.cfg.Projector != nil)
	extractDur := w.clock().Sub(extractStart)
	if errors.Is(err, errExtractionResultUnconfirmed) {
		return true, nil
	}
	if err != nil {
		if isToolGraphCleanupPending(err) {
			return deferBlocked(ingested)
		}
		if isRetryableEnginePause(err) {
			w.advanceExtractBackoff()
			log.Printf("gateway inbox batch dataset=%s session=%s batch_size=%d status=requeued extract_ms=%d total_ms=%d",
				head.DatasetID, head.SessionID, len(ingested), extractDur.Milliseconds(), time.Since(started).Milliseconds())
			return requeueAll(ingested)
		}
		if errors.Is(err, context.Canceled) && w.isStopping() {
			log.Printf("gateway inbox batch dataset=%s session=%s batch_size=%d status=requeued_stopping extract_ms=%d total_ms=%d",
				head.DatasetID, head.SessionID, len(ingested), extractDur.Milliseconds(), time.Since(started).Milliseconds())
			return requeueAll(ingested)
		}
		finish, cancel := newFinish()
		defer cancel()
		errText := sanitizeError(fmt.Errorf("extract inbox: %w", err))
		var combined error
		for _, it := range ingested {
			combined = errors.Join(combined, w.cfg.Store.MarkInboxFailed(finish, it.ID, errText))
		}
		log.Printf("gateway inbox batch dataset=%s session=%s batch_size=%d status=failed extract_ms=%d total_ms=%d err=%s",
			head.DatasetID, head.SessionID, len(ingested), extractDur.Milliseconds(), time.Since(started).Milliseconds(), errText)
		if w.hasQueuedSessionFlushes() {
			w.Notify()
		}
		return true, combined
	}
	ingested = confirmed
	head = ingested[0]
	w.resetExtractBackoff()
	cooldownDur := w.recordDatasetExtract(head.DatasetID, extractDur)
	w.markConflictReviewDirty(head.DatasetID)
	if pubErr := w.syncDatasetCatalog(ctx, head.DatasetID); pubErr != nil {
		finish, cancel := newFinish()
		defer cancel()
		status := "failed"
		errText := sanitizeError(pubErr)
		if errors.Is(pubErr, context.Canceled) && w.isStopping() {
			status = "pending"
			errText = ""
		}
		if persistErr := w.cfg.Store.CompleteInboxAfterCatalogAttempt(finish, head.ID, head.DatasetID, head.ProjectID, status, errText, catalogAttemptFromError(pubErr)); persistErr != nil {
			return true, errors.Join(pubErr, persistErr)
		}
		for _, it := range ingested[1:] {
			if markErr := w.cfg.Store.MarkInboxSucceeded(finish, it.ID); markErr != nil {
				return true, markErr
			}
		}
		log.Printf("gateway inbox batch dataset=%s session=%s batch_size=%d status=catalog_%s extract_ms=%d cooldown_ms=%d total_ms=%d",
			head.DatasetID, head.SessionID, len(ingested), status, extractDur.Milliseconds(), cooldownDur.Milliseconds(), time.Since(started).Milliseconds())
		if status == "pending" {
			return false, nil
		}
		if w.hasQueuedSessionFlushes() {
			w.Notify()
		}
		return true, nil
	}
	finish, cancel := newFinish()
	defer cancel()
	for _, it := range ingested {
		if err := w.cfg.Store.MarkInboxSucceeded(finish, it.ID); err != nil {
			return true, err
		}
		if n := w.completedSincePrune.Add(1); n%int64(w.pruneInterval()) == 0 {
			if _, pruneErr := w.PruneSucceededPayloads(finish, w.pruneRetention()); pruneErr != nil {
				log.Printf("gateway inbox auto prune succeeded payloads: %s", sanitizeError(pruneErr))
			}
		}
	}
	log.Printf("gateway inbox batch dataset=%s session=%s batch_size=%d status=succeeded extract_ms=%d cooldown_ms=%d total_ms=%d",
		head.DatasetID, head.SessionID, len(ingested), extractDur.Milliseconds(), cooldownDur.Milliseconds(), time.Since(started).Milliseconds())
	if w.hasQueuedSessionFlushes() {
		w.Notify()
	}
	return true, nil
}

// FinishSessionFlushJob dispatches and settles a job already claimed by the caller.
func (w *InboxWorker) FinishSessionFlushJob(ctx context.Context, job domain.SessionFlushJob) (bool, error) {
	return w.finishSessionFlushJob(ctx, job)
}

func (w *InboxWorker) finishSessionFlushJob(ctx context.Context, job domain.SessionFlushJob) (bool, error) {
	extracted, elapsed, err := w.flushSession(ctx, job)
	if errors.Is(err, errExtractionSkippedNoEntries) {
		return true, nil
	}
	finish, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	if errors.Is(err, domain.ErrToolGraphScopeRevoked) {
		if _, err := w.cfg.Store.CompleteExtractionWithCatalog(finish, job, "queued", "", "", nil, false); err != nil {
			return true, err
		}
		w.Notify()
		return true, nil
	}
	if isToolGraphCleanupPending(err) {
		return false, w.cfg.Store.DeferToolGraphBlockedExtraction(finish, job)
	}
	var covered []string
	if extracted.OK {
		covered = extracted.CoveredEntryIDs
	}
	result, message := extractionCompletion(extracted, err, covered)
	if result == "queued" {
		w.advanceExtractBackoff()
	}
	allConfirmed, persistErr := w.cfg.Store.CompleteExtractionWithCatalog(finish, job, result, message, extracted.PipelineRunID, covered, w.cfg.Projector != nil)
	if persistErr != nil {
		return true, persistErr
	}
	if result != "succeeded" && !allConfirmed {
		return result != "queued", nil
	}
	w.resetExtractBackoff()
	w.recordDatasetExtract(job.DatasetID, elapsed)
	w.markConflictReviewDirty(job.DatasetID)
	if err := w.syncDatasetCatalog(ctx, job.DatasetID); err != nil {
		if errors.Is(err, context.Canceled) && w.isStopping() {
			return false, w.cfg.Store.FinishCatalogPublishAttempt(finish, job.DatasetID, job.ProjectID, "pending", "", catalogAttemptFromError(err))
		}
		return true, w.cfg.Store.FinishCatalogPublishAttempt(finish, job.DatasetID, job.ProjectID, "failed", sanitizeError(err), catalogAttemptFromError(err))
	}
	return true, nil
}

func extractionCompletion(result engine.ExtractResult, err error, covered []string) (state, message string) {
	switch {
	case err == nil && result.OK:
		return "succeeded", ""
	case errors.Is(err, errExtractionNotStarted):
		return "queued", ""
	case err != nil && (extractionTransportUnconfirmed(err) || len(covered) > 0):
		return "unknown", sanitizeError(err)
	case errors.Is(err, errExtractionPausedModelUnverified) || isRetryableEnginePause(err):
		return "queued", sanitizeError(err)
	case err != nil:
		return "failed", sanitizeError(err)
	case len(covered) > 0:
		return "unknown", "engine coverage unconfirmed"
	default:
		return "failed", "engine did not complete extraction"
	}
}

func extractionTransportUnconfirmed(err error) bool {
	if errors.Is(err, errExtractionResultUnconfirmed) || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	var failure *engine.EngineError
	if errors.As(err, &failure) {
		switch failure.Code {
		case "engine_timeout", "extract_timeout", "provider_timeout", "session_materials_expired", "codex_process_cleanup_unknown":
			return true
		}
	}
	return false
}

var errCaptureSessionScopeConflict = errors.New("engine_session_scope_requires_review")

// chooseCaptureSessionOwner prevents two host identities from writing to one
// official owner/session pair. Existing receipts take priority, followed by the
// first eligible business row. The row order stays stable across retries.
func (w *InboxWorker) chooseCaptureSessionOwner(ctx context.Context, item domain.CaptureInboxItem) error {
	var valid bool
	err := w.cfg.Store.DB().QueryRowContext(ctx, `SELECT EXISTS (
		SELECT 1 FROM capture_messages current
		WHERE current.id=? AND current.status='processing' AND current.attempts=?
		AND current.archive_state<>'deleted'
		AND (current.delivery_purpose='' OR EXISTS (
			SELECT 1 FROM (
				SELECT first.dataset_id, first.agent_id, first.user_id
				FROM capture_messages first
				WHERE first.session_id=current.session_id AND first.kind IN ('capture_qa','capture_trace')
				AND (first.receipt_status='saved' OR first.delivery_purpose IN ('qa','tool_evidence') OR first.archive_manual_requested_at<>'')
				ORDER BY (first.receipt_status='saved') DESC,first.message_row_id LIMIT 1
			) owner WHERE owner.dataset_id=current.dataset_id AND owner.agent_id=current.agent_id AND owner.user_id=current.user_id
		)))`, item.ID, item.Attempts).Scan(&valid)
	if err != nil {
		return err
	}
	if !valid {
		return errCaptureSessionScopeConflict
	}
	return nil
}

func (w *InboxWorker) ingestInboxItem(ctx context.Context, item domain.CaptureInboxItem, payload inboxPayload, fastLane bool) (string, error) {
	// Gateway already enforced project ACL before enqueueing; Hook auto-capture and legacy v4 rows
	// leave EngineUserID empty (owner scope), while trusted MCP fallback sets EngineUserID explicitly.
	scope := engine.Scope{DatasetID: item.DatasetID, UserID: payload.EngineUserID}
	key := payload.IdempotencyKey
	if key == "" {
		key = item.CaptureKey
	}
	if key == "" {
		key = item.ID
	}
	if item.CaptureKey != "" {
		receipt, rErr := w.cfg.Store.GetCaptureReceipt(ctx, item.CaptureKey)
		if rErr == nil && receipt.Status == "saved" && receipt.EntryID != "" {
			if docID, err := w.cfg.Store.CaptureDocumentID(ctx, item.ID); err == nil && docID != "" {
				return docID, nil
			}
			return receipt.EntryID, nil
		} else if rErr != nil && !errors.Is(rErr, domain.ErrNotFound) {
			return "", fmt.Errorf("lookup capture receipt: %w", rErr)
		}
	}
	if item.Kind == string(engine.IngestKindCaptureQA) || item.Kind == string(engine.IngestKindCaptureTrace) {
		if err := w.chooseCaptureSessionOwner(ctx, item); err != nil {
			return "", err
		}
		acl, err := w.cfg.Store.EvaluateProjectACL(ctx, item.ProjectID, item.AgentID)
		if err != nil {
			return "", err
		}
		var archived, manual bool
		if err := w.cfg.Store.DB().QueryRowContext(ctx, `SELECT delivery_policy_version<>'',archive_manual_requested_at<>''
			FROM capture_messages WHERE id=?`, item.ID).Scan(&archived, &manual); err != nil {
			return "", err
		}
		if acl.Access != domain.AccessMaintain || archived && !manual && !acl.CanAutoProcess {
			return "", domain.ErrForbidden
		}
		// After the cache's retention interval, absence of the original marker
		// can no longer prove a prior write never happened.
		if acceptedAt, ok := domain.ParseUTCMicro(item.CreatedAt); archived && item.Attempts > 1 &&
			ok && w.clock().Sub(acceptedAt) >= captureCacheRetention {
			if err := w.cfg.Store.MarkArchiveDeliveryUnconfirmed(ctx, item); err != nil {
				return "", err
			}
			return "", errArchiveDeliveryUnconfirmed
		}
	}
	result, err := w.cfg.Engine.Ingest(ctx, engine.IngestRequest{Scope: scope, Kind: engine.IngestKind(item.Kind),
		IdempotencyKey: key, Content: payload.Content, SourceMeta: payload.SourceMeta})
	if err != nil {
		if isToolGraphCleanupPending(err) {
			return "", err
		}
		if isRetryableEnginePause(err) {
			if fastLane {
				w.advanceIngestBackoff()
			} else {
				w.advanceExtractBackoff()
			}
			return "", fmt.Errorf("%w: %v", errExtractionPausedModelUnverified, err)
		}
		return "", fmt.Errorf("ingest inbox: %w", err)
	}
	if !result.OK || result.DocumentID == "" && result.EntryID == "" {
		return "", errors.New("engine did not accept inbox item")
	}
	w.resetIngestBackoff()
	if !fastLane {
		w.resetExtractBackoff()
	}
	docID := result.DocumentID
	if docID == "" {
		docID = result.EntryID
	}
	entry := result.EntryID
	if entry == "" {
		entry = docID
	}
	if err := w.cfg.Store.ConfirmCaptureStored(ctx, item, entry, result.DocumentID); err != nil {
		return "", err
	}
	return docID, nil
}

func targetCaptureExtraction(req *engine.ExtractRequest, kind engine.IngestKind, sessionID, docID string) {
	if kind == engine.IngestKindDocument {
		req.Mode, req.DocIDs = engine.ExtractModeDocuments, []string{docID}
	} else {
		req.Mode, req.SessionIDs = engine.ExtractModeSessions, []string{sessionID}
	}
}

func (w *InboxWorker) process(ctx context.Context, item domain.CaptureInboxItem, fastLane bool) (cooldownDur time.Duration, err error) {
	var payload inboxPayload
	if err := json.Unmarshal([]byte(item.PayloadJSON), &payload); err != nil {
		return 0, fmt.Errorf("decode inbox: %w", err)
	}
	if len(payload.Content) == 0 || string(payload.Content) == "null" {
		return 0, errors.New("inbox content missing")
	}
	mode := payload.ExtractMode
	switch mode {
	case "":
		mode = captureExtractDefault
	case captureExtractDefault, captureExtractToolGraph, captureExtractConflictReview:
	default:
		return 0, fmt.Errorf("invalid persisted capture extract mode: %w", engine.ErrInvalidArgument)
	}
	isTraceOnly := item.Kind == string(engine.IngestKindCaptureTrace) && mode == captureExtractDefault
	if isTraceOnly {
		skipped, err := w.cfg.Store.ArchiveDisabledInFlightToolTrace(ctx, item)
		if err != nil || skipped {
			return 0, err
		}
	}
	skipToolGraph := false
	if mode == captureExtractToolGraph {
		allowed, err := w.cfg.Store.InboxToolGraphExtractionAllowed(ctx, item)
		if err != nil {
			return 0, err
		}
		skipToolGraph = !allowed
		if skipToolGraph && item.Kind != string(engine.IngestKindDocument) {
			return 0, w.cfg.Store.SkipInboxToolGraphExtraction(ctx, item)
		}
		if !skipToolGraph && !supportsToolGraphExtraction(w.cfg.Engine) {
			return 0, engine.ErrUnsupportedCapability
		}
	}
	scope := engine.Scope{DatasetID: item.DatasetID, UserID: payload.EngineUserID}
	docID, err := w.ingestInboxItem(ctx, item, payload, fastLane)
	if isTraceOnly && errors.Is(err, errCaptureSessionScopeConflict) {
		// Settings can change between the archive check and owner selection.
		skipped, archiveErr := w.cfg.Store.ArchiveDisabledInFlightToolTrace(ctx, item)
		if archiveErr != nil || skipped {
			return 0, archiveErr
		}
	}
	if err != nil {
		return 0, err
	}
	if skipToolGraph {
		// Older clients could queue documents in this mode. Preserve the
		// document write and its catalog entry without extracting a graph.
		if err := w.cfg.Store.SkipInboxToolGraphExtraction(ctx, item); err != nil {
			return 0, err
		}
		if err := w.syncDatasetCatalog(ctx, item.DatasetID); err != nil {
			return 0, &catalogPublishError{datasetID: item.DatasetID, projectID: item.ProjectID, err: err}
		}
		return 0, nil
	}
	// Tools count toward the next closed Q&A turn. Trace-only sessions wait for an answer.
	sessionMaterial := item.Kind == string(engine.IngestKindCaptureQA) || isTraceOnly
	if w.cfg.SessionExtractFallback > 0 && sessionMaterial && mode == captureExtractDefault &&
		item.SessionID != "" && payload.EngineUserID == "" {
		ready, err := w.cfg.Store.ScheduleSessionMaterial(ctx, item, w.clock(), w.cfg.SessionExtractFallback, w.cfg.SessionExtractBatchSize)
		if err != nil {
			return 0, fmt.Errorf("schedule session material: %w", err)
		}
		if ready {
			w.Notify()
		}
		if err := w.syncDatasetSessions(ctx, item.DatasetID); err != nil {
			return 0, &catalogPublishError{datasetID: item.DatasetID, projectID: item.ProjectID, err: err}
		}
		return 0, nil
	}
	var toolGraphPublished bool
	if !isTraceOnly {
		model, err := w.expectedDigest(ctx)
		if err != nil {
			return 0, err
		}
		sessionID := payload.SourceMeta.SessionID
		if sessionID == "" {
			sessionID = item.SessionID
		}
		extractReq := engine.ExtractRequest{
			Scope: scope, ExpectedModelDigest: model, OutputLanguage: w.cfg.OutputLanguage,
		}
		switch mode {
		case captureExtractDefault:
			targetCaptureExtraction(&extractReq, engine.IngestKind(item.Kind), sessionID, docID)
		case captureExtractToolGraph:
			extractReq.Mode, extractReq.SessionIDs = engine.ExtractModeToolGraph, []string{sessionID}
		case captureExtractConflictReview:
			extractReq.Mode = engine.ExtractModeConflictReview
		}
		extractStart := w.clock()
		_, toolGraphPublished, err = runImmediateCaptureExtractionWithPublished(ctx, w.cfg.Store, w.cfg.Engine, []domain.CaptureInboxItem{item}, extractReq, w.cfg.Projector != nil, w.server)
		extractDur := w.clock().Sub(extractStart)
		if err != nil {
			if isToolGraphCleanupPending(err) {
				return 0, err
			}
			if isRetryableEnginePause(err) {
				w.advanceExtractBackoff()
				return 0, fmt.Errorf("%w: %v", errExtractionPausedModelUnverified, err)
			}
			return 0, fmt.Errorf("extract inbox: %w", err)
		}
		w.resetExtractBackoff()
		cooldownDur = w.recordDatasetExtract(item.DatasetID, extractDur)
		if mode == captureExtractDefault && item.Kind == string(engine.IngestKindCaptureQA) {
			w.markConflictReviewDirty(item.DatasetID)
		}
	}
	if isTraceOnly {
		if err := w.syncDatasetSessions(ctx, item.DatasetID); err != nil {
			return cooldownDur, &catalogPublishError{datasetID: item.DatasetID, projectID: item.ProjectID, err: err}
		}
	} else if mode != captureExtractToolGraph || toolGraphPublished || item.Kind == string(engine.IngestKindDocument) {
		if err := w.syncDatasetCatalog(ctx, item.DatasetID); err != nil {
			return cooldownDur, &catalogPublishError{datasetID: item.DatasetID, projectID: item.ProjectID, err: err}
		}
	}
	return cooldownDur, nil
}

func (w *InboxWorker) probeModelGateNonBlocking(ctx context.Context) (busy bool, unverified bool) {
	if w.server == nil {
		return false, false
	}
	if !w.server.generationMu.TryLock() {
		return true, true
	}
	w.server.generationMu.Unlock()
	if w.server.startupModelError() != "" {
		return false, true
	}
	if hasPending, err := w.server.hasPendingGenerationHandoffs(ctx); err == nil && hasPending {
		return false, true
	}
	return false, false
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

func isRetryableEnginePause(err error) bool {
	if err == nil || errors.Is(err, engine.ErrUnsupportedCapability) {
		return false
	}
	if errors.Is(err, errExtractionNotStarted) {
		return true
	}
	// A dispatched extraction with no confirmed result goes through read-only reconciliation.
	if errors.Is(err, errExtractionResultUnconfirmed) || errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	if isRetryableModelConflict(err) {
		return true
	}
	var engErr *engine.EngineError
	if errors.As(err, &engErr) && engErr != nil {
		if engErr.Code == "official_extract_failed" {
			return false
		}
		if engErr.StatusCode == http.StatusTooManyRequests && engErr.Code == "rate_or_quota_limit" {
			return true
		}
		if engErr.StatusCode == http.StatusServiceUnavailable ||
			engErr.Code == "generation_not_configured" ||
			engErr.Code == "engine_unavailable" {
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

func (w *InboxWorker) inExtractBackoff() bool {
	w.extractBackoffMu.Lock()
	defer w.extractBackoffMu.Unlock()
	return !w.extractBackoffNext.IsZero() && time.Now().Before(w.extractBackoffNext)
}

func (w *InboxWorker) advanceExtractBackoff() {
	w.extractBackoffMu.Lock()
	defer w.extractBackoffMu.Unlock()
	if w.extractBackoffDur <= 0 {
		w.extractBackoffDur = time.Second
	} else {
		w.extractBackoffDur = min(w.extractBackoffDur*2, 15*time.Second)
	}
	w.extractBackoffNext = time.Now().Add(w.extractBackoffDur)
}

func (w *InboxWorker) resetExtractBackoff() {
	w.extractBackoffMu.Lock()
	w.extractBackoffNext = time.Time{}
	w.extractBackoffDur = 0
	w.extractBackoffMu.Unlock()
}

func (w *InboxWorker) inIngestBackoff() bool {
	w.ingestBackoffMu.Lock()
	defer w.ingestBackoffMu.Unlock()
	return !w.ingestBackoffNext.IsZero() && time.Now().Before(w.ingestBackoffNext)
}

func (w *InboxWorker) advanceIngestBackoff() {
	w.ingestBackoffMu.Lock()
	defer w.ingestBackoffMu.Unlock()
	if w.ingestBackoffDur <= 0 {
		w.ingestBackoffDur = time.Second
	} else {
		w.ingestBackoffDur = min(w.ingestBackoffDur*2, 15*time.Second)
	}
	w.ingestBackoffNext = time.Now().Add(w.ingestBackoffDur)
}

func (w *InboxWorker) resetIngestBackoff() {
	w.ingestBackoffMu.Lock()
	w.ingestBackoffNext = time.Time{}
	w.ingestBackoffDur = 0
	w.ingestBackoffMu.Unlock()
}

func (w *InboxWorker) expectedDigest(ctx context.Context) (string, error) {
	if w.server != nil {
		return w.server.expectedActiveModelDigest(ctx)
	}
	state, err := w.cfg.Store.GetGenerationConfiguration(ctx)
	if err != nil {
		return "", err
	}
	if strings.TrimSpace(state.StartupError) != "" {
		return "", fmt.Errorf("%w: %s", errExtractionPausedModelUnverified, state.StartupError)
	}
	if state.ActiveProfileID == "" || state.ActiveRevision <= 0 {
		return "", fmt.Errorf("%w: no_active_profile", errExtractionPausedModelUnverified)
	}
	profile, err := w.cfg.Store.GetGenerationProfile(ctx, state.ActiveProfileID, state.ActiveRevision)
	if err != nil || profile.Removed {
		return "", fmt.Errorf("%w: active_profile_unavailable", errExtractionPausedModelUnverified)
	}
	return profile.Digest, nil
}

var errRetryEngine = errors.New("project retry engine operation")

func (w *InboxWorker) reconcileUnknownExtractions(ctx context.Context, projectID string) ([]string, error) {
	reader, ok := w.cfg.Engine.(interface {
		ConfirmSessionEntryCoverage(context.Context, engine.ExtractRequest) ([]string, error)
	})
	previewer, canPreview := engine.AsToolGraphPreviewer(w.cfg.Engine)
	items, err := w.cfg.Store.ListUnknownSessionExtractions(ctx, projectID)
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
		if err := w.cfg.Store.ReconcileUnknownSessionExtraction(ctx, item, covered, w.cfg.Projector != nil); err != nil {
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
	return append(checked, retried...), errors.Join(checkErr, retryErr)
}

func (w *InboxWorker) retryKnownFailures(ctx context.Context, projectID string) ([]string, error) {
	// 1. Prioritize retrying failed catalog publish states (zero LLM calls).
	failedPubs, err := w.cfg.Store.ListFailedCatalogPublishStates(ctx, projectID)
	if err != nil {
		return nil, err
	}
	var retried []string
	var publishRetryErr error
	for _, st := range failedPubs {
		if err := w.syncDatasetCatalog(ctx, st.DatasetID); err != nil {
			_ = w.cfg.Store.FinishCatalogPublishAttempt(ctx, st.DatasetID, st.ProjectID, "failed", sanitizeError(err), catalogAttemptFromError(err))
			publishRetryErr = errors.Join(publishRetryErr, fmt.Errorf("%w: %w", errRetryEngine, err))
			continue
		}
		retried = append(retried, "catalog:"+st.DatasetID)
	}

	// 2. Retry failed capture_messages and session_flush_jobs entries.
	query := `SELECT id FROM capture_work_messages m WHERE status='failed' AND extract_result_unknown=0
	 AND last_error <> 'unsupported_capability'
	 AND last_error NOT LIKE '%engine_session_scope_requires_review%' AND ` + activeCaptureProject
	var args []any
	if projectID != "" {
		query += ` AND project_id=?`
		args = append(args, projectID)
	}
	ids, err := readRows(ctx, w.cfg.Store.DB(), query+` ORDER BY created_at,id`, args, func(row rowScanner) (string, error) {
		var id string
		err := row.Scan(&id)
		return id, err
	})
	if err != nil {
		return retried, err
	}
	flushQuery := `SELECT DISTINCT extract_batch_id FROM capture_work_messages m WHERE extract_work_phase='failed' AND extract_result_unknown=0
	 AND extract_batch_id<>'' AND extract_target IN ('session','session_end') AND ` + activeCaptureProject
	var flushArgs []any
	if projectID != "" {
		flushQuery += ` AND project_id=?`
		flushArgs = append(flushArgs, projectID)
	}
	flushIDs, err := readRows(ctx, w.cfg.Store.DB(), flushQuery+` ORDER BY extract_batch_id`, flushArgs, func(row rowScanner) (string, error) {
		var id string
		err := row.Scan(&id)
		return id, err
	})
	if err != nil {
		return retried, err
	}
	if projectID == "" {
		w.clearDatasetExtractCooldown("")
	} else if proj, pErr := w.cfg.Store.GetProject(ctx, projectID); pErr == nil {
		w.clearDatasetExtractCooldown(proj.DatasetID)
	}
	defer w.Notify()
	for _, id := range ids {
		if _, err := w.cfg.Store.RetryInboxItem(ctx, id); err != nil {
			if errors.Is(err, domain.ErrConflict) || errors.Is(err, domain.ErrNotFound) {
				continue
			}
			return retried, err
		}
		retried = append(retried, id)
	}
	for _, id := range flushIDs {
		if _, err := w.cfg.Store.RetrySessionFlushJob(ctx, id); err != nil {
			if errors.Is(err, domain.ErrConflict) || errors.Is(err, domain.ErrNotFound) {
				continue
			}
			return retried, err
		}
		retried = append(retried, id)
	}
	if publishRetryErr != nil {
		return retried, publishRetryErr
	}
	return retried, nil
}

func (w *InboxWorker) PruneSucceededPayloads(ctx context.Context, retention time.Duration) (int64, error) {
	olderThan := ""
	if retention > 0 {
		olderThan = time.Now().UTC().Add(-retention).Format("2006-01-02T15:04:05.000000+00:00")
	}
	return w.cfg.Store.PruneSucceededInboxPayloads(ctx, olderThan)
}

const activeCaptureProject = `EXISTS (SELECT 1 FROM registered_projects p WHERE p.id=m.project_id
	AND memlane_catalog_identity(p.dataset_id)=memlane_catalog_identity(m.dataset_id))`

func (w *InboxWorker) Summary(ctx context.Context, projectID string) (InboxSummary, error) {
	out, err := w.summary(ctx, w.cfg.Store.DB(), projectID)
	if err == nil && projectID != "" {
		if out.ExtractionUnconfirmed > 0 {
			out.ExtractionReminder, err = w.cfg.Store.ReadExtractionReminder(ctx, projectID)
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
	where := " AND " + activeCaptureProject
	var args []any
	if projectID != "" {
		where += " AND project_id=?"
		args = append(args, projectID)
	}
	var flushPending, flushProcessing, flushFailed int
	work := &InboxWorkCounts{}
	out.Work = work
	// Keep the old counters for clients that consume the aggregate work totals.
	// Derive the additional counters in the same pass and read snapshot.
	err := db.QueryRowContext(ctx, `WITH work AS (
		SELECT m.*,
			extract_result_unknown=0 AND extract_work_phase IN ('claimed','dispatched','engine_waiting','engine_started') AS extracting,
			extract_result_unknown=0 AND capture_phase='saved' AND (
				extract_work_phase IN ('queued','debouncing') OR
				(status IN ('pending','processing') AND extract_work_phase IN ('awaiting_capture','historical_unknown')
				 AND delivery_purpose<>'tool_evidence')
			) AS waiting_extract
		FROM capture_work_messages m WHERE 1=1`+where+`
	)
	SELECT COUNT(*) FILTER(WHERE status='pending'),
		COUNT(*) FILTER(WHERE status='processing'),
		COUNT(*) FILTER(WHERE status='succeeded'),
		COUNT(*) FILTER(WHERE status='failed' AND extract_result_unknown=0),
		COUNT(*) FILTER(WHERE extract_target IN ('session','session_end') AND extract_work_phase IN ('queued','debouncing') AND extract_result_unknown=0),
		COUNT(*) FILTER(WHERE extract_target IN ('session','session_end') AND extracting),
		COUNT(*) FILTER(WHERE extract_work_phase='failed' AND status<>'failed' AND extract_result_unknown=0),
		COUNT(*) FILTER(WHERE extract_result_unknown<>0),
		COUNT(*) FILTER(WHERE extract_result_unknown<>0 AND extract_checked_at<>''),
		COUNT(*) FILTER(WHERE extract_result_unknown<>0 AND extract_checked_at<>'' AND archive_state='available'),
		COUNT(*) FILTER(WHERE status='pending' AND capture_phase<>'saved' AND extract_result_unknown=0 AND NOT extracting),
		COUNT(*) FILTER(WHERE status='processing' AND capture_phase<>'saved' AND extract_result_unknown=0 AND NOT extracting),
		COUNT(*) FILTER(WHERE waiting_extract),
		COUNT(DISTINCT extract_batch_id) FILTER(WHERE extracting AND extract_batch_id<>''),
		COUNT(*) FILTER(WHERE extracting AND extract_batch_id<>''),
		COUNT(*) FILTER(WHERE extracting AND extract_batch_id='')
	FROM work`, args...).Scan(&out.Pending, &out.Processing, &out.Succeeded, &out.Failed,
		&flushPending, &flushProcessing, &flushFailed, &out.ExtractionUnconfirmed, &out.ExtractionChecked,
		&out.ExtractionCheckedArchived, &work.CapturePending, &work.CaptureProcessing, &work.ExtractionPending,
		&work.ExtractionBatches, &work.ExtractionRecords, &work.ExtractionUnbatched)
	if err != nil {
		return out, err
	}
	work.ExtractionUnknown = out.ExtractionUnconfirmed
	out.Pending += flushPending
	out.Processing += flushProcessing
	out.Failed += flushFailed

	var pubWhere string
	var pubArgs []any
	if projectID != "" {
		pubWhere = " WHERE (project_id=? OR dataset_id IN (SELECT dataset_id FROM registered_projects WHERE id=? AND dataset_id<>''))"
		pubArgs = []any{projectID, projectID}
	} else {
		pubWhere = " WHERE (dataset_id IN (SELECT dataset_id FROM registered_projects WHERE dataset_id<>''))"
	}
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FILTER(WHERE publish_phase='pending'),COUNT(*) FILTER(WHERE publish_phase='failed')
		FROM catalog_dataset_states`+pubWhere, pubArgs...).Scan(&out.CatalogPublishPending, &out.CatalogPublishFailed); err != nil {
		return out, err
	}
	if out.CatalogPublishFailed > 0 {
		var pubErr, pubErrAt string
		q := `SELECT publish_error,publish_error_at FROM catalog_dataset_states` + pubWhere + ` AND publish_phase='failed' ORDER BY publish_updated_at DESC,dataset_id LIMIT 1`
		if err := db.QueryRowContext(ctx, q, pubArgs...).Scan(&pubErr, &pubErrAt); err == nil {
			if pubErr != "" {
				out.CatalogPublishError = sanitizeError(errors.New(pubErr))
			}
			out.CatalogPublishErrorAt = pubErrAt
		} else if !errors.Is(err, sql.ErrNoRows) {
			return out, err
		}
	}

	unionArgs := make([]any, 0, len(args)*2)
	unionArgs = append(unionArgs, args...)
	unionArgs = append(unionArgs, args...)
	out.RecentFailures, err = readRows(ctx, db, `SELECT id,project_id,last_error,attempts,updated_at,last_error_at,archive_available,saved,extract_attempt_id,extract_failed_phase FROM (
		SELECT id,project_id,last_error,attempts,updated_at,last_error_at,archive_state='available' AS archive_available, capture_phase='saved' AND archive_state<>'deleted' AND COALESCE(entry_id,'')<>'' AS saved,extract_attempt_id,extract_failed_phase
		 FROM capture_work_messages m WHERE status='failed' AND extract_result_unknown=0`+where+`
		UNION ALL
		SELECT extract_batch_id,project_id,extract_error,extract_attempts,extract_work_phase_at,extract_error_at,archive_state='available',capture_phase='saved' AND archive_state<>'deleted' AND COALESCE(entry_id,'')<>'',extract_attempt_id,extract_failed_phase
		 FROM capture_work_messages m WHERE extract_work_phase='failed' AND status<>'failed' AND extract_result_unknown=0`+where+`
	) ORDER BY updated_at DESC,id LIMIT 20`, unionArgs, func(row rowScanner) (InboxFailure, error) {
		var f InboxFailure
		var archiveAvailable, saved bool
		err := row.Scan(&f.ID, &f.ProjectID, &f.LastError, &f.Attempts, &f.UpdatedAt, &f.LastErrorAt, &archiveAvailable, &saved, &f.ExtractAttemptID, &f.ExtractFailedPhase)
		if f.LastError != "" {
			f.LastError = sanitizeError(errors.New(f.LastError))
			f.ErrorCode, f.Summary, f.NextAction = describeInboxFailure(f.LastError)
			if archiveAvailable && isInboxDeliveryTimeout(f.LastError) || f.ExtractAttemptID != "" && (saved || archiveAvailable) {
				f.Summary += "。原文已保存在本机"
			}
		}
		return f, err
	})
	if err != nil {
		return out, err
	}
	out.FilteredCount, err = domain.ReadCaptureFilterCount(ctx, db, projectID)
	if err != nil {
		return out, err
	}
	if out.FilteredCount > 0 {
		out.RecentFiltered, err = domain.ReadCaptureFilterEvents(ctx, db, projectID, 10)
	}
	return out, err
}
