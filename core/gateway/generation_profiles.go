package gateway

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/zwhu/memlane/core/domain"
	"github.com/zwhu/memlane/core/gateway/completion"
	"github.com/zwhu/memlane/kit/agents"
	"github.com/zwhu/memlane/kit/agents/bridge"
	"github.com/zwhu/memlane/kit/daemon"
)

var profileID = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)

var languageTag = regexp.MustCompile(`^[A-Za-z]{2,8}(?:-[A-Za-z0-9]{1,8})*$`)

type generationView struct {
	domain.GenerationProfile
	HasCredential        bool `json:"has_credential"`
	CredentialConfigured bool `json:"credential_configured"`
}

func (s *Server) generation(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	if hasPending, err := s.hasPendingGenerationHandoffs(ctx); err == nil && hasPending {
		s.maybeReconcileHandoffs(ctx, false)
	}
	s.generationSnapshot(w, r)
}

func (s *Server) generationSnapshot(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	state, err := s.store.GetGenerationConfiguration(ctx)
	if writeDomainError(w, err) {
		return
	}
	profiles, err := s.store.ListGenerationProfiles(ctx)
	if writeDomainError(w, err) {
		return
	}
	var credentials []string
	out := make([]generationView, 0, len(profiles))
	for _, p := range profiles {
		key, err := s.generationCredential(p)
		has := p.CredentialRef != "" && err == nil && key != ""
		if has {
			credentials = append(credentials, key)
		}
		out = append(out, generationView{p, has, has})
	}
	if key, err := s.secrets.Read(s.cfg.BridgeTokenFile); err == nil {
		credentials = append(credentials, key)
	}
	validations, err := s.generationValidations(ctx, credentials)
	if writeDomainError(w, err) {
		return
	}
	processing, agentDefaults, agentBridges, catalogKinds := detectGenerationBridges(s.cfg.DiscoveryOptions, credentials)
	var model any
	outputLanguage := safeOutputLanguage(s.cfg.OutputLanguage, credentials)
	if s.cfg.Models != nil {
		ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
		defer cancel()
		status, err := s.cfg.Models.ModelStatus(ctx)
		if err != nil {
			model = map[string]any{"ok": false, "error": "model_status_unavailable"}
		} else {
			status.Mode = cleanReceipt(status.Mode, credentials...)
			status.OutputLanguage = safeOutputLanguage(status.OutputLanguage, credentials)
			status.ModelDigest = safeModelDigest(status.ModelDigest, credentials...)
			if status.OutputLanguage != "" {
				outputLanguage = status.OutputLanguage
			}
			model = status
		}
	}
	startupRaw := state.StartupError
	if startupRaw == "" {
		startupRaw = s.startupModelError()
	}
	startup := sanitizeError(errors.New(startupRaw))
	for _, key := range credentials {
		startup = strings.ReplaceAll(startup, key, "[REDACTED]")
	}
	resp := map[string]any{"state": map[string]any{"active_profile_id": state.ActiveProfileID,
		"active_revision": state.ActiveRevision, "next_profile_id": state.NextProfileID, "next_revision": state.NextRevision,
		"revision": state.Revision, "startup_error": startup}, "profiles": out, "model_status": model, "validations": validations,
		"handoff_available": s.cfg.Models != nil, "output_language": outputLanguage, "detected_processing_clis": processing,
		"agent_defaults": agentDefaults, "agent_bridges": agentBridges, "agent_catalog_kinds": catalogKinds}
	if strings.HasSuffix(r.URL.Path, "/state") {
		resp["active_profile_id"], resp["active_revision"] = state.ActiveProfileID, state.ActiveRevision
	}
	if pending, ok, err := s.latestPendingHandoff(ctx); err == nil && ok {
		resp["active_handoff"] = publicHandoff(pending)
	}
	writeJSON(w, 200, resp)
}

func safeOutputLanguage(language string, secrets []string) string {
	if languageTag.MatchString(language) && !containsCredential(language, secrets) && daemon.RedactLogLine(language) == language {
		return language
	}
	return ""
}

func (s *Server) generationStateAt(ctx context.Context, expected *int) (domain.GenerationState, error) {
	state, err := s.store.GetGenerationConfiguration(ctx)
	if err == nil {
		err = checkGenerationRevision(state, expected)
	}
	return state, err
}

func checkGenerationRevision(state domain.GenerationState, expected *int) error {
	if expected != nil && state.Revision != *expected {
		return domain.ErrConflict
	}
	return nil
}

func (s *Server) saveProfile(w http.ResponseWriter, r *http.Request) {
	var in struct {
		domain.GenerationProfile
		APIKey           *string                   `json:"api_key"`
		Profile          *domain.GenerationProfile `json:"profile"`
		ExpectedRevision *int                      `json:"expected_revision"`
		OperationID      string                    `json:"operation_id"`
	}
	if !s.decodeBody(w, r, &in) {
		return
	}
	p := in.GenerationProfile
	if in.Profile != nil {
		p = *in.Profile
	}
	if id := r.PathValue("id"); id != "" {
		p.ProfileID = id
	}
	if p.ProfileID == "" {
		p.ProfileID = rand.Text()
	}
	if !profileID.MatchString(p.ProfileID) {
		writeDomainError(w, domain.ErrInvalidArgument)
		return
	}
	p.Revision, p.Digest, p.CreatedAt, p.Removed = 0, "", "", false
	s.generationMu.Lock()
	defer s.generationMu.Unlock()
	if in.ExpectedRevision != nil {
		if _, err := s.generationStateAt(r.Context(), in.ExpectedRevision); writeDomainError(w, err) {
			return
		}
	}
	if in.Profile != nil && in.APIKey == nil && p.CredentialVersion != "" {
		prior, err := s.store.ListGenerationProfiles(r.Context())
		if writeDomainError(w, err) {
			return
		}
		for _, v := range prior {
			if v.ProfileID == p.ProfileID && !v.Removed && v.CredentialVersion == p.CredentialVersion {
				p.CredentialRef = v.CredentialRef
				break
			}
		}
	}

	var key string
	if in.APIKey != nil {
		key = strings.TrimSpace(*in.APIKey)
		if (p.Mode != "provider" && p.Mode != "in_session") || p.Provider == "ollama" || key == "" || len(key) > 65536 || strings.ContainsAny(key, "\r\n\x00") {
			writeDomainError(w, domain.ErrInvalidArgument)
			return
		}
		if p.CredentialRef == "" {
			p.CredentialRef = p.ProfileID
		}
		if p.CredentialVersion == "" {
			p.CredentialVersion = rand.Text()
		}
	}
	if writeDomainError(w, domain.ValidateGenerationProfile(p)) {
		return
	}
	if key != "" {
		if writeDomainError(w, s.saveCredential(p, key)) {
			return
		}
	} else if p.CredentialRef != "" {
		var err error
		key, err = s.generationCredential(p)
		if err != nil {
			writeDomainError(w, domain.ErrForbidden)
			return
		}
	}
	if in.OperationID != "" && (!profileID.MatchString(in.OperationID) || containsCredential(in.OperationID, []string{key})) {
		writeDomainError(w, domain.ErrInvalidArgument)
		return
	}
	p, err := s.store.SaveGenerationProfile(r.Context(), p, in.OperationID)
	if writeDomainError(w, err) {
		return
	}
	status := 200
	if r.Method == http.MethodPost {
		status = 201
	}
	view := generationView{p, key != "", key != ""}
	if in.Profile != nil {
		writeJSON(w, status, struct {
			generationView
			Result map[string]any `json:"result"`
		}{view, map[string]any{"id": p.ProfileID, "revision": p.Revision, "digest": p.Digest}})
		return
	}
	writeJSON(w, status, view)
}

func (s *Server) removeProfile(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	id := r.PathValue("id")
	var in struct {
		ExpectedRevision *int   `json:"expected_revision"`
		OperationID      string `json:"operation_id"`
		ProfileRevision  int    `json:"profile_revision"`
	}
	settingsRequest := r.Method == http.MethodPost && r.ContentLength != 0
	if settingsRequest && !s.decodeBody(w, r, &in) {
		return
	}
	s.generationMu.Lock()
	defer s.generationMu.Unlock()
	state, err := s.generationStateAt(ctx, in.ExpectedRevision)
	if writeDomainError(w, err) {
		return
	}
	if state.ActiveProfileID == id || state.NextProfileID == id {
		writeError(w, 409, "active_profile_cannot_be_removed", "selected generation profile cannot be removed")
		return
	}
	pendingRef, err := s.store.HasPendingGenerationHandoffs(ctx, id)
	if writeDomainError(w, err) {
		return
	}
	if pendingRef {
		writeError(w, 409, "pending_handoff_profile_cannot_be_removed", "profile referenced by a pending handoff cannot be removed")
		return
	}
	receipt := map[string]any{"id": id, "deleted": true}

	err = s.store.RemoveGenerationProfile(ctx, id, in.ProfileRevision, in.OperationID, receipt)

	if writeDomainError(w, err) {
		return
	}
	if settingsRequest {
		writeJSON(w, 200, map[string]any{"result": receipt})
		return
	}
	w.WriteHeader(204)
}

func (s *Server) generationOperation(w http.ResponseWriter, r *http.Request) {
	// Return only fields written by the Go gateway. Imported operation payloads
	// can have backend diagnostics that are not part of this public receipt.
	raw, err := s.store.GetGenerationOperation(r.Context(), r.PathValue("op"))
	if errors.Is(err, domain.ErrNotFound) {
		writeJSON(w, 200, map[string]bool{"recorded": false})
		return
	}
	if writeDomainError(w, err) {
		return
	}
	var record struct {
		Recorded bool `json:"recorded"`
		Result   struct {
			ID       string         `json:"id,omitempty"`
			Revision int            `json:"revision,omitempty"`
			Digest   string         `json:"digest,omitempty"`
			Deleted  bool           `json:"deleted,omitempty"`
			Next     *generationRef `json:"next,omitempty"`
		} `json:"result"`
	}
	if err := json.Unmarshal(raw, &record); err != nil || !record.Recorded ||
		(!profileID.MatchString(record.Result.ID) && (record.Result.Next == nil || !profileID.MatchString(record.Result.Next.ID) || record.Result.Next.Revision <= 0)) {
		writeJSON(w, 200, map[string]bool{"recorded": false})
		return
	}
	record.Result.Digest = safeModelDigest(record.Result.Digest)
	writeJSON(w, 200, record)
}

type generationRef struct {
	ID       string `json:"id"`
	Revision int    `json:"revision"`
}

type profileSelection struct {
	ProfileID        string         `json:"profile_id"`
	Revision         int            `json:"revision"`
	Profile          *generationRef `json:"profile"`
	OperationID      string         `json:"operation_id"`
	ExpectedRevision *int           `json:"expected_revision"`
}

func (s *Server) selectedProfile(ctx context.Context, in profileSelection) (domain.GenerationProfile, error) {
	if in.Profile != nil {
		in.ProfileID, in.Revision = in.Profile.ID, in.Profile.Revision
	}
	if !profileID.MatchString(in.ProfileID) || in.Revision < 0 {
		return domain.GenerationProfile{}, domain.ErrInvalidArgument
	}
	if in.Revision == 0 {
		var err error

		in.Revision, err = s.store.LatestGenerationProfileRevision(ctx, in.ProfileID)

		if err != nil {
			return domain.GenerationProfile{}, err
		}
	}
	p, err := s.store.GetGenerationProfile(ctx, in.ProfileID, in.Revision)
	if err == nil && p.Removed {
		return p, domain.ErrForbidden
	}
	return p, err
}

func agentCLI(opts agents.DiscoveryOptions, kind string) (executable, home string) {
	opts.Kinds = []string{kind}
	if hosts := agents.DetectHosts(opts); len(hosts) > 0 {
		executable, home = hosts[0].Executable, hosts[0].ProfileDir
	}
	if home == "" {
		home = agents.DefaultProfileDir(kind, opts)
	}
	return executable, home
}

// AgentCompletionProfile builds the same selected model for the probe and daemon.
// Follows host defaults at runtime when no custom model is selected.
func AgentCompletionProfile(p domain.GenerationProfile, discovery agents.DiscoveryOptions, running bool) *completion.ActiveProfile {
	executable, home := agentCLI(discovery, p.BridgeKind)
	profile := &completion.ActiveProfile{Mode: p.Mode, BridgeKind: p.BridgeKind, BridgeProvider: p.BridgeProvider,
		Model: p.Model, RouteModel: p.Model, Executable: executable, AuthHome: home, SelectionDigest: p.Digest,
		FollowAgentDefaults: running && p.AgentModelMode == ""}
	if p.MaxConcurrentRequests != nil {
		profile.MaxConcurrency = *p.MaxConcurrentRequests
	}
	if p.AgentModelMode == "custom" {
		profile.Defaults = customAgentDefaults(p)
	}
	return profile
}

func customAgentDefaults(p domain.GenerationProfile) *agents.ModelDefaults {
	defaults := &agents.ModelDefaults{Model: p.Model, Source: agents.ExplicitModelSource}
	switch p.BridgeKind {
	case agents.HostCodex:
		defaults.Provider = "openai"
	case agents.HostTraeX:
		defaults.Provider = "trae"
	case agents.HostPi:
		defaults.Provider = p.BridgeProvider
		defaults.ThinkingLevel = p.ReasoningEffort
		return defaults
	}
	defaults.ReasoningEffort = p.ReasoningEffort
	return defaults
}

func (s *Server) agentModelOptions(ctx context.Context, kind string) ([]bridge.ModelOption, error) {
	if !hasAgentModelCatalog(kind) {
		return nil, domain.ErrInvalidArgument
	}
	executable, home := agentCLI(s.cfg.DiscoveryOptions, kind)
	return bridge.ListModelOptions(ctx, kind, executable, home)
}

func (s *Server) agentModels(w http.ResponseWriter, r *http.Request) {
	kind := r.URL.Query().Get("kind")
	models, err := s.agentModelOptions(r.Context(), kind)
	if err == domain.ErrInvalidArgument {
		writeDomainError(w, err)
		return
	}
	if err != nil {
		writeError(w, 503, "agent_catalog_unavailable", "无法读取 CLI 模型列表")
		return
	}
	writeJSON(w, 200, map[string]any{"models": models})
}

func hasModelOption(options []bridge.ModelOption, p domain.GenerationProfile) bool {
	for _, option := range options {
		if option.Model == p.Model && option.Provider == p.BridgeProvider &&
			(p.ReasoningEffort == "" || slices.Contains(option.ReasoningEfforts, p.ReasoningEffort)) {
			return true
		}
	}
	return false
}

type agentModelDefaultsView struct {
	Model               string `json:"model"`
	Provider            string `json:"provider"`
	Source              string `json:"source,omitempty"`
	ConfigurationSource string `json:"configuration_source,omitempty"`
	ReasoningEffort     string `json:"reasoning_effort,omitempty"`
	ThinkingLevel       string `json:"thinking_level,omitempty"`
	ServiceTier         string `json:"service_tier,omitempty"`
}

type agentBridgeProfileView struct {
	Mode           string `json:"mode"`
	BridgeKind     string `json:"bridge_kind"`
	BridgeProvider string `json:"bridge_provider,omitempty"`
	Model          string `json:"model"`
}

func sanitizeAgentDefaults(in agentModelDefaultsView, secrets []string) (agentModelDefaultsView, bool) {
	if strings.TrimSpace(in.Model) == "" {
		return agentModelDefaultsView{}, false
	}
	for _, value := range []string{
		in.Model, in.Provider, in.Source, in.ConfigurationSource,
		in.ReasoningEffort, in.ThinkingLevel, in.ServiceTier,
	} {
		if value == "" {
			continue
		}
		if containsCredential(value, secrets) || daemon.RedactLogLine(value) != value {
			return agentModelDefaultsView{}, false
		}
	}
	return in, true
}

func readHostModelDefaults(host agents.DetectedHost, opts agents.DiscoveryOptions, modelOpts agents.ModelDefaultsOptions, credentials []string) (agentModelDefaultsView, bool) {
	profileDir := host.ProfileDir
	if profileDir == "" {
		profileDir = agents.DefaultProfileDir(host.Kind, opts)
	}
	var defaults agents.ModelDefaults
	var err error
	if host.Kind == agents.HostAntigravity {
		if !filepath.IsAbs(host.Executable) || !filepath.IsAbs(profileDir) {
			return agentModelDefaultsView{}, false
		}
		if _, err = filepath.EvalSymlinks(host.Executable); err != nil {
			return agentModelDefaultsView{}, false
		}
		resolvedHome, resolveErr := filepath.EvalSymlinks(profileDir)
		if resolveErr != nil {
			return agentModelDefaultsView{}, false
		}
		st, statErr := os.Stat(resolvedHome)
		if statErr != nil || !st.IsDir() {
			return agentModelDefaultsView{}, false
		}
		defaults, err = agents.ReadModelDefaults(host.Kind, resolvedHome, modelOpts)
	} else {
		runtime, runtimeErr := agents.CheckBridgeRuntime(host.Kind, host.Executable, profileDir, modelOpts)
		if runtimeErr != nil {
			return agentModelDefaultsView{}, false
		}
		defaults, err = agents.ReadModelDefaults(host.Kind, runtime.Home, modelOpts)
	}
	if err != nil || defaults.Model == "" {
		return agentModelDefaultsView{}, false
	}
	return publicAgentDefaults(defaults, credentials)
}

func publicAgentDefaults(defaults agents.ModelDefaults, credentials []string) (agentModelDefaultsView, bool) {
	return sanitizeAgentDefaults(agentModelDefaultsView{
		Model:               defaults.Model,
		Provider:            defaults.Provider,
		Source:              defaults.Source,
		ConfigurationSource: defaults.ConfigurationSource,
		ReasoningEffort:     defaults.ReasoningEffort,
		ThinkingLevel:       defaults.ThinkingLevel,
		ServiceTier:         defaults.ServiceTier,
	}, credentials)
}

var isolatedModelDefaults = agents.ModelDefaultsOptions{Environ: func(string) string { return "" }}

func detectGenerationBridges(opts agents.DiscoveryOptions, credentials []string) ([]string, map[string]agentModelDefaultsView, map[string]agentBridgeProfileView, []string) {
	processing := []string{}
	catalogKinds := []string{}
	agentDefaults := map[string]agentModelDefaultsView{}
	agentBridges := map[string]agentBridgeProfileView{}
	// Always isolate session environment variables so GET /api/generation reads
	// stable CLI defaults without copying session state_*.sqlite databases.
	for _, host := range agents.DetectHosts(opts) {
		if !host.Detected || !host.SupportsProcessingCLI || host.Executable == "" {
			continue
		}
		processing = append(processing, host.Kind)
		defaults, ok := readHostModelDefaults(host, opts, isolatedModelDefaults, credentials)
		if hasAgentModelCatalog(host.Kind) {
			// A usable login can enumerate its catalogue even without a usable default model.
			authenticated := ok
			if !authenticated {
				_, err := agents.CheckBridgeRuntime(host.Kind, host.Executable, host.ProfileDir, isolatedModelDefaults)
				authenticated = err == nil
			}
			if authenticated {
				catalogKinds = append(catalogKinds, host.Kind)
			}
		}
		if !ok {
			continue
		}
		agentDefaults[host.Kind] = defaults
		bridge := agentBridgeProfileView{
			Mode:       "agent_bridge",
			BridgeKind: host.Kind,
			Model:      defaults.Model,
		}
		// domain.ValidateGenerationProfile requires bridge_provider only for pi
		// and rejects non-empty bridge_provider for fixed-provider CLIs.
		if host.Kind == agents.HostPi {
			bridge.BridgeProvider = defaults.Provider
		}
		agentBridges[host.Kind] = bridge
	}
	return processing, agentDefaults, agentBridges, catalogKinds
}

func detectBridgeDefaultsForKind(opts agents.DiscoveryOptions, kind string, credentials []string) (agentModelDefaultsView, bool) {
	if kind != "" {
		opts.Kinds = []string{kind}
		for _, host := range agents.DetectHosts(opts) {
			if host.Detected && host.SupportsProcessingCLI && host.Executable != "" {
				return readHostModelDefaults(host, opts, isolatedModelDefaults, credentials)
			}
		}
	}
	return agentModelDefaultsView{}, false
}

func hasAgentModelCatalog(kind string) bool {
	return kind == agents.HostCodex || kind == agents.HostTraeX || kind == agents.HostPi
}
