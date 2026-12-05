package gateway

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"maps"
	"net/http"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/zwhu/memlane/core/domain"
	"github.com/zwhu/memlane/core/engine"
	"github.com/zwhu/memlane/core/gateway/completion"
	"github.com/zwhu/memlane/kit/agents/bridge"
)

var receiptCode = regexp.MustCompile(`^[a-z][a-z0-9_]{0,63}$`)

const (
	defaultValidationBudget    = 360 * time.Second
	ephemeralBridgeStopTimeout = 10 * time.Second
	cancelValidationWaitBudget = 15 * time.Second
)

type activeValidation struct {
	operationID string
	reference   generationRef
	digest      string
	startedAt   float64

	cancel context.CancelFunc
	done   chan struct{}

	mu                 sync.Mutex
	phase              string
	cancelReason       string
	localProcessExited bool
}

func (av *activeValidation) setPhase(phase string) {
	av.mu.Lock()
	av.phase = phase
	av.mu.Unlock()
}

func (av *activeValidation) requestCancel(reason string) {
	av.mu.Lock()
	if av.cancelReason == "" {
		av.cancelReason = reason
	}
	av.mu.Unlock()
	av.cancel()
}

func (av *activeValidation) getCancelReason() string {
	av.mu.Lock()
	defer av.mu.Unlock()
	return av.cancelReason
}

func (av *activeValidation) setLocalProcessExited(exited bool) {
	av.mu.Lock()
	av.localProcessExited = exited
	av.mu.Unlock()
}

func (av *activeValidation) isLocalProcessExited() bool {
	av.mu.Lock()
	defer av.mu.Unlock()
	return av.localProcessExited
}

func (av *activeValidation) view() validationView {
	av.mu.Lock()
	phase := av.phase
	av.mu.Unlock()
	return validationView{
		OperationID:     av.operationID,
		Phase:           phase,
		StartedAt:       av.startedAt,
		DeadlineSeconds: int(defaultValidationBudget / time.Second),
		Reference:       av.reference,
		Digest:          av.digest,
		Status:          "running",
	}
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
		av.requestCancel("shutdown")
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
	OperationID        string                  `json:"-"`
	Phase              string                  `json:"phase,omitempty"`
	StartedAt          float64                 `json:"started_at,omitempty"`
	DeadlineSeconds    int                     `json:"deadline_seconds,omitempty"`
	Digest             string                  `json:"digest"`
	RegisteredRevision int                     `json:"registered_revision"`
	Status             string                  `json:"status"`
	PlainPassed        bool                    `json:"plain_passed"`
	SchemaPassed       bool                    `json:"schema_passed"`
	QualityPassed      bool                    `json:"quality_passed"`
	StructuredMode     string                  `json:"structured_mode"`
	ErrorCode          string                  `json:"error_code"`
	AgentDefaults      *agentModelDefaultsView `json:"agent_defaults,omitempty"`
	Reference          generationRef           `json:"reference"`
}

type validationPayload struct {
	AgentDefaults        *agentModelDefaultsView `json:"agent_defaults,omitempty"`
	OllamaSchemaEvidence map[string]string       `json:"ollama_schema_evidence,omitempty"`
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
	var payload struct {
		AgentDefaults *agentModelDefaultsView `json:"agent_defaults"`
	}
	if json.Unmarshal([]byte(r.PayloadJSON), &payload) == nil && payload.AgentDefaults != nil {
		if clean, ok := sanitizeAgentDefaults(*payload.AgentDefaults, secrets); ok {
			v.AgentDefaults = &clean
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

func writeValidationNotFound(w http.ResponseWriter) {
	writeError(w, http.StatusNotFound, "generation_validation_not_found", "validation not found")
}

func (s *Server) validationByOperation(op string) *activeValidation {
	s.validationMu.Lock()
	defer s.validationMu.Unlock()
	return s.activeValidations[op]
}

func (s *Server) readValidationRecord(w http.ResponseWriter, ctx context.Context, op string) (domain.GenerationValidation, []string, bool) {
	record, err := s.store.GetGenerationValidation(ctx, op)
	if errors.Is(err, domain.ErrNotFound) {
		writeValidationNotFound(w)
		return record, nil, false
	}
	if writeDomainError(w, err) {
		return record, nil, false
	}
	secrets, err := s.distinctGenerationSecrets(ctx)
	return record, secrets, !writeDomainError(w, err)
}

func (s *Server) generationValidation(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	op := r.PathValue("op")
	if !modelDigest.MatchString(op) {
		writeValidationNotFound(w)
		return
	}
	av := s.validationByOperation(op)
	if av != nil {
		writeJSON(w, 200, av.view())
		return
	}
	record, secrets, ok := s.readValidationRecord(w, ctx, op)
	if !ok {
		return
	}
	view := validationViewFromRecord(record, secrets)
	if view.OperationID != op {
		writeValidationNotFound(w)
		return
	}
	writeJSON(w, 200, view)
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

type preparedValidation struct {
	profile  domain.GenerationProfile
	provider string
	endpoint string
	key      string
	av       *activeValidation
	probeCtx context.Context
}

func (s *Server) prepareValidation(w http.ResponseWriter, r *http.Request, async bool) (*preparedValidation, bool) {
	if s.cfg.Models == nil {
		writeError(w, 503, "generation_validation_unavailable", "model validation unavailable")
		return nil, false
	}
	var in profileSelection
	if !s.decodeBody(w, r, &in) {
		return nil, false
	}
	ctx := r.Context()

	// Hold generationMu only for reading state, profile snapshot, and credentials.
	// Release it before checking/registering validation execution or probing models.
	s.generationMu.Lock()
	if _, err := s.generationStateAt(ctx, in.ExpectedRevision); err != nil {
		s.generationMu.Unlock()
		writeDomainError(w, err)
		return nil, false
	}
	if in.OperationID != "" && !profileID.MatchString(in.OperationID) {
		s.generationMu.Unlock()
		writeDomainError(w, domain.ErrInvalidArgument)
		return nil, false
	}
	p, err := s.selectedProfile(ctx, in)
	if err != nil {
		s.generationMu.Unlock()
		writeDomainError(w, err)
		return nil, false
	}
	provider, endpoint, key, err := s.modelConnection(p)
	if err != nil {
		s.generationMu.Unlock()
		writeError(w, 503, "generation_credential_unavailable", "model credential unavailable")
		return nil, false
	}
	s.generationMu.Unlock()

	op := in.OperationID
	if op == "" {
		op = rand.Text()
	} else {
		secrets, secErr := s.distinctGenerationSecrets(ctx)
		if secErr != nil {
			writeDomainError(w, secErr)
			return nil, false
		}
		if key != "" {
			secrets = append(secrets, key)
		}
		if !modelDigest.MatchString(op) || containsCredential(op, secrets) {
			writeDomainError(w, domain.ErrInvalidArgument)
			return nil, false
		}
	}

	s.validationMu.Lock()
	if s.validationClosing {
		s.validationMu.Unlock()
		writeError(w, 503, "generation_validation_unavailable", "model validation unavailable")
		return nil, false
	}
	if s.activeValidations == nil {
		s.activeValidations = make(map[string]*activeValidation)
	}
	if _, exists := s.activeValidations[op]; exists {
		s.validationMu.Unlock()
		writeError(w, 409, "operation_id_conflict", "validation operation already in progress")
		return nil, false
	}
	for _, existing := range s.activeValidations {
		if existing.reference.ID == p.ProfileID {
			s.validationMu.Unlock()
			writeError(w, 409, "validation_in_progress", "validation already in progress for this profile")
			return nil, false
		}
	}
	if _, err := s.store.GetGenerationValidation(ctx, op); err == nil {
		s.validationMu.Unlock()
		writeError(w, 409, "operation_id_conflict", "validation operation already recorded")
		return nil, false
	} else if !errors.Is(err, domain.ErrNotFound) {
		s.validationMu.Unlock()
		writeDomainError(w, err)
		return nil, false
	}
	parentCtx := context.Background()
	if !async {
		parentCtx = ctx
	}
	probeCtx, cancel := context.WithTimeout(parentCtx, defaultValidationBudget)
	av := &activeValidation{
		operationID: op,
		reference:   generationRef{p.ProfileID, p.Revision},
		digest:      p.Digest,
		startedAt:   monitorUnix(time.Now()),
		cancel:      cancel,
		done:        make(chan struct{}),
		phase:       "prepare",
	}
	s.activeValidations[op] = av
	s.validationMu.Unlock()

	return &preparedValidation{
		profile:  p,
		provider: provider,
		endpoint: endpoint,
		key:      key,
		av:       av,
		probeCtx: probeCtx,
	}, true
}

func (s *Server) finishActiveValidation(av *activeValidation) {
	s.validationMu.Lock()
	if s.activeValidations[av.operationID] == av {
		delete(s.activeValidations, av.operationID)
	}
	close(av.done)
	s.validationMu.Unlock()
}

func (s *Server) executeValidation(pv *preparedValidation) (engine.ProbeResult, *agentModelDefaultsView, error) {
	p := pv.profile
	av := pv.av
	probeCtx := pv.probeCtx
	var probeSrv *completion.Server
	defer av.cancel()
	defer s.finishActiveValidation(av)
	defer func() { _ = stopProbeBridge(probeSrv) }()

	capacity := 0
	if p.MaxConcurrentRequests != nil {
		capacity = *p.MaxConcurrentRequests
	}
	backend := pv.provider
	if p.BridgeKind != "" {
		backend = p.BridgeKind
	}
	probeEndpoint, probeKey := pv.endpoint, pv.key

	// When validating an agent_bridge candidate in daemon mode, mount an isolated
	// ephemeral completion bridge for that candidate so probing an inactive CLI
	// never collides with the currently active profile.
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
	var bridgeStartErr error
	var bridgeCleanupUnknown *atomic.Bool
	if p.Mode == "agent_bridge" && !s.cfg.InProcessBridge && s.cfg.BridgeEndpoint != "" && probeCtx.Err() == nil && selectionError == "" {
		av.setPhase("bridge_start")
		var addr string
		probeSrv, probeKey, addr, bridgeCleanupUnknown, bridgeStartErr = s.startEphemeralProbeBridge(p)
		if bridgeStartErr == nil {
			probeEndpoint = "http://" + addr + "/v1"
		}
	}

	var res engine.ProbeResult
	var probeErr error
	if selectionError != "" {
		res = engine.ProbeResult{Status: "failed", ErrorCode: selectionError}
	} else if bridgeStartErr != nil {
		probeErr = bridgeStartErr
	} else if probeCtx.Err() != nil {
		probeErr = probeCtx.Err()
	} else {
		av.setPhase("probe")
		res, probeErr = s.cfg.Models.ProbeModel(probeCtx, engine.ProbeRequest{
			Model:                 p.Model,
			GenerationMode:        p.Mode,
			AgentModelMode:        p.AgentModelMode,
			BridgeProvider:        p.BridgeProvider,
			ReasoningEffort:       p.ReasoningEffort,
			SelectionDigest:       p.Digest,
			BackendKind:           backend,
			Environment:           probeEnvironment(p, pv.provider, probeEndpoint, probeKey),
			Runtime:               maps.Clone(s.cfg.ProbeRuntime),
			MaxConcurrentRequests: capacity,
		})
		probeExited = !isCleanupUnknownError(probeErr) &&
			(probeErr == nil || !strings.Contains(probeErr.Error(), "_process_cleanup_unknown"))
	}

	// Stop the bridge before persisting the result and releasing pollers.
	av.setPhase("cleanup")
	bridgeExited := stopProbeBridge(probeSrv) == nil
	probeSrv = nil
	exited := probeExited && bridgeExited && (bridgeCleanupUnknown == nil || !bridgeCleanupUnknown.Load())
	av.setLocalProcessExited(exited)

	secrets := []string{pv.key, probeKey}
	res.Status = cleanReceipt(res.Status, secrets...)
	res.ErrorCode = cleanReceipt(res.ErrorCode, secrets...)
	res.StructuredMode = cleanReceipt(res.StructuredMode, secrets...)

	status, code, preservePassed := "", "", true
	switch reason := av.getCancelReason(); {
	case reason == "shutdown":
		if probeErr != nil || res.Status != "passed" {
			status, code = "result_unknown", "validation_owner_interrupted"
		}
	case !exited:
		status, code = "result_unknown", "validation_cleanup_unconfirmed"
	case reason == "user" || errors.Is(probeErr, context.Canceled) || errors.Is(probeCtx.Err(), context.Canceled):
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
			"model":           qualifiedModel(pv.provider, p.Model),
			"endpoint_sha256": digest([]byte(probeEndpoint)),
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

	// Persist terminal state with WithoutCancel BEFORE removing from activeValidations
	// and closing av.done so GET never sees a transient 404 window.
	persistCtx, persistCancel := context.WithTimeout(context.WithoutCancel(probeCtx), 5*time.Second)
	record := domain.GenerationValidation{
		OperationID:     av.operationID,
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
	}
	_, persistErr := s.store.RecordGenerationValidationAutoRevision(persistCtx, record, preservePassed)
	persistCancel()

	return res, payload.AgentDefaults, persistErr
}

func (s *Server) validateProfileSync(w http.ResponseWriter, r *http.Request) {
	pv, ok := s.prepareValidation(w, r, false)
	if !ok {
		return
	}
	res, validatedDefaults, persistErr := s.executeValidation(pv)
	if persistErr != nil {
		writeDomainError(w, persistErr)
		return
	}
	writeJSON(w, 200, struct {
		engine.ProbeResult
		AgentDefaults *agentModelDefaultsView `json:"agent_defaults,omitempty"`
		OperationID   string                  `json:"operation_id"`
		Result        map[string]string       `json:"result"`
	}{res, validatedDefaults, pv.av.operationID, map[string]string{"operation_id": pv.av.operationID}})
}

func (s *Server) startValidation(w http.ResponseWriter, r *http.Request) {
	pv, ok := s.prepareValidation(w, r, true)
	if !ok {
		return
	}
	view := pv.av.view()
	go func() {
		_, _, _ = s.executeValidation(pv)
	}()
	writeJSON(w, http.StatusAccepted, struct {
		validationView
		OperationID string            `json:"operation_id"`
		Result      map[string]string `json:"result"`
	}{
		validationView: view,
		OperationID:    pv.av.operationID,
		Result:         map[string]string{"operation_id": pv.av.operationID, "status": view.Status},
	})
}

func (s *Server) cancelGenerationValidation(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	op := r.PathValue("op")
	if !modelDigest.MatchString(op) {
		writeValidationNotFound(w)
		return
	}
	av := s.validationByOperation(op)
	if av != nil {
		av.requestCancel("user")
		waitTimer := time.NewTimer(cancelValidationWaitBudget)
		defer waitTimer.Stop()
		exited := false
		select {
		case <-av.done:
			exited = av.isLocalProcessExited()
		case <-waitTimer.C:
		case <-ctx.Done():
			return
		}
		writeValidationCancel(w, op, exited)
		return
	}
	record, secrets, ok := s.readValidationRecord(w, ctx, op)
	if !ok {
		return
	}
	if safeModelDigest(record.OperationID, secrets...) != op {
		writeValidationNotFound(w)
		return
	}
	writeValidationCancel(w, op, record.ErrorCode != "validation_cleanup_unconfirmed")
}

func writeValidationCancel(w http.ResponseWriter, op string, exited bool) {
	writeJSON(w, http.StatusOK, map[string]any{"result": map[string]any{"operation_id": op, "local_process_exited": exited}})
}

func (s *Server) startEphemeralProbeBridge(p domain.GenerationProfile) (*completion.Server, string, string, *atomic.Bool, error) {
	var secret [32]byte
	if _, err := rand.Read(secret[:]); err != nil {
		return nil, "", "", nil, err
	}
	probeToken := hex.EncodeToString(secret[:])
	candidate := AgentCompletionProfile(p, s.cfg.DiscoveryOptions, false)
	baseExecutor := s.probeBridgeExecutor
	if baseExecutor == nil {
		baseExecutor = bridge.Execute
	}
	var cleanupUnknown atomic.Bool
	probeSrv, srvErr := completion.NewServer(completion.Config{
		Token: probeToken,
		Gate:  completion.StaticProfileGate{Profile: candidate},
		Executor: func(ctx context.Context, opts bridge.ExecOptions, req *bridge.ParsedRequest) (string, error) {
			out, err := baseExecutor(ctx, opts, req)
			if isCleanupUnknownError(err) {
				cleanupUnknown.Store(true)
			}
			return out, err
		},
	})
	if srvErr != nil {
		return nil, "", "", nil, srvErr
	}
	addr, listenErr := probeSrv.StartLoopback("127.0.0.1:0")
	if listenErr != nil {
		return nil, "", "", nil, listenErr
	}
	return probeSrv, probeToken, addr, &cleanupUnknown, nil
}

func stopProbeBridge(server *completion.Server) error {
	if server == nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), ephemeralBridgeStopTimeout)
	defer cancel()
	return server.Shutdown(ctx)
}
