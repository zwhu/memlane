package gateway

import (
	"context"
	"crypto/rand"
	"errors"
	"maps"
	"net"
	"net/http"
	"net/url"
	"os"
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
	RawSessionsFromMessages bool // rollback to the message-based raw directory
	Store                   *domain.Store
	Unified                 *domain.UnifiedStore
	Engine                  engine.MemoryEngine
	Models                  engine.ModelController
	Projector               engine.CatalogProjector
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

// registryMutex preserves sync.Locker for registry writers while allowing
// scan verification to stop waiting when its context expires.
type registryMutex struct {
	once sync.Once
	held chan struct{}
}

func (m *registryMutex) token() chan struct{} {
	m.once.Do(func() { m.held = make(chan struct{}, 1) })
	return m.held
}

func (m *registryMutex) Lock() { m.token() <- struct{}{} }

func (m *registryMutex) LockContext(ctx context.Context) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case m.token() <- struct{}{}:
		if err := ctx.Err(); err != nil {
			m.Unlock()
			return err
		}
		return nil
	}
}

func (m *registryMutex) TryLock() bool {
	select {
	case m.token() <- struct{}{}:
		return true
	default:
		return false
	}
}

func (m *registryMutex) Unlock() { <-m.token() }

type Server struct {
	anchors             anchorChecker
	preparedConnections map[string]*codexConnectionPreviewView // guarded by registryMu

	cfg          Config
	handler      http.Handler
	inbox        *InboxWorker
	cursors      cursorCodec
	auth         *agentauth.Authenticator
	secrets      secretFileCache
	searches     userSearchHistory
	prompts      pendingPromptStore
	since        time.Time
	mu           sync.Mutex
	listener     *loopback
	registryMu   registryMutex
	bindingGen   map[string]uint64 // guarded by registryMu
	generationMu sync.Mutex
	commonMu     sync.Mutex
	catalogSync  catalogSyncCoordinator

	hookErrorsMu   sync.Mutex
	lastHookErrors map[string]agentHookErrorSlots

	workspaceHistory workspaceHistoryFlights

	validationMu      sync.Mutex
	activeValidations map[string]*activeValidation
	validationClosing bool

	observerStopMu      sync.Mutex
	observerStop        chan struct{}
	observerStopped     bool
	probeBridgeExecutor func(context.Context, bridge.ExecOptions, *bridge.ParsedRequest) (string, error)

	startupModelMu        sync.Mutex
	startupModelErr       string
	activeDigestMu        sync.Mutex
	activeDigestProfileID string
	activeDigestRevision  int
	activeDigestValue     string
	reconcileMu           sync.Mutex
	reconcileNext         time.Time
	reconcileBackoff      time.Duration

	fileSyncMu     sync.Mutex
	fileSyncActive map[[2]string]struct{}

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
	if cfg.Unified == nil && cfg.Store != nil {
		cfg.Unified = cfg.Store
	}
	cfg.Store = cfg.Unified
	cfg.RawSessionsFromMessages = cfg.RawSessionsFromMessages || os.Getenv("MEMLANE_RAW_SESSIONS_FROM_MESSAGES") == "1"
	if (cfg.Store == nil && cfg.Unified == nil) || cfg.Engine == nil || len(cfg.ManagementToken) < 24 {
		return nil, errors.New("store, engine and management token of at least 24 bytes required")
	}
	if cfg.MaxBodyBytes < 0 || cfg.SearchTimeout < 0 || cfg.InboxWorkers < 0 || cfg.InboxPollInterval < 0 ||
		cfg.InboxMaxPendingItems < 0 || cfg.InboxMaxPendingBytes < 0 || cfg.InboxPruneInterval < 0 || cfg.InboxPruneRetention < 0 ||
		cfg.SessionExtractFallback < 0 || cfg.SessionExtractBatchSize < 0 || cfg.DatasetExtractCooldown < 0 ||
		cfg.ConflictReviewInterval < 0 || cfg.ConflictReviewIdleDelay < 0 {
		return nil, errors.New("gateway limits must be positive")
	}
	if cfg.MaxBodyBytes == 0 {
		cfg.MaxBodyBytes = 4 << 20
	}
	if cfg.SearchTimeout == 0 {
		cfg.SearchTimeout = 15 * time.Second
	}
	if cfg.InboxWorkers == 0 {
		cfg.InboxWorkers = 2
	}
	if cfg.InboxPollInterval == 0 {
		cfg.InboxPollInterval = 2 * time.Second
	}
	if cfg.InboxMaxPendingItems == 0 {
		cfg.InboxMaxPendingItems = 10000
	}
	if cfg.InboxMaxPendingBytes == 0 {
		cfg.InboxMaxPendingBytes = 256 << 20
	}
	if cfg.InboxPruneInterval == 0 {
		cfg.InboxPruneInterval = 64
	}
	if cfg.InboxPruneRetention == 0 {
		cfg.InboxPruneRetention = 24 * time.Hour
	}
	if cfg.OutputLanguage == "" {
		cfg.OutputLanguage = "zh-CN"
	}
	if cfg.Models == nil {
		cfg.Models, _ = engine.AsModelController(cfg.Engine)
	}
	if cfg.Projector == nil {
		cfg.Projector, _ = engine.AsCatalogProjector(cfg.Engine)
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
	var agentStore agentauth.AgentLister = cfg.Store
	if cfg.Unified != nil {
		agentStore = cfg.Unified
	}
	auth := agentauth.New(agentauth.Config{
		Store:       agentStore,
		AgentTokens: cfg.AgentTokens,
	})
	if setter, ok := cfg.MCPHandler.(interface {
		SetAuthenticator(*agentauth.Authenticator)
	}); ok {
		setter.SetAuthenticator(auth)
	}
	s := &Server{
		preparedConnections: make(map[string]*codexConnectionPreviewView),

		cfg:               cfg,
		cursors:           cursorCodec{secret},
		auth:              auth,
		since:             time.Now(),
		activeValidations: make(map[string]*activeValidation),
		observerStop:      make(chan struct{}),
		events:            newEventBus(),
	}
	s.inbox = &InboxWorker{cfg: cfg, wake: make(chan struct{}, cfg.InboxWorkers), server: s}
	s.toolGraph.resetDispatch()
	if cfg.Unified == nil {
		s.reconcileStaleToolGraphJobs(context.Background())
	}
	s.handler = s.routes()
	return s, nil
}

func (s *Server) routes() http.Handler {
	const completionPath = "/v1/chat/completions"
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/events", s.handleEventsSSE)
	if s.cfg.Unified != nil {
		mux.HandleFunc("GET /api/projects/{id}/forgotten", s.listForgotten)
		mux.HandleFunc("POST /api/projects/{id}/forgotten/{memory_id}/restore", s.restoreForgotten)
	}
	unified := s.unifiedHandlers()
	handle := func(pattern string, f http.HandlerFunc) {
		if s.cfg.Unified != nil && !strings.Contains(pattern, "/generation") {
			f = unified[pattern]
			if f == nil {
				f = unifiedUnsupported
			}
		}
		mux.HandleFunc(pattern, f)
	}
	both := func(method, path string, f http.HandlerFunc) {
		for _, version := range []string{"/api", "/v1"} {
			handle(method+" "+version+path, f)
		}
	}
	both("GET", "/health", s.health)
	both("GET", "/completion/health", s.completionHealth)
	both("GET", "/capabilities", s.capabilities)
	both("GET", "/runtime/monitor", s.monitor)
	both("GET", "/overview/bootstrap", s.overview)
	both("GET", "/overview/day", s.overviewDay)
	both("GET", "/overview/first-memory", s.firstMemory)
	both("GET", "/projects", s.listProjects)
	both("GET", "/linkable-datasets", s.listLinkableDatasets)
	both("GET", "/discovered-workspaces", s.listDiscoveredWorkspaces)
	both("PUT", "/defaults", s.updateDefaults)
	both("POST", "/projects", s.createProject)
	both("GET", "/projects/{id}", s.getProject)
	both("GET", "/projects/{id}/filtered-captures", s.listFilteredCaptures)
	both("PATCH", "/projects/{id}", s.updateProject)
	both("PUT", "/projects/{id}/name", s.updateProject)
	both("PUT", "/projects/{id}/auto-capture", s.toggleCapture)
	both("POST", "/projects/{id}/aliases", s.addAlias)
	both("DELETE", "/projects/{id}", s.deleteProject)
	both("POST", "/projects/{id}/retry", s.projectRetryHandler(s.inbox.RetryFailed, false))
	both("POST", "/projects/{id}/retry-failures", s.projectRetryHandler(s.inbox.retryKnownFailures, true))
	both("POST", "/projects/{id}/reconcile-extractions", s.projectRetryHandler(s.inbox.reconcileUnknownExtractions, true))
	both("POST", "/projects/{id}/dismiss-extraction-reminder", s.dismissProjectExtractionReminder)
	both("GET", "/projects/{id}/code-activity", s.projectCodeActivity)
	both("POST", "/projects/{id}/code-dataset", s.ensureProjectCodeDataset)
	both("POST", "/projects/{id}/code-index", s.triggerProjectCodeIndex)
	both("POST", "/projects/{id}/files/sync", s.syncProjectFiles)
	both("GET", "/projects/{id}/files", s.listProjectFiles)
	both("POST", "/projects/{id}/files/{doc_id}/extract", s.extractProjectFile)
	both("GET", "/activity/pipeline-runs", s.listPipelineRuns)
	handle("PUT /api/projects/{id}/acl", s.projectACL)
	handle("PUT /api/projects/{id}/acl/{agent_id}", s.projectACL)
	handle("PUT /v1/projects/{id}/overrides", s.projectACL)
	handle("DELETE /api/projects/{id}/acl/{agent_id}", s.projectACL)
	handle("GET /api/knowledge", s.knowledge)
	handle("GET /v1/knowledge/recall-events", s.recallEvents)
	handle("GET /v1/knowledge/recalls", s.knowledgeRecalls)
	handle("GET /v1/knowledge/recall-counts", s.knowledgeRecalls)
	both("GET", "/projects/{id}/knowledge", s.knowledge)
	handle("GET /api/knowledge/{ds}/{doc}", s.document)
	handle("GET /api/knowledge/{ds}/{doc}/body", s.document)
	handle("DELETE /api/knowledge/{ds}/{doc}", s.deleteDocument)
	both("GET", "/datasets/{ds}/documents/{doc}", s.document)
	both("GET", "/datasets/{ds}/documents/{doc}/body", s.document)
	handle("GET /api/raw-records", s.rawRecords)
	both("GET", "/projects/{id}/raw-records", s.rawRecords)
	both("GET", "/projects/{id}/raw-records/sessions/{sid}/children", s.rawRecords)
	both("GET", "/raw-records/session-history", s.rawSessionHistory)
	both("GET", "/raw-records/session-message", s.rawSessionMessage)
	both("DELETE", "/projects/{id}/raw-records/sessions/{sid}", s.rawSessionCleanup)
	both("GET", "/projects/{id}/raw-records/sessions/{sid}", s.rawSessionCleanup)
	both("POST", "/projects/{id}/raw-records/sessions/{sid}/extract-qa", s.extractArchivedQA)
	both("GET", "/datasets/{ds}/sessions/{sid}", s.session)
	handle("GET /api/common", s.commonList)
	handle("GET /v1/common/knowledge", s.commonList)
	handle("GET /api/common/{doc}", s.commonDocument)
	handle("POST /api/common", s.saveCommon)
	handle("PATCH /api/common/{doc}", s.saveCommon)
	handle("PUT /api/common/{doc}", s.saveCommon)
	handle("DELETE /api/common/{doc}", s.deleteCommon)
	handle("PUT /api/common/acl/{agent_id}", s.commonACL)
	handle("GET /api/search", s.search)
	handle("POST /api/search", s.search)
	handle("GET /v1/search/metadata", s.search)
	both("GET", "/search/recent", s.searchRecent)
	both("GET", "/graph", s.graph)
	both("PUT", "/tool-graph/settings", s.updateToolGraphSettings)
	both("PUT", "/projects/{id}/tool-graph/settings", s.updateToolGraphSettings)
	both("GET", "/projects/{id}/tool-graph/preview", s.previewToolGraph)
	both("POST", "/projects/{id}/tool-graph", s.startToolGraph)
	both("GET", "/projects/{id}/tool-graph/{operation}", s.getToolGraphJob)
	both("DELETE", "/projects/{id}/tool-graph/{operation}", s.cancelToolGraphJob)
	both("GET", "/generation", s.generation)
	if s.cfg.Unified != nil {
		both("GET", "/generation/state", s.generation)
		both("GET", "/projects/{id}/graph", s.unifiedGraph)
		handle("GET /v1/raw-records", s.rawRecords)
	}
	both("GET", "/generation/snapshot", s.generationSnapshot)
	both("GET", "/generation/agent-models", s.agentModels)
	both("PUT", "/generation/profiles/{id}", s.saveProfile)
	handle("POST /api/generation/profiles", s.saveProfile)
	handle("DELETE /api/generation/profiles/{id}", s.removeProfile)
	handle("POST /v1/generation/profiles/{id}/delete", s.removeProfile)
	handle("POST /api/generation/validate", s.validateProfileSync)
	handle("POST /v1/generation/validations", s.startValidation)
	handle("GET /v1/generation/validations/{op}", s.generationValidation)
	handle("DELETE /v1/generation/validations/{op}", s.cancelGenerationValidation)
	handle("GET /v1/generation/operations/{op}", s.generationOperation)
	handle("GET /v1/generation/handoffs", s.serveHandoffs)
	handle("GET /v1/generation/handoffs/{op}", s.serveHandoffs)
	handle("POST /v1/generation/handoffs", s.activateProfile)
	handle("POST /api/generation/activate", s.activateProfile)
	both("PUT", "/generation/next", s.activateProfile)
	both("GET", "/agents", s.listAgents)
	both("GET", "/connections", s.listConnections)
	both("GET", "/connections/{id}/preview", s.previewConnection)
	both("POST", "/connections/{id}/prepare", s.prepareConnection)
	both("POST", "/connections/{id}/activate", s.activateConnection)
	both("POST", "/connections/{id}/review", s.reviewConnection)
	both("POST", "/connections/{id}/repair-trae-hooks", s.repairTraeHooks)
	// Keep operation IDs in their own route namespace, including "preview".
	operations := http.NewServeMux()
	for _, version := range []string{"/api", "/v1"} {
		operations.HandleFunc("GET "+version+"/connections/operations/{op}", s.getConnectionOperation)
		operations.HandleFunc("POST "+version+"/connections/operations/{op}/reconcile", s.reconcileConnectionOperation)
	}
	both("POST", "/agents", s.connectAgent)
	both("POST", "/agents/{id}/retire", s.retireAgent)
	handle("GET /api/agents/conflicts", s.agentConflicts)
	handle("POST /api/agents/conflicts", s.agentConflicts)
	handle("POST /ingest", s.agentOnly(s.ingest))
	handle("POST /recall", s.agentOnly(s.recall))
	handle("POST /session-end", s.agentOnly(s.sessionEnd))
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

func bearer(r *http.Request) string {
	return agentauth.BearerToken(r)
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

func (s *Server) management(w http.ResponseWriter, r *http.Request) bool {
	authVals := r.Header.Values("Authorization")
	mgmtVals := r.Header.Values("X-Memlane-Management")
	apiKeyVals := r.Header.Values("X-Api-Key")
	if len(authVals) > 1 || len(mgmtVals) > 1 || len(apiKeyVals) > 1 {
		writeError(w, 401, "unauthorized", "management credentials required")
		return false
	}
	var token string
	if len(authVals) == 1 {
		fields := strings.Fields(authVals[0])
		if len(fields) != 2 || !strings.EqualFold(fields[0], "Bearer") {
			writeError(w, 401, "unauthorized", "management credentials required")
			return false
		}
		token = fields[1]
	}
	header := ""
	if len(mgmtVals) == 1 {
		header = strings.TrimSpace(mgmtVals[0])
		if header == "" {
			writeError(w, 401, "unauthorized", "management credentials required")
			return false
		}
	}
	agentKey := ""
	if len(apiKeyVals) == 1 {
		agentKey = strings.TrimSpace(apiKeyVals[0])
		if agentKey == "" {
			writeError(w, 401, "unauthorized", "management credentials required")
			return false
		}
	}
	if token != "" && header != "" && !secretMatch(token, header) {
		writeError(w, 401, "unauthorized", "management credentials required")
		return false
	}
	if agentKey != "" && ((token != "" && !secretMatch(agentKey, token)) || (header != "" && !secretMatch(agentKey, header))) {
		writeError(w, 401, "unauthorized", "management credentials required")
		return false
	}
	if secretMatch(token, s.cfg.ManagementToken) || secretMatch(header, s.cfg.ManagementToken) {
		return true
	}
	if token != "" || header != "" || agentKey != "" {
		if _, code, err := s.matchingAgent(r.Context(), token, header, agentKey); err != nil {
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
		if err != nil {
			writeDomainError(w, err)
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
	if s.cfg.Unified == nil {
		go s.recoverToolGraphBatches(ctx)
	} else {
		l.anchorDone = make(chan struct{})
		go func() {
			defer close(l.anchorDone)
			s.runAnchorChecks(ctx)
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

func (s *Server) beginObserverShutdown() {
	s.observerStopMu.Lock()
	defer s.observerStopMu.Unlock()
	if s.observerStopped {
		return
	}
	if s.observerStop == nil {
		s.observerStop = make(chan struct{})
	}
	s.observerStopped = true
	close(s.observerStop)
}

func (s *Server) isObserverShuttingDown() bool {
	s.observerStopMu.Lock()
	defer s.observerStopMu.Unlock()
	return s.observerStopped
}

func (s *Server) observerStopChan() <-chan struct{} {
	s.observerStopMu.Lock()
	defer s.observerStopMu.Unlock()
	if s.observerStop == nil {
		s.observerStop = make(chan struct{})
	}
	return s.observerStop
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
		s.beginObserverShutdown()
		return errors.Join(s.stopActiveValidations(ctx), s.inbox.Stop(ctx))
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
	s.beginObserverShutdown()
	active := s.beginValidationShutdown()
	httpErr := l.http.Shutdown(ctx)
	valErr := s.waitActiveValidations(ctx, active)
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
