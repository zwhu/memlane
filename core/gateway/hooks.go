package gateway

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"log"
	"maps"
	"net/http"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/zwhu/memlane/core/domain"
	"github.com/zwhu/memlane/core/engine"
	"github.com/zwhu/memlane/core/gateway/recall"
	"github.com/zwhu/memlane/core/gateway/tracepolicy"
	"github.com/zwhu/memlane/core/hooks"
)

type traceGateStatus = tracepolicy.GateStatus

const (
	traceSkipPolicy    = tracepolicy.SkipPolicy
	traceSkipLowSignal = tracepolicy.SkipLowSignal
)

func writeTraceSkip(w http.ResponseWriter, status traceGateStatus) {
	writeJSON(w, http.StatusOK, struct {
		OK       bool            `json:"ok"`
		Accepted bool            `json:"accepted"`
		Status   traceGateStatus `json:"status"`
	}{OK: true, Status: status})
}

func stringField(m map[string]any, key string) string {
	if v, ok := m[key].(string); ok {
		return v
	}
	return ""
}

func dedupeTrimmedStrings(items []string) []string {
	seen := make(map[string]bool, len(items))
	out := make([]string, 0, len(items))
	for _, item := range items {
		trimmed := strings.TrimSpace(item)
		if trimmed == "" || seen[trimmed] {
			continue
		}
		seen[trimmed] = true
		out = append(out, trimmed)
	}
	return out
}

func truncateRunes(s string, maxRunes int) string {
	if maxRunes <= 0 {
		return ""
	}
	count := 0
	for i := range s {
		if count == maxRunes {
			return s[:i]
		}
		count++
	}
	return s
}

const (
	maxPendingPromptSessions = 256
	pendingPromptTTL         = 2 * time.Hour
	maxPendingPromptRunes    = 32000
)

type pendingPrompt struct {
	Prompt     string
	TurnID     string
	PromptTime string
	Provenance hooks.CaptureProvenance
	DatasetIDs []string
	RecordedAt time.Time
}

type sessionPromptKey struct {
	agentID   string
	sessionID string
}

type sessionPromptState struct {
	prompt    pendingPrompt
	updatedAt time.Time
}

type pendingPromptStore struct {
	mu      sync.Mutex
	now     func() time.Time
	entries map[sessionPromptKey]sessionPromptState
	order   []sessionPromptKey
}

func (p *pendingPromptStore) clock() time.Time {
	if p.now != nil {
		return p.now()
	}
	return time.Now()
}

func (p *pendingPromptStore) pruneLocked(now time.Time) {
	p.order = slices.DeleteFunc(p.order, func(key sessionPromptKey) bool {
		state, ok := p.entries[key]
		expired := !ok || now.Sub(state.updatedAt) > pendingPromptTTL || now.Sub(state.prompt.RecordedAt) > pendingPromptTTL
		if expired {
			delete(p.entries, key)
		}
		return expired
	})
}

func promptKey(agentID, sessionID string) sessionPromptKey {
	return sessionPromptKey{agentID: strings.TrimSpace(agentID), sessionID: strings.TrimSpace(sessionID)}
}

func (p *pendingPromptStore) touchLocked(key sessionPromptKey) {
	p.removeFromOrderLocked(key)
	p.order = append(p.order, key)
}

func (p *pendingPromptStore) record(agentID, sessionID string, item pendingPrompt) {
	key := promptKey(agentID, sessionID)
	item.Prompt = strings.TrimSpace(item.Prompt)
	item.DatasetIDs = dedupeTrimmedStrings(item.DatasetIDs)
	if key.agentID == "" || key.sessionID == "" || item.Prompt == "" {
		return
	}
	if utf8.RuneCountInString(item.Prompt) > maxPendingPromptRunes {
		item.Prompt = truncateRunes(item.Prompt, maxPendingPromptRunes)
	}

	p.mu.Lock()
	defer p.mu.Unlock()
	now := p.clock()
	if item.RecordedAt.IsZero() {
		item.RecordedAt = now
	}
	p.pruneLocked(now)
	if p.entries == nil {
		p.entries = make(map[sessionPromptKey]sessionPromptState)
	}
	p.entries[key] = sessionPromptState{prompt: item, updatedAt: now}
	p.touchLocked(key)
	if len(p.order) > maxPendingPromptSessions {
		delete(p.entries, p.order[0])
		p.order[0] = sessionPromptKey{}
		p.order = p.order[1:]
	}
}

func (p *pendingPromptStore) last(agentID, sessionID string) (pendingPrompt, bool) {
	key := promptKey(agentID, sessionID)
	if key.agentID == "" || key.sessionID == "" {
		return pendingPrompt{}, false
	}

	p.mu.Lock()
	defer p.mu.Unlock()
	now := p.clock()
	p.pruneLocked(now)
	state, ok := p.entries[key]
	if !ok {
		return pendingPrompt{}, false
	}
	p.touchLocked(key)
	out := state.prompt
	out.DatasetIDs = slices.Clone(out.DatasetIDs)
	return out, true
}

func (p *pendingPromptStore) clear(agentID, sessionID string) {
	key := promptKey(agentID, sessionID)
	p.mu.Lock()
	defer p.mu.Unlock()
	delete(p.entries, key)
	p.removeFromOrderLocked(key)
}

func (p *pendingPromptStore) removeFromOrderLocked(key sessionPromptKey) {
	if i := slices.Index(p.order, key); i >= 0 {
		p.order = slices.Delete(p.order, i, i+1)
	}
}

type hookScope struct {
	ProjectID string `json:"project_id"`
	Workspace string `json:"workspace"`
	SessionID string `json:"session_id"`
}

func (s *Server) hookProject(ctx context.Context, scope hookScope, agentID string) (domain.Project, error) {
	return s.store.ResolveGatewayProject(ctx, scope.ProjectID, scope.Workspace, sessionBindingKey(agentID, scope.SessionID), scope.SessionID)
}

// captureExtractMode is the persisted inbox policy. Default tasks resolve
// their extraction target from the stored ingest kind.
type captureExtractMode string

const (
	captureExtractDefault captureExtractMode = "default"
)

type inboxPayload struct {
	Content        json.RawMessage    `json:"content"`
	SourceMeta     engine.SourceMeta  `json:"source_meta"`
	UserID         string             `json:"user_id"`
	EngineUserID   string             `json:"engine_user_id,omitempty"`
	ExtractMode    captureExtractMode `json:"extract_mode"`
	IdempotencyKey string             `json:"idempotency_key,omitempty"`
}

type captureRequest struct {
	TraceObservation *hooks.TraceObservation `json:"trace_observation,omitempty"`
	Provenance       hooks.CaptureProvenance `json:"capture_provenance"`
	hookScope
	inboxPayload
	Kind            engine.IngestKind `json:"kind"`
	Mode            string            `json:"mode"`
	MessageID       string            `json:"message_id"`
	TurnID          string            `json:"turn_id"`
	Host            string            `json:"host"`
	CaptureKey      string            `json:"capture_key"`
	ParentSessionID string            `json:"parent_session_id,omitempty"`
	SubagentRole    string            `json:"subagent_role,omitempty"`
	auxiliaryKind   string
	// archiveSession marks a SessionID synthesized only to group a document in
	// the raw archive; it is never published as the memory's source session.
	archiveSession bool
}

func validArchiveContent(kind engine.IngestKind, fields map[string]any) bool {
	names := []string{"time", "question", "answer", "prompt_time"}
	if kind == engine.IngestKindCaptureTrace {
		names = []string{"time", "origin_function", "tool_name", "status", "error_message", "call_id"}
	}
	for _, name := range names {
		if field, present := fields[name]; present {
			if _, ok := field.(string); !ok {
				return false
			}
		}
	}
	return true
}

func decodeIngestJSON(raw []byte, dst any) error {
	var header struct {
		Kind engine.IngestKind `json:"kind"`
	}
	// Unmarshal also validates the entire object and rejects trailing JSON.
	if err := json.Unmarshal(raw, &header); err != nil {
		return err
	}
	if header.Kind != engine.IngestKindCaptureTrace {
		return json.Unmarshal(raw, dst)
	}
	return decodeJSONWithNumbers(raw, dst)
}

func decodeJSONWithNumbers(raw []byte, dst any) error {
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	if err := decoder.Decode(dst); err != nil {
		return err
	}
	if len(bytes.TrimSpace(raw[decoder.InputOffset():])) != 0 {
		return errors.New("unexpected data after JSON value")
	}
	return nil
}

func (s *Server) captureLimits() domain.CaptureLimits {
	return domain.CaptureLimits{
		MaxPendingItems: s.cfg.InboxMaxPendingItems,
		MaxPendingBytes: s.cfg.InboxMaxPendingBytes,
	}
}

func sessionBindingKey(agentID, sessionID string) string {
	// Preserve the composite key used by the legacy registry.
	agent, _ := json.Marshal(agentID)
	session, _ := json.Marshal(sessionID)
	return "[" + string(agent) + ", " + string(session) + "]"
}

func tupleDigest(parts ...string) string {
	raw, _ := json.Marshal(parts)
	return digest(raw)
}

type recallRequest struct {
	Provenance    hooks.CaptureProvenance `json:"capture_provenance"`
	CapturePrompt string                  `json:"capture_prompt"`
	hookScope
	Query                 string            `json:"query"`
	Queries               json.RawMessage   `json:"queries"`
	Q                     string            `json:"q"`
	DatasetIDs            []string          `json:"dataset_ids"`
	Kind                  string            `json:"kind"`
	Scope                 string            `json:"scope"`
	Channel               string            `json:"channel"`
	Limit                 int               `json:"limit"`
	Mode                  engine.SearchMode `json:"mode"`
	Purpose               string            `json:"purpose"`
	IncludeSessionContext bool              `json:"include_session_context"`
	NodeSets              []string          `json:"node_sets"`
	TurnID                string            `json:"turn_id"`
	PromptTime            string            `json:"prompt_time"`
}

const l1ZeroHitRecallHint = "[Memlane: 自动精确匹配未命中；若需核查本项目历史决策或会话细节，请调 MCP recall 附同义词检索]"

var historicalInquiryCues = []string{
	"之前", "上次", "当时", "历史", "为什么", "怎么定", "哪个会话", "哪次",
	"根因", "排查", "采纳", "否决", "废弃", "升到", "哪个版本",
	"prior", "previous", "earlier session", "why did we", "root cause",
}

func hasHistoricalInquiryCue(prompt string) bool {
	lower := strings.ToLower(strings.TrimSpace(prompt))
	if lower == "" {
		return false
	}
	for _, cue := range historicalInquiryCues {
		if strings.Contains(lower, cue) {
			return true
		}
	}
	return false
}

func resolveRecallMode(raw engine.SearchMode, kind, scope string) (engine.SearchMode, bool) {
	if strings.EqualFold(strings.TrimSpace(kind), "code") || strings.EqualFold(strings.TrimSpace(scope), "code") {
		return "", false
	}
	mode := engine.SearchMode(strings.TrimSpace(string(raw)))
	if mode == "" || mode == engine.SearchModeChunks {
		return engine.SearchModeChunks, true
	}
	return "", false
}

func validRecallPurpose(purpose string) bool {
	switch purpose {
	case "", "precompact", "compact_restore":
		return true
	default:
		return false
	}
}

func (s *Server) recallScopes(ctx context.Context, req recallRequest, agent domain.Agent) (recall.ResolveOutput, string, error) {
	in := recall.ResolveInput{
		Store: s.store, Agent: agent, DatasetIDs: req.DatasetIDs,
		Explicit: req.hookScope != (hookScope{}),
	}
	var projectID string
	if in.Explicit {
		p, err := s.hookProject(ctx, req.hookScope, agent.ID)
		if err != nil {
			return recall.ResolveOutput{}, "", err
		}
		in.Projects, projectID = []domain.Project{p}, p.ID
	}
	resolved, err := recall.ResolveScopes(ctx, in)
	return resolved, projectID, err
}

func projectScopeDatasets(scopes []engine.Scope, commonDatasetID string) []string {
	datasets := make([]string, 0, len(scopes))
	common := false
	for _, scope := range scopes {
		switch scope.DatasetID {
		case "":
		case commonDatasetID:
			common = true
		default:
			datasets = append(datasets, scope.DatasetID)
		}
	}
	if len(datasets) == 0 && common {
		return dedupeTrimmedStrings([]string{commonDatasetID})
	}
	return dedupeTrimmedStrings(datasets)
}

func promptMatchesScopes(promptDatasets []string, scopes []engine.Scope, commonDatasetID string) bool {
	if len(promptDatasets) == 0 {
		return false
	}
	allowed := make(map[string]bool, len(scopes))
	for _, ds := range projectScopeDatasets(scopes, commonDatasetID) {
		allowed[ds] = true
	}
	return slices.ContainsFunc(promptDatasets, func(ds string) bool { return allowed[ds] })
}

type sessionOwnership uint8

const (
	sessionOwnershipUnknown sessionOwnership = iota
	sessionOwnershipAuthorized
	sessionOwnershipConflict
)

func sessionBindingMatchesSession(sessionKey, sessionID string) bool {
	return sessionKey == sessionID || domain.SessionIDForBindingKey(sessionKey) == sessionID
}

// verifyAuthorizedSession checks whether sessionID belongs to an authorized project dataset in scopes
// and has no conflicting ownership in an unauthorized dataset before allowing session-scoped reads.
func (s *Server) verifyAuthorizedSession(ctx context.Context, agent domain.Agent, sessionID string, scopes []engine.Scope, commonDatasetID string) (sessionOwnership, string) {
	sid := strings.TrimSpace(sessionID)
	if sid == "" || len(scopes) == 0 {
		return sessionOwnershipUnknown, ""
	}
	commonNorm := domain.CatalogIdentityKey(commonDatasetID)
	allowed := make(map[string]bool, len(scopes))
	for _, scope := range scopes {
		norm := domain.CatalogIdentityKey(scope.DatasetID)
		if norm != "" && norm != commonNorm {
			allowed[norm] = true
		}
	}
	if len(allowed) == 0 {
		return sessionOwnershipUnknown, ""
	}

	encodedSession, _ := json.Marshal(sid)
	evidence, err := s.store.ReadSessionScopeEvidence(ctx, sid, string(encodedSession)+"]")
	if err != nil {
		log.Printf("gateway recall session ownership lookup: %s", sanitizeError(err))
		return sessionOwnershipConflict, ""
	}
	var authorized, catalogAuthorized, hasRemovedProjectResidual bool
	var catalogUserID string
	for _, owner := range evidence {
		inScope := allowed[owner.DatasetID]
		switch owner.Kind {
		case "binding":
			if !sessionBindingMatchesSession(owner.BindingKey, sid) {
				continue
			}
			if !inScope {
				return sessionOwnershipConflict, ""
			}
			authorized = true
		case "removed":
			hasRemovedProjectResidual = hasRemovedProjectResidual || owner.DatasetID != "" && !inScope
		default:
			if !inScope {
				if owner.ActiveDataset {
					return sessionOwnershipConflict, ""
				}
				hasRemovedProjectResidual = hasRemovedProjectResidual || owner.DatasetID != ""
				continue
			}
			authorized = true
			if owner.Kind == "catalog" {
				catalogAuthorized = true
				if catalogUserID == "" && (owner.AgentID == agent.ID || owner.AgentID == "" && owner.UserID == agent.PrincipalID) {
					catalogUserID = strings.TrimSpace(owner.UserID)
				}
			}
		}
	}

	if hasRemovedProjectResidual && !catalogAuthorized {
		// Historical receipts/inbox rows from a removed project dataset share this session_id.
		// Degrade to Unknown so normal recall still succeeds, while disabling session-scoped
		// cache.db reads that could otherwise pull context from the removed dataset.
		return sessionOwnershipUnknown, ""
	}
	if authorized {
		return sessionOwnershipAuthorized, catalogUserID
	}
	return sessionOwnershipUnknown, ""
}

const defaultRecentArchiveMaxChars = 2400

func isCompactionRecallPurpose(purpose string) bool {
	return recall.IsCompactionPurpose(purpose)
}

func (s *Server) authorizedRecentArchive(ctx context.Context, agent domain.Agent, sid string, scopes []engine.Scope, commonDatasetID string) ([]archivedSessionQA, bool) {
	var found bool
	var history []archivedSessionQA
	userID := agent.PrincipalID
	if userID == "" {
		userID = agent.ID
	}
	seen := make(map[string]bool, len(scopes))
	for _, rawDS := range projectScopeDatasets(scopes, commonDatasetID) {
		ds := domain.CatalogIdentityKey(rawDS)
		if seen[ds] {
			continue
		}
		seen[ds] = true
		exists, err := s.store.HasManagedArchivedSession(ctx, ds, sid)
		if err != nil {
			return nil, true
		}
		if !exists {
			continue
		}
		if found {
			return nil, true
		}
		found = true
		items, err := s.recentArchivedQA(ctx, ds, sid, agent.ID, userID)
		if err != nil {
			return nil, true
		}
		history = items
	}
	return history, found
}

func formatArchivedTurn(qa sessionQA) string {
	return "User: " + truncateRunes(qa.Question, 500) + "\nAgent: " + truncateRunes(qa.Answer, 800)
}

func formatOversizedLatestTurn(qa sessionQA, maxChars int) string {
	const userPrefix, agentPrefix = "User: ", "\nAgent: "
	const suffix = "… [truncated]"
	const overhead = len(userPrefix) + len(agentPrefix)
	suffixRunes := utf8.RuneCountInString(suffix)
	if maxChars <= overhead+suffixRunes {
		return truncateRunes(userPrefix+qa.Question+agentPrefix+qa.Answer, maxChars)
	}
	withSuffix := func(value string, limit int) string {
		if utf8.RuneCountInString(value) <= limit {
			return value
		}
		return truncateRunes(value, max(limit-suffixRunes, 0)) + suffix
	}
	question := withSuffix(qa.Question, min(800, maxChars-overhead-suffixRunes))
	return userPrefix + question + agentPrefix + withSuffix(qa.Answer, maxChars-overhead-utf8.RuneCountInString(question))
}

func formatRecentArchiveWithBudget(history []archivedSessionQA, maxChars int) string {
	if len(history) == 0 || maxChars <= 0 {
		return ""
	}
	selected := make([]string, 0, len(history))
	used := 0
	for i := 0; i < len(history); i++ {
		block := formatArchivedTurn(history[i].QA)
		blockRunes := utf8.RuneCountInString(block)
		sepRunes := 0
		if len(selected) > 0 {
			sepRunes = 1
		}
		if used+sepRunes+blockRunes > maxChars {
			if i == 0 {
				selected = append(selected, formatOversizedLatestTurn(history[i].QA, maxChars))
			}
			break
		}
		selected = append(selected, block)
		used += sepRunes + blockRunes
	}
	slices.Reverse(selected)
	return strings.TrimSpace(strings.Join(selected, "\n"))
}

func (s *Server) resolveCompactQuery(_ context.Context, agent domain.Agent, sessionID string, scopes []engine.Scope, commonDatasetID string, ownership sessionOwnership, _ string, archivedHistory []archivedSessionQA, archivePresent bool) string {
	sid := strings.TrimSpace(sessionID)
	if sid == "" || ownership == sessionOwnershipConflict && len(archivedHistory) == 0 {
		return ""
	}
	if last, ok := s.prompts.last(agent.ID, sid); ok && strings.TrimSpace(last.Prompt) != "" &&
		promptMatchesScopes(last.DatasetIDs, scopes, commonDatasetID) {
		return strings.TrimSpace(last.Prompt)
	}
	if archivePresent {
		for _, item := range archivedHistory {
			if item.QA.Question != "" {
				return truncateRunes(item.QA.Question, 1000)
			}
		}
	}
	return ""
}

func (s *Server) recall(w http.ResponseWriter, r *http.Request, agent domain.Agent) {
	var req recallRequest
	if !decodeJSON(w, r, s.cfg.MaxBodyBytes, &req) {
		return
	}
	if req.Query == "" {
		req.Query = req.Q
	}
	if req.Channel == "" {
		req.Channel = "automatic"
	}
	req.Purpose = strings.TrimSpace(req.Purpose)
	if req.Channel != "automatic" && req.Channel != "explicit" {
		writeError(w, 400, "invalid_recall", "query and valid recall channel required")
		return
	}
	if !validRecallPurpose(req.Purpose) {
		writeError(w, 400, "invalid_recall", "unsupported recall purpose")
		return
	}
	mode, validMode := resolveRecallMode(req.Mode, req.Kind, req.Scope)
	if !validMode {
		writeError(w, 400, "invalid_recall", "unsupported recall mode")
		return
	}
	query := strings.TrimSpace(req.Query)
	expandedQueries, err := recall.ParseExpandedQueries(query, req.Queries)
	if err != nil {
		writeError(w, 400, "invalid_recall", "queries must be an array of up to 4 strings (max 512 runes each)")
		return
	}
	if req.Purpose == "" && query == "" {
		writeError(w, 400, "invalid_recall", "query and valid recall channel required")
		return
	}
	ctx := r.Context()
	s.registryMu.Lock()
	resolved, resolvedProjectID, err := s.recallScopes(ctx, req, agent)
	var staleReadDenial *agentHookErrorRecord
	if errors.Is(err, domain.ErrNotFound) {
		s.observeUnassociatedWorkspace(ctx, req.hookScope, agent, "hook_recall")
	} else if resolvedProjectID != "" {
		if errors.Is(err, domain.ErrForbidden) {
			acl, aclErr := s.store.EvaluateProjectACL(ctx, resolvedProjectID, agent.ID)
			if errors.Is(aclErr, domain.ErrForbidden) || (aclErr == nil && acl.Access != domain.AccessRead && acl.Access != domain.AccessMaintain) {
				s.recordHookError(agent.ID, "recall", "dataset_read_denied", "dataset_read_denied", resolvedProjectID)
			}
		} else if err == nil {
			if rec := s.getHookErrors(agent.ID).recall; rec != nil && rec.ProjectID == resolvedProjectID {
				staleReadDenial = rec
			}
		}
	}
	s.registryMu.Unlock()
	if errors.Is(err, domain.ErrForbidden) || errors.Is(err, domain.ErrNotFound) {
		writeError(w, 403, "dataset_read_denied", "dataset read access required")
		return
	}
	if writeDomainError(w, err) {
		return
	}
	authScopes, commonDatasetID := resolved.Scopes, resolved.CommonDatasetID
	scopes := make([]engine.Scope, 0, len(authScopes))
	for _, sc := range authScopes {
		scopes = append(scopes, sc.Scope)
	}
	resp := map[string]any{
		"ok": true, "event_id": "", "channel": req.Channel,
		"scopes": scopes, "common_included": resolved.CommonIncluded,
	}
	ownership, sessionUserID := s.verifyAuthorizedSession(ctx, agent, req.SessionID, scopes, commonDatasetID)
	var archivedHistory []archivedSessionQA
	var archivePresent bool
	if sid := strings.TrimSpace(req.SessionID); sid != "" {
		archivedHistory, archivePresent = s.authorizedRecentArchive(ctx, agent, sid, scopes, commonDatasetID)
	}
	scopeDatasets := projectScopeDatasets(scopes, commonDatasetID)
	canTrackSession := ownership != sessionOwnershipConflict || len(archivedHistory) > 0
	if query == "" {
		query = s.resolveCompactQuery(ctx, agent, req.SessionID, scopes, commonDatasetID, ownership, sessionUserID, archivedHistory, archivePresent)
		if query == "" {
			s.clearHookErrorIfSame(agent.ID, staleReadDenial)
			resp["hits"], resp["context"], resp["partial"] = []engine.SearchHit{}, "", false
			writeJSON(w, 200, resp)
			return
		}
		// The length was already validated before resolving scopes.
		expandedQueries, _ = recall.NormalizeExpandedQueries(query, expandedQueries)
	} else if req.Purpose == "" && strings.TrimSpace(req.SessionID) != "" && canTrackSession {
		s.prompts.record(agent.ID, req.SessionID, pendingPrompt{
			Prompt: query,
			TurnID: strings.TrimSpace(req.TurnID), PromptTime: strings.TrimSpace(req.PromptTime), Provenance: req.Provenance,
			DatasetIDs: scopeDatasets,
		})
	}
	isOrdinaryHook := req.Channel == "automatic" && req.Purpose == ""
	// Mem0-style first-eligible-turn recall: the prompt was recorded above so
	// Stop capture still recovers it; later ordinary turns skip the engine.
	firstRecallSID := strings.TrimSpace(req.SessionID)
	if isOrdinaryHook && firstRecallSID != "" {
		alreadyRecalled := s.firstRecall.hasAll(agent.ID, firstRecallSID, scopeDatasets) ||
			archivePresent && archivedHistoryHasEligiblePrompt(archivedHistory)
		if alreadyRecalled || trivialHookPrompt(query) {
			s.clearHookErrorIfSame(agent.ID, staleReadDenial)
			resp["hits"], resp["context"], resp["partial"] = []engine.SearchHit{}, "", false
			writeJSON(w, 200, resp)
			return
		}
	}
	defaultLimit, maxLimit := 30, 50
	if isOrdinaryHook {
		defaultLimit, maxLimit = 5, 5
	}
	limit := req.Limit
	if limit < 1 {
		limit = defaultLimit
	}
	limit = min(limit, maxLimit)
	searchCtx, cancel := context.WithTimeout(ctx, s.cfg.SearchTimeout)
	defer cancel()
	kind := req.Kind
	if isOrdinaryHook {
		kind = "distilled"
	} else if kind == "" && strings.EqualFold(req.Scope, "code") {
		kind = "code"
	}
	nodeSets := dedupeTrimmedStrings(req.NodeSets)
	sessionContextAllowed := req.IncludeSessionContext && isCompactionRecallPurpose(req.Purpose)
	attachRecentArchive := sessionContextAllowed && archivePresent && len(archivedHistory) > 0
	searchSessionID := ""
	includeSessionCtx := false
	if ownership == sessionOwnershipAuthorized {
		searchSessionID = strings.TrimSpace(req.SessionID)
		includeSessionCtx = sessionContextAllowed && searchSessionID != "" && !archivePresent
	}
	var suppressedEntryIDs map[string]struct{}
	if attachRecentArchive {
		suppressedEntryIDs = make(map[string]struct{}, len(archivedHistory))
		for _, item := range archivedHistory {
			if item.EntryID != "" {
				suppressedEntryIDs[item.EntryID] = struct{}{}
			}
		}
	}
	suppressCurrentSessionRaw := attachRecentArchive || includeSessionCtx
	hitFilter := func(raw []engine.SearchHit) []engine.SearchHit {
		return recall.FilterHitsForSession(raw, req.SessionID, req.Purpose, suppressCurrentSessionRaw, suppressedEntryIDs)
	}
	started := time.Now()
	out, err := recall.Execute(searchCtx, recall.SearchOptions{
		Engine:                s.cfg.Engine,
		Scopes:                authScopes,
		Query:                 query,
		Queries:               expandedQueries,
		Mode:                  mode,
		Limit:                 limit,
		Kind:                  kind,
		NodeSets:              nodeSets,
		SessionID:             searchSessionID,
		IncludeSessionContext: includeSessionCtx,
		StrictHookRelevance:   isOrdinaryHook,
		HitFilter:             hitFilter,
	})
	logSlowOrTimedOutSearch("hook_recall", mode, len(authScopes), started, err)
	if writeEngineError(w, err) {
		return
	}
	// Access and dataset bindings can change while the engine is searching.
	current, _, err := s.recallScopes(ctx, req, agent)
	if err != nil && !errors.Is(err, domain.ErrForbidden) && !errors.Is(err, domain.ErrNotFound) {
		writeDomainError(w, err)
		return
	}
	for _, scope := range authScopes {
		if !slices.Contains(current.Scopes, scope) {
			writeError(w, 403, "dataset_read_denied", "dataset read access required")
			return
		}
	}
	hits := out.Hits
	contextText := recall.FormatContext(hits, recall.FormatOptions{
		CommonDatasetID: commonDatasetID,
		SessionID:       req.SessionID,
		Channel:         req.Channel,
		Purpose:         req.Purpose,
	})
	if isOrdinaryHook && len(hits) == 0 && contextText == "" && hasHistoricalInquiryCue(query) {
		probeOut, probeErr := recall.Execute(searchCtx, recall.SearchOptions{
			Engine:              s.cfg.Engine,
			Scopes:              authScopes,
			Query:               query,
			Mode:                mode,
			Limit:               5,
			NodeSets:            nodeSets,
			SessionID:           searchSessionID,
			StrictHookRelevance: false,
			HitFilter:           hitFilter,
		})
		if probeErr == nil && len(probeOut.Hits) > 0 {
			contextText = l1ZeroHitRecallHint
		}
	}
	if attachRecentArchive {
		if localContext := formatRecentArchiveWithBudget(archivedHistory, defaultRecentArchiveMaxChars); localContext != "" {
			contextText = strings.TrimSpace(contextText + "\n\nRecent session history\n" + localContext)
		}
	}
	if isOrdinaryHook && firstRecallSID != "" && canTrackSession {
		s.firstRecall.mark(agent.ID, firstRecallSID, scopeDatasets)
	}
	event := domain.RecallEventInput{
		AgentID: agent.ID,
		EventID: rand.Text(),
		Channel: req.Channel,
		Queries: recall.CanonicalAuditQueries(query, expandedQueries),
	}
	if sid := strings.TrimSpace(req.SessionID); sid != "" && canTrackSession {
		event.SessionID = sid
		event.UserID = firstNonEmptyString(sessionUserID, agent.PrincipalID, agent.ID)
	}
	if len(scopeDatasets) == 1 {
		event.ProjectDatasetID = scopeDatasets[0]
	}
	for _, hit := range hits {
		event.Hits = append(event.Hits, domain.RecallHit{DatasetID: hit.DatasetID, DocumentID: hit.DocumentID})
	}
	if _, err := s.store.RecordRecallQuery(ctx, event); err != nil {
		log.Printf("gateway recall record query: %s", sanitizeError(err))
	} else if len(hits) > 0 {
		resp["event_id"] = event.EventID
	}
	if sid := strings.TrimSpace(req.SessionID); sid != "" && canTrackSession && len(hits) > 0 {
		s.registerAnchorAdoption(ctx, agent.ID, sid, event.EventID, scopeDatasets, hits)
	}
	resp["hits"], resp["context"], resp["partial"] = hits, contextText, out.Partial
	if len(out.ScopeErrors) > 0 {
		resp["scope_errors"] = out.ScopeErrors
	}
	s.clearHookErrorIfSame(agent.ID, staleReadDenial)
	writeJSON(w, 200, resp)
}

type sessionEndRequest struct {
	hookScope
	Host       string   `json:"host"`
	Mode       string   `json:"mode"`
	ArchiveIDs []string `json:"archive_ids,omitempty"`
}

func authorizedHits(hits []engine.SearchHit, scopes []engine.Scope, limit int) []engine.SearchHit {
	datasets := make(map[string]bool, len(scopes))
	for _, scope := range scopes {
		datasets[scope.DatasetID] = true
	}
	seen := make(map[[2]string]bool)
	result := make([]engine.SearchHit, 0)
	for _, hit := range hits {
		key := [2]string{hit.DatasetID, hit.DocumentID}
		if !datasets[hit.DatasetID] || hit.DocumentID == "" || seen[key] {
			continue
		}
		result = append(result, hit)
		seen[key] = true
		if len(result) == limit {
			break
		}
	}
	return result
}

func (s *Server) writableHookProject(w http.ResponseWriter, r *http.Request, scope hookScope, agent domain.Agent, script string) (domain.Project, bool) {
	ctx := r.Context()
	project, err := s.hookProject(ctx, scope, agent.ID)
	if errors.Is(err, domain.ErrNotFound) || err == nil && project.DatasetID == "" {
		s.observeUnassociatedWorkspace(ctx, scope, agent, "hook_"+script)
		writeError(w, http.StatusForbidden, "project_access_denied", "managed project required")
		return project, false
	}
	if writeDomainError(w, err) {
		return project, false
	}
	if recall.IsProtectedProject(project) {
		s.recordHookError(agent.ID, script, "project_write_denied", "project_protected", project.ID)
		writeError(w, http.StatusForbidden, "project_protected", "host capture is disabled for protected projects")
		return project, false
	}
	return project, true
}

func (s *Server) authorizeHookCapture(w http.ResponseWriter, r *http.Request, p domain.Project, agent domain.Agent, script string, manual bool) (domain.EffectiveACL, bool) {
	acl, ok := s.requireHookMaintainAccess(w, r, p, agent, script)
	if !ok || manual || acl.CanCapture {
		return acl, ok
	}
	s.recordHookError(agent.ID, script, "project_disabled", "capture_paused", p.ID)
	writeJSON(w, http.StatusForbidden, map[string]any{"error": "capture_paused", "message": "automatic capture is paused",
		"capture_scope": acl.CaptureScope, "project_auto_capture": acl.ProjectAutoCapture, "auto_capture_version": acl.AutoCaptureVersion})
	return acl, false
}

func captureQAContextDate(fields map[string]any) string {
	contextFields, _ := fields["context"].(map[string]any)
	if encoded, ok := fields["context"].(string); ok && json.Unmarshal([]byte(encoded), &contextFields) != nil {
		contextFields = nil
	}
	for _, stamp := range []string{stringField(contextFields, "date"), stringField(fields, "prompt_time"), stringField(fields, "time")} {
		if day := domain.LocalCalendarDate(stamp, time.Local); day != "" {
			return day
		}
	}
	return time.Now().Format(time.DateOnly)
}

func (s *Server) ingest(w http.ResponseWriter, r *http.Request, agent domain.Agent) {
	var req captureRequest
	if !decodeJSONObject(w, r, s.cfg.MaxBodyBytes, &req, decodeIngestJSON) {
		return
	}
	ctx := r.Context()
	store := s.store
	req.SessionID = firstNonEmptyString(req.SessionID, req.SourceMeta.SessionID)
	adoptionSID := strings.TrimSpace(req.SessionID)
	s.registryMu.Lock()
	defer s.registryMu.Unlock()
	p, ok := s.writableHookProject(w, r, req.hookScope, agent, "ingest")
	if !ok {
		return
	}
	automatic := !manualCapture(r, req.Mode)
	acl, ok := s.authorizeHookCapture(w, r, p, agent, "ingest", !automatic)
	if !ok {
		s.turnReads.clearAgentDataset(agent.ID, p.DatasetID)
		return
	}
	if req.Kind == "" {
		req.Kind = engine.IngestKindCaptureQA
	}
	if req.ExtractMode != "" && req.ExtractMode != captureExtractDefault {
		writeError(w, http.StatusBadRequest, "invalid_extract_mode", "unsupported extract_mode")
		return
	}
	var content any
	err := decodeJSONWithNumbers(req.Content, &content)
	fields, object := content.(map[string]any)
	switch req.Kind {
	case engine.IngestKindCaptureQA, engine.IngestKindCaptureTrace:
		if err != nil || !object || !validArchiveContent(req.Kind, fields) {
			writeError(w, http.StatusBadRequest, "invalid_content", "capture content must be a message object")
			return
		}
	case engine.IngestKindDocument:
		if body, ok := content.(string); err != nil || !ok || strings.TrimSpace(body) == "" {
			writeError(w, http.StatusBadRequest, "invalid_content", "document content required")
			return
		}
	default:
		writeError(w, http.StatusBadRequest, "invalid_kind", "unsupported ingest kind")
		return
	}
	if req.Kind == engine.IngestKindCaptureTrace && automatic && hooks.IsSelfCaptureTool(tracepolicy.ToolName(fields)) {
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "accepted": false, "status": "skipped_self_tool"})
		return
	}
	req.archiveSession = req.Kind == engine.IngestKindDocument && strings.TrimSpace(req.SessionID) == ""
	req.SessionID = firstNonEmptyString(req.SessionID, agent.ID)
	if req.Kind == engine.IngestKindCaptureQA && strings.TrimSpace(stringField(fields, "question")) == "" && strings.TrimSpace(stringField(fields, "answer")) != "" {
		prompt, found := s.prompts.last(agent.ID, req.SessionID)
		turn := firstNonEmptyString(req.TurnID, stringField(fields, "turn_id"))
		if !found || !slices.Contains(prompt.DatasetIDs, p.DatasetID) || turn != "" && prompt.TurnID != "" && prompt.TurnID != turn {
			if found && turn != "" && prompt.TurnID != "" && prompt.TurnID != turn {
				s.turnReads.discardTurnSlotOnly(agent.ID, req.SessionID, p.DatasetID, turn)
			} else {
				s.turnReads.discardTurn(agent.ID, req.SessionID, p.DatasetID, turn)
			}
			writeJSON(w, http.StatusOK, map[string]any{"ok": true, "accepted": false, "status": "skipped_missing_question",
				"project_id": p.ID, "dataset_id": p.DatasetID})
			return
		}
		if automatic && req.Host == hooks.HostCodex && agent.Kind == hooks.HostCodex &&
			turn != "" && prompt.TurnID == turn && req.MessageID != "" &&
			req.Provenance.Transcript == "null" && !req.Provenance.ExplicitSource && !req.Provenance.Incomplete &&
			prompt.Provenance.Transcript == "null" && !prompt.Provenance.ExplicitSource &&
			firstNonEmptyString(req.UserID, agent.PrincipalID, agent.ID) == firstNonEmptyString(agent.PrincipalID, agent.ID) {
			req.auxiliaryKind = tracepolicy.CodexAuxiliaryRule(prompt.Prompt, stringField(fields, "answer"))
		}
		fields["question"] = prompt.Prompt
		if stringField(fields, "prompt_time") == "" && prompt.PromptTime != "" {
			fields["prompt_time"] = prompt.PromptTime
		}
	}
	if req.Kind == engine.IngestKindCaptureQA && strings.TrimSpace(req.SourceMeta.ContextDate) == "" {
		req.SourceMeta.ContextDate = captureQAContextDate(fields)
	}
	req.ParentSessionID = firstNonEmptyString(req.ParentSessionID, stringField(req.SourceMeta.ExternalMetadata, "parent_session_id"))
	req.SubagentRole = firstNonEmptyString(req.SubagentRole, stringField(req.SourceMeta.ExternalMetadata, "subagent_role"))
	if req.ParentSessionID == req.SessionID {
		req.ParentSessionID, req.SubagentRole = "", ""
	}
	credentials := req
	credentials.Kind = engine.IngestKindCaptureQA
	if req.Kind == engine.IngestKindCaptureTrace {
		if observation := tracepolicy.HookObservation(req.TraceObservation, agent.Kind); observation != nil && observation.CallID != "" {
			req.MessageID = firstNonEmptyString(req.MessageID, "tool:"+observation.CallID)
		}
		normalized := maps.Clone(fields)
		command, uncertainExit := tracepolicy.NormalizeAdmission(req.MessageID, req.TraceObservation, normalized, agent.Kind)
		// Adoption is observed before the skip policies: a successful read of a
		// recalled memory's anchored file is low-signal for capture, yet it is
		// exactly the evidence that the memory was used.
		s.observeAnchorAdoption(ctx, agent, p, adoptionSID, normalized, command)
		if p.AutoCapture && acl.CanCapture {
			if req.ParentSessionID != "" {
				s.turnReads.recordParentSession(agent.ID, req.SessionID, p.DatasetID, req.ParentSessionID)
			}
			traceTurnID := firstNonEmptyString(req.TurnID, stringField(normalized, "turn_id"))
			if adoptionTraceFailed(normalized) {
				s.turnReads.recordError(agent.ID, req.SessionID, p.DatasetID, traceTurnID)
			} else {
				aliases := s.cachedProjectAliases(p)
				defaultCWD := ""
				if ws := strings.TrimSpace(req.Workspace); filepath.IsAbs(ws) {
					defaultCWD = ws
				} else if len(aliases) == 1 && tracepolicy.IsDirectReadTool(tracepolicy.ToolName(normalized)) {
					defaultCWD = aliases[0]
				}
				readPaths := tracepolicy.ExtractTraceDirectReadPaths(normalized, command, defaultCWD, func(rawPath, cwd string) (string, bool) {
					return domain.ProjectRelativeReadPath(rawPath, cwd, aliases)
				})
				if len(readPaths) > 0 {
					s.turnReads.recordReads(agent.ID, req.SessionID, p.DatasetID, traceTurnID, readPaths)
				}
				if hookDebugLoggingEnabled() {
					toolName := tracepolicy.ToolName(normalized)
					log.Printf("hook trace read diagnostic: host=%s tool=%q canonical=%q shell=%t direct_read=%t read_count=%d param_keys=%v",
						agent.Kind, toolName, hooks.CanonicalToolName(toolName),
						hooks.IsShellTraceTool(toolName), tracepolicy.IsDirectReadTool(toolName),
						len(readPaths), sanitizedParamKeys(normalized))
				}
			}
		}
		if automatic {
			defaults, err := store.GetRegistryDefaults(ctx)
			if writeDomainError(w, err) {
				return
			}
			if !acl.CanAutoProcess || !computeToolEvidenceSettings(defaults.ToolEvidenceJSON, &p.ToolEvidenceJSON).Effective {
				writeTraceSkip(w, traceSkipPolicy)
				return
			}
		}
		hostMatches := req.Host == "" || tracepolicy.AdmissionHost(req.Host) == tracepolicy.AdmissionHost(agent.Kind)
		if automatic && hostMatches && tracepolicy.LowSignalAutoTrace(agent.Kind, normalized, command, uncertainExit) {
			s.touchSessionExtractSchedule(ctx, p.DatasetID, req.SessionID, agent.ID, firstNonEmptyString(req.UserID, agent.PrincipalID, agent.ID))
			writeTraceSkip(w, traceSkipLowSignal)
			return
		}
		if s.filterCapture(w, ctx, credentials, agent, p, tracepolicy.PrivacySupplements(normalized, tracepolicy.HookObservation(req.TraceObservation, agent.Kind), command)) {
			return
		}
		if firstNonEmptyString(req.CaptureKey, req.IdempotencyKey, req.MessageID) == "" {
			canonical, err := json.Marshal(content)
			if writeDomainError(w, err) {
				return
			}
			req.CaptureKey = digest(canonical)
		}
		fields = tracepolicy.RetainWithCommand(normalized, command)
	}
	qaTurnID := ""
	if req.Kind == engine.IngestKindCaptureQA {
		qaTurnID = firstNonEmptyString(req.TurnID, stringField(fields, "turn_id"))
	}
	if s.filterCapture(w, ctx, req, agent, p, content) {
		if req.Kind == engine.IngestKindCaptureQA {
			s.turnReads.discardTurn(agent.ID, req.SessionID, p.DatasetID, qaTurnID)
		}
		return
	}
	if s.filterCapture(w, ctx, credentials, agent, p, []any{req.SourceMeta.ExternalMetadata, req.SourceMeta.ContextDate, req.SourceMeta.NodeSet, req.UserID, req.ParentSessionID, req.SubagentRole, req.SessionID, req.MessageID}) {
		if req.Kind == engine.IngestKindCaptureQA {
			s.turnReads.discardTurn(agent.ID, req.SessionID, p.DatasetID, qaTurnID)
		}
		return
	}
	req.Content, err = json.Marshal(content)
	if writeDomainError(w, err) {
		if req.Kind == engine.IngestKindCaptureQA {
			s.turnReads.discardTurn(agent.ID, req.SessionID, p.DatasetID, qaTurnID)
		}
		return
	}
	req.EngineUserID = ""
	var readDelta domain.ReadPathDelta
	if req.Kind == engine.IngestKindCaptureQA {
		if req.auxiliaryKind != "" {
			known, err := s.store.KnownCaptureSource(ctx, p.DatasetID, req.SessionID)
			if writeDomainError(w, err) {
				return
			}
			if known || req.ParentSessionID != "" || req.SubagentRole != "" {
				req.auxiliaryKind = ""
			}
		}
		if req.auxiliaryKind != "" || !p.AutoCapture || !acl.CanCapture {
			s.turnReads.discardTurn(agent.ID, req.SessionID, p.DatasetID, qaTurnID)
		} else {
			readDelta = s.turnReads.consumeTurn(agent.ID, req.SessionID, p.DatasetID, qaTurnID)
			if mentioned := extractPromptMentionedDocPaths(agent.Kind, stringField(fields, "question"), s.cachedProjectAliases(p)); len(mentioned) > 0 {
				for _, mp := range mentioned {
					if !slices.Contains(readDelta.ReadPaths, mp) {
						readDelta.ReadPaths = append(readDelta.ReadPaths, mp)
					}
				}
				if hookDebugLoggingEnabled() {
					log.Printf("hook qa mention diagnostic: host=%s mention_count=%d total_reads=%d",
						agent.Kind, len(mentioned), len(readDelta.ReadPaths))
				}
			}
		}
	}
	task, key, purpose, deduplicated, err := s.enqueueCaptureWithReads(ctx, req, agent, p, fields, automatic, false, readDelta)
	if errors.Is(err, domain.ErrConflict) {
		writeError(w, http.StatusConflict, "capture_conflict", "capture key already has different content")
		return
	}
	if writeDomainError(w, err) {
		return
	}
	if !readDelta.Empty() {
		s.BumpDocReadsGen(p.DatasetID)
	}
	s.clearHookErrorForProjectAgent(p.ID, agent.ID)
	status := http.StatusAccepted
	if deduplicated {
		status = http.StatusOK
	} else {
		if req.Kind == engine.IngestKindCaptureQA && adoptionSID != "" {
			// Each newly accepted QA turn narrows the anchor adoption window.
			s.adoption.tickTurn(agent.ID, adoptionSID, p.DatasetID)
		}
		s.PublishEvent("session_updated", p.ID, p.DatasetID)
		s.PublishEvent("queue_updated", p.ID, p.DatasetID)
	}
	reply := map[string]any{"ok": true, "accepted": true, "archived": true, "task_id": task,
		"capture_key": key, "dataset_id": p.DatasetID, "project_id": p.ID, "delivery_purpose": purpose, "deduplicated": deduplicated}
	if purpose == "archive_only" {
		archiveID, err := store.CaptureArchiveID(ctx, task, agent.ID)
		if writeDomainError(w, err) {
			return
		}
		reply["archive_id"], reply["status"] = archiveID, "archived_only"
	} else {
		reply["inbox_id"], reply["status"] = task, "pending"
	}
	writeJSON(w, status, reply)
}

func isArchiveOnlySubagent(parentSessionID, subagentRole string) bool {
	parentSessionID = strings.TrimSpace(parentSessionID)
	subagentRole = strings.TrimSpace(subagentRole)
	return (parentSessionID != "" || subagentRole != "") && !strings.EqualFold(subagentRole, "btw")
}

func (s *Server) touchSessionExtractSchedule(ctx context.Context, dataset, session, agent, user string) {
	policy := s.sessionExtractPolicy()
	if (policy.Idle <= 0 && policy.Fallback <= 0 && policy.BatchQAs <= 0) || s.store == nil {
		return
	}
	released, err := s.store.TouchSessionExtractSchedule(ctx, dataset, session, agent, user, policy, time.Now().UTC())
	if err != nil {
		return // best-effort keepalive on skipped trace; extract still runs on idle/fallback deadline
	}
	if released && s.inbox != nil {
		s.inbox.Notify()
	}
}

func (s *Server) enqueueCapture(ctx context.Context, req captureRequest, agent domain.Agent, p domain.Project,
	fields map[string]any, automatic, explicit bool) (task, key, purpose string, deduplicated bool, err error) {
	return s.enqueueCaptureWithReads(ctx, req, agent, p, fields, automatic, explicit, domain.ReadPathDelta{})
}

func (s *Server) enqueueCaptureWithReads(ctx context.Context, req captureRequest, agent domain.Agent, p domain.Project,
	fields map[string]any, automatic, explicit bool, readDelta domain.ReadPathDelta) (task, key, purpose string, deduplicated bool, err error) {
	req.SourceMeta.SessionID = req.SessionID
	if req.Kind == engine.IngestKindDocument {
		if req.archiveSession {
			req.SourceMeta.SessionID = ""
		}
		if strings.TrimSpace(req.SourceMeta.ContextDate) == "" {
			req.SourceMeta.ContextDate = time.Now().Format(time.DateOnly)
		}
	}
	req.UserID = firstNonEmptyString(req.UserID, agent.PrincipalID, agent.ID)
	if req.SourceMeta.ExternalMetadata == nil {
		req.SourceMeta.ExternalMetadata = map[string]any{}
	}
	req.SourceMeta.ExternalMetadata["agent_id"] = agent.ID
	newTask := rand.Text()
	key = tupleDigest(agent.ID, p.DatasetID, req.SessionID, string(req.Kind), firstNonEmptyString(req.CaptureKey, req.IdempotencyKey, req.MessageID, newTask))
	req.IdempotencyKey = key
	if req.Kind == engine.IngestKindCaptureTrace {
		req.Content, err = json.Marshal(fields)
		if err != nil {
			return "", "", "", false, err
		}
	}
	payload, err := json.Marshal(req.inboxPayload)
	if err != nil {
		return "", "", "", false, err
	}
	metadata := map[string]any{"automatic": automatic, "engine_user_id": req.EngineUserID, "message_id": req.MessageID,
		"extract_mode": req.ExtractMode, "explicit_remember": explicit, "archive_parent_id": req.ParentSessionID, "archive_subagent_role": req.SubagentRole}
	admitted := domain.NowUTCMicro()
	metadata["capture_created_at"] = admitted
	eventAt := admitted
	if stamp, err := time.Parse(time.RFC3339Nano, stringField(fields, "time")); err == nil {
		eventAt = domain.FormatUTCMicro(stamp)
	}
	if title, ok := fields["question"].(string); req.Kind == engine.IngestKindCaptureQA && ok && strings.TrimSpace(title) != "" {
		metadata["archive_title"] = strings.TrimSpace(title)
	}
	if req.Kind == engine.IngestKindCaptureQA && !readDelta.Empty() {
		if len(readDelta.ReadPaths) > 0 {
			metadata["read_paths"] = readDelta.ReadPaths
		}
		if len(readDelta.PostErrorReadPaths) > 0 {
			metadata["post_error_read_paths"] = readDelta.PostErrorReadPaths
		}
		if len(readDelta.SubagentReadPaths) > 0 {
			metadata["subagent_read_paths"] = readDelta.SubagentReadPaths
		}
		if readDelta.ReadPathsTruncated > 0 {
			metadata["read_paths_truncated"] = readDelta.ReadPathsTruncated
		}
	}
	purpose = "qa"
	switch req.Kind {
	case engine.IngestKindCaptureTrace:
		purpose = "tool_evidence"
	case engine.IngestKindDocument:
		purpose = "document"
	}
	if automatic && !explicit && (req.Kind == engine.IngestKindCaptureQA || req.Kind == engine.IngestKindCaptureTrace) {
		effectiveParent := strings.TrimSpace(req.ParentSessionID)
		effectiveRole := strings.TrimSpace(req.SubagentRole)
		if req.SessionID != "" && (effectiveParent == "" || effectiveRole == "") {
			storedParent, storedRole, err := s.store.SessionSubagentRelation(ctx, p.DatasetID, req.SessionID, agent.ID, req.UserID)
			if err != nil {
				return "", "", "", false, err
			}
			if effectiveParent == "" {
				effectiveParent = storedParent
			}
			if effectiveRole == "" {
				effectiveRole = storedRole
			}
		}
		if isArchiveOnlySubagent(effectiveParent, effectiveRole) {
			purpose = "archive_only"
		}
	}
	auxiliary := req.auxiliaryKind
	if auxiliary != "" {
		known, err := s.store.KnownCaptureSource(ctx, p.DatasetID, req.SessionID)
		if err != nil {
			return "", "", "", false, err
		}
		if known || req.ParentSessionID != "" || req.SubagentRole != "" {
			auxiliary = ""
		}
	}
	now := time.Now().UTC()
	policy := s.sessionExtractPolicy()
	readyAt := ""
	if automatic && !explicit && req.Kind == engine.IngestKindCaptureQA && purpose != "archive_only" {
		readyAt = policy.InitialReadyAt(now)
		if readyAt != "" {
			metadata["deferred_since"] = domain.FormatUTCMicro(now)
		}
	}
	meta, err := json.Marshal(metadata)
	if err != nil {
		return "", "", "", false, err
	}
	extractPhase := "awaiting_capture"
	if purpose == "archive_only" {
		extractPhase = "not_required"
	}
	m := domain.UnifiedMessage{ReadyAt: readyAt, AuxiliaryKind: auxiliary, TaskID: newTask, CaptureKey: key, NativeIdempotencyKey: key, DatasetID: p.DatasetID, ProjectID: p.ID,
		SessionID: req.SessionID, AgentID: agent.ID, UserID: req.UserID, Kind: string(req.Kind), DeliveryPurpose: purpose,
		ArchiveState: "available", ExtractPhase: extractPhase, PayloadJSON: string(payload), MetaJSON: string(meta),
		EventAt: eventAt}
	var binding string
	if !explicit {
		binding = sessionBindingKey(agent.ID, req.SessionID)
	}
	if explicit {
		policy = domain.SessionExtractPolicy{}
	}
	task, purpose, err = s.store.EnqueueGatewayCaptureWithSchedule(ctx, m, automatic, policy, binding)
	if err == nil {
		s.inbox.Notify()
	}
	return task, key, purpose, task != newTask, err
}

func (s *Server) sessionEnd(w http.ResponseWriter, r *http.Request, agent domain.Agent) {
	var req sessionEndRequest
	if !decodeJSON(w, r, s.cfg.MaxBodyBytes, &req) {
		return
	}
	req.SessionID = strings.TrimSpace(req.SessionID)
	if req.SessionID == "" {
		writeError(w, http.StatusBadRequest, "invalid_session_end", "session_id required")
		return
	}
	ctx := r.Context()
	s.registryMu.Lock()
	defer s.registryMu.Unlock()
	p, ok := s.writableHookProject(w, r, req.hookScope, agent, "session_end")
	if !ok {
		return
	}
	var err error
	manual := manualCapture(r, req.Mode)
	acl, ok := s.authorizeHookCapture(w, r, p, agent, "session_end", manual)
	if !ok {
		s.turnReads.clearAgentDataset(agent.ID, p.DatasetID)
		return
	}
	userID := firstNonEmptyString(agent.PrincipalID, agent.ID)
	resp := map[string]any{"ok": true, "accepted": true, "project_id": p.ID, "dataset_id": p.DatasetID, "session_id": req.SessionID}
	if len(req.ArchiveIDs) > 0 {
		if !manual || len(req.ArchiveIDs) > 50 {
			writeDomainError(w, domain.ErrInvalidArgument)
			return
		}
		scope := domain.CaptureArchiveScope{DatasetID: p.DatasetID, SessionID: req.SessionID, AgentID: agent.ID, UserID: userID}
		queued, ok := s.queueArchivedQA(w, ctx, p.ID, scope, dedupeTrimmedStrings(req.ArchiveIDs))
		if !ok {
			return
		}
		resp["queued"], resp["archive_qa_queued"] = queued > 0, queued
		writeJSON(w, http.StatusAccepted, resp)
		return
	}
	s.prompts.clear(agent.ID, req.SessionID)
	s.firstRecall.clear(agent.ID, req.SessionID, p.DatasetID)
	s.adoption.clear(agent.ID, req.SessionID, p.DatasetID)
	if trailing, cachedParentSID := s.turnReads.consumeSession(agent.ID, req.SessionID, p.DatasetID); !trailing.Empty() && p.AutoCapture && acl.CanCapture {
		updated, appendErr := s.store.AppendTrailingReadPaths(ctx, p.DatasetID, req.SessionID, agent.ID, userID, cachedParentSID, trailing)
		if appendErr == nil && updated {
			s.BumpDocReadsGen(p.DatasetID)
		} else if appendErr == nil && !updated && len(trailing.ReadPaths) > 0 {
			parentSID := cachedParentSID
			if parentSID == "" {
				parentSID = s.store.LookupParentSessionID(ctx, p.DatasetID, req.SessionID, agent.ID)
			}
			if parentSID != "" && s.turnReads.hasActiveSession(agent.ID, parentSID, p.DatasetID) {
				s.turnReads.recordSubagentReads(agent.ID, parentSID, p.DatasetID, trailing.ReadPaths)
			}
		}
	}
	flushStatus := "skipped"
	if manual || acl.CanAutoProcess {
		// v30 releases deferred QA in place. Report whether this session end releases
		// work or the actor's QA is already eligible for the worker.
		err = s.store.Reader().QueryRowContext(ctx, `SELECT CASE
			WHEN count(*) FILTER (WHERE extract_ready_at<>'') > 0 THEN 'queued'
			WHEN count(*) > 0 THEN 'deduplicated' ELSE 'skipped' END
			FROM messages WHERE project_id=? AND dataset_id=? AND session_id=? AND agent_id=?
			AND archive_state='available' AND kind='capture_qa' AND delivery_purpose='qa'
			AND extract_phase IN ('awaiting_capture','queued') AND extract_result_unknown=0
			AND coalesce(json_extract(meta_json,'$.session_end_result_unknown'),0)=0`,
			p.ID, p.DatasetID, req.SessionID, agent.ID).Scan(&flushStatus)
		if writeDomainError(w, err) {
			return
		}
	}
	if writeDomainError(w, s.store.EndGatewaySession(ctx, p, agent.ID, userID, req.SessionID, !manual)) {
		return
	}
	s.inbox.Notify()
	resp["queued"], resp["flush_status"], resp["archive_qa_queued"] = flushStatus == "queued", flushStatus, 0
	writeJSON(w, http.StatusAccepted, resp)
}
