package gateway

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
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
	"unicode/utf8"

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
	if s.cfg.Unified != nil {
		return s.cfg.Unified.OllamaSchemaEvidence(ctx, digest)
	}
	rows, err := readRows(ctx, s.cfg.Store.DB(), `SELECT status,schema_passed,payload_json FROM generation_validations
		WHERE memlane_has_operation_id(operation_id) AND digest=? ORDER BY registered_revision DESC`, []any{digest},
		func(row rowScanner) (struct {
			status       string
			schemaPassed bool
			payloadJSON  string
		}, error) {
			var r struct {
				status       string
				schemaPassed bool
				payloadJSON  string
			}
			err := row.Scan(&r.status, &r.schemaPassed, &r.payloadJSON)
			return r, err
		})
	if err != nil {
		return nil, err
	}
	if len(rows) == 0 {
		return nil, sql.ErrNoRows
	}
	var fallback map[string]string
	for _, r := range rows {
		var payload struct {
			Evidence       map[string]string `json:"ollama_schema_evidence"`
			LegacyEvidence map[string]string `json:"native_schema_evidence"`
		}
		if err := json.Unmarshal([]byte(r.payloadJSON), &payload); err != nil {
			continue
		}
		ev := payload.Evidence
		if len(ev) == 0 {
			ev = payload.LegacyEvidence
		}
		if len(ev) == 0 {
			continue
		}
		if r.status == "passed" && r.schemaPassed {
			return ev, nil
		}
		if r.status == "passed" && fallback == nil {
			fallback = ev
		}
	}
	return fallback, nil
}

type handoffStoredPayload struct {
	OllamaSchemaEvidence map[string]string `json:"ollama_schema_evidence,omitempty"`
	AppliedModelDigest   string            `json:"applied_model_digest,omitempty"`
}

func decodeHandoffPayload(raw string) handoffStoredPayload {
	var out handoffStoredPayload
	if strings.TrimSpace(raw) != "" {
		_ = json.Unmarshal([]byte(raw), &out)
	}
	return out
}

func encodeHandoffPayload(p handoffStoredPayload) string {
	if len(p.OllamaSchemaEvidence) == 0 && p.AppliedModelDigest == "" {
		return "{}"
	}
	raw, err := json.Marshal(p)
	if err != nil {
		return "{}"
	}
	return string(raw)
}

func (s *Server) serveHandoffs(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	inbox, err := s.inbox.Summary(ctx, "")
	if err != nil {
		writeDomainError(w, err)
		return
	}
	var result any
	if op := r.PathValue("op"); op != "" {
		var row domain.GenerationHandoff
		row, err = s.generationStore().GetGenerationHandoff(ctx, op)
		if err != nil {
			writeDomainError(w, err)
			return
		}
		if isPendingGenerationHandoff(row) {
			s.maybeReconcileHandoffs(ctx, true)
			if refreshed, refreshErr := s.generationStore().GetGenerationHandoff(ctx, op); refreshErr == nil {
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
		"reference": map[string]any{"id": safeModelDigest(v.ProfileID), "revision": v.ProfileRevision}, "cancelled_sessions": v.CancelledSessions}
}

func (s *Server) selectNextGeneration(w http.ResponseWriter, r *http.Request, in profileSelection) {
	ctx := r.Context()
	s.generationMu.Lock()
	defer s.generationMu.Unlock()
	state, err := s.generationStore().GetGenerationConfiguration(ctx)
	if err == nil {
		err = checkGenerationRevision(state, in.ExpectedRevision)
	}
	if err != nil {
		writeDomainError(w, err)
		return
	}
	p, err := s.selectedProfile(ctx, in)
	if err != nil {
		writeDomainError(w, err)
		return
	}
	if (p.Mode != "agent_bridge" || p.AgentModelMode == "custom") && !(p.Mode == "in_session" && p.Provider == "") {
		valid, err := s.generationStore().IsGenerationDigestValidated(ctx, p.Digest)
		if err != nil {
			writeDomainError(w, err)
			return
		}
		if !valid {
			writeError(w, 409, "validation_required", "validate this revision before selecting it")
			return
		}
	}
	receipt := map[string]any{"next": generationRef{p.ProfileID, p.Revision}}
	if s.cfg.Unified != nil {
		err = s.cfg.Unified.SelectNextGeneration(ctx, p.ProfileID, p.Revision, in.OperationID, receipt)
	} else {
		err = s.cfg.Store.WithTx(ctx, func(tx *sql.Tx) error {
			_, err := tx.ExecContext(ctx, `UPDATE registry SET next_profile_id=?,next_revision=?,generation_revision=generation_revision+1,updated_at=?
   WHERE record_kind='global' AND generation_present=1 AND (next_profile_id<>? OR next_revision<>?)`, p.ProfileID, p.Revision, domain.NowUTCMicro(), p.ProfileID, p.Revision)
			if err != nil {
				return err
			}
			return domain.RecordGenerationOperation(ctx, tx, in.OperationID, receipt)
		})
	}
	if err != nil {
		writeDomainError(w, err)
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
	if err != nil {
		writeDomainError(w, err)
		return
	}
	if (p.Mode != "agent_bridge" || p.AgentModelMode == "custom") && !(p.Mode == "in_session" && p.Provider == "") {
		valid, err := s.generationStore().IsGenerationDigestValidated(ctx, p.Digest)
		if err != nil {
			writeDomainError(w, err)
			return
		}
		if !valid {
			writeError(w, 409, "validation_required", "validate this revision before activation")
			return
		}
	}
	cfg, key, err := s.applyConfig(ctx, p)
	if err != nil {
		writeError(w, 503, "generation_credential_unavailable", "model configuration unavailable")
		return
	}
	prior, err := s.generationStore().GetGenerationConfiguration(ctx)
	if err != nil {
		writeDomainError(w, err)
		return
	}
	op := in.OperationID
	if op == "" {
		op = rand.Text()
	} else if !profileID.MatchString(op) || containsCredential(op, []string{key}) {
		writeDomainError(w, domain.ErrInvalidArgument)
		return
	}
	if existing, err := s.generationStore().GetGenerationHandoff(ctx, op); err == nil {
		if existing.ProfileID != p.ProfileID || existing.ProfileRevision != p.Revision {
			writeError(w, 409, "operation_id_conflict", "handoff operation already recorded")
			return
		}
		if existing.Status == "result_unknown" || existing.Status == "applying" {
			s.reconcileHandoffsLocked(ctx, true)
			if refreshed, refreshErr := s.generationStore().GetGenerationHandoff(ctx, op); refreshErr == nil {
				existing = refreshed
			}
		}
		if r.Pattern == "POST /v1/generation/handoffs" {
			writeJSON(w, 200, map[string]any{"handoff": publicHandoff(existing)})
			return
		}
		if !existing.ActiveCommitted {
			if existing.Status == "result_unknown" || existing.Status == "applying" {
				writeError(w, 502, "result_unknown", "model activation outcome unconfirmed")
				return
			}
			writeError(w, 502, "model_apply_failed", "engine did not confirm activation")
			return
		}
		frozen := decodeHandoffPayload(existing.PayloadJSON).AppliedModelDigest
		writeJSON(w, 200, map[string]any{"ok": true, "applied": true, "active_committed": true, "operation_id": op,
			"profile_id": p.ProfileID, "revision": p.Revision, "model_digest": safeModelDigest(frozen, key)})
		return
	} else if !errors.Is(err, domain.ErrNotFound) {
		writeDomainError(w, err)
		return
	}

	if err := checkGenerationRevision(prior, in.ExpectedRevision); err != nil {
		writeDomainError(w, err)
		return
	}

	// R1-04: Reject concurrent second switch while another handoff is still unconfirmed.
	if hasPending, err := s.hasPendingGenerationHandoffs(ctx); err != nil {
		writeDomainError(w, err)
		return
	} else if hasPending {
		s.reconcileHandoffsLocked(ctx, true)
		stillPending, err := s.hasPendingGenerationHandoffs(ctx)
		if err != nil {
			writeDomainError(w, err)
			return
		}
		if stillPending {
			writeError(w, 409, "generation_handoff_in_progress", "another model handoff is awaiting confirmation")
			return
		}
		// Reload prior state if reconciliation just committed a different active profile.
		prior, err = s.generationStore().GetGenerationConfiguration(ctx)
		if err != nil {
			writeDomainError(w, err)
			return
		}
		if err := checkGenerationRevision(prior, in.ExpectedRevision); err != nil {
			writeDomainError(w, err)
			return
		}
	}

	storedPayload := handoffStoredPayload{}
	if ev, ok := cfg["ollama_schema_evidence"].(map[string]string); ok && len(ev) > 0 {
		storedPayload.OllamaSchemaEvidence = maps.Clone(ev)
	}
	receipt := domain.GenerationHandoff{OperationID: op, ProfileID: p.ProfileID, ProfileRevision: p.Revision, Digest: p.Digest,
		PreviousProfileID: prior.ActiveProfileID, PreviousRevision: prior.ActiveRevision, Status: "applying",
		StartedAt: float64(time.Now().UnixMilli()) / 1000, PayloadJSON: encodeHandoffPayload(storedPayload)}
	if err := s.generationStore().UpsertGenerationHandoff(ctx, receipt); err != nil {
		writeDomainError(w, err)
		return
	}
	res, applyErr := s.applyRegisteredHandoff(ctx, engine.ApplyModelRequest{GenerationConfig: cfg, OutputLanguage: s.cfg.OutputLanguage, OperationID: op})
	persist, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	receipt.EndedAt = float64(time.Now().UnixMilli()) / 1000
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
		err = s.generationStore().SetActiveGeneration(persist, p.ProfileID, p.Revision)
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
	if err := errors.Join(err, s.generationStore().UpsertGenerationHandoff(persist, receipt)); err != nil {
		writeDomainError(w, err)
		return
	}
	if receipt.Status == "result_unknown" {
		s.resetReconcileBackoff()
	} else if receipt.ActiveCommitted && s.inbox != nil {
		s.inbox.resetExtractBackoff()
		s.inbox.Notify()
	}
	if r.Pattern == "POST /v1/generation/handoffs" {
		writeJSON(w, 200, map[string]any{"handoff": publicHandoff(receipt)})
		return
	}
	if !receipt.ActiveCommitted {
		if receipt.Status == "result_unknown" {
			writeError(w, 502, "result_unknown", "model activation outcome unconfirmed")
			return
		}
		writeError(w, 502, "model_apply_failed", "engine did not confirm activation")
		return
	}
	writeJSON(w, 200, map[string]any{"ok": true, "applied": true, "active_committed": true, "operation_id": op,
		"profile_id": p.ProfileID, "revision": p.Revision, "model_digest": safeModelDigest(res.ModelDigest, key)})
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
	state, err := s.generationStore().GetGenerationConfiguration(ctx)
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
			_ = s.generationStore().SetGenerationStartupError(persist, "")
		}
		return nil
	}
	p, err := s.generationStore().GetGenerationProfile(ctx, state.ActiveProfileID, state.ActiveRevision)
	var reason string
	var appliedDigest string
	switch {
	case err != nil || p.Removed:
		reason = "startup_profile_unavailable"
	case s.cfg.Models == nil:
		reason = "startup_model_controller_unavailable"
	default:
		frozenEv := s.latestAppliedEvidenceForProfile(ctx, p.ProfileID, p.Revision)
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
	if err := s.generationStore().SetGenerationStartupError(persist, reason); err != nil {
		return fmt.Errorf("could not persist startup generation status (%s)", reason)
	}
	if reason != "" {
		return errors.New(reason)
	}
	s.freezeActiveDigest(state.ActiveProfileID, state.ActiveRevision, appliedDigest)
	if s.inbox != nil {
		s.inbox.resetExtractBackoff()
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
	_ = s.generationStore().SetGenerationStartupError(persist, code)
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
	if err := s.generationStore().SetGenerationStartupError(ctx, ""); err != nil {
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
	rows, err := s.generationStore().ListGenerationHandoffs(ctx)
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

func (s *Server) latestAppliedEvidenceForProfile(ctx context.Context, profileID string, revision int) map[string]string {
	return s.latestAppliedPayloadForProfile(ctx, profileID, revision).OllamaSchemaEvidence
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

func computeApplyModelDigest(cfg map[string]any) (string, error) {
	raw, err := encodePythonCanonicalJSON(cfg)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:]), nil
}

// encodePythonCanonicalJSON mirrors Python's
// json.dumps(obj, sort_keys=True, ensure_ascii=False, separators=(',', ':'), allow_nan=False)
// for objects transmitted from Go over HTTP JSON.
func encodePythonCanonicalJSON(v any) ([]byte, error) {
	var buf bytes.Buffer
	if err := writePythonJSONValue(&buf, v); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func writePythonJSONValue(buf *bytes.Buffer, v any) error {
	switch val := v.(type) {
	case nil:
		buf.WriteString("null")
		return nil
	case bool:
		if val {
			buf.WriteString("true")
		} else {
			buf.WriteString("false")
		}
		return nil
	case string:
		writePythonJSONString(buf, val)
		return nil
	case int:
		buf.WriteString(strconv.Itoa(val))
		return nil
	case int64:
		buf.WriteString(strconv.FormatInt(val, 10))
		return nil
	case float64:
		s, err := formatPythonJSONFloat(val)
		if err != nil {
			return err
		}
		buf.WriteString(s)
		return nil
	case map[string]string:
		keys := make([]string, 0, len(val))
		for k := range val {
			keys = append(keys, k)
		}
		slices.Sort(keys)
		buf.WriteByte('{')
		for i, k := range keys {
			if i > 0 {
				buf.WriteByte(',')
			}
			writePythonJSONString(buf, k)
			buf.WriteByte(':')
			writePythonJSONString(buf, val[k])
		}
		buf.WriteByte('}')
		return nil
	case map[string]any:
		keys := make([]string, 0, len(val))
		for k := range val {
			keys = append(keys, k)
		}
		slices.Sort(keys)
		buf.WriteByte('{')
		for i, k := range keys {
			if i > 0 {
				buf.WriteByte(',')
			}
			writePythonJSONString(buf, k)
			buf.WriteByte(':')
			if err := writePythonJSONValue(buf, val[k]); err != nil {
				return err
			}
		}
		buf.WriteByte('}')
		return nil
	case []any:
		buf.WriteByte('[')
		for i, item := range val {
			if i > 0 {
				buf.WriteByte(',')
			}
			if err := writePythonJSONValue(buf, item); err != nil {
				return err
			}
		}
		buf.WriteByte(']')
		return nil
	default:
		var tmp bytes.Buffer
		enc := json.NewEncoder(&tmp)
		enc.SetEscapeHTML(false)
		if err := enc.Encode(val); err != nil {
			return err
		}
		var normalized any
		dec := json.NewDecoder(bytes.NewReader(tmp.Bytes()))
		dec.UseNumber()
		if err := dec.Decode(&normalized); err != nil {
			return err
		}
		return writePythonJSONValue(buf, normalized)
	}
}

func writePythonJSONString(buf *bytes.Buffer, s string) {
	buf.WriteByte('"')
	for i := 0; i < len(s); {
		b := s[i]
		if b < utf8.RuneSelf {
			switch b {
			case '"':
				buf.WriteString(`\"`)
			case '\\':
				buf.WriteString(`\\`)
			case '\b':
				buf.WriteString(`\b`)
			case '\f':
				buf.WriteString(`\f`)
			case '\n':
				buf.WriteString(`\n`)
			case '\r':
				buf.WriteString(`\r`)
			case '\t':
				buf.WriteString(`\t`)
			default:
				if b < 0x20 {
					fmt.Fprintf(buf, `\u%04x`, b)
				} else {
					buf.WriteByte(b)
				}
			}
			i++
			continue
		}
		r, size := utf8.DecodeRuneInString(s[i:])
		if r == utf8.RuneError && size == 1 {
			buf.WriteString(`\ufffd`)
		} else {
			buf.WriteString(s[i : i+size])
		}
		i += size
	}
	buf.WriteByte('"')
}

func formatPythonJSONFloat(f float64) (string, error) {
	if math.IsNaN(f) || math.IsInf(f, 0) {
		return "", errors.New("non-finite float in generation config")
	}
	// Go's encoding/json sends integral floats in [1e-6, 1e21) (e.g. 0, 1, 2) without a
	// decimal point, which Python's json.loads parses as int and re-dumps without ".0".
	goWire, err := json.Marshal(f)
	if err != nil {
		return "", err
	}
	wireStr := string(goWire)
	if !strings.ContainsAny(wireStr, ".eE") {
		return wireStr, nil
	}
	// Otherwise Python parses it as float and json.dumps formats via Python repr(float):
	// scientific notation when abs < 1e-4 or abs >= 1e16, fixed decimal otherwise.
	abs := math.Abs(f)
	if abs != 0 && (abs < 1e-4 || abs >= 1e16) {
		return strconv.FormatFloat(f, 'e', -1, 64), nil
	}
	out := strconv.FormatFloat(f, 'f', -1, 64)
	if !strings.ContainsRune(out, '.') {
		out += ".0"
	}
	return out, nil
}

func (s *Server) expectedProfileDigest(ctx context.Context, profileID string, revision int) (string, error) {
	return s.expectedProfileDigestWithEvidence(ctx, profileID, revision, nil)
}

func (s *Server) expectedProfileDigestWithEvidence(ctx context.Context, profileID string, revision int, frozenEvidence map[string]string) (string, error) {
	if profileID == "" || revision <= 0 {
		return "", domain.ErrNotFound
	}
	p, err := s.generationStore().GetGenerationProfile(ctx, profileID, revision)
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
	return s.hasPendingGenerationHandoffsForProfile(ctx, "")
}

func (s *Server) hasPendingGenerationHandoffsForProfile(ctx context.Context, profileID string) (bool, error) {
	if s.cfg.Unified != nil {
		return s.cfg.Unified.HasPendingGenerationHandoffs(ctx, profileID)
	}
	rows, err := s.cfg.Store.DB().QueryContext(ctx, `SELECT operation_id FROM generation_handoffs
		WHERE operation_id IS NOT NULL AND status IN ('applying','result_unknown') AND (?='' OR profile_id=?)`, profileID, profileID)
	if err != nil {
		return false, err
	}
	defer rows.Close()
	for rows.Next() {
		var operationID string
		if err := rows.Scan(&operationID); err != nil {
			return false, err
		}
		if domain.HasOperationID(operationID) {
			return true, nil
		}
	}
	return false, rows.Err()
}

func isPendingGenerationHandoff(row domain.GenerationHandoff) bool {
	return domain.HasOperationID(row.OperationID) && (row.Status == "applying" || row.Status == "result_unknown")
}

func (s *Server) latestPendingHandoff(ctx context.Context) (domain.GenerationHandoff, bool, error) {
	rows, err := s.generationStore().ListGenerationHandoffs(ctx)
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

func (s *Server) maybeReconcileHandoffs(ctx context.Context, force bool) {
	if s.cfg.Models == nil {
		return
	}
	if !force {
		s.reconcileMu.Lock()
		wait := !s.reconcileNext.IsZero() && time.Now().Before(s.reconcileNext)
		s.reconcileMu.Unlock()
		if wait {
			return
		}
	}
	if !s.generationMu.TryLock() {
		return
	}
	defer s.generationMu.Unlock()
	s.reconcileHandoffsLocked(ctx, force)
}

func (s *Server) reconcileHandoffsLocked(ctx context.Context, force bool) {
	if s.cfg.Models == nil {
		return
	}
	if !force {
		s.reconcileMu.Lock()
		wait := !s.reconcileNext.IsZero() && time.Now().Before(s.reconcileNext)
		s.reconcileMu.Unlock()
		if wait {
			return
		}
	}
	rows, err := s.generationStore().ListGenerationHandoffs(ctx)
	if err != nil {
		s.advanceReconcileBackoff()
		return
	}
	var pending []domain.GenerationHandoff
	for _, row := range rows {
		if isPendingGenerationHandoff(row) {
			pending = append(pending, row)
		}
	}
	if len(pending) == 0 {
		s.resetReconcileBackoff()
		return
	}
	resolvedAny, stillPending := false, false
	for _, row := range pending {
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
		s.inbox.resetExtractBackoff()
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
		row.EndedAt = float64(time.Now().UnixMilli()) / 1000
		return s.generationStore().UpsertGenerationHandoff(ctx, row) == nil
	}
	stored := decodeHandoffPayload(row.PayloadJSON)
	status, statusErr := readStatus()
	p, err := s.generationStore().GetGenerationProfile(ctx, row.ProfileID, row.ProfileRevision)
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
		return s.commitReconciledApplied(ctx, &row, stored, targetDigest, float64(time.Now().UnixMilli())/1000)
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
	return s.commitReconciledApplied(ctx, &row, stored, appliedDigest, float64(time.Now().UnixMilli())/1000)
}

func handoffRejectionReason(err error) string {
	var engineErr *engine.EngineError
	if errors.As(err, &engineErr) && engineErr.Code == "generation_stop_unconfirmed" {
		return engineErr.Code
	}
	return "model_apply_failed"
}

func (s *Server) commitReconciledApplied(ctx context.Context, row *domain.GenerationHandoff, stored handoffStoredPayload, appliedDigest string, now float64) bool {
	if err := s.generationStore().SetActiveGeneration(ctx, row.ProfileID, row.ProfileRevision); err != nil {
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
	if err := s.generationStore().UpsertGenerationHandoff(ctx, *row); err != nil {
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
	state, err := s.generationStore().GetGenerationConfiguration(ctx)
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
