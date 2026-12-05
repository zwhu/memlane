package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"reflect"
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

var ErrWorkersStillActive = errors.New("inbox workers still active after shutdown barrier")

const maxTaskPublishRecords = 1024

type taskPublishRecord struct {
	datasetKey string
	published  bool
	recordedAt string
}

type InboxWorker struct {
	unifiedMu          sync.Mutex
	stopBarrierTimeout time.Duration
	taskNotifyMu       sync.Mutex
	taskWaiters        map[string]map[chan struct{}]struct{}
	datasetWaiters     map[string]map[chan struct{}]struct{}
	taskPublishStates  map[string]taskPublishRecord
	taskPublishOrder   []string

	cfg                    Config
	server                 *Server
	now                    func() time.Time
	sessionFlushQuantum    domain.SessionFlushQuantum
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

func (w *InboxWorker) SetSessionFlushQuantum(q domain.SessionFlushQuantum) {
	w.claimMu.Lock()
	w.sessionFlushQuantum = q
	w.claimMu.Unlock()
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

func (w *InboxWorker) runningDrain() <-chan struct{} {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.run == nil || w.run.stopping {
		return nil
	}
	select {
	case <-w.run.done:
		return nil
	default:
		return w.run.drain
	}
}

func (w *InboxWorker) IsRunning() bool {
	return w.runningDrain() != nil
}

func (w *InboxWorker) SubscribeTask(taskID, datasetID string) (<-chan struct{}, <-chan struct{}, func()) {
	ch := make(chan struct{}, 1)
	datasetKey := domain.CatalogIdentityKey(datasetID)
	w.taskNotifyMu.Lock()
	if w.taskWaiters == nil {
		w.taskWaiters = make(map[string]map[chan struct{}]struct{})
		w.datasetWaiters = make(map[string]map[chan struct{}]struct{})
	}
	if w.taskWaiters[taskID] == nil {
		w.taskWaiters[taskID] = make(map[chan struct{}]struct{})
	}
	if w.datasetWaiters[datasetKey] == nil {
		w.datasetWaiters[datasetKey] = make(map[chan struct{}]struct{})
	}
	w.taskWaiters[taskID][ch] = struct{}{}
	w.datasetWaiters[datasetKey][ch] = struct{}{}
	w.taskNotifyMu.Unlock()
	return ch, w.runningDrain(), func() {
		w.taskNotifyMu.Lock()
		defer w.taskNotifyMu.Unlock()
		delete(w.taskWaiters[taskID], ch)
		if len(w.taskWaiters[taskID]) == 0 {
			delete(w.taskWaiters, taskID)
		}
		delete(w.datasetWaiters[datasetKey], ch)
		if len(w.datasetWaiters[datasetKey]) == 0 {
			delete(w.datasetWaiters, datasetKey)
		}
	}
}

func signalWaiters(waiters map[chan struct{}]struct{}) {
	for ch := range waiters {
		select {
		case ch <- struct{}{}:
		default:
		}
	}
}

func (w *InboxWorker) signalTaskWaitersLocked(taskID string) {
	signalWaiters(w.taskWaiters[taskID])
}

func (w *InboxWorker) signalDatasetWaitersLocked(datasetKey string) {
	signalWaiters(w.datasetWaiters[datasetKey])
}

func (w *InboxWorker) recordTaskPublished(taskID, datasetID string) {
	w.recordTaskPublish(taskID, datasetID, true)
}

func (w *InboxWorker) recordTaskPublishDeferred(taskID, datasetID string) {
	w.recordTaskPublish(taskID, datasetID, false)
}

func (w *InboxWorker) recordTaskPublish(taskID, datasetID string, published bool) {
	w.taskNotifyMu.Lock()
	defer w.taskNotifyMu.Unlock()
	if w.taskPublishStates == nil {
		w.taskPublishStates = make(map[string]taskPublishRecord)
	}
	if _, exists := w.taskPublishStates[taskID]; !exists {
		if len(w.taskPublishOrder) == maxTaskPublishRecords {
			delete(w.taskPublishStates, w.taskPublishOrder[0])
			w.taskPublishOrder = slices.Delete(w.taskPublishOrder, 0, 1)
		}
		w.taskPublishOrder = append(w.taskPublishOrder, taskID)
	}
	w.taskPublishStates[taskID] = taskPublishRecord{domain.CatalogIdentityKey(datasetID), published, domain.NowUTCMicro()}
	w.signalTaskWaitersLocked(taskID)
}

func (w *InboxWorker) recordTaskStateChanged(taskID string) {
	w.taskNotifyMu.Lock()
	defer w.taskNotifyMu.Unlock()
	if _, exists := w.taskPublishStates[taskID]; exists {
		delete(w.taskPublishStates, taskID)
		i := slices.Index(w.taskPublishOrder, taskID)
		w.taskPublishOrder = slices.Delete(w.taskPublishOrder, i, i+1)
	}
	w.signalTaskWaitersLocked(taskID)
}

func (w *InboxWorker) recordDatasetPublished(datasetID, snapshotStartedAt string) {
	key := domain.CatalogIdentityKey(datasetID)
	w.taskNotifyMu.Lock()
	defer w.taskNotifyMu.Unlock()
	for id, record := range w.taskPublishStates {
		if record.datasetKey == key && !record.published && record.recordedAt <= snapshotStartedAt {
			record.published = true
			w.taskPublishStates[id] = record
			w.signalTaskWaitersLocked(id)
		}
	}
	w.signalDatasetWaitersLocked(key)
}

func (w *InboxWorker) taskPublicationState(taskID string) (published, known bool) {
	w.taskNotifyMu.Lock()
	defer w.taskNotifyMu.Unlock()
	record, known := w.taskPublishStates[taskID]
	return record.published, known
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

	if w.cfg.Unified == nil {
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

func isExplicitRememberPayload(payloadJSON string) bool {
	var payload struct {
		Origin string `json:"capture_origin"`
	}
	return json.Unmarshal([]byte(payloadJSON), &payload) == nil && payload.Origin == domain.RememberCaptureOrigin
}

func classifyFastIngestInboxItem(item domain.CaptureInboxItem, allowDeferredQA bool) (fast bool, decodeErr error) {
	var payload inboxPayload
	if err := decodeJSONWithNumbers([]byte(item.PayloadJSON), &payload); err != nil {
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
	return allowDeferredQA && item.Kind == string(engine.IngestKindCaptureQA) && item.SessionID != "" &&
		payload.EngineUserID == "" && !isExplicitRememberPayload(item.PayloadJSON), nil
}

func isFastIngestInboxItem(item domain.CaptureInboxItem, allowDeferredQA bool) bool {
	fast, err := classifyFastIngestInboxItem(item, allowDeferredQA)
	return err == nil && fast
}

func (w *InboxWorker) sessionHasInFlightInbox(ctx context.Context, datasetID, sessionID string) (bool, error) {
	return w.cfg.Store.SessionHasInFlightInbox(ctx, datasetID, sessionID)
}

func (w *InboxWorker) sessionNeedsConsolidation(ctx context.Context, datasetID, sessionID, agentID string) (bool, error) {
	return w.cfg.Store.SessionNeedsConsolidation(ctx, datasetID, sessionID, agentID)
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
var errSessionExtractionBackoff = errors.New("session extraction retry scheduled")
var errExtractionSkippedNoEntries = errors.New("extraction skipped: no entries")
var errTraceArchivedBeforeDispatch = errors.New("capture trace archived before dispatch")

var errArchiveDeliveryUnconfirmed = errors.New("capture delivery result unconfirmed")

func authorizeArchivedExtraction(ctx context.Context, store *domain.Store, job domain.SessionFlushJob) error {
	actors, err := store.ArchivedExtractionActors(ctx, job.ID, job.AttemptID)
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
		req.SessionWorkID = job.ProjectID + "/" + job.ID
		req.PreviousSessionAttemptID = job.PreviousAttemptID

		if job.TriggerReason == "retry" {
			req.SessionRetryID = job.QueuedAt
		}
		req.AuthorizeSessionWork = func(check context.Context) error {
			return store.CheckSessionExtractionWork(check, job)
		}
		req.AuthorizeSessionResult = func(check context.Context) error {
			return store.CheckSessionExtractionResult(check, job)
		}
		req.GuardSessionPublication = func(check context.Context, publish func() error) error {
			return store.WithSessionPublicationAuthorization(check, job, publish)
		}
		req.AuthorizeWork = req.AuthorizeSessionWork
		req.AuthorizeResult = req.AuthorizeSessionResult
		req.GuardPublication = req.GuardSessionPublication
	} else {
		if req.Mode == engine.ExtractModeDocuments {
			docIDs := slices.Clone(req.DocIDs)
			if err := store.CheckDocumentExtractionWork(ctx, job, docIDs); err != nil {
				return engine.ExtractResult{}, extractionBeforeRequest(err)
			}
			req.AuthorizeWork = func(check context.Context) error {
				return store.CheckDocumentExtractionWork(check, job, docIDs)
			}
			req.AuthorizeResult = req.AuthorizeWork
			req.GuardPublication = func(check context.Context, publish func() error) error {
				return store.WithDocumentPublicationAuthorization(check, job, docIDs, publish)
			}
		}
		if err := store.BeginSessionExtractionRequest(ctx, job); err != nil {
			if errors.Is(err, domain.ErrToolGraphExtractionSkipped) {
				return engine.ExtractResult{}, errExtractionSkippedNoEntries
			}
			return engine.ExtractResult{}, extractionBeforeRequest(err)
		}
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
	if dispatched.Load() && err != nil && !isPreDispatchError(err) {
		var failure *engine.EngineError
		transportUnavailable := errors.As(err, &failure) && failure.StatusCode == 0 && failure.Code == "unavailable"
		lostModelResult := result.ModelCalls > 0 && result.Failure != nil && result.Failure.Code == "model_unavailable"
		if transportUnavailable || lostModelResult {
			err = errors.Join(errExtractionResultUnconfirmed, err)
		}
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
		return items, len(result.TouchedDocIDs) > 0, nil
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
	if req.Mode == engine.ExtractModeSessions {
		var deferred bool
		var deferErr error
		state, message, deferred, deferErr = settleSessionExtractionRetry(finish, store, job, time.Now(), state, message, result, covered, err)
		if deferErr != nil {
			return nil, false, errors.Join(err, deferErr)
		}
		if deferred {
			return nil, false, errSessionExtractionBackoff
		}
		if code, _ := sessionExtractionRetryClass(err); state == "failed" && code != "" {
			err = &engine.EngineError{Code: code}
		}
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
	return w.cfg.Store.FailPendingUnsupportedToolGraph(ctx)
}

func (w *InboxWorker) ProcessOnce(ctx context.Context) (bool, error) {
	if w.cfg.Unified != nil {
		return w.processUnifiedOnce(ctx)
	}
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
		job, flushErr := w.cfg.Store.ClaimNextSessionFlushInDatasetsWithQuantum(ctx, flushPreferred, now, w.sessionFlushQuantum)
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

	job, flushErr := w.cfg.Store.ClaimNextSessionFlushExcludingDatasetsWithQuantum(ctx, flushExcluded, now, w.sessionFlushQuantum)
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
	return w.cfg.Store.IsManagedProjectDataset(ctx, datasetID)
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
	return w.cfg.Store.HasClaimableRegularWork(ctx, now)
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
		Scope:                   engine.Scope{DatasetID: datasetID},
		DocIDs:                  nil,
		ExpectedModelDigest:     model,
		OutputLanguage:          w.cfg.OutputLanguage,
		Mode:                    engine.ExtractModeConflictReview,
		AutomaticConflictReview: true,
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
	started := domain.NowUTCMicro()
	err := w.syncDatasetCatalog(ctx, st.DatasetID)
	if err == nil {
		w.recordDatasetPublished(st.DatasetID, started)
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
		if decodeJSONWithNumbers([]byte(item.PayloadJSON), &primary) == nil &&
			(primary.ExtractMode == "" || primary.ExtractMode == captureExtractDefault) {
			explicit := isExplicitRememberPayload(item.PayloadJSON)
			if siblings, claimErr := w.cfg.Store.ClaimPendingSessionQAItems(ctx, item, maxDirectSessionQABatch-1); claimErr == nil && len(siblings) > 0 {
				var matching []domain.CaptureInboxItem
				for _, sib := range siblings {
					var p inboxPayload
					if sib.AgentID == item.AgentID && isExplicitRememberPayload(sib.PayloadJSON) == explicit &&
						decodeJSONWithNumbers([]byte(sib.PayloadJSON), &p) == nil &&
						(p.ExtractMode == "" || p.ExtractMode == captureExtractDefault) &&
						p.EngineUserID == primary.EngineUserID {
						matching = append(matching, sib)
					} else {
						requeueCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
						if _, err := w.cfg.Store.RequeueInboxItemAttemptWithStatus(requeueCtx, sib); err == nil {
							w.recordTaskStateChanged(sib.ID)
						}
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
		w.recordTaskStateChanged(item.ID)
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
		w.recordTaskPublishDeferred(item.ID, item.DatasetID)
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
		err := w.cfg.Store.DeferToolGraphBlockedInboxItem(finish, item.ID)
		if err == nil {
			w.recordTaskStateChanged(item.ID)
		}
		return false, err
	}
	if errors.Is(err, errSessionExtractionBackoff) {
		w.recordTaskStateChanged(item.ID)
		return true, nil
	}
	if errors.Is(err, errExtractionPausedModelUnverified) || (errors.Is(err, context.Canceled) && w.isStopping()) {
		if requeueErr := w.cfg.Store.RequeueInboxItem(finish, item.ID); requeueErr != nil {
			return true, requeueErr
		}
		w.recordTaskStateChanged(item.ID)
		log.Printf("gateway inbox finish item=%s lane=%s kind=%s dataset=%s session=%s status=requeued elapsed_ms=%d",
			item.ID, lane, item.Kind, item.DatasetID, item.SessionID, time.Since(started).Milliseconds())
		return false, nil
	}
	archivedBeforeDispatch := errors.Is(err, errTraceArchivedBeforeDispatch)
	if err != nil && !archivedBeforeDispatch {
		sanitized := sanitizeError(err)
		if errors.Is(err, engine.ErrUnsupportedCapability) {
			sanitized = "unsupported_capability"
		}
		if persistErr := w.cfg.Store.MarkInboxFailed(finish, item.ID, sanitized); persistErr != nil {
			return true, errors.Join(err, persistErr)
		}
		w.recordTaskStateChanged(item.ID)
		log.Printf("gateway inbox finish item=%s lane=%s kind=%s dataset=%s session=%s status=failed elapsed_ms=%d err=%s",
			item.ID, lane, item.Kind, item.DatasetID, item.SessionID, time.Since(started).Milliseconds(), sanitized)
		if w.hasQueuedSessionFlushes() {
			w.Notify()
		}
		return true, nil
	}
	if !archivedBeforeDispatch {
		if err := w.cfg.Store.MarkInboxSucceeded(finish, item.ID); err != nil {
			return true, err
		}
		w.recordTaskPublished(item.ID, item.DatasetID)
	} else {
		w.recordTaskStateChanged(item.ID)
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
			if err := w.cfg.Store.RequeueInboxItem(finish, it.ID); err != nil {
				combined = errors.Join(combined, err)
			} else {
				w.recordTaskStateChanged(it.ID)
			}
		}
		return combined != nil, combined
	}
	deferBlocked := func(items []domain.CaptureInboxItem) (bool, error) {
		finish, cancel := newFinish()
		defer cancel()
		var combined error
		for _, it := range items {
			if err := w.cfg.Store.DeferToolGraphBlockedInboxItem(finish, it.ID); err != nil {
				combined = errors.Join(combined, err)
			} else {
				w.recordTaskStateChanged(it.ID)
			}
		}
		return false, combined
	}
	markFailedOne := func(id, reason string) {
		finish, cancel := newFinish()
		defer cancel()
		if err := w.cfg.Store.MarkInboxFailed(finish, id, reason); err == nil {
			w.recordTaskStateChanged(id)
		}
	}

	ingested := make([]domain.CaptureInboxItem, 0, len(batch))
	for i, it := range batch {
		var payload inboxPayload
		if err := decodeJSONWithNumbers([]byte(it.PayloadJSON), &payload); err != nil {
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
			} else {
				w.recordTaskStateChanged(it.ID)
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
			if err := w.cfg.Store.MarkInboxFailed(finish, it.ID, sanitizeError(err)); err != nil {
				combined = errors.Join(combined, err)
			} else {
				w.recordTaskStateChanged(it.ID)
			}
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
	if errors.Is(err, errExtractionResultUnconfirmed) || errors.Is(err, errSessionExtractionBackoff) {
		for _, it := range ingested {
			w.recordTaskStateChanged(it.ID)
		}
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
			if err := w.cfg.Store.MarkInboxFailed(finish, it.ID, errText); err != nil {
				combined = errors.Join(combined, err)
			} else {
				w.recordTaskStateChanged(it.ID)
			}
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
		w.recordTaskPublishDeferred(head.ID, head.DatasetID)
		for _, it := range ingested[1:] {
			if markErr := w.cfg.Store.MarkInboxSucceeded(finish, it.ID); markErr != nil {
				return true, markErr
			}
			w.recordTaskPublishDeferred(it.ID, it.DatasetID)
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
		w.recordTaskPublished(it.ID, it.DatasetID)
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
	result, message, deferred, deferErr := settleSessionExtractionRetry(finish, w.cfg.Store, job, w.clock(), result, message, extracted, covered, err)
	if deferErr != nil || deferred {
		return true, deferErr
	}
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

func settleSessionExtractionRetry(ctx context.Context, store *domain.Store, job domain.SessionFlushJob, now time.Time, state, message string,
	result engine.ExtractResult, covered []string, err error) (string, string, bool, error) {
	if state != "failed" || len(covered) > 0 || isRetryableEnginePause(err) {
		return state, message, false, nil
	}
	code, transient := sessionExtractionRetryClass(err)
	if code == "" {
		return state, message, false, nil
	}
	if !transient {
		return "failed", code, false, nil
	}
	deferred, persistErr := store.DeferTransientSessionExtraction(ctx, job, now, code, result.PipelineRunID)
	return "failed", code, deferred, persistErr
}

// sessionExtractionRetryClass is used after the unknown-result check.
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

func extractionCompletion(result engine.ExtractResult, err error, covered []string) (state, message string) {
	switch {
	case err == nil && result.OK:
		return "succeeded", ""
	case errors.Is(err, errExtractionNotStarted):
		return "queued", ""
	case err != nil && (extractionTransportUnconfirmed(err) || len(covered) > 0):
		return "unknown", sanitizeError(err)
	case isPreDispatchCancellation(err):
		return "queued", ""
	case errors.Is(err, errExtractionPausedModelUnverified) || isRetryableEnginePause(err):
		return "queued", sanitizeError(err)
	case err != nil:
		return "failed", sessionExtractionFailureDetails(result, err)
	case len(covered) > 0:
		return "unknown", "engine coverage unconfirmed"
	default:
		return "failed", "engine did not complete extraction"
	}
}

func sessionExtractionFailureDetails(result engine.ExtractResult, err error) string {
	message := sanitizeError(err)
	detail := result.Failure
	if detail == nil || detail.Group <= 0 {
		return message
	}
	location := fmt.Sprintf("group %d", detail.Group)
	if detail.Field != "" {
		location += " " + detail.Field
	}
	if detail.SourcePosition > 0 {
		location += fmt.Sprintf(" source %d", detail.SourcePosition)
	}
	if detail.OtherPosition > 0 {
		location += fmt.Sprintf(" matched source %d", detail.OtherPosition)
	}
	return sanitizeError(fmt.Errorf("%s %s (%d pending, %d reused, %d model calls): %s",
		location, detail.Code, result.PendingGroups, result.ReusedGroups, result.ModelCalls, message))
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
	var replayCandidate bool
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
		replayCandidate = rErr == nil && receipt.Status == "pending" && receipt.EntryID == "" &&
			receipt.DatasetID == item.DatasetID && receipt.SessionID == item.SessionID &&
			receipt.MessageID == item.MessageID && receipt.EntryType == item.Kind
	}
	if item.Kind == string(engine.IngestKindDocument) && item.AgentID != "" &&
		(payload.ExtractMode == "" || payload.ExtractMode == captureExtractDefault) {
		acl, err := w.cfg.Store.EvaluateProjectACL(ctx, item.ProjectID, item.AgentID)
		if err != nil {
			return "", err
		}
		if acl.Access != domain.AccessMaintain {
			return "", domain.ErrForbidden
		}
	}
	if item.Kind == string(engine.IngestKindCaptureQA) || item.Kind == string(engine.IngestKindCaptureTrace) {
		archivedTrace, err := w.cfg.Store.AuthorizeOrArchiveClaimedCapture(ctx, item)
		if err != nil {
			return "", err
		}
		if archivedTrace {
			// The archive holds the original payload and no engine document was created.
			return "", nil
		}
		acl, err := w.cfg.Store.EvaluateProjectACL(ctx, item.ProjectID, item.AgentID)
		if err != nil {
			return "", err
		}
		archived, manual, err := w.cfg.Store.ArchiveDeliveryFlags(ctx, item.ID)
		if err != nil {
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
	if replayCandidate && item.Kind == string(engine.IngestKindCaptureTrace) && item.Status == "processing" &&
		item.Attempts > 1 && len(payload.SourceMeta.NodeSet) > 0 {
		persisted, err := w.cfg.Store.GetInboxItem(ctx, item.ID)
		if err != nil {
			return "", fmt.Errorf("verify trace replay claim: %w", err)
		}
		// This capability is minted only for a persisted retry. Native must
		// independently prove a matching pre-upgrade UUIDv4 write.
		_, stampErr := time.Parse(time.RFC3339Nano, persisted.CreatedAt)
		if persisted == item && stampErr == nil {
			var original inboxPayload
			if err := decodeJSONWithNumbers([]byte(persisted.PayloadJSON), &original); err != nil {
				return "", fmt.Errorf("verify trace replay payload: %w", err)
			}
			originalKey := original.IdempotencyKey
			if originalKey == "" {
				originalKey = persisted.CaptureKey
			}
			ctx = legacyTraceReplayContext{Context: ctx, item: persisted, request: engine.IngestRequest{
				Scope: engine.Scope{DatasetID: persisted.DatasetID, UserID: original.EngineUserID},
				Kind:  engine.IngestKindCaptureTrace, IdempotencyKey: originalKey, Content: original.Content, SourceMeta: original.SourceMeta,
			}}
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

// legacyTraceReplayContext is an in-process capability bound to the original
// persisted inbox request. HTTP payloads cannot attach it to an ingest.
type legacyTraceReplayContext struct {
	context.Context
	item    domain.CaptureInboxItem
	request engine.IngestRequest
}

func (c legacyTraceReplayContext) LegacyTraceReplay(req engine.IngestRequest, session string) (createdAt string, ok bool) {
	return c.item.CreatedAt, session == c.item.SessionID && reflect.DeepEqual(req, c.request)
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
	if err := decodeJSONWithNumbers([]byte(item.PayloadJSON), &payload); err != nil {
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
	isTrace := item.Kind == string(engine.IngestKindCaptureTrace)
	isTraceOnly := isTrace && mode == captureExtractDefault
	skipToolGraph := false
	if mode == captureExtractToolGraph {
		allowed, err := w.cfg.Store.InboxToolGraphExtractionAllowed(ctx, item)
		if err != nil {
			return 0, err
		}
		skipToolGraph = !allowed
		if skipToolGraph && isTrace {
			archived, err := w.cfg.Store.ArchiveDisabledClaimedTrace(ctx, item)
			if err != nil {
				return 0, err
			}
			if archived {
				return 0, errTraceArchivedBeforeDispatch
			}
		}
		if skipToolGraph && item.Kind != string(engine.IngestKindDocument) {
			return 0, w.cfg.Store.SkipInboxToolGraphExtraction(ctx, item)
		}
		if allowed && !supportsToolGraphExtraction(w.cfg.Engine) {
			return 0, engine.ErrUnsupportedCapability
		}
	}
	scope := engine.Scope{DatasetID: item.DatasetID, UserID: payload.EngineUserID}
	docID, err := w.ingestInboxItem(ctx, item, payload, fastLane)
	if err == nil && docID == "" && isTrace {
		current, lookupErr := w.cfg.Store.GetInboxItem(ctx, item.ID)
		if lookupErr != nil {
			return 0, lookupErr
		}
		if current.Status == "succeeded" {
			return 0, errTraceArchivedBeforeDispatch
		}
	}
	if err != nil || docID == "" {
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
		item.SessionID != "" && payload.EngineUserID == "" && !isExplicitRememberPayload(item.PayloadJSON) {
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
	if w.server != nil && w.server.startupModelError() != "" {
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

type interruptedSessionExtractionReader interface {
	CanResumeInterruptedSessionExtraction(context.Context, engine.ExtractRequest) (bool, error)
}

func (w *InboxWorker) confirmInterruptedSessionExtractions(ctx context.Context, items []domain.UnknownExtraction) (map[string]bool, []string, error) {
	reader, ok := w.cfg.Engine.(interruptedSessionExtractionReader)
	if !ok {
		return nil, nil, nil
	}
	byAttempt := make(map[string][]domain.UnknownExtraction)
	var order []string
	for _, item := range items {
		if _, exists := byAttempt[item.AttemptID]; !exists {
			order = append(order, item.AttemptID)
		}
		byAttempt[item.AttemptID] = append(byAttempt[item.AttemptID], item)
	}
	confirmed := make(map[string]bool)
	var batchIDs []string
	var combined error
	for _, attempt := range order {
		members := byAttempt[attempt]
		head := members[0]
		req := engine.ExtractRequest{
			Mode: engine.ExtractModeSessions, Scope: engine.Scope{DatasetID: head.DatasetID},
			AttemptID: attempt, SessionWorkID: head.ProjectID + "/" + head.BatchID, SessionIDs: []string{head.SessionID},
		}
		rows := make([]int64, 0, len(members))
		for _, item := range members {
			if item.EntryID != "" {
				req.ExpectedEntryIDs = append(req.ExpectedEntryIDs, item.EntryID)
			}
			if item.Target == "message" && item.Kind == string(engine.IngestKindCaptureQA) {
				req.Scope.UserID = item.UserID
			}
			rows = append(rows, item.RowID)
		}
		proven, err := reader.CanResumeInterruptedSessionExtraction(ctx, req)
		if err != nil {
			combined = errors.Join(combined, fmt.Errorf("%w: %w", errRetryEngine, err))
			continue
		}
		if !proven {
			continue
		}
		if err := w.cfg.Store.ConfirmInterruptedSessionExtraction(ctx, head, rows); err != nil {
			combined = errors.Join(combined, err)
			continue
		}
		confirmed[attempt] = true
		batchIDs = append(batchIDs, head.BatchID)
	}
	return confirmed, batchIDs, combined
}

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
	interrupted, confirmed, resultErr := w.confirmInterruptedSessionExtractions(ctx, items)
	for _, item := range items {
		if interrupted[item.AttemptID] {
			continue
		}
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
	ids := checked
	for _, id := range retried {
		if !slices.Contains(checked, id) {
			ids = append(ids, id)
		}
	}
	return ids, errors.Join(checkErr, retryErr)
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
		started := domain.NowUTCMicro()
		if err := w.syncDatasetCatalog(ctx, st.DatasetID); err != nil {
			_ = w.cfg.Store.FinishCatalogPublishAttempt(ctx, st.DatasetID, st.ProjectID, "failed", sanitizeError(err), catalogAttemptFromError(err))
			publishRetryErr = errors.Join(publishRetryErr, fmt.Errorf("%w: %w", errRetryEngine, err))
			continue
		}
		w.recordDatasetPublished(st.DatasetID, started)
		retried = append(retried, "catalog:"+st.DatasetID)
	}

	ids, flushIDs, err := w.cfg.Store.RetryableInboxWork(ctx, projectID)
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
		w.recordTaskStateChanged(id)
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

func (w *InboxWorker) Summary(ctx context.Context, projectID string) (InboxSummary, error) {
	if store := w.cfg.Unified; store != nil {
		counts, err := store.ReadInboxWorkSnapshot(ctx, projectID)
		if err != nil {
			return InboxSummary{}, err
		}
		failures, err := store.ReadInboxFailures(ctx, projectID)
		if err != nil {
			return InboxSummary{}, err
		}
		out := InboxSummary{
			Pending: counts.Pending, Processing: counts.Processing, Succeeded: counts.Succeeded, Failed: counts.Failed,
			ExtractionUnconfirmed: counts.Unconfirmed, ExtractionChecked: counts.Checked, ExtractionCheckedArchived: counts.CheckedArchived,
			RecentFailures: inboxFailureViews(failures),
			Work: &InboxWorkCounts{CapturePending: counts.CapturePending, CaptureProcessing: counts.CaptureProcessing,
				ExtractionPending: counts.ExtractionPending, ExtractionUnknown: counts.Unconfirmed, ExtractionBatches: counts.ExtractionBatches,
				ExtractionRecords: counts.ExtractionRecords, ExtractionUnbatched: counts.ExtractionUnbatched},
		}
		w.mu.Lock()
		run := w.run
		w.mu.Unlock()
		if run != nil {
			select {
			case <-run.done:
			default:
				out.Running = true
			}
		}
		out.FilteredCount, err = store.CountCaptureFilterEvents(ctx, projectID)
		if err == nil && out.FilteredCount > 0 {
			out.RecentFiltered, err = store.ListCaptureFilterEvents(ctx, projectID, 10)
		}
		return out, err
	}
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
	counts, err := domain.ReadInboxWorkSnapshot(ctx, db, projectID)
	if err != nil {
		return out, err
	}
	out.Pending = counts.Pending + counts.FlushPending
	out.Processing = counts.Processing + counts.FlushProcessing
	out.Succeeded = counts.Succeeded
	out.Failed = counts.Failed + counts.FlushFailed
	out.ExtractionUnconfirmed = counts.Unconfirmed
	out.ExtractionChecked = counts.Checked
	out.ExtractionCheckedArchived = counts.CheckedArchived
	out.Work = &InboxWorkCounts{
		CapturePending: counts.CapturePending, CaptureProcessing: counts.CaptureProcessing,
		ExtractionPending: counts.ExtractionPending, ExtractionUnknown: counts.Unconfirmed,
		ExtractionBatches: counts.ExtractionBatches, ExtractionRecords: counts.ExtractionRecords,
		ExtractionUnbatched: counts.ExtractionUnbatched,
	}

	pub, err := domain.ReadInboxCatalogPublication(ctx, db, projectID)
	if err != nil {
		return out, err
	}
	out.CatalogPublishPending, out.CatalogPublishFailed = pub.Pending, pub.Failed
	if pub.Error != "" {
		out.CatalogPublishError = sanitizeError(errors.New(pub.Error))
	}
	out.CatalogPublishErrorAt = pub.ErrorAt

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

func (w *InboxWorker) processUnifiedOnce(ctx context.Context) (bool, error) {
	if !w.unifiedMu.TryLock() {
		return false, nil
	}
	defer w.unifiedMu.Unlock()
	store := w.cfg.Unified
	work, err := store.NextGatewayWork(ctx)
	if err != nil || len(work) == 0 {
		return false, err
	}
	item := work[0]
	scope := engine.Scope{DatasetID: item.DatasetID, UserID: item.EngineUserID}
	if item.CapturePhase == "pending" {
		var payload inboxPayload
		if err := json.Unmarshal([]byte(item.PayloadJSON), &payload); err != nil {
			return true, errors.Join(err, store.FailGatewayDelivery(ctx, item))
		}
		acl, _, err := store.GatewayAccess(ctx, item.ProjectID, item.DatasetID, item.AgentID)
		if err == nil && (acl.Access != domain.AccessMaintain || item.Automatic && !acl.CanCapture) {
			err = domain.ErrForbidden
		}
		if errors.Is(err, domain.ErrForbidden) {
			return true, store.FailGatewayDelivery(ctx, item)
		}
		if err != nil {
			return false, err
		}
		result, err := w.cfg.Engine.Ingest(ctx, engine.IngestRequest{Scope: scope, Kind: engine.IngestKind(item.Kind),
			IdempotencyKey: item.NativeIdempotencyKey, Content: payload.Content, SourceMeta: payload.SourceMeta})
		if errors.Is(err, engine.ErrInvalidArgument) || errors.Is(err, engine.ErrConflict) {
			return true, errors.Join(err, store.FailGatewayDelivery(ctx, item))
		}
		if err != nil {
			return false, err
		}
		if item.Kind == string(engine.IngestKindDocument) {
			return true, store.FinishGatewayDelivery(ctx, item, result.DocumentID, result.ContentHash)
		}
		return true, nil
	}
	if w.server.startupModelError() != "" {
		return false, nil
	}
	attempt := uuid.NewString()
	lease, err := store.ClaimGatewayExtraction(ctx, work, attempt)
	if errors.Is(err, domain.ErrForbidden) {
		return true, store.SettleGatewayExtraction(ctx, work, "", "failed_permanent", "forbidden")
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
	req.OnDispatched = func() error { return store.AdvanceGatewayExtraction(ctx, attempt, "dispatched") }
	req.OnEnginePhase = func(phase string) error { return store.AdvanceGatewayExtraction(ctx, attempt, phase) }
	result, err := w.cfg.Engine.Extract(ctx, req)
	if err == nil && !result.OK {
		err = engine.ErrUnavailable
	}
	finish, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	phase, code := unifiedExtractionOutcome(ctx, result, err)
	persistErr := store.SettleGatewayExtraction(finish, work, attempt, phase, code)
	return true, errors.Join(err, persistErr)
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
	case ctx.Err() != nil || extractionTransportUnconfirmed(err) || errors.Is(err, context.Canceled):
		return "unknown", "result_unconfirmed"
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
