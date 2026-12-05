package settings

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/url"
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
	HandoffAvailable       bool                            `json:"handoff_available"`
	ActiveHandoff          *GenerationHandoffReceipt       `json:"active_handoff,omitempty"`
	Revision               int64                           `json:"revision"`
	Active                 *GenerationRef                  `json:"active"`
	Next                   *GenerationRef                  `json:"next"`
	Profiles               map[string][]GenerationRow      `json:"profiles"`
	Validations            map[string]GenerationValidation `json:"validations"`
	NextError              string                          `json:"next_error"`
	StartupError           string                          `json:"startup_error"`
}

type GenerationHandoffReceipt struct {
	Operation string        `json:"operation_id"`
	Reference GenerationRef `json:"reference"`
	Status    string        `json:"status"`
	Reason    string        `json:"reason"`
	Cancelled int           `json:"cancelled_sessions"`
}

type GenerationHandoffDirectory struct {
	Handoff *GenerationHandoffReceipt `json:"handoff"`
	Pending int                       `json:"pending_sessions"`
	Running int                       `json:"running_sessions"`
	Unknown int                       `json:"unconfirmed_sessions"`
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

	generationValidationPollInterval       = 2 * time.Second
	errGenerationValidationExitUnconfirmed = errors.New("尚未确认验证进程已退出")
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

func (g GenerationDirectory) handoffTarget(ref GenerationRef) string {
	if row, ok := g.row(&ref); ok {
		if row.Profile.Mode == "agent_bridge" {
			return generationBridgeLabel(row.Profile.BridgeKind)
		}
		if row.Profile.Model != "" {
			return row.Profile.Model
		}
	}
	return firstNonEmptyText(ref.ID, "新模型")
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

func (a *Controller) generationAction(action string) {
	client, ok := a.accessClient()
	s := &a.integrations
	if !ok || s.Busy || !s.cleanSaved() || (action != "validations" && action != "next") ||
		(s.DraftMode == "agent_bridge" && !s.Generation.agentProfileAvailable(s.draftProfile())) ||
		(action == "next" && !a.generationCanUse(s.Saved)) {
		return
	}
	ref, revision, op := *s.Saved, s.Generation.Revision, integrationOperation()
	s.Busy, s.Error = true, ""
	if action == "validations" {
		s.ValidationOperation, s.Validation, s.ValidationStartedAt = op, GenerationValidation{Status: "queued", Phase: "queued"}, time.Now()
	}
	a.goTimeout(20*time.Second, func(ctx context.Context) func() {
		method, varReceipt, varResult := "POST", GenerationValidation{}, any(nil)
		var target any = &varReceipt
		if action == "next" {
			method, target = "PUT", &varResult
		}
		err := client.request(ctx, method, "/api/generation/"+action, map[string]any{"expected_revision": revision, "operation_id": op, "profile": ref}, target)
		dir, readErr := controlDo[GenerationDirectory](ctx, client, "GET", "/api/generation", nil)
		return func() {
			s.Busy = false
			if readErr == nil {
				s.Generation = dir
			}
			if err != nil {
				s.Error = err.Error()
				if action == "next" {
					return
				}
			} else if action == "next" {
				s.Message, s.MessageScope = "已设为下次启动使用", "generation"
				return
			} else if varReceipt.Status == "passed" || varReceipt.Status == "failed" || varReceipt.Status == "result_unknown" {
				s.Validation, s.Message, s.MessageScope = varReceipt, "", ""
				if generationValidationCanFinish(varReceipt) {
					a.finishAgentModelValidation(op, varReceipt)
				} else {
					s.GenerationAgentApply = false
				}
				return
			} else {
				if generationValidationActive(varReceipt) {
					s.Validation = varReceipt
				}
				s.Message, s.MessageScope = "正在验证…", "generation"
			}
			if action == "validations" {
				if rejected, ok := isClientRejection(err); ok && rejected.Code != "operation_id_conflict" {
					s.Validation, s.GenerationAgentApply = GenerationValidation{Status: "failed"}, false
					return
				}
				a.pollGenerationValidation(op)
			}
		}
	})
}

// --- Validation polling & cancellation ---

func generationValidationPath(operation string) string {
	return "/api/generation/validations/" + url.PathEscape(operation)
}

func (c ProjectControlClient) readGenerationValidation(parent context.Context, operation string, out *GenerationValidation) error {
	ctx, cancel := context.WithTimeout(parent, 10*time.Second)
	defer cancel()
	return c.request(ctx, http.MethodGet, generationValidationPath(operation), nil, out)
}

func (c ProjectControlClient) stopGenerationValidation(operation string, revision int64) error {
	var receipt struct {
		Result struct {
			Operation string `json:"operation_id"`
			Exited    bool   `json:"local_process_exited"`
		} `json:"result"`
	}
	if err := c.requestWithTimeout(25*time.Second, http.MethodDelete, generationValidationPath(operation), map[string]any{"expected_revision": revision, "operation_id": integrationOperation()}, &receipt); err != nil {
		return err
	}
	if receipt.Result.Operation != operation || !receipt.Result.Exited {
		return errGenerationValidationExitUnconfirmed
	}
	return nil
}

func (a *Controller) pollGenerationValidation(operation string) {
	a.pollGenerationValidationWithTiming(operation, generationValidationPollInterval, 7*time.Minute)
}

func (a *Controller) pollGenerationValidationWithTiming(operation string, interval, budget time.Duration) {
	client, ok := a.accessClient()
	if !ok || operation == "" {
		return
	}
	if a.integrations.ValidationCancel != nil {
		a.integrations.ValidationCancel()
	}
	parent, stop := context.WithTimeout(context.Background(), budget)
	a.integrations.ValidationCancel = stop
	agentApply := a.integrations.GenerationAgentApply
	go func() {
		defer stop()
		defer func() {
			if errors.Is(parent.Err(), context.DeadlineExceeded) {
				a.dispatch(func() {
					if s := &a.integrations; s.ValidationOperation == operation && generationValidationActive(s.Validation) {
						s.GenerationAgentApply, s.Error = false, "等待验证回执超时，请核对原验证；不会重新发起验证。"
					}
				})
			}
		}()
		for {
			var receipt GenerationValidation
			err := client.readGenerationValidation(parent, operation, &receipt)
			if parent.Err() != nil {
				return
			}
			var refreshed *GenerationDirectory
			if agentApply && err == nil && receipt.Status == "passed" {
				ctx, cancel := context.WithTimeout(parent, 15*time.Second)
				if dir, dirErr := controlDo[GenerationDirectory](ctx, client, "GET", "/api/generation", nil); dirErr == nil {
					refreshed = &dir
				}
				cancel()
			}
			terminal := err != nil || !generationValidationActive(receipt)
			a.dispatch(func() {
				s := &a.integrations
				if s.ValidationOperation != operation {
					return
				}
				if terminal {
					s.Message = ""
				}
				if err != nil {
					s.GenerationAgentApply = false
					if isControlNotFound(err) {
						s.Validation = GenerationValidation{Status: "result_unknown", ErrorCode: "validation_not_recorded"}
						s.Error = "未找到该次验证记录，可能尚未成功提交，可点击「重新验证」重新发起。"
					} else {
						s.Error = "验证回执暂时不可用，请核对原验证"
					}
				} else {
					s.Validation = receipt
					if generationValidationCanFinish(receipt) {
						if refreshed != nil {
							s.Generation = *refreshed
						}
						a.finishAgentModelValidation(operation, receipt)
					} else if terminal {
						s.GenerationAgentApply = false
					}
				}
				if terminal && refreshed == nil {
					a.RefreshIntegrations()
				}
			})
			if terminal {
				return
			}
			select {
			case <-time.After(interval):
			case <-parent.Done():
				return
			}
		}
	}()
}

func (a *Controller) cancelGenerationValidation() {
	client, ok := a.accessClient()
	s := &a.integrations
	if !ok || s.Busy || s.ValidationOperation == "" {
		return
	}
	s.GenerationAgentApply = false
	if s.ValidationCancel != nil {
		s.ValidationCancel()
		s.ValidationCancel = nil
	}
	s.Busy, s.Error = true, ""
	op, revision := s.ValidationOperation, s.Generation.Revision
	go func() {
		err := client.stopGenerationValidation(op, revision)
		a.dispatch(func() {
			s.Busy = false
			switch {
			case IsControlErrorCode(err, http.StatusNotFound, "generation_validation_not_found"):
				s.Validation, s.Message = GenerationValidation{Status: "result_unknown", ErrorCode: "validation_not_recorded"}, ""
				s.Error = "未找到该次验证记录，可能尚未成功提交，可点击「重新验证」重新发起。"
				a.RefreshIntegrations()
				return
			case errors.Is(err, errGenerationValidationExitUnconfirmed):
				s.Error = "尚未确认验证进程已退出，请核对原验证"
			case err != nil:
				s.Error = "停止验证的结果未确认，请核对原验证"
			default:
				s.Error, s.Message, s.MessageScope = "", "已请求停止验证；远端请求结果仍以回执为准", "generation"
			}
			a.pollGenerationValidation(op)
		})
	}()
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
	a.goTimeout(20*time.Second, func(ctx context.Context) func() {
		err := client.request(ctx, "POST", "/api/generation/activate", map[string]any{
			"profile": ref, "expected_revision": revision, "operation_id": integrationOperation(),
		}, nil)
		dir, readErr := controlDo[GenerationDirectory](ctx, client, "GET", "/api/generation", nil)
		return func() {
			s.Busy = false
			if readErr == nil {
				s.Generation = dir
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
		a.generationAction("validations")
	}
}
