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

// The engine can spend 30 seconds draining old work before replying.
const modelApplyTimeout = 45 * time.Second

func (s *Server) applyConfig(ctx context.Context, p domain.GenerationProfile) (map[string]any, string, error) {
	switch p.Mode {
	case "agent_bridge", "provider", "local":
	default:
		return nil, "", domain.ErrInvalidArgument
	}
	_, endpoint, key, err := s.modelConnection(p)
	if err != nil {
		return nil, "", err
	}
	if p.Mode == "provider" && p.Provider != "ollama" && key == "" {
		return nil, "", domain.ErrForbidden
	}
	cfg := map[string]any{"mode": p.Mode, "model": p.Model}
	if p.AgentModelMode == "custom" {
		cfg["agent_model_mode"] = p.AgentModelMode
		if p.ReasoningEffort != "" {
			cfg["reasoning_effort"] = p.ReasoningEffort
		}
	}
	for name, value := range map[string]string{
		"provider": p.Provider, "endpoint": endpoint, "bridge_kind": p.BridgeKind,
		"bridge_provider": p.BridgeProvider, "api_key": key,
	} {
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
		evidence, err := s.store.OllamaSchemaEvidence(ctx, p.Digest)
		if err != nil {
			return nil, "", err
		}
		if len(evidence) > 0 {
			cfg["ollama_schema_evidence"] = evidence
		}
	}
	return cfg, key, nil
}

func (s *Server) activateProfile(w http.ResponseWriter, r *http.Request) {
	if s.cfg.Models == nil {
		writeError(w, 503, "model_controller_unavailable", "model activation unavailable")
		return
	}
	var in profileSelection
	if !s.decodeBody(w, r, &in) {
		return
	}
	ctx := r.Context()
	s.generationMu.Lock()
	defer s.generationMu.Unlock()

	if _, err := s.generationStateAt(ctx, in.ExpectedRevision); writeDomainError(w, err) {
		return
	}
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
	op := in.OperationID
	if op == "" {
		op = rand.Text()
	} else if !profileID.MatchString(op) || containsCredential(op, []string{key}) {
		writeDomainError(w, domain.ErrInvalidArgument)
		return
	}

	applyCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), modelApplyTimeout)
	res, applyErr := s.cfg.Models.ApplyModel(applyCtx, engine.ApplyModelRequest{
		GenerationConfig: cfg, OutputLanguage: s.cfg.OutputLanguage, OperationID: op,
	})
	cancel()
	if applyErr != nil || !res.OK || !res.Applied || (res.OperationID != "" && res.OperationID != op) {
		var ee *engine.EngineError
		if errors.As(applyErr, &ee) && ee.StatusCode >= 400 && cleanReceipt(ee.Code) != "" {
			writeError(w, ee.StatusCode, cleanReceipt(ee.Code), "engine did not confirm activation")
			return
		}
		writeError(w, 502, "model_apply_failed", "engine did not confirm activation")
		return
	}

	appliedDigest := safeModelDigest(res.ModelDigest, key)
	if appliedDigest == "" {
		appliedDigest, _ = computeApplyModelDigest(cfg)
	}
	persist, stopPersist := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer stopPersist()
	if err := s.store.SetActiveGeneration(persist, p.ProfileID, p.Revision); writeDomainError(w, err) {
		return
	}
	if err := s.clearStartupModelError(persist); writeDomainError(w, err) {
		return
	}
	s.freezeActiveDigest(p.ProfileID, p.Revision, appliedDigest)
	s.PublishEvent("generation_updated", "", "")
	if s.inbox != nil {
		s.inbox.Notify()
	}
	writeJSON(w, 200, map[string]any{
		"ok": true, "applied": true, "active_committed": true, "operation_id": op,
		"profile_id": p.ProfileID, "revision": p.Revision, "model_digest": appliedDigest,
	})
}

func (s *Server) requireGenerationValidation(w http.ResponseWriter, ctx context.Context, p domain.GenerationProfile, message string) bool {
	if p.Mode == "agent_bridge" && p.AgentModelMode != "custom" {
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

// ApplyActiveGeneration restores the selected profile without changing its selection.
func (s *Server) ApplyActiveGeneration(ctx context.Context) error {
	s.generationMu.Lock()
	defer s.generationMu.Unlock()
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
	var reason, appliedDigest string
	switch {
	case err != nil || p.Removed:
		reason = "startup_profile_unavailable"
	case s.cfg.Models == nil:
		reason = "startup_model_controller_unavailable"
	default:
		config, key, configErr := s.applyConfig(ctx, p)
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
	if s.activeDigestProfileID == profileID && s.activeDigestRevision == revision {
		return s.activeDigestValue
	}
	return ""
}

// The native engine uses canonical JSON for persisted digests.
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

func (s *Server) expectedActiveModelDigest(ctx context.Context) (string, error) {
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
	p, err := s.store.GetGenerationProfile(ctx, state.ActiveProfileID, state.ActiveRevision)
	if err != nil || p.Removed {
		return "", fmt.Errorf("%w: active_profile_unavailable", errExtractionPausedModelUnverified)
	}
	cfg, _, err := s.applyConfig(ctx, p)
	if err != nil {
		return "", fmt.Errorf("%w: %v", errExtractionPausedModelUnverified, err)
	}
	value, err := computeApplyModelDigest(cfg)
	if err != nil {
		return "", fmt.Errorf("%w: %v", errExtractionPausedModelUnverified, err)
	}
	s.freezeActiveDigest(state.ActiveProfileID, state.ActiveRevision, value)
	return value, nil
}
