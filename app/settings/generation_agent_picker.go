package settings

import (
	"context"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/egoist/mygo/ui"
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
	ID         string
	Draft      GenerationProfile
	PrefillCLI bool
	UsingSaved bool
	Models     []agentModelOption
	Loading    bool
	Error      string
	Request    uint64
}

func supportsAgentModelPicker(kind string) bool {
	return kind == "codex" || kind == "traex" || kind == "pi"
}

func (g GenerationDirectory) hasAgentModelCatalog(kind string) bool {
	return supportsAgentModelPicker(kind) && slices.Contains(g.AgentCatalogKinds, kind)
}

func (g GenerationDirectory) agentProfileAvailable(profile GenerationProfile) bool {
	_, follow := g.AgentBridges[profile.BridgeKind]
	return follow || (profile.AgentModelMode == "custom" && g.hasAgentModelCatalog(profile.BridgeKind))
}

func (p agentModelPicker) selectedModel() (int, bool) {
	for i, opt := range p.Models {
		if opt.Model == p.Draft.Model && opt.Provider == p.Draft.BridgeProvider {
			return i, true
		}
	}
	return 0, false
}

func (p agentModelPicker) canApply(g GenerationDirectory) bool {
	if !g.agentProfileAvailable(p.Draft) {
		return false
	}
	if p.Draft.AgentModelMode == "custom" {
		i, ok := p.selectedModel()
		if p.Loading || p.Error != "" || !ok {
			return false
		}
		if level := p.Draft.ReasoningEffort; level != "" && !slices.Contains(p.Models[i].Efforts, level) {
			return false
		}
	}
	active, ok := g.row(g.Active)
	if !ok || g.Active.ID != p.ID {
		return true
	}
	return !sameAgentModelControls(active.Profile, p.Draft)
}

func sameAgentModelControls(left, right GenerationProfile) bool {
	if left.BridgeKind != right.BridgeKind {
		return false
	}
	if left.AgentModelMode != "custom" || right.AgentModelMode != "custom" {
		return left.AgentModelMode != "custom" && right.AgentModelMode != "custom"
	}
	return left.Model == right.Model && left.BridgeProvider == right.BridgeProvider && left.ReasoningEffort == right.ReasoningEffort
}

func (a *Controller) closeAgentModelPicker() {
	s := &a.integrations
	if s.AgentModelPicker.ID == "" {
		return
	}
	s.AgentModelPicker = agentModelPicker{Request: s.AgentModelPicker.Request + 1}
	s.GenerationAgentApply = false
	s.Error, s.Message = "", ""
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
	s.AgentModelPicker.ID = id
	s.AgentModelPicker.Draft = row.Profile
	s.AgentModelPicker.PrefillCLI = row.Profile.AgentModelMode != "custom"
	s.ValidationOperation = ""
	s.Validation = GenerationValidation{}
	if row.Profile.AgentModelMode != "custom" {
		if defaults, ok := s.Generation.AgentBridges[row.Profile.BridgeKind]; ok {
			s.AgentModelPicker.Draft.Model, s.AgentModelPicker.Draft.BridgeProvider = defaults.Model, defaults.BridgeProvider
		} else {
			s.AgentModelPicker.Draft.AgentModelMode = "custom"
			actual := s.Generation.AgentDefaults[row.Profile.BridgeKind]
			s.AgentModelPicker.Draft.Model = actual.Model
			if row.Profile.BridgeKind == "pi" {
				s.AgentModelPicker.Draft.BridgeProvider = actual.Provider
			}
		}
	}
	a.loadAgentModels()
}

func (a *Controller) loadAgentModels() {
	s := &a.integrations
	p := &s.AgentModelPicker
	client, ok := a.accessClient()
	if !ok || !a.canDispatch() {
		p.Error = "无法读取可用模型"
		return
	}
	p.Request++
	request, kind := p.Request, p.Draft.BridgeKind
	p.Loading, p.Error = true, ""
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		var response struct {
			Models []agentModelOption `json:"models"`
		}
		err := client.request(ctx, "GET", "/v1/generation/agent-models?"+url.Values{"kind": {kind}}.Encode(), nil, &response)
		a.dispatch(func() {
			if p.Request != request {
				return
			}
			p.Loading = false
			if err != nil {
				p.Error = "无法读取可用模型"
				return
			}
			p.Models = response.Models
			p.prefillCurrentCLI(s.Generation.AgentDefaults[kind])
		})
	}()
}

func (p *agentModelPicker) prefillCurrentCLI(actual AgentModelDefaults) {
	if !p.PrefillCLI {
		return
	}
	p.PrefillCLI = false
	i, found := p.selectedModel()
	if !found {
		if p.Draft.Model == "" && len(p.Models) > 0 {
			p.selectModel(0)
		}
		return
	}
	model := p.Models[i]
	if model.Model != actual.Model || (model.Provider != "" && model.Provider != actual.Provider) {
		return
	}
	effort := actual.ReasoningEffort
	if p.Draft.BridgeKind == "pi" {
		effort = actual.ThinkingLevel
	}
	if effort != "" && slices.Contains(model.Efforts, effort) {
		p.Draft.ReasoningEffort = effort
	}
}

func (p *agentModelPicker) selectModel(i int) {
	model := p.Models[i]
	p.Draft.Model, p.Draft.BridgeProvider = model.Model, model.Provider
	p.Draft.ReasoningEffort = ""
}

func (a *Controller) canStartAgentChoice() bool {
	s := &a.integrations
	handoff := s.activeHandoffReceipt()
	return !a.environment.Busy && !s.Busy && !s.HandoffOpen && s.HandoffOperation == "" &&
		s.SaveOperation == "" && s.Generation.HandoffAvailable && !s.hasPendingGeneration() &&
		(handoff == nil || !isConfirmingHandoffStatus(handoff.Status))
}

func (a *Controller) useAgentModelRow(id string, row GenerationRow) {
	s := &a.integrations
	if !a.canStartAgentChoice() || !supportsAgentModelPicker(row.Profile.BridgeKind) ||
		!s.Generation.agentProfileAvailable(row.Profile) || (s.Generation.Active != nil && s.Generation.Active.ID == id) {
		return
	}
	a.closeAgentModelPicker()
	s.AgentModelPicker.ID, s.AgentModelPicker.Draft, s.AgentModelPicker.UsingSaved = id, row.Profile, true
	a.applyAgentChoice(id, row.Profile)
}

func (a *Controller) applyAgentModelPicker() {
	p := a.integrations.AgentModelPicker
	if p.ID != "" && !p.UsingSaved && a.canStartAgentChoice() && p.canApply(a.integrations.Generation) {
		a.applyAgentChoice(p.ID, p.Draft)
	}
}

func (a *Controller) applyAgentChoice(id string, profile GenerationProfile) {
	s := &a.integrations
	// Start from the newest saved revision for retry, including candidates whose
	// previous validation failed or whose handoff was cancelled.
	row := GenerationRow{Profile: GenerationProfile{Mode: "agent_bridge", BridgeKind: profile.BridgeKind}}
	if revisions := s.Generation.Profiles[id]; len(revisions) > 0 {
		row = revisions[len(revisions)-1]
	}
	s.editProfile(id, row)
	if row.Revision == 0 {
		s.Saved = nil
	}
	s.AgentModelMode, s.ReasoningEffort = profile.AgentModelMode, profile.ReasoningEffort
	s.Model, s.BridgeProvider = profile.Model, profile.BridgeProvider
	s.Error, s.Message = "", ""
	draft := s.draftProfile()
	if s.cleanSaved() && draft.Model == row.Profile.Model && draft.BridgeProvider == row.Profile.BridgeProvider {
		if s.Generation.validated(s.Saved) {
			a.openGenerationHandoff(s.Saved)
		} else {
			a.validateAgentModelCandidate()
		}
		return
	}
	a.saveGenerationCandidate(true)
}

func (a *Controller) validateAgentModelCandidate() {
	s := &a.integrations
	s.GenerationAgentApply = s.AgentModelPicker.ID == s.ProfileID
	a.generationAction("validations")
	if !s.Busy {
		s.GenerationAgentApply = false
	}
}

func (a *Controller) finishAgentModelValidation(operation string, receipt GenerationValidation) {
	s := &a.integrations
	if !s.GenerationAgentApply || s.ValidationOperation != operation || generationValidationActive(receipt) {
		return
	}
	s.GenerationAgentApply = false
	if receipt.Status != "passed" || s.AgentModelPicker.ID != s.ProfileID || !s.cleanSaved() {
		return
	}
	if receipt.Reference == nil || *receipt.Reference != *s.Saved || !s.Generation.validated(s.Saved) {
		s.Error = "已收到验证结果，尚未能核对候选配置。"
		return
	}
	a.openGenerationHandoff(s.Saved)
}

func effortPickerLabel(effort string) string {
	label := map[string]string{"off": "关闭", "none": "无", "minimal": "极低", "low": "低", "medium": "中", "high": "高", "xhigh": "极高", "max": "最高"}[effort]
	if label == "" {
		return effort
	}
	return label + "（" + effort + "）"
}

func (a *Controller) agentModelPickerFields(c *ui.Context, locked bool) {
	tok, p := a.tokens(), &a.integrations.AgentModelPicker
	if p.Loading {
		kitui.Text(c, tok, "正在读取可用模型…", kitui.RoleMeta).TextColor(tok.Text2)
		return
	}
	if p.Error != "" {
		ui.Row(c).Gap(sp2).AlignItems(ui.Center).Children(func() {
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
	for i, model := range p.Models {
		label := model.DisplayName
		if label == "" {
			label = model.Model
		}
		if model.Provider != "" && p.Draft.BridgeKind == "pi" {
			label = model.Provider + " · " + label
		}
		models = append(models, kitui.SelectOption{Value: strconv.Itoa(i), Label: label})
	}
	value := ""
	if found {
		value = strconv.Itoa(modelIndex)
	}
	ui.Row(c).FillWidth().Gap(sp3).Children(func() {
		ui.Column(c).Grow(1).MinWidth(0).Gap(sp1).Children(func() {
			kitui.Text(c, tok, "提炼模型", kitui.RoleMeta).TextColor(tok.Text2)
			kitui.Select(c, tok, "agent-model-select", "提炼模型", value, models, locked, false, func(next string) {
				if index, err := strconv.Atoi(next); err == nil && index >= 0 && index < len(p.Models) {
					p.selectModel(index)
				}
			}).FillWidth()
		})
		if found && len(p.Models[modelIndex].Efforts) > 0 {
			model := p.Models[modelIndex]
			defaultLabel := "模型默认"
			if model.DefaultEffort != "" {
				defaultLabel += "（" + model.DefaultEffort + "）"
			}
			efforts := []kitui.SelectOption{{Value: "", Label: defaultLabel}}
			for _, effort := range model.Efforts {
				efforts = append(efforts, kitui.SelectOption{Value: effort, Label: effortPickerLabel(effort)})
			}
			ui.Column(c).Width(192).Gap(sp1).Children(func() {
				kitui.Text(c, tok, "思考强度", kitui.RoleMeta).TextColor(tok.Text2)
				kitui.Select(c, tok, "agent-effort-select", "思考强度", p.Draft.ReasoningEffort, efforts, locked, false, func(next string) {
					p.Draft.ReasoningEffort = next
				}).FillWidth()
			})
		}
	})
}

func (a *Controller) agentRowChoiceStatus(c *ui.Context) {
	s, tok := &a.integrations, a.tokens()
	if !s.Busy && !generationValidationActive(s.Validation) && s.Error == "" {
		return
	}
	ui.Column(c).FillWidth().Padding(sp2, sp4).Gap(sp2).Children(func() {
		if s.Busy && s.SaveOperation != "" {
			kitui.Text(c, tok, "正在保存候选配置…", kitui.RoleMeta).TextColor(tok.Text2)
		}
		a.generationValidationStatusFor(c, false)
		if s.Error != "" {
			kitui.Text(c, tok, s.Error, kitui.RoleMeta).TextColor(tok.Danger)
		}
	})
}

func (a *Controller) agentModelPickerContent(c *ui.Context, busy bool) {
	tok, s := a.tokens(), &a.integrations
	p := &s.AgentModelPicker
	if p.ID == "" {
		return
	}
	locked := busy || s.hasPendingGeneration()
	ui.Column(c.Key("agent-model-picker-"+p.ID)).FillWidth().Padding(sp3, sp4, sp3, sp4).Gap(sp3).Children(func() {
		ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(sp2).Children(func() {
			kitui.Text(c, tok, "模型设置", kitui.RoleBody).FontWeight(500)
			ui.Spacer(c)
			mode := 0
			if p.Draft.AgentModelMode == "custom" {
				mode = 1
			}
			kitui.Segmented(c, tok, "agent-model-mode", "提炼模型设置", &mode, []string{"跟随 CLI 设置", "为提炼单独选择"}, func() {
				if locked {
					return
				}
				p.Draft.AgentModelMode = ""
				if mode == 1 {
					p.Draft.AgentModelMode = "custom"
				}
			}).Disabled(locked)
		})
		if p.Draft.AgentModelMode == "custom" {
			a.agentModelPickerFields(c, locked)
			hint := "只用于 Memlane 后台提炼。"
			if index, ok := p.selectedModel(); ok && len(p.Models[index].Efforts) == 0 {
				hint = "此模型由 CLI 管理思考强度。"
			}
			kitui.Text(c, tok, hint, kitui.RoleMeta).TextColor(tok.Text2)
		} else if s.availableProcessingBridge(p.Draft.BridgeKind) {
			kitui.Text(c, tok, "当前 CLI 设置为 "+generationDefaultModel(s.Generation, p.Draft.BridgeKind)+"。", kitui.RoleMeta).TextColor(tok.Text2)
		} else {
			kitui.Text(c, tok, "CLI 默认模型暂不能用于提炼，请单独选择提炼模型。", kitui.RoleMeta).TextColor(tok.Text2)
		}
		if s.Busy && s.SaveOperation != "" {
			kitui.Text(c, tok, "正在保存候选配置…", kitui.RoleMeta).TextColor(tok.Text2)
		}
		if s.ProfileID == p.ID && sameAgentModelControls(p.Draft, s.draftProfile()) {
			a.generationValidationStatusFor(c, false)
		}
		if s.Error != "" {
			kitui.Text(c, tok, s.Error, kitui.RoleMeta).TextColor(tok.Danger)
		}
		if !s.Generation.HandoffAvailable {
			kitui.Text(c, tok, "当前服务暂不支持启用此配置", kitui.RoleMeta).TextColor(tok.Text2)
		}
		ui.Row(c).FillWidth().Justify(ui.End).Gap(sp2).Children(func() {
			kitui.SmallButton(c, tok, "取消", nil, a.closeAgentModelPicker).Disabled(busy)
			buttonTokens := *tok
			if tok.Dark {
				buttonTokens.OnAccent = tok.Bg
			}
			kitui.SmallPrimaryButton(c, &buttonTokens, "验证并启用", a.applyAgentModelPicker).Disabled(
				locked || !s.Generation.HandoffAvailable || !p.canApply(s.Generation))
		})
	})
}

func generationAgentModelLabel(g GenerationDirectory, p GenerationProfile) string {
	if p.AgentModelMode != "custom" {
		return generationDefaultModel(g, p.BridgeKind)
	}
	model := p.Model
	if p.BridgeKind == "pi" && p.BridgeProvider != "" {
		model = p.BridgeProvider + " · " + model
	}
	parts := []string{model}
	if p.ReasoningEffort != "" {
		parts = append(parts, p.ReasoningEffort)
	} else {
		parts = append(parts, "模型默认")
	}
	return strings.Join(parts, " / ")
}
