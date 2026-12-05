package settings

import (
	"context"
	"fmt"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/zwhu/memlane/internal/bootstrap"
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

func supportsAgentModelPicker(kind string) bool { return kind == "codex" || kind == "traex" || kind == "pi" }

func (g GenerationDirectory) hasAgentModelCatalog(kind string) bool {
	return supportsAgentModelPicker(kind) && slices.Contains(g.AgentCatalogKinds, kind)
}

func (g GenerationDirectory) agentProfileAvailable(p GenerationProfile) bool {
	_, follow := g.AgentBridges[p.BridgeKind]
	return follow || (p.AgentModelMode == "custom" && g.hasAgentModelCatalog(p.BridgeKind))
}

func generationBridgeLabel(kind string) string {
	switch kind {
	case "pi":
		return "pi CLI"
	case "traex":
		return "TRAE CLI"
	case "antigravity":
		return "Gemini CLI"
	default:
		return "Codex CLI"
	}
}

func generationDefaultModel(g GenerationDirectory, kind string) string {
	if actual, ok := g.AgentDefaults[kind]; ok && actual.Model != "" {
		parts := []string{actual.Model}
		for _, extra := range []string{actual.ReasoningEffort, actual.ThinkingLevel, actual.ServiceTier} {
			if extra != "" {
				parts = append(parts, extra)
			}
		}
		if kind == "antigravity" && actual.ConfigurationSource == "agy_cli_settings" {
			parts = append(parts, "agy CLI 默认配置")
		}
		return strings.Join(parts, " / ")
	}
	if p, ok := g.AgentBridges[kind]; ok && p.Model != "" {
		return p.Model
	}
	return "未读取到当前模型"
}

func generationAgentModelLabel(g GenerationDirectory, p GenerationProfile) string {
	if p.AgentModelMode != "custom" {
		return generationDefaultModel(g, p.BridgeKind)
	}
	model := p.Model
	if p.BridgeKind == "pi" && p.BridgeProvider != "" {
		model = p.BridgeProvider + " · " + model
	}
	return model + " / " + firstNonEmptyText(p.ReasoningEffort, "模型默认")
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

// --- Workspace draft & selection ---

func (s *IntegrationState) rememberGenerationDraft() {
	if !s.Editor || s.ProfileID == "" {
		return
	}
	if s.GenerationDrafts == nil {
		s.GenerationDrafts = map[string]generationEditorDraft{}
	}
	if s.GenerationModeSelection == nil {
		s.GenerationModeSelection = map[string]string{}
	}
	s.GenerationDrafts[s.ProfileID] = generationEditorDraft{
		Profile: s.draftProfile(), Model: s.Model, Endpoint: s.Endpoint, ProviderLabel: s.ProviderLabel,
		APIKey: s.APIKey, Temperature: s.Temperature, MaxOutputTokens: s.MaxOutputTokens,
		Saved: s.Saved, SavedSignature: s.SavedSignature, SaveOperation: s.SaveOperation,
		ValidationOperation: s.ValidationOperation, ValidationStartedAt: s.ValidationStartedAt,
		CredentialConfigured: s.CredentialConfigured, Validation: s.Validation, Error: s.Error, Message: s.Message,
	}
	s.GenerationModeSelection[s.DraftMode] = s.ProfileID
}

func (a *Controller) selectGenerationProfile(id string, row GenerationRow) {
	s := &a.integrations
	s.GenerationAgentApply = false
	if s.Editor && s.ProfileID == id {
		return
	}
	s.rememberGenerationDraft()
	s.HandoffOpen, s.HandoffRef = false, nil
	s.HandoffRequest++
	s.editProfile(id, row)
	s.Error, s.Message = "", ""
	if row.Revision == 0 {
		s.Saved, s.SavedSignature = nil, ""
	}
	if d, ok := s.GenerationDrafts[id]; ok {
		s.DraftMode, s.BridgeKind, s.BridgeProvider = d.Profile.Mode, d.Profile.BridgeKind, d.Profile.BridgeProvider
		s.AgentModelMode, s.ReasoningEffort, s.MaxConcurrentRequests = d.Profile.AgentModelMode, d.Profile.ReasoningEffort, d.Profile.MaxConcurrentRequests
		s.Model, s.Endpoint, s.ProviderLabel, s.APIKey = d.Model, d.Endpoint, d.ProviderLabel, d.APIKey
		s.Temperature, s.MaxOutputTokens, s.CredentialVersion, s.CredentialConfigured = d.Temperature, d.MaxOutputTokens, d.Profile.CredentialVersion, d.CredentialConfigured
		s.Saved, s.SavedSignature, s.SaveOperation = d.Saved, d.SavedSignature, d.SaveOperation
		s.ValidationOperation, s.Validation, s.ValidationStartedAt = d.ValidationOperation, d.Validation, d.ValidationStartedAt
		s.Error, s.Message = d.Error, d.Message
	}
	s.GenerationDraftMode = s.DraftMode
	if s.GenerationModeSelection == nil {
		s.GenerationModeSelection = map[string]string{}
	}
	s.GenerationModeSelection[s.DraftMode] = id
	if s.ValidationOperation != "" && generationValidationActive(s.Validation) {
		a.pollGenerationValidation(s.ValidationOperation)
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
	s.rememberGenerationDraft()
	if id := s.GenerationModeSelection[mode]; id != "" {
		if d, ok := s.GenerationDrafts[id]; ok {
			a.selectGenerationProfile(id, GenerationRow{Profile: d.Profile})
			return
		}
	}
	regular := !a.initialSetup && !a.canActivateFirstRuntimeFromSettings()
	for _, grp := range generationWorkspaceGroups(s.Generation, mode, regular) {
		for _, item := range grp.Items {
			if mode == "agent_bridge" && ((!s.availableProcessingBridge(item.Icon) && !(regular && s.Generation.hasAgentModelCatalog(item.Icon))) || (regular && !supportsAgentModelPicker(item.Icon))) {
				continue
			}
			a.selectGenerationProfile(item.ID, item.Row)
			return
		}
	}
	a.newGenerationProfile(mode)
}

func (a *Controller) newGenerationProfile(mode string) {
	p := GenerationProfile{Mode: "provider", Provider: "openai"}
	if mode == "agent_bridge" {
		p = GenerationProfile{Mode: mode, BridgeKind: "codex"}
	}
	a.selectGenerationProfile("api-"+integrationOperation(), GenerationRow{Profile: p})
}

func (a *Controller) discardGenerationDraft() {
	s := &a.integrations
	if s.SaveOperation != "" || s.Busy {
		return
	}
	s.GenerationAgentApply = false
	id, activeVal := s.ProfileID, s.ValidationOperation != "" && generationValidationActive(s.Validation)
	valOp, valState, valStarted := s.ValidationOperation, s.Validation, s.ValidationStartedAt
	delete(s.GenerationDrafts, id)
	if rows := s.Generation.Profiles[id]; len(rows) > 0 {
		s.Editor = false
		a.selectGenerationProfile(id, rows[len(rows)-1])
		if activeVal {
			s.ValidationOperation, s.Validation, s.ValidationStartedAt = valOp, valState, valStarted
			a.pollGenerationValidation(valOp)
		}
		return
	}
	mode := s.DraftMode
	s.Editor, s.APIKey, s.ProfileID = false, "", ""
	a.chooseGenerationSource(mode)
}

func (s *IntegrationState) availableProcessingBridge(kind string) bool { _, ok := s.Generation.AgentBridges[kind]; return ok }
func (s *IntegrationState) hasAvailableProcessingBridge() bool         { return len(s.Generation.AgentBridges) > 0 }

func (s *IntegrationState) showProcessingAgentRows(regular bool) bool {
	if s.hasAvailableProcessingBridge() {
		return true
	}
	active, ok := s.Generation.row(s.Generation.Active)
	return regular && (len(s.Generation.AgentCatalogKinds) > 0 || (ok && active.Profile.Mode == "agent_bridge"))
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
		if row.Profile.AgentModelMode != "custom" && !a.initialSetup && !a.canActivateFirstRuntimeFromSettings() {
			return true
		}
	}
	return s.Generation.validated(ref)
}

// --- Agent model picker logic ---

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
		if p.Loading || p.Error != "" || !ok || (p.Draft.ReasoningEffort != "" && !slices.Contains(p.Models[i].Efforts, p.Draft.ReasoningEffort)) {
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
	s := &a.integrations
	if s.AgentModelPicker.ID == "" {
		return
	}
	s.AgentModelPicker, s.GenerationAgentApply, s.Error, s.Message = agentModelPicker{Request: s.AgentModelPicker.Request + 1}, false, "", ""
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
	s.AgentModelPicker.ID, s.AgentModelPicker.Draft, s.AgentModelPicker.PrefillCLI = id, row.Profile, row.Profile.AgentModelMode != "custom"
	s.ValidationOperation, s.Validation = "", GenerationValidation{}
	if row.Profile.AgentModelMode != "custom" {
		if defaults, ok := s.Generation.AgentBridges[row.Profile.BridgeKind]; ok {
			s.AgentModelPicker.Draft.Model, s.AgentModelPicker.Draft.BridgeProvider = defaults.Model, defaults.BridgeProvider
		} else {
			actual := s.Generation.AgentDefaults[row.Profile.BridgeKind]
			s.AgentModelPicker.Draft.AgentModelMode, s.AgentModelPicker.Draft.Model = "custom", actual.Model
			if row.Profile.BridgeKind == "pi" {
				s.AgentModelPicker.Draft.BridgeProvider = actual.Provider
			}
		}
	}
	a.loadAgentModels()
}

func (a *Controller) loadAgentModels() {
	s, p := &a.integrations, &a.integrations.AgentModelPicker
	client, ok := a.accessClient()
	if !ok || !a.canDispatch() {
		p.Error = "无法读取可用模型"
		return
	}
	p.Request++
	req, kind := p.Request, p.Draft.BridgeKind
	p.Loading, p.Error = true, ""
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		var resp struct{ Models []agentModelOption `json:"models"` }
		err := client.request(ctx, "GET", "/v1/generation/agent-models?"+url.Values{"kind": {kind}}.Encode(), nil, &resp)
		a.dispatch(func() {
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
	m := p.Models[i]
	if m.Model != actual.Model || (m.Provider != "" && m.Provider != actual.Provider) {
		return
	}
	effort := actual.ReasoningEffort
	if p.Draft.BridgeKind == "pi" {
		effort = actual.ThinkingLevel
	}
	if effort != "" && slices.Contains(m.Efforts, effort) {
		p.Draft.ReasoningEffort = effort
	}
}

func (p *agentModelPicker) selectModel(i int) {
	p.Draft.Model, p.Draft.BridgeProvider, p.Draft.ReasoningEffort = p.Models[i].Model, p.Models[i].Provider, ""
}

func (a *Controller) canStartAgentChoice() bool {
	s := &a.integrations
	h := s.activeHandoffReceipt()
	return !a.environment.Busy && !s.Busy && !s.HandoffOpen && s.HandoffOperation == "" &&
		s.SaveOperation == "" && s.Generation.HandoffAvailable && !s.hasPendingGeneration() && (h == nil || !isConfirmingHandoffStatus(h.Status))
}

func (a *Controller) useAgentModelRow(id string, row GenerationRow) {
	s := &a.integrations
	if !a.canStartAgentChoice() || !supportsAgentModelPicker(row.Profile.BridgeKind) || !s.Generation.agentProfileAvailable(row.Profile) ||
		(s.Generation.Active != nil && s.Generation.Active.ID == id) {
		return
	}
	a.closeAgentModelPicker()
	s.AgentModelPicker.ID, s.AgentModelPicker.Draft, s.AgentModelPicker.UsingSaved = id, row.Profile, true
	a.applyAgentChoice(id, row.Profile)
}

func (a *Controller) applyAgentModelPicker() {
	if p := a.integrations.AgentModelPicker; p.ID != "" && !p.UsingSaved && a.canStartAgentChoice() && p.canApply(a.integrations.Generation) {
		a.applyAgentChoice(p.ID, p.Draft)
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

// --- Generation settings UI ---

func v4SelectionIndicator(tok *kitui.Tokens, c *ui.Context, selected bool) {
	if selected {
		ui.Box(c).Size(18, 18).Radius(9).Background(tok.AccentSoft).AlignItems(ui.Center).Justify(ui.Center).Shrink(0).Children(func() {
			ui.Icon(c, kitui.IconCheck).FontSize(12).TextColor(tok.Accent)
		})
		return
	}
	ui.Box(c).Size(18, 18).Radius(9).Border(1, tok.BorderStrong).Background(ui.Transparent).Shrink(0)
}

func (a *Controller) generationSettings(c *ui.Context)              { a.generationConfigurationFor(c, true, true) }
func (a *Controller) generationWorkspaceFor(c *ui.Context, e, b bool) { a.generationWorkspaceContent(c, e, b) }
func (a *Controller) generationValidationStatus(c *ui.Context)      { a.generationValidationStatusFor(c, true) }

func (a *Controller) generationSetupPage(c *ui.Context) {
	tok := a.tokens()
	ui.Column(c).Fill().Padding(28).Gap(20).Background(tok.Bg).Children(func() {
		kitui.Text(c, tok, "配置记忆提炼", kitui.RoleHeading).FontSize(22)
		kitui.Text(c, tok, "选择提炼记忆的 Agent 或模型。", kitui.RoleMeta).LineHeight(1.7)
		ui.Scroll(c.Key("generation-first-setup")).Grow(1).MinHeight(0).Children(func() {
			ui.Column(c).FillWidth().MaxWidth(900).Gap(20).Children(func() { a.generationConfigurationFor(c, true, true) })
		})
	})
}

func (a *Controller) generationConfigurationFor(c *ui.Context, edit, enable bool) {
	s := &a.integrations
	if !s.generationReady() {
		tok := a.tokens()
		kitui.Text(c, tok, "记忆提炼配置尚未载入", kitui.RoleMeta)
		if s.GenerationError != "" {
			kitui.Text(c, tok, s.GenerationError, kitui.RoleMeta).TextColor(tok.Danger)
		}
		kitui.TextButton(c, tok, "读取记忆提炼配置", a.RefreshIntegrations)
		return
	}
	if edit {
		a.generationPendingExcept(c, nil)
	}
	ui.Column(c).FillWidth().Gap(0).Children(func() { a.generationWorkspaceContent(c, edit, enable) })
	if edit {
		a.generationDeleteModal(c)
	}
}

func (a *Controller) generationPendingExcept(c *ui.Context, covered *GenerationHandoffReceipt) {
	tok, s := a.tokens(), &a.integrations
	var visible []generationUIOperation
	for _, p := range s.PendingOperations {
		if p.IsConnection() || (covered != nil && p.Kind == "handoffs" && p.Operation == covered.Operation) ||
			(p.Kind == "validations" && s.ValidationOperation == p.Operation && generationValidationActive(s.Validation)) {
			continue
		}
		visible = append(visible, p)
	}
	if len(visible) == 0 {
		return
	}
	kindLabels := map[string]string{"save": "保存配置", "next": "下次启动设置", "handoffs": "切换提炼模型", "delete": "删除配置", "validations": "验证配置"}
	settingsCard(tok, c, "待核对操作", "上次操作尚未确认，点击核对最新状态。", func() {
		for _, op := range visible {
			name := op.Profile
			if op.Kind == "handoffs" {
				name = s.Generation.handoffTarget(GenerationRef{ID: op.Profile, Revision: op.Revision})
			}
			ui.Row(c.Key("pending-generation-" + op.Operation)).Gap(12).Children(func() {
				kitui.Text(c, tok, kindLabels[op.Kind]+" · "+name, kitui.RoleMeta).Grow(1)
				action := s.pendingActionLabel(op)
				kitui.TextButton(c, tok, action, nil).Label(action + "：" + op.Operation).Disabled(s.Busy).OnClick(func() { a.reviewPendingGeneration(op) })
			})
		}
	})
}

func (a *Controller) generationWorkspaceContent(c *ui.Context, edit, enable bool) {
	tok, s := a.tokens(), &a.integrations
	if !s.Editor && (a.initialSetup || a.canActivateFirstRuntimeFromSettings()) {
		if row, ok := s.Generation.row(s.Generation.Next); ok {
			a.selectGenerationProfile(s.Generation.Next.ID, row)
		}
	}
	if !s.Editor {
		mode := s.GenerationDraftMode
		if mode == "" {
			mode = "provider"
			ref := s.Generation.Active
			if pending := s.activeHandoffReceipt(); !edit && pending != nil && (isConfirmingHandoffStatus(pending.Status) || pending.Status == "not_registered") {
				ref = &pending.Reference
			}
			if row, ok := s.Generation.row(ref); ok {
				mode = row.Profile.Mode
			}
		}
		a.chooseGenerationSource(mode)
	}
	title, desc, activeHandoff := "模型配置", "", s.activeHandoffReceipt()
	if enable {
		title = "提炼方式"
		if activeHandoff == nil || !isConfirmingHandoffStatus(activeHandoff.Status) {
			active, ok := s.Generation.row(s.Generation.Active)
			if edit || !ok || active.Profile.Mode != "agent_bridge" || s.DraftMode != "agent_bridge" || !supportsAgentModelPicker(active.Profile.BridgeKind) {
				desc = "当前：" + generationLabel(s.Generation, s.Generation.Active)
			}
		}
	}
	selected, sourceDesc := 0, "复用本机已登录的 CLI，无需 API Key"
	if s.DraftMode == "provider" {
		selected, sourceDesc = 1, "直连 OpenAI 兼容或 Ollama 接口"
	}
	regular := !edit && !a.initialSetup && !a.canActivateFirstRuntimeFromSettings()
	var groupActions func()
	if !edit && s.DraftMode == "provider" {
		groupActions = func() {
			kitui.SmallButton(c, tok, "添加配置", kitui.IconPlus, func() {
				a.newGenerationProfile("provider")
				s.GenerationProviderDialog = true
			}).Disabled(s.Busy)
		}
	}
	var inline *GenerationHandoffReceipt
	if !edit && enable {
		inline = a.inlineAgentHandoff()
		covered := inline
		if activeHandoff != nil && isConfirmingHandoffStatus(activeHandoff.Status) {
			covered = activeHandoff
		}
		a.generationPendingExcept(c, covered)
	}
	kitui.Group(c, tok, title, desc, groupActions, func() {
		if enable && activeHandoff != nil && inline == nil {
			ui.Row(c).FillWidth().Padding(sp2, sp4).Children(func() { a.generationHandoffStatus(c) })
		}
		kitui.Row(c, tok, kitui.RowOptions{
			Key: "generation-source-row", Title: "提炼来源", Desc: sourceDesc,
			NoBorder: s.DraftMode == "agent_bridge" && !s.showProcessingAgentRows(regular),
			Control: func() {
				kitui.Segmented(c, tok, "generation-source", "提炼来源", &selected, []string{"用本机 Agent CLI 提炼", "直接调用模型 API"}, func() {
					if !s.Busy {
						mode := "agent_bridge"
						if selected == 1 {
							mode = "provider"
						}
						a.chooseGenerationSource(mode)
					}
				})
			},
		})
		if !edit {
			a.generationProfileCards(c, false)
			if enable && s.DraftMode == "agent_bridge" {
				a.generationCandidateStatus(c)
			}
		}
	})
	if !edit {
		a.generationProviderDialog(c)
		a.generationDeleteModal(c)
	}
	if enable && edit && s.DraftMode != "agent_bridge" {
		a.generationCandidateStatus(c)
	}
	if enable && s.HandoffOpen {
		a.generationHandoffPanel(c)
		return
	}
	if edit {
		a.generationProfileCards(c, true)
		if s.DraftMode != "agent_bridge" {
			if !s.Editor {
				if s.APIKey != "" {
					s.APIKey = ""
					s.KeyEpoch++
				}
			} else {
				settingsListSurface(tok, c.Key("generation-editor-"+s.ProfileID), func() { a.generationEditorContent(c) })
			}
		} else if enable {
			a.generationCandidateStatus(c)
		}
	}
}

func (a *Controller) generationCandidateStatus(c *ui.Context) {
	tok, s := a.tokens(), &a.integrations
	setup, bridge := a.initialSetup || a.canActivateFirstRuntimeFromSettings(), s.DraftMode == "agent_bridge"
	if bridge && (!s.hasAvailableProcessingBridge() || !setup) {
		return
	}
	saved := s.cleanSaved()
	current := saved && s.Generation.Active != nil && *s.Generation.Active == *s.Saved
	nextSelected := saved && s.Generation.Next != nil && *s.Generation.Next == *s.Saved
	needsValidation := bridge && setup && !s.Generation.validated(s.Saved)
	h := s.activeHandoffReceipt()
	busy := a.environment.Busy || s.Busy || s.HandoffOpen || s.HandoffOperation != "" || s.SaveOperation != "" || (h != nil && isConfirmingHandoffStatus(h.Status))
	if !current && (!setup || !nextSelected || needsValidation) {
		ui.Row(c).FillWidth().MinHeight(44).Padding(sp2, sp4).AlignItems(ui.Center).Justify(ui.End).Children(func() {
			available := !bridge || s.availableProcessingBridge(s.BridgeKind)
			switch {
			case bridge && !saved:
				kitui.SmallPrimaryButton(c, tok, "保存配置", a.saveGeneration).Disabled(busy || !available)
			case needsValidation:
				kitui.SmallPrimaryButton(c, tok, "验证（会消耗额度）", func() { a.generationAction("validations") }).
					Disabled(busy || !available || generationValidationActive(s.Validation) || s.hasPendingGeneration())
			default:
				label := "切换"
				if setup {
					label = "设为待启用"
				}
				kitui.SmallPrimaryButton(c, tok, label, func() {
					if !setup && s.Generation.HandoffAvailable {
						a.openGenerationHandoff(s.Saved)
					} else {
						a.generationAction("next")
					}
				}).Disabled(busy || !saved || !a.generationCanUse(s.Saved) || s.pendingGenerationProfile(s.ProfileID))
			}
		})
	}
	showValidation := bridge && setup && s.ValidationOperation != ""
	showMsg := s.Busy && s.Message != "" && s.MessageScope != "connections"
	if bridge && (showValidation || s.Error != "" || showMsg) {
		ui.Column(c).FillWidth().Padding(sp2, sp4).Gap(sp2).Children(func() {
			if showValidation {
				a.generationValidationStatusFor(c, true)
			}
			if s.Error != "" {
				kitui.Text(c, tok, s.Error, kitui.RoleMeta).TextColor(tok.Danger)
			} else if showMsg {
				kitui.Text(c, tok, s.Message, kitui.RoleMeta)
			}
		})
	}
}

func (a *Controller) generationProfileCards(c *ui.Context, editable ...bool) {
	tok, s := a.tokens(), &a.integrations
	edit := len(editable) == 0 || editable[0]
	setup := a.initialSetup || a.canActivateFirstRuntimeFromSettings()
	regular := !edit && !setup
	if s.DraftMode == "agent_bridge" && !s.showProcessingAgentRows(regular) {
		a.emptyProcessingCLIGuide(c)
		return
	}
	groups, handoff, inlineHandoff := generationWorkspaceGroups(s.Generation, s.DraftMode, regular), s.activeHandoffReceipt(), a.inlineAgentHandoff()
	confirmingModel := handoff != nil && isConfirmingHandoffStatus(handoff.Status)
	busy := a.environment.Busy || s.Busy || s.HandoffOpen || s.HandoffOperation != "" || s.SaveOperation != "" || confirmingModel

	renderRows := func() {
		var switchChoice func()
		var switchDisabled bool
		if len(groups) == 0 {
			t, d := "尚未添加配置", "可前往「Agent 连接」检查本机宿主。"
			if s.DraftMode == "provider" {
				t, d = "尚未添加模型 API", "点击右上角「添加配置」接入 OpenAI 兼容或本地 Ollama 服务"
			}
			kitui.Row(c, tok, kitui.RowOptions{Title: t, Desc: d})
			return
		}
		for _, group := range groups {
			if edit && group.Key != "agent" {
				ui.Row(c).FillWidth().Padding(sp2, sp4, sp1, sp4).Children(func() {
					ui.Text(c, group.Title).Font(kitui.FontUI).FontSize(fsCaption).FontWeight(500).TextColor(tok.Text3).SingleLine()
				})
			}
			for _, item := range group.Items {
				id, row := item.ID, item.Row
				ref := &GenerationRef{ID: id, Revision: row.Revision}
				isActive, isSelected, isTarget := s.Generation.Active != nil && *s.Generation.Active == *ref, s.ProfileID == id, confirmingModel && handoff.Reference == *ref
				choiceID := &s.ProviderChoiceID
				if item.Icon != "" {
					choiceID = &s.AgentChoiceID
					if regular && s.Generation.Active != nil {
						isActive = s.Generation.Active.ID == id
					}
					if regular && confirmingModel {
						isTarget = handoff.Reference.ID == id
					}
				}
				if regular {
					isSelected = isActive
					if confirmingModel {
						isSelected = isTarget
					} else if *choiceID != "" {
						isSelected = *choiceID == id
					}
				}
				selectChoice := func() {
					if busy || s.hasPendingGeneration() {
						return
					}
					a.closeAgentModelPicker()
					if isActive {
						*choiceID = ""
					} else {
						*choiceID = id
					}
				}
				if item.Icon != "" {
					iconKind := item.Icon
					inline, disabledAgent := regular && supportsAgentModelPicker(iconKind), regular && !supportsAgentModelPicker(iconKind)
					available := s.availableProcessingBridge(iconKind) || (inline && s.Generation.hasAgentModelCatalog(iconKind))
					detail := item.Detail
					if inline && row.Profile.AgentModelMode == "custom" {
						detail = "提炼专用 · " + agentSwitchModel(s.Generation, row.Profile)
					}
					if regular && isActive {
						if active, ok := s.Generation.row(s.Generation.Active); ok && inline {
							prefix := "使用中 · "
							if confirmingModel {
								prefix = "上次使用 · "
							}
							detail = prefix + agentSwitchModel(s.Generation, active.Profile)
						}
					}
					rowHandoff, waiting, retry := inline && inlineHandoff != nil && inlineHandoff.Reference.ID == id, false, false
					if rowHandoff {
						if status := a.agentSwitchDetail(inlineHandoff); status != "" {
							detail, waiting, retry = status, isConfirmingHandoffStatus(inlineHandoff.Status), inlineHandoff.Status == "not_registered" || inlineHandoff.Status == "not_applied"
						}
					}
					canConfigure := inline && !waiting && !(rowHandoff && inlineHandoff.Status == "not_registered")
					usingRow := s.AgentModelPicker.ID == id && s.AgentModelPicker.UsingSaved
					isOpen := canConfigure && s.AgentModelPicker.ID == id && !usingRow
					canUse := inline && available && !isActive && !waiting && !retry && s.Generation.agentProfileAvailable(row.Profile)
					var detailExtra func()
					rowLabel := "配置模型：" + id
					if regular {
						rowLabel = "选择 " + item.Title
						if isSelected && canUse && (s.AgentModelPicker.ID == "" || s.AgentModelPicker.UsingSaved) {
							switchChoice, switchDisabled = func() { a.useAgentModelRow(id, row) }, !a.canStartAgentChoice()
						}
					}
					if inline {
						label := detail
						detail, detailExtra = "", func() {
							ui.Text(c, label).FillWidth().MinWidth(0).Font(kitui.FontUI).FontSize(fsFootnote).FontWeight(400).TextColor(tok.Text2).LineHeight(1.45)
						}
					}
					agentRow := kitui.Row(c, tok, kitui.RowOptions{
						Key: "model-profile-" + id, Title: item.Title, Desc: detail, DescExtra: detailExtra,
						Label: rowLabel, Clickable: true, HideChevron: true, Disabled: disabledAgent || !available || (!inline && s.Busy),
						OnClick: func() {
							if regular {
								selectChoice()
								return
							}
							a.closeAgentModelPicker()
							a.selectGenerationProfile(id, row)
						},
						Leading: func() {
							ui.Box(c).Size(24, 24).Shrink(0).AlignItems(ui.Center).Justify(ui.Center).Children(func() { agentLogo(tok, c, agentBrandIcon(iconKind), 20) })
						},
						Control: func() {
							switch {
							case inline && (rowHandoff || isActive):
								if retry {
									disabled := s.Busy || !s.Generation.HandoffAvailable || (inlineHandoff.Status == "not_applied" && (!a.generationCanUse(&inlineHandoff.Reference) || s.hasPendingGeneration()))
									kitui.SmallButton(c, tok, "重试", kitui.IconRefresh, func() { a.retryAgentHandoff(inlineHandoff) }).Disabled(disabled)
								}
							case isTarget:
								kitui.Badge(c, tok, "切换目标", "warn")
							case isActive:
								if confirmingModel {
									kitui.Badge(c, tok, "上次确认使用", "warn")
								} else {
									kitui.Badge(c, tok, "使用中", "ok")
								}
							case !available:
								status := "未检测到 CLI"
								if a.isDetectedProcessingCLI(iconKind) {
									status = "待登录配置"
								}
								kitui.Text(c, tok, status, kitui.RoleMeta).SingleLine()
							case setup:
								if s.Generation.validated(ref) {
									kitui.Badge(c, tok, "已验证", "ok")
								} else {
									kitui.Badge(c, tok, "未验证", "")
								}
							}
							if canConfigure && available && !isActive && !retry && !s.Generation.agentProfileAvailable(row.Profile) {
								kitui.Text(c, tok, "请先配置", kitui.RoleMeta).TextColor(tok.Text2)
							}
							if canConfigure || disabledAgent {
								label, cfgLabel := "配置", "配置模型："+id
								if isOpen {
									label = "收起"
								}
								if !inline {
									cfgLabel = "配置提炼模型：" + id
								}
								kitui.SmallButton(c, tok, label, nil, func() { a.toggleAgentModelPicker(id, row) }).Label(cfgLabel).Disabled(busy || !available || !inline)
							}
							v4SelectionIndicator(tok, c, isSelected)
						},
					})
					if regular {
						agentRow.Role(ui.RoleRadio).Checked(isSelected)
					}
					if isOpen {
						a.agentModelPickerContent(c, busy)
					} else if usingRow && !waiting && !retry {
						a.agentRowChoiceStatus(c)
					}
					continue
				}
				state, tone := "未验证", ""
				if s.Generation.validated(ref) {
					state, tone = "已验证", "ok"
				}
				if isTarget {
					state, tone = "切换目标", "warn"
				} else if isActive {
					state, tone = "使用中", "ok"
					if confirmingModel {
						state, tone = "上次确认使用", "warn"
					} else if edit {
						state = "当前使用"
					}
				}
				openDelete := func() { s.DeleteProfile, s.DeleteOpen, s.DeleteError = ref, true, "" }
				if !edit {
					desc := group.Title
					if item.Detail != "" {
						desc += " · " + item.Detail
					}
					canSwitch := !isActive && a.generationCanUse(ref) && !s.pendingGenerationProfile(id)
					nextSelected := s.Generation.Next != nil && *s.Generation.Next == *ref
					reason := s.generationDeleteBlock(id)
					if regular && isSelected && !isActive {
						switchDisabled = busy || !canSwitch || s.hasPendingGeneration()
						switchChoice = func() {
							a.selectGenerationProfile(id, row)
							if s.Generation.HandoffAvailable {
								a.openGenerationHandoff(ref)
							} else {
								a.generationAction("next")
							}
						}
					}
					pRow := kitui.Row(c, tok, kitui.RowOptions{
						Key: "model-profile-" + id, Title: item.Title, Desc: desc, DescMono: desc != "",
						Clickable: regular, HideChevron: true, OnClick: selectChoice,
						Control: func() {
							kitui.Badge(c, tok, state, tone)
							if setup && canSwitch && !nextSelected {
								kitui.SmallPrimaryButton(c, tok, "设为待启用", func() { a.selectGenerationProfile(id, row); a.generationAction("next") }).Label("设为待启用：" + id).Disabled(busy)
							}
							kitui.SmallButton(c, tok, "配置", nil, func() { a.selectGenerationProfile(id, row); s.GenerationProviderDialog = true }).Label("配置模型：" + id).Disabled(s.Busy)
							kitui.DangerOutlineButton(c, tok, "删除", true, openDelete).Label("删除模型：" + id).Disabled(s.Busy || s.SaveOperation != "" || reason != "").Tooltip(reason)
							if regular {
								v4SelectionIndicator(tok, c, isSelected)
							}
						},
					})
					if regular {
						pRow.Role(ui.RoleRadio).Checked(isSelected).Label("选择模型：" + id)
					}
					continue
				}
				kitui.Row(c, tok, kitui.RowOptions{
					Key: "model-profile-" + id, Title: item.Title, Desc: item.Detail, DescMono: item.Detail != "",
					Control: func() {
						kitui.Badge(c, tok, state, tone)
						selLabel, selIcon := "选择", (*ui.SVG)(nil)
						if isSelected {
							selLabel, selIcon = "已选", kitui.IconCheck
						}
						kitui.SmallButton(c, tok, selLabel, selIcon, func() { a.selectGenerationProfile(id, row) }).Label("配置模型：" + id).Disabled(s.Busy)
						if row.Profile.Mode == "provider" {
							reason := s.generationDeleteBlock(id)
							kitui.DangerOutlineButton(c, tok, "删除", true, openDelete).Label("删除模型：" + id).Disabled(s.Busy || s.SaveOperation != "" || reason != "").Tooltip(reason)
						}
					},
				})
			}
		}
		if switchChoice != nil {
			ui.Row(c).FillWidth().MinHeight(44).Padding(sp2, sp4).AlignItems(ui.Center).Justify(ui.End).Children(func() {
				kitui.SmallPrimaryButton(c, tok, "切换", switchChoice).Disabled(switchDisabled)
			})
		}
	}
	if !edit {
		renderRows()
		return
	}
	title := "选择模型"
	if s.DraftMode == "agent_bridge" {
		title = "选择本机 Agent CLI"
	}
	kitui.Group(c, tok, title, "", func() {
		kitui.SmallButton(c, tok, "添加配置", kitui.IconPlus, func() { a.newGenerationProfile(s.DraftMode) }).Disabled(s.Busy || s.SaveOperation != "")
	}, renderRows)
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
	for i, m := range p.Models {
		label := firstNonEmptyText(m.DisplayName, m.Model)
		if m.Provider != "" && p.Draft.BridgeKind == "pi" {
			label = m.Provider + " · " + label
		}
		models = append(models, kitui.SelectOption{Value: strconv.Itoa(i), Label: label})
	}
	value := ""
	if found {
		value = strconv.Itoa(modelIndex)
	}
	effortLabels := map[string]string{"off": "关闭", "none": "无", "minimal": "极低", "low": "低", "medium": "中", "high": "高", "xhigh": "极高", "max": "最高"}
	ui.Row(c).FillWidth().Gap(sp3).Children(func() {
		ui.Column(c).Grow(1).MinWidth(0).Gap(sp1).Children(func() {
			kitui.Text(c, tok, "提炼模型", kitui.RoleMeta).TextColor(tok.Text2)
			kitui.Select(c, tok, "agent-model-select", "提炼模型", value, models, locked, false, func(next string) {
				if idx, err := strconv.Atoi(next); err == nil && idx >= 0 && idx < len(p.Models) {
					p.selectModel(idx)
				}
			}).FillWidth()
		})
		if found && len(p.Models[modelIndex].Efforts) > 0 {
			m := p.Models[modelIndex]
			def := "模型默认"
			if m.DefaultEffort != "" {
				def += "（" + m.DefaultEffort + "）"
			}
			efforts := []kitui.SelectOption{{Value: "", Label: def}}
			for _, e := range m.Efforts {
				lbl := e
				if zh := effortLabels[e]; zh != "" {
					lbl = zh + "（" + e + "）"
				}
				efforts = append(efforts, kitui.SelectOption{Value: e, Label: lbl})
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
				if !locked {
					p.Draft.AgentModelMode = ""
					if mode == 1 {
						p.Draft.AgentModelMode = "custom"
					}
				}
			}).Disabled(locked)
		})
		if p.Draft.AgentModelMode == "custom" {
			a.agentModelPickerFields(c, locked)
			hint := "只用于 Memlane 后台提炼。"
			if idx, ok := p.selectedModel(); ok && len(p.Models[idx].Efforts) == 0 {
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
			bt := *tok
			if tok.Dark {
				bt.OnAccent = tok.Bg
			}
			kitui.SmallPrimaryButton(c, &bt, "验证并启用", a.applyAgentModelPicker).Disabled(locked || !s.Generation.HandoffAvailable || !p.canApply(s.Generation))
		})
	})
}

func (a *Controller) generationEditorContent(c *ui.Context) {
	tok, s := a.tokens(), &a.integrations
	ui.Column(c).FillWidth().Gap(16).Children(func() {
		if !s.GenerationProviderDialog {
			title := "Provider 配置"
			if s.DraftMode == "agent_bridge" {
				title = generationBridgeLabel(s.BridgeKind) + " 配置"
			}
			ui.Row(c).FillWidth().AlignItems(ui.Center).Children(func() {
				kitui.Text(c, tok, title, kitui.RoleHeading).FontSize(15).FontWeight(500)
			})
		}
		ui.Column(c.Key("generation-editor-fields-" + s.ProfileID)).FillWidth().Gap(16).Children(func() {
			locked := s.Busy || s.SaveOperation != ""
			fieldKey := func(name string) *ui.Context { return c.Key(fmt.Sprintf("generation-%s-%s-%d", name, s.ProfileID, s.KeyEpoch)) }
			ui.Form(c, func() {
				if s.DraftMode == "provider" {
					ui.Field(c, "供应商协议", func() {
						ui.Select(fieldKey("provider"), &s.ProviderLabel, []string{"OpenAI", "Anthropic", "Gemini", "OpenAI 兼容", "Ollama"}).FillWidth().Disabled(locked)
					})
					ui.Field(c, "API 地址", func() {
						ui.TextInput(fieldKey("endpoint"), &s.Endpoint).Label("Provider API 地址").Placeholder("https://…").FillWidth().Disabled(locked)
					})
				}
				if s.DraftMode == "agent_bridge" {
					ui.Field(c, "Agent 当前模型", func() {
						kitui.Text(c, tok, generationDefaultModel(s.Generation, s.BridgeKind), kitui.RoleBody)
						kitui.Text(c, tok, "模型与思考设置跟随 Agent。", kitui.RoleMeta)
					})
				} else {
					ui.Field(c, "模型 ID", func() {
						ui.TextInput(fieldKey("model"), &s.Model).Label("提炼模型 ID").Placeholder("实际模型 ID").FillWidth().Disabled(locked)
					})
					ui.Field(c, "采样温度（可选）", func() {
						ui.TextInput(fieldKey("temperature"), &s.Temperature).Label("模型采样温度").Placeholder("例如 0.6").FillWidth().Disabled(locked)
					})
					ui.Field(c, "最大输出 Token（可选）", func() {
						ui.TextInput(fieldKey("output-tokens"), &s.MaxOutputTokens).Label("模型最大输出 Token").Placeholder("例如 16384").FillWidth().Disabled(locked)
					})
					if s.draftProfile().Provider != "ollama" {
						ui.Field(c, "API Key", func() {
							ui.TextInput(c.Key(fmt.Sprintf("generation-key-%d", s.KeyEpoch)), &s.APIKey).Label("Provider API Key").Placeholder("已保存时留空保留").Password().FillWidth().Disabled(locked)
						})
						if s.CredentialConfigured {
							kitui.Text(c, tok, "已保存密钥；不会回填显示", kitui.RoleMeta)
						}
					} else {
						kitui.Text(c, tok, "填写Ollama 地址，例如 http://127.0.0.1:11434，无需 API Key；模型需已在服务中可用。", kitui.RoleMeta)
					}
				}
			})
			ui.Row(c).Gap(sp2).AlignItems(ui.Center).Children(func() {
				valLabel, saveLabel := "验证（会消耗额度）", "保存配置"
				if s.draftProfile().Provider == "ollama" {
					valLabel = "验证（调用模型）"
				}
				if a.initialSetup {
					saveLabel = "保存草稿"
				}
				_, defaultAvailable := s.Generation.AgentBridges[s.BridgeKind]
				kitui.PrimaryButton(c, tok, saveLabel, a.saveGeneration).Disabled(locked || s.pendingGenerationProfile(s.ProfileID) || (s.DraftMode == "agent_bridge" && !defaultAvailable))
				if s.SaveOperation != "" {
					kitui.SmallButton(c, tok, "核对保存结果", kitui.IconRefresh, a.reviewGenerationSave).Disabled(s.Busy)
				}
				kitui.OutlineButton(c, tok, valLabel, nil, func() { a.generationAction("validations") }).Disabled(s.Busy || !s.cleanSaved() || generationValidationActive(s.Validation) || s.pendingGenerationProfile(s.ProfileID))
				if s.NextOperation != "" {
					kitui.SmallButton(c, tok, "核对待应用设置", kitui.IconRefresh, a.reviewGenerationNext).Disabled(s.Busy)
				}
				kitui.GhostButton(c, tok, "取消修改", nil, a.discardGenerationDraft).Disabled(s.Busy || s.SaveOperation != "")
			})
			if !s.cleanSaved() && s.SaveOperation == "" {
				kitui.Text(c, tok, "配置有未保存修改。", kitui.RoleMeta)
			}
			a.generationValidationStatusFor(c, true)
			if s.Message != "" {
				kitui.Text(c, tok, s.Message, kitui.RoleMeta).LineHeight(1.7)
			}
			if s.Error != "" {
				kitui.Text(c, tok, s.Error, kitui.RoleMeta).LineHeight(1.7)
			}
		})
	})
}

func (a *Controller) generationValidationStatusFor(c *ui.Context, retry bool) {
	tok, s := a.tokens(), &a.integrations
	if s.ValidationOperation == "" {
		return
	}
	prefix := ""
	if !s.cleanSaved() {
		prefix = "已保存配置的原验证："
	}
	switch {
	case generationValidationActive(s.Validation):
		c.After(time.Second)
		elapsed := generationValidationElapsed(time.Now(), s.ValidationStartedAt, s.Validation)
		kitui.Text(c, tok, prefix+generationValidationStageLabel(s.Validation)+fmt.Sprintf(" · 已等待 %d 秒", elapsed/time.Second), kitui.RoleMeta)
		if notice := generationValidationSlowNotice(elapsed, s.Validation); notice != "" {
			kitui.Text(c, tok, notice, kitui.RoleMeta).LineHeight(1.5)
		}
		ui.Row(c).Gap(sp2).AlignItems(ui.Center).Children(func() {
			kitui.DangerOutlineButton(c, tok, "停止验证", true, a.cancelGenerationValidation).Disabled(s.Busy)
		})
	case s.Validation.Status == "passed":
		kitui.Text(c, tok, prefix+"验证通过", kitui.RoleMeta)
	default:
		reason := firstNonEmptyText(generationValidationMessage(s.Validation.ErrorCode), "验证未通过，请检查配置后重试。")
		kitui.Text(c, tok, prefix+reason, kitui.RoleMeta).TextColor(tok.Danger).LineHeight(1.5)
		if diag := generationValidationDiagnosticLine(s.Validation); diag != "" {
			kitui.Text(c, tok, diag, kitui.RoleMeta).LineHeight(1.5)
		}
		if s.Validation.ModeEvidence == "official_adapter_request" {
			if mode := map[string]string{"json_schema": "本次结构化请求：Schema", "json_schema_non_strict": "本次结构化请求：非严格 Schema", "json_object": "本次结构化请求：JSON 对象"}[s.Validation.StructuredMode]; mode != "" {
				kitui.Text(c, tok, mode, kitui.RoleMeta).LineHeight(1.5)
			}
		}
		if retry {
			ui.Row(c).Gap(sp2).AlignItems(ui.Center).Children(func() {
				kitui.SmallButton(c, tok, "重新验证", kitui.IconRefresh, a.retryGenerationValidation).Disabled(!s.canRetryGenerationValidation())
			})
		}
	}
}

var generationValidationMessages = map[string]string{
	"dns_resolution_failed": "无法解析模型服务地址。", "provider_connection_unconfirmed": "无法连接到模型服务，请检查地址和网络。",
	"provider_unavailable": "模型服务暂时不可用。", "probe_process_failed": "验证进程异常退出，请重试。",
	"probe_result_unconfirmed": "验证未完成，请重试。", "generation_bridge_changed_revalidate": "Agent 模型配置已变更，请重新验证。",
	"validation_interrupted": "验证已停止。", "validation_owner_interrupted": "验证期间服务中断，请重试。",
	"validation_cleanup_unconfirmed": "验证进程尚未完全退出，请稍后重试。", "validation_not_recorded": "未找到该次验证记录，请重新验证。",
	"pi_timeout": "pi 请求超时。", "pi_model_failed": "pi 模型请求失败。",
	"codex_timeout": "Codex 请求超时。", "codex_connection_failed": "Codex 无法连接模型服务。", "codex_model_failed": "Codex 模型请求失败。",
	"antigravity_timeout": "Gemini CLI 请求超时。", "antigravity_model_failed": "Gemini CLI 模型请求失败。",
	"traex_timeout": "TRAE CLI 请求超时。", "traex_connection_failed": "TRAE CLI 无法连接模型服务。", "traex_model_failed": "TRAE CLI 模型请求失败。",
	"authentication_failed": "API 密钥无效，请检查凭据。", "permission_denied": "当前凭据没有访问此模型的权限。",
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

func generationValidationMessage(code string) string {
	if code == "" {
		return ""
	}
	return firstNonEmptyText(generationValidationMessages[code], "验证未完成，请重试。")
}

// --- Dialogs & empty CLI guide ---

func (a *Controller) generationProviderDialog(c *ui.Context) {
	tok, s := a.tokens(), &a.integrations
	if !s.GenerationProviderDialog || !s.Editor || s.DraftMode != "provider" {
		return
	}
	clearKey := func() { s.APIKey = ""; s.KeyEpoch++ }
	kitui.Dialog(c, tok, &s.GenerationProviderDialog, kitui.DialogOptions{
		Key: "provider-dialog-" + s.ProfileID, Title: "Provider 配置", CloseLabel: "关闭 Provider 配置",
		Width: kitui.DialogLarge, ScrollBody: true, HideCancel: true, HideConfirm: true,
		Hint: "保存配置不会自动启用此模型", OnCancel: clearKey, Body: func() { a.generationEditorContent(c) },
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
		Hint: "此操作不可撤销（删除确认不绑定回车键）", CancelDisabled: s.Busy,
		ConfirmDisabled: s.Busy || s.generationDeleteBlock(ref.ID) != "",
		OnCancel:        func() { s.DeleteProfile, s.DeleteOpen = nil, false }, OnConfirm: a.deleteGeneration,
		Body: func() {
			kitui.Text(c, tok, generationLabel(s.Generation, &ref), kitui.RoleBody).FontSize(fsBody).TextColor(tok.Text1).MaxLines(3)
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

func (a *Controller) generationHandoffPanel(c *ui.Context) {
	tok, s := a.tokens(), &a.integrations
	if !s.HandoffOpen {
		return
	}
	confirmDisabled := s.Busy || !s.HandoffReady || s.HandoffLoading || s.HandoffRef == nil ||
		(s.HandoffRef != nil && s.Generation.Active != nil && *s.HandoffRef == *s.Generation.Active)
	kitui.Dialog(c, tok, &s.HandoffOpen, kitui.DialogOptions{
		Key: "generation-enable-review", Title: "切换提炼方式？", Width: kitui.DialogSmall,
		CancelText: "取消", ConfirmText: "确认启用", CancelDisabled: s.Busy, ConfirmDisabled: confirmDisabled,
		OnCancel: func() {
			s.HandoffOpen = false
			if s.AgentModelPicker.UsingSaved {
				a.closeAgentModelPicker()
			}
		},
		OnConfirm: a.startGenerationHandoff,
		Body: func() {
			kitui.Text(c, tok, generationLabel(s.Generation, s.HandoffRef), kitui.RoleBody).FontSize(fsBody).TextColor(tok.Text1).MaxLines(2)
			if s.HandoffLoading {
				kitui.SkeletonRow(c, tok, 1, false, false)
				kitui.Text(c, tok, "正在读取任务状态…", kitui.RoleMeta)
			} else {
				if s.Handoff.Running > 0 {
					kitui.Text(c, tok, fmt.Sprintf("正在提炼 %d 个会话，切换后将接续提炼。", s.Handoff.Running), kitui.RoleMeta)
				}
				if s.Handoff.Unknown > 0 {
					kitui.Text(c, tok, fmt.Sprintf("另有 %d 个会话结果待核对。", s.Handoff.Unknown), kitui.RoleMeta)
				}
			}
			if s.Error != "" {
				kitui.Text(c, tok, s.Error, kitui.RoleMeta).TextColor(tok.Danger).MaxLines(3)
			}
		},
	})
}

func (a *Controller) generationHandoffStatus(c *ui.Context) {
	tok, s := a.tokens(), &a.integrations
	row := s.activeHandoffReceipt()
	if row == nil {
		return
	}
	target := s.Generation.handoffTarget(row.Reference)
	label := map[string]string{
		"queued": "切换已登记", "preparing": "正在准备新模型", "stopping": "正在等待旧模型任务结束",
		"applying": "正在切换到 " + target, "reconciling": "正在恢复剩余会话提炼",
		"applied": "已切换，剩余会话继续提炼", "not_applied": "未切换，仍使用原模型",
		"not_registered": "服务尚未收到上次切换，可重试原操作",
		"unknown": "等待引擎确认 " + target + " 是否已生效", "result_unknown": "等待引擎确认 " + target + " 是否已生效",
	}[row.Status]
	if row.Status == "not_applied" && row.Reason == "generation_stop_unconfirmed" {
		label = "引擎尚未确认旧任务已结束，本次未切换。稍后可以重试。"
	} else if row.Status == "not_applied" && row.Reason == "generation_provider_unavailable" {
		label = "新模型服务无法连接，仍使用原模型"
	}
	if label != "" {
		ui.Row(c).FillWidth().Gap(12).AlignItems(ui.Center).Children(func() { kitui.Text(c, tok, label, kitui.RoleMeta) })
	}
}

func (a *Controller) preferredExistingHostName() string {
	for _, r := range a.integrations.Connections.Connections {
		if r.Detected || a.integrations.Selected[r.ID] || captureConnection(r) {
			if name := takeoverAgentName(r.Kind); name != "" {
				return name
			}
		}
	}
	for _, h := range a.environment.Hosts {
		if h.Detected && h.DisplayName != "" {
			return h.DisplayName
		}
	}
	for _, kind := range a.environment.SelectedAgents {
		if name := takeoverAgentName(kind); name != "" {
			return name
		}
	}
	return "当前 Agent"
}

func (a *Controller) emptyProcessingCLIGuide(c *ui.Context) {
	tok, s := a.tokens(), &a.integrations
	unconfigured := a.detectedUnconfiguredProcessingCLIs()
	heading, recheck := "未检测到可用于记忆提炼的本地 CLI 工具", "已装好，重新检测"
	desc := "把对话自动整理成记忆需要一个后台提炼工具。你可以安装下面任意一个 CLI（复用已有账号额度），或改用直接调用模型 API / Ollama。"
	if len(unconfigured) > 0 {
		names := make([]string, len(unconfigured))
		for i, cli := range unconfigured {
			names[i] = cli.DisplayName
		}
		heading, recheck = "已检测到本机 CLI，请先完成登录与默认模型配置", "已登录，重新检测"
		desc = fmt.Sprintf("已检测到 %s，但尚未读到默认模型配置。请先在终端完成登录并选择默认模型后点击「已登录，重新检测」，也可以改用模型 API / Ollama。", strings.Join(names, "、"))
		if a.initialSetup {
			desc = fmt.Sprintf("已检测到 %s，但尚未读到默认模型配置。请先在终端完成登录并选择默认模型后点击「已登录，重新检测」；也可以改用模型 API / Ollama，或先进入 Memlane 稍后配置。", strings.Join(names, "、"))
		}
	} else if a.initialSetup {
		desc += "也可以点击「暂不配置提炼，先进入 Memlane」，稍后再配置。"
	}
	ui.Column(c.Key("empty-processing-cli-guide")).FillWidth().Padding(sp3, sp4).Children(func() {
		ui.Column(c).FillWidth().Padding(sp3).Gap(sp2).Background(tok.Bg).Border(1, tok.Border).Radius(radius).Children(func() {
			kitui.Text(c, tok, heading, kitui.RoleHeading)
			kitui.Text(c, tok, desc, kitui.RoleMeta).LineHeight(1.5)
			if len(unconfigured) == 0 {
				a.recommendedProcessingCLIRows(c, &s.Message)
			}
			for _, cli := range unconfigured {
				hint := strings.TrimPrefix(strings.TrimPrefix(cli.LoginHint, "安装后"), "安装并")
				opts := kitui.RowOptions{Key: "detected-unconfigured-cli-" + cli.Kind, Title: cli.DisplayName, Desc: hint}
				if cli.DocsURL != "" {
					opts.Control = func() { a.processingCLIDocsButton(c, cli, &s.Message) }
				}
				kitui.Row(c, tok, opts)
			}
			ui.Row(c).FillWidth().Gap(sp2).Children(func() {
				kitui.SmallButton(c, tok, recheck, kitui.IconRefresh, a.RefreshIntegrations).Disabled(s.Busy || s.Loading)
				if len(unconfigured) == 0 {
					host := a.preferredExistingHostName()
					kitui.SmallButton(c, tok, "复制指令，让 "+host+" 帮我安装 CLI", kitui.IconCopy, func() {
						c.WriteClipboard(agentTakeoverInstallCLIPrompt(host))
						s.Message, s.MessageScope = "已复制 CLI 安装指令", "generation"
					})
				}
				kitui.SmallButton(c, tok, "改用模型 API / Ollama", nil, func() { a.chooseGenerationSource("provider") }).Disabled(s.Busy)
			})
			if s.Message != "" && s.MessageScope != "connections" {
				kitui.Text(c, tok, s.Message, kitui.RoleMeta)
			}
		})
	})
}

func (a *Controller) recommendedProcessingCLIRows(c *ui.Context, message *string) {
	tok := a.tokens()
	for _, cli := range bootstrap.RecommendedProcessingCLIs() {
		kitui.Row(c, tok, kitui.RowOptions{
			Key: "recommended-cli-" + cli.Kind, Title: cli.DisplayName, Desc: cli.LoginHint,
			DescExtra: func() {
				if cli.InstallCommand != "" {
					ui.Text(c, cli.InstallCommand).Font(kitui.FontMono).FontSize(fsCaption).TextColor(tok.Text2).LineHeight(1.45)
				}
			},
			Control: func() {
				if cli.InstallCommand != "" {
					kitui.SmallButton(c, tok, "复制命令", kitui.IconCopy, func() {
						c.WriteClipboard(cli.InstallCommand)
						*message = "已复制 " + cli.DisplayName + " 安装命令"
					}).Label("复制命令 " + cli.DisplayName)
				}
				if cli.DocsURL != "" {
					a.processingCLIDocsButton(c, cli, message)
				}
			},
		})
	}
}

func (a *Controller) processingCLIDocsButton(c *ui.Context, cli bootstrap.RecommendedProcessingCLI, message *string) {
	kitui.SmallButton(c, a.tokens(), "查看文档", nil, func() {
		if a.host.OpenExternalURL != nil {
			if err := a.host.OpenExternalURL(cli.DocsURL); err != nil {
				*message = bootstrap.RedactInstallerText(err.Error())
			}
		}
	}).Label("查看文档 " + cli.DisplayName).Disabled(a.host.OpenExternalURL == nil)
}
