package settings

import (
	"context"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/zwhu/memlane/app/api"
	"github.com/zwhu/memlane/internal/bootstrap"
	"github.com/zwhu/memlane/kit/agents"
	kitui "github.com/zwhu/memlane/kit/ui"
)

type agentModelOption struct {
	Model         string   `json:"model"`
	Provider      string   `json:"provider"`
	DisplayName   string   `json:"display_name"`
	Efforts       []string `json:"reasoning_efforts"`
	DefaultEffort string   `json:"default_reasoning_effort"`
}

type agentModelPicker struct {
	ID, Error                       string
	Draft                           GenerationProfile
	PrefillCLI, UsingSaved, Loading bool
	Models                          []agentModelOption
	Request                         uint64
}

func supportsAgentModelPicker(kind string) bool {
	return kind == "codex" || kind == "traex" || kind == "pi"
}
func (g GenerationDirectory) hasAgentModelCatalog(kind string) bool {
	return supportsAgentModelPicker(kind) && slices.Contains(g.AgentCatalogKinds, kind)
}
func (g GenerationDirectory) agentProfileAvailable(p GenerationProfile) bool {
	_, follow := g.AgentBridges[p.BridgeKind]
	if p.AgentModelMode == "custom" && !supportsAgentModelPicker(p.BridgeKind) {
		return false
	}
	return follow || (p.AgentModelMode == "custom" && g.hasAgentModelCatalog(p.BridgeKind))
}
func generationBridgeLabel(kind string) string {
	if spec, ok := lookupAgentNameSpec(kind); ok && spec.cli != "" {
		return spec.cli
	}
	return "Codex CLI"
}

func isAntigravityEffortToken(raw string) bool {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "none", "minimal", "low", "medium", "high", "xhigh", "max":
		return true
	default:
		return false
	}
}

// splitModelEffortSuffix 从带括号展示名（如 "Gemini 4 Neon (XHigh)"）或带档位后缀的变体 ID
// （如 "gemini-4-neon-xhigh"）中剥离思考强度档位；非档位后缀（如 "Orchestrator (Neon)"）原样返回。
func splitModelEffortSuffix(raw string) (base, effort string) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", ""
	}
	if strings.HasSuffix(trimmed, ")") {
		if idx := strings.LastIndex(trimmed, " ("); idx > 0 {
			cand := strings.TrimSpace(trimmed[idx+2 : len(trimmed)-1])
			if isAntigravityEffortToken(cand) {
				return strings.TrimSpace(trimmed[:idx]), strings.ToLower(cand)
			}
		}
	}
	if idx := strings.LastIndex(trimmed, "-"); idx > 0 && idx < len(trimmed)-1 {
		cand := trimmed[idx+1:]
		if isAntigravityEffortToken(cand) {
			return trimmed[:idx], strings.ToLower(cand)
		}
	}
	return trimmed, ""
}

func (o agentModelOption) matchesDefault(actual AgentModelDefaults) bool {
	if o.Provider != "" && o.Provider != actual.Provider {
		return false
	}
	if o.Model == actual.Model {
		return true
	}
	base, _ := splitModelEffortSuffix(actual.Model)
	if base == "" {
		return false
	}
	return strings.EqualFold(o.Model, base) || (o.DisplayName != "" && strings.EqualFold(o.DisplayName, base))
}

func generationDefaultModel(g GenerationDirectory, kind string) string {
	if actual, ok := g.AgentDefaults[kind]; ok && actual.Model != "" {
		parts := []string{actual.Model}
		_, embeddedEffort := splitModelEffortSuffix(actual.Model)
		for _, extra := range []string{actual.ReasoningEffort, actual.ThinkingLevel, actual.ServiceTier} {
			if extra == "" {
				continue
			}
			if embeddedEffort != "" && strings.EqualFold(extra, embeddedEffort) {
				continue
			}
			parts = append(parts, extra)
		}
		if kind == "antigravity" && actual.ConfigurationSource == "agy_cli_settings" {
			parts = append(parts, "agy 默认配置")
		}
		return strings.Join(parts, " · ")
	}
	if p, ok := g.AgentBridges[kind]; ok && p.Model != "" {
		return p.Model
	}
	return "未读取到当前模型"
}

func agentDefaultEffort(g GenerationDirectory, kind string) string {
	actual, ok := g.AgentDefaults[kind]
	if !ok {
		return ""
	}
	if kind == "pi" {
		return actual.ThinkingLevel
	}
	if actual.ReasoningEffort != "" {
		return actual.ReasoningEffort
	}
	if kind == "antigravity" {
		_, effort := splitModelEffortSuffix(actual.Model)
		return effort
	}
	return ""
}

func activeAgentEffectiveEffort(g GenerationDirectory) (id string, row GenerationRow, effective string, controllable bool) {
	if g.Active == nil {
		return "", GenerationRow{}, "", false
	}
	row, ok := g.row(g.Active)
	if !ok || row.Profile.Mode != "agent_bridge" || !supportsAgentModelPicker(row.Profile.BridgeKind) {
		return "", GenerationRow{}, "", false
	}
	kind := row.Profile.BridgeKind
	if row.Profile.AgentModelMode == "custom" {
		effective = firstNonEmptyText(row.Profile.ReasoningEffort, agentDefaultEffort(g, kind))
	} else {
		effective = agentDefaultEffort(g, kind)
	}
	return g.Active.ID, row, effective, true
}

func (a *Controller) openActiveAgentEffortSettings() {
	a.openSettingsFromDeferredBanner()
	id, row, _, ok := activeAgentEffectiveEffort(a.integrations.Generation)
	if !ok {
		return
	}
	a.integrations.DraftMode = "agent_bridge"
	if a.integrations.AgentModelPicker.ID != id {
		a.toggleAgentModelPicker(id, row)
	}
	a.integrations.AgentModelPicker.Draft.AgentModelMode = "custom"
}

func agentPickerEffortHint(g GenerationDirectory, p *agentModelPicker, onboarding bool) (string, bool) {
	if p.Draft.AgentModelMode == "custom" {
		idx, ok := p.selectedModel()
		if ok && len(p.Models[idx].Efforts) == 0 {
			return ternary(onboarding, "此模型由 CLI 管理思考强度，仅用于 Memlane 后台提炼。", "此模型由 CLI 管理思考强度。"), false
		}
		if ok {
			m := p.Models[idx]
			effective := firstNonEmptyText(p.Draft.ReasoningEffort, m.DefaultEffort, agentDefaultEffort(g, p.Draft.BridgeKind))
			if rec, lower := agents.LowerExtractionEffort(m.Efforts, effective); lower {
				return fmt.Sprintf("当前为高思考（%s），后台提炼耗时与消耗偏高；建议改用推荐档位（%s）以提速。", effective, rec), true
			}
		}
		return ternary(onboarding, "仅用于 Memlane 后台提炼，不改变 CLI 自身默认配置。", "只用于 Memlane 后台提炼。"), false
	}
	base := ternary(onboarding, "当前跟随 CLI 设置："+generationDefaultModel(g, p.Draft.BridgeKind), "当前 CLI 设置为 "+generationDefaultModel(g, p.Draft.BridgeKind)+"。")
	if eff := agentDefaultEffort(g, p.Draft.BridgeKind); supportsAgentModelPicker(p.Draft.BridgeKind) && agents.IsHighReasoningEffort(eff) {
		return base + " 后台提炼通常无需高思考，可切换「为提炼单独选择」调低。", true
	}
	return base, false
}

func generationAgentModelLabel(g GenerationDirectory, p GenerationProfile) string {
	if p.AgentModelMode != "custom" {
		return generationDefaultModel(g, p.BridgeKind)
	}
	return ternary(p.BridgeKind == "pi" && p.BridgeProvider != "", p.BridgeProvider+" · "+p.Model, p.Model) + " · " + firstNonEmptyText(p.ReasoningEffort, "模型默认")
}

func generationLabel(g GenerationDirectory, ref *GenerationRef) string {
	row, ok := g.row(ref)
	if !ok {
		return "尚未配置"
	}
	if row.Profile.Mode == "agent_bridge" {
		return generationBridgeLabel(row.Profile.BridgeKind) + " · " + generationAgentModelLabel(g, row.Profile)
	}
	return providerToLabel[row.Profile.Provider] + " · " + row.Profile.Model
}

func (a *Controller) selectGenerationProfile(id string, row GenerationRow) {
	s := &a.integrations
	s.GenerationAgentApply = false
	if s.Editor && s.ProfileID == id {
		return
	}
	s.editProfile(id, row)
	s.Error, s.Message = "", ""
	if row.Revision == 0 {
		s.Saved, s.SavedSignature = nil, ""
	}
}

func (a *Controller) chooseGenerationSource(mode string) {
	s := &a.integrations
	s.GenerationAgentApply = false
	if s.DraftMode != mode {
		a.closeAgentModelPicker()
	}
	if s.Busy || (s.Editor && s.DraftMode == mode) {
		return
	}
	for _, grp := range generationWorkspaceGroups(s.Generation, mode, true) {
		for _, item := range grp.Items {
			if mode == "agent_bridge" && !s.availableProcessingBridge(item.Icon) && !s.Generation.hasAgentModelCatalog(item.Icon) {
				continue
			}
			a.selectGenerationProfile(item.ID, item.Row)
			return
		}
	}
	p := ternary(mode == "agent_bridge", GenerationProfile{Mode: mode, BridgeKind: "codex"}, GenerationProfile{Mode: "provider", Provider: "openai"})
	a.selectGenerationProfile("api-"+integrationOperation(), GenerationRow{Profile: p})
}

func (a *Controller) discardGenerationDraft() {
	s := &a.integrations
	if s.Busy {
		return
	}
	s.GenerationAgentApply = false
	id, mode := s.ProfileID, s.DraftMode
	if rows := s.Generation.Profiles[id]; len(rows) > 0 {
		s.Editor = false
		a.selectGenerationProfile(id, rows[len(rows)-1])
		return
	}
	s.Editor, s.APIKey, s.ProfileID = false, "", ""
	a.chooseGenerationSource(mode)
}

func (s *IntegrationState) availableProcessingBridge(kind string) bool {
	_, ok := s.Generation.AgentBridges[kind]
	return ok
}
func (s *IntegrationState) hasAvailableProcessingBridge() bool {
	return len(s.Generation.AgentBridges) > 0
}
func (s *IntegrationState) showProcessingAgentRows() bool {
	active, ok := s.Generation.row(s.Generation.Active)
	return len(s.Generation.AgentBridges) > 0 || len(s.Generation.AgentCatalogKinds) > 0 || (ok && active.Profile.Mode == "agent_bridge")
}

func (a *Controller) generationCanUse(ref *GenerationRef) bool {
	s := &a.integrations
	row, ok := s.Generation.row(ref)
	if !ok {
		return false
	}
	if row.Profile.Mode == "agent_bridge" {
		if !s.Generation.agentProfileAvailable(row.Profile) {
			return false
		}
		if row.Profile.AgentModelMode != "custom" && !a.initialSetup {
			return true
		}
	}
	return s.Generation.validated(ref)
}

// --- 2A Agent Model Picker (Codex / TRAE / pi / Antigravity model + reasoning effort) ---

func (p agentModelPicker) selectedModel() (int, bool) {
	i := slices.IndexFunc(p.Models, func(o agentModelOption) bool { return o.Model == p.Draft.Model && o.Provider == p.Draft.BridgeProvider })
	return max(0, i), i >= 0
}

func (p agentModelPicker) canApply(g GenerationDirectory) bool {
	if !g.agentProfileAvailable(p.Draft) {
		return false
	}
	if p.Draft.AgentModelMode == "custom" {
		if !supportsAgentModelPicker(p.Draft.BridgeKind) {
			return false
		}
		if i, ok := p.selectedModel(); p.Loading || p.Error != "" || !ok || (p.Draft.ReasoningEffort != "" && !slices.Contains(p.Models[i].Efforts, p.Draft.ReasoningEffort)) {
			return false
		}
	}
	active, ok := g.row(g.Active)
	return !ok || g.Active.ID != p.ID || !sameAgentModelControls(active.Profile, p.Draft)
}

func sameAgentModelControls(l, r GenerationProfile) bool {
	if l.BridgeKind != r.BridgeKind {
		return false
	}
	if l.AgentModelMode != "custom" || r.AgentModelMode != "custom" {
		return l.AgentModelMode != "custom" && r.AgentModelMode != "custom"
	}
	return l.Model == r.Model && l.BridgeProvider == r.BridgeProvider && l.ReasoningEffort == r.ReasoningEffort
}

func (a *Controller) closeAgentModelPicker() {
	if s := &a.integrations; s.AgentModelPicker.ID != "" {
		s.AgentModelPicker, s.GenerationAgentApply, s.Error, s.Message = agentModelPicker{Request: s.AgentModelPicker.Request + 1}, false, "", ""
	}
}

func (a *Controller) toggleAgentModelPicker(id string, row GenerationRow) {
	s := &a.integrations
	if s.Busy {
		return
	}
	wasOpen := s.AgentModelPicker.ID == id
	a.closeAgentModelPicker()
	if wasOpen {
		return
	}
	if active, ok := s.Generation.row(s.Generation.Active); ok && s.Generation.Active.ID == id {
		row = active
	}
	a.selectGenerationProfile(id, row)
	p := &s.AgentModelPicker
	canCustomize := supportsAgentModelPicker(row.Profile.BridgeKind)
	p.ID, p.Draft, p.PrefillCLI = id, row.Profile, canCustomize && row.Profile.AgentModelMode != "custom"
	s.ValidationOperation, s.Validation = "", GenerationValidation{}
	if !canCustomize {
		p.Draft.AgentModelMode, p.Draft.ReasoningEffort = "", ""
	}
	if p.Draft.AgentModelMode != "custom" {
		if d, ok := s.Generation.AgentBridges[row.Profile.BridgeKind]; ok {
			p.Draft.Model, p.Draft.BridgeProvider = d.Model, d.BridgeProvider
		} else if canCustomize {
			actual := s.Generation.AgentDefaults[row.Profile.BridgeKind]
			p.Draft.AgentModelMode, p.Draft.Model, p.Draft.BridgeProvider = "custom", actual.Model, ternary(row.Profile.BridgeKind == "pi", actual.Provider, "")
		}
	}
	if canCustomize {
		a.loadAgentModels()
	}
}

func (a *Controller) loadAgentModels() {
	s, p := &a.integrations, &a.integrations.AgentModelPicker
	if !supportsAgentModelPicker(p.Draft.BridgeKind) {
		p.Loading, p.Error, p.Models = false, "", nil
		return
	}
	client, ok := a.accessClient()
	if !ok || !a.canDispatch() {
		p.Error = "无法读取可用模型"
		return
	}
	p.Request++
	req, kind := p.Request, p.Draft.BridgeKind
	p.Loading, p.Error = true, ""
	var resp struct {
		Models []agentModelOption `json:"models"`
	}
	a.runControl(35*time.Second, client, func(ctx context.Context, apiCl *api.Client) error {
		return apiCl.ControlGenerationAgentModels(ctx, kind, &resp)
	}, func(err error) {
		if p.Request != req {
			return
		}
		p.Loading = false
		if err != nil {
			p.Error = "无法读取可用模型"
			return
		}
		p.Models = resp.Models
		p.prefillCurrentCLI(s.Generation.AgentDefaults[kind])
	})
}

func (p *agentModelPicker) selectModel(i int) {
	p.Draft.Model, p.Draft.BridgeProvider, p.Draft.ReasoningEffort = p.Models[i].Model, p.Models[i].Provider, ""
}

func (p *agentModelPicker) prefillCurrentCLI(actual AgentModelDefaults) {
	if !p.PrefillCLI {
		return
	}
	p.PrefillCLI = false
	rawModel := p.Draft.Model
	_, parsedEffort := splitModelEffortSuffix(rawModel)
	i, found := p.selectedModel()
	if !found && rawModel != "" {
		base, _ := splitModelEffortSuffix(rawModel)
		if idx := slices.IndexFunc(p.Models, func(o agentModelOption) bool {
			if o.Provider != "" && p.Draft.BridgeProvider != "" && o.Provider != p.Draft.BridgeProvider {
				return false
			}
			return strings.EqualFold(o.Model, base) || (o.DisplayName != "" && strings.EqualFold(o.DisplayName, base))
		}); idx >= 0 {
			p.Draft.Model, p.Draft.BridgeProvider = p.Models[idx].Model, p.Models[idx].Provider
			i, found = idx, true
		}
	}
	if !found {
		if p.Draft.Model == "" && len(p.Models) > 0 {
			p.selectModel(0)
		}
		return
	}
	if m := p.Models[i]; m.matchesDefault(actual) {
		effort := ternary(p.Draft.BridgeKind == "pi", actual.ThinkingLevel, actual.ReasoningEffort)
		if effort == "" && p.Draft.BridgeKind == "antigravity" {
			_, actualEffort := splitModelEffortSuffix(actual.Model)
			effort = firstNonEmptyText(parsedEffort, actualEffort)
		}
		if effort != "" && slices.Contains(m.Efforts, effort) {
			p.Draft.ReasoningEffort = effort
		}
	}
}

func (a *Controller) applyAgentChoice(id string, profile GenerationProfile) {
	s := &a.integrations
	row := GenerationRow{Profile: GenerationProfile{Mode: "agent_bridge", BridgeKind: profile.BridgeKind}}
	if revs := s.Generation.Profiles[id]; len(revs) > 0 {
		row = revs[len(revs)-1]
	}
	s.editProfile(id, row)
	if row.Revision == 0 {
		s.Saved = nil
	}
	s.AgentModelMode, s.ReasoningEffort, s.Model, s.BridgeProvider, s.Error, s.Message = profile.AgentModelMode, profile.ReasoningEffort, profile.Model, profile.BridgeProvider, "", ""
	if draft := s.draftProfile(); s.cleanSaved() && draft.Model == row.Profile.Model && draft.BridgeProvider == row.Profile.BridgeProvider {
		if s.Generation.validated(s.Saved) {
			a.activateGenerationProfile(*s.Saved)
		} else {
			s.GenerationAgentApply = s.AgentModelPicker.ID == s.ProfileID
			a.validateGeneration()
			if !generationValidationActive(s.Validation) {
				s.GenerationAgentApply = false
			}
		}
		return
	}
	a.saveGenerationCandidate(true)
}

// --- Unified Generation Settings UI ---

func v4SelectionIndicator(tok *kitui.Tokens, c *ui.Context, selected bool) {
	box := ui.Box(c).Size(18, 18).Radius(9).Shrink(0)
	if selected {
		box.Background(tok.AccentSoft).AlignItems(ui.Center).Justify(ui.Center).Children(func() { ui.Icon(c, kitui.IconCheck).FontSize(12).TextColor(tok.Accent) })
	} else {
		box.Border(1, tok.BorderStrong).Background(ui.Transparent)
	}
}

func (a *Controller) generationSetupPage(c *ui.Context) {
	tok, s := a.tokens(), &a.integrations
	if s.generationReady() && !s.Editor && s.Generation.Active == nil && len(generationWorkspaceGroups(s.Generation, "provider")) > 0 {
		a.chooseGenerationSource("provider")
	}
	ui.Column(c).Fill().Padding(kitui.Sp6).Gap(kitui.Sp5).Background(tok.Bg).Children(func() {
		kitui.Text(c, tok, "配置记忆提炼", kitui.RoleHeading).FontSize(kitui.FSTitle)
		kitui.Text(c, tok, "选择提炼记忆的 Agent 或模型。", kitui.RoleMeta).LineHeight(1.7)
		ui.Scroll(c.Key("generation-first-setup")).Grow(1).MinHeight(0).Children(func() {
			kitui.GroupWrap(c, func() {
				a.generationConfiguration(c)
				if s.generationReady() && s.Editor && s.DraftMode == "provider" {
					kitui.Group(c, tok, "Provider 配置", "", nil, func() {
						ui.Column(c).FillWidth().Padding(kitui.Sp4).Children(func() { a.generationEditorContent(c, false) })
					})
				}
			})
		})
	})
}

func (a *Controller) generationConfiguration(c *ui.Context) {
	tok, s := a.tokens(), &a.integrations
	if !s.generationReady() {
		kitui.Group(c, tok, "提炼方式", "", nil, func() {
			kitui.Row(c, tok, kitui.RowOptions{
				Key:   "generation-unloaded",
				Title: "记忆提炼配置尚未载入",
				Desc:  "当前尚未读取到提炼模型配置，可点击右侧重新读取。",
				Error: s.GenerationError,
				Control: func() {
					kitui.SmallButton(c, tok, "读取记忆提炼配置", kitui.IconRefresh, a.RefreshIntegrations).Disabled(s.Busy || s.Loading)
				},
			})
		})
		return
	}
	if !s.Editor {
		mode := s.GenerationDraftMode
		if mode == "" {
			mode = ternary(s.showProcessingAgentRows(), "agent_bridge", "provider")
			if row, ok := s.Generation.row(s.Generation.Active); ok {
				mode = row.Profile.Mode
			} else if a.initialSetup && s.hasAvailableProcessingBridge() {
				mode = "agent_bridge"
			}
		}
		a.chooseGenerationSource(mode)
	}
	desc := "当前：" + generationLabel(s.Generation, s.Generation.Active)
	selected := ternary(s.DraftMode == "provider", 1, 0)
	groupActions := func() {
		kitui.Segmented(c, tok, "generation-source", "提炼方式", &selected, []string{"本机 Agent CLI", "模型 API"}, func() {
			if !s.Busy {
				a.chooseGenerationSource(ternary(selected == 1, "provider", "agent_bridge"))
			}
		})
		if s.DraftMode == "provider" {
			kitui.SmallButton(c, tok, "添加配置", kitui.IconPlus, func() {
				a.selectGenerationProfile("api-"+integrationOperation(), GenerationRow{Profile: GenerationProfile{Mode: "provider", Provider: "openai"}})
				s.GenerationProviderDialog = true
			}).Disabled(s.Busy)
		}
	}
	kitui.Group(c, tok, "提炼方式", desc, groupActions, func() {
		a.generationProfileRows(c)
	})
	a.generationProviderDialog(c)
	a.generationDeleteModal(c)
}

func (a *Controller) generationProfileRows(c *ui.Context) {
	tok, s, busy := a.tokens(), &a.integrations, a.integrations.Busy
	if s.DraftMode == "agent_bridge" && !s.showProcessingAgentRows() {
		a.emptyProcessingCLIGuide(c)
		return
	}
	groups := generationWorkspaceGroups(s.Generation, s.DraftMode, true)
	if len(groups) == 0 {
		kitui.Row(c, tok, kitui.RowOptions{
			Title: ternary(s.DraftMode == "provider", "尚未添加模型 API", "尚未添加配置"),
			Desc:  ternary(s.DraftMode == "provider", "点击右上角「添加配置」接入 OpenAI 兼容或本地 Ollama 服务", "可前往「Agent 连接」检查本机宿主。"),
		})
		return
	}
	var switchChoice func()
	var switchLabel string
	var switchDisabled bool
	for _, group := range groups {
		for _, item := range group.Items {
			id, row := item.ID, item.Row
			ref := &GenerationRef{ID: id, Revision: row.Revision}
			isAgent := item.Icon != ""
			isActive := s.Generation.Active != nil && ternary(isAgent, s.Generation.Active.ID == id, *s.Generation.Active == *ref)
			choiceID := ternary(isAgent, &s.AgentChoiceID, &s.ProviderChoiceID)
			isSelected := ternary(*choiceID != "", *choiceID == id, isActive)
			selectChoice := func() {
				if !busy {
					a.closeAgentModelPicker()
					*choiceID = ternary(isActive, "", id)
				}
			}
			if isAgent {
				kind := item.Icon
				canCustomize := supportsAgentModelPicker(kind)
				available := s.availableProcessingBridge(kind) || (canCustomize && s.Generation.hasAgentModelCatalog(kind))
				detail := item.Detail
				if canCustomize && row.Profile.AgentModelMode == "custom" {
					detail = "提炼专用 · " + agentSwitchModel(s.Generation, row.Profile)
				}
				if isActive {
					if active, ok := s.Generation.row(s.Generation.Active); ok {
						detail = agentSwitchModel(s.Generation, active.Profile)
					}
				}
				isOpen := available && s.AgentModelPicker.ID == id && !s.AgentModelPicker.UsingSaved
				reason := agentRowDisabledReason(true, available, a.isDetectedProcessingCLI(kind))
				rowDisabled := !available
				toggleRow := func() {
					if !busy && !rowDisabled {
						a.toggleAgentModelPicker(id, row)
					}
				}
				ui.Column(c.Key("agent-profile-item-" + id)).FillWidth().Gap(0).Children(func() {
					rowEl := kitui.Row(c, tok, kitui.RowOptions{
						Key: "model-profile-" + id,
						TitleExtra: func() {
							ui.Text(c, item.Title).Font(kitui.FontUI).FontSize(kitui.FSBody).FontWeight(500).
								TextColor(ternary(rowDisabled, tok.Text2, tok.Text1)).LineHeight(1.4)
						},
						DescExtra: func() {
							ui.Text(c, detail).FillWidth().MinWidth(0).Font(kitui.FontUI).FontSize(kitui.FSFootnote).FontWeight(400).
								TextColor(ternary(rowDisabled, tok.Text3, tok.Text2)).LineHeight(1.45)
						},
						Leading: func() {
							iconBox := ui.Box(c).Size(24, 24).Shrink(0).AlignItems(ui.Center).Justify(ui.Center).Children(func() { agentLogo(tok, c, agentCLIIcon(kind), 20) })
							if rowDisabled {
								iconBox.Opacity(0.65)
							}
						},
						Control: func() {
							switch {
							case isActive:
								kitui.Badge(c, tok, "使用中", "accent")
							case !available:
								kitui.Text(c, tok, reason, kitui.RoleMeta).TextColor(tok.Text3).SingleLine()
							case !s.Generation.agentProfileAvailable(row.Profile):
								kitui.Text(c, tok, "请先配置", kitui.RoleMeta).TextColor(tok.Text3)
							}
							if !rowDisabled {
								chev := ui.ButtonBase(c.Key("model-profile-toggle-"+id)).Role(ui.RoleButton).
									Label("配置模型："+id).
									Size(24, 24).Shrink(0).AlignItems(ui.Center).Justify(ui.Center).Radius(kitui.RadiusSmall).
									Cursor(ui.CursorPointer).Disabled(busy).
									Children(func() {
										ui.Icon(c, ternary(isOpen, kitui.IconDown, kitui.IconChev)).FontSize(14).
											TextColor(ternary(isOpen, tok.Accent, tok.Text3)).Shrink(0)
									}).OnClick(toggleRow)
								if reason != "" {
									chev.Description(reason).Tooltip(reason)
								}
							}
						},
					})
					if !rowDisabled {
						rowEl.Cursor(ui.CursorPointer).
							Background(kitui.HoverColor(rowEl, "v4-gen-cli-row-"+id, ui.Transparent, tok.Hover)).
							OnClick(toggleRow)
					}
					if isOpen {
						a.agentModelPickerContent(c, busy)
					}
				})
			} else {
				validated, reason, desc := s.Generation.validated(ref), s.generationDeleteBlock(id), group.Title+ternary(item.Detail != "", " · "+item.Detail, "")
				if isSelected && !isActive {
					switchLabel = item.Title + ternary(group.Title != "", "（"+group.Title+"）", "")
					switchChoice, switchDisabled = func() { a.selectGenerationProfile(id, row); a.activateGenerationProfile(*ref) }, busy || !a.generationCanUse(ref)
				}
				rowEl := kitui.Row(c, tok, kitui.RowOptions{
					Key: "model-profile-" + id, Title: item.Title, Desc: desc,
					Control: func() {
						kitui.Badge(c, tok, ternary(isActive, "使用中", ternary(validated, "已验证", "未验证")), ternary(isActive, "accent", ""))
						kitui.SmallButton(c, tok, "配置", nil, func() { a.selectGenerationProfile(id, row); s.GenerationProviderDialog = true }).Label("配置模型：" + id).Disabled(s.Busy)
						kitui.DangerOutlineButton(c, tok, "删除", true, func() { s.DeleteProfile, s.DeleteOpen, s.DeleteError = ref, true, "" }).Label("删除模型：" + id).Disabled(s.Busy || reason != "").Tooltip(reason)
						ui.ButtonBase(c.Key("model-profile-radio-"+id)).Role(ui.RoleRadio).Checked(isSelected).
							Label("选择模型："+id).Size(24, 24).Shrink(0).AlignItems(ui.Center).Justify(ui.Center).Radius(12).Cursor(ui.CursorPointer).
							Children(func() { v4SelectionIndicator(tok, c, isSelected) }).OnClick(selectChoice)
					},
				})
				rowEl.Cursor(ui.CursorPointer).Background(kitui.HoverColor(rowEl, "v4-gen-api-row-"+id, ui.Transparent, tok.Hover)).OnClick(selectChoice)
			}
		}
	}
	if switchChoice != nil {
		ui.Row(c).FillWidth().MinHeight(44).Padding(kitui.Sp2, kitui.Sp4).Gap(kitui.Sp3).AlignItems(ui.Center).Children(func() {
			if switchLabel != "" {
				kitui.Text(c, tok, "即将切换为 "+switchLabel, kitui.RoleMeta).TextColor(tok.Text2).SingleLine().Grow(1).MinWidth(0)
			} else {
				ui.Spacer(c)
			}
			kitui.SmallPrimaryButton(c, tok, ternary(s.Generation.Active == nil, "启用", "切换"), switchChoice).Disabled(switchDisabled)
		})
	}
}

func (a *Controller) agentModelPickerFields(c *ui.Context, locked bool) {
	tok, p := a.tokens(), &a.integrations.AgentModelPicker
	if p.Loading {
		kitui.Text(c, tok, "正在读取可用模型…", kitui.RoleMeta).TextColor(tok.Text2)
		return
	}
	if p.Error != "" {
		ui.Row(c).Gap(kitui.Sp2).AlignItems(ui.Center).Children(func() {
			kitui.Text(c, tok, p.Error, kitui.RoleMeta).TextColor(tok.Danger)
			kitui.SmallButton(c, tok, "重新读取", kitui.IconRefresh, a.loadAgentModels).Disabled(locked)
		})
		return
	}
	if len(p.Models) == 0 {
		kitui.Text(c, tok, "当前 CLI 未提供可选模型", kitui.RoleMeta).TextColor(tok.Text2)
		return
	}
	models := make([]kitui.SelectOption, 0, len(p.Models)+1)
	modelIndex, found := p.selectedModel()
	if !found {
		if p.Draft.Model != "" {
			kitui.Text(c, tok, "可选列表中没有「"+p.Draft.Model+"」，请重新选择。", kitui.RoleBody)
		}
		models = append(models, kitui.SelectOption{Value: "", Label: "选择模型"})
	}
	for i, m := range p.Models {
		label := firstNonEmptyText(m.DisplayName, m.Model)
		models = append(models, kitui.SelectOption{Value: strconv.Itoa(i), Label: ternary(m.Provider != "" && p.Draft.BridgeKind == "pi", m.Provider+" · "+label, label)})
	}
	effortLabels := map[string]string{"off": "关闭", "none": "无", "minimal": "极低", "low": "低", "medium": "中", "high": "高", "xhigh": "极高", "max": "最高"}
	ui.Row(c).FillWidth().Gap(kitui.Sp3).Children(func() {
		kitui.FormField(c, tok, kitui.FormFieldOptions{
			Label: "提炼模型",
			Control: func() {
				kitui.Select(c, tok, "agent-model-select", "提炼模型", ternary(found, strconv.Itoa(modelIndex), ""), models, locked, false, func(next string) {
					if idx, err := strconv.Atoi(next); err == nil && idx >= 0 && idx < len(p.Models) {
						p.Draft.Model, p.Draft.BridgeProvider, p.Draft.ReasoningEffort = p.Models[idx].Model, p.Models[idx].Provider, ""
					}
				}).FillWidth()
			},
		}).Grow(1).MinWidth(0)
		if found && len(p.Models[modelIndex].Efforts) > 0 {
			m := p.Models[modelIndex]
			recommended := agents.RecommendedExtractionEffort(m.Efforts)
			efforts := []kitui.SelectOption{{Value: "", Label: "模型默认" + ternary(m.DefaultEffort != "", "（"+m.DefaultEffort+"）", "")}}
			for _, e := range m.Efforts {
				label := ternary(effortLabels[e] != "", effortLabels[e]+"（"+e+"）", e)
				if e == recommended {
					label += " · 推荐"
				}
				efforts = append(efforts, kitui.SelectOption{Value: e, Label: label})
			}
			kitui.FormField(c, tok, kitui.FormFieldOptions{
				Label: "思考强度",
				Control: func() {
					kitui.Select(c, tok, "agent-effort-select", "思考强度", p.Draft.ReasoningEffort, efforts, locked, false, func(next string) { p.Draft.ReasoningEffort = next }).FillWidth()
				},
			}).Width(212)
		}
	})
}

func (a *Controller) agentModelPickerContent(c *ui.Context, busy bool) {
	tok, s, p := a.tokens(), &a.integrations, &a.integrations.AgentModelPicker
	if p.ID == "" {
		return
	}
	locked := busy || generationValidationActive(s.Validation)
	canCustomize := supportsAgentModelPicker(p.Draft.BridgeKind)
	insetCard(c, tok, "agent-model-picker-"+p.ID, "", kitui.Sp3, func() {
		ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(kitui.Sp2).Children(func() {
			kitui.Text(c, tok, "模型设置", kitui.RoleBody).FontWeight(500).TextColor(tok.Text1)
			ui.Spacer(c)
			if canCustomize {
				mode := ternary(p.Draft.AgentModelMode == "custom", 1, 0)
				kitui.Segmented(c, tok, "agent-model-mode", "提炼模型设置", &mode, []string{"跟随 CLI 设置", "为提炼单独选择"}, func() {
					if !locked {
						p.Draft.AgentModelMode = ternary(mode == 1, "custom", "")
					}
				}).Disabled(locked)
			} else {
				kitui.Text(c, tok, "跟随 CLI 设置", kitui.RoleMeta).TextColor(tok.Text3)
			}
		})
		if canCustomize && p.Draft.AgentModelMode == "custom" {
			a.agentModelPickerFields(c, locked)
			hint, warn := agentPickerEffortHint(s.Generation, p, false)
			kitui.Text(c, tok, hint, kitui.RoleMeta).TextColor(ternary(warn, tok.Warning, tok.Text2))
		} else {
			if s.availableProcessingBridge(p.Draft.BridgeKind) {
				hint, warn := agentPickerEffortHint(s.Generation, p, false)
				kitui.Text(c, tok, hint, kitui.RoleMeta).TextColor(ternary(warn, tok.Warning, tok.Text2))
			} else {
				kitui.Text(c, tok, "CLI 默认模型暂不能用于提炼，请单独选择提炼模型。", kitui.RoleMeta).TextColor(tok.Text2)
			}
		}
		if s.Busy {
			kitui.Text(c, tok, "正在保存候选配置…", kitui.RoleMeta).TextColor(tok.Text2)
		}
		if s.ProfileID == p.ID && sameAgentModelControls(p.Draft, s.draftProfile()) {
			a.generationValidationStatusFor(c, false)
		}
		if s.Error != "" {
			kitui.Text(c, tok, s.Error, kitui.RoleMeta).TextColor(tok.Danger)
		}
		if !generationValidationActive(s.Validation) {
			ui.Row(c).FillWidth().Justify(ui.End).AlignItems(ui.Center).Gap(kitui.Sp2).Children(func() {
				kitui.SmallPrimaryButton(c, tok, "验证并启用", func() {
					if p.ID != "" && !p.UsingSaved && !busy && p.canApply(s.Generation) {
						a.applyAgentChoice(p.ID, p.Draft)
					}
				}).Disabled(locked || !p.canApply(s.Generation))
			})
		}
	})
}

var providerSelectOptions = []kitui.SelectOption{
	{Value: "OpenAI", Label: "OpenAI"},
	{Value: "Anthropic", Label: "Anthropic"},
	{Value: "Gemini", Label: "Gemini"},
	{Value: "OpenAI 兼容", Label: "OpenAI 兼容"},
	{Value: "Ollama", Label: "Ollama"},
}

func (a *Controller) generationEditorContent(c *ui.Context, inDialog bool) {
	tok, s, locked := a.tokens(), &a.integrations, a.integrations.Busy
	fKey := func(name string) *ui.Context {
		return c.Key(fmt.Sprintf("generation-%s-%s-%d", name, s.ProfileID, s.KeyEpoch))
	}
	textField := func(title, key, label, placeholder string, value *string) ui.Element {
		return kitui.FormField(c, tok, kitui.FormFieldOptions{
			Label: title,
			Control: func() {
				ui.TextInput(fKey(key), value).Label(label).Placeholder(placeholder).FillWidth().Disabled(locked)
			},
		})
	}
	ui.Column(c.Key("generation-editor-fields-" + s.ProfileID)).FillWidth().Gap(kitui.Sp3).Children(func() {
		ui.Row(c).FillWidth().Gap(kitui.Sp3).Children(func() {
			kitui.FormField(c, tok, kitui.FormFieldOptions{
				Label: "供应商协议",
				Control: func() {
					kitui.Select(c, tok, fmt.Sprintf("generation-provider-%s-%d", s.ProfileID, s.KeyEpoch), "供应商协议", s.ProviderLabel, providerSelectOptions, locked, false, func(next string) {
						s.ProviderLabel = next
					}).FillWidth()
				},
			}).Grow(1).MinWidth(0)
			textField("模型 ID", "model", "提炼模型 ID", "实际模型 ID", &s.Model).Grow(1).MinWidth(0)
		})
		textField("API 地址", "endpoint", "Provider API 地址", "https://…", &s.Endpoint)
		ui.Row(c).FillWidth().Gap(kitui.Sp3).Children(func() {
			textField("采样温度（可选）", "temperature", "模型采样温度", "例如 0.6", &s.Temperature).Grow(1).MinWidth(0)
			textField("最大输出 Token（可选）", "output-tokens", "模型最大输出 Token", "例如 16384", &s.MaxOutputTokens).Grow(1).MinWidth(0)
		})
		if s.draftProfile().Provider != "ollama" {
			helper := ternary(s.CredentialConfigured, "已保存密钥；不会回填显示", "")
			kitui.FormField(c, tok, kitui.FormFieldOptions{
				Label:  "API Key",
				Helper: helper,
				Control: func() {
					ui.TextInput(c.Key(fmt.Sprintf("generation-key-%d", s.KeyEpoch)), &s.APIKey).Label("Provider API Key").Placeholder("已保存时留空保留").Password().FillWidth().Disabled(locked)
				},
			})
		} else {
			kitui.Text(c, tok, "填写 Ollama 地址，例如 http://127.0.0.1:11434，无需 API Key；模型需已在服务中可用。", kitui.RoleMeta).LineHeight(1.5)
		}
		if !inDialog {
			ui.Row(c).Gap(kitui.Sp2).AlignItems(ui.Center).Children(func() {
				kitui.PrimaryButton(c, tok, ternary(a.initialSetup, "保存草稿", "保存配置"), a.saveGeneration).Disabled(locked)
				kitui.OutlineButton(c, tok, ternary(s.draftProfile().Provider == "ollama", "验证（调用模型）", "验证（会消耗额度）"), nil, a.validateGeneration).Disabled(s.Busy || !s.cleanSaved() || generationValidationActive(s.Validation))
				kitui.GhostButton(c, tok, "取消修改", nil, a.discardGenerationDraft).Disabled(s.Busy)
			})
		}
		if !s.cleanSaved() {
			kitui.Text(c, tok, "配置有未保存修改。", kitui.RoleMeta)
		}
		a.generationValidationStatusFor(c, true)
		for _, msg := range []string{s.Message, s.Error} {
			if msg != "" {
				kitui.Text(c, tok, msg, kitui.RoleMeta).LineHeight(1.7)
			}
		}
	})
}

func (a *Controller) generationValidationStatusFor(c *ui.Context, retry bool) {
	tok, s := a.tokens(), &a.integrations
	if s.ValidationOperation == "" {
		return
	}
	prefix := ternary(!s.cleanSaved(), "已保存配置的原验证：", "")
	switch {
	case generationValidationActive(s.Validation):
		c.After(time.Second)
		elapsed := generationValidationElapsed(time.Now(), s.ValidationStartedAt, s.Validation)
		kitui.Text(c, tok, prefix+generationValidationStageLabel(s.Validation)+fmt.Sprintf(" · 已等待 %d 秒", elapsed/time.Second), kitui.RoleMeta)
		if elapsed >= 15*time.Second {
			kitui.Text(c, tok, fmt.Sprintf("响应较慢（已等待 %d 秒）：模型或网络仍在处理中，无需重复点击。可继续等待或点击「停止验证」。", elapsed/time.Second), kitui.RoleMeta).LineHeight(1.5)
		}
		kitui.DangerOutlineButton(c, tok, "停止验证", true, a.cancelGenerationValidation).Disabled(s.Busy).AlignSelf(ui.Start)
	case s.Validation.Status == "passed":
		kitui.Text(c, tok, prefix+"验证通过", kitui.RoleMeta)
	default:
		kitui.Text(c, tok, prefix+firstNonEmptyText(generationValidationMessages[s.Validation.ErrorCode], "验证未通过，请检查配置后重试。"), kitui.RoleMeta).TextColor(tok.Danger).LineHeight(1.5)
		if diag := generationValidationDiagnosticLine(s.Validation); diag != "" {
			kitui.Text(c, tok, diag, kitui.RoleMeta).LineHeight(1.5)
		}
		if s.Validation.ModeEvidence == "official_adapter_request" {
			if mode := map[string]string{"json_schema": "本次结构化请求：Schema", "json_schema_non_strict": "本次结构化请求：非严格 Schema", "json_object": "本次结构化请求：JSON 对象"}[s.Validation.StructuredMode]; mode != "" {
				kitui.Text(c, tok, mode, kitui.RoleMeta).LineHeight(1.5)
			}
		}
		if retry {
			kitui.SmallButton(c, tok, "重新验证", kitui.IconRefresh, func() {
				if s.canRetryGenerationValidation() {
					a.validateGeneration()
				}
			}).Disabled(!s.canRetryGenerationValidation()).AlignSelf(ui.Start)
		}
	}
}

var generationValidationMessages = map[string]string{
	"dns_resolution_failed": "无法解析模型服务地址。", "provider_connection_unconfirmed": "无法连接到模型服务，请检查地址和网络。",
	"provider_unavailable": "模型服务暂时不可用。", "probe_process_failed": "验证进程异常退出，请重试。",
	"probe_result_unconfirmed": "验证未完成，请重试。", "generation_bridge_changed_revalidate": "Agent 模型配置已变更，请重新验证。",
	"validation_interrupted": "验证已停止。", "validation_owner_interrupted": "验证期间服务中断，请重试。",
	"validation_cleanup_unconfirmed": "验证进程尚未完全退出，请稍后重试。", "validation_not_recorded": "未找到该次验证记录，请重新验证。",
	"pi_timeout": "pi 请求超时。", "pi_sleep_interrupted": "提炼过程中设备休眠，连接已中断。", "pi_cancelled": "pi 验证已取消。",
	"pi_connection_failed":   "pi 无法连接模型服务，请检查网络或代理。",
	"pi_stream_disconnected": "pi 模型连接中途断开。", "pi_rate_limited": "pi 触发模型限流，请稍后重试。",
	"pi_upstream_error": "pi 上游模型服务暂时异常。", "pi_authentication_required": "pi 模型凭据无效或已过期。",
	"pi_context_exceeded": "pi 请求超过模型上下文上限。", "pi_output_limit": "pi 模型输出达到长度上限。",
	"pi_quota_exceeded": "pi 模型额度或预算不足。", "pi_model_failed": "pi 模型请求失败。",
	"pi_process_unavailable":            "无法启动 pi 进程，请检查本机安装状态。",
	"pi_process_cleanup_unknown":        "无法确认 pi 进程是否已退出，请稍后重试。",
	"pi_transport_closed":               "pi 进程连接意外中断，请重试。",
	"pi_transport_closed_or_limit":      "pi 进程提前退出或单条响应超限，请重试。",
	"pi_transport_invalid":              "pi 返回了无法解析的协议数据。",
	"pi_terminal_incomplete":            "pi 响应未完整结束，请重试。",
	"pi_schema_failed":                  "pi 返回的内容不符合结构化格式要求。",
	"pi_native_schema_unconfirmed":      "pi 未能确认原生结构化输出绑定。",
	"pi_provider_schema_unsupported":    "当前 pi 供应商暂不支持原生结构化输出。",
	"pi_provider_configuration_invalid": "pi 供应商配置无效，请检查 models.json。",
	"pi_command_credential_unsupported": "pi 当前命令凭据配置不受支持。",
	"pi_tool_rejected":                  "pi 在提炼时请求执行工具，已被拦截。",
	"pi_tool_or_retry_rejected":         "pi 在提炼时触发工具调用或内部重试，已被拦截。",
	"pi_auto_compaction_unexpected":     "pi 在提炼时意外触发上下文压缩。",
	"pi_event_unrecognized":             "收到无法识别的 pi 协议事件。",
	"pi_prompt_rejected":                "pi 拒绝了当前提炼请求。", "pi_rpc_rejected": "pi RPC 指令被拒绝。",
	"pi_retry_or_terminal_invalid":    "pi 结束状态异常或尝试内部重试。",
	"pi_interactive_request_rejected": "pi 发起了交互式请求，已被拦截。",
	"pi_unexpected_startup_event":     "pi 启动时发送了意外事件。",
	"pi_model_or_state_changed":       "pi 运行时模型或会话状态与配置不一致。",
	"pi_thinking_level_changed":       "pi 运行时思考强度与配置不一致。",
	"codex_timeout":                   "CLI 请求超时。", "codex_sleep_interrupted": "提炼过程中设备休眠，连接已中断。",
	"codex_connection_failed": "CLI 无法连接模型服务，请检查网络或代理。", "codex_stream_disconnected": "CLI 模型连接中途断开，请重试。",
	"codex_upstream_error": "CLI 上游模型服务暂时异常，请稍后重试。", "codex_model_failed": "CLI 模型请求失败，请检查登录状态或更换模型后重试。",
	"codex_authentication_required":      "CLI 尚未登录或登录凭据已过期，请先在终端重新登录。",
	"codex_authentication_failed":        "CLI 登录凭据无效，请先在终端重新登录。",
	"codex_model_unavailable":            "当前所选模型在宿主中不可用，请更换模型后重试。",
	"codex_quota_exceeded":               "CLI 模型额度或预算不足，请检查账号额度。",
	"codex_rate_limited":                 "CLI 触发模型限流，请稍后重试。",
	"codex_context_exceeded":             "请求超过模型上下文上限，请更换上下文更大的模型。",
	"codex_schema_failed":                "模型返回的内容不符合结构化格式要求，请重试或更换模型。",
	"codex_schema_unsupported":           "此模型暂不支持所需的结构化输出格式，请更换模型。",
	"codex_process_unavailable":          "无法启动 CLI 进程，请检查本机安装状态。",
	"codex_process_cleanup_unknown":      "无法确认 CLI 进程是否已退出，请稍后重试。",
	"codex_transport_closed":             "CLI 进程连接意外中断，请重试。",
	"codex_transport_closed_or_limit":    "CLI 进程提前退出或单条响应超限，请重试。",
	"codex_unexpected_tool_execution":    "CLI 在提炼时尝试执行工具，已被安全拦截。",
	"codex_tool_or_rpc_rejected":         "CLI 在提炼时发起工具或交互请求，已被拦截。",
	"codex_event_unrecognized":           "收到无法识别的 CLI 协议事件，请检查 CLI 版本后重试。",
	"codex_model_or_permissions_changed": "CLI 运行时实际使用的模型或权限与配置不一致。",
	"antigravity_timeout":                "Antigravity CLI 请求超时。", "antigravity_sleep_interrupted": "提炼过程中设备休眠，连接已中断。",
	"antigravity_model_failed":                 "Antigravity CLI 模型请求失败。",
	"antigravity_authentication_required":      "Antigravity CLI 尚未登录或凭据已过期，请先重新登录。",
	"antigravity_account_location_unavailable": "当前账号地区暂不支持 Antigravity CLI 模型服务。",
	"antigravity_tools_not_isolated":           "当前 Antigravity CLI 无法隔离工具调用，请更新后重试。",
	"antigravity_schema_failed":                "Antigravity CLI 返回的内容不符合结构化格式要求。",
	"antigravity_schema_not_bound":             "Antigravity CLI 未能绑定结构化输出格式。",
	"antigravity_structured_output_missing":    "Antigravity CLI 未返回结构化输出内容。",
	"antigravity_process_unavailable":          "无法启动 Antigravity CLI 进程，请检查安装状态。",
	"antigravity_process_failed":               "Antigravity CLI 进程异常退出，请重试。",
	"antigravity_model_or_context_changed":     "Antigravity CLI 运行时模型或上下文与配置不一致。",
	"antigravity_tool_rejected":                "Antigravity CLI 在提炼时请求执行工具，已被拦截。",
	"traex_timeout":                            "TRAE CLI 请求超时。", "traex_connection_failed": "TRAE CLI 无法连接模型服务。",
	"traex_model_failed":               "TRAE CLI 模型请求失败。",
	"traex_tools_not_isolated":         "当前 TRAE CLI 缺少必需的工具隔离参数，请更新 TRAE CLI 或改用其他提炼方式。",
	"bridge_profile_mismatch":          "所选 CLI 与当前模型配置不匹配，请重新选择后重试。",
	"bridge_busy":                      "本机 CLI 代理正忙，请稍后重试。",
	"bridge_execution_failed":          "本机 CLI 代理执行失败，请检查 CLI 状态后重试。",
	"unsupported_generation_bridge":    "当前提炼方式不受支持。",
	"agent_catalog_unavailable":        "无法读取当前 CLI 的可用模型列表，请检查 CLI 安装和登录状态。",
	"agent_model_option_unavailable":   "所选模型或思考强度已不在当前 CLI 可用列表中，请重新选择。",
	"agent_bridge_unavailable":         "本机 Agent 模型代理未就绪，请检查服务状态后重试。",
	"invalid_generation_config":        "模型配置参数无效，请检查后重试。",
	"ollama_native_schema_unconfirmed": "Ollama 模型未通过原生结构化输出校验，请更换支持 JSON Schema 的模型。",
	"probe_plain_failed":               "基础对话校验未通过，模型未返回有效回复。",
	"probe_schema_failed":              "结构化输出校验未通过，模型未按 JSON Schema 返回有效结果。",
	"probe_quality_failed":             "提炼质量校验未通过，模型未能准确提取测试结论。",
	"authentication_failed":            "API 密钥无效，请检查凭据。", "permission_denied": "当前凭据没有访问此模型的权限。",
	"payment_required": "供应商额度或余额不足。", "quota_exhausted": "供应商可用额度已耗尽。",
	"rate_or_quota_limit": "触发限流或额度不足，请稍后重试。", "provider_refusal": "模型拒绝了验证请求。",
	"completion_truncated": "模型输出被截断，验证未通过。", "schema_validation_failed": "模型返回内容不符合结构化格式要求。",
	"native_schema_verification_failed": "模型接口未通过结构化输出检测。", "structured_output_unsupported": "此模型不支持所需的结构化输出。",
	"unsupported_model_parameters": "此模型不支持当前请求参数。", "plain_output_mismatch": "基础对话校验未通过。",
	"extraction_quality_failed": "结构化抽取校验未通过。", "provider_timeout": "模型响应超时，请重试。",
	"validation_timeout": "验证超时，请重试。", "provider_endpoint_or_model_not_found": "未找到配置的模型或 API 地址。",
	"provider_bad_request": "模型服务拒绝了请求，请检查配置。", "provider_redirect_rejected": "API 地址返回了重定向，请填写最终地址。",
	"unexpected_model_destination": "请求目标与已保存配置不一致。", "fallback_configuration_rejected": "配置包含不支持的回退模型。",
}

func (a *Controller) generationProviderDialog(c *ui.Context) {
	tok, s := a.tokens(), &a.integrations
	if !s.GenerationProviderDialog || !s.Editor || s.DraftMode != "provider" {
		return
	}
	clearKey := func() { s.APIKey = ""; s.KeyEpoch++ }
	kitui.Dialog(c, tok, &s.GenerationProviderDialog, kitui.DialogOptions{
		Key: "provider-dialog-" + s.ProfileID, Title: "Provider 配置", CloseLabel: "关闭 Provider 配置",
		Width: kitui.DialogLarge, ScrollBody: true,
		CancelText: "取消", ConfirmText: ternary(a.initialSetup, "保存草稿", "保存配置"),
		CancelDisabled: s.Busy, ConfirmDisabled: s.Busy,
		Hint: "保存配置不会自动启用此模型", OnCancel: clearKey, OnConfirm: a.saveGeneration,
		ExtraFooter: func() {
			if !s.cleanSaved() {
				kitui.GhostButton(c, tok, "取消修改", nil, a.discardGenerationDraft).Disabled(s.Busy)
			}
			kitui.OutlineButton(c, tok, ternary(s.draftProfile().Provider == "ollama", "验证（调用模型）", "验证（会消耗额度）"), nil, a.validateGeneration).Disabled(s.Busy || !s.cleanSaved() || generationValidationActive(s.Validation))
		},
		Body: func() { a.generationEditorContent(c, true) },
	})
	if !s.GenerationProviderDialog {
		clearKey()
	}
}

func (a *Controller) generationDeleteModal(c *ui.Context) {
	tok, s := a.tokens(), &a.integrations
	if s.DeleteProfile == nil {
		return
	}
	ref := *s.DeleteProfile
	kitui.Dialog(c, tok, &s.DeleteOpen, kitui.DialogOptions{
		Key: "delete-generation-" + ref.ID, Title: "删除模型配置？", Width: kitui.DialogSmall, Danger: true,
		CancelText: "取消", ConfirmText: "确认删除", ConfirmLabel: "确认删除模型：" + ref.ID,
		Hint: "此操作不可撤销（删除确认不绑定回车键）", CancelDisabled: s.Busy, ConfirmDisabled: s.Busy || s.generationDeleteBlock(ref.ID) != "",
		OnCancel: func() { s.DeleteProfile, s.DeleteOpen = nil, false }, OnConfirm: a.deleteGeneration,
		Body: func() {
			kitui.Text(c, tok, generationLabel(s.Generation, &ref), kitui.RoleBody).FontSize(kitui.FSBody).TextColor(tok.Text1).MaxLines(3)
			kitui.Text(c, tok, "已保存在本地记忆库中的历史记忆与原始记录不受影响。", kitui.RoleMeta).LineHeight(1.5)
			if s.DeleteError != "" {
				kitui.Text(c, tok, s.DeleteError, kitui.RoleMeta).TextColor(tok.Danger).MaxLines(3)
			}
		},
	})
	if !s.DeleteOpen {
		s.DeleteProfile = nil
	}
}

func (a *Controller) emptyProcessingCLIGuide(c *ui.Context) {
	tok, s := a.tokens(), &a.integrations
	unconfigured := a.detectedUnconfiguredProcessingCLIs()
	hasDetected := len(unconfigured) > 0
	heading, recheck, clis := "未检测到可用于记忆提炼的本地 CLI 工具", "已装好，重新检测", bootstrap.RecommendedProcessingCLIs()
	desc := "把对话自动整理成记忆需要一个后台提炼工具。你可以安装下面任意一个 CLI（复用已有账号额度），或改用直接调用模型 API / Ollama。" +
		ternary(a.initialSetup, "也可以点击「暂不配置提炼，先进入 Memlane」，稍后再配置。", "")
	if hasDetected {
		clis = unconfigured
		names := make([]string, len(unconfigured))
		for i, cli := range unconfigured {
			names[i] = cli.DisplayName
		}
		heading, recheck = "已检测到本机 CLI，请先完成登录与默认模型配置", "已登录，重新检测"
		desc = fmt.Sprintf("已检测到 %s，但尚未读到默认模型配置。请先在终端完成登录并选择默认模型后点击「已登录，重新检测」%s",
			strings.Join(names, "、"), ternary(a.initialSetup, "；也可以改用模型 API / Ollama，或先进入 Memlane 稍后配置。", "，也可以改用模型 API / Ollama。"))
	}
	hostName := "当前 Agent"
	for _, r := range s.Connections.Connections {
		if (r.Detected || captureConnection(r)) && takeoverAgentName(r.Kind) != "" {
			hostName = takeoverAgentName(r.Kind)
			break
		}
	}
	kitui.Row(c, tok, kitui.RowOptions{
		Key: "empty-processing-cli-guide", Title: heading, Desc: desc,
		LeadingAlignTop: true, Leading: func() { kitui.StatusDot(c, tok, "run") },
	})
	for _, cl := range clis {
		opts := kitui.RowOptions{
			Key: ternary(hasDetected, "detected-unconfigured-cli-", "recommended-cli-") + cl.Kind, Title: cl.DisplayName,
			Desc: ternary(hasDetected, strings.TrimPrefix(strings.TrimPrefix(cl.LoginHint, "安装后"), "安装并"), cl.LoginHint),
			Control: func() {
				if !hasDetected && cl.InstallCommand != "" {
					kitui.SmallButton(c, tok, "复制命令", kitui.IconCopy, func() {
						c.WriteClipboard(cl.InstallCommand)
						s.Message = "已复制 " + cl.DisplayName + " 安装命令"
					}).Label("复制命令 " + cl.DisplayName)
				}
				if cl.DocsURL != "" {
					kitui.SmallButton(c, tok, "查看文档", nil, func() {
						if a.host.OpenExternalURL != nil {
							if err := a.host.OpenExternalURL(cl.DocsURL); err != nil {
								s.Message = bootstrap.RedactInstallerText(err.Error())
							}
						}
					}).Label("查看文档 " + cl.DisplayName).Disabled(a.host.OpenExternalURL == nil)
				}
			},
		}
		if !hasDetected && cl.InstallCommand != "" {
			opts.DescExtra = func() {
				ui.Text(c, cl.InstallCommand).Font(kitui.FontMono).FontSize(kitui.FSCaption).TextColor(tok.Text2).LineHeight(1.45)
			}
		}
		kitui.Row(c, tok, opts)
	}
	ui.Column(c.Key("empty-processing-cli-actions")).FillWidth().Padding(kitui.Sp3, kitui.Sp4).Gap(kitui.Sp2).Children(func() {
		ui.Row(c).FillWidth().Gap(kitui.Sp2).Children(func() {
			kitui.SmallButton(c, tok, recheck, kitui.IconRefresh, a.RefreshIntegrations).Disabled(s.Busy || s.Loading)
			if !hasDetected {
				kitui.SmallButton(c, tok, "复制指令，让 "+hostName+" 帮我安装 CLI", kitui.IconCopy, func() {
					c.WriteClipboard(agentTakeoverInstallCLIPrompt(hostName))
					s.Message, s.MessageScope = "已复制 CLI 安装指令", "generation"
				})
			}
			kitui.SmallButton(c, tok, "改用模型 API / Ollama", nil, func() { a.chooseGenerationSource("provider") }).Disabled(s.Busy)
		})
		if s.Message != "" && s.MessageScope != "connections" {
			kitui.Text(c, tok, s.Message, kitui.RoleMeta)
		}
	})
}

// agentRowDisabledReason 说明 CLI 行为何不可选（行内可见文案，同时作为配置按钮与单选节点的 AX 描述）。
// 可选时返回空串。
func agentRowDisabledReason(inline, available, detected bool) string {
	switch {
	case !available:
		return ternary(detected, "待登录配置", "未检测到 CLI")
	case !inline:
		return "暂不支持单独配置，跟随宿主设置"
	}
	return ""
}
