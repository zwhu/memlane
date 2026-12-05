package gateway

import (
	"cmp"
	"context"
	"crypto/rand"
	"errors"
	"maps"
	"net"
	"net/http"
	"net/url"
	"path"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/zwhu/memlane/core/domain"
	"github.com/zwhu/memlane/core/engine"
	"github.com/zwhu/memlane/core/gateway/agentauth"
	"github.com/zwhu/memlane/kit/agents"
	"github.com/zwhu/memlane/kit/agents/bridge"
)

type Config struct {
	RawSessionsFromMessages bool // Reserved for callers of the former message-directory rollout.
	Store                   *domain.Store
	Unified                 *domain.Store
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
	SessionExtractFallback  time.Duration
	SessionExtractBatchSize int
	DatasetExtractCooldown  time.Duration
	ConflictReviewInterval  time.Duration
	ConflictReviewIdleDelay time.Duration
	DiscoveryOptions        agents.DiscoveryOptions
	GatewayURL              string
	DiscoverHostWorkspaces  bool
	ConflictPolicy          *agents.ConflictPolicy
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
	anchors             anchorChecker
	preparedConnections map[string]*codexConnectionPreviewView // guarded by registryMu

	store        *domain.Store
	cfg          Config
	handler      http.Handler
	inbox        *InboxWorker
	cursors      cursorCodec
	auth         *agentauth.Authenticator
	secrets      agentauth.SecretFileCache
	searches     userSearchHistory
	prompts      pendingPromptStore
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

	probeBridgeExecutor func(context.Context, bridge.ExecOptions, *bridge.ParsedRequest) (string, error)

	startupModelMu        sync.Mutex
	startupModelErr       string
	activeDigestMu        sync.Mutex
	activeDigestProfileID string
	activeDigestRevision  int
	activeDigestValue     string
	// Reconciliation backoff is guarded by generationMu.
	reconcileNext    time.Time
	reconcileBackoff time.Duration

	toolGraph      toolGraphCoordinator
	monitorHistory runtimeMonitorHistory
	events         *eventBus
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
	store := cfg.Unified
	if store == nil {
		store = cfg.Store
	}
	cfg.Store, cfg.Unified = nil, nil
	if store == nil || cfg.Engine == nil || len(cfg.ManagementToken) < 24 {
		return nil, errors.New("store, engine and management token of at least 24 bytes required")
	}
	if cfg.MaxBodyBytes < 0 || cfg.SearchTimeout < 0 || cfg.InboxWorkers < 0 || cfg.InboxPollInterval < 0 ||
		cfg.InboxMaxPendingItems < 0 || cfg.InboxMaxPendingBytes < 0 || cfg.InboxPruneInterval < 0 || cfg.InboxPruneRetention < 0 ||
		cfg.SessionExtractFallback < 0 || cfg.SessionExtractBatchSize < 0 || cfg.DatasetExtractCooldown < 0 ||
		cfg.ConflictReviewInterval < 0 || cfg.ConflictReviewIdleDelay < 0 {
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
	policy := agents.ConflictPolicy{
		ManagedMarkers:   []string{"memlane-cognee", "memlane_cognee", "memlane-memory", "memlane hook", "memlane", "managed-marketplaces/trae_ide-"},
		ConflictKeywords: []string{"cognee"},
	}
	if cfg.ConflictPolicy != nil {
		policy = *cfg.ConflictPolicy
		policy.ManagedMarkers = slices.Clone(policy.ManagedMarkers)
		policy.ConflictKeywords = slices.Clone(policy.ConflictKeywords)
		policy.WorkspaceDirs = slices.Clone(policy.WorkspaceDirs)
	}
	cfg.ConflictPolicy = &policy
	auth := agentauth.New(agentauth.Config{
		Store:       store,
		AgentTokens: cfg.AgentTokens,
	})
	if setter, ok := cfg.MCPHandler.(interface {
		SetAuthenticator(*agentauth.Authenticator)
	}); ok {
		setter.SetAuthenticator(auth)
	}
	s := &Server{
		preparedConnections: make(map[string]*codexConnectionPreviewView),

		store:             store,
		cfg:               cfg,
		cursors:           cursorCodec{secret},
		auth:              auth,
		since:             time.Now(),
		activeValidations: make(map[string]*activeValidation),
		events:            newEventBus(),
	}
	s.inbox = &InboxWorker{cfg: cfg, store: store, wake: make(chan struct{}, cfg.InboxWorkers), server: s}
	s.toolGraph.resetDispatch()
	s.reconcileStaleToolGraphJobs(context.Background())
	s.handler = s.routes()
	return s, nil
}

type gatewayRoute struct {
	pattern string
	handler http.HandlerFunc
}

func registerRoutes(mux *http.ServeMux, routes []gatewayRoute, prefixes ...string) {
	for _, route := range routes {
		method, path, _ := strings.Cut(route.pattern, " ")
		for _, prefix := range prefixes {
			mux.HandleFunc(method+" "+prefix+path, route.handler)
		}
	}
}

func (s *Server) routes() http.Handler {
	const completionPath = "/v1/chat/completions"
	mux := http.NewServeMux()
	registerRoutes(mux, []gatewayRoute{
		{"GET /health", s.health},
		{"GET /completion/health", s.completionHealth},
		{"GET /capabilities", s.capabilities},
		{"GET /runtime/monitor", s.monitor},
		{"GET /overview/bootstrap", s.overview},
		{"GET /overview/day", unsupportedRoute},
		{"GET /overview/first-memory", s.firstMemory},
		{"GET /projects", s.listProjects},
		{"GET /linkable-datasets", s.listLinkableDatasets},
		{"GET /discovered-workspaces", s.listDiscoveredWorkspaces},
		{"PUT /defaults", s.updateDefaults},
		{"POST /projects", s.createProject},
		{"GET /projects/{id}", s.getProject},
		{"GET /projects/{id}/filtered-captures", s.listFilteredCaptures},
		{"PATCH /projects/{id}", s.updateProject},
		{"PUT /projects/{id}/name", s.updateProject},
		{"PUT /projects/{id}/auto-capture", s.toggleCapture},
		{"POST /projects/{id}/aliases", s.addAlias},
		{"DELETE /projects/{id}", s.deleteProject},
		{"POST /projects/{id}/retry", s.projectRetryHandler(s.inbox.RetryFailed, false)},
		{"POST /projects/{id}/retry-failures", s.projectRetryHandler(s.inbox.retryKnownFailures, true)},
		{"POST /projects/{id}/reconcile-extractions", s.projectRetryHandler(s.inbox.reconcileUnknownExtractions, true)},
		{"POST /projects/{id}/dismiss-extraction-reminder", s.dismissProjectExtractionReminder},
		{"GET /projects/{id}/code-activity", unsupportedRoute},
		{"POST /projects/{id}/code-dataset", unsupportedRoute},
		{"POST /projects/{id}/code-index", unsupportedRoute},
		{"POST /projects/{id}/files/sync", unsupportedRoute},
		{"GET /projects/{id}/files", unsupportedRoute},
		{"POST /projects/{id}/files/{doc_id}/extract", unsupportedRoute},
		{"GET /activity/pipeline-runs", s.listPipelineRuns},
		{"GET /projects/{id}/knowledge", s.knowledge},
		{"GET /datasets/{ds}/documents/{doc}", s.document},
		{"GET /datasets/{ds}/documents/{doc}/body", s.document},
		{"GET /projects/{id}/raw-records", s.rawRecords},
		{"GET /projects/{id}/raw-records/sessions/{sid}/children", s.rawRecords},
		{"GET /raw-records/session-history", s.rawSessionHistory},
		{"GET /raw-records/session-message", s.rawSessionMessage},
		{"DELETE /projects/{id}/raw-records/sessions/{sid}", s.rawSessionCleanup},
		{"GET /projects/{id}/raw-records/sessions/{sid}", s.rawSessionCleanup},
		{"POST /projects/{id}/raw-records/sessions/{sid}/extract-qa", s.extractArchivedQA},
		{"GET /datasets/{ds}/sessions/{sid}", s.session},
		{"GET /search/recent", s.searchRecent},
		{"GET /graph", s.graph},
		{"PUT /tool-graph/settings", s.updateToolGraphSettings},
		{"PUT /projects/{id}/tool-graph/settings", s.updateToolGraphSettings},
		{"GET /projects/{id}/tool-graph/preview", s.previewToolGraph},
		{"POST /projects/{id}/tool-graph", s.startToolGraph},
		{"GET /projects/{id}/tool-graph/{operation}", s.toolGraphJob},
		{"DELETE /projects/{id}/tool-graph/{operation}", s.toolGraphJob},
		{"GET /generation", s.generation},
		{"GET /generation/state", s.generation},
		{"GET /projects/{id}/graph", s.graph},
		{"GET /generation/snapshot", s.generationSnapshot},
		{"GET /generation/agent-models", s.agentModels},
		{"PUT /generation/profiles/{id}", s.saveProfile},
		{"PUT /generation/next", s.activateProfile},
		{"GET /agents", s.listAgents},
		{"GET /connections", s.listConnections},
		{"GET /connections/{id}/preview", s.previewConnection},
		{"POST /connections/{id}/prepare", s.connectionAction("prepare")},
		{"POST /connections/{id}/activate", s.connectionAction("activate")},
		{"POST /connections/{id}/review", s.reviewConnection},
		{"POST /connections/{id}/repair-trae-hooks", s.connectionAction("repair-trae-hooks")},
		{"POST /agents", s.connectAgent},
		{"POST /agents/{id}/retire", s.retireAgent},
		{"GET /raw-records", s.rawRecords},
	}, "/api", "/v1")
	registerRoutes(mux, []gatewayRoute{
		{"GET /v1/events", s.handleEventsSSE},
		{"GET /api/projects/{id}/forgotten", s.listForgotten},
		{"POST /api/projects/{id}/forgotten/{memory_id}/restore", s.restoreForgotten},
		{"PUT /api/projects/{id}/acl", s.projectACL},
		{"PUT /api/projects/{id}/acl/{agent_id}", s.projectACL},
		{"PUT /v1/projects/{id}/overrides", s.projectACL},
		{"DELETE /api/projects/{id}/acl/{agent_id}", s.projectACL},
		{"GET /api/knowledge", s.knowledge},
		{"GET /v1/knowledge/recall-events", s.recallEvents},
		{"GET /v1/knowledge/recalls", s.knowledgeRecalls},
		{"GET /v1/knowledge/recall-counts", s.knowledgeRecalls},
		{"GET /api/knowledge/{ds}/{doc}", s.document},
		{"GET /api/knowledge/{ds}/{doc}/body", s.document},
		{"DELETE /api/knowledge/{ds}/{doc}", unsupportedRoute},
		{"GET /api/common", s.commonList},
		{"GET /v1/common/knowledge", s.commonList},
		{"GET /api/common/{doc}", s.commonDocument},
		{"POST /api/common", s.saveCommon},
		{"PATCH /api/common/{doc}", s.saveCommon},
		{"PUT /api/common/{doc}", s.saveCommon},
		{"DELETE /api/common/{doc}", s.deleteCommon},
		{"PUT /api/common/acl/{agent_id}", s.commonACL},
		{"GET /api/search", s.search},
		{"POST /api/search", s.search},
		{"GET /v1/search/metadata", s.search},
		{"POST /api/generation/profiles", s.saveProfile},
		{"DELETE /api/generation/profiles/{id}", s.removeProfile},
		{"POST /v1/generation/profiles/{id}/delete", s.removeProfile},
		{"POST /api/generation/validate", s.validateProfileSync},
		{"POST /v1/generation/validations", s.startValidation},
		{"GET /v1/generation/validations/{op}", s.generationValidation},
		{"DELETE /v1/generation/validations/{op}", s.cancelGenerationValidation},
		{"GET /v1/generation/operations/{op}", s.generationOperation},
		{"GET /v1/generation/handoffs", s.serveHandoffs},
		{"GET /v1/generation/handoffs/{op}", s.serveHandoffs},
		{"POST /v1/generation/handoffs", s.activateProfile},
		{"POST /api/generation/activate", s.activateProfile},
		{"GET /api/agents/conflicts", unsupportedRoute},
		{"POST /api/agents/conflicts", unsupportedRoute},
		{"POST /ingest", s.agentOnly(s.ingest)},
		{"POST /recall", s.agentOnly(s.recall)},
		{"POST /session-end", s.agentOnly(s.sessionEnd)},
	}, "")

	// Keep operation IDs in their own namespace, including "preview".
	operations := http.NewServeMux()
	registerRoutes(operations, []gatewayRoute{
		{"GET /connections/operations/{op}", s.getConnectionOperation},
		{"POST /connections/operations/{op}/reconcile", s.reconcileConnectionOperation},
	}, "/api", "/v1")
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
		profiles := http.StripPrefix("/v1/profiles", s.cfg.ProfilesHandler)
		mux.Handle("/v1/profiles", profiles)
		mux.Handle("/v1/profiles/", profiles)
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
		completion := r.URL.Path == completionPath && cleanPath == completionPath && escapedPath == completionPath
		// ServeMux cleans the escaped path before decoding route segments.
		muxPath, _ := url.PathUnescape(path.Clean(escapedPath))
		if !completion && (isManagementPath(r.URL.Path) || isManagementPath(cleanPath) || isManagementPath(muxPath)) &&
			!s.management(w, r) {
			return
		}
		if strings.HasPrefix(muxPath, "/v1/connections/operations/") || strings.HasPrefix(muxPath, "/api/connections/operations/") {
			operations.ServeHTTP(w, r)
			return
		}
		mux.ServeHTTP(w, r)
	})
}

func isManagementPath(p string) bool {
	return p == "/api" || p == "/v1" || strings.HasPrefix(p, "/api/") || strings.HasPrefix(p, "/v1/")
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
	s.toolGraph.resetDispatch()
	s.inbox.Start(ctx)
	l.anchorDone = make(chan struct{})
	go func() {
		defer close(l.anchorDone)
		var maintenance sync.WaitGroup
		maintenance.Go(func() { s.recoverToolGraphBatches(ctx) })
		s.runAnchorChecks(ctx)
		maintenance.Wait()
	}()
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

func (s *Server) Shutdown(ctx context.Context) error {
	s.mu.Lock()
	l := s.listener
	if l == nil {
		s.toolGraph.stop()
	}
	s.mu.Unlock()
	if l == nil {
		s.events.Close()
		return errors.Join(waitActiveValidations(ctx, s.beginValidationShutdown()), s.inbox.Stop(ctx))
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
	s.toolGraph.stop()
	s.events.Close()
	active := s.beginValidationShutdown()
	httpErr := l.http.Shutdown(ctx)
	valErr := waitActiveValidations(ctx, active)
	inboxErr := s.inbox.Stop(ctx)
	l.cancel()
	if l.anchorDone != nil {
		select {
		case <-l.anchorDone:
		case <-ctx.Done():
			return errors.Join(ctx.Err(), httpErr, inboxErr, valErr)
		}
	}
	if httpErr != nil || inboxErr != nil {
		return errors.Join(httpErr, inboxErr, valErr)
	}
	select {
	case <-l.done:
	case <-ctx.Done():
		return errors.Join(ctx.Err(), valErr)
	}
	s.mu.Lock()
	s.listener = nil
	s.mu.Unlock()
	return errors.Join(l.err, valErr)
}

func unsupportedRoute(w http.ResponseWriter, _ *http.Request) {
	writeEngineError(w, engine.ErrUnsupportedCapability)
}
