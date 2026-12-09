package gateway

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"maps"
	"net/http"
	"regexp"
	"strings"
	"sync/atomic"
	"time"

	"github.com/zwhu/memlane/core/domain"
	"github.com/zwhu/memlane/core/engine"
)

var receiptCode = regexp.MustCompile(`^[a-z][a-z0-9_]{0,63}$`)

const defaultValidationBudget = 360 * time.Second

type activeValidation struct {
	operationID string
	profileID   string
	cancel      context.CancelFunc
	done        chan struct{}
	shutdown    atomic.Bool
}

func (s *Server) beginValidationShutdown() []*activeValidation {
	s.validationMu.Lock()
	s.validationClosing = true
	active := make([]*activeValidation, 0, len(s.activeValidations))
	for _, av := range s.activeValidations {
		active = append(active, av)
	}
	s.validationMu.Unlock()
	for _, av := range active {
		av.shutdown.Store(true)
		av.cancel()
	}
	return active
}

func waitActiveValidations(ctx context.Context, active []*activeValidation) error {
	for _, av := range active {
		select {
		case <-av.done:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return nil
}

type validationView struct {
	OperationID        string                  `json:"operation_id,omitempty"`
	Digest             string                  `json:"digest"`
	RegisteredRevision int                     `json:"registered_revision"`
	Status             string                  `json:"status"`
	PlainPassed        bool                    `json:"plain_passed"`
	SchemaPassed       bool                    `json:"schema_passed"`
	QualityPassed      bool                    `json:"quality_passed"`
	StructuredMode     string                  `json:"structured_mode"`
	ErrorCode          string                  `json:"error_code"`
	FailedPhase        string                  `json:"failed_phase,omitempty"`
	BridgeErrorCode    string                  `json:"bridge_error_code,omitempty"`
	HTTPStatus         int                     `json:"http_status,omitempty"`
	ElapsedMs          float64                 `json:"elapsed_ms,omitempty"`
	AgentDefaults      *agentModelDefaultsView `json:"agent_defaults,omitempty"`
	Reference          generationRef           `json:"reference"`
}

type validationPayload struct {
	AgentDefaults        *agentModelDefaultsView `json:"agent_defaults,omitempty"`
	OllamaSchemaEvidence map[string]string       `json:"ollama_schema_evidence,omitempty"`
	FailedPhase          string                  `json:"failed_phase,omitempty"`
	BridgeErrorCode      string                  `json:"bridge_error_code,omitempty"`
	HTTPStatus           int                     `json:"http_status,omitempty"`
	ElapsedMs            float64                 `json:"elapsed_ms,omitempty"`
}

func validationViewFromRecord(r domain.GenerationValidation, secrets []string) validationView {
	v := validationView{
		OperationID:        safeModelDigest(r.OperationID, secrets...),
		Digest:             safeModelDigest(r.Digest, secrets...),
		RegisteredRevision: r.RegisteredRevision,
		Status:             cleanReceipt(r.Status, secrets...),
		PlainPassed:        r.PlainPassed,
		SchemaPassed:       r.SchemaPassed,
		QualityPassed:      r.QualityPassed,
		StructuredMode:     cleanReceipt(r.StructuredMode, secrets...),
		ErrorCode:          cleanReceipt(r.ErrorCode, secrets...),
		Reference:          generationRef{safeModelDigest(r.ProfileID, secrets...), r.ProfileRevision},
	}
	var payload validationPayload
	if json.Unmarshal([]byte(r.PayloadJSON), &payload) == nil {
		if payload.AgentDefaults != nil {
			if clean, ok := sanitizeAgentDefaults(*payload.AgentDefaults, secrets); ok {
				v.AgentDefaults = &clean
			}
		}
		v.FailedPhase = cleanReceipt(payload.FailedPhase, secrets...)
		v.BridgeErrorCode = cleanReceipt(payload.BridgeErrorCode, secrets...)
		if payload.HTTPStatus >= 100 && payload.HTTPStatus <= 599 {
			v.HTTPStatus = payload.HTTPStatus
		}
		if payload.ElapsedMs > 0 {
			v.ElapsedMs = payload.ElapsedMs
		}
	}
	return v
}

func (s *Server) distinctGenerationSecrets(ctx context.Context) ([]string, error) {
	rows, err := s.store.ListGenerationProfiles(ctx)
	if err != nil {
		return nil, err
	}
	secrets := make([]string, 0, len(rows)+1)
	for _, p := range rows {
		if key, err := s.generationCredential(p); err == nil && key != "" {
			secrets = append(secrets, key)
		}
	}
	if key, err := s.secrets.Read(s.cfg.BridgeTokenFile); err == nil && key != "" {
		secrets = append(secrets, key)
	}
	return secrets, nil
}

func (s *Server) generationValidations(ctx context.Context, secrets []string) (map[string]validationView, error) {
	rows, err := s.store.ListGenerationValidations(ctx)
	if err != nil {
		return nil, err
	}
	out := make(map[string]validationView, len(rows))
	for _, r := range rows {
		v := validationViewFromRecord(r, secrets)
		if v.OperationID != "" {
			out[v.OperationID] = v
		}
	}
	return out, nil
}

func intFromDetail(v any) (int, bool) {
	switch n := v.(type) {
	case int:
		return n, true
	case int64:
		return int(n), true
	case float64:
		return int(n), true
	default:
		return 0, false
	}
}

func cleanReceipt(value string, secrets ...string) string {
	if !receiptCode.MatchString(value) {
		return ""
	}
	return safeModelDigest(value, secrets...)
}

func containsCredential(value string, secrets []string) bool {
	for _, secret := range secrets {
		if secret != "" && strings.Contains(value, secret) {
			return true
		}
	}
	return false
}

func safeModelDigest(value string, secrets ...string) string {
	if modelDigest.MatchString(value) && !containsCredential(value, secrets) {
		return sanitizeError(errors.New(value))
	}
	return ""
}

func (s *Server) finishActiveValidation(av *activeValidation) {
	s.validationMu.Lock()
	if s.activeValidations[av.operationID] == av {
		delete(s.activeValidations, av.operationID)
	}
	close(av.done)
	s.validationMu.Unlock()
}

// validateProfileSync runs the 3-stage Prober (and 2A Agent CLI Bridge probe)
// synchronously, honoring HTTP request context cancellation and server shutdown.
func (s *Server) validateProfileSync(w http.ResponseWriter, r *http.Request) {
	if s.cfg.Models == nil {
		writeError(w, 503, "generation_validation_unavailable", "model validation unavailable")
		return
	}
	var in profileSelection
	if !s.decodeBody(w, r, &in) {
		return
	}
	ctx := r.Context()

	s.generationMu.Lock()
	if _, err := s.generationStateAt(ctx, in.ExpectedRevision); err != nil {
		s.generationMu.Unlock()
		writeDomainError(w, err)
		return
	}
	if in.OperationID != "" && !profileID.MatchString(in.OperationID) {
		s.generationMu.Unlock()
		writeDomainError(w, domain.ErrInvalidArgument)
		return
	}
	p, err := s.selectedProfile(ctx, in)
	if err != nil {
		s.generationMu.Unlock()
		writeDomainError(w, err)
		return
	}
	provider, endpoint, key, err := s.modelConnection(p)
	if err != nil {
		s.generationMu.Unlock()
		writeError(w, 503, "generation_credential_unavailable", "model credential unavailable")
		return
	}
	s.generationMu.Unlock()

	op := in.OperationID
	if op == "" {
		op = rand.Text()
	} else {
		secrets, secErr := s.distinctGenerationSecrets(ctx)
		if secErr != nil {
			writeDomainError(w, secErr)
			return
		}
		if key != "" {
			secrets = append(secrets, key)
		}
		if !modelDigest.MatchString(op) || containsCredential(op, secrets) {
			writeDomainError(w, domain.ErrInvalidArgument)
			return
		}
	}

	s.validationMu.Lock()
	if s.validationClosing {
		s.validationMu.Unlock()
		writeError(w, 503, "generation_validation_unavailable", "model validation unavailable")
		return
	}
	if s.activeValidations == nil {
		s.activeValidations = make(map[string]*activeValidation)
	}
	if _, exists := s.activeValidations[op]; exists {
		s.validationMu.Unlock()
		writeError(w, 409, "operation_id_conflict", "validation operation already in progress")
		return
	}
	for _, existing := range s.activeValidations {
		if existing.profileID == p.ProfileID {
			s.validationMu.Unlock()
			writeError(w, 409, "validation_in_progress", "validation already in progress for this profile")
			return
		}
	}
	if _, err := s.store.GetGenerationValidation(ctx, op); err == nil {
		s.validationMu.Unlock()
		writeError(w, 409, "operation_id_conflict", "validation operation already recorded")
		return
	} else if !errors.Is(err, domain.ErrNotFound) {
		s.validationMu.Unlock()
		writeDomainError(w, err)
		return
	}
	validateStart := time.Now()
	probeCtx, cancel := context.WithTimeout(ctx, defaultValidationBudget)
	av := &activeValidation{operationID: op, profileID: p.ProfileID, cancel: cancel, done: make(chan struct{})}
	s.activeValidations[op] = av
	s.validationMu.Unlock()
	defer cancel()
	defer s.finishActiveValidation(av)

	capacity := 0
	if p.MaxConcurrentRequests != nil {
		capacity = *p.MaxConcurrentRequests
	}
	backend := provider
	if p.BridgeKind != "" {
		backend = p.BridgeKind
	}

	probeExited := true
	var selectionError string
	if p.AgentModelMode == "custom" {
		options, err := s.agentModelOptions(probeCtx, p.BridgeKind)
		switch {
		case err != nil:
			selectionError = "agent_catalog_unavailable"
			probeExited = !isCleanupUnknownError(err)
		case !hasModelOption(options, p):
			selectionError = "agent_model_option_unavailable"
		case s.cfg.BridgeEndpoint == "" && !s.cfg.InProcessBridge:
			selectionError = "agent_bridge_unavailable"
		}
	}

	var res engine.ProbeResult
	var probeErr error
	if selectionError != "" {
		res = engine.ProbeResult{Status: "failed", ErrorCode: selectionError}
	} else if probeCtx.Err() != nil {
		probeErr = probeCtx.Err()
	} else {
		res, probeErr = s.cfg.Models.ProbeModel(probeCtx, engine.ProbeRequest{
			Model:                 p.Model,
			GenerationMode:        p.Mode,
			AgentModelMode:        p.AgentModelMode,
			BridgeProvider:        p.BridgeProvider,
			ReasoningEffort:       p.ReasoningEffort,
			SelectionDigest:       p.Digest,
			BackendKind:           backend,
			Environment:           probeEnvironment(p, provider, endpoint, key),
			Runtime:               maps.Clone(s.cfg.ProbeRuntime),
			MaxConcurrentRequests: capacity,
		})
		probeExited = !isCleanupUnknownError(probeErr) &&
			(probeErr == nil || !strings.Contains(probeErr.Error(), "_process_cleanup_unknown"))
	}

	secrets := []string{key}
	res.Status = cleanReceipt(res.Status, secrets...)
	res.ErrorCode = cleanReceipt(res.ErrorCode, secrets...)
	res.StructuredMode = cleanReceipt(res.StructuredMode, secrets...)

	status, code, preservePassed := "", "", true
	switch {
	case av.shutdown.Load():
		if probeErr != nil || res.Status != "passed" {
			status, code = "result_unknown", "validation_owner_interrupted"
		}
	case !probeExited:
		status, code = "result_unknown", "validation_cleanup_unconfirmed"
	case errors.Is(probeErr, context.Canceled) || errors.Is(probeCtx.Err(), context.Canceled):
		if probeErr != nil || res.Status != "passed" {
			status, code = "failed", "validation_interrupted"
		}
	case probeErr != nil || (res.Status != "passed" && res.Status != "failed" && res.Status != "result_unknown"):
		status, code, preservePassed = "result_unknown", "probe_result_unconfirmed", false
		if errors.Is(probeErr, context.DeadlineExceeded) || errors.Is(probeCtx.Err(), context.DeadlineExceeded) {
			code = "validation_timeout"
		}
	}
	if code != "" {
		res = engine.ProbeResult{Status: status, ErrorCode: code}
	} else {
		preservePassed = false
	}

	var payload validationPayload
	if elapsed := float64(time.Since(validateStart).Milliseconds()); elapsed > 0 {
		payload.ElapsedMs = elapsed
	}
	if res.Status != "passed" && res.Details != nil {
		if phase, ok := res.Details["failed_phase"].(string); ok {
			payload.FailedPhase = cleanReceipt(phase, secrets...)
		}
		if bridgeCode, ok := res.Details["bridge_error_code"].(string); ok {
			payload.BridgeErrorCode = cleanReceipt(bridgeCode, secrets...)
		}
		if statusCode, ok := intFromDetail(res.Details["http_status"]); ok && statusCode >= 100 && statusCode <= 599 {
			payload.HTTPStatus = statusCode
		}
	}
	if p.Mode == "agent_bridge" && res.Status == "passed" {
		var defaults agentModelDefaultsView
		var ok bool
		if p.AgentModelMode == "custom" {
			defaults, ok = publicAgentDefaults(*customAgentDefaults(p), secrets)
		} else {
			defaults, ok = detectBridgeDefaultsForKind(s.cfg.DiscoveryOptions, p.BridgeKind, secrets)
		}
		if ok {
			payload.AgentDefaults = &defaults
		}
	}
	if p.Provider == "ollama" && res.Status == "passed" {
		want := map[string]string{
			"contract":        "ollama-native-nonce-v1",
			"status":          "verified",
			"model":           qualifiedModel(provider, p.Model),
			"endpoint_sha256": digest([]byte(endpoint)),
		}
		evidence, ok := res.Details["native_schema_evidence"].(map[string]any)
		matches := ok && len(evidence) == len(want)
		for field, value := range want {
			if evidence[field] != value {
				matches = false
			}
		}
		if matches {
			payload.OllamaSchemaEvidence = want
		}
	}
	raw, _ := json.Marshal(payload)

	persistCtx, persistCancel := context.WithTimeout(context.WithoutCancel(probeCtx), 5*time.Second)
	saved, persistErr := s.store.RecordGenerationValidationAutoRevision(persistCtx, domain.GenerationValidation{
		OperationID:     op,
		ProfileID:       p.ProfileID,
		ProfileRevision: p.Revision,
		Digest:          p.Digest,
		Status:          res.Status,
		PlainPassed:     res.PlainPassed,
		SchemaPassed:    res.SchemaPassed,
		QualityPassed:   res.QualityPassed,
		StructuredMode:  res.StructuredMode,
		ErrorCode:       res.ErrorCode,
		PayloadJSON:     string(raw),
	}, preservePassed)
	persistCancel()
	if writeDomainError(w, persistErr) {
		return
	}
	writeJSON(w, 200, struct {
		validationView
		Result map[string]string `json:"result"`
	}{
		validationView: validationViewFromRecord(saved, secrets),
		Result:         map[string]string{"operation_id": op},
	})
}
