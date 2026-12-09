package settings

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math"
	"net/http"
	"os"
	"slices"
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
	StartupError           string                          `json:"startup_error"`
}

type generationProfileItem struct {
	ID, Title, Detail, Icon string
	Row                     GenerationRow
}
type generationProfileGroup struct {
	Key, Title string
	Items      []generationProfileItem
}

var (
	processingCLIKinds = []string{"codex", "pi", "traex", "antigravity"}
	providerToLabel    = map[string]string{"openai": "OpenAI", "anthropic": "Anthropic", "gemini": "Gemini", "custom": "OpenAI 兼容", "ollama": "Ollama"}
	labelToProvider    = map[string]string{"OpenAI": "openai", "Anthropic": "anthropic", "Gemini": "gemini", "OpenAI 兼容": "custom", "Ollama": "ollama"}
)

func (g *GenerationDirectory) UnmarshalJSON(data []byte) error {
	type rawDir GenerationDirectory
	var out GenerationDirectory
	var dir controlplane.GenerationDirectory
	if err := json.Unmarshal(data, &struct {
		*rawDir
		Profiles json.RawMessage `json:"profiles"`
	}{rawDir: (*rawDir)(&out)}); err != nil {
		return err
	}
	if err := json.Unmarshal(data, &dir); err != nil {
		return err
	}
	out.Revision, out.StartupError, out.Active, out.Next, out.Profiles = dir.Revision, dir.StartupError, dir.Active, dir.Next, dir.Profiles
	if out.OutputLanguage == "" && out.ModelStatus != nil {
		out.OutputLanguage = out.ModelStatus.OutputLanguage
	}
	*g = out
	return nil
}

func isProcessingCLIKind(kind string) bool { return slices.Contains(processingCLIKinds, kind) }

func (a *Controller) isDetectedProcessingCLI(kind string) bool {
	s := &a.integrations
	if !isProcessingCLIKind(kind) {
		return false
	}
	if slices.Contains(s.Generation.DetectedProcessingCLIs, kind) {
		return true
	}
	if s.GenerationLoaded && s.GenerationError == "" && s.Generation.DetectedProcessingCLIs != nil {
		return false
	}
	return slices.ContainsFunc(s.Connections.Connections, func(r AgentConnection) bool { return r.Detected && r.Kind == kind })
}

func agentSwitchModel(g GenerationDirectory, p GenerationProfile) string {
	return strings.ReplaceAll(generationAgentModelLabel(g, p), " / ", " · ")
}

func (a *Controller) detectedUnconfiguredProcessingCLIs() (out []bootstrap.RecommendedProcessingCLI) {
	for _, cli := range bootstrap.RecommendedProcessingCLIs() {
		if a.isDetectedProcessingCLI(cli.Kind) && !a.integrations.availableProcessingBridge(cli.Kind) {
			out = append(out, cli)
		}
	}
	return out
}

func (g GenerationDirectory) row(ref *GenerationRef) (GenerationRow, bool) {
	if ref != nil {
		for _, row := range g.Profiles[ref.ID] {
			if row.Revision == ref.Revision {
				return row, true
			}
		}
	}
	return GenerationRow{}, false
}

func (g GenerationDirectory) latestValidationRevision(digest string) (latest int64) {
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
		if v.Digest == digest && v.RegisteredRevision == latest {
			if op != "" {
				return "", GenerationValidation{}
			}
			op, res = id, v
		}
	}
	return op, res
}

func generationParameters(temperature, output string) (sampling *float64, tokens *int, err error) {
	if text := strings.TrimSpace(temperature); text != "" {
		if v, err := strconv.ParseFloat(text, 64); err != nil || math.IsNaN(v) || math.IsInf(v, 0) || v < 0 || v > 2 {
			return nil, nil, errors.New("采样温度须为 0 至 2 的数字")
		} else {
			sampling = &v
		}
	}
	if text := strings.TrimSpace(output); text != "" {
		if v, err := strconv.Atoi(text); err != nil || v < 1 || v > 131072 {
			return nil, nil, errors.New("最大输出 Token 须为 1 至 131072 的整数")
		} else {
			tokens = &v
		}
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

func generationWorkspaceGroups(g GenerationDirectory, mode string, includeCatalog ...bool) []generationProfileGroup {
	if mode == "agent_bridge" {
		byKind := map[string][]generationProfileItem{}
		for _, id := range slices.Sorted(maps.Keys(g.Profiles)) {
			if rows := g.Profiles[id]; len(rows) > 0 && rows[len(rows)-1].Profile.Mode == "agent_bridge" {
				row := rows[len(rows)-1]
				k := row.Profile.BridgeKind
				byKind[k] = append(byKind[k], generationProfileItem{id, generationBridgeLabel(k), generationDefaultModel(g, k), k, row})
			}
		}
		withCatalog := len(includeCatalog) > 0 && includeCatalog[0]
		var items []generationProfileItem
		for _, k := range processingCLIKinds {
			if len(byKind[k]) > 0 {
				items = append(items, byKind[k]...)
			} else if p, ok := g.AgentBridges[k]; ok || (withCatalog && g.hasAgentModelCatalog(k)) {
				if !ok {
					p = GenerationProfile{Mode: "agent_bridge", BridgeKind: k}
				}
				items = append(items, generationProfileItem{"agent-" + k, generationBridgeLabel(k), generationDefaultModel(g, k), k, GenerationRow{Profile: p}})
			}
		}
		return []generationProfileGroup{{Key: "agent", Title: "Agent CLI", Items: items}}
	}
	groups, counts := map[string]*generationProfileGroup{}, map[string]int{}
	for _, id := range slices.Sorted(maps.Keys(g.Profiles)) {
		if rows := g.Profiles[id]; len(rows) > 0 && rows[len(rows)-1].Profile.Mode != "agent_bridge" {
			row := rows[len(rows)-1]
			key, title := "provider:"+row.Profile.Provider+":"+row.Profile.Endpoint, firstNonEmptyText(providerToLabel[row.Profile.Provider], row.Profile.Provider)
			if groups[key] == nil {
				groups[key] = &generationProfileGroup{Key: key, Title: title}
				counts[title]++
			}
			groups[key].Items = append(groups[key].Items, generationProfileItem{ID: id, Title: row.Profile.Model, Row: row})
		}
	}
	result := make([]generationProfileGroup, 0, len(groups))
	for _, k := range slices.Sorted(maps.Keys(groups)) {
		grp := *groups[k]
		if counts[grp.Title] > 1 {
			grp.Title += " · " + grp.Items[0].Row.Profile.Endpoint
		}
		result = append(result, grp)
	}
	return result
}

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
		if d, ok := s.Generation.AgentBridges[p.BridgeKind]; ok {
			p.Model, p.BridgeProvider = d.Model, d.BridgeProvider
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
	return ternary(p.Mode == "provider", base+"|"+strings.TrimSpace(s.Temperature)+"|"+strings.TrimSpace(s.MaxOutputTokens),
		base+"|"+p.BridgeKind+"|"+p.BridgeProvider+"|"+p.AgentModelMode+"|"+p.ReasoningEffort)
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
	p := row.Profile
	s.Editor, s.ProfileID, s.DraftMode = true, id, p.Mode
	s.BridgeKind, s.BridgeProvider, s.Model, s.Endpoint = p.BridgeKind, p.BridgeProvider, p.Model, p.Endpoint
	s.MaxConcurrentRequests, s.AgentModelMode, s.ReasoningEffort = p.MaxConcurrentRequests, p.AgentModelMode, p.ReasoningEffort
	s.Temperature, s.MaxOutputTokens, s.APIKey = "", "", ""
	if p.Temperature != nil {
		s.Temperature = strconv.FormatFloat(*p.Temperature, 'g', -1, 64)
	}
	if p.MaxOutputTokens != nil {
		s.MaxOutputTokens = strconv.Itoa(*p.MaxOutputTokens)
	}
	s.CredentialVersion, s.CredentialConfigured, s.ProviderLabel = p.CredentialVersion, p.CredentialConfigured, providerToLabel[p.Provider]
	s.Saved, s.SavedSignature = &GenerationRef{ID: id, Revision: row.Revision}, s.signature()
	s.ValidationOperation, s.Validation = s.Generation.latestValidation(row.Digest)
	s.ValidationStartedAt = time.Time{}
}

func (a *Controller) runGenerationMutation(timeout time.Duration, reloadOnError bool, work func(context.Context, *api.Client) error, apply func(GenerationDirectory, error, error)) {
	client, ok := a.accessClient()
	if !ok || !a.canDispatch() {
		return
	}
	var dir GenerationDirectory
	var dirErr error
	a.runControl(timeout, client, func(ctx context.Context, apiCl *api.Client) error {
		err := work(ctx, apiCl)
		if err == nil || reloadOnError {
			dirErr = apiCl.ControlGeneration(ctx, &dir)
		} else {
			dirErr = err
		}
		return err
	}, func(err error) { a.integrations.Busy = false; apply(dir, dirErr, err) })
}

func (a *Controller) saveGeneration() { a.saveGenerationCandidate(false) }

func (a *Controller) saveGenerationCandidate(agentApply bool) {
	s := &a.integrations
	s.GenerationAgentApply = false
	if _, ok := a.accessClient(); !ok || s.Busy {
		return
	}
	profile := s.draftProfile()
	switch {
	case profile.Mode == "agent_bridge" && profile.Model == "":
		s.Error = "尚未读取到本机 CLI 的模型，请确认 CLI 已登录并重新检测。"
		return
	case s.generationParameterError() != nil:
		s.Error = s.generationParameterError().Error()
		return
	case profile.Model == "" || (profile.Mode == "provider" && (profile.Endpoint == "" || (profile.Provider != "ollama" && s.APIKey == "" && !s.CredentialConfigured))):
		s.Error = "请填写模型、API 地址和密钥"
		return
	}
	op, id, rev, key := integrationOperation(), s.ProfileID, s.Generation.Revision, ternary(profile.Provider == "ollama", "", s.APIKey)
	s.Busy, s.Error, s.APIKey = true, "", ""
	s.KeyEpoch++
	var resp struct {
		Result GenerationRef `json:"result"`
	}
	a.runGenerationMutation(25*time.Second, false, func(ctx context.Context, apiCl *api.Client) error {
		payload := map[string]any{"expected_revision": rev, "operation_id": op, "profile": profile}
		if key != "" {
			payload["api_key"] = key
		}
		err := apiCl.ControlSaveGenerationProfile(ctx, id, payload, &resp)
		key = ""
		delete(payload, "api_key")
		return err
	}, func(dir GenerationDirectory, dirErr, err error) {
		if err == nil {
			err = dirErr
		}
		if err != nil {
			s.GenerationAgentApply = false
			reenter := ternary(profile.Mode == "provider", "新密钥需要重新填写。", "")
			if rej, ok := isClientRejection(err); ok && (rej.Status == http.StatusConflict || rej.Code != "") {
				s.Error = "保存未通过：" + ControlUserError(err) + ternary(reenter != "", "；"+reenter, "")
			} else {
				s.Error = "保存未通过，请检查配置后再次保存。" + reenter
			}
			return
		}
		s.Generation = dir
		row, found := dir.row(&resp.Result)
		if !found {
			s.GenerationAgentApply, s.Error = false, "尚未找到原保存回执"
			return
		}
		s.editProfile(id, row)
		s.Message, s.MessageScope = "配置已保存，当前使用未改变", "generation"
		if agentApply && s.AgentModelPicker.ID == id {
			s.GenerationAgentApply = s.AgentModelPicker.ID == s.ProfileID
			a.validateGeneration()
			if !generationValidationActive(s.Validation) {
				s.GenerationAgentApply = false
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
	ref, rev, op := *s.Saved, s.Generation.Revision, integrationOperation()
	ctx, cancel := context.WithTimeout(context.Background(), 7*time.Minute)
	s.ValidationCancel, s.ValidationOperation, s.ValidationStartedAt = cancel, op, time.Now()
	s.Validation = GenerationValidation{Status: "running", Phase: "probe"}
	s.Error, s.Message, s.MessageScope = "", "正在验证…", "generation"
	vc := client
	vc.HTTP = controlplane.NewLoopbackHTTPClient(client.HTTP, 0)
	vc.HTTP.Timeout = 7 * time.Minute
	go func() {
		defer cancel()
		var receipt GenerationValidation
		valCl, err := vc.apiClient()
		if err == nil {
			err = valCl.ControlValidateGeneration(ctx, map[string]any{"expected_revision": rev, "operation_id": op, "profile": ref}, &receipt)
		}
		ctxErr, dir, readErr := ctx.Err(), GenerationDirectory{}, error(nil)
		if ctxErr == nil {
			rCtx, rCancel := context.WithTimeout(context.Background(), 15*time.Second)
			if readCl, clErr := client.apiClient(); clErr == nil {
				readErr = readCl.ControlGeneration(rCtx, &dir)
			} else {
				readErr = clErr
			}
			rCancel()
		}
		a.dispatch(func() {
			if s.ValidationOperation != op {
				return
			}
			s.ValidationCancel = nil
			if readErr == nil && ctxErr == nil {
				s.Generation = dir
			}
			switch {
			case errors.Is(ctxErr, context.Canceled):
				s.GenerationAgentApply, s.Message = false, ""
				if generationValidationActive(s.Validation) {
					s.Validation = GenerationValidation{Status: "failed", ErrorCode: "validation_interrupted"}
				}
				a.RefreshIntegrations()
			case errors.Is(ctxErr, context.DeadlineExceeded):
				s.GenerationAgentApply, s.Message, s.Error = false, "", "等待验证超时，请重试。"
				s.Validation = GenerationValidation{Status: "result_unknown", ErrorCode: "validation_timeout"}
				a.RefreshIntegrations()
			case err != nil:
				s.GenerationAgentApply, s.Message, s.Error = false, "", ControlUserError(err)
				s.Validation = GenerationValidation{Status: "failed"}
			default:
				s.Validation, s.Message, s.Error = receipt, "", ""
				if !generationValidationCanFinish(receipt) {
					s.GenerationAgentApply = false
					return
				}
				if !s.GenerationAgentApply || s.ValidationOperation != op || generationValidationActive(receipt) {
					return
				}
				s.GenerationAgentApply = false
				if receipt.Status == "passed" && s.AgentModelPicker.ID == s.ProfileID && s.cleanSaved() {
					if receipt.Reference == nil || *receipt.Reference != *s.Saved || !s.Generation.validated(s.Saved) {
						s.Error = "已收到验证结果，尚未能核对候选配置。"
						return
					}
					a.activateGenerationProfile(*s.Saved)
				}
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

func (s *IntegrationState) generationDeleteBlock(id string) string {
	switch {
	case s.Generation.Active != nil && s.Generation.Active.ID == id:
		return "当前正在使用，切换模型后再删除"
	case s.Generation.Next != nil && s.Generation.Next.ID == id:
		return "请先改选下次启动使用的模型"
	}
	for _, v := range s.Generation.Validations {
		if (v.Status == "queued" || v.Status == "running" || v.Status == "result_unknown") &&
			((v.Reference != nil && v.Reference.ID == id) || (v.Digest != "" && slices.ContainsFunc(s.Generation.Profiles[id], func(row GenerationRow) bool { return row.Digest == v.Digest }))) {
			return "请先停止或核对这个模型的验证"
		}
	}
	return ""
}

func (a *Controller) deleteGeneration() {
	s := &a.integrations
	if _, ok := a.accessClient(); !ok || s.Busy || s.DeleteProfile == nil || !a.canDispatch() {
		return
	}
	ref := *s.DeleteProfile
	if reason := s.generationDeleteBlock(ref.ID); reason != "" {
		s.DeleteError = reason
		return
	}
	s.Busy, s.DeleteError = true, ""
	rev, op := s.Generation.Revision, integrationOperation()
	var reply struct {
		Result struct {
			ID      string `json:"id"`
			Deleted bool   `json:"deleted"`
		} `json:"result"`
	}
	a.runGenerationMutation(20*time.Second, true, func(ctx context.Context, apiCl *api.Client) error {
		return apiCl.ControlDeleteGenerationProfile(ctx, ref.ID, map[string]any{"expected_revision": rev, "operation_id": op, "profile_revision": ref.Revision}, &reply)
	}, func(dir GenerationDirectory, dirErr, err error) {
		if dirErr == nil {
			s.Generation = dir
		}
		if rej, ok := isClientRejection(err); ok && slices.Contains([]int{400, 401, 403, 404, 409}, rej.Status) {
			s.DeleteError = "配置已变化或仍在使用，请重新读取后再删除。"
			return
		}
		if err != nil || reply.Result.ID != ref.ID || !reply.Result.Deleted {
			s.DeleteError = "删除失败，请稍后重试。"
			return
		}
		delete(s.Generation.Profiles, ref.ID)
		if s.ProviderChoiceID == ref.ID {
			s.ProviderChoiceID = ""
		}
		if s.ProfileID == ref.ID {
			s.Editor, s.APIKey = false, ""
			s.KeyEpoch++
		}
		s.DeleteProfile, s.DeleteError, s.DeleteOpen = nil, "", false
		s.Message, s.MessageScope = "模型配置已删除", "generation"
	})
}

func (a *Controller) activateGenerationProfile(ref GenerationRef) {
	s := &a.integrations
	if _, ok := a.accessClient(); !ok || s.Busy || !a.generationCanUse(&ref) || !a.canDispatch() {
		return
	}
	s.Busy, s.Error, s.AgentChoiceID, s.ProviderChoiceID = true, "", "", ""
	rev := s.Generation.Revision
	configPath := a.config.ConfigFile
	syncFirstInstall := a.config.FirstInstall != nil && configPath != "" && (a.config.FirstInstall.Setup || a.config.GenerationSetupOnly)
	var reloaded *Config
	a.runGenerationMutation(20*time.Second, true, func(ctx context.Context, apiCl *api.Client) error {
		err := apiCl.ControlActivateGeneration(ctx, map[string]any{"profile": ref, "expected_revision": rev, "operation_id": integrationOperation()}, nil)
		if err == nil && syncFirstInstall {
			var dir GenerationDirectory
			if apiCl.ControlGeneration(ctx, &dir) == nil {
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
		}
		return err
	}, func(dir GenerationDirectory, dirErr, err error) {
		if dirErr == nil {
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
	})
}

func generationValidationActive(v GenerationValidation) bool {
	return v.Status == "queued" || v.Status == "running"
}
func generationValidationCanFinish(v GenerationValidation) bool {
	return v.Status == "passed" || v.Status == "failed" || (v.Status == "result_unknown" && v.ErrorCode != "" && v.ErrorCode != "validation_cleanup_unconfirmed")
}

var (
	generationPhaseLabels = map[string]string{
		"queued": "正在等待执行", "prepare": "正在准备验证环境", "bridge_start": "正在启动 Agent 模型代理",
		"process_spawn": "正在启动验证进程", "probe": "正在向模型发送真实验证", "cleanup": "正在清理验证进程",
		"plain": "基础对话校验", "schema": "结构化输出校验", "quality": "提炼质量校验",
	}
	validationDiagnosticCodes = map[string]string{
		"dns_resolution_failed": "DNS 解析失败", "connection_refused": "连接被拒绝", "connection_error": "连接异常",
		"probe_output_too_large": "验证回执超过大小上限", "probe_output_invalid_json": "验证回执无法解析",
		"probe_output_invalid_schema": "验证回执格式无效", "ollama_native_schema_unverified": "Ollama 结构化能力回执缺失或不匹配",
	}
)

func generationValidationStageLabel(v GenerationValidation) string {
	if v.Status == "running" {
		return firstNonEmptyText(generationPhaseLabels[v.Phase], "正在验证")
	}
	return map[string]string{"queued": "验证已登记，正在等待执行", "passed": "验证通过", "failed": "验证未通过", "result_unknown": "验证结果未确认"}[v.Status]
}

func generationValidationElapsed(now, started time.Time, v GenerationValidation) time.Duration {
	if !generationValidationActive(v) {
		return ternary(v.ElapsedMs > 0 && v.ElapsedMs < float64(math.MaxInt64)/float64(time.Millisecond), time.Duration(v.ElapsedMs*float64(time.Millisecond)), 0)
	}
	if started.IsZero() && v.StartedAt > 0 && v.StartedAt < float64(math.MaxInt64)/float64(time.Second) {
		sec, frac := math.Modf(v.StartedAt)
		started = time.Unix(int64(sec), int64(frac*float64(time.Second)))
	}
	return ternary(!started.IsZero() && !now.Before(started), now.Sub(started), 0)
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
	if v.BridgeErrorCode != "" && v.BridgeErrorCode != v.ErrorCode {
		if v.BridgeErrorCode == "pi_authentication_required" {
			parts = append(parts, "Pi 需要登录")
		} else if label := strings.TrimSuffix(generationValidationMessages[v.BridgeErrorCode], "。"); label != "" {
			parts = append(parts, label)
		}
	}
	if code := firstNonEmptyText(v.BridgeErrorCode, v.ErrorCode); code != "" {
		if _, known := generationValidationMessages[code]; known {
			parts = append(parts, "错误码："+code)
		}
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
