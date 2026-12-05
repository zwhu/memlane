package settings

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/zwhu/memlane/app/api"
	"github.com/zwhu/memlane/internal/bootstrap"
	"github.com/zwhu/memlane/internal/controlplane"
)

const ReadingContract = api.ReadingContract

type (
	OfficialHTTPError    = api.OfficialHTTPError
	ControlReceiptError  = api.ReceiptError
	ControlResponseError = api.APIError
)

type Project struct {
	ID      string `json:"id"`
	Name    string `json:"name"`
	Path    string `json:"path"`
	Dataset string `json:"dataset_id"`
}

type Config struct {
	CodexExecutable string `json:"codex_executable"`
	AgentHosts      map[string]struct {
		Executable string `json:"executable"`
	} `json:"agent_hosts"`
	FirstInstall        *bootstrap.FirstInstallation `json:"first_install,omitempty"`
	FirstInstallDefault bool                         `json:"-"`
	ProjectControl      *ProjectControlConfig        `json:"project_control"`
	ClientStateFile     string                       `json:"client_state_file"`
	OfficialData        string                       `json:"official_data"`
	StoreRoot           string                       `json:"store_root,omitempty"`
	ServiceCommit       string                       `json:"service_commit"`
	GraphAssets         string                       `json:"graph_assets"`
	ConfigFile          string                       `json:"-"`
	ServiceURL          string                       `json:"service_url"`
	TokenFile           string                       `json:"token_file"`
	CompletionURL       string                       `json:"completion_url"`
	Model               string                       `json:"model"`
	GenerationMode      string                       `json:"generation_mode"`
	GenerationFile      string                       `json:"generation_file"`
	GenerationSetupOnly bool                         `json:"generation_setup_only"`
	Projects            []Project                    `json:"projects"`
	Common              []Project                    `json:"common_datasets"`
}

func LoadConfig(path string) (Config, error) {
	c := Config{ConfigFile: path}
	b, err := os.ReadFile(path)
	if err != nil {
		return c, err
	}
	if err = json.Unmarshal(b, &c); err != nil {
		return c, err
	}
	if strings.TrimSpace(c.OfficialData) == "" && strings.TrimSpace(c.StoreRoot) != "" {
		c.OfficialData = strings.TrimSpace(c.StoreRoot)
	}
	hasControl := false
	if c.ProjectControl != nil {
		_, err := controlplane.ValidateLoopbackOrigin(c.ProjectControl.URL)
		hasControl = err == nil
	}
	u, uErr := url.Parse(strings.TrimSpace(c.ServiceURL))
	if !hasControl && !(uErr == nil && u.Host != "" && (u.Scheme == "http" || u.Scheme == "https")) {
		return c, fmt.Errorf("project_control.url or service_url required")
	}
	return c, nil
}

type Client struct {
	Config         Config
	HTTP           *http.Client
	PolicyRevision string
}

func (c Client) controlClient() (ProjectControlClient, bool) {
	if c.Config.ProjectControl == nil || strings.TrimSpace(c.Config.ProjectControl.URL) == "" {
		return ProjectControlClient{}, false
	}
	return ProjectControlClient{Config: *c.Config.ProjectControl, HTTP: c.HTTP}, true
}

func newAppAPIClient(control ProjectControlClient) (*api.Client, error) {
	return api.NewClient(api.Config{BaseURL: control.Config.URL, ManagementTokenFile: control.Config.ManagementTokenFile, HTTPClient: control.HTTP})
}

func ReadCredential(path string, minLen int, requirePrivate bool) (string, error) {
	token, err := controlplane.ReadPrivateToken(path, minLen, requirePrivate)
	if err == nil {
		return token, nil
	}
	switch err.Error() {
	case "连接凭据超过大小限制":
		return "", errors.New("credential too large")
	case "连接凭据长度不足":
		return "", errors.New("credential too short")
	default:
		return "", errors.New(ternary(requirePrivate, "private credential unavailable", "credential unavailable"))
	}
}

func (c ProjectControlClient) request(ctx context.Context, method, path string, input, output any) error {
	return c.RequestWithHeaders(ctx, method, path, nil, input, output, 2*1024*1024)
}

func (c ProjectControlClient) RequestWithHeaders(ctx context.Context, method, path string, headers map[string]string, input, output any, maxBytes int64) error {
	origin, err := controlplane.ValidateLoopbackOrigin(c.Config.URL)
	if err != nil {
		return fmt.Errorf("项目管理服务尚未配置")
	}
	key, err := controlplane.ReadPrivateToken(c.Config.ManagementTokenFile, 32, true)
	if err != nil {
		return &ControlResponseError{Status: http.StatusUnauthorized, Code: "control_credential_unavailable", Message: "项目管理连接凭据不可用"}
	}
	client, err := api.NewClient(api.Config{
		BaseURL:         origin,
		ManagementToken: key,
		HTTPClient:      controlplane.NewLoopbackHTTPClient(c.HTTP, 125*time.Second),
	})
	if err != nil {
		return fmt.Errorf("项目管理服务尚未配置")
	}
	return client.RequestWithHeaders(ctx, method, path, headers, input, output, maxBytes)
}

var (
	formatControlConflictMessage = api.FormatControlConflictMessage
	parseControlError            = api.ParseControlError
)

func isControlStatus(err error, status int) bool { return api.IsErrorCode(err, status, "") }

func HTTPStatusCode(err error) (int, bool) {
	var shared *controlplane.ControlError
	if errors.As(err, &shared) {
		return shared.Status, true
	}
	return api.HTTPStatusCode(err)
}

func IsControlAuthDenied(err error) bool { return api.IsAuthDenied(err) }

func IsControlErrorCode(err error, status int, code string) bool {
	var shared *controlplane.ControlError
	return api.IsErrorCode(err, status, code) || (errors.As(err, &shared) && shared.Status == status && (code == "" || shared.Code == code))
}

func isControlNotFound(err error) bool { return api.IsErrorCode(err, http.StatusNotFound, "") }

func ReadingUnavailable(err error) bool { return api.ReadingUnavailable(err) }
func ReadingAuthDenied(err error) bool  { return api.ReadingAuthDenied(err) }
func readingAuthDenied(err error) bool  { return api.ReadingAuthDenied(err) }

func ControlUserError(err error) string {
	var shared *controlplane.ControlError
	if errors.As(err, &shared) && shared.IsConflict() {
		return api.FormatControlConflictMessage(shared.Code, shared.Phase)
	}
	return api.ControlUserError(err)
}

func IsUnsupportedCapabilityError(err error) bool {
	return IsControlErrorCode(err, http.StatusNotImplemented, "unsupported_capability")
}

type controlFeatures []string

func (f *controlFeatures) UnmarshalJSON(raw []byte) error {
	var names []string
	if err := json.Unmarshal(raw, &names); err == nil {
		*f = names
		return nil
	}
	var flags map[string]bool
	if err := json.Unmarshal(raw, &flags); err != nil {
		return err
	}
	names = make([]string, 0, len(flags))
	for name, enabled := range flags {
		if enabled {
			names = append(names, name)
		}
	}
	slices.Sort(names)
	*f = names
	return nil
}

type ControlEngineCapabilities struct {
	ToolGraph      *bool    `json:"tool_graph,omitempty"`
	LanguageEgress bool     `json:"language_egress"`
	ModelHandoff   bool     `json:"model_handoff"`
	HybridRecall   bool     `json:"hybrid_recall,omitempty"`
	SessionContext bool     `json:"session_context,omitempty"`
	CodeSearch     *bool    `json:"code_search,omitempty"`
	FileSync       bool     `json:"file_sync,omitempty"`
	SearchModes    []string `json:"search_modes,omitempty"`
}

type ControlCapabilities struct {
	APIVersions       []string                   `json:"api_versions"`
	ReadingContract   string                     `json:"reading_contract"`
	Capabilities      *ControlEngineCapabilities `json:"capabilities,omitempty"`
	Features          controlFeatures            `json:"features"`
	EngineReady       bool                       `json:"engine_ready"`
	CapabilitiesEpoch int64                      `json:"capabilities_epoch"`
}

func (caps ControlCapabilities) ToolGraphSupported() bool {
	return !caps.EngineReady || caps.Capabilities == nil || caps.Capabilities.ToolGraph == nil || *caps.Capabilities.ToolGraph
}

func (caps ControlCapabilities) CodeSearchSupported() bool {
	return !caps.EngineReady || caps.Capabilities == nil || caps.Capabilities.CodeSearch == nil || *caps.Capabilities.CodeSearch
}

func (caps ControlCapabilities) HasFeature(feature string) bool {
	if feature == ReadingContract {
		return caps.ReadingContract == ReadingContract
	}
	return slices.Contains(caps.Features, feature)
}

func EffectiveReadingEndpoint(cfg Config) (endpointURL, tokenFile string, usingControl bool) {
	if cfg.ProjectControl != nil && strings.TrimSpace(cfg.ProjectControl.URL) != "" {
		return strings.TrimSpace(cfg.ProjectControl.URL), strings.TrimSpace(cfg.ProjectControl.ManagementTokenFile), true
	}
	return strings.TrimSpace(cfg.ServiceURL), strings.TrimSpace(cfg.TokenFile), false
}

func readingIdentityPair(c Client) (full, base string, err error) {
	return ReadingIdentityPair(c.Config, c.PolicyRevision)
}

func ReadingIdentityPair(cfg Config, policyRevision string) (full, base string, err error) {
	serviceURL, tokenFile, usingControl := EffectiveReadingEndpoint(cfg)
	if usingControl && tokenFile == "" {
		return "", "", fmt.Errorf("local gateway credential unavailable")
	}
	var token string
	if tokenFile != "" {
		if token, err = ReadCredential(tokenFile, ternary(usingControl, 32, 0), usingControl); err != nil {
			return "", "", errors.New(ternary(usingControl, "local gateway credential unavailable", "official credential unavailable"))
		}
	}
	prefix := fmt.Sprintf("%s/%x/", strings.TrimRight(serviceURL, "/"), sha256.Sum256([]byte(token)))
	return prefix + policyRevision, prefix, nil
}

func readingIdentity(c Client) (string, error) {
	full, _, err := readingIdentityPair(c)
	return full, err
}

func (c ProjectControlClient) directory(ctx context.Context) (AccessDirectory, error) {
	return controlDo[AccessDirectory](ctx, c, "GET", "/api/projects", nil)
}

func (c ProjectControlClient) defaults(ctx context.Context, revision int64, policy ProjectPolicy) (AccessDirectory, error) {
	return controlDo[AccessDirectory](ctx, c, "PUT", "/api/defaults", map[string]any{"expected_revision": revision, "fields": policy})
}

func (c ProjectControlClient) overrides(ctx context.Context, revision int64, project, agent string, fields map[string]any) (AccessDirectory, error) {
	return controlDo[AccessDirectory](ctx, c, "PUT", "/api/projects/"+url.PathEscape(project)+"/overrides", map[string]any{"expected_revision": revision, "agent_id": agent, "fields": fields})
}

func (c ProjectControlClient) SetProjectAutoCapture(ctx context.Context, projectID string, enabled bool) (AccessProject, error) {
	result, err := controlDo[AccessProject](ctx, c, "PUT", "/api/projects/"+url.PathEscape(projectID)+"/auto-capture", map[string]bool{"enabled": enabled})
	if err == nil && (result.ID != projectID || result.AutoCapture == nil || *result.AutoCapture != enabled || result.AutoCaptureVersion < 1) {
		err = fmt.Errorf("自动采集设置回执不完整")
	}
	return result, err
}

func (c ProjectControlClient) reconcile(ctx context.Context, revision int64, project string) (AccessDirectory, error) {
	return controlDo[AccessDirectory](ctx, c, "POST", "/api/projects/"+url.PathEscape(project)+"/reconcile", map[string]any{"expected_revision": revision})
}

func (c ProjectControlClient) deleteProject(ctx context.Context, projectID, datasetID string) error {
	path := "/api/projects/" + url.PathEscape(projectID)
	if ds := url.QueryEscape(datasetID); ds != "" {
		path += "?dataset_id=" + ds
	}
	return c.request(ctx, "DELETE", path, nil, nil)
}
