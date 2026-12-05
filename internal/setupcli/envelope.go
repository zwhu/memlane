package setupcli

import (
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"

	"github.com/zwhu/memlane/internal/bootstrap"
	"github.com/zwhu/memlane/internal/controlplane"
	"github.com/zwhu/memlane/internal/supervisor"
	"github.com/zwhu/memlane/kit/agents"
)

const (
	ExitOK               = 0
	ExitActionRequired   = 10
	ExitHumanRequired    = 11
	ExitInProgressOrBusy = 20
	ExitPreflightBlocked = 30
	ExitNeedsReview      = 40
	ExitFatal            = 50
	ExitInvalidArguments = 64
)

var statuses = map[int]string{
	ExitOK: "ok", ExitActionRequired: "action_required", ExitHumanRequired: "human_required",
	ExitInProgressOrBusy: "in_progress_or_busy", ExitPreflightBlocked: "preflight_blocked",
	ExitNeedsReview: "needs_review", ExitFatal: "fatal", ExitInvalidArguments: "invalid_arguments",
}

var exitOrder = []int{
	ExitOK, ExitHumanRequired, ExitActionRequired, ExitPreflightBlocked,
	ExitInProgressOrBusy, ExitNeedsReview, ExitFatal, ExitInvalidArguments,
}

type Envelope struct {
	SchemaVersion int                `json:"schema_version"`
	Command       string             `json:"command"`
	Mode          string             `json:"mode"`
	OK            bool               `json:"ok"`
	Status        string             `json:"status"`
	ExitCode      int                `json:"exit_code"`
	OperationID   string             `json:"operation_id"`
	RetryAfterMS  int                `json:"retry_after_ms"`
	App           AppSummary         `json:"app"`
	Blockers      []Blocker          `json:"blockers"`
	NextActions   []NextAction       `json:"next_actions"`
	HumanSteps    []string           `json:"human_steps"`
	Capabilities  *CommandManifest   `json:"capabilities"`
	AgentGuidance string             `json:"agent_guidance"`
	Environment   environmentSummary `json:"environment"`
	Components    componentSummary   `json:"components"`
	Daemon        daemonSummary      `json:"daemon"`
	Connections   connectionSummary  `json:"connections"`
	Generation    generationSummary  `json:"generation"`
	Artifacts     artifacts          `json:"artifacts"`
}

type AppSummary struct {
	Version            string `json:"version"`
	Executable         string `json:"executable"`
	BundledRuntimeHash string `json:"bundled_runtime_hash"`
	Platform           string `json:"platform"`
}

type Blocker struct {
	Code   string `json:"code"`
	Status string `json:"status"`
}

type NextAction struct {
	Args     []string `json:"args"`
	Requires string   `json:"requires"`
}

type CommandManifest struct {
	SchemaVersion int                 `json:"schema_version"`
	Commands      map[string][]string `json:"commands"`
	RepairTargets []string            `json:"repair_targets"`
	ExitCodes     map[int]string      `json:"exit_codes"`
}

type environmentSummary struct {
	ConfigPath    string `json:"config_path"`
	ComponentRoot string `json:"component_root"`
	StoreMode     string `json:"store_mode"`

	SelectedAgents []string `json:"selected_agents"`
	DiskFreeBytes  uint64   `json:"disk_free_bytes"`
	DiskMinBytes   uint64   `json:"disk_min_bytes"`
}

type componentSummary struct {
	Complete   bool   `json:"complete"`
	PlanDigest string `json:"plan_digest"`

	Items []componentItem `json:"items"`
}

type componentItem struct {
	ID             string `json:"id"`
	Status         string `json:"status"`
	Reason         string `json:"reason"`
	DownloadBytes  int64  `json:"download_bytes"`
	InstalledBytes int64  `json:"installed_bytes"`
}

type daemonSummary struct {
	State                string            `json:"state"`
	OwnerLocked          bool              `json:"owner_locked"`
	OwnerFingerprint     string            `json:"owner_fingerprint"`
	RunningRuntimeHash   string            `json:"running_runtime_hash"`
	StaleVersionDetected bool              `json:"stale_version_detected"`
	GraphAssetsStale     bool              `json:"graph_assets_stale"`
	DeveloperCheckout    bool              `json:"developer_checkout"`
	Endpoints            map[string]string `json:"endpoints"`
}

type connectionSummary struct {
	Revision int64         `json:"revision"`
	Hosts    []hostSummary `json:"hosts"`
}

type hostSummary struct {
	ID                 string `json:"instance_id,omitempty"`
	Kind               string `json:"kind"`
	Status             string `json:"status,omitempty"`
	Detected           bool   `json:"detected"`
	NeedsHookRepair    bool   `json:"needs_hook_repair"`
	NeedsHookTrust     bool   `json:"needs_hook_trust,omitempty"`
	UntrustedHookCount int    `json:"untrusted_hook_count,omitempty"`
	ModifiedHookCount  int    `json:"modified_hook_count,omitempty"`
	DisabledHookCount  int    `json:"disabled_hook_count,omitempty"`
}

type generationSummary struct {
	BridgeOptions             []generationChoice                   `json:"bridge_options,omitempty"`
	SavedProfiles             []generationChoice                   `json:"saved_profiles,omitempty"`
	DetectedUnconfiguredCLIs  []string                             `json:"detected_unconfigured_clis,omitempty"`
	InitializationComplete    bool                                 `json:"initialization_complete"`
	Deferred                  bool                                 `json:"deferred"`
	Active                    *generationReference                 `json:"active"`
	AvailableBridges          []string                             `json:"available_bridges"`
	MissingProcessingCLIHint  string                               `json:"missing_processing_cli_hint"`
	RecommendedProcessingCLIs []bootstrap.RecommendedProcessingCLI `json:"recommended_processing_clis"`
}

type generationReference struct {
	ID       string `json:"id,omitempty"`
	Revision int64  `json:"revision"`
}

type artifacts struct {
	PlanDigest       string             `json:"plan_digest"`
	ReviewedSHA      string             `json:"reviewed_sha"`
	OwnerFingerprint string             `json:"owner_fingerprint"`
	OperationID      string             `json:"operation_id"`
	LogTail          []string           `json:"log_tail,omitempty"`
	HookRepair       *hookRepairSummary `json:"hook_repair,omitempty"`
}

type hookRepairSummary struct {
	NeedsHookRepair           bool `json:"needs_hook_repair"`
	Repairable                bool `json:"repairable"`
	Repaired                  bool `json:"repaired"`
	PreservedThirdPartyGroups int  `json:"preserved_third_party_groups"`
}

func newEnvelope(command, mode string) Envelope {
	return Envelope{
		SchemaVersion: 1, Command: command, Mode: mode, AgentGuidance: agentGuidance,
		Blockers: []Blocker{}, NextActions: []NextAction{}, HumanSteps: []string{},
		Environment: environmentSummary{StoreMode: "uninitialized", DiskMinBytes: diskMinimum, SelectedAgents: []string{}},
		Components:  componentSummary{Items: []componentItem{}},
		Daemon:      daemonSummary{State: "unknown", Endpoints: map[string]string{}},
		Connections: connectionSummary{Hosts: []hostSummary{}},
		Generation:  generationSummary{AvailableBridges: []string{}, RecommendedProcessingCLIs: []bootstrap.RecommendedProcessingCLI{}},
	}
}

func (e *Envelope) reject(blocked bool, code int, reason string) bool {
	if blocked {
		e.Block(code, reason)
	}
	return blocked
}

func (s *session) matchReviewedSHA(expected string) bool {
	return !s.reject(s.get("reviewed-sha") != expected, ExitPreflightBlocked, "reviewed_sha_mismatch")
}

var secretFlag = regexp.MustCompile(`(?s)^(?:api-key|apikey|token|bearer|secret|password|passwd|credential|private-key|.*-(?:api-key|token|secret|password))$`)

func SecretGuard(args []string, environ func(string) string) bool {
	for _, arg := range args {
		if !strings.HasPrefix(arg, "-") {
			continue
		}
		name, _, _ := strings.Cut(strings.TrimLeft(arg, "-"), "=")
		name = strings.ReplaceAll(strings.ToLower(name), "_", "-")
		if secretFlag.MatchString(name) {
			return true
		}
	}
	if environ == nil {
		environ = os.Getenv
	}
	for _, name := range []string{"MEMLANE_API_KEY", "MEMLANE_LLM_API_KEY", "MEMLANE_TOKEN", "MEMLANE_OWNER_TOKEN", "MEMLANE_MANAGEMENT_TOKEN", "MEMLANE_SECRET", "MEMLANE_PASSWORD"} {
		if environ(name) != "" {
			return true
		}
	}
	return false
}

var (
	localPath   = regexp.MustCompile(`(?i)(?:^|[\s"'=:/])\.local(?:/[^\s"'<>:,;)]*)?`)
	privateText = regexp.MustCompile(`(?i)owner\.token|management\.token|service-environment\.json|x-api-key|owner_token|hooks\.json`)
)

func SanitizeString(s, home string, extraSecrets ...string) string {
	for _, secret := range extraSecrets {
		if secret != "" {
			s = strings.ReplaceAll(s, secret, "[redacted]")
		}
	}
	if home != "" && home != string(filepath.Separator) {
		if s == home {
			return "~"
		}
		s = strings.ReplaceAll(s, home+string(filepath.Separator), "~/")
	}
	if privateText.MatchString(s) {
		return "[redacted-private-content]"
	}
	s = localPath.ReplaceAllString(s, "[redacted-local-path]")
	return controlplane.RedactSecretText(supervisor.RedactLogLine(bootstrap.RedactInstallerText(s)))
}

func SanitizeLogLine(line, home string, extraSecrets ...string) string {
	safe := strings.TrimSpace(SanitizeString(line, home, extraSecrets...))
	if safe == "" || slices.Contains(installerLogLines, safe) {
		return safe
	}
	return "[redacted-log-line]"
}

var (
	instanceID     = regexp.MustCompile(`^[a-z][a-z0-9_-]{0,63}$`)
	hexHash        = regexp.MustCompile(`^[a-fA-F0-9]+$`)
	versionPattern = regexp.MustCompile(`^[0-9]+\.[0-9]+(?:\.[0-9]+)?(?:-[A-Za-z0-9.-]{1,60})?(?:\+[A-Za-z0-9.-]{1,60})?$`)
)

func SafeHash(value string, short bool) string {
	length := 64
	if short {
		length = 16
	}
	return matchingValue(value, len(value) == length && hexHash.MatchString(value))
}

func SafeInstanceID(value string) string {
	return matchingValue(value, instanceID.MatchString(value))
}

func Known(value string, values ...string) string {
	return matchingValue(value, slices.Contains(values, value))
}

func matchingValue(value string, matches bool) string {
	if matches {
		return value
	}
	return ""
}

func ValidVersion(value string) bool {
	return versionPattern.MatchString(value)
}

var errUnsafePath = errors.New("unsafe path")

func ResolveSafePath(path string) (string, error) {
	if !filepath.IsAbs(path) || strings.ContainsRune(path, 0) {
		return "", errUnsafePath
	}
	root := string(filepath.Separator)
	current := root
	for part := range strings.SplitSeq(path, root) {
		switch part {
		case "", ".":
			continue
		case "..":
			return "", errUnsafePath
		}
		first := current == root
		current = filepath.Join(current, part)
		info, err := os.Lstat(current)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return "", err
		}
		if info.Mode()&os.ModeSymlink == 0 {
			continue
		}
		if runtime.GOOS != "darwin" || !first || (current != "/tmp" && current != "/var") {
			return "", errUnsafePath
		}
		resolved, err := filepath.EvalSymlinks(current)
		if err != nil || resolved != "/private"+current {
			return "", errUnsafePath
		}
		current = resolved
	}
	return current, nil
}

func ReadBoundedJSON(path string, dst any) error {
	path, err := ResolveSafePath(path)
	if err != nil {
		return err
	}
	raw, err := agents.SafeReadFile(path, 2<<20)
	if err != nil {
		return err
	}
	return json.Unmarshal(raw, dst)
}

var installerLogLines = []string{"starting", "ready", "stopped", "Owned service groups exited; daily store released."}

const agentGuidance = "Run doctor first. Confirm changes with the user. Preserve existing hooks and memory."

func (e *Envelope) Block(code int, reason string) {
	e.Blockers = append(e.Blockers, Blocker{reason, statuses[code]})
	if slices.Index(exitOrder, code) > slices.Index(exitOrder, e.ExitCode) {
		e.ExitCode = code
	}
}

func (e *Envelope) Busy(reason string) {
	e.Block(ExitInProgressOrBusy, reason)
	e.RetryAfterMS = 10000
}

func EncodeJSON(w io.Writer, value any) error {
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	return enc.Encode(value)
}

func CheckPath(path string) error {
	_, err := ResolveSafePath(path)
	return err
}

var operationIDPattern = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_-]{0,63}$`)

func SafeOperationID(value string) string {
	return matchingValue(value, operationIDPattern.MatchString(value) && SanitizeString(value, "") == value)
}
