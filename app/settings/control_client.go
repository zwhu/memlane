package settings

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/zwhu/memlane/app/api"
	"github.com/zwhu/memlane/internal/bootstrap"
	"github.com/zwhu/memlane/internal/controlplane"
)

type Project struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	Path        string `json:"path"`
	Dataset     string `json:"dataset_id"`
	CodeDataset string `json:"code_dataset_id"`
	CodeEnabled bool   `json:"code_enabled"`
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
	validService := uErr == nil && u.Host != "" && (u.Scheme == "http" || u.Scheme == "https")
	if !hasControl && !validService {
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
	return api.NewClient(api.Config{
		BaseURL: control.Config.URL, ManagementTokenFile: control.Config.ManagementTokenFile,
		HTTPClient: control.HTTP,
	})
}

type OfficialHTTPError struct {
	Status int
	Body   string
}

func (e *OfficialHTTPError) Error() string { return fmt.Sprintf("official HTTP %d", e.Status) }

type ControlReceiptError struct{ Message string }

func (e *ControlReceiptError) Error() string { return e.Message }

type ControlResponseError struct {
	Status  int
	Code    string
	Phase   string
	Message string
}

func (e *ControlResponseError) Error() string { return e.Message }

const maxCachedTokenBytes = 64 << 10

// ReadCredential reads a bounded credential file with the requested privacy rules.
func ReadCredential(path string, minLen int, requirePrivate bool) (string, error) {
	flags, unavailable := os.O_RDONLY|syscall.O_NONBLOCK, "credential unavailable"
	if requirePrivate {
		flags |= syscall.O_NOFOLLOW
		unavailable = "private credential unavailable"
	}
	f, err := os.OpenFile(path, flags, 0)
	if err != nil {
		return "", errors.New(unavailable)
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() || (requirePrivate && info.Mode().Perm()&0077 != 0) {
		return "", errors.New(unavailable)
	}
	if info.Size() > maxCachedTokenBytes {
		return "", errors.New("credential too large")
	}
	raw, err := io.ReadAll(io.LimitReader(f, maxCachedTokenBytes+1))
	if err != nil {
		return "", err
	}
	if int64(len(raw)) > maxCachedTokenBytes {
		return "", errors.New("credential too large")
	}
	token := strings.TrimSpace(string(raw))
	if len(token) < minLen {
		return "", errors.New("credential too short")
	}
	return token, nil
}

func (c Client) request(ctx context.Context, method, path string, input any) ([]byte, error) {
	contentType := "application/json"
	var body io.Reader
	if form, ok := input.(url.Values); ok {
		body, contentType = strings.NewReader(form.Encode()), "application/x-www-form-urlencoded"
	} else if input != nil {
		b, err := json.Marshal(input)
		if err != nil {
			return nil, err
		}
		body = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, strings.TrimRight(c.Config.ServiceURL, "/")+path, body)
	if err != nil {
		return nil, err
	}
	if c.Config.TokenFile != "" {
		token, err := ReadCredential(c.Config.TokenFile, 0, false)
		if err != nil {
			return nil, fmt.Errorf("official credential unavailable")
		}
		req.Header.Set("X-Api-Key", token)
	}
	req.Header.Set("Content-Type", contentType)
	res, err := controlplane.NewLoopbackHTTPClient(c.HTTP, 45*time.Second).Do(req)
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()
	if res.StatusCode < 200 || res.StatusCode >= 300 {
		snippet, _ := io.ReadAll(io.LimitReader(res.Body, 256))
		return nil, &OfficialHTTPError{Status: res.StatusCode, Body: strings.TrimSpace(string(snippet))}
	}
	b, err := io.ReadAll(io.LimitReader(res.Body, 8*1024*1024+1))
	if err != nil {
		return nil, err
	}
	if len(b) > 8*1024*1024 {
		return nil, fmt.Errorf("official response exceeds reading limit")
	}
	return b, nil
}

func (c ProjectControlClient) request(ctx context.Context, method, path string, input, output any) error {
	return c.RequestWithHeaders(ctx, method, path, nil, input, output, 2*1024*1024)
}

func (c ProjectControlClient) RequestWithHeaders(ctx context.Context, method, path string, headers map[string]string, input, output any, maxBytes int64) error {
	route, _, _ := strings.Cut(path, "?")
	requiredReadingField := ""
	if method == http.MethodGet {
		switch {
		case route == "/v1/overview/bootstrap":
			requiredReadingField = "generation"
		case strings.HasPrefix(route, "/v1/projects/") && strings.HasSuffix(route, "/message-summary"):
			requiredReadingField = "project_id"
		}
	}
	if requiredReadingField != "" {
		if err := c.RequireReadingContract(ctx); err != nil {
			return err
		}
	}
	origin, err := controlplane.ValidateLoopbackOrigin(c.Config.URL)
	if err != nil {
		return fmt.Errorf("项目管理服务尚未配置")
	}
	key, err := controlplane.ReadPrivateToken(c.Config.ManagementTokenFile, 32, true)
	if err != nil {
		return &ControlResponseError{Status: http.StatusUnauthorized, Code: "control_credential_unavailable", Message: "项目管理连接凭据不可用"}
	}
	var body io.Reader
	if input != nil {
		data, err := json.Marshal(input)
		if err != nil {
			return err
		}
		body = bytes.NewReader(data)
	}
	req, err := http.NewRequestWithContext(ctx, method, origin+path, body)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+key)
	req.Header.Set("Content-Type", "application/json")
	for k, v := range headers {
		if k != "" && v != "" {
			req.Header.Set(k, v)
		}
	}
	if requiredReadingField != "" {
		req.Header.Set("X-Memlane-Reading-Contract", ReadingContract)
	}
	response, err := controlplane.NewLoopbackHTTPClient(c.HTTP, 125*time.Second).Do(req)
	if err != nil {
		if method != "GET" {
			return fmt.Errorf("设置结果未确认，请刷新核对原操作；不会自动重复提交")
		}
		return fmt.Errorf("项目目录暂时不可用，保留已载入项目")
	}
	defer response.Body.Close()
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		snippet, _ := io.ReadAll(io.LimitReader(response.Body, 4096))
		code, phase := parseControlError(snippet, key)
		message := fmt.Sprintf("项目管理请求未确认（HTTP %d），请核对原操作", response.StatusCode)
		if response.StatusCode == http.StatusConflict {
			message = formatControlConflictMessage(code, phase)
		}
		return &ControlResponseError{Status: response.StatusCode, Code: code, Phase: phase, Message: message}
	}
	if output == nil {
		_, _ = io.Copy(io.Discard, io.LimitReader(response.Body, 4096))
		return nil
	}
	if maxBytes <= 0 {
		maxBytes = 2 * 1024 * 1024
	}
	data, err := io.ReadAll(io.LimitReader(response.Body, maxBytes+1))
	if err != nil || int64(len(data)) > maxBytes {
		return &ControlReceiptError{Message: "项目管理回执未确认，请刷新核对"}
	}
	if requiredReadingField != "" {
		var fields map[string]json.RawMessage
		if json.Unmarshal(data, &fields) != nil || fields[requiredReadingField] == nil {
			return readingContractMismatch()
		}
	}
	if json.Unmarshal(data, output) != nil {
		return &ControlReceiptError{Message: "项目管理回执未确认，请刷新核对"}
	}
	return nil
}

// --- Control errors & HTTP status classification ---

var controlErrorIdentifier = regexp.MustCompile(`^[a-z][a-z0-9_]{0,79}$`)

func parseControlError(body []byte, token string) (code, phase string) {
	var payload struct {
		Error json.RawMessage `json:"error"`
		Code  string          `json:"code"`
		Phase string          `json:"phase"`
	}
	if json.Unmarshal(body, &payload) != nil {
		return "", ""
	}
	candidates := []string{payload.Code}
	if len(payload.Error) > 0 {
		var errStr string
		if json.Unmarshal(payload.Error, &errStr) == nil {
			candidates = append(candidates, errStr)
		} else {
			var nested struct {
				Code string `json:"code"`
			}
			if json.Unmarshal(payload.Error, &nested) == nil {
				candidates = append(candidates, nested.Code)
			}
		}
	}
	for _, c := range candidates {
		if controlErrorIdentifier.MatchString(c) && (token == "" || !strings.Contains(c, token)) {
			code = c
			break
		}
	}
	if payload.Phase == "pre_mutation" || payload.Phase == "post_mutation" {
		phase = payload.Phase
	}
	return code, phase
}

var controlConflictMessages = map[string]string{
	"revision_conflict":                              "设置已被其他窗口或命令行更新，请刷新后再试",
	"reviewed_preview_required":                      "接入预览已过期，请重新预览确认后再继续",
	"host_configuration_changed":                     "宿主配置文件已变化，请刷新后核对",
	"codex_configuration_changed":                    "Codex 配置已变动，请刷新后核对",
	"trae_ide_hook_changed_requires_review":          "TRAE CN Hooks 配置与记录不一致，请使用「一键修复 TRAE Hooks」或核对连接",
	"trae_ide_unsupported_hook_events":               "TRAE CN Hooks 包含旧版不兼容事件，请点击「一键修复 TRAE Hooks」",
	"connection_operation_ambiguous_requires_review": "该次历史连接操作存在写入风险，需人工核对后处理",
	"host_executable_changed":                        "Agent 应用版本已更新，请点击「核对连接」确认",
	"project_binding_conflict":                       "该项目目录已关联到其他项目，请检查目录后重试",
	"project_workspace_conflict":                     "该项目目录已关联到其他项目，请检查目录后重试",
	"project_already_exists":                         "同名项目已存在，请更换名称后重试",
	"dataset_already_linked":                         "该记忆库已关联到其他项目，请刷新后核对",
}

func formatControlConflictMessage(code, phase string) string {
	if !controlErrorIdentifier.MatchString(code) {
		return "设置已变化或存在冲突，请刷新核对原操作"
	}
	msg, ok := controlConflictMessages[code]
	if code == "host_configuration_changed" && phase == "post_mutation" {
		msg = "写入后检测到宿主配置文件变化，需人工核对"
	} else if !ok {
		msg = "操作存在冲突，请刷新核对原操作"
		if phase == "pre_mutation" {
			msg = "操作在写入前已拦截，请刷新核对原操作"
		} else if phase == "post_mutation" {
			msg = "写入后状态待核对，请人工核对原操作"
		}
	}
	return msg + "（" + code + "）"
}

func HTTPStatusCode(err error) (int, bool) {
	if err == nil {
		return 0, false
	}
	var gateway *api.APIError
	if errors.As(err, &gateway) {
		return gateway.Status, true
	}
	var official *OfficialHTTPError
	if errors.As(err, &official) {
		return official.Status, true
	}
	var control *ControlResponseError
	if errors.As(err, &control) {
		return control.Status, true
	}
	var shared *controlplane.ControlError
	if errors.As(err, &shared) {
		return shared.Status, true
	}
	msg := err.Error()
	for _, code := range []int{400, 401, 403, 404, 409, 500, 503} {
		if strings.Contains(msg, fmt.Sprintf("HTTP %d", code)) {
			return code, true
		}
	}
	return 0, false
}

func apiStatus(err error, codes ...int) bool {
	var e *api.APIError
	return errors.As(err, &e) && slices.Contains(codes, e.Status)
}

func IsControlAuthDenied(err error) bool {
	if apiStatus(err, http.StatusUnauthorized, http.StatusForbidden) {
		return true
	}
	var ce *ControlResponseError
	return errors.As(err, &ce) && (ce.Status == http.StatusUnauthorized || ce.Status == http.StatusForbidden)
}

func IsControlErrorCode(err error, status int, code string) bool {
	var ce *ControlResponseError
	if errors.As(err, &ce) && ce.Status == status && ce.Code == code {
		return true
	}
	var shared *controlplane.ControlError
	return errors.As(err, &shared) && shared.Status == status && shared.Code == code
}

func isControlStatus(err error, status int) bool {
	var ce *ControlResponseError
	return errors.As(err, &ce) && ce.Status == status
}

func isControlNotFound(err error) bool { return isControlStatus(err, http.StatusNotFound) }

func ReadingUnavailable(err error) bool {
	if err == nil {
		return false
	}
	if status, ok := HTTPStatusCode(err); ok && (status == 401 || status == 403 || status == 404 || status == 413) {
		return true
	}
	return ReadingAuthDenied(err) || IsControlErrorCode(err, 503, "reading_contract_mismatch")
}

func ReadingAuthDenied(err error) bool {
	if err == nil {
		return false
	}
	if IsControlAuthDenied(err) {
		return true
	}
	if status, ok := HTTPStatusCode(err); ok && (status == 401 || status == 403) {
		return true
	}
	s := err.Error()
	for _, reason := range []string{"identity changed", "dataset changed", "credential unavailable"} {
		if strings.Contains(s, reason) {
			return true
		}
	}
	return false
}

func readingAuthDenied(err error) bool { return ReadingAuthDenied(err) }

var controlUserErrors = map[string]string{
	"project_unconfirmed":       "项目尚未确认，无法读取内容",
	"document_path_denied":      "内容路径受限，无法读取",
	"catalog_index_rebuilding":  "索引正在构建中，请稍候刷新",
	"reading_contract_mismatch": "桌面端与本地后台的读取协议不一致，请用当前版本重启后台服务",
	"invalid_cursor":            "列表分页游标已失效，请刷新列表",
}

func ControlUserError(err error) string {
	if err == nil {
		return ""
	}
	var ce *ControlResponseError
	if errors.As(err, &ce) {
		if ce.Status == http.StatusConflict {
			return formatControlConflictMessage(ce.Code, ce.Phase)
		}
		if msg, ok := controlUserErrors[ce.Code]; ok {
			return msg
		}
	}
	var shared *controlplane.ControlError
	if errors.As(err, &shared) && shared.IsConflict() {
		return formatControlConflictMessage(shared.Code, shared.Phase)
	}
	return err.Error()
}

// --- Control capabilities & reading contract ---

const ReadingContract = "catalog-cursor-v1"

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

func IsUnsupportedCapabilityError(err error) bool {
	return IsControlErrorCode(err, http.StatusNotImplemented, "unsupported_capability")
}

func readingContractMismatch() error {
	return &ControlResponseError{
		Status: http.StatusServiceUnavailable, Code: "reading_contract_mismatch",
		Message: "本地后台仍在使用旧版读取接口，请停止并重启后台服务",
	}
}

func (c ProjectControlClient) RequireReadingContract(ctx context.Context) error {
	ok, err := c.ProbeFeature(ctx, ReadingContract)
	if err != nil {
		return err
	}
	if !ok {
		return readingContractMismatch()
	}
	return nil
}

const (
	controlCapabilitiesReadyTTL    = 5 * time.Minute
	controlCapabilitiesNotReadyTTL = 5 * time.Second
)

var capabilitiesNow = time.Now

type cachedCapabilitiesEntry struct {
	caps         ControlCapabilities
	supported    bool
	expiresAt    time.Time
	updatedAtSeq uint64
}

var controlCapabilitiesCache = struct {
	mu        sync.Mutex
	globalGen uint64
	writeSeq  uint64
	urlGen    map[string]uint64
	entries   map[string]cachedCapabilitiesEntry
}{
	urlGen:  map[string]uint64{},
	entries: map[string]cachedCapabilitiesEntry{},
}

func normalizeControlURL(raw string) string { return strings.TrimRight(strings.TrimSpace(raw), "/") }

func (c ProjectControlClient) capabilityCacheKey() (string, string, error) {
	token, err := ReadCredential(c.Config.ManagementTokenFile, 32, true)
	if err != nil {
		return "", "", err
	}
	normURL := normalizeControlURL(c.Config.URL)
	return fmt.Sprintf("%s|%x", normURL, sha256.Sum256([]byte(token))), normURL, nil
}

func (c ProjectControlClient) CachedCapabilities() (ControlCapabilities, bool) {
	cacheKey, _, err := c.capabilityCacheKey()
	if err != nil || cacheKey == "" {
		return ControlCapabilities{}, false
	}
	now := capabilitiesNow()
	controlCapabilitiesCache.mu.Lock()
	defer controlCapabilitiesCache.mu.Unlock()
	if entry, ok := controlCapabilitiesCache.entries[cacheKey]; ok && entry.supported && now.Before(entry.expiresAt) {
		return entry.caps, true
	}
	return ControlCapabilities{}, false
}

func InvalidateControlCapabilitiesCache(controlURL string) {
	prefix := normalizeControlURL(controlURL)
	controlCapabilitiesCache.mu.Lock()
	defer controlCapabilitiesCache.mu.Unlock()
	if prefix == "" {
		clear(controlCapabilitiesCache.entries)
		controlCapabilitiesCache.globalGen++
		return
	}
	controlCapabilitiesCache.urlGen[prefix]++
	for key := range controlCapabilitiesCache.entries {
		if keyURL, _, ok := strings.Cut(key, "|"); (ok && normalizeControlURL(keyURL) == prefix) || (!ok && strings.HasPrefix(key, prefix)) {
			delete(controlCapabilitiesCache.entries, key)
		}
	}
}

func (c ProjectControlClient) capabilities(ctx context.Context) (ControlCapabilities, error) {
	var result ControlCapabilities
	err := c.request(ctx, "GET", "/v1/capabilities", nil, &result)
	return result, err
}

func (c ProjectControlClient) ProbeFeature(ctx context.Context, feature string) (bool, error) {
	cacheKey, normURL, tokErr := c.capabilityCacheKey()
	if tokErr != nil {
		return false, fmt.Errorf("项目管理服务凭据不可用：%w", tokErr)
	}
	for attempt := 0; attempt < 2; attempt++ {
		now := capabilitiesNow()
		controlCapabilitiesCache.mu.Lock()
		entry, ok := controlCapabilitiesCache.entries[cacheKey]
		startGlobalGen, startURLGen, startWriteSeq := controlCapabilitiesCache.globalGen, controlCapabilitiesCache.urlGen[normURL], entry.updatedAtSeq
		controlCapabilitiesCache.mu.Unlock()
		if ok && now.Before(entry.expiresAt) && (feature != ReadingContract || entry.caps.ReadingContract == ReadingContract) {
			return entry.supported && entry.caps.HasFeature(feature), nil
		}
		probeCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		caps, err := c.capabilities(probeCtx)
		cancel()
		supported := err == nil
		if err != nil && !isControlNotFound(err) {
			if IsControlAuthDenied(err) {
				controlCapabilitiesCache.mu.Lock()
				delete(controlCapabilitiesCache.entries, cacheKey)
				controlCapabilitiesCache.mu.Unlock()
			}
			if ctx.Err() != nil {
				return false, ctx.Err()
			}
			return false, err
		}
		writeNow := capabilitiesNow()
		controlCapabilitiesCache.mu.Lock()
		if controlCapabilitiesCache.globalGen != startGlobalGen || controlCapabilitiesCache.urlGen[normURL] != startURLGen {
			cur, curOK := controlCapabilitiesCache.entries[cacheKey]
			controlCapabilitiesCache.mu.Unlock()
			if curOK && writeNow.Before(cur.expiresAt) {
				return cur.supported && cur.caps.HasFeature(feature), nil
			}
			if attempt == 0 {
				continue
			}
			return supported && caps.HasFeature(feature), nil
		}
		if prev, exists := controlCapabilitiesCache.entries[cacheKey]; exists && prev.updatedAtSeq != startWriteSeq && writeNow.Before(prev.expiresAt) &&
			prev.supported && (!supported || caps.CapabilitiesEpoch <= prev.caps.CapabilitiesEpoch) {
			controlCapabilitiesCache.mu.Unlock()
			return prev.caps.HasFeature(feature), nil
		}
		if len(controlCapabilitiesCache.entries) >= 128 {
			clear(controlCapabilitiesCache.entries)
			controlCapabilitiesCache.globalGen++
		}
		ttl := controlCapabilitiesReadyTTL
		if supported && !caps.EngineReady {
			ttl = controlCapabilitiesNotReadyTTL
		}
		controlCapabilitiesCache.writeSeq++
		controlCapabilitiesCache.entries[cacheKey] = cachedCapabilitiesEntry{
			caps: caps, supported: supported, expiresAt: writeNow.Add(ttl), updatedAtSeq: controlCapabilitiesCache.writeSeq,
		}
		controlCapabilitiesCache.mu.Unlock()
		return supported && caps.HasFeature(feature), nil
	}
	return false, nil
}

// --- Reading identity ---

type readingPrefixCacheEntry struct{ serviceURL, token, prefix string }

var (
	readingPrefixMu    sync.RWMutex
	readingPrefixCache = map[string]readingPrefixCacheEntry{}
)

func cachedReadingPrefix(serviceURL, tokenFile, token string) string {
	normalizedURL := strings.TrimRight(serviceURL, "/")
	cacheKey := tokenFile
	if cacheKey == "" {
		cacheKey = "\x00" + normalizedURL
	}
	readingPrefixMu.RLock()
	entry, ok := readingPrefixCache[cacheKey]
	readingPrefixMu.RUnlock()
	if ok && entry.serviceURL == normalizedURL && entry.token == token {
		return entry.prefix
	}
	prefix := fmt.Sprintf("%s/%x/", normalizedURL, sha256.Sum256([]byte(token)))
	readingPrefixMu.Lock()
	if len(readingPrefixCache) >= 64 {
		clear(readingPrefixCache)
	}
	readingPrefixCache[cacheKey] = readingPrefixCacheEntry{serviceURL: normalizedURL, token: token, prefix: prefix}
	readingPrefixMu.Unlock()
	return prefix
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
		minLen := 0
		if usingControl {
			minLen = 32
		}
		if token, err = ReadCredential(tokenFile, minLen, usingControl); err != nil {
			if usingControl {
				return "", "", fmt.Errorf("local gateway credential unavailable")
			}
			return "", "", fmt.Errorf("official credential unavailable")
		}
	}
	prefix := cachedReadingPrefix(serviceURL, tokenFile, token)
	if policyRevision == "" {
		return prefix, prefix, nil
	}
	return prefix + policyRevision, prefix, nil
}

func readingIdentity(c Client) (string, error) {
	full, _, err := readingIdentityPair(c)
	return full, err
}

// --- Project control & queue endpoints ---

type ProjectMessageSummary struct {
	ProjectID               string            `json:"project_id"`
	DatasetID               string            `json:"dataset_id"`
	AutoCapture             *bool             `json:"auto_capture,omitempty"`
	AutoCaptureVersion      int64             `json:"auto_capture_version,omitempty"`
	AutomaticSave           bool              `json:"automatic_save"`
	Backlog                 *BacklogJob       `json:"backlog"`
	KnowledgeCatalogVersion string            `json:"knowledge_catalog_version"`
	PendingDocumentsCount   int               `json:"pending_documents_count"`
	Activity                []activityRow     `json:"activity"`
	Errors                  map[string]string `json:"errors"`
}

func (c ProjectControlClient) directory(ctx context.Context) (AccessDirectory, error) {
	var result AccessDirectory
	return result, c.request(ctx, "GET", "/v1/projects", nil, &result)
}

func (c ProjectControlClient) defaults(ctx context.Context, revision int64, policy ProjectPolicy) (AccessDirectory, error) {
	var result AccessDirectory
	return result, c.request(ctx, "PUT", "/v1/defaults", map[string]any{"expected_revision": revision, "fields": policy}, &result)
}

func (c ProjectControlClient) overrides(ctx context.Context, revision int64, project, agent string, fields map[string]any) (AccessDirectory, error) {
	var result AccessDirectory
	return result, c.request(ctx, "PUT", "/v1/projects/"+url.PathEscape(project)+"/overrides", map[string]any{"expected_revision": revision, "agent_id": agent, "fields": fields}, &result)
}

func (c ProjectControlClient) SetProjectAutoCapture(ctx context.Context, projectID string, enabled bool) (AccessProject, error) {
	var result AccessProject
	err := c.request(ctx, "PUT", "/v1/projects/"+url.PathEscape(projectID)+"/auto-capture", map[string]bool{"enabled": enabled}, &result)
	if err == nil && (result.ID != projectID || result.AutoCapture == nil || *result.AutoCapture != enabled || result.AutoCaptureVersion < 1) {
		err = fmt.Errorf("自动采集设置回执不完整")
	}
	return result, err
}

func (c ProjectControlClient) reconcile(ctx context.Context, revision int64, project string) (AccessDirectory, error) {
	var result AccessDirectory
	return result, c.request(ctx, "POST", "/v1/projects/"+url.PathEscape(project)+"/reconcile", map[string]any{"expected_revision": revision}, &result)
}

func (c ProjectControlClient) deleteProject(ctx context.Context, projectID, datasetID string) error {
	path := "/v1/projects/" + url.PathEscape(projectID)
	if ds := url.QueryEscape(datasetID); ds != "" {
		path += "?dataset_id=" + ds
	}
	return c.request(ctx, "DELETE", path, nil, nil)
}

func (c ProjectControlClient) projectMessageSummaryV2(ctx context.Context, projectID string) (ProjectMessageSummary, error) {
	var out ProjectMessageSummary
	return out, c.RequestWithHeaders(ctx, "GET", "/v1/projects/"+url.PathEscape(projectID)+"/message-summary", nil, nil, &out, 512*1024)
}
