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
	"strconv"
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

func (p pendingPrompt) matchesDataset(datasetID string) bool {
	if datasetID == "" {
		return true
	}
	return slices.Contains(p.DatasetIDs, datasetID)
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

func (p *pendingPromptStore) peekPending(agentID, sessionID, datasetID, turnID, messageID string) (pendingPrompt, bool) {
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
		return s.cfg.Store.GetProject(ctx, scope.ProjectID)
	case scope.Workspace != "":
		p, err := s.cfg.Store.MatchProjectByPath(ctx, scope.Workspace)
		if err == nil || !errors.Is(err, domain.ErrNotFound) || scope.SessionID == "" {
			return p, err
		}
		fallthrough
	case scope.SessionID != "":
		binding, err := s.cfg.Store.GetSessionBinding(ctx, sessionBindingKey(agentID, scope.SessionID))
		if errors.Is(err, domain.ErrNotFound) {
			binding, err = s.cfg.Store.GetSessionBinding(ctx, scope.SessionID)
		}
		if err != nil {
			return domain.Project{}, err
		}
		return s.cfg.Store.GetProject(ctx, binding.ProjectID)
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

func captureQAContextDate(content any) string {
	fields, _ := content.(map[string]any)
	contextFields, _ := fields["context"].(map[string]any)
	if encoded, ok := fields["context"].(string); ok {
		if err := json.Unmarshal([]byte(encoded), &contextFields); err != nil {
			contextFields = nil
		}
	}
	for _, value := range []any{contextFields["date"], fields["prompt_time"], fields["time"]} {
		if raw, ok := value.(string); ok {
			if day := domain.LocalCalendarDate(raw, time.Local); day != "" {
				return day
			}
		}
	}
	return time.Now().Format(time.DateOnly)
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

func (s *Server) restoreCapturePrompt(ctx context.Context, req captureRequest, dataset string, agent domain.Agent, fields map[string]any) error {
	subject := req.UserID
	if subject == "" {
		subject = agent.PrincipalID
	}
	if subject == "" {
		subject = agent.ID
	}
	explicitKey := req.CaptureKey
	if explicitKey == "" {
		explicitKey = req.IdempotencyKey
	}
	key := ""
	if explicitKey != "" {
		key = tupleDigest(agent.ID, dataset, explicitKey)
	} else if req.MessageID != "" {
		key = tupleDigest(agent.ID, dataset, subject, req.SessionID, req.MessageID, string(req.Kind))
	}
	if key == "" {
		return nil
	}
	question, promptTime, err := s.cfg.Store.ArchivedCapturePrompt(ctx, key, dataset, agent.ID, subject, req.SessionID)
	if err != nil {
		return err
	}
	if question != "" {
		fields["question"] = question
	}
	if existing, _ := fields["prompt_time"].(string); strings.TrimSpace(existing) == "" && promptTime != "" {
		fields["prompt_time"] = promptTime
	}
	return nil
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

func (s *Server) ingest(w http.ResponseWriter, r *http.Request, agent domain.Agent) {
	var req captureRequest
	if !decodeJSONObject(w, r, s.cfg.MaxBodyBytes, &req, decodeIngestJSON) {
		return
	}
	if req.SessionID == "" {
		req.SessionID = req.SourceMeta.SessionID
	}
	ctx := r.Context()
	s.registryMu.Lock()
	defer s.registryMu.Unlock()
	project, err := s.hookProject(ctx, req.hookScope, agent.ID)
	if errors.Is(err, domain.ErrNotFound) {
		s.observeUnassociatedWorkspace(ctx, req.hookScope, agent, "hook_ingest")
		writeError(w, 403, "project_access_denied", "managed project required")
		return
	}
	if err != nil {
		writeDomainError(w, err)
		return
	}
	if recall.IsProtectedProject(project) {
		s.recordHookError(agent.ID, "ingest", "project_write_denied", "project_protected", project.ID)
		writeError(w, 403, "project_protected", "host capture is disabled for protected projects")
		return
	}
	if project.DatasetID == "" {
		writeError(w, 403, "project_access_denied", "managed project required")
		return
	}
	acl, err := s.cfg.Store.EvaluateProjectACL(ctx, project.ID, agent.ID)
	if errors.Is(err, domain.ErrForbidden) || err == nil && acl.Access != domain.AccessMaintain {
		s.recordHookError(agent.ID, "ingest", "project_write_denied", "dataset_write_denied", project.ID)
		writeError(w, 403, "dataset_write_denied", "project maintain access required")
		return
	}
	if err != nil {
		writeDomainError(w, err)
		return
	}
	manual := req.Mode == "manual" || strings.EqualFold(r.Header.Get("X-Memlane-Capture-Mode"), "manual")
	if !manual && !acl.CanCapture {
		s.recordHookError(agent.ID, "ingest", "project_disabled", "capture_paused", project.ID)
		writeJSON(w, 403, map[string]any{"error": "capture_paused", "message": "automatic capture is paused",
			"capture_scope": acl.CaptureScope, "project_auto_capture": acl.ProjectAutoCapture, "auto_capture_version": acl.AutoCaptureVersion})
		return
	}
	if req.Kind == "" {
		req.Kind = engine.IngestKindCaptureQA
	}
	if req.Kind != engine.IngestKindCaptureQA && req.Kind != engine.IngestKindCaptureTrace && req.Kind != engine.IngestKindDocument {
		writeError(w, 400, "invalid_kind", "unsupported ingest kind")
		return
	}
	if req.Kind == engine.IngestKindDocument && req.ExtractMode == captureExtractToolGraph {
		writeError(w, 400, "invalid_extract_mode", "tool graph extraction requires explicit review")
		return
	}
	var content any
	decoder := json.NewDecoder(strings.NewReader(string(req.Content)))
	decoder.UseNumber()
	if err := decoder.Decode(&content); err != nil || content == nil {
		writeError(w, 400, "invalid_content", "capture content required")
		return
	}
	if req.Kind == engine.IngestKindCaptureQA || req.Kind == engine.IngestKindCaptureTrace {
		fields, ok := content.(map[string]any)
		if !ok || !validArchiveContent(req.Kind, fields) {
			writeError(w, 400, "invalid_content", "capture content must be a message object")
			return
		}
	}

	autoTrace := req.Kind == engine.IngestKindCaptureTrace && !manual
	if autoTrace && hooks.IsSelfCaptureTool(traceTool(content.(map[string]any))) {
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "accepted": false, "status": "skipped_self_tool"})
		return
	}

	if req.ExtractMode == captureExtractToolGraph && !supportsToolGraphExtraction(s.cfg.Engine) {
		writeEngineError(w, engine.ErrUnsupportedCapability)
		return
	}

	var defaults domain.RegistryDefaults
	var settings toolGraphSettingsView
	if autoTrace {
		defaults, err = s.cfg.Store.GetRegistryDefaults(ctx)
		if err != nil {
			writeDomainError(w, err)
			return
		}
		settings = computeToolGraphSettings(defaults.ToolGraphJSON, &project.ToolGraphJSON)
		if !acl.CanAutoProcess || !settings.Effective {
			writeTraceSkip(w, traceSkipPolicy)
			return
		}
	}

	stopHash := ""
	if req.Kind == engine.IngestKindCaptureQA && agent.Kind == hooks.HostCodex && req.Provenance.Transcript == "null" {
		stopHash = captureStopHash(req, content.(map[string]any))
	}
	if req.Kind == engine.IngestKindCaptureQA && s.replayAuxiliaryCapture(w, ctx, req, agent, project, content, manual, stopHash) {
		return
	}

	// A Stop hook can omit the question once the prompt has been acknowledged.
	// Restore its original pair from the same authorized event on re-send.
	if req.Kind == engine.IngestKindCaptureQA && req.SessionID != "" {
		if fields, ok := content.(map[string]any); ok {
			if question, _ := fields["question"].(string); strings.TrimSpace(question) == "" {
				if err := s.restoreCapturePrompt(ctx, req, project.DatasetID, agent, fields); err != nil {
					writeDomainError(w, err)
					return
				}
			}
		}
	}

	var pairedPrompt pendingPrompt
	usedPendingPrompt := false
	if req.Kind == engine.IngestKindCaptureQA && strings.TrimSpace(req.SessionID) != "" {
		if fields, ok := content.(map[string]any); ok {
			questionText, _ := fields["question"].(string)
			answerText, _ := fields["answer"].(string)
			if strings.TrimSpace(questionText) == "" && strings.TrimSpace(answerText) != "" {
				explicitTurnID := strings.TrimSpace(req.TurnID)
				if explicitTurnID == "" {
					if rawTurnID, ok := fields["turn_id"].(string); ok {
						explicitTurnID = strings.TrimSpace(rawTurnID)
					}
				}
				pending, found := s.prompts.peekPending(agent.ID, req.SessionID, project.DatasetID, explicitTurnID, req.MessageID)
				if !found {
					writeJSON(w, http.StatusOK, map[string]any{
						"ok": true, "accepted": false, "status": "skipped_missing_question",
						"project_id": project.ID, "dataset_id": project.DatasetID,
					})
					return
				}
				pairedPrompt = pending
				usedPendingPrompt = true
				fields["question"] = pending.Prompt
				existingPromptTime, _ := fields["prompt_time"].(string)
				if strings.TrimSpace(existingPromptTime) == "" && pending.PromptTime != "" {
					fields["prompt_time"] = pending.PromptTime
				}
			}
		}
	}
	var normalizedTrace map[string]any
	var command traceCommandInfo
	if req.Kind == engine.IngestKindCaptureTrace {
		fields := content.(map[string]any)
		if req.MessageID == "" && req.CaptureKey == "" && req.IdempotencyKey == "" {
			if observation := hookTraceObservation(req, agent.Kind); observation != nil {
				callID := observation.CallID
				if callID == "" {
					callID = stringField(fields, "call_id")
				}
				if callID != "" {
					req.MessageID = "tool:" + callID
				}
			}
		}
		normalizedTrace = maps.Clone(fields)
		var uncertainExit bool
		command, uncertainExit = normalizeTraceAdmission(req, normalizedTrace, agent.Kind)
		hostMatches := req.Host == "" || traceAdmissionHost(req.Host) == traceAdmissionHost(agent.Kind)
		if autoTrace && hostMatches && lowSignalAutoTrace(agent.Kind, normalizedTrace, command, uncertainExit) {
			writeTraceSkip(w, traceSkipLowSignal)
			return
		}
	}
	if s.filterCapture(w, ctx, req, agent, project, content) {
		if usedPendingPrompt {
			s.prompts.ackPending(agent.ID, req.SessionID, pairedPrompt)
		}
		return
	}
	if normalizedTrace != nil {
		// QA filtering applies credential rules without classifying tool paths.
		credentials := req
		credentials.Kind = engine.IngestKindCaptureQA
		if s.filterCapture(w, ctx, credentials, agent, project, tracePrivacySupplements(normalizedTrace, hookTraceObservation(req, agent.Kind), command)) {
			return
		}
	}
	codexPair := usedPendingPrompt && exactCodexCapturePair(req, agent, project, pairedPrompt, manual)
	if codexPair && pairedPrompt.Provenance.Incomplete && codexTemplatePrompt(pairedPrompt.Prompt) {
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "accepted": false, "status": "skipped_missing_question",
			"project_id": project.ID, "dataset_id": project.DatasetID})
		return
	}
	req.Content, err = json.Marshal(content)
	if err != nil {
		writeDomainError(w, err)
		return
	}
	req.EngineUserID = ""
	if req.UserID == "" {
		req.UserID = agent.PrincipalID
	}
	receiptUser := req.UserID
	if receiptUser == "" {
		receiptUser = agent.ID
	}
	explicitSession := req.SessionID
	if req.SessionID == "" {
		req.SessionID = agent.ID
	}
	req.SourceMeta.SessionID = req.SessionID
	if req.ExtractMode == "" {
		req.ExtractMode = captureExtractDefault
	}
	requestKey := req.CaptureKey
	if requestKey == "" {
		requestKey = req.IdempotencyKey
	}
	req.IdempotencyKey = ""
	canonical, err := json.Marshal(req.inboxPayload)
	if err != nil {
		writeDomainError(w, err)
		return
	}
	payloadHash := digest(canonical)
	var previousTraceDigests []string
	var previousPrimaryTraceDigest string
	var legacyTraceDigest func(string) string
	if req.Kind == engine.IngestKindCaptureTrace {
		fields := content.(map[string]any)
		payloadHash, previousTraceDigests, previousPrimaryTraceDigest, legacyTraceDigest = traceRequestIdentity(req, fields, agent.Kind, payloadHash)
		content = normalizedTrace
		req.Content, err = json.Marshal(trimTraceContent(normalizedTrace, command))
		if err != nil {
			writeDomainError(w, err)
			return
		}
	}
	if req.MessageID == "" {
		req.MessageID = requestKey
	}
	var traceFallbacks []domain.LegacyTraceFallback
	if req.MessageID == "" {
		req.MessageID = payloadHash
		addFallback := func(oldDigest string) {
			if oldDigest == "" || oldDigest == payloadHash {
				return
			}
			oldKey := tupleDigest(agent.ID, project.DatasetID, receiptUser, req.SessionID, oldDigest, string(req.Kind))
			traceFallbacks = append(traceFallbacks, domain.LegacyTraceFallback{
				CaptureKey: oldKey, MessageID: oldDigest, InboxID: tupleDigest(agent.ID, project.DatasetID, oldKey), Digest: oldDigest,
			})
		}
		for _, candidate := range previousTraceDigests {
			addFallback(candidate)
		}
		addFallback(previousPrimaryTraceDigest)
		if legacyTraceDigest != nil {
			addFallback(legacyTraceDigest(""))
		}
	}
	captureKey := tupleDigest(agent.ID, project.DatasetID, receiptUser, req.SessionID, req.MessageID, string(req.Kind))
	if requestKey != "" {
		captureKey = tupleDigest(agent.ID, project.DatasetID, requestKey)
	}
	if req.Kind == engine.IngestKindCaptureQA && strings.TrimSpace(req.SourceMeta.ContextDate) == "" {
		req.SourceMeta.ContextDate = captureQAContextDate(content)
	}
	req.IdempotencyKey = tupleDigest(agent.ID, project.DatasetID, captureKey)
	var archive *domain.CaptureArchiveInput
	if req.Kind == engine.IngestKindCaptureQA || req.Kind == engine.IngestKindCaptureTrace {
		policySeed := "1"
		if autoTrace {
			policySeed = "2"
		} else {
			defaults, err = s.cfg.Store.GetRegistryDefaults(ctx)
			if err != nil {
				writeDomainError(w, err)
				return
			}
			settings = computeToolGraphSettings(defaults.ToolGraphJSON, &project.ToolGraphJSON)
		}
		purpose := captureDeliveryPurpose(req.Kind, manual, acl.CanAutoProcess, settings.Effective)
		req.ExtractMode = captureExtractDefault
		fields, _ := content.(map[string]any)
		rawTime, _ := fields["time"].(string)
		var eventAt string
		if event, parseErr := time.Parse(time.RFC3339Nano, rawTime); parseErr == nil {
			eventAt = domain.FormatUTCMicro(event)
		}
		title, _ := fields["question"].(string)
		archive = &domain.CaptureArchiveInput{EventAt: eventAt, ExplicitManual: manual, Title: truncateRunes(strings.TrimSpace(title), 160), DeliveryPurpose: purpose,
			PolicyVersion: tupleDigest(policySeed, strconv.Itoa(acl.AutoCaptureVersion), strconv.Itoa(defaults.Revision), defaults.ToolGraphJSON, project.ToolGraphJSON)}
	}
	encoded, err := json.Marshal(req.inboxPayload)
	if err != nil {
		writeDomainError(w, err)
		return
	}
	receipt := domain.CaptureReceipt{CaptureKey: captureKey, UserID: receiptUser, DatasetID: project.DatasetID,
		SessionID: req.SessionID, MessageID: req.MessageID, PayloadSHA256: payloadHash, EntryType: string(req.Kind)}
	itemID := tupleDigest(agent.ID, project.DatasetID, captureKey)
	enqueueInput := domain.EnqueueCaptureInput{
		Receipt: receipt,
		Inbox: domain.CaptureInboxItem{
			ID: itemID, ProjectID: project.ID, DatasetID: project.DatasetID, AgentID: agent.ID,
			SessionID: req.SessionID, MessageID: req.MessageID, CaptureKey: captureKey,
			Kind: string(req.Kind), PayloadJSON: string(encoded),
		},
		Limits:                     s.captureLimits(),
		Archive:                    archive,
		PreviousTraceDigests:       previousTraceDigests,
		PreviousPrimaryTraceDigest: previousPrimaryTraceDigest,
		LegacyTraceDigest:          legacyTraceDigest,
		LegacyTraceFallbacks:       traceFallbacks,
	}
	if explicitSession != "" {
		enqueueInput.SessionBinding = &domain.SessionBinding{
			SessionKey: sessionBindingKey(agent.ID, explicitSession),
			ProjectID:  project.ID,
			UpdatedAt:  float64(time.Now().UnixMilli()) / 1000,
		}
		parentSessionID := strings.TrimSpace(req.ParentSessionID)
		subagentRole := strings.TrimSpace(req.SubagentRole)
		if ext := req.SourceMeta.ExternalMetadata; ext != nil {
			if parentSessionID == "" {
				if v, ok := ext["parent_session_id"].(string); ok {
					parentSessionID = strings.TrimSpace(v)
				}
			}
			if subagentRole == "" {
				if v, ok := ext["subagent_role"].(string); ok {
					subagentRole = strings.TrimSpace(v)
				}
			}
		}
		if parentSessionID != "" && parentSessionID == req.SessionID {
			parentSessionID = ""
			subagentRole = ""
		}
		if archive != nil {
			archive.ParentSessionID, archive.SubagentRole = parentSessionID, subagentRole
		}
		if parentSessionID != "" || subagentRole != "" {
			enqueueInput.SessionRelation = &domain.SessionRelation{
				DatasetID:       project.DatasetID,
				SessionID:       req.SessionID,
				ParentSessionID: parentSessionID,
				SubagentRole:    subagentRole,
			}
		}
	}
	if codexPair && !pairedPrompt.Provenance.Incomplete && enqueueInput.SessionRelation == nil {
		knownSource, err := s.knownCaptureSource(ctx, project.DatasetID, req.SessionID)
		if err != nil {
			writeDomainError(w, err)
			return
		}
		fields := content.(map[string]any)
		answer, _ := fields["answer"].(string)
		if rule := codexAuxiliaryRule(pairedPrompt.Prompt, answer); rule != "" && !knownSource {
			archive.DeliveryPurpose = "archive_only"
			archive.AuxiliaryKind = rule
			archive.AuxiliaryTurnID = req.TurnID
			archive.StopHash, archive.AnswerHash = stopHash, digest([]byte(answer))
			archive.QuestionHash = digest([]byte(pairedPrompt.Prompt))

		}
	}
	result, err := s.cfg.Store.ReserveAndEnqueueCapture(ctx, enqueueInput)
	if errors.Is(err, domain.ErrConflict) {
		writeError(w, http.StatusConflict, "capture_conflict", "capture key already has another payload or scope")
		return
	}
	if errors.Is(err, domain.ErrInboxCapacityExceeded) {
		writeError(w, http.StatusInsufficientStorage, "inbox_capacity_exceeded", "capture inbox capacity limit reached")
		return
	}
	if err != nil {
		writeDomainError(w, err)
		return
	}
	if usedPendingPrompt {
		s.prompts.ackPending(agent.ID, explicitSession, pairedPrompt)
	}
	response := map[string]any{
		"ok": true, "accepted": true,
		"capture_key": result.Receipt.CaptureKey, "project_id": project.ID, "dataset_id": project.DatasetID,
	}
	status := http.StatusOK
	if !result.Deduplicated {
		if result.NeedsInboxWake {
			s.inbox.Notify()
		}
		status = http.StatusAccepted
		response["inbox_id"] = result.InboxItem.ID
		response["status"] = result.InboxItem.Status
		response["deduplicated"] = false
	} else {
		response["deduplicated"] = true
		if result.HasInboxItem {
			response["inbox_id"] = result.InboxItem.ID
			response["status"] = result.InboxItem.Status
		} else {
			response["status"] = result.Receipt.Status
		}
	}
	if archive != nil && archive.AuxiliaryKind != "" {
		response["auxiliary_kind"] = archive.AuxiliaryKind
		response["queued"] = false
	}
	if result.DeliveryPurpose != "" {
		response["archived"] = true
		response["archive_id"] = result.ArchiveID
		response["delivery_purpose"] = result.DeliveryPurpose
		if result.DeliveryPurpose == "archive_only" {
			response["status"] = "archived_only"
		}
	}
	if result.Deleted {
		response["accepted"] = false
		response["archived"] = false
		response["status"] = "deleted"
	} else {
		s.clearHookErrorForProjectAgent(project.ID, agent.ID)
	}
	writeJSON(w, status, response)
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
		Store:      s.cfg.Store,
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

	owners, err := s.cfg.Store.SessionOwners(ctx, sid)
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

	activeRows, err := s.cfg.Store.RegisteredProjectDatasets(ctx)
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

	captureDatasets, err := s.cfg.Store.CaptureSessionDatasets(ctx, sid)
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

	removedOwnerDatasets, err := s.cfg.Store.RemovedSessionOwnerDatasets(ctx, sid)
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
	bindings, err := s.cfg.Store.SessionBindingReferences(ctx, sid, bindingSuffix)
	if err != nil {
		log.Printf("gateway recall session binding lookup: %s", sanitizeError(err))
		return sessionOwnershipConflict, ""
	}
	bindingAuthorized := false
	for _, b := range bindings {
		if !sessionBindingMatchesSession(b.SessionKey, sid) {
			continue
		}
		project, pErr := s.cfg.Store.GetProject(ctx, b.ProjectID)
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
		exists, err := s.cfg.Store.HasManagedArchivedSession(ctx, ds, sid)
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
			acl, aclErr := s.cfg.Store.EvaluateProjectACL(ctx, resolvedProjectID, agent.ID)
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
	if _, err := s.cfg.Store.RecordRecallQuery(ctx, event); err != nil {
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
	project, err := s.hookProject(ctx, req.hookScope, agent.ID)
	if errors.Is(err, domain.ErrNotFound) {
		s.observeUnassociatedWorkspace(ctx, req.hookScope, agent, "hook_session_end")
		writeError(w, 403, "project_access_denied", "managed project required")
		return
	}
	if err != nil {
		writeDomainError(w, err)
		return
	}
	if recall.IsProtectedProject(project) {
		s.recordHookError(agent.ID, "session_end", "project_write_denied", "project_protected", project.ID)
		writeError(w, 403, "project_protected", "host capture is disabled for protected projects")
		return
	}
	if project.DatasetID == "" {
		writeError(w, 403, "project_access_denied", "managed project required")
		return
	}
	acl, err := s.cfg.Store.EvaluateProjectACL(ctx, project.ID, agent.ID)
	if errors.Is(err, domain.ErrForbidden) || err == nil && acl.Access != domain.AccessMaintain {
		s.recordHookError(agent.ID, "session_end", "project_write_denied", "dataset_write_denied", project.ID)
		writeError(w, 403, "dataset_write_denied", "project maintain access required")
		return
	}
	if err != nil {
		writeDomainError(w, err)
		return
	}
	manual := req.Mode == "manual" || strings.EqualFold(r.Header.Get("X-Memlane-Capture-Mode"), "manual")
	if !manual && !acl.CanCapture {
		s.recordHookError(agent.ID, "session_end", "project_disabled", "capture_paused", project.ID)
		writeJSON(w, 403, map[string]any{"error": "capture_paused", "message": "automatic capture is paused",
			"capture_scope": acl.CaptureScope, "project_auto_capture": acl.ProjectAutoCapture, "auto_capture_version": acl.AutoCaptureVersion})
		return
	}

	manualQueued := 0
	if len(req.ArchiveIDs) > 0 {
		if !manual || len(req.ArchiveIDs) > 50 {
			writeDomainError(w, domain.ErrInvalidArgument)
			return
		}
		userID := agent.PrincipalID
		if userID == "" {
			userID = agent.ID
		}
		scope := domain.CaptureArchiveScope{DatasetID: project.DatasetID, SessionID: req.SessionID, AgentID: agent.ID, UserID: userID}
		manualQueued, err = s.cfg.Store.QueueArchivedQA(ctx, project.ID, scope, dedupeTrimmedStrings(req.ArchiveIDs), s.captureLimits())
		if err != nil {
			if errors.Is(err, domain.ErrInboxCapacityExceeded) {
				writeError(w, http.StatusInsufficientStorage, "inbox_capacity_exceeded", "capture inbox capacity limit reached")
			} else {
				writeDomainError(w, err)
			}
			return
		}
		s.inbox.Notify()
		writeJSON(w, http.StatusAccepted, map[string]any{"ok": true, "queued": manualQueued > 0, "archive_qa_queued": manualQueued,
			"project_id": project.ID, "dataset_id": project.DatasetID, "session_id": req.SessionID})
		return
	}
	s.prompts.clear(agent.ID, req.SessionID)
	needsConsolidation, err := s.inbox.sessionNeedsConsolidation(ctx, project.DatasetID, req.SessionID, agent.ID)
	if err != nil {
		writeDomainError(w, err)
		return
	}
	s.inbox.Notify()
	queued := false
	flushStatus := "skipped"
	if needsConsolidation && (manual || acl.CanAutoProcess) {
		res, err := s.inbox.ScheduleSessionFlushJob(ctx, project.ID, project.DatasetID, req.SessionID)
		if err != nil {
			writeDomainError(w, err)
			return
		}
		flushStatus = string(res)
		queued = res == FlushScheduled
	}
	writeJSON(w, http.StatusAccepted, map[string]any{
		"ok":                true,
		"queued":            queued,
		"flush_status":      flushStatus,
		"archive_qa_queued": manualQueued,
		"project_id":        project.ID,
		"dataset_id":        project.DatasetID,
		"session_id":        req.SessionID,
	})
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
