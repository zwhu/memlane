package domain

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"unicode/utf8"
)

type GenerationHandoff struct {
	OperationID, ProfileID                                  string
	ProfileRevision                                         int
	Digest, PreviousProfileID                               string
	PreviousRevision                                        int
	Status, Reason                                          string
	StartedAt, EndedAt                                      float64
	ActiveCommitted                                         bool
	CancelledSessions, PendingSessions, UnconfirmedSessions int
	PayloadJSON, RuntimePayloadJSON                         string
}

var generationIdentifier = regexp.MustCompile(`^[a-zA-Z0-9_-]{1,64}$`)

func ValidateGenerationProfile(p GenerationProfile) error {
	if (p.Mode != "in_session" || p.Provider != "") && strings.TrimSpace(p.Model) == "" || utf8.RuneCountInString(p.Model) > 200 || strings.ContainsFunc(p.Model, func(r rune) bool { return r < 32 }) {
		return fmt.Errorf("invalid generation model: %w", ErrInvalidArgument)
	}
	if p.Temperature != nil && (math.IsNaN(*p.Temperature) || *p.Temperature < 0 || *p.Temperature > 2) {
		return fmt.Errorf("invalid generation temperature: %w", ErrInvalidArgument)
	}
	if p.MaxOutputTokens != nil && (*p.MaxOutputTokens < 0 || *p.MaxOutputTokens > 131072) {
		return fmt.Errorf("invalid generation output limit: %w", ErrInvalidArgument)
	}
	maxCapacity := 256
	if p.Mode == "agent_bridge" {
		maxCapacity = 32
	}
	if p.MaxConcurrentRequests != nil && (*p.MaxConcurrentRequests < 1 || *p.MaxConcurrentRequests > maxCapacity) {
		return fmt.Errorf("invalid generation capacity: %w", ErrInvalidArgument)
	}
	if p.AgentModelMode != "" || p.ReasoningEffort != "" {
		if p.AgentModelMode != "custom" || p.Mode != "agent_bridge" || p.BridgeKind == "antigravity" ||
			(p.ReasoningEffort != "" && !generationIdentifier.MatchString(p.ReasoningEffort)) {
			return fmt.Errorf("invalid extraction model selection: %w", ErrInvalidArgument)
		}
	}
	switch p.Mode {
	case "agent_bridge":
		return validateBridgeProfile(p)
	case "provider":
		return validateProviderProfile(p)
	case "local":
		if p.Provider != "ollama" {
			return fmt.Errorf("unsupported local provider: %w", ErrInvalidArgument)
		}
		return validateProviderProfile(p)
	case "in_session":
		if p.Provider != "" {
			return validateProviderProfile(p)
		}
		if p.Endpoint != "" || p.BridgeKind != "" || p.BridgeProvider != "" ||
			p.CredentialRef != "" || p.CredentialVersion != "" || p.Temperature != nil ||
			p.MaxOutputTokens != nil || p.MaxConcurrentRequests != nil {
			return fmt.Errorf("invalid host reflection fields: %w", ErrInvalidArgument)
		}
		return nil
	default:
		return fmt.Errorf("unsupported generation mode: %w", ErrInvalidArgument)
	}
}

func validateBridgeProfile(p GenerationProfile) error {
	if p.Provider != "" || p.Endpoint != "" || p.CredentialRef != "" || p.CredentialVersion != "" || p.Temperature != nil || p.MaxOutputTokens != nil {
		return fmt.Errorf("invalid fields for agent bridge: %w", ErrInvalidArgument)
	}
	switch p.BridgeKind {
	case "pi":
		if p.BridgeProvider == "deepseek" || p.BridgeProvider == "ollama" {
			return nil
		}
	case "codex", "traex", "antigravity":
		if p.BridgeProvider == "" {
			return nil
		}
	}
	return fmt.Errorf("unsupported generation bridge: %w", ErrInvalidArgument)
}

func validateProviderProfile(p GenerationProfile) error {
	if p.BridgeKind != "" || p.BridgeProvider != "" {
		return fmt.Errorf("invalid fields for generation provider: %w", ErrInvalidArgument)
	}
	switch p.Provider {
	case "openai", "anthropic", "gemini", "custom", "ollama":
	default:
		return fmt.Errorf("unsupported generation provider: %w", ErrInvalidArgument)
	}
	endpoint, err := url.Parse(p.Endpoint)
	if err != nil {
		return fmt.Errorf("invalid generation endpoint: %w", ErrInvalidArgument)
	}
	host := strings.ToLower(endpoint.Hostname())
	local := host == "127.0.0.1" || host == "::1" || host == "localhost"
	if host == "" || endpoint.User != nil || strings.ContainsAny(p.Endpoint, "?#") ||
		(endpoint.Scheme != "https" && !(endpoint.Scheme == "http" && local)) {
		return fmt.Errorf("invalid generation endpoint: %w", ErrInvalidArgument)
	}
	if port := endpoint.Port(); port != "" {
		if _, err := strconv.ParseUint(port, 10, 16); err != nil {
			return fmt.Errorf("invalid generation port: %w", ErrInvalidArgument)
		}
	}
	if p.Provider == "ollama" {
		if !local || (endpoint.EscapedPath() != "" && endpoint.EscapedPath() != "/") || p.CredentialRef != "" || p.CredentialVersion != "" {
			return fmt.Errorf("invalid local Ollama profile: %w", ErrInvalidArgument)
		}
		return nil
	}
	if !generationIdentifier.MatchString(p.CredentialRef) || !generationIdentifier.MatchString(p.CredentialVersion) {
		return fmt.Errorf("private generation credential reference and version required: %w", ErrInvalidArgument)
	}
	return nil
}

func checkGenerationCredential(path string, p GenerationProfile) error {
	if p.CredentialRef == "" {
		return nil
	}
	dir := filepath.Join(filepath.Dir(strings.TrimSpace(path)), "generation-credentials")
	info, err := os.Lstat(dir)
	if err != nil || !info.IsDir() {
		return fmt.Errorf("generation credential directory unavailable: %w", ErrForbidden)
	}
	info, err = os.Lstat(filepath.Join(dir, p.CredentialRef+"-"+p.CredentialVersion))
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm() != 0o600 || info.Size() == 0 {
		return fmt.Errorf("generation credential requires an existing private file: %w", ErrForbidden)
	}
	return nil
}

func scanGenerationProfile(row scanner) (GenerationProfile, error) {
	var p GenerationProfile
	err := row.Scan(&p.ProfileID, &p.Revision, &p.Digest, &p.Mode, &p.Provider, &p.BridgeKind, &p.BridgeProvider, &p.Model,
		&p.Endpoint, &p.CredentialRef, &p.CredentialVersion, &p.Temperature, &p.MaxOutputTokens, &p.MaxConcurrentRequests, &p.Removed, &p.CreatedAt, &p.AgentModelMode, &p.ReasoningEffort)
	return p, rowError(err)
}

func (s *Store) PutGenerationProfile(ctx context.Context, p GenerationProfile) (GenerationProfile, error) {
	return s.SaveGenerationProfile(ctx, p, "")
}

func scanGenerationValidation(row scanner) (GenerationValidation, error) {
	var v GenerationValidation
	err := row.Scan(&v.OperationID, &v.ProfileID, &v.ProfileRevision, &v.Digest, &v.RegisteredRevision,
		&v.Status, &v.PlainPassed, &v.SchemaPassed, &v.QualityPassed, &v.StructuredMode, &v.ErrorCode,
		&v.PayloadJSON, &v.UpdatedAt)
	return v, rowError(err)
}

// HasOperationID reports whether an operation has an identity usable for lookup or recovery.
func HasOperationID(value string) bool {
	return strings.TrimSpace(value) != ""
}

func validateGenerationPayload(payload string) error {
	payload = defaultText(payload, "{}")
	if !json.Valid([]byte(payload)) {
		return fmt.Errorf("invalid generation receipt JSON: %w", ErrInvalidArgument)
	}
	decoder := json.NewDecoder(strings.NewReader(payload))
	decoder.UseNumber()
	if err := scanGenerationJSON(decoder); err != nil {
		return fmt.Errorf("validate generation receipt: %w", err)
	}
	return nil
}

var generationSecretFieldNormalizer = strings.NewReplacer("_", "", "-", "")

func scanGenerationJSON(decoder *json.Decoder) error {
	token, err := decoder.Token()
	if err != nil || (token != json.Delim('{') && token != json.Delim('[')) {
		return err
	}
	for decoder.More() {
		if token == json.Delim('{') {
			key, err := decoder.Token()
			if err != nil {
				return err
			}
			field := generationSecretFieldNormalizer.Replace(strings.ToLower(key.(string)))
			switch {
			case strings.HasSuffix(field, "apikey"), field == "authorization", field == "accesstoken", field == "sourcecredentials":
				return ErrForbidden
			}
		}
		if err := scanGenerationJSON(decoder); err != nil {
			return err
		}
	}
	_, err = decoder.Token()
	return err
}

func scanGenerationHandoff(row scanner) (GenerationHandoff, error) {
	var p GenerationHandoff
	err := row.Scan(&p.OperationID, &p.ProfileID, &p.ProfileRevision, &p.Digest, &p.PreviousProfileID, &p.PreviousRevision, &p.Status,
		&p.Reason, &p.StartedAt, &p.EndedAt, &p.ActiveCommitted, &p.CancelledSessions, &p.PendingSessions, &p.UnconfirmedSessions,
		&p.PayloadJSON, &p.RuntimePayloadJSON)
	return p, rowError(err)
}

func prepareGenerationProfile(path string, p GenerationProfile) (GenerationProfile, error) {
	if !generationIdentifier.MatchString(p.ProfileID) || p.Revision < 0 {
		return GenerationProfile{}, fmt.Errorf("invalid generation profile identity: %w", ErrInvalidArgument)
	}
	if err := ValidateGenerationProfile(p); err != nil {
		return GenerationProfile{}, err
	}
	if err := checkGenerationCredential(path, p); err != nil {
		return GenerationProfile{}, err
	}
	if p.Digest == "" {
		config := p
		config.ProfileID, config.Revision, config.Removed, config.CreatedAt = "", 0, false, ""
		encoded, err := json.Marshal(config)
		if err != nil {
			return GenerationProfile{}, err
		}
		sum := sha256.Sum256(encoded)
		p.Digest = hex.EncodeToString(sum[:])
	}
	p.CreatedAt = defaultText(p.CreatedAt, NowUTCMicro())
	return p, nil
}

type GenerationProfile struct {
	ProfileID             string   `json:"profile_id,omitempty"`
	Revision              int      `json:"revision,omitempty"`
	Digest                string   `json:"digest,omitempty"`
	Mode                  string   `json:"mode"`
	Provider              string   `json:"provider,omitempty"`
	BridgeKind            string   `json:"bridge_kind,omitempty"`
	BridgeProvider        string   `json:"bridge_provider,omitempty"`
	Model                 string   `json:"model"`
	AgentModelMode        string   `json:"agent_model_mode,omitempty"`
	ReasoningEffort       string   `json:"reasoning_effort,omitempty"`
	Endpoint              string   `json:"endpoint,omitempty"`
	CredentialRef         string   `json:"credential_ref,omitempty"`
	CredentialVersion     string   `json:"credential_version,omitempty"`
	Temperature           *float64 `json:"temperature,omitempty"`
	MaxOutputTokens       *int     `json:"max_output_tokens,omitempty"`
	MaxConcurrentRequests *int     `json:"max_concurrent_requests,omitempty"`
	Removed               bool     `json:"removed,omitempty"`
	CreatedAt             string   `json:"created_at,omitempty"`
}

type GenerationValidation struct {
	OperationID, ProfileID                            string
	ProfileRevision                                   int
	Digest                                            string
	RegisteredRevision                                int
	Status                                            string
	PlainPassed, SchemaPassed, QualityPassed          bool
	StructuredMode, ErrorCode, PayloadJSON, UpdatedAt string
}

type GenerationState struct {
	SchemaVersion, Revision                                                                    int
	ActiveProfileID                                                                            string
	ActiveRevision                                                                             int
	NextProfileID                                                                              string
	NextRevision                                                                               int
	StartupError, ConnectedAgentSelectionsJSON, OperationsJSON, RemovedProfilesJSON, UpdatedAt string
}
