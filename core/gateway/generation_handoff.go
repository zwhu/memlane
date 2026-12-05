package gateway

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/zwhu/memlane/core/domain"
	"github.com/zwhu/memlane/core/engine"
)

var modelDigest = regexp.MustCompile(`^[A-Za-z0-9_-]{1,128}$`)

func (s *Server) applyConfig(ctx context.Context, p domain.GenerationProfile) (map[string]any, string, error) {
	return s.applyConfigWithEvidence(ctx, p, nil)
}

func (s *Server) applyConfigWithEvidence(ctx context.Context, p domain.GenerationProfile, frozenEvidence map[string]string) (map[string]any, string, error) {
	_, endpoint, key, err := s.modelConnection(p)
	if err != nil {
		return nil, "", err
	}
	if (p.Mode == "provider" || p.Mode == "in_session" && p.Provider != "") && p.Provider != "ollama" && key == "" {
		return nil, "", domain.ErrForbidden
	}
	cfg := map[string]any{"mode": p.Mode, "model": p.Model}
	if p.AgentModelMode == "custom" {
		cfg["agent_model_mode"] = p.AgentModelMode
		if p.ReasoningEffort != "" {
			cfg["reasoning_effort"] = p.ReasoningEffort
		}
	}
	for name, value := range map[string]string{"provider": p.Provider, "endpoint": endpoint, "bridge_kind": p.BridgeKind,
		"bridge_provider": p.BridgeProvider, "api_key": key} {
		if value != "" {
			cfg[name] = value
		}
	}
	if p.Temperature != nil {
		cfg["temperature"] = *p.Temperature
	}
	if p.MaxOutputTokens != nil {
		cfg["max_output_tokens"] = *p.MaxOutputTokens
	}
	if p.MaxConcurrentRequests != nil {
		cfg["max_concurrent_requests"] = *p.MaxConcurrentRequests
	}
	if p.Provider == "ollama" {
		if len(frozenEvidence) > 0 {
			cfg["ollama_schema_evidence"] = maps.Clone(frozenEvidence)
		} else {
			evidence, err := s.latestOllamaSchemaEvidence(ctx, p.Digest)
			if err != nil {
				return nil, "", err
			}
			if len(evidence) > 0 {
				cfg["ollama_schema_evidence"] = evidence
			}
		}
	}
	return cfg, key, nil
}

func (s *Server) latestOllamaSchemaEvidence(ctx context.Context, digest string) (map[string]string, error) {
	return s.store.OllamaSchemaEvidence(ctx, digest)
}

type handoffStoredPayload struct {
	OllamaSchemaEvidence map[string]string `json:"ollama_schema_evidence,omitempty"`
	AppliedModelDigest   string            `json:"applied_model_digest,omitempty"`
}

func decodeHandoffPayload(raw string) handoffStoredPayload {
	var out handoffStoredPayload
	_ = json.Unmarshal([]byte(raw), &out)
	return out
}

func encodeHandoffPayload(p handoffStoredPayload) string {
	raw, _ := json.Marshal(p)
	return string(raw)
}

func (s *Server) serveHandoffs(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	inbox, err := s.inbox.Summary(ctx, "")
	if writeDomainError(w, err) {
		return
	}
	var result any
	if op := r.PathValue("op"); op != "" {
		var row domain.GenerationHandoff
		row, err = s.store.GetGenerationHandoff(ctx, op)
		if writeDomainError(w, err) {
			return
		}
		if isPendingGenerationHandoff(row) {
			s.maybeReconcileHandoffs(ctx, true)
			if refreshed, refreshErr := s.store.GetGenerationHandoff(ctx, op); refreshErr == nil {
				row = refreshed
			}
		}
		result = publicHandoff(row)
	}
	writeJSON(w, 200, map[string]any{"handoff": result, "pending_sessions": inbox.Pending, "running_sessions": inbox.Processing})
}

func publicHandoff(v domain.GenerationHandoff) map[string]any {
	status := cleanReceipt(v.Status)
	switch status {
	case "failed":
		status = "not_applied"
	case "result_unknown":
		status = "unknown"
	}
	reason := ""
	switch v.Reason {
	case "generation_stop_unconfirmed", "model_apply_failed", "model_apply_unconfirmed", "operation_receipt_mismatch", "active_commit_failed":
		reason = v.Reason
	}
	return map[string]any{"operation_id": safeModelDigest(v.OperationID), "status": status, "reason": reason,
		"reference": generationRef{safeModelDigest(v.ProfileID), v.ProfileRevision}, "cancelled_sessions": v.CancelledSessions}
}

func (s *Server) selectNextGeneration(w http.ResponseWriter, r *http.Request, in profileSelection) {
	ctx := r.Context()
	s.generationMu.Lock()
	defer s.generationMu.Unlock()
	_, err := s.generationStateAt(ctx, in.ExpectedRevision)
	if writeDomainError(w, err) {
		return
	}
	p, err := s.selectedProfile(ctx, in)
	if writeDomainError(w, err) {
		return
	}
	if !s.requireGenerationValidation(w, ctx, p, "validate this revision before selecting it") {
		return
	}
	receipt := map[string]any{"next": generationRef{p.ProfileID, p.Revision}}

	err = s.store.SelectNextGeneration(ctx, p.ProfileID, p.Revision, in.OperationID, receipt)

	if writeDomainError(w, err) {
		return
	}
	writeJSON(w, 200, map[string]any{"result": receipt})
}

// The engine can spend 30 seconds draining old work before replying.
const handoffApplyTimeout = 45 * time.Second

func (s *Server) applyRegisteredHandoff(ctx context.Context, req engine.ApplyModelRequest) (engine.ApplyModelResult, error) {
	applyCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), handoffApplyTimeout)
	defer cancel()
	return s.cfg.Models.ApplyModel(applyCtx, req)
}

func (s *Server) activateProfile(w http.ResponseWriter, r *http.Request) {
	if s.cfg.Models == nil {
		writeError(w, 503, "model_controller_unavailable", "model activation unavailable")
		return
	}
	var in profileSelection
	if !decodeJSON(w, r, s.cfg.MaxBodyBytes, &in) {
		return
	}
	if in.Profile != nil && r.Pattern == "PUT /v1/generation/next" {
		s.selectNextGeneration(w, r, in)
		return
	}
	ctx := r.Context()
	s.generationMu.Lock()
	defer s.generationMu.Unlock()
	p, err := s.selectedProfile(ctx, in)
	if writeDomainError(w, err) {
		return
	}
	if !s.requireGenerationValidation(w, ctx, p, "validate this revision before activation") {
		return
	}
	cfg, key, err := s.applyConfig(ctx, p)
	if err != nil {
		writeError(w, 503, "generation_credential_unavailable", "model configuration unavailable")
		return
	}
	prior, err := s.store.GetGenerationConfiguration(ctx)
	if writeDomainError(w, err) {
		return
	}
	op := in.OperationID
	if op == "" {
		op = rand.Text()
	} else if !profileID.MatchString(op) || containsCredential(op, []string{key}) {
		writeDomainError(w, domain.ErrInvalidArgument)
		return
	}
	if existing, err := s.store.GetGenerationHandoff(ctx, op); err == nil {
		if existing.ProfileID != p.ProfileID || existing.ProfileRevision != p.Revision {
			writeError(w, 409, "operation_id_conflict", "handoff operation already recorded")
			return
		}
		if existing.Status == "result_unknown" || existing.Status == "applying" {
			s.reconcileHandoffsLocked(ctx, true)
			if refreshed, refreshErr := s.store.GetGenerationHandoff(ctx, op); refreshErr == nil {
				existing = refreshed
			}
		}
		frozen := decodeHandoffPayload(existing.PayloadJSON).AppliedModelDigest
		writeActivationOutcome(w, r, existing, frozen, key)
		return
	} else if !errors.Is(err, domain.ErrNotFound) {
		writeDomainError(w, err)
		return
	}

	if writeDomainError(w, checkGenerationRevision(prior, in.ExpectedRevision)) {
		return
	}

	// R1-04: Reject concurrent second switch while another handoff is still unconfirmed.
	if hasPending, err := s.hasPendingGenerationHandoffs(ctx); err != nil {
		writeDomainError(w, err)
		return
	} else if hasPending {
		s.reconcileHandoffsLocked(ctx, true)
		stillPending, err := s.hasPendingGenerationHandoffs(ctx)
		if writeDomainError(w, err) {
			return
		}
		if stillPending {
			writeError(w, 409, "generation_handoff_in_progress", "another model handoff is awaiting confirmation")
			return
		}
		// Reload prior state if reconciliation just committed a different active profile.
		prior, err = s.store.GetGenerationConfiguration(ctx)
		if writeDomainError(w, err) {
			return
		}
		if writeDomainError(w, checkGenerationRevision(prior, in.ExpectedRevision)) {
			return
		}
	}

	evidence, _ := cfg["ollama_schema_evidence"].(map[string]string)
	storedPayload := handoffStoredPayload{OllamaSchemaEvidence: maps.Clone(evidence)}
	receipt := domain.GenerationHandoff{OperationID: op, ProfileID: p.ProfileID, ProfileRevision: p.Revision, Digest: p.Digest,
		PreviousProfileID: prior.ActiveProfileID, PreviousRevision: prior.ActiveRevision, Status: "applying",
		StartedAt: monitorUnix(time.Now()), PayloadJSON: encodeHandoffPayload(storedPayload)}
	if writeDomainError(w, s.store.UpsertGenerationHandoff(ctx, receipt)) {
		return
	}
	res, applyErr := s.applyRegisteredHandoff(ctx, engine.ApplyModelRequest{GenerationConfig: cfg, OutputLanguage: s.cfg.OutputLanguage, OperationID: op})
	persist, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	receipt.EndedAt = monitorUnix(time.Now())
	switch {
	case applyErr != nil && isExplicitEngineRejection(applyErr):
		receipt.Status, receipt.Reason = "failed", handoffRejectionReason(applyErr)
	case applyErr == nil && (!res.OK || !res.Applied):
		receipt.Status, receipt.Reason = "failed", "model_apply_failed"
	case applyErr != nil:
		receipt.Status, receipt.Reason = "result_unknown", "model_apply_unconfirmed"
	case res.OperationID != "" && res.OperationID != op:
		receipt.Status, receipt.Reason = "result_unknown", "operation_receipt_mismatch"
	default:
		err = s.store.SetActiveGeneration(persist, p.ProfileID, p.Revision)
		if err == nil {
			err = s.clearStartupModelError(persist)
		}
		if err == nil {
			appliedDigest := safeModelDigest(res.ModelDigest, key)
			if appliedDigest == "" {
				appliedDigest, _ = computeApplyModelDigest(cfg)
			}
			storedPayload.AppliedModelDigest = appliedDigest
			receipt.PayloadJSON = encodeHandoffPayload(storedPayload)
			receipt.Status, receipt.ActiveCommitted = "applied", true
			s.freezeActiveDigest(p.ProfileID, p.Revision, appliedDigest)
			s.PublishEvent("generation_updated", "", "")
		} else {
			receipt.Status, receipt.Reason = "result_unknown", "active_commit_failed"
		}
	}
	if writeDomainError(w, errors.Join(err, s.store.UpsertGenerationHandoff(persist, receipt))) {
		return
	}
	if receipt.Status == "result_unknown" {
		s.resetReconcileBackoff()
	} else if receipt.ActiveCommitted && s.inbox != nil {
		s.inbox.Notify()
	}
	writeActivationOutcome(w, r, receipt, res.ModelDigest, key)
}

func (s *Server) requireGenerationValidation(w http.ResponseWriter, ctx context.Context, p domain.GenerationProfile, message string) bool {
	if p.Mode == "agent_bridge" && p.AgentModelMode != "custom" || p.Mode == "in_session" && p.Provider == "" {
		return true
	}
	valid, err := s.store.IsGenerationDigestValidated(ctx, p.Digest)
	if writeDomainError(w, err) {
		return false
	}
	if !valid {
		writeError(w, 409, "validation_required", message)
	}
	return valid
}

func writeActivationOutcome(w http.ResponseWriter, r *http.Request, receipt domain.GenerationHandoff, modelDigest, key string) {
	switch {
	case r.Pattern == "POST /v1/generation/handoffs":
		writeJSON(w, 200, map[string]any{"handoff": publicHandoff(receipt)})
	case receipt.ActiveCommitted:
		writeJSON(w, 200, map[string]any{"ok": true, "applied": true, "active_committed": true, "operation_id": receipt.OperationID,
			"profile_id": receipt.ProfileID, "revision": receipt.ProfileRevision, "model_digest": safeModelDigest(modelDigest, key)})
	case receipt.Status == "result_unknown" || receipt.Status == "applying":
		writeError(w, 502, "result_unknown", "model activation outcome unconfirmed")
	default:
		writeError(w, 502, "model_apply_failed", "engine did not confirm activation")
	}
}

// ApplyActiveGeneration restores the selected profile without changing its selection.
func (s *Server) ApplyActiveGeneration(ctx context.Context) error {
	s.generationMu.Lock()
	defer s.generationMu.Unlock()
	// R2-01: Reconcile any pending handoffs before applying Store's active profile so
	// reconnecting to a live engine that already switched to B never overwrites B with old A.
	if hasPending, err := s.hasPendingGenerationHandoffs(ctx); err == nil && hasPending {
		s.reconcileHandoffsLocked(ctx, true)
	}
	state, err := s.store.GetGenerationConfiguration(ctx)
	if err != nil {
		s.setStartupModelError("startup_state_unavailable")
		return errors.New("could not read active generation selection")
	}
	if state.ActiveProfileID == "" || state.ActiveRevision <= 0 {
		s.setStartupModelError("")
		s.freezeActiveDigest("", 0, "")
		if state.StartupError != "" {
			persist, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
			defer cancel()
			_ = s.store.SetGenerationStartupError(persist, "")
		}
		return nil
	}
	p, err := s.store.GetGenerationProfile(ctx, state.ActiveProfileID, state.ActiveRevision)
	var reason string
	var appliedDigest string
	switch {
	case err != nil || p.Removed:
		reason = "startup_profile_unavailable"
	case s.cfg.Models == nil:
		reason = "startup_model_controller_unavailable"
	default:
		frozenEv := s.latestAppliedPayloadForProfile(ctx, p.ProfileID, p.Revision).OllamaSchemaEvidence
		config, key, configErr := s.applyConfigWithEvidence(ctx, p, frozenEv)
		if configErr != nil {
			reason = "startup_model_configuration_unavailable"
		} else {
			op := "startup-" + rand.Text()
			res, applyErr := s.cfg.Models.ApplyModel(ctx, engine.ApplyModelRequest{
				GenerationConfig: config, OutputLanguage: s.cfg.OutputLanguage, OperationID: op,
			})
			if applyErr != nil || !res.OK || !res.Applied || (res.OperationID != "" && res.OperationID != op) {
				reason = "startup_model_apply_failed"
			} else {
				appliedDigest = safeModelDigest(res.ModelDigest, key)
				if appliedDigest == "" {
					appliedDigest, _ = computeApplyModelDigest(config)
				}
			}
		}
	}
	s.setStartupModelError(reason)
	persist, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	if err := s.store.SetGenerationStartupError(persist, reason); err != nil {
		return fmt.Errorf("could not persist startup generation status (%s)", reason)
	}
	if reason != "" {
		return errors.New(reason)
	}
	s.freezeActiveDigest(state.ActiveProfileID, state.ActiveRevision, appliedDigest)
	if s.inbox != nil {
		s.inbox.Notify()
	}
	return nil
}

// RecordStartupGenerationFailure ensures startup model failures remain visible
// and pause extraction even when persisting startup_error failed.
func (s *Server) RecordStartupGenerationFailure(ctx context.Context, err error) {
	if err == nil {
		return
	}
	code := s.startupModelError()
	if code == "" {
		code = cleanReceipt(err.Error())
	}
	if code == "" {
		code = "startup_model_apply_failed"
	}
	s.setStartupModelError(code)
	persist, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	_ = s.store.SetGenerationStartupError(persist, code)
}

func (s *Server) startupModelError() string {
	s.startupModelMu.Lock()
	defer s.startupModelMu.Unlock()
	return s.startupModelErr
}

func (s *Server) setStartupModelError(code string) {
	s.startupModelMu.Lock()
	s.startupModelErr = code
	s.startupModelMu.Unlock()
}

func (s *Server) clearStartupModelError(ctx context.Context) error {
	if err := s.store.SetGenerationStartupError(ctx, ""); err != nil {
		return err
	}
	s.setStartupModelError("")
	return nil
}

func (s *Server) freezeActiveDigest(profileID string, revision int, modelDigest string) {
	s.activeDigestMu.Lock()
	s.activeDigestProfileID = profileID
	s.activeDigestRevision = revision
	s.activeDigestValue = modelDigest
	s.activeDigestMu.Unlock()
}

func (s *Server) frozenActiveDigest(profileID string, revision int) string {
	s.activeDigestMu.Lock()
	defer s.activeDigestMu.Unlock()
	if s.activeDigestProfileID == profileID && s.activeDigestRevision == revision && s.activeDigestValue != "" {
		return s.activeDigestValue
	}
	return ""
}

func (s *Server) latestAppliedPayloadForProfile(ctx context.Context, profileID string, revision int) handoffStoredPayload {
	rows, err := s.store.ListGenerationHandoffs(ctx)
	if err != nil {
		return handoffStoredPayload{}
	}
	for i := len(rows) - 1; i >= 0; i-- {
		if domain.HasOperationID(rows[i].OperationID) && rows[i].ProfileID == profileID && rows[i].ProfileRevision == revision && rows[i].Status == "applied" {
			return decodeHandoffPayload(rows[i].PayloadJSON)
		}
	}
	return handoffStoredPayload{}
}

func isExplicitEngineRejection(err error) bool {
	if err == nil {
		return false
	}
	if strings.Contains(err.Error(), "generation_stop_unconfirmed") {
		return true
	}
	if errors.Is(err, engine.ErrConflict) || errors.Is(err, engine.ErrModelDigestMismatch) {
		return false
	}
	var engErr *engine.EngineError
	if errors.As(err, &engErr) && engErr != nil {
		if engErr.Code == "generation_stop_unconfirmed" {
			return true
		}
		if engErr.StatusCode == http.StatusConflict {
			return false
		}
		if engErr.StatusCode >= 400 && engErr.StatusCode < 500 {
			return true
		}
		if engErr.StatusCode >= 500 || engErr.StatusCode == 0 {
			return false
		}
	}
	return errors.Is(err, engine.ErrInvalidArgument) ||
		errors.Is(err, engine.ErrUnauthorized) ||
		errors.Is(err, engine.ErrForbidden) ||
		errors.Is(err, engine.ErrNotFound)
}

// The native engine uses Python-compatible canonical JSON for persisted digests.
func computeApplyModelDigest(cfg map[string]any) (string, error) {
	var buf bytes.Buffer
	if err := writeModelJSON(&buf, cfg); err != nil {
		return "", err
	}
	return digest(buf.Bytes()), nil
}

var modelJSONEscape = regexp.MustCompile("\\\\(?:u202[89]|u003[ce]|u0026|.)")

func writeModelJSONString(buf *bytes.Buffer, value string) {
	quoted, _ := json.Marshal(value)
	// Match entire escapes, including escaped backslashes, so a literal \u2028
	// in a model name remains a literal.
	buf.Write(modelJSONEscape.ReplaceAllFunc(quoted, func(escape []byte) []byte {
		switch string(escape) {
		case "\\u2028":
			return []byte("\u2028")
		case "\\u2029":
			return []byte("\u2029")
		case "\\u003c":
			return []byte("<")
		case "\\u003e":
			return []byte(">")
		case "\\u0026":
			return []byte("&")
		default:
			return escape
		}
	}))
}

func writeModelJSON(buf *bytes.Buffer, value any) error {
	switch value := value.(type) {
	case string:
		writeModelJSONString(buf, value)
	case map[string]string:
		object := make(map[string]any, len(value))
		for key, item := range value {
			object[key] = item
		}
		return writeModelJSON(buf, object)
	case map[string]any:
		buf.WriteByte('{')
		for i, key := range slices.Sorted(maps.Keys(value)) {
			if i > 0 {
				buf.WriteByte(',')
			}
			writeModelJSONString(buf, key)
			buf.WriteByte(':')
			if err := writeModelJSON(buf, value[key]); err != nil {
				return err
			}
		}
		buf.WriteByte('}')
	case []any:
		buf.WriteByte('[')
		for i, item := range value {
			if i > 0 {
				buf.WriteByte(',')
			}
			if err := writeModelJSON(buf, item); err != nil {
				return err
			}
		}
		buf.WriteByte(']')
	default:
		raw, err := json.Marshal(value)
		if err != nil {
			return err
		}
		var normalized any
		if err := decodeJSONWithNumbers(raw, &normalized); err != nil {
			return err
		}
		switch number := normalized.(type) {
		case nil, bool:
			buf.Write(raw)
		case json.Number:
			if !strings.ContainsAny(string(number), ".eE") {
				buf.Write(raw)
				return nil
			}
			f, err := number.Float64()
			if err != nil {
				return err
			}
			if abs := math.Abs(f); abs != 0 && (abs < 1e-4 || abs >= 1e16) {
				buf.WriteString(strconv.FormatFloat(f, 'e', -1, 64))
			} else {
				fixed := strconv.FormatFloat(f, 'f', -1, 64)
				buf.WriteString(fixed)
				if !strings.ContainsRune(fixed, '.') {
					buf.WriteString(".0")
				}
			}
		default:
			return writeModelJSON(buf, normalized)
		}
	}
	return nil
}

func (s *Server) expectedProfileDigestWithEvidence(ctx context.Context, profileID string, revision int, frozenEvidence map[string]string) (string, error) {
	if profileID == "" || revision <= 0 {
		return "", domain.ErrNotFound
	}
	p, err := s.store.GetGenerationProfile(ctx, profileID, revision)
	if err != nil {
		return "", err
	}
	if p.Removed {
		return "", domain.ErrForbidden
	}
	cfg, _, err := s.applyConfigWithEvidence(ctx, p, frozenEvidence)
	if err != nil {
		return "", err
	}
	return computeApplyModelDigest(cfg)
}

func (s *Server) hasPendingGenerationHandoffs(ctx context.Context) (bool, error) {
	return s.store.HasPendingGenerationHandoffs(ctx, "")
}

func isPendingGenerationHandoff(row domain.GenerationHandoff) bool {
	return domain.HasOperationID(row.OperationID) && (row.Status == "applying" || row.Status == "result_unknown")
}

func (s *Server) latestPendingHandoff(ctx context.Context) (domain.GenerationHandoff, bool, error) {
	rows, err := s.store.ListGenerationHandoffs(ctx)
	if err != nil {
		return domain.GenerationHandoff{}, false, err
	}
	for i := len(rows) - 1; i >= 0; i-- {
		if isPendingGenerationHandoff(rows[i]) {
			return rows[i], true, nil
		}
	}
	return domain.GenerationHandoff{}, false, nil
}

func (s *Server) resetReconcileBackoff() {
	s.reconcileMu.Lock()
	s.reconcileNext = time.Time{}
	s.reconcileBackoff = 0
	s.reconcileMu.Unlock()
}

func (s *Server) advanceReconcileBackoff() {
	s.reconcileMu.Lock()
	defer s.reconcileMu.Unlock()
	if s.reconcileBackoff <= 0 {
		s.reconcileBackoff = time.Second
	} else {
		s.reconcileBackoff = min(s.reconcileBackoff*2, 15*time.Second)
	}
	s.reconcileNext = time.Now().Add(s.reconcileBackoff)
}

func (s *Server) handoffReconcileDeferred() bool {
	s.reconcileMu.Lock()
	defer s.reconcileMu.Unlock()
	return time.Now().Before(s.reconcileNext)
}

func (s *Server) maybeReconcileHandoffs(ctx context.Context, force bool) {
	if s.cfg.Models == nil || !force && s.handoffReconcileDeferred() {
		return
	}
	if !s.generationMu.TryLock() {
		return
	}
	defer s.generationMu.Unlock()
	s.reconcileHandoffsLocked(ctx, force)
}

func (s *Server) reconcileHandoffsLocked(ctx context.Context, force bool) {
	if s.cfg.Models == nil || !force && s.handoffReconcileDeferred() {
		return
	}
	rows, err := s.store.ListGenerationHandoffs(ctx)
	if err != nil {
		s.advanceReconcileBackoff()
		return
	}
	resolvedAny, stillPending := false, false
	for _, row := range rows {
		if !isPendingGenerationHandoff(row) {
			continue
		}
		if s.reconcileRegisteredHandoff(ctx, row) {
			resolvedAny = true
		} else {
			stillPending = true
		}
	}
	if stillPending {
		s.advanceReconcileBackoff()
	} else {
		s.resetReconcileBackoff()
	}
	if resolvedAny && s.inbox != nil {
		s.inbox.Notify()
	}
}

func (s *Server) reconcileRegisteredHandoff(caller context.Context, row domain.GenerationHandoff) bool {
	// The receipt and the post-apply verification must outlive a disconnected poll.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(caller), handoffApplyTimeout+15*time.Second)
	defer cancel()
	readStatus := func() (engine.ModelStatusResult, error) {
		statusCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
		defer cancel()
		return s.cfg.Models.ModelStatus(statusCtx)
	}
	reject := func(reason string) bool {
		row.Status, row.Reason, row.ActiveCommitted = "failed", reason, false
		row.EndedAt = monitorUnix(time.Now())
		return s.store.UpsertGenerationHandoff(ctx, row) == nil
	}
	stored := decodeHandoffPayload(row.PayloadJSON)
	status, statusErr := readStatus()
	p, err := s.store.GetGenerationProfile(ctx, row.ProfileID, row.ProfileRevision)
	if errors.Is(err, domain.ErrNotFound) || (err == nil && p.Removed) {
		if statusErr == nil && status.OK && status.ModelDigest != "" &&
			status.ModelDigest != row.Digest && status.ModelDigest != stored.AppliedModelDigest {
			return reject("model_apply_failed")
		}
		return false
	}
	if err != nil {
		return false
	}
	cfg, key, err := s.applyConfigWithEvidence(ctx, p, stored.OllamaSchemaEvidence)
	if err != nil {
		return false
	}
	targetDigest, err := computeApplyModelDigest(cfg)
	if err != nil {
		return false
	}
	if statusErr == nil && status.OK && status.ModelDigest == targetDigest {
		if s.cfg.InProcessBridge {
			req := engine.ApplyModelRequest{GenerationConfig: cfg, OutputLanguage: s.cfg.OutputLanguage, OperationID: row.OperationID}
			res, applyErr := s.applyRegisteredHandoff(ctx, req)
			if errors.Is(applyErr, engine.ErrConflict) {
				req.OperationID = "reconcile-" + rand.Text()
				res, applyErr = s.applyRegisteredHandoff(ctx, req)
			}
			if applyErr != nil || !res.OK || !res.Applied {
				return false
			}
		}
		return s.commitReconciledApplied(ctx, &row, stored, targetDigest, monitorUnix(time.Now()))
	}
	// An old digest can also mean the engine is still draining. Reuse the exact operation.
	res, err := s.applyRegisteredHandoff(ctx, engine.ApplyModelRequest{
		GenerationConfig: cfg, OutputLanguage: s.cfg.OutputLanguage, OperationID: row.OperationID,
	})
	if isExplicitEngineRejection(err) || (err == nil && (!res.OK || !res.Applied)) {
		return reject(handoffRejectionReason(err))
	}
	if err != nil || (res.OperationID != "" && res.OperationID != row.OperationID) {
		return false
	}
	appliedDigest := safeModelDigest(res.ModelDigest, key)
	if appliedDigest == "" {
		appliedDigest = targetDigest
	}
	// A cached success needs a fresh matching engine digest before committing.
	status, err = readStatus()
	if err != nil || !status.OK || status.ModelDigest != appliedDigest {
		return false
	}
	return s.commitReconciledApplied(ctx, &row, stored, appliedDigest, monitorUnix(time.Now()))
}

func handoffRejectionReason(err error) string {
	var engineErr *engine.EngineError
	if errors.As(err, &engineErr) && engineErr.Code == "generation_stop_unconfirmed" {
		return engineErr.Code
	}
	return "model_apply_failed"
}

func (s *Server) commitReconciledApplied(ctx context.Context, row *domain.GenerationHandoff, stored handoffStoredPayload, appliedDigest string, now float64) bool {
	if err := s.store.SetActiveGeneration(ctx, row.ProfileID, row.ProfileRevision); err != nil {
		return false
	}
	if err := s.clearStartupModelError(ctx); err != nil {
		return false
	}
	stored.AppliedModelDigest = appliedDigest
	row.PayloadJSON = encodeHandoffPayload(stored)
	row.Status = "applied"
	row.Reason = ""
	row.ActiveCommitted = true
	row.EndedAt = now
	if err := s.store.UpsertGenerationHandoff(ctx, *row); err != nil {
		return false
	}
	s.freezeActiveDigest(row.ProfileID, row.ProfileRevision, appliedDigest)
	s.PublishEvent("generation_updated", "", "")
	return true
}

func (s *Server) expectedActiveModelDigest(ctx context.Context) (string, error) {
	// R1-06: Always allow pending handoff reconciliation to run before checking startup_error,
	// so a successful recovery handoff can commit and clear startup_error.
	if hasPending, err := s.hasPendingGenerationHandoffs(ctx); err != nil {
		return "", err
	} else if hasPending {
		s.maybeReconcileHandoffs(ctx, false)
		stillPending, checkErr := s.hasPendingGenerationHandoffs(ctx)
		if checkErr != nil {
			return "", checkErr
		}
		if stillPending {
			return "", fmt.Errorf("%w: handoff_unconfirmed", errExtractionPausedModelUnverified)
		}
	}
	if code := s.startupModelError(); code != "" {
		return "", fmt.Errorf("%w: %s", errExtractionPausedModelUnverified, code)
	}
	state, err := s.store.GetGenerationConfiguration(ctx)
	if err != nil {
		return "", err
	}
	if strings.TrimSpace(state.StartupError) != "" {
		return "", fmt.Errorf("%w: %s", errExtractionPausedModelUnverified, state.StartupError)
	}
	if state.ActiveProfileID == "" || state.ActiveRevision <= 0 {
		return "", fmt.Errorf("%w: no_active_profile", errExtractionPausedModelUnverified)
	}
	if frozen := s.frozenActiveDigest(state.ActiveProfileID, state.ActiveRevision); frozen != "" {
		return frozen, nil
	}
	appliedPayload := s.latestAppliedPayloadForProfile(ctx, state.ActiveProfileID, state.ActiveRevision)
	if appliedPayload.AppliedModelDigest != "" {
		s.freezeActiveDigest(state.ActiveProfileID, state.ActiveRevision, appliedPayload.AppliedModelDigest)
		return appliedPayload.AppliedModelDigest, nil
	}
	digest, err := s.expectedProfileDigestWithEvidence(ctx, state.ActiveProfileID, state.ActiveRevision, appliedPayload.OllamaSchemaEvidence)
	if err != nil {
		return "", fmt.Errorf("%w: %v", errExtractionPausedModelUnverified, err)
	}
	return digest, nil
}
