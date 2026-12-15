package gateway

import (
	"cmp"
	"context"
	"crypto/rand"
	"errors"
	"log"
	"maps"
	"net"
	"net/http"
	"net/url"
	"path"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/zwhu/memlane/core/domain"
	"github.com/zwhu/memlane/core/engine"
	"github.com/zwhu/memlane/core/gateway/agentauth"
	"github.com/zwhu/memlane/core/wire"
	"github.com/zwhu/memlane/kit/agents"
)

type Config struct {
	Store                   *domain.Store
	Engine                  engine.MemoryEngine
	Models                  engine.ModelController
	CompletionHandler       http.Handler
	MCPHandler              http.Handler
	ProfilesHandler         http.Handler
	ManagementToken         string
	AgentTokens             map[string]string
	OutputLanguage          string
	MaxBodyBytes            int64
	SearchTimeout           time.Duration
	InboxWorkers            int
	InboxPollInterval       time.Duration
	InboxMaxPendingItems    int
	InboxMaxPendingBytes    int64
	InboxPruneInterval      int
	InboxPruneRetention     time.Duration
	SessionExtractIdle      time.Duration
	SessionExtractFallback  time.Duration
	SessionExtractBatchSize int
	DatasetExtractCooldown  time.Duration
	DiscoveryOptions        agents.DiscoveryOptions
	GatewayURL              string
	DiscoverHostWorkspaces  bool
	HookBinaryPath          string
	HookBinaryPathFn        func(hostKind, profileDir string) string
	DaemonStatus            func(context.Context) map[string]any
	CursorSecret            []byte
	ProbeRuntime            map[string]any
	InProcessBridge         bool
	BridgeEndpoint          string
	BridgeTokenFile         string
}

type Server struct {
	anchors anchorChecker

	store        *domain.Store
	cfg          Config
	handler      http.Handler
	inbox        *InboxWorker
	cursors      cursorCodec
	auth         *agentauth.Authenticator
	secrets      agentauth.SecretFileCache
	searches     userSearchHistory
	prompts      pendingPromptStore
	firstRecall  firstRecallStore
	adoption     anchorAdoptionTracker
	turnReads    turnReadTracker
	docReads     docReadsManager
	since        time.Time
	mu           sync.Mutex
	listener     *loopback
	registryMu   sync.Mutex
	generationMu sync.Mutex
	commonMu     sync.Mutex

	hookErrorsMu   sync.Mutex
	lastHookErrors map[string]agentHookErrorSlots

	workspaceHistory workspaceHistoryFlights

	validationMu      sync.Mutex
	activeValidations map[string]*activeValidation
	validationClosing bool

	startupModelMu        sync.Mutex
	startupModelErr       string
	activeDigestMu        sync.Mutex
	activeDigestProfileID string
	activeDigestRevision  int
	activeDigestValue     string

	monitorHistory runtimeMonitorHistory
	events         *eventBus

	historyImportMu      sync.Mutex
	historyImportStateMu sync.Mutex
	activeHistoryRun     *wire.HistoryImportRunSummary
	historyBgMu          sync.Mutex
	historyBgStopping    bool
	historyBgCtx         context.Context
	historyBgCancel      context.CancelFunc
	historyBgWG          sync.WaitGroup
	historyBgActive      atomic.Int32

	traceBackfillMu             sync.Mutex
	traceBackfillDone           atomic.Bool
	localTranscriptBackfillMu   sync.Mutex
	localTranscriptBackfillDone atomic.Bool
	recallTrackingStartedMu     sync.Mutex
	recallTrackingStartedAt     string
}

// agentHookErrorRecord holds only identifiers and fixed reason codes.
type agentHookErrorRecord struct {
	At                                   float64
	Script, ErrorType, Reason, ProjectID string
}

type agentHookErrorSlots struct {
	capture *agentHookErrorRecord
	recall  *agentHookErrorRecord
}

func (s *Server) recordHookError(agentID, script, errorType, reason, projectID string) {
	s.hookErrorsMu.Lock()
	defer s.hookErrorsMu.Unlock()
	if s.lastHookErrors == nil {
		s.lastHookErrors = make(map[string]agentHookErrorSlots)
	}
	record := &agentHookErrorRecord{
		At:     float64(time.Now().UnixMicro()) / 1e6,
		Script: script, ErrorType: errorType, Reason: reason, ProjectID: projectID,
	}
	slots := s.lastHookErrors[agentID]
	if errorType == "dataset_read_denied" {
		slots.recall = record
	} else {
		slots.capture = record
	}
	s.lastHookErrors[agentID] = slots
}

func (s *Server) getHookErrors(agentID string) agentHookErrorSlots {
	s.hookErrorsMu.Lock()
	defer s.hookErrorsMu.Unlock()
	return s.lastHookErrors[agentID]
}

func (s *Server) clearHookErrorForAgent(agentID string) {
	s.hookErrorsMu.Lock()
	defer s.hookErrorsMu.Unlock()
	delete(s.lastHookErrors, agentID)
}

func (s *Server) clearHookErrorIfSame(agentID string, target *agentHookErrorRecord) {
	if target == nil {
		return
	}
	s.hookErrorsMu.Lock()
	defer s.hookErrorsMu.Unlock()
	slots := s.lastHookErrors[agentID]
	if slots.capture == target {
		slots.capture = nil
	}
	if slots.recall == target {
		slots.recall = nil
	}
	s.saveHookErrorSlotsLocked(agentID, slots)
}

func (s *Server) saveHookErrorSlotsLocked(agentID string, slots agentHookErrorSlots) {
	if slots.capture == nil && slots.recall == nil {
		delete(s.lastHookErrors, agentID)
	} else {
		s.lastHookErrors[agentID] = slots
	}
}

func (slots *agentHookErrorSlots) clearProject(projectID string) {
	if slots.capture != nil && slots.capture.ProjectID == projectID {
		slots.capture = nil
	}
	if slots.recall != nil && slots.recall.ProjectID == projectID {
		slots.recall = nil
	}
}

func (s *Server) clearHookErrorForProjectAgent(projectID, agentID string) {
	s.hookErrorsMu.Lock()
	defer s.hookErrorsMu.Unlock()
	slots := s.lastHookErrors[agentID]
	slots.clearProject(projectID)
	s.saveHookErrorSlotsLocked(agentID, slots)
}

func (s *Server) clearHookErrorsForProject(projectID string) {
	s.hookErrorsMu.Lock()
	defer s.hookErrorsMu.Unlock()
	for agentID, slots := range s.lastHookErrors {
		slots.clearProject(projectID)
		s.saveHookErrorSlotsLocked(agentID, slots)
	}
}

type loopback struct {
	http       *http.Server
	stopMu     sync.Mutex
	cancel     context.CancelFunc
	done       chan struct{}
	anchorDone chan struct{}
	err        error
}

func NewServer(cfg Config) (*Server, error) {
	store := cfg.Store
	cfg.Store = nil
	if store == nil || cfg.Engine == nil || len(cfg.ManagementToken) < 24 {
		return nil, errors.New("store, engine and management token of at least 24 bytes required")
	}
	if cfg.MaxBodyBytes < 0 || cfg.SearchTimeout < 0 || cfg.InboxWorkers < 0 || cfg.InboxPollInterval < 0 ||
		cfg.InboxMaxPendingItems < 0 || cfg.InboxMaxPendingBytes < 0 || cfg.InboxPruneInterval < 0 || cfg.InboxPruneRetention < 0 ||
		cfg.SessionExtractIdle < 0 || cfg.SessionExtractFallback < 0 || cfg.SessionExtractBatchSize < 0 || cfg.DatasetExtractCooldown < 0 {
		return nil, errors.New("gateway limits must be positive")
	}
	cfg.MaxBodyBytes = cmp.Or(cfg.MaxBodyBytes, 4<<20)
	cfg.SearchTimeout = cmp.Or(cfg.SearchTimeout, 15*time.Second)
	cfg.InboxWorkers = cmp.Or(cfg.InboxWorkers, 2)
	cfg.InboxPollInterval = cmp.Or(cfg.InboxPollInterval, 2*time.Second)
	cfg.InboxMaxPendingItems = cmp.Or(cfg.InboxMaxPendingItems, 10000)
	cfg.InboxMaxPendingBytes = cmp.Or(cfg.InboxMaxPendingBytes, 256<<20)
	cfg.InboxPruneInterval = cmp.Or(cfg.InboxPruneInterval, 64)
	cfg.InboxPruneRetention = cmp.Or(cfg.InboxPruneRetention, 24*time.Hour)
	cfg.OutputLanguage = cmp.Or(cfg.OutputLanguage, "zh-CN")
	if cfg.Models == nil {
		cfg.Models, _ = engine.AsModelController(cfg.Engine)
	}
	secret := slices.Clone(cfg.CursorSecret)
	if len(secret) == 0 {
		secret = make([]byte, 32)
		if _, err := rand.Read(secret); err != nil {
			return nil, err
		}
	}
	cfg.CursorSecret = nil
	cfg.AgentTokens = maps.Clone(cfg.AgentTokens)
	cfg.ProbeRuntime = maps.Clone(cfg.ProbeRuntime)
	cfg.DiscoveryOptions.Kinds = slices.Clone(cfg.DiscoveryOptions.Kinds)
	cfg.DiscoveryOptions.AppDirs = slices.Clone(cfg.DiscoveryOptions.AppDirs)
	cfg.DiscoveryOptions.RuntimeOverrides = maps.Clone(cfg.DiscoveryOptions.RuntimeOverrides)
	auth := agentauth.New(agentauth.Config{
		Store:       store,
		AgentTokens: cfg.AgentTokens,
	})
	if setter, ok := cfg.MCPHandler.(interface {
		SetAuthenticator(*agentauth.Authenticator)
	}); ok {
		setter.SetAuthenticator(auth)
	}
	historyBgCtx, historyBgCancel := context.WithCancel(context.Background())
	s := &Server{
		store:             store,
		cfg:               cfg,
		cursors:           cursorCodec{secret},
		auth:              auth,
		since:             time.Now(),
		activeValidations: make(map[string]*activeValidation),
		events:            newEventBus(),
		historyBgCtx:      historyBgCtx,
		historyBgCancel:   historyBgCancel,
	}
	s.inbox = &InboxWorker{cfg: cfg, store: store, wake: make(chan struct{}, cfg.InboxWorkers), server: s}
	if _, err := s.ensureDefaultCommon(context.Background()); err != nil {
		log.Printf("gateway default common dataset not bound: %v", err)
	}
	s.handler = s.routes()
	return s, nil
}

func (s *Server) sessionExtractPolicy() domain.SessionExtractPolicy {
	return domain.SessionExtractPolicy{
		Idle:     s.cfg.SessionExtractIdle,
		Fallback: s.cfg.SessionExtractFallback,
		BatchQAs: s.cfg.SessionExtractBatchSize,
	}
}

type gatewayRoute struct {
	pattern string
	handler http.HandlerFunc
}

func registerRoutes(mux *http.ServeMux, routes []gatewayRoute) {
	for _, route := range routes {
		mux.HandleFunc(route.pattern, route.handler)
	}
}

func (s *Server) routes() http.Handler {
	const completionPath = "/v1/chat/completions"
	mux := http.NewServeMux()
	registerRoutes(mux, []gatewayRoute{
		{"GET /api/health", s.health},
		{"GET /api/completion/health", s.completionHealth},
		{"GET /api/capabilities", s.capabilities},
		{"GET /api/runtime/monitor", s.monitor},
		{"GET /api/overview/bootstrap", s.overview},
		{"GET /api/overview/first-memory", s.firstMemory},
		{"GET /api/projects", s.listProjects},
		{"GET /api/discovered-workspaces", s.listDiscoveredWorkspaces},
		{"POST /api/projects", s.createProject},
		{"GET /api/projects/{id}", s.getProject},
		{"PATCH /api/projects/{id}", s.updateProject},
		{"PUT /api/projects/{id}/name", s.updateProject},
		{"PUT /api/projects/{id}/auto-capture", s.toggleCapture},
		{"POST /api/projects/{id}/aliases", s.addAlias},
		{"DELETE /api/projects/{id}", s.deleteProject},
		{"POST /api/projects/{id}/retry", s.projectRetryHandler(s.inbox.RetryFailed, false)},
		{"POST /api/projects/{id}/retry-failures", s.projectRetryHandler(s.inbox.retryKnownFailures, true)},
		{"POST /api/projects/{id}/reconcile-extractions", s.projectRetryHandler(s.inbox.reconcileUnknownExtractions, true)},
		{"POST /api/projects/{id}/dismiss-extraction-reminder", s.dismissProjectExtractionReminder},
		{"GET /api/projects/{id}/knowledge", s.knowledge},
		{"GET /api/projects/{id}/doc-reads", s.projectDocReads},
		{"GET /api/projects/{id}/doc-reads/sessions", s.projectDocReadSessions},
		{"GET /api/datasets/{ds}/documents/{doc}", s.document},
		{"GET /api/datasets/{ds}/documents/{doc}/body", s.document},
		{"GET /api/projects/{id}/raw-records", s.rawRecords},
		{"GET /api/projects/{id}/raw-records/sessions/{sid}/children", s.rawRecords},
		{"GET /api/raw-records/session-history", s.rawSessionHistory},
		{"GET /api/raw-records/session-message", s.rawSessionMessage},
		{"DELETE /api/projects/{id}/raw-records/sessions/{sid}", s.rawSessionCleanup},
		{"GET /api/projects/{id}/raw-records/sessions/{sid}", s.rawSessionCleanup},
		{"POST /api/projects/{id}/raw-records/sessions/{sid}/extract-qa", s.extractArchivedQA},
		{"GET /api/datasets/{ds}/sessions/{sid}", s.session},
		{"GET /api/search/recent", s.searchRecent},
		{"PUT /api/tool-evidence/settings", s.updateToolEvidenceSettings},
		{"PUT /api/projects/{id}/tool-evidence/settings", s.updateToolEvidenceSettings},
		{"GET /api/generation", s.generation},
		{"GET /api/generation/snapshot", s.generationSnapshot},
		{"GET /api/generation/agent-models", s.agentModels},
		{"PUT /api/generation/profiles/{id}", s.saveProfile},
		{"GET /api/agents", s.listAgents},
		{"GET /api/connections", s.listConnections},
		{"GET /api/connections/{id}/preview", s.previewConnection},
		{"POST /api/connections/{id}/apply", s.applyConnectionHandler},
		{"POST /api/agents", s.connectAgent},
		{"POST /api/agents/{id}/retire", s.retireAgent},
		{"GET /api/raw-records", s.rawRecords},
		{"GET /api/events", s.handleEventsSSE},
		{"PUT /api/projects/{id}/overrides", s.projectACL},
		{"GET /api/knowledge/recall-events", s.recallEvents},
		{"GET /api/knowledge/recalls", s.knowledgeRecalls},
		{"POST /api/generation/profiles/{id}/delete", s.removeProfile},
		{"GET /api/projects/{id}/forgotten", s.listForgotten},
		{"GET /api/projects/{id}/forgotten/{memory_id}", s.getForgotten},
		{"POST /api/projects/{id}/forgotten/{memory_id}/restore", s.restoreForgotten},
		{"PUT /api/projects/{id}/acl", s.projectACL},
		{"PUT /api/projects/{id}/acl/{agent_id}", s.projectACL},
		{"DELETE /api/projects/{id}/acl/{agent_id}", s.projectACL},
		{"GET /api/knowledge", s.knowledge},
		{"GET /api/knowledge/{ds}/{doc}", s.document},
		{"DELETE /api/knowledge/{ds}/{doc}", s.deleteKnowledge},
		{"GET /api/knowledge/{ds}/{doc}/body", s.document},
		{"GET /api/common", s.commonList},
		{"GET /api/common/{doc}", s.commonDocument},
		{"POST /api/common", s.saveCommon},
		{"PATCH /api/common/{doc}", s.saveCommon},
		{"PUT /api/common/{doc}", s.saveCommon},
		{"DELETE /api/common/{doc}", s.deleteCommon},
		{"PUT /api/common/acl/{agent_id}", s.commonACL},
		{"POST /api/common/reconcile", s.reconcileCommon},
		{"GET /api/search", s.search},
		{"POST /api/search", s.search},
		{"POST /api/generation/profiles", s.saveProfile},
		{"DELETE /api/generation/profiles/{id}", s.removeProfile},
		{"POST /api/generation/validate", s.validateProfileSync},
		{"POST /api/generation/activate", s.activateProfile},
		{"POST /api/history-imports/scan", s.historyImportsScan},
		{"POST /api/history-imports", s.historyImportsRun},
		{"GET /api/history-imports/status", s.historyImportsStatus},
		{"POST /ingest", s.agentOnly(s.ingest)},
		{"POST /recall", s.agentOnly(s.recall)},
		{"POST /session-end", s.agentOnly(s.sessionEnd)},
	})

	if s.cfg.CompletionHandler != nil {
		mux.Handle(completionPath, s.cfg.CompletionHandler)
	}
	if s.cfg.MCPHandler != nil {
		mux.Handle("/mcp", s.cfg.MCPHandler)
		mux.Handle("/mcp/", s.cfg.MCPHandler)
	}
	if s.cfg.ProfilesHandler != nil {
		mux.Handle("/api/profiles", s.cfg.ProfilesHandler)
		mux.Handle("/api/profiles/", s.cfg.ProfilesHandler)
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		for _, origin := range r.Header.Values("Origin") {
			if origin != "" {
				writeError(w, 403, "browser_origin_rejected", "browser origins are rejected")
				return
			}
		}
		cleanPath := path.Clean(r.URL.Path)
		escapedPath := r.URL.EscapedPath()
		// ServeMux cleans the escaped path before decoding route segments.
		muxPath, _ := url.PathUnescape(path.Clean(escapedPath))
		// Alternate spellings resolved by ServeMux still require management auth.
		alternateCompletion := muxPath == completionPath && escapedPath != completionPath
		if (alternateCompletion || isManagementPath(r.URL.Path) || isManagementPath(cleanPath) || isManagementPath(muxPath)) &&
			!s.management(w, r) {
			return
		}
		mux.ServeHTTP(w, r)
	})
}

func isManagementPath(p string) bool {
	return p == "/api" || strings.HasPrefix(p, "/api/")
}

func secretMatch(a, b string) bool {
	return agentauth.SecretMatch(a, b)
}

func (s *Server) matchingAgent(ctx context.Context, tokens ...string) (domain.Agent, string, error) {
	res, err := s.auth.Authenticate(ctx, tokens...)
	if err != nil {
		return domain.Agent{}, "", err
	}
	if res.Status == agentauth.StatusOK {
		return res.Agent, "", nil
	}
	return domain.Agent{}, res.Code, nil
}

func managementTokenHeaders(header http.Header) ([3]string, bool) {
	var tokens [3]string
	for i, name := range [...]string{"Authorization", "X-Memlane-Management", "X-Api-Key"} {
		values := header.Values(name)
		if len(values) == 0 {
			continue
		}
		if len(values) != 1 {
			return tokens, false
		}
		tokens[i] = strings.TrimSpace(values[0])
		if i == 0 {
			fields := strings.Fields(tokens[i])
			if len(fields) != 2 || !strings.EqualFold(fields[0], "Bearer") {
				return tokens, false
			}
			tokens[i] = fields[1]
		}
		if tokens[i] == "" {
			return tokens, false
		}
	}
	reference := firstNonEmptyString(tokens[:]...)
	for _, token := range tokens {
		if token != "" && !secretMatch(token, reference) {
			return tokens, false
		}
	}
	return tokens, true
}

func (s *Server) management(w http.ResponseWriter, r *http.Request) bool {
	tokens, valid := managementTokenHeaders(r.Header)
	if !valid {
		writeError(w, 401, "unauthorized", "management credentials required")
		return false
	}
	token, header, agentKey := tokens[0], tokens[1], tokens[2]
	if secretMatch(token, s.cfg.ManagementToken) || secretMatch(header, s.cfg.ManagementToken) {
		return true
	}
	if token != "" || header != "" || agentKey != "" {
		if _, code, err := s.matchingAgent(r.Context(), tokens[:]...); err != nil {
			writeDomainError(w, err)
			return false
		} else if code != "agent_not_registered" {
			writeError(w, 403, "management_required", "management credentials required")
			return false
		}
	}
	writeError(w, 401, "unauthorized", "management credentials required")
	return false
}

func (s *Server) agentOnly(f func(http.ResponseWriter, *http.Request, domain.Agent)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		token := agentauth.RequestToken(r)
		if token == "" {
			writeError(w, 401, "unauthorized", "agent credentials required")
			return
		}
		a, code, err := s.matchingAgent(r.Context(), token)
		if writeDomainError(w, err) {
			return
		}
		if code != "" {
			writeError(w, 403, code, "active registered agent required")
			return
		}
		f(w, r, a)
	}
}

func (s *Server) Handler() http.Handler { return s.handler }
func (s *Server) Inbox() *InboxWorker   { return s.inbox }

func (s *Server) start(addr string) (string, *loopback, error) {
	host, port, err := net.SplitHostPort(addr)
	if err != nil || host != "127.0.0.1" {
		return "", nil, errors.New("gateway listener requires 127.0.0.1")
	}
	if _, err := strconv.ParseUint(port, 10, 16); err != nil {
		return "", nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.listener != nil {
		return "", nil, errors.New("gateway listener already started")
	}
	ln, err := net.Listen("tcp4", addr)
	if err != nil {
		return "", nil, err
	}
	ctx, cancel := context.WithCancel(context.Background())
	l := &loopback{cancel: cancel, done: make(chan struct{})}
	l.http = &http.Server{Handler: s.handler, ReadHeaderTimeout: 5 * time.Second, IdleTimeout: 90 * time.Second,
		BaseContext: func(net.Listener) context.Context { return ctx }}
	s.listener = l
	s.inbox.Start(ctx)
	l.anchorDone = make(chan struct{})
	go func() {
		defer close(l.anchorDone)
		s.runAnchorChecks(ctx)
	}()
	if bgCtx, ok := s.tryStartBackgroundHistoryImport(); ok {
		go func() {
			defer func() {
				s.historyBgActive.Add(-1)
				s.historyBgWG.Done()
			}()
			_, _ = s.ensureSessionRecallTrackingStartedAt(bgCtx)
			if _, err := s.runTraceReadPathsBackfillOnce(bgCtx); err != nil && !errors.Is(err, context.Canceled) {
				log.Printf("gateway trace read_paths backfill: %s", sanitizeError(err))
			}
			if _, err := s.runLocalTranscriptReadPathsBackfillOnce(bgCtx); err != nil && !errors.Is(err, context.Canceled) {
				log.Printf("gateway local transcript read_paths backfill: %s", sanitizeError(err))
			}
		}()
	}
	go func() {
		if err := l.http.Serve(ln); !errors.Is(err, http.ErrServerClosed) {
			l.err = err
			cancel()
		}
		close(l.done)
	}()
	return ln.Addr().String(), l, nil
}

func (s *Server) StartLoopback(addr string) (string, error) {
	actual, _, err := s.start(addr)
	return actual, err
}

func (s *Server) ListenAndServeLoopback(ctx context.Context, addr string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	_, l, err := s.start(addr)
	if err != nil {
		return err
	}
	select {
	case <-ctx.Done():
	case <-l.done:
	}
	stopCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	return s.shutdown(stopCtx, l)
}

func (s *Server) tryStartBackgroundHistoryImport() (context.Context, bool) {
	s.historyBgMu.Lock()
	defer s.historyBgMu.Unlock()
	if s.historyBgStopping || (s.historyBgCtx != nil && s.historyBgCtx.Err() != nil) {
		return nil, false
	}
	s.historyBgActive.Add(1)
	s.historyBgWG.Add(1)
	if s.historyBgCtx == nil {
		return context.Background(), true
	}
	return s.historyBgCtx, true
}

func (s *Server) stopBackgroundHistoryImports(ctx context.Context) error {
	s.historyBgMu.Lock()
	s.historyBgStopping = true
	if s.historyBgCancel != nil {
		s.historyBgCancel()
	}
	active := s.historyBgActive.Load()
	s.historyBgMu.Unlock()
	if active == 0 {
		s.historyBgWG.Wait()
		return nil
	}
	done := make(chan struct{})
	go func() {
		s.historyBgWG.Wait()
		close(done)
	}()
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return errors.Join(ErrWorkersStillActive, ctx.Err())
	}
}

func (s *Server) Shutdown(ctx context.Context) error {
	s.mu.Lock()
	l := s.listener
	s.mu.Unlock()
	if l == nil {
		s.events.Close()
		return errors.Join(
			waitActiveValidations(ctx, s.beginValidationShutdown()),
			s.stopBackgroundHistoryImports(ctx),
			s.inbox.Stop(ctx),
		)
	}
	return s.shutdown(ctx, l)
}

func (s *Server) shutdown(ctx context.Context, l *loopback) error {
	l.stopMu.Lock()
	defer l.stopMu.Unlock()
	s.mu.Lock()
	current := s.listener == l
	s.mu.Unlock()
	if !current {
		return l.err
	}
	s.events.Close()
	active := s.beginValidationShutdown()
	s.historyBgMu.Lock()
	s.historyBgStopping = true
	if s.historyBgCancel != nil {
		s.historyBgCancel()
	}
	s.historyBgMu.Unlock()
	httpErr := l.http.Shutdown(ctx)
	valErr := waitActiveValidations(ctx, active)
	histErr := s.stopBackgroundHistoryImports(ctx)
	inboxErr := s.inbox.Stop(ctx)
	l.cancel()
	if l.anchorDone != nil {
		select {
		case <-l.anchorDone:
		case <-ctx.Done():
			return errors.Join(ctx.Err(), httpErr, inboxErr, valErr, histErr)
		}
	}
	if httpErr != nil || inboxErr != nil {
		return errors.Join(httpErr, inboxErr, valErr, histErr)
	}
	select {
	case <-l.done:
	case <-ctx.Done():
		return errors.Join(ctx.Err(), valErr, histErr)
	}
	s.mu.Lock()
	s.listener = nil
	s.mu.Unlock()
	return errors.Join(l.err, valErr, histErr)
}
