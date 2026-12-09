package agents

import (
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"unicode/utf8"

	_ "modernc.org/sqlite"
)

const ExplicitModelSource = "explicit"

type ModelDefaults struct {
	Model               string `json:"model"`
	Provider            string `json:"provider"`
	Source              string `json:"source"`
	SessionID           string `json:"session_id,omitempty"`
	ReasoningEffort     string `json:"reasoning_effort,omitempty"`
	ServiceTier         string `json:"service_tier,omitempty"`
	ThinkingLevel       string `json:"thinking_level,omitempty"`
	ConfigurationSource string `json:"configuration_source,omitempty"`
}
type ModelDefaultsOptions struct{ Environ func(string) string }
type SessionModel struct {
	Model, Provider, SessionID, ReasoningEffort, ServiceTier string
	fields                                                   map[string]string
}

type AgentError struct {
	Code   string
	Status int
}

func (e *AgentError) Error() string { return e.Code }
func agentError(code string) error  { return &AgentError{Code: code, Status: 409} }

func firstEnv(env func(string) string, names []string) string {
	if env == nil {
		env = os.Getenv
	}
	for _, name := range names {
		if value := env(name); value != "" {
			return value
		}
	}
	return ""
}

func CurrentSessionModel(kind, home string, environ func(string) string) (*SessionModel, error) {
	def := hostDefinitions[kind]
	if def == nil || len(def.model.sessionEnv) == 0 {
		return nil, nil
	}
	if def.model.sessionDir != "" {
		home = filepath.Join(home, def.model.sessionDir)
	}
	identity := firstEnv(environ, def.model.sessionEnv)
	if identity == "" || utf8.RuneCountInString(identity) > 128 {
		return nil, nil
	}
	list, err := os.ReadDir(home)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, agentError("agent_session_state_unavailable")
	}
	for _, entry := range slices.Backward(list) {
		name := entry.Name()
		if _, ok := stateDBVersion(name); !ok {
			continue
		}
		session, err := lookupSession(filepath.Join(home, name), identity)
		if err != nil {
			return nil, agentError("agent_session_state_unavailable")
		}
		if session == nil {
			continue
		}
		if session.Model == "" {
			return nil, agentError("agent_session_model_unavailable")
		}
		return session, nil
	}
	return nil, nil
}

func sqliteSessionPath(path string) (string, bool, error) {
	f, _, err := openRegular(path)
	if err != nil {
		return "", false, err
	}
	defer f.Close()
	var header [20]byte
	if _, err := io.ReadFull(f, header[:]); err != nil {
		return "", false, err
	}
	if string(header[:16]) != "SQLite format 3\x00" {
		return "", false, errors.New("invalid database header")
	}
	var snapshot bool
	if header[18] == 2 || header[19] == 2 {
		present, err := hasSessionSidecars(path)
		if err != nil {
			return "", false, err
		}
		snapshot = !present
	}
	path, err = filepath.Abs(path)
	return CleanSystemPath(path), snapshot, err
}

func hasSessionSidecars(path string) (bool, error) {
	present := false
	for _, suffix := range []string{"-wal", "-shm"} {
		sidecar, _, err := openRegular(path + suffix)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return false, err
		}
		if err := sidecar.Close(); err != nil {
			return false, err
		}
		present = true
	}
	return present, nil
}

func lookupSession(path, identity string) (*SessionModel, error) {
	return ReadHostSessionDB(path, func(db *sql.DB) (*SessionModel, error) {
		columns, err := sessionColumns(db)
		if err != nil || !slices.Contains(columns, "id") {
			return nil, err
		}
		var fields []string
		for _, field := range []string{"model", "model_provider", "reasoning_effort", "service_tier"} {
			if slices.Contains(columns, field) {
				fields = append(fields, field)
			}
		}
		selected := strings.Join(append([]string{"id"}, fields...), ",")
		cells := make([]sql.NullString, len(fields)+1)
		args := make([]any, len(cells))
		for i := range cells {
			args[i] = &cells[i]
		}
		err = db.QueryRow("SELECT "+selected+" FROM threads WHERE id = ? COLLATE BINARY LIMIT 1", identity).Scan(args...)
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		if err != nil {
			return nil, err
		}
		values := map[string]string{}
		for i, name := range fields {
			if cells[i+1].Valid {
				if name == "reasoning_effort" {
					name = "model_reasoning_effort"
				}
				values[name] = cells[i+1].String
			}
		}
		return &SessionModel{Model: values["model"], Provider: values["model_provider"], SessionID: identity,
			ReasoningEffort: values["model_reasoning_effort"], ServiceTier: values["service_tier"], fields: values}, nil
	})
}

func sessionColumns(db *sql.DB) ([]string, error) {
	rows, err := db.Query("PRAGMA table_info(threads)")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var columns []string
	for rows.Next() {
		var name string
		var cid, typ, notNull, defaultValue, primary any
		if err := rows.Scan(&cid, &name, &typ, &notNull, &defaultValue, &primary); err != nil {
			return nil, err
		}
		columns = append(columns, name)
	}
	return columns, rows.Err()
}

func ReadModelDefaults(kind, home string, opts ModelDefaultsOptions) (ModelDefaults, error) {
	invalid := agentError("agent_default_model_unavailable")
	def := hostDefinitions[kind]
	if def == nil || def.model.config == "" {
		return ModelDefaults{}, agentError("unsupported_generation_bridge")
	}
	spec := def.model
	out := ModelDefaults{Source: "agent_config", Provider: spec.provider}
	toml := len(spec.sessionEnv) > 0
	path := filepath.Join(home, spec.config)
	if kind == HostAntigravity {
		path = agySettings(home)
	}
	doc, err := readConfig(path, configLimit, configParser(path, jsonConfig[map[string]any]))
	if err != nil || doc == nil {
		return ModelDefaults{}, invalid
	}
	if toml {
		if value := doc["profile"]; value != nil && value != "" {
			profile, ok := value.(string)
			profiles := object(doc["profiles"])
			selected := object(profiles[profile])
			if !ok || selected == nil {
				return ModelDefaults{}, invalid
			}
			maps.Copy(doc, selected)
		}
		session, err := CurrentSessionModel(kind, home, opts.Environ)
		if err != nil {
			return ModelDefaults{}, err
		}
		if session != nil {
			for key, value := range session.fields {
				doc[key] = value
			}
			out.Source, out.SessionID = "agent_session", session.SessionID
		}
		if provider := doc["model_provider"]; provider != nil && provider != "" && provider != out.Provider {
			return ModelDefaults{}, agentError("agent_default_provider_unsupported")
		}
		if out.ReasoningEffort, err = optionalScalar(doc, "model_reasoning_effort"); err != nil {
			return ModelDefaults{}, err
		}
		if out.ServiceTier, err = optionalScalar(doc, "service_tier"); err != nil {
			return ModelDefaults{}, err
		}
	} else if kind == HostPi {
		out.Provider, _ = doc["defaultProvider"].(string)
		if out.Provider != "deepseek" && out.Provider != "ollama" {
			return ModelDefaults{}, agentError("pi_provider_schema_unsupported")
		}
		if out.ThinkingLevel, err = optionalScalar(doc, "defaultThinkingLevel"); err != nil {
			return ModelDefaults{}, err
		}
	} else {
		out.ConfigurationSource = "agy_cli_settings"
	}
	if out.Model, _ = doc[spec.modelKey].(string); !validScalar(out.Model, 200) {
		return ModelDefaults{}, invalid
	}
	if kind == HostAntigravity {
		_, out.ReasoningEffort = SplitAntigravityModelEffort(out.Model)
	}
	return out, nil
}

var antigravityEffortOrder = map[string]int{
	"none":    0,
	"minimal": 1,
	"low":     2,
	"medium":  3,
	"high":    4,
	"xhigh":   5,
	"max":     6,
}

// NormalizeAntigravityEffort returns the canonical lowercase reasoning effort
// supported by Antigravity CLI, or "" if the value is not a recognized tier.
func NormalizeAntigravityEffort(raw string) string {
	effort := strings.ToLower(strings.TrimSpace(raw))
	if _, ok := antigravityEffortOrder[effort]; ok {
		return effort
	}
	return ""
}

// AntigravityEffortRank returns the canonical sort order for an Antigravity
// reasoning effort tier (none < minimal < low < medium < high < xhigh < max).
func AntigravityEffortRank(effort string) (int, bool) {
	rank, ok := antigravityEffortOrder[strings.ToLower(strings.TrimSpace(effort))]
	return rank, ok
}

// SplitAntigravityLabelEffort extracts a trailing "(<Effort>)" suffix from an
// Antigravity model display label (e.g. "Gemini 4 Neon (XHigh)" -> "Gemini 4 Neon", "xhigh").
func SplitAntigravityLabelEffort(raw string) (base, effort string) {
	trimmed := strings.TrimSpace(raw)
	if !strings.HasSuffix(trimmed, ")") {
		return trimmed, ""
	}
	open := strings.LastIndex(trimmed, "(")
	if open <= 0 {
		return trimmed, ""
	}
	candidate := NormalizeAntigravityEffort(trimmed[open+1 : len(trimmed)-1])
	if candidate == "" {
		return trimmed, ""
	}
	base = strings.TrimSpace(trimmed[:open])
	if base == "" {
		return trimmed, ""
	}
	return base, candidate
}

// SplitAntigravityIDEffort extracts a trailing "-<effort>" suffix from an
// Antigravity model identifier (e.g. "gemini-4-neon-xhigh" -> "gemini-4-neon", "xhigh").
func SplitAntigravityIDEffort(raw string) (base, effort string) {
	trimmed := strings.TrimSpace(raw)
	dash := strings.LastIndex(trimmed, "-")
	if dash <= 0 || dash == len(trimmed)-1 {
		return trimmed, ""
	}
	candidate := NormalizeAntigravityEffort(trimmed[dash+1:])
	if candidate == "" {
		return trimmed, ""
	}
	base = strings.TrimSpace(trimmed[:dash])
	if base == "" {
		return trimmed, ""
	}
	return base, candidate
}

// SplitAntigravityModelEffort extracts a trailing "(<Effort>)" or "-<effort>"
// tier from an Antigravity model identifier or display label.
func SplitAntigravityModelEffort(raw string) (base, effort string) {
	if base, effort := SplitAntigravityLabelEffort(raw); effort != "" {
		return base, effort
	}
	return SplitAntigravityIDEffort(raw)
}

func optionalScalar(doc map[string]any, key string) (string, error) {
	if doc[key] == nil {
		return "", nil
	}
	value, ok := doc[key].(string)
	if !ok || !validScalar(value, 32) {
		return "", agentError("agent_default_model_unavailable")
	}
	return value, nil
}

func validScalar(value string, limit int) bool {
	return utf8.ValidString(value) && strings.TrimSpace(value) != "" && utf8.RuneCountInString(value) <= limit &&
		strings.IndexFunc(value, func(r rune) bool { return r < 32 }) < 0
}

func agySettings(home string) string {
	return filepath.Join(filepath.Dir(home), hostDefinitions[HostAntigravity].model.config)
}

type BridgeRuntimeInfo struct{ Kind, Executable, LauncherDir, Home, AuthHome, AuthFile string }

func CheckBridgeRuntime(kind, executable, home string, opts ModelDefaultsOptions) (BridgeRuntimeInfo, error) {
	invalid := agentError("generation_bridge_authentication_required")
	if !filepath.IsAbs(home) || !filepath.IsAbs(executable) {
		return BridgeRuntimeInfo{}, invalid
	}
	launcherDir := filepath.Dir(filepath.Clean(executable))
	if resolvedDir, err := filepath.EvalSymlinks(launcherDir); err == nil && filepath.IsAbs(resolvedDir) {
		launcherDir = resolvedDir
	}
	executable, err := filepath.EvalSymlinks(executable)
	if err != nil || !isHostExecutable(executable) {
		return BridgeRuntimeInfo{}, invalid
	}
	home, err = filepath.EvalSymlinks(home)
	if err != nil {
		return BridgeRuntimeInfo{}, invalid
	}
	if !isDirectory(home) {
		return BridgeRuntimeInfo{}, invalid
	}
	result := BridgeRuntimeInfo{Kind: kind, Executable: executable, LauncherDir: launcherDir, Home: home, AuthHome: home}
	def := hostDefinitions[kind]
	if def == nil || def.model.config == "" {
		return BridgeRuntimeInfo{}, agentError("unsupported_generation_bridge")
	}
	if def.model.authFile == "" {
		_, err := ReadModelDefaults(kind, home, opts)
		return result, err
	}
	result.AuthFile = filepath.Join(home, def.model.authFile)
	f, info, err := openRegular(result.AuthFile)
	if err != nil {
		return BridgeRuntimeInfo{}, invalid
	}
	defer f.Close()
	if info.Mode().Perm()&0o077 != 0 {
		return BridgeRuntimeInfo{}, invalid
	}
	return result, nil
}

type executableIdentity struct {
	Device, Inode uint64
	Size          int64
	MtimeNS       int64
}

func executableStat(path string) (executableIdentity, error) {
	info, err := os.Stat(path)
	if err != nil {
		return executableIdentity{}, err
	}
	id, ok := unixFileIdentity(info)
	if !ok {
		return executableIdentity{}, errors.New("executable metadata unavailable")
	}
	return executableIdentity{id[0], id[1], info.Size(), info.ModTime().UnixNano()}, nil
}

func BridgeRuntimeFingerprint(kind, executable, home string, extensionBytes []byte, opts ModelDefaultsOptions) (string, error) {
	selected, err := CheckBridgeRuntime(kind, executable, home, opts)
	if err != nil {
		return "", err
	}
	stat, err := executableStat(selected.Executable)
	if err != nil {
		return "", agentError("generation_bridge_authentication_required")
	}
	value := map[string]any{"kind": kind, "executable": selected.Executable, "home": selected.Home, "file": stat}
	switch kind {
	case HostPi:
		data, err := ReadPiModels(selected.Home)
		if err != nil {
			return "", err
		}
		value["models_sha256"], value["extension_sha256"] = SHA256Hex(data), SHA256Hex(extensionBytes)
	case HostAntigravity:
		data, err := SafeReadFile(agySettings(selected.Home), configLimit)
		if err != nil {
			return "", agentError("agent_default_model_unavailable")
		}
		value["settings_sha256"] = SHA256Hex(data)
	}
	raw, err := json.Marshal(value)
	if err != nil {
		return "", err
	}
	return SHA256Hex(raw), nil
}

func ReadPiModels(home string) ([]byte, error) {
	raw, err := SafeReadFile(filepath.Join(home, "models.json"), configLimit)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	var doc map[string]any
	if err != nil || json.Unmarshal(raw, &doc) != nil || doc == nil {
		return nil, agentError("pi_provider_configuration_invalid")
	}
	if commandCredential(doc) {
		return nil, agentError("pi_command_credential_unsupported")
	}
	return raw, nil
}

func commandCredential(value any) bool {
	switch v := value.(type) {
	case string:
		return strings.HasPrefix(v, "!")
	case []any:
		for _, item := range v {
			if commandCredential(item) {
				return true
			}
		}
	case map[string]any:
		for key, item := range v {
			if strings.HasPrefix(key, "!") || commandCredential(item) {
				return true
			}
		}
	}
	return false
}
