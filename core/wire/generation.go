package wire

import "encoding/json"

type GenerationRef struct {
	ID       string `json:"id"`
	Revision int64  `json:"revision"`
}

type GenerationProfile struct {
	ReasoningEffort       string   `json:"reasoning_effort,omitempty"`
	MaxConcurrentRequests *int     `json:"max_concurrent_requests,omitempty"`
	AgentModelMode        string   `json:"agent_model_mode,omitempty"`
	Mode                  string   `json:"mode"`
	Provider              string   `json:"provider,omitempty"`
	BridgeKind            string   `json:"bridge_kind,omitempty"`
	BridgeProvider        string   `json:"bridge_provider,omitempty"`
	Model                 string   `json:"model"`
	Endpoint              string   `json:"endpoint,omitempty"`
	Temperature           *float64 `json:"temperature,omitempty"`
	MaxOutputTokens       *int     `json:"max_output_tokens,omitempty"`
	CredentialVersion     string   `json:"credential_version,omitempty"`
	CredentialConfigured  bool     `json:"credential_configured,omitempty"`
}

type GenerationRow struct {
	Revision int64             `json:"revision"`
	Digest   string            `json:"digest"`
	Profile  GenerationProfile `json:"profile"`
}

type GenerationValidation struct {
	Phase              string              `json:"phase,omitempty"`
	FailedPhase        string              `json:"failed_phase,omitempty"`
	DiagnosticCode     string              `json:"diagnostic_code,omitempty"`
	DiagnosticStage    string              `json:"diagnostic_stage,omitempty"`
	NetworkError       string              `json:"network_error,omitempty"`
	BridgeErrorCode    string              `json:"bridge_error_code,omitempty"`
	HTTPStatus         int                 `json:"http_status,omitempty"`
	ProcessExitCode    *int                `json:"process_exit_code,omitempty"`
	ElapsedMs          float64             `json:"elapsed_ms,omitempty"`
	DeadlineSeconds    int                 `json:"deadline_seconds,omitempty"`
	StartedAt          float64             `json:"started_at,omitempty"`
	AgentDefaults      *AgentModelDefaults `json:"agent_defaults,omitempty"`
	Reference          *GenerationRef      `json:"reference,omitempty"`
	Status             string              `json:"status"`
	Digest             string              `json:"digest"`
	ErrorCode          string              `json:"error_code"`
	Plain              bool                `json:"plain_passed"`
	Schema             bool                `json:"schema_passed"`
	Quality            bool                `json:"quality_passed"`
	RegisteredRevision int64               `json:"registered_revision"`
	StructuredMode     string              `json:"structured_mode"`
	ModeEvidence       string              `json:"structured_mode_evidence"`
}

type AgentModelDefaults struct {
	Model               string `json:"model"`
	Provider            string `json:"provider"`
	Source              string `json:"source,omitempty"`
	ConfigurationSource string `json:"configuration_source,omitempty"`
	ReasoningEffort     string `json:"reasoning_effort,omitempty"`
	ThinkingLevel       string `json:"thinking_level,omitempty"`
	ServiceTier         string `json:"service_tier,omitempty"`
}

type GenerationDirectory struct {
	DetectedProcessingCLIs []string                        `json:"detected_processing_clis,omitempty"`
	AgentDefaults          map[string]AgentModelDefaults   `json:"agent_defaults"`
	AgentBridges           map[string]GenerationProfile    `json:"agent_bridges"`
	Revision               int64                           `json:"revision"`
	Active                 *GenerationRef                  `json:"active"`
	Next                   *GenerationRef                  `json:"next"`
	Profiles               map[string][]GenerationRow      `json:"profiles"`
	Validations            map[string]GenerationValidation `json:"validations"`
	NextError              string                          `json:"next_error"`
	StartupError           string                          `json:"startup_error"`
}

func (g *GenerationDirectory) UnmarshalJSON(data []byte) error {
	type directory GenerationDirectory
	var result GenerationDirectory
	envelope := struct {
		*directory
		State *struct {
			Revision        int64  `json:"revision"`
			ActiveProfileID string `json:"active_profile_id"`
			ActiveRevision  int64  `json:"active_revision"`
			NextProfileID   string `json:"next_profile_id"`
			NextRevision    int64  `json:"next_revision"`
			StartupError    string `json:"startup_error"`
		} `json:"state"`
		Profiles json.RawMessage `json:"profiles"`
	}{directory: (*directory)(&result)}
	if err := json.Unmarshal(data, &envelope); err != nil {
		return err
	}
	if envelope.State == nil {
		if len(envelope.Profiles) > 0 {
			if err := json.Unmarshal(envelope.Profiles, &result.Profiles); err != nil {
				return err
			}
		}
	} else {
		var profiles []struct {
			GenerationProfile
			ID       string `json:"profile_id"`
			Revision int64  `json:"revision"`
			Digest   string `json:"digest"`
			Removed  bool   `json:"removed"`
		}
		if err := json.Unmarshal(envelope.Profiles, &profiles); err != nil {
			return err
		}
		result.Profiles = make(map[string][]GenerationRow)
		for _, p := range profiles {
			if !p.Removed {
				result.Profiles[p.ID] = append(result.Profiles[p.ID], GenerationRow{Revision: p.Revision, Digest: p.Digest, Profile: p.GenerationProfile})
			}
		}
		state := envelope.State
		result.Revision, result.StartupError = state.Revision, state.StartupError
		if state.ActiveProfileID != "" && state.ActiveRevision > 0 {
			result.Active = &GenerationRef{ID: state.ActiveProfileID, Revision: state.ActiveRevision}
		}
		if state.NextProfileID != "" && state.NextRevision > 0 {
			result.Next = &GenerationRef{ID: state.NextProfileID, Revision: state.NextRevision}
		}
	}
	*g = result
	return nil
}
