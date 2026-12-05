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
	"os"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/zwhu/memlane/core/domain"
	"github.com/zwhu/memlane/core/engine"
	"github.com/zwhu/memlane/core/gateway/recall"
	"github.com/zwhu/memlane/core/hooks"
)

const (
	maxPendingPromptSessions = 256
	maxPendingTurnsPerSess   = 8
	pendingPromptTTL         = 2 * time.Hour
	maxPendingPromptRunes    = 32000
)

type pendingPrompt struct {
	Provenance   hooks.CaptureProvenance
	SearchPrompt string
	ProjectID    string

	Prompt     string
	TurnID     string
	PromptTime string
	DatasetIDs []string
	RecordedAt time.Time
}

type sessionPromptKey struct {
	agentID   string
	sessionID string
}

type sessionPromptState struct {
	pending    []pendingPrompt
	lastPrompt *pendingPrompt
	updatedAt  time.Time
}

type pendingPromptStore struct {
	mu      sync.Mutex
	now     func() time.Time
	entries map[sessionPromptKey]*sessionPromptState
	order   []sessionPromptKey
}

func (p *pendingPromptStore) clock() time.Time {
	if p.now != nil {
		return p.now()
	}
	return time.Now()
}

func (p *pendingPromptStore) pruneLocked(now time.Time) {
	if len(p.entries) == 0 {
		return
	}
	keptOrder := p.order[:0]
	for _, key := range p.order {
		state, ok := p.entries[key]
		if !ok {
			continue
		}
		if now.Sub(state.updatedAt) > pendingPromptTTL {
			delete(p.entries, key)
			continue
		}
		if len(state.pending) > 0 {
			live := state.pending[:0]
			for _, item := range state.pending {
				if now.Sub(item.RecordedAt) <= pendingPromptTTL {
					live = append(live, item)
				}
			}
			state.pending = live
		}
		if state.lastPrompt != nil && now.Sub(state.lastPrompt.RecordedAt) > pendingPromptTTL {
			state.lastPrompt = nil
		}
		if len(state.pending) == 0 && state.lastPrompt == nil {
			delete(p.entries, key)
			continue
		}
		keptOrder = append(keptOrder, key)
	}
	p.order = keptOrder
}

func (p *pendingPromptStore) touchLocked(key sessionPromptKey) {
	for i, existing := range p.order {
		if existing == key {
			p.order = append(p.order[:i], p.order[i+1:]...)
			break
		}
	}
	p.order = append(p.order, key)
}

func (p *pendingPromptStore) record(agentID, sessionID string, item pendingPrompt) {
	agentID = strings.TrimSpace(agentID)
	sessionID = strings.TrimSpace(sessionID)
	item.Prompt = strings.TrimSpace(item.Prompt)
	item.TurnID = strings.TrimSpace(item.TurnID)
	item.PromptTime = strings.TrimSpace(item.PromptTime)
	item.DatasetIDs = dedupeTrimmedStrings(item.DatasetIDs)
	if agentID == "" || sessionID == "" || item.Prompt == "" {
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
		p.entries = make(map[sessionPromptKey]*sessionPromptState)
	}
	key := sessionPromptKey{agentID: agentID, sessionID: sessionID}
	state, ok := p.entries[key]
	if !ok {
		for len(p.order) >= maxPendingPromptSessions {
			oldest := p.order[0]
			p.order = p.order[1:]
			delete(p.entries, oldest)
		}
		state = &sessionPromptState{}
		p.entries[key] = state
	}
	lastCopy := item
	if item.SearchPrompt != "" && item.Provenance.Transcript == "null" {
		lastCopy.Prompt = item.SearchPrompt
	}
	lastCopy.DatasetIDs = slices.Clone(item.DatasetIDs)
	state.lastPrompt = &lastCopy
	state.updatedAt = now

	filtered := state.pending[:0]
	for _, existing := range state.pending {
		if existing.TurnID == item.TurnID {
			if existing.Prompt != item.Prompt || existing.Provenance != item.Provenance || existing.ProjectID != item.ProjectID {
				item.Provenance = hooks.CaptureProvenance{}
			}
			continue
		}
		filtered = append(filtered, existing)
	}
	state.pending = append(filtered, item)
	if len(state.pending) > maxPendingTurnsPerSess {
		state.pending = append([]pendingPrompt(nil), state.pending[len(state.pending)-maxPendingTurnsPerSess:]...)
	}
	p.touchLocked(key)
}

func (p *pendingPromptStore) last(agentID, sessionID string) (pendingPrompt, bool) {
	agentID = strings.TrimSpace(agentID)
	sessionID = strings.TrimSpace(sessionID)
	if agentID == "" || sessionID == "" {
		return pendingPrompt{}, false
	}

	p.mu.Lock()
	defer p.mu.Unlock()
	now := p.clock()
	p.pruneLocked(now)
	key := sessionPromptKey{agentID: agentID, sessionID: sessionID}
	state, ok := p.entries[key]
	if !ok || state.lastPrompt == nil {
		return pendingPrompt{}, false
	}
	p.touchLocked(key)
	out := *state.lastPrompt
	out.DatasetIDs = slices.Clone(out.DatasetIDs)
	return out, true
}

func (p *pendingPromptStore) clear(agentID, sessionID string) {
	agentID = strings.TrimSpace(agentID)
	sessionID = strings.TrimSpace(sessionID)
	if agentID == "" || sessionID == "" {
		return
	}

	p.mu.Lock()
	defer p.mu.Unlock()
	key := sessionPromptKey{agentID: agentID, sessionID: sessionID}
	delete(p.entries, key)
	for i, existing := range p.order {
		if existing == key {
			p.order = append(p.order[:i], p.order[i+1:]...)
			break
		}
	}
}

type hookScope struct {
	ProjectID string `json:"project_id"`
	Workspace string `json:"workspace"`
	SessionID string `json:"session_id"`
}

func (s *Server) hookProject(ctx context.Context, scope hookScope, agentID string) (domain.Project, error) {
	switch {
	case scope.ProjectID != "":
		return s.store.GetProject(ctx, scope.ProjectID)
	case scope.Workspace != "":
		p, err := s.store.MatchProjectByPath(ctx, scope.Workspace)
		if err == nil || !errors.Is(err, domain.ErrNotFound) || scope.SessionID == "" {
			return p, err
		}
		fallthrough
	case scope.SessionID != "":
		binding, err := s.store.GetSessionBinding(ctx, sessionBindingKey(agentID, scope.SessionID))
		if errors.Is(err, domain.ErrNotFound) {
			binding, err = s.store.GetSessionBinding(ctx, scope.SessionID)
		}
		if err != nil {
			return domain.Project{}, err
		}
		return s.store.GetProject(ctx, binding.ProjectID)
	default:
		return domain.Project{}, domain.ErrNotFound
	}
}

// captureExtractMode is the persisted inbox policy. Default tasks resolve
// their extraction target from the stored ingest kind.
type captureExtractMode string

const (
	captureExtractDefault        captureExtractMode = "default"
	captureExtractToolGraph      captureExtractMode = "tool_graph"
	captureExtractConflictReview captureExtractMode = "conflict_review"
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
}

func validArchiveContent(kind engine.IngestKind, fields map[string]any) bool {
	names := []string{"question", "answer"}
	if kind == engine.IngestKindCaptureTrace {
		names = []string{"origin_function", "status", "error_message"}
	}
	for _, name := range names {
		if field, present := fields[name]; present && field != nil {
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
	agent, err := json.Marshal(agentID)
	if err != nil {
		panic(err)
	}
	session, err := json.Marshal(sessionID)
	if err != nil {
		panic(err)
	}
	return "[" + string(agent) + ", " + string(session) + "]"
}

func tupleDigest(parts ...string) string {
	raw, err := json.Marshal(parts)
	if err != nil {
		panic(err)
	}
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

func resolveRecallMode(raw engine.SearchMode, kind, scope string) (engine.SearchMode, bool) {
	if strings.EqualFold(strings.TrimSpace(kind), "code") || strings.EqualFold(strings.TrimSpace(scope), "code") {
		return "", false
	}
	mode := engine.SearchMode(strings.TrimSpace(string(raw)))
	if mode == "" {
		return engine.SearchModeHybrid, true
	}
	switch mode {
	case engine.SearchModeHybrid, engine.SearchModeGraph, engine.SearchModeChunks:
		return mode, true
	default:
		return "", false
	}
}

func validRecallPurpose(purpose string) bool {
	switch purpose {
	case "", "precompact", "compact_restore":
		return true
	default:
		return false
	}
}

func (s *Server) recallScopes(ctx context.Context, req recallRequest, agent domain.Agent) ([]recall.AuthorizedScope, bool, string, string, error) {
	explicit := req.ProjectID != "" || req.Workspace != "" || req.SessionID != ""
	var projects []domain.Project
	var resolvedProjectID string
	if explicit {
		p, err := s.hookProject(ctx, req.hookScope, agent.ID)
		if err != nil {
			return nil, false, "", "", err
		}
		projects = []domain.Project{p}
		resolvedProjectID = p.ID
	}
	resolved, err := recall.ResolveScopes(ctx, recall.ResolveInput{
		Store:      s.store,
		Agent:      agent,
		UserID:     "",
		Projects:   projects,
		Explicit:   explicit,
		DatasetIDs: req.DatasetIDs,
	})
	return resolved.Scopes, resolved.CommonIncluded, resolved.CommonDatasetID, resolvedProjectID, err
}

func projectScopeDatasets(scopes []engine.Scope, commonDatasetID string) []string {
	datasets := make([]string, 0, len(scopes))
	for _, scope := range scopes {
		if scope.DatasetID != "" && scope.DatasetID != commonDatasetID {
			datasets = append(datasets, scope.DatasetID)
		}
	}
	if len(datasets) > 0 {
		return dedupeTrimmedStrings(datasets)
	}
	for _, scope := range scopes {
		if scope.DatasetID != "" {
			datasets = append(datasets, scope.DatasetID)
		}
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
	for _, ds := range promptDatasets {
		if allowed[ds] {
			return true
		}
	}
	return false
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

	owners, err := s.store.SessionOwners(ctx, sid)
	if err != nil {
		log.Printf("gateway recall session ownership lookup: %s", sanitizeError(err))
		return sessionOwnershipConflict, ""
	}
	catalogAuthorized := false
	catalogUserID := ""
	for _, owner := range owners {
		if !allowed[domain.CatalogIdentityKey(owner.DatasetID)] {
			return sessionOwnershipConflict, ""
		}
		catalogAuthorized = true
		if catalogUserID == "" && strings.TrimSpace(owner.UserID) != "" &&
			(owner.AgentID == agent.ID || owner.AgentID == "" && owner.UserID == agent.PrincipalID) {
			catalogUserID = strings.TrimSpace(owner.UserID)
		}
	}

	activeRows, err := s.store.RegisteredProjectDatasets(ctx)
	if err != nil {
		log.Printf("gateway recall active project datasets lookup: %s", sanitizeError(err))
		return sessionOwnershipConflict, ""
	}
	activeProjectDatasets := make(map[string]bool, len(activeRows))
	for _, ds := range activeRows {
		if norm := domain.CatalogIdentityKey(ds); norm != "" {
			activeProjectDatasets[norm] = true
		}
	}

	captureDatasets, err := s.store.CaptureSessionDatasets(ctx, sid)
	if err != nil {
		log.Printf("gateway recall session capture lookup: %s", sanitizeError(err))
		return sessionOwnershipConflict, ""
	}
	captureAuthorized := false
	hasRemovedProjectResidual := false
	for _, rawDataset := range captureDatasets {
		norm := domain.CatalogIdentityKey(rawDataset)
		if norm == "" {
			continue
		}
		if allowed[norm] {
			captureAuthorized = true
			continue
		}
		if activeProjectDatasets[norm] {
			return sessionOwnershipConflict, ""
		}
		hasRemovedProjectResidual = true
	}

	removedOwnerDatasets, err := s.store.RemovedSessionOwnerDatasets(ctx, sid)
	if err != nil {
		log.Printf("gateway recall removed session owners lookup: %s", sanitizeError(err))
		return sessionOwnershipConflict, ""
	}
	for _, rawDataset := range removedOwnerDatasets {
		norm := domain.CatalogIdentityKey(rawDataset)
		if norm == "" || allowed[norm] {
			continue
		}
		hasRemovedProjectResidual = true
	}

	encodedSession, err := json.Marshal(sid)
	if err != nil {
		log.Printf("gateway recall session encode: %s", sanitizeError(err))
		return sessionOwnershipConflict, ""
	}
	bindingSuffix := string(encodedSession) + "]"
	bindings, err := s.store.SessionBindingReferences(ctx, sid, bindingSuffix)
	if err != nil {
		log.Printf("gateway recall session binding lookup: %s", sanitizeError(err))
		return sessionOwnershipConflict, ""
	}
	bindingAuthorized := false
	for _, b := range bindings {
		if !sessionBindingMatchesSession(b.SessionKey, sid) {
			continue
		}
		project, pErr := s.store.GetProject(ctx, b.ProjectID)
		if pErr != nil {
			if !errors.Is(pErr, domain.ErrNotFound) {
				log.Printf("gateway recall session binding project: %s", sanitizeError(pErr))
			}
			return sessionOwnershipConflict, ""
		}
		if !allowed[domain.CatalogIdentityKey(project.DatasetID)] {
			return sessionOwnershipConflict, ""
		}
		bindingAuthorized = true
	}

	if hasRemovedProjectResidual {
		// Historical receipts/inbox rows from a removed project dataset share this session_id.
		// Degrade to Unknown so normal recall still succeeds, while disabling session-scoped
		// cache.db reads that could otherwise pull context from the removed dataset.
		return sessionOwnershipUnknown, ""
	}
	if catalogAuthorized {
		return sessionOwnershipAuthorized, catalogUserID
	}
	if captureAuthorized || bindingAuthorized {
		return sessionOwnershipAuthorized, ""
	}
	return sessionOwnershipUnknown, ""
}

const defaultRecentArchiveMaxChars = 2400

func isCompactionRecallPurpose(purpose string) bool {
	return purpose == "compact_restore" || purpose == "precompact"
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

func formatArchivedTurn(qa engine.SessionQA) string {
	return "User: " + truncateRunes(qa.Question, 500) + "\nAgent: " + truncateRunes(qa.Answer, 800)
}

func formatOversizedLatestTurn(qa engine.SessionQA, maxChars int) string {
	const suffix = "… [truncated]"
	suffixRunes := utf8.RuneCountInString(suffix)
	userPrefix := "User: "
	agentPrefix := "\nAgent: "
	overhead := utf8.RuneCountInString(userPrefix) + utf8.RuneCountInString(agentPrefix)
	if maxChars <= overhead+suffixRunes {
		return truncateRunes(userPrefix+qa.Question+agentPrefix+qa.Answer, maxChars)
	}
	qRunes := utf8.RuneCountInString(qa.Question)
	qLimit := min(qRunes, 800)
	maxQBudget := maxChars - overhead - suffixRunes
	if qLimit > maxQBudget {
		qLimit = maxQBudget
	}
	qText := qa.Question
	if qRunes > qLimit {
		qKeep := max(qLimit-suffixRunes, 0)
		qText = truncateRunes(qa.Question, qKeep) + suffix
	}
	used := overhead + utf8.RuneCountInString(qText)
	remForAgent := maxChars - used
	aText := qa.Answer
	if utf8.RuneCountInString(aText) > remForAgent {
		aKeep := max(remForAgent-suffixRunes, 0)
		aText = truncateRunes(qa.Answer, aKeep) + suffix
	}
	return userPrefix + qText + agentPrefix + aText
}

func formatRecentArchive(history []archivedSessionQA) string {
	return formatRecentArchiveWithBudget(history, defaultRecentArchiveMaxChars)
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
	var content strings.Builder
	for i := len(selected) - 1; i >= 0; i-- {
		if content.Len() > 0 {
			content.WriteByte('\n')
		}
		content.WriteString(selected[i])
	}
	return strings.TrimSpace(content.String())
}

func (s *Server) resolveCompactQuery(ctx context.Context, agent domain.Agent, sessionID string, scopes []engine.Scope, commonDatasetID string, ownership sessionOwnership, sessionUserID string, archivedHistory []archivedSessionQA, archivePresent bool) string {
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
		return ""
	}
	if ownership != sessionOwnershipAuthorized || sessionUserID == "" {
		return ""
	}
	reader := s.sessionHistoryReader()
	if reader == nil {
		return ""
	}
	var datasetID string
	if datasets := projectScopeDatasets(scopes, commonDatasetID); len(datasets) == 1 {
		datasetID = datasets[0]
	}
	history, err := reader.ReadSessionHistory(ctx, engine.SessionHistoryRequest{
		DatasetID: datasetID,
		UserID:    sessionUserID,
		SessionID: sid,
		QAOffset:  0,
		Limit:     20,
	})
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			log.Printf("gateway recall session history: %s", sanitizeError(err))
		}
		return ""
	}
	for i := len(history.QAs) - 1; i >= 0; i-- {
		if q := strings.TrimSpace(history.QAs[i].Question); q != "" {
			return truncateRunes(q, 1000)
		}
	}
	return truncateRunes(strings.TrimSpace(history.Label), 1000)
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
	req.Mode = mode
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
	authScopes, include, commonDatasetID, resolvedProjectID, err := s.recallScopes(ctx, req, agent)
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
	if err != nil {
		writeDomainError(w, err)
		return
	}
	clearReadDenial := func() {
		if staleReadDenial != nil {
			s.clearHookErrorIfSame(agent.ID, staleReadDenial)
		}
	}
	scopes := make([]engine.Scope, 0, len(authScopes))
	for _, sc := range authScopes {
		scopes = append(scopes, sc.Scope)
	}
	ownership, sessionUserID := s.verifyAuthorizedSession(ctx, agent, req.SessionID, scopes, commonDatasetID)
	var archivedHistory []archivedSessionQA
	var archivePresent bool
	if sid := strings.TrimSpace(req.SessionID); sid != "" {
		archivedHistory, archivePresent = s.authorizedRecentArchive(ctx, agent, sid, scopes, commonDatasetID)
	}
	if query == "" {
		query = s.resolveCompactQuery(ctx, agent, req.SessionID, scopes, commonDatasetID, ownership, sessionUserID, archivedHistory, archivePresent)
		if query == "" {
			clearReadDenial()
			writeJSON(w, 200, map[string]any{
				"ok":              true,
				"event_id":        "",
				"channel":         req.Channel,
				"scopes":          scopes,
				"common_included": include,
				"hits":            []engine.SearchHit{},
				"context":         "",
				"mode":            mode,
				"partial":         false,
			})
			return
		}
		// The length was already validated before resolving scopes.
		expandedQueries, _ = recall.NormalizeExpandedQueries(query, expandedQueries)
	} else if req.Purpose == "" && strings.TrimSpace(req.SessionID) != "" && (ownership != sessionOwnershipConflict || len(archivedHistory) > 0) {
		provenance := req.Provenance
		projectID := ""
		prompt := query
		if agent.Kind == hooks.HostCodex && req.Channel == "automatic" && provenance.Transcript == "null" {
			if project, err := s.hookProject(ctx, req.hookScope, agent.ID); err == nil {
				projectID = project.ID
			}
			if req.CapturePrompt != "" {
				full := strings.TrimSpace(req.CapturePrompt)
				if utf8.RuneCountInString(full) > maxPendingPromptRunes || strings.TrimSpace(truncateRunes(full, 16000)) != query {
					provenance.Incomplete = true
				} else {
					prompt = full
				}
			}
			if utf8.RuneCountInString(prompt) > maxPendingPromptRunes {
				provenance.Incomplete = true
			}
		} else {
			provenance = hooks.CaptureProvenance{}
		}
		s.prompts.record(agent.ID, req.SessionID, pendingPrompt{
			Prompt:       prompt,
			SearchPrompt: query,
			Provenance:   provenance,
			ProjectID:    projectID,
			TurnID:       req.TurnID,
			PromptTime:   req.PromptTime,
			DatasetIDs:   projectScopeDatasets(scopes, commonDatasetID),
		})
	}
	isOrdinaryHook := req.Channel == "automatic" && req.Purpose == ""
	limit := req.Limit
	if isOrdinaryHook {
		if limit < 1 {
			limit = 5
		}
		limit = min(limit, 5)
	} else {
		if limit < 1 {
			limit = 30
		}
		limit = min(limit, 50)
	}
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
		HitFilter: func(raw []engine.SearchHit) []engine.SearchHit {
			return filterRecallHitsForSession(raw, req.SessionID, req.Purpose, suppressCurrentSessionRaw, suppressedEntryIDs)
		},
	})
	if err != nil {
		writeEngineError(w, err)
		return
	}
	// Access and dataset bindings can change while the engine is searching.
	currentScopes, _, _, _, err := s.recallScopes(ctx, req, agent)
	if err != nil && !errors.Is(err, domain.ErrForbidden) && !errors.Is(err, domain.ErrNotFound) {
		writeDomainError(w, err)
		return
	}
	for _, scope := range authScopes {
		if !slices.Contains(currentScopes, scope) {
			writeError(w, 403, "dataset_read_denied", "dataset read access required")
			return
		}
	}
	hits := out.Hits
	graphContext, degraded := out.GraphContext, out.DegradedToChunks
	contextText := formatRecallContext(hits, graphContext, recallFormatOptions{
		CommonDatasetID: commonDatasetID,
		SessionID:       req.SessionID,
		Channel:         req.Channel,
		Purpose:         req.Purpose,
	})
	if attachRecentArchive {
		if localContext := formatRecentArchive(archivedHistory); localContext != "" {
			contextText = strings.TrimSpace(contextText + "\n\nRecent session history\n" + localContext)
		}
	}
	event := domain.RecallEventInput{
		AgentID: agent.ID,
		EventID: rand.Text(),
		Channel: req.Channel,
		Queries: recall.CanonicalAuditQueries(query, expandedQueries),
	}
	for _, hit := range hits {
		event.Hits = append(event.Hits, domain.RecallHit{DatasetID: hit.DatasetID, DocumentID: hit.DocumentID})
	}
	eventID := ""
	if _, err := s.store.RecordRecallQuery(ctx, event); err != nil {
		log.Printf("gateway recall record query: %s", sanitizeError(err))
	} else if len(hits) > 0 {
		eventID = event.EventID
	}
	resp := map[string]any{
		"ok":                 true,
		"event_id":           eventID,
		"channel":            req.Channel,
		"scopes":             scopes,
		"common_included":    include,
		"hits":               hits,
		"context":            contextText,
		"mode":               mode,
		"degraded_to_chunks": degraded,
		"partial":            out.Partial,
	}
	if len(out.ScopeErrors) > 0 {
		resp["scope_errors"] = out.ScopeErrors
	}
	if graphContext != nil {
		resp["graph_context"] = graphContext
	}
	clearReadDenial()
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

func findPendingIndexLocked(state *sessionPromptState, datasetID, turnID, messageID string) int {
	if turnID != "" {
		for i := len(state.pending) - 1; i >= 0; i-- {
			if state.pending[i].TurnID == turnID && state.pending[i].matchesDataset(datasetID) {
				return i
			}
		}
	}
	if messageID != "" && messageID != turnID {
		for i := len(state.pending) - 1; i >= 0; i-- {
			if state.pending[i].TurnID == messageID && state.pending[i].matchesDataset(datasetID) {
				return i
			}
		}
	}
	if turnID != "" {
		for i := len(state.pending) - 1; i >= 0; i-- {
			if state.pending[i].TurnID == "" && state.pending[i].matchesDataset(datasetID) {
				return i
			}
		}
		return -1
	}
	for i := len(state.pending) - 1; i >= 0; i-- {
		if state.pending[i].matchesDataset(datasetID) {
			return i
		}
	}
	return -1
}

func (p *pendingPromptStore) popPending(agentID, sessionID, datasetID, turnID, messageID string) (pendingPrompt, bool) {
	agentID = strings.TrimSpace(agentID)
	sessionID = strings.TrimSpace(sessionID)
	datasetID = strings.TrimSpace(datasetID)
	turnID = strings.TrimSpace(turnID)
	messageID = strings.TrimSpace(messageID)
	if agentID == "" || sessionID == "" {
		return pendingPrompt{}, false
	}

	p.mu.Lock()
	defer p.mu.Unlock()
	now := p.clock()
	p.pruneLocked(now)
	key := sessionPromptKey{agentID: agentID, sessionID: sessionID}
	state, ok := p.entries[key]
	if !ok || len(state.pending) == 0 {
		return pendingPrompt{}, false
	}
	idx := findPendingIndexLocked(state, datasetID, turnID, messageID)
	if idx < 0 {
		return pendingPrompt{}, false
	}
	chosen := state.pending[idx]
	chosen.DatasetIDs = slices.Clone(chosen.DatasetIDs)
	state.pending = append(state.pending[:idx], state.pending[idx+1:]...)
	state.updatedAt = now
	p.touchLocked(key)
	return chosen, true
}

func (p *pendingPromptStore) ackPending(agentID, sessionID string, matched pendingPrompt) {
	agentID = strings.TrimSpace(agentID)
	sessionID = strings.TrimSpace(sessionID)
	if agentID == "" || sessionID == "" {
		return
	}

	p.mu.Lock()
	defer p.mu.Unlock()
	now := p.clock()
	p.pruneLocked(now)
	key := sessionPromptKey{agentID: agentID, sessionID: sessionID}
	state, ok := p.entries[key]
	if !ok || len(state.pending) == 0 {
		return
	}
	for i := len(state.pending) - 1; i >= 0; i-- {
		item := state.pending[i]
		if item.TurnID == matched.TurnID && item.Prompt == matched.Prompt && item.RecordedAt.Equal(matched.RecordedAt) {
			state.pending = append(state.pending[:i], state.pending[i+1:]...)
			state.updatedAt = now
			p.touchLocked(key)
			return
		}
	}
}

func (p pendingPrompt) matchesDataset(datasetID string) bool {
	if datasetID == "" {
		return true
	}
	return slices.Contains(p.DatasetIDs, datasetID)
}

func (s *Server) ingest(w http.ResponseWriter, r *http.Request, agent domain.Agent) {
	var req captureRequest
	if !decodeJSONObject(w, r, s.cfg.MaxBodyBytes, &req, decodeIngestJSON) {
		return
	}
	ctx := r.Context()
	store := s.store
	if req.SessionID == "" {
		req.SessionID = req.SourceMeta.SessionID
	}
	p, err := store.ResolveGatewayProject(ctx, req.ProjectID, req.Workspace, sessionBindingKey(agent.ID, req.SessionID), req.SessionID)
	if err != nil {
		if errors.Is(err, domain.ErrNotFound) && req.ProjectID == "" && req.Workspace != "" {
			s.ObserveUnassociatedWorkspace(ctx, agent, req.Workspace, "hook_ingest")
			err = domain.ErrForbidden
		}
		writeDomainError(w, err)
		return
	}
	if domain.IsProtectedProject(p.Name, p.DatasetName) || domain.IsProtectedProject(p.ID, p.DatasetID) {
		writeProjectACLError(w, domain.ErrProjectProtected)
		return
	}
	acl, _, err := store.GatewayAccess(ctx, p.ID, p.DatasetID, agent.ID)
	automatic := req.Mode != "manual" && !strings.EqualFold(r.Header.Get("X-Memlane-Capture-Mode"), "manual")
	if errors.Is(err, domain.ErrForbidden) || err == nil && acl.Access != domain.AccessMaintain {
		s.recordHookError(agent.ID, "ingest", "project_write_denied", "dataset_write_denied", p.ID)
		writeError(w, 403, "dataset_write_denied", "project maintain access required")
		return
	}
	if err == nil && automatic && !acl.CanCapture {
		s.recordHookError(agent.ID, "ingest", "project_disabled", "capture_paused", p.ID)
		err = domain.ErrForbidden
	}
	if err != nil {
		writeDomainError(w, err)
		return
	}
	if req.Kind == "" {
		req.Kind = engine.IngestKindCaptureQA
	}
	var content any
	decoder := json.NewDecoder(strings.NewReader(string(req.Content)))
	decoder.UseNumber()
	if strings.TrimSpace(req.SessionID) == "" || decoder.Decode(&content) != nil {
		writeDomainError(w, domain.ErrInvalidArgument)
		return
	}
	fields, _ := content.(map[string]any)
	switch req.Kind {
	case engine.IngestKindDocument:
		body, ok := content.(string)
		if !ok || strings.TrimSpace(body) == "" {
			writeDomainError(w, domain.ErrInvalidArgument)
			return
		}
	case engine.IngestKindCaptureQA, engine.IngestKindCaptureTrace:
		if fields == nil || !validArchiveContent(req.Kind, fields) {
			writeDomainError(w, domain.ErrInvalidArgument)
			return
		}
	default:
		writeDomainError(w, domain.ErrInvalidArgument)
		return
	}
	if req.ExtractMode != "" && req.ExtractMode != captureExtractDefault &&
		!(req.ExtractMode == captureExtractConflictReview && req.Kind == engine.IngestKindDocument && !automatic) &&
		!(req.ExtractMode == captureExtractToolGraph && req.Kind == engine.IngestKindCaptureTrace && !automatic) {
		writeEngineError(w, engine.ErrUnsupportedCapability)
		return
	}
	if req.Kind == engine.IngestKindCaptureTrace {
		if automatic && hooks.IsSelfCaptureTool(traceTool(fields)) {
			writeJSON(w, http.StatusOK, map[string]any{"ok": true, "accepted": false, "status": "skipped_self_tool"})
			return
		}
		if automatic {
			defaults, err := store.GetRegistryDefaults(ctx)
			if err != nil {
				writeDomainError(w, err)
				return
			}
			if !acl.CanAutoProcess || !computeToolGraphSettings(defaults.ToolGraphJSON, &p.ToolGraphJSON).Effective {
				writeTraceSkip(w, traceSkipPolicy)
				return
			}
		}
		normalized := maps.Clone(fields)
		command, uncertainExit := normalizeTraceAdmission(req, normalized, agent.Kind)
		hostMatches := req.Host == "" || traceAdmissionHost(req.Host) == traceAdmissionHost(agent.Kind)
		if automatic && hostMatches && lowSignalAutoTrace(agent.Kind, normalized, command, uncertainExit) {
			writeTraceSkip(w, traceSkipLowSignal)
			return
		}
		credentials := req
		credentials.Kind = engine.IngestKindCaptureQA
		if s.filterCapture(w, ctx, credentials, agent, p, tracePrivacySupplements(normalized, hookTraceObservation(req, agent.Kind), command)) {
			return
		}
		fields = normalized
	}
	if s.filterCapture(w, ctx, req, agent, p, content) {
		return
	}
	credentials := req
	credentials.Kind = engine.IngestKindCaptureQA
	if s.filterCapture(w, ctx, credentials, agent, p, []any{req.SourceMeta.ExternalMetadata, req.SourceMeta.ContextDate, req.SourceMeta.NodeSet, req.UserID, req.ParentSessionID, req.SubagentRole, req.SessionID, req.MessageID}) {
		return
	}
	req.Content, err = json.Marshal(content)
	if err != nil {
		writeDomainError(w, err)
		return
	}
	req.EngineUserID = req.UserID
	task, key, purpose, deduplicated, err := s.enqueueCapture(ctx, req, agent, p, fields, automatic, false)
	if err != nil {
		writeDomainError(w, err)
		return
	}
	s.clearHookErrorForProjectAgent(p.ID, agent.ID)
	status := http.StatusAccepted
	if deduplicated {
		status = http.StatusOK
	} else {
		s.PublishEvent("session_updated", p.ID, p.DatasetID)
		s.PublishEvent("queue_updated", p.ID, p.DatasetID)
	}
	if purpose == "archive_only" {
		archiveID, err := store.CaptureArchiveID(ctx, task, agent.ID)
		if err != nil {
			writeDomainError(w, err)
			return
		}
		writeJSON(w, status, map[string]any{"ok": true, "accepted": true, "archived": true, "archive_id": archiveID,
			"status": "archived_only", "task_id": task, "capture_key": key, "dataset_id": p.DatasetID, "project_id": p.ID,
			"delivery_purpose": purpose, "deduplicated": deduplicated})
		return
	}
	writeJSON(w, status, map[string]any{"ok": true, "accepted": true, "archived": true, "task_id": task, "inbox_id": task,
		"capture_key": key, "dataset_id": p.DatasetID, "project_id": p.ID, "delivery_purpose": purpose, "deduplicated": deduplicated})
}

func (s *Server) enqueueCapture(ctx context.Context, req captureRequest, agent domain.Agent, p domain.Project,
	fields map[string]any, automatic, explicit bool) (task, key, purpose string, deduplicated bool, err error) {
	req.SourceMeta.SessionID = req.SessionID
	req.UserID = firstNonEmptyString(agent.PrincipalID, agent.ID)
	req.IdempotencyKey = firstNonEmptyString(req.CaptureKey, req.IdempotencyKey, req.MessageID)
	if req.SourceMeta.ExternalMetadata == nil {
		req.SourceMeta.ExternalMetadata = map[string]any{}
	}
	req.SourceMeta.ExternalMetadata["agent_id"] = agent.ID
	newTask := rand.Text()
	key = tupleDigest(agent.ID, p.DatasetID, req.SessionID, string(req.Kind), firstNonEmptyString(req.IdempotencyKey, newTask))
	req.IdempotencyKey = key
	if req.Kind == engine.IngestKindCaptureTrace {
		retained := retainTrace(fields)
		var err error
		req.Content, err = json.Marshal(retained)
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
	meta, err := json.Marshal(metadata)
	if err != nil {
		return "", "", "", false, err
	}
	purpose = "qa"
	switch req.Kind {
	case engine.IngestKindCaptureTrace:
		purpose = "tool_evidence"
	case engine.IngestKindDocument:
		purpose = "document"
	}
	auxiliary := ""
	if req.Kind == engine.IngestKindCaptureQA && traceAdmissionHost(agent.Kind) == hooks.HostCodex &&
		req.ParentSessionID == "" && req.SubagentRole == "" {
		auxiliary = codexAuxiliaryRule(stringField(fields, "question"), stringField(fields, "answer"))
		if auxiliary != "" {
			known, err := s.store.KnownCaptureSource(ctx, p.DatasetID, req.SessionID)
			if err != nil {
				return "", "", "", false, err
			}
			if known {
				auxiliary = ""
			}
		}
	}
	readyAt := ""
	if automatic && !explicit && req.Kind == engine.IngestKindCaptureQA && s.cfg.SessionExtractFallback > 0 {
		readyAt = domain.FormatUTCMicro(time.Now().Add(s.cfg.SessionExtractFallback))
	}
	m := domain.UnifiedMessage{ReadyAt: readyAt, AuxiliaryKind: auxiliary, TaskID: newTask, CaptureKey: key, NativeIdempotencyKey: key, DatasetID: p.DatasetID, ProjectID: p.ID,
		SessionID: req.SessionID, AgentID: agent.ID, UserID: req.UserID, Kind: string(req.Kind), DeliveryPurpose: purpose,
		ArchiveState: "available", ExtractPhase: "awaiting_capture", PayloadJSON: string(payload), MetaJSON: string(meta),
		EventAt: eventAt}
	task, purpose, err = s.store.EnqueueGatewayCaptureWithPurpose(ctx, m, automatic)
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
	ctx := r.Context()
	if strings.TrimSpace(req.SessionID) == "" {
		writeDomainError(w, domain.ErrInvalidArgument)
		return
	}
	p, err := s.store.ResolveGatewayProject(ctx, req.ProjectID, req.Workspace, sessionBindingKey(agent.ID, req.SessionID), req.SessionID)
	if err != nil {
		writeDomainError(w, err)
		return
	}
	manual := req.Mode == "manual" || strings.EqualFold(r.Header.Get("X-Memlane-Capture-Mode"), "manual")
	if err := s.store.EndGatewaySession(ctx, p, agent.ID, firstNonEmptyString(agent.PrincipalID, agent.ID), req.SessionID, !manual); err != nil {
		writeDomainError(w, err)
		return
	}
	s.inbox.Notify()
	writeJSON(w, 202, map[string]any{"ok": true, "accepted": true, "project_id": p.ID, "dataset_id": p.DatasetID})
}
