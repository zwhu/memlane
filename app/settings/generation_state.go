package settings

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/url"
	"os"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/zwhu/memlane/app/api"
	"github.com/zwhu/memlane/internal/bootstrap"
	"github.com/zwhu/memlane/internal/controlplane"
)

type (
	GenerationRef        = controlplane.GenerationRef
	GenerationProfile    = controlplane.GenerationProfile
	GenerationRow        = controlplane.GenerationRow
	GenerationValidation = controlplane.GenerationValidation
	AgentModelDefaults   = controlplane.AgentModelDefaults
)

type GenerationDirectory struct {
	OutputLanguage         string                          `json:"output_language"`
	ModelStatus            *api.ModelStatus                `json:"model_status"`
	AgentCatalogKinds      []string                        `json:"agent_catalog_kinds,omitempty"`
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

type generationDeletionReceipt struct {
	ID      string `json:"id"`
	Deleted bool   `json:"deleted"`
}

type generationProfileItem struct {
	ID, Title, Detail, Icon string
	Row                     GenerationRow
}

type generationProfileGroup struct {
	Key, Title string
	Items      []generationProfileItem
}

type generationEditorDraft struct {
	Profile                                                              GenerationProfile
	Model, Endpoint, ProviderLabel, APIKey, Temperature, MaxOutputTokens string
	Saved                                                                *GenerationRef
	SavedSignature, ValidationOperation                                  string
	CredentialConfigured                                                 bool
	ValidationStartedAt                                                  time.Time
	Validation                                                           GenerationValidation
	Error, Message                                                       string
}

var (
	providerToLabel = map[string]string{"openai": "OpenAI", "anthropic": "Anthropic", "gemini": "Gemini", "custom": "OpenAI 兼容", "ollama": "Ollama"}
	labelToProvider = map[string]string{"OpenAI": "openai", "Anthropic": "anthropic", "Gemini": "gemini", "OpenAI 兼容": "custom", "Ollama": "ollama"}
)

func (g *GenerationDirectory) UnmarshalJSON(data []byte) error {
	type desktopDirectory GenerationDirectory
	var result GenerationDirectory
	envelope := struct {
		*desktopDirectory
		Profiles json.RawMessage `json:"profiles"`
	}{desktopDirectory: (*desktopDirectory)(&result)}
	if err := json.Unmarshal(data, &envelope); err != nil {
		return err
	}
	var dir controlplane.GenerationDirectory
	if err := json.Unmarshal(data, &dir); err != nil {
		return err
	}
	result.Revision, result.StartupError, result.Active, result.Next, result.Profiles = dir.Revision, dir.StartupError, dir.Active, dir.Next, dir.Profiles
	if result.OutputLanguage == "" && result.ModelStatus != nil {
		result.OutputLanguage = result.ModelStatus.OutputLanguage
	}
	*g = result
	return nil
}

func isProcessingCLIKind(kind string) bool {
	return slices.Contains([]string{"codex", "pi", "traex", "antigravity"}, kind)
}

func (a *Controller) isDetectedProcessingCLI(kind string) bool {
	if !isProcessingCLIKind(kind) {
		return false
	}
	s := &a.integrations
	if slices.Contains(s.Generation.DetectedProcessingCLIs, kind) {
		return true
	}
	if s.GenerationLoaded && s.GenerationError == "" && s.Generation.DetectedProcessingCLIs != nil {
		return false
	}
	return slices.ContainsFunc(s.Connections.Connections, func(r AgentConnection) bool { return r.Detected && r.Kind == kind })
}

func agentSwitchModel(g GenerationDirectory, profile GenerationProfile) string {
	return strings.ReplaceAll(generationAgentModelLabel(g, profile), " / ", " · ")
}

func (a *Controller) hasDetectedProcessingCLI() bool {
	return slices.ContainsFunc([]string{"codex", "pi", "traex", "antigravity"}, a.isDetectedProcessingCLI)
}

func (a *Controller) detectedUnconfiguredProcessingCLIs() []bootstrap.RecommendedProcessingCLI {
	var out []bootstrap.RecommendedProcessingCLI
	for _, cli := range bootstrap.RecommendedProcessingCLIs() {
		if a.isDetectedProcessingCLI(cli.Kind) && !a.integrations.availableProcessingBridge(cli.Kind) {
			out = append(out, cli)
		}
	}
	return out
}

func (g GenerationDirectory) row(ref *GenerationRef) (GenerationRow, bool) {
	if ref == nil {
		return GenerationRow{}, false
	}
	for _, row := range g.Profiles[ref.ID] {
		if row.Revision == ref.Revision {
			return row, true
		}
	}
	return GenerationRow{}, false
}

func (g GenerationDirectory) latestValidationRevision(digest string) int64 {
	var latest int64
	for _, v := range g.Validations {
		if v.Digest == digest && v.RegisteredRevision > latest {
			latest = v.RegisteredRevision
		}
	}
	return latest
}

func (g GenerationDirectory) validated(ref *GenerationRef) bool {
	row, ok := g.row(ref)
	if !ok {
		return false
	}
	latest, found := g.latestValidationRevision(row.Digest), false
	for _, v := range g.Validations {
		if v.Digest != row.Digest || v.RegisteredRevision != latest {
			continue
		}
		found = true
		if v.Status != "passed" || !v.Plain || !v.Schema || !v.Quality {
			return false
		}
		if row.Profile.Mode == "agent_bridge" && row.Profile.AgentModelMode != "custom" {
			if actual, ok := g.AgentDefaults[row.Profile.BridgeKind]; ok && (v.AgentDefaults == nil || actual != *v.AgentDefaults) {
				return false
			}
		}
	}
	return found
}

func (g GenerationDirectory) latestValidation(digest string) (string, GenerationValidation) {
	if digest == "" {
		return "", GenerationValidation{}
	}
	latest, op, res := g.latestValidationRevision(digest), "", GenerationValidation{}
	for id, v := range g.Validations {
		if v.Digest != digest || v.RegisteredRevision != latest {
			continue
		}
		if op != "" {
			return "", GenerationValidation{}
		}
		op, res = id, v
	}
	return op, res
}

// --- Parameters & profile grouping ---

func generationParameters(temperature, output string) (*float64, *int, error) {
	var sampling *float64
	var tokens *int
	if text := strings.TrimSpace(temperature); text != "" {
		v, err := strconv.ParseFloat(text, 64)
		if err != nil || math.IsNaN(v) || math.IsInf(v, 0) || v < 0 || v > 2 {
			return nil, nil, errors.New("采样温度须为 0 至 2 的数字")
		}
		sampling = &v
	}
	if text := strings.TrimSpace(output); text != "" {
		v, err := strconv.Atoi(text)
		if err != nil || v < 1 || v > 131072 {
			return nil, nil, errors.New("最大输出 Token 须为 1 至 131072 的整数")
		}
		tokens = &v
	}
	return sampling, tokens, nil
}

func (s *IntegrationState) generationParameterError() error {
	if s.DraftMode != "provider" {
		return nil
	}
	_, _, err := generationParameters(s.Temperature, s.MaxOutputTokens)
	return err
}

func generationProfileGroups(g GenerationDirectory) []generationProfileGroup {
	groups := map[string]*generationProfileGroup{}
	ids := make([]string, 0, len(g.Profiles))
	for id := range g.Profiles {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	for _, id := range ids {
		rows := g.Profiles[id]
		if len(rows) == 0 {
			continue
		}
		row := rows[len(rows)-1]
		key, title, item := "agent", "Agent CLI", generationProfileItem{ID: id, Row: row}
		if row.Profile.Mode == "agent_bridge" {
			item.Icon, item.Title, item.Detail = row.Profile.BridgeKind, generationBridgeLabel(row.Profile.BridgeKind), generationDefaultModel(g, row.Profile.BridgeKind)
		} else {
			key, title, item.Title = "provider:"+row.Profile.Provider+":"+row.Profile.Endpoint, firstNonEmptyText(providerToLabel[row.Profile.Provider], row.Profile.Provider), row.Profile.Model
		}
		if groups[key] == nil {
			groups[key] = &generationProfileGroup{Key: key, Title: title}
		}
		groups[key].Items = append(groups[key].Items, item)
	}
	counts, keys := map[string]int{}, make([]string, 0, len(groups))
	for k, grp := range groups {
		keys = append(keys, k)
		if k != "agent" {
			counts[grp.Title]++
		}
	}
	sort.Strings(keys)
	result := make([]generationProfileGroup, 0, len(keys))
	for _, k := range keys {
		grp := groups[k]
		if k != "agent" && counts[grp.Title] > 1 {
			grp.Title += " · " + grp.Items[0].Row.Profile.Endpoint
		}
		result = append(result, *grp)
	}
	return result
}

func generationWorkspaceGroups(g GenerationDirectory, mode string, includeCatalog ...bool) []generationProfileGroup {
	groups, seen := []generationProfileGroup{}, map[string]bool{}
	for _, grp := range generationProfileGroups(g) {
		if (grp.Key == "agent") != (mode == "agent_bridge") {
			continue
		}
		for _, item := range grp.Items {
			seen[item.Row.Profile.BridgeKind] = true
		}
		groups = append(groups, grp)
	}
	if mode == "agent_bridge" {
		if len(groups) == 0 {
			groups = append(groups, generationProfileGroup{Key: "agent", Title: "Agent CLI"})
		}
		for _, kind := range []string{"codex", "traex", "pi", "antigravity"} {
			profile, ok := g.AgentBridges[kind]
			if !ok && len(includeCatalog) > 0 && includeCatalog[0] && g.hasAgentModelCatalog(kind) {
				profile, ok = GenerationProfile{Mode: "agent_bridge", BridgeKind: kind}, true
			}
			if !ok || seen[kind] {
				continue
			}
			groups[0].Items = append(groups[0].Items, generationProfileItem{
				ID: "agent-" + kind, Row: GenerationRow{Profile: profile}, Title: generationBridgeLabel(kind), Icon: kind, Detail: generationDefaultModel(g, kind),
			})
		}
		order := map[string]int{"codex": 0, "pi": 1, "traex": 2, "antigravity": 3}
		sort.SliceStable(groups[0].Items, func(i, j int) bool { return order[groups[0].Items[i].Icon] < order[groups[0].Items[j].Icon] })
	}
	return groups
}

// --- Draft, save, validate, next, delete ---

func (s *IntegrationState) draftProfile() GenerationProfile {
	p := GenerationProfile{Mode: s.DraftMode, Model: strings.TrimSpace(s.Model), MaxConcurrentRequests: s.MaxConcurrentRequests}
	if s.DraftMode == "agent_bridge" {
		p.BridgeKind = firstNonEmptyText(s.BridgeKind, "codex")
		if s.AgentModelMode == "custom" {
			p.AgentModelMode, p.BridgeProvider, p.ReasoningEffort = s.AgentModelMode, s.BridgeProvider, s.ReasoningEffort
			return p
		}
		if p.BridgeKind == "pi" {
			p.BridgeProvider = s.BridgeProvider
		}
		if defaults, ok := s.Generation.AgentBridges[p.BridgeKind]; ok {
			p.Model, p.BridgeProvider = defaults.Model, defaults.BridgeProvider
		}
		return p
	}
	p.Provider, p.Endpoint = labelToProvider[s.ProviderLabel], strings.TrimSpace(s.Endpoint)
	p.Temperature, p.MaxOutputTokens, _ = generationParameters(s.Temperature, s.MaxOutputTokens)
	if p.Provider != "ollama" {
		p.CredentialVersion = s.CredentialVersion
	}
	return p
}

func (s *IntegrationState) signature() string {
	p := s.draftProfile()
	base := fmt.Sprintf("%s|%s|%s|%s|%s", p.Mode, p.Provider, p.Model, p.Endpoint, p.CredentialVersion)
	if p.Mode == "provider" {
		return base + "|" + strings.TrimSpace(s.Temperature) + "|" + strings.TrimSpace(s.MaxOutputTokens)
	}
	return base + "|" + p.BridgeKind + "|" + p.BridgeProvider + "|" + p.AgentModelMode + "|" + p.ReasoningEffort
}

func (s *IntegrationState) cleanSaved() bool {
	return s.generationParameterError() == nil && s.Saved != nil && (s.APIKey == "" || s.draftProfile().Provider == "ollama") && s.signature() == s.SavedSignature
}

func (s *IntegrationState) editProfile(id string, row GenerationRow) {
	s.KeyEpoch++
	if s.ValidationCancel != nil {
		s.ValidationCancel()
		s.ValidationCancel = nil
	}
	s.Editor, s.ProfileID, s.DraftMode = true, id, row.Profile.Mode
	s.BridgeKind, s.BridgeProvider, s.Model, s.Endpoint = row.Profile.BridgeKind, row.Profile.BridgeProvider, row.Profile.Model, row.Profile.Endpoint
	s.MaxConcurrentRequests, s.AgentModelMode, s.ReasoningEffort = row.Profile.MaxConcurrentRequests, row.Profile.AgentModelMode, row.Profile.ReasoningEffort
	s.Temperature, s.MaxOutputTokens, s.APIKey = "", "", ""
	if row.Profile.Temperature != nil {
		s.Temperature = strconv.FormatFloat(*row.Profile.Temperature, 'g', -1, 64)
	}
	if row.Profile.MaxOutputTokens != nil {
		s.MaxOutputTokens = strconv.Itoa(*row.Profile.MaxOutputTokens)
	}
	s.CredentialVersion, s.CredentialConfigured, s.ProviderLabel = row.Profile.CredentialVersion, row.Profile.CredentialConfigured, providerToLabel[row.Profile.Provider]
	s.Saved, s.SavedSignature = &GenerationRef{ID: id, Revision: row.Revision}, s.signature()
	s.ValidationOperation, s.Validation = s.Generation.latestValidation(row.Digest)
	s.ValidationStartedAt = time.Time{}
}

func (a *Controller) saveGeneration() { a.saveGenerationCandidate(false) }

func (a *Controller) saveGenerationCandidate(agentApply bool) {
	client, ok := a.accessClient()
	s := &a.integrations
	s.GenerationAgentApply = false
	if !ok || s.Busy {
		return
	}
	profile := s.draftProfile()
	if profile.Mode == "agent_bridge" && profile.Model == "" {
		s.Error = "尚未读取到本机 CLI 的模型，请确认 CLI 已登录并重新检测。"
		return
	}
	if err := s.generationParameterError(); err != nil {
		s.Error = err.Error()
		return
	}
	if profile.Model == "" || (profile.Mode == "provider" && (profile.Endpoint == "" || (profile.Provider != "ollama" && s.APIKey == "" && !s.CredentialConfigured))) {
		s.Error = "请填写模型、API 地址和密钥"
		return
	}
	op := integrationOperation()
	s.Busy, s.Error = true, ""
	key := ternary(profile.Provider == "ollama", "", s.APIKey)
	s.APIKey = ""
	s.KeyEpoch++
	id, revision := s.ProfileID, s.Generation.Revision
	a.goTimeout(25*time.Second, func(ctx context.Context) func() {
		payload := map[string]any{"expected_revision": revision, "operation_id": op, "profile": profile}
		if key != "" {
			payload["api_key"] = key
		}
		var response struct {
			Result GenerationRef `json:"result"`
		}
		err := client.request(ctx, "PUT", "/api/generation/profiles/"+url.PathEscape(id), payload, &response)
		key = ""
		delete(payload, "api_key")
		var directory GenerationDirectory
		if err == nil {
			directory, err = controlDo[GenerationDirectory](ctx, client, "GET", "/api/generation", nil)
		}
		return func() {
			s.Busy = false
			if err != nil {
				s.GenerationAgentApply = false
				if rejected, ok := isClientRejection(err); ok && (rejected.Status == http.StatusConflict || rejected.Code != "") {
					s.Error = "保存未通过：" + ControlUserError(err) + ternary(profile.Mode == "provider", "；新密钥需要重新填写。", "")
				} else {
					s.Error = "保存未通过，请检查配置后再次保存。" + ternary(profile.Mode == "provider", "新密钥需要重新填写。", "")
				}
				return
			}
			s.Generation = directory
			row, found := directory.row(&response.Result)
			if !found {
				s.GenerationAgentApply, s.Error = false, "尚未找到原保存回执"
				return
			}
			s.editProfile(id, row)
			s.Message, s.MessageScope = "配置已保存，当前使用未改变", "generation"
			if agentApply && s.AgentModelPicker.ID == id {
				a.validateAgentModelCandidate()
			}
		}
	})
}

func (a *Controller) validateGeneration() {
	client, ok := a.accessClient()
	s := &a.integrations
	if !ok || s.Busy || !s.cleanSaved() || generationValidationActive(s.Validation) ||
		(s.DraftMode == "agent_bridge" && !s.Generation.agentProfileAvailable(s.draftProfile())) {
		return
	}
	if s.ValidationCancel != nil {
		s.ValidationCancel()
	}
	ref, revision, op := *s.Saved, s.Generation.Revision, integrationOperation()
	ctx, cancel := context.WithTimeout(context.Background(), 7*time.Minute)
	s.ValidationCancel = cancel
	s.ValidationOperation = op
	s.Validation = GenerationValidation{Status: "running", Phase: "probe"}
	s.ValidationStartedAt = time.Now()
	s.Error = ""
	s.Message, s.MessageScope = "正在验证…", "generation"

	validateClient := client
	hc := controlplane.NewLoopbackHTTPClient(client.HTTP, 0)
	hc.Timeout = 7 * time.Minute
	validateClient.HTTP = hc

	go func() {
		defer cancel()
		var receipt GenerationValidation
		err := validateClient.request(ctx, http.MethodPost, "/api/generation/validate", map[string]any{
			"expected_revision": revision, "operation_id": op, "profile": ref,
		}, &receipt)
		ctxErr := ctx.Err()
		var dir GenerationDirectory
		var readErr error
		if ctxErr == nil {
			readCtx, readCancel := context.WithTimeout(context.Background(), 15*time.Second)
			dir, readErr = controlDo[GenerationDirectory](readCtx, client, http.MethodGet, "/api/generation", nil)
			readCancel()
		}
		a.dispatch(func() {
			if s.ValidationOperation != op {
				return
			}
			s.ValidationCancel = nil
			if readErr == nil && ctxErr == nil {
				s.Generation = dir
			}
			if errors.Is(ctxErr, context.Canceled) {
				s.GenerationAgentApply = false
				if generationValidationActive(s.Validation) {
					s.Validation = GenerationValidation{Status: "failed", ErrorCode: "validation_interrupted"}
				}
				s.Message = ""
				a.RefreshIntegrations()
				return
			}
			if errors.Is(ctxErr, context.DeadlineExceeded) {
				s.GenerationAgentApply = false
				s.Validation = GenerationValidation{Status: "result_unknown", ErrorCode: "validation_timeout"}
				s.Message, s.Error = "", "等待验证超时，请重试。"
				a.RefreshIntegrations()
				return
			}
			s.Message = ""
			if err != nil {
				s.GenerationAgentApply = false
				s.Validation = GenerationValidation{Status: "failed"}
				s.Error = ControlUserError(err)
				return
			}
			s.Validation, s.Error = receipt, ""
			if generationValidationCanFinish(receipt) {
				a.finishAgentModelValidation(op, receipt)
			} else {
				s.GenerationAgentApply = false
			}
		})
	}()
}

func (a *Controller) cancelGenerationValidation() {
	s := &a.integrations
	if s.Busy || s.ValidationOperation == "" {
		return
	}
	s.GenerationAgentApply = false
	if s.ValidationCancel != nil {
		s.ValidationCancel()
		s.ValidationCancel = nil
	}
	s.Validation = GenerationValidation{Status: "failed", ErrorCode: "validation_interrupted"}
	s.Error, s.Message, s.MessageScope = "", "已停止验证", "generation"
}

// --- Delete ---

func (s *IntegrationState) generationDeleteBlock(id string) string {
	switch {
	case s.Generation.Active != nil && s.Generation.Active.ID == id:
		return "当前正在使用，切换模型后再删除"
	case s.Generation.Next != nil && s.Generation.Next.ID == id:
		return "请先改选下次启动使用的模型"
	}
	for _, v := range s.Generation.Validations {
		if v.Status != "queued" && v.Status != "running" && v.Status != "result_unknown" {
			continue
		}
		if (v.Reference != nil && v.Reference.ID == id) ||
			(v.Digest != "" && slices.ContainsFunc(s.Generation.Profiles[id], func(row GenerationRow) bool { return row.Digest == v.Digest })) {
			return "请先停止或核对这个模型的验证"
		}
	}
	return ""
}

func (a *Controller) deleteGeneration() {
	s := &a.integrations
	client, ok := a.accessClient()
	if !ok || s.Busy || s.DeleteProfile == nil || !a.canDispatch() {
		return
	}
	ref := *s.DeleteProfile
	if reason := s.generationDeleteBlock(ref.ID); reason != "" {
		s.DeleteError = reason
		return
	}
	s.Busy, s.DeleteError = true, ""
	revision, op := s.Generation.Revision, integrationOperation()
	a.goTimeout(20*time.Second, func(ctx context.Context) func() {
		var reply struct {
			Result generationDeletionReceipt `json:"result"`
		}
		err := client.request(ctx, "POST", "/api/generation/profiles/"+url.PathEscape(ref.ID)+"/delete",
			map[string]any{"expected_revision": revision, "operation_id": op, "profile_revision": ref.Revision}, &reply)
		dir, readErr := controlDo[GenerationDirectory](ctx, client, "GET", "/api/generation", nil)
		return func() {
			s.Busy = false
			if readErr == nil {
				s.Generation = dir
			}
			if rejection, ok := isClientRejection(err); ok && slices.Contains([]int{400, 401, 403, 404, 409}, rejection.Status) {
				s.DeleteError = "配置已变化或仍在使用，请重新读取后再删除。"
				return
			}
			if err != nil || reply.Result.ID != ref.ID || !reply.Result.Deleted {
				s.DeleteError = "删除失败，请稍后重试。"
				return
			}
			a.applyGenerationDeletion(ref.ID)
			s.Message, s.MessageScope = "模型配置已删除", "generation"
		}
	})
}

func (a *Controller) applyGenerationDeletion(profileID string) {
	s := &a.integrations
	delete(s.Generation.Profiles, profileID)
	if s.ProviderChoiceID == profileID {
		s.ProviderChoiceID = ""
	}
	delete(s.GenerationDrafts, profileID)
	for mode, id := range s.GenerationModeSelection {
		if id == profileID {
			delete(s.GenerationModeSelection, mode)
		}
	}
	if s.ProfileID == profileID {
		s.Editor, s.APIKey = false, ""
		s.KeyEpoch++
	}
	s.DeleteProfile, s.DeleteError, s.DeleteOpen = nil, "", false
}

// --- Synchronous activation ---

func (a *Controller) activateGenerationProfile(ref GenerationRef) {
	s := &a.integrations
	client, ok := a.accessClient()
	if !ok || s.Busy || !a.generationCanUse(&ref) || !a.canDispatch() {
		return
	}
	s.Busy, s.Error, s.AgentChoiceID, s.ProviderChoiceID = true, "", "", ""
	revision := s.Generation.Revision
	configPath := a.config.ConfigFile
	syncFirstInstall := a.config.FirstInstall != nil && configPath != "" && (a.config.FirstInstall.Setup || a.config.GenerationSetupOnly)
	a.goTimeout(20*time.Second, func(ctx context.Context) func() {
		err := client.request(ctx, "POST", "/api/generation/activate", map[string]any{
			"profile": ref, "expected_revision": revision, "operation_id": integrationOperation(),
		}, nil)
		dir, readErr := controlDo[GenerationDirectory](ctx, client, "GET", "/api/generation", nil)
		var reloaded *Config
		if err == nil && syncFirstInstall {
			if row, ok := dir.row(&ref); ok && len(row.Digest) == 64 {
				if exe, exeErr := os.Executable(); exeErr == nil {
					if prepared, openErr := bootstrap.OpenLocalRuntime(configPath, exe); openErr == nil {
						if actErr := bootstrap.ActivateFirstRuntime(ctx, prepared, bootstrap.FirstGenerationReference{ID: ref.ID, Revision: int64(ref.Revision)}, row.Digest, int64(dir.Revision)); actErr == nil {
							_ = bootstrap.ClearFirstSetupDeferred(configPath)
							if cfg, loadErr := LoadConfig(configPath); loadErr == nil {
								reloaded = &cfg
							}
						}
					}
				}
			}
		}
		return func() {
			s.Busy = false
			if readErr == nil {
				s.Generation = dir
			}
			if reloaded != nil {
				a.setConfig(*reloaded)
				a.setupDeferredMode = false
				if a.host.RuntimeConfigLoaded != nil {
					a.host.RuntimeConfigLoaded(*reloaded)
				}
			}
			if err != nil {
				s.Error = ControlUserError(err)
				return
			}
			s.Error, s.Message, s.MessageScope = "", "已切换提炼模型", "generation"
			if s.AgentModelPicker.ID == ref.ID {
				a.closeAgentModelPicker()
			}
		}
	})
}

// --- Validation display helpers ---

func generationValidationActive(v GenerationValidation) bool {
	return v.Status == "queued" || v.Status == "running"
}

func generationValidationCanFinish(v GenerationValidation) bool {
	return v.Status == "passed" || v.Status == "failed" ||
		(v.Status == "result_unknown" && v.ErrorCode != "" && v.ErrorCode != "validation_cleanup_unconfirmed")
}

var generationPhaseLabels = map[string]string{
	"queued": "正在等待执行", "prepare": "正在准备验证环境", "bridge_start": "正在启动 Agent 模型代理",
	"process_spawn": "正在启动验证进程", "probe": "正在向模型发送真实验证", "cleanup": "正在清理验证进程",
}

func generationValidationStageLabel(v GenerationValidation) string {
	if v.Status == "running" {
		return firstNonEmptyText(generationPhaseLabels[v.Phase], "正在验证")
	}
	return map[string]string{"queued": "验证已登记，正在等待执行", "passed": "验证通过", "failed": "验证未通过", "result_unknown": "验证结果未确认"}[v.Status]
}

func generationValidationElapsed(now, started time.Time, v GenerationValidation) time.Duration {
	if !generationValidationActive(v) {
		if v.ElapsedMs > 0 && v.ElapsedMs < float64(math.MaxInt64)/float64(time.Millisecond) {
			return time.Duration(v.ElapsedMs * float64(time.Millisecond))
		}
		return 0
	}
	if started.IsZero() && v.StartedAt > 0 && v.StartedAt < float64(math.MaxInt64)/float64(time.Second) {
		sec, frac := math.Modf(v.StartedAt)
		started = time.Unix(int64(sec), int64(frac*float64(time.Second)))
	}
	if started.IsZero() || now.Before(started) {
		return 0
	}
	return now.Sub(started)
}

func generationValidationSlowNotice(elapsed time.Duration, v GenerationValidation) string {
	if !generationValidationActive(v) || elapsed < 15*time.Second {
		return ""
	}
	return fmt.Sprintf("响应较慢（已等待 %d 秒）：模型或网络仍在处理中，无需重复点击。可继续等待或点击「停止验证」。", elapsed/time.Second)
}

var (
	validationDiagnosticCodes = map[string]string{
		"dns_resolution_failed": "DNS 解析失败", "connection_refused": "连接被拒绝", "connection_error": "连接异常",
		"probe_output_too_large": "验证回执超过大小上限", "probe_output_invalid_json": "验证回执无法解析",
		"probe_output_invalid_schema": "验证回执格式无效", "ollama_native_schema_unverified": "Ollama 结构化能力回执缺失或不匹配",
	}
	validationBridgeErrors = map[string]string{
		"pi_authentication_required": "Pi 需要登录",
	}
)

func validationBridgeErrorLabel(code string) string {
	if label := validationBridgeErrors[code]; label != "" {
		return label
	}
	return strings.TrimSuffix(generationValidationMessages[code], "。")
}

func generationValidationDiagnosticLine(v GenerationValidation) string {
	var parts []string
	if stage := generationPhaseLabels[firstNonEmptyText(v.DiagnosticStage, v.FailedPhase)]; stage != "" {
		parts = append(parts, "失败阶段："+strings.TrimPrefix(stage, "正在"))
	}
	if v.HTTPStatus >= 100 && v.HTTPStatus <= 599 {
		parts = append(parts, fmt.Sprintf("HTTP %d", v.HTTPStatus))
	}
	if label := validationDiagnosticCodes[v.DiagnosticCode]; label != "" && !slices.Contains(parts, label) {
		parts = append(parts, label)
	}
	if label := validationBridgeErrorLabel(v.BridgeErrorCode); label != "" {
		parts = append(parts, label)
	}
	if v.ProcessExitCode != nil && *v.ProcessExitCode != 0 {
		parts = append(parts, fmt.Sprintf("验证进程退出码 %d", *v.ProcessExitCode))
	}
	if elapsed := generationValidationElapsed(time.Time{}, time.Time{}, v); elapsed > 0 {
		parts = append(parts, fmt.Sprintf("耗时 %.1f 秒", elapsed.Seconds()))
	}
	return strings.Join(parts, " · ")
}

func (s *IntegrationState) canRetryGenerationValidation() bool {
	return (s.Validation.Status == "failed" || s.Validation.Status == "result_unknown") &&
		!s.Busy && s.cleanSaved() && (s.DraftMode != "agent_bridge" || s.availableProcessingBridge(s.BridgeKind))
}

func (a *Controller) retryGenerationValidation() {
	if a.integrations.canRetryGenerationValidation() {
		a.validateGeneration()
	}
}
