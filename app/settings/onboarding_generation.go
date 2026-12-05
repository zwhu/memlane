package settings

import (
	"context"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/zwhu/memlane/internal/bootstrap"
	"github.com/zwhu/memlane/internal/controlplane"
	kitui "github.com/zwhu/memlane/kit/ui"
)

var (
	onboardingKeyIcon                = kitui.IconSVG(`<circle cx="7" cy="7" r="4"/><path d="m10 10 7 7m-2.5-2.5 2.5-2.5"/>`)
	onboardingValidationPollInterval = time.Second
)

type onboardingGenerationPhase uint8

const (
	onboardingGenerationIdle onboardingGenerationPhase = iota
	onboardingSaving
	onboardingValidating
	onboardingSelecting
	onboardingActivating
)

func (p onboardingGenerationPhase) label() string {
	return [...]string{"", "保存配置", "发送测试请求", "设为待启用", "启用记忆提炼"}[p]
}

type onboardingGenerationState struct {
	automaticDraftID, automaticDraftSignature string
	automaticDraftHosts                       []string
	phase                                     onboardingGenerationPhase
	validation                                GenerationValidation
	validationStarted                         time.Time
	validationElapsed                         time.Duration
	failure                                   string
	stopValidation                            context.CancelFunc
	activationRef                             *GenerationRef
	activationDirectory                       GenerationDirectory
	advanced, inputFocused, focusModel        bool
	stopping                                  bool
	shownPhase                                onboardingGenerationPhase
	shownFailure                              string
	shownSlow                                 bool
}

type onboardingGenerationRun struct {
	client               ProjectControlClient
	directory            GenerationDirectory
	operations           string
	phase                onboardingGenerationPhase
	ref                  *GenerationRef
	validation           GenerationValidation
	validationStarted    time.Time
	loaded               Config
	activationClearErr   error
	activationRefreshErr error
}

// --- Onboarding process step UI ---

func (a *Controller) prepareOnboardingProcessDraft() {
	s, g := &a.integrations, &a.onboardingGeneration
	if !s.generationReady() || s.Busy {
		return
	}
	if s.Editor {
		if g.automaticDraftID == "" || s.ProfileID != g.automaticDraftID {
			return
		}
		if s.DraftMode == "provider" && (s.signature() != g.automaticDraftSignature || s.APIKey != "") {
			g.automaticDraftID = ""
			return
		}
		if slices.Equal(g.automaticDraftHosts, a.environment.SelectedAgents) {
			return
		}
	}
	if cli := a.firstAvailableOnboardingCLI(); cli != "" {
		a.selectOnboardingGeneration("agent_bridge", cli)
	} else {
		a.selectOnboardingGeneration("provider", "")
	}
	g.automaticDraftID, g.automaticDraftSignature, g.automaticDraftHosts = s.ProfileID, s.signature(), slices.Clone(a.environment.SelectedAgents)
}

func (a *Controller) onboardingProcess(c *ui.Context) {
	tok, s, g := a.tokens(), &a.integrations, &a.onboardingGeneration
	g.inputFocused = false
	onboardingHeading(tok, c, "用哪个模型提炼记忆？", "提炼模型负责整理采集到的对话。之后可在「设置 › 记忆提炼」切换。")
	if a.environment.Error != "" {
		kitui.Text(c, tok, a.environment.Error, kitui.RoleMeta).TextColor(tok.Danger)
	}
	locked := s.Busy || (g.phase == onboardingActivating && g.failure != "")
	ui.Row(c.Key("onboarding-generation-method")).Role(ui.RoleRadioGroup).FillWidth().Gap(sp3).Margin(sp3, 0, 0, 0).Children(func() {
		a.onboardingGenerationCard(c, "使用本机 Agent 的模型", "通过所选 Agent 的命令行工具调用模型，使用它当前登录的账号。",
			onboardingTerminalIcon, s.DraftMode == "agent_bridge", a.firstAvailableOnboardingCLI() != "", locked, func() {
				if s.DraftMode != "agent_bridge" {
					a.chooseOnboardingGeneration("agent_bridge", a.onboardingCLIChoice())
				}
			})
		a.onboardingGenerationCard(c, "直接调用模型 API", "连接 OpenAI、Anthropic、Gemini、OpenAI 兼容接口或本机 Ollama。",
			onboardingKeyIcon, s.DraftMode == "provider", false, locked, func() { a.chooseOnboardingGeneration("provider", "") })
	})
	switch s.DraftMode {
	case "agent_bridge":
		a.onboardingGenerationCLIs(c, locked)
	case "provider":
		a.onboardingGenerationAPI(c, locked)
	}
	if !s.generationReady() {
		kitui.Text(c, tok, firstNonEmptyText(s.GenerationError, "正在读取记忆提炼配置…"), kitui.RoleMeta)
		kitui.SmallButton(c, tok, "重新检测", kitui.IconRefresh, a.RefreshIntegrations).Disabled(s.Loading || locked)
	}
	for _, op := range s.PendingOperations {
		if op.IsConnection() {
			continue
		}
		ui.Row(c.Key("onboarding-generation-operation-" + op.Operation)).FillWidth().AlignItems(ui.Center).Gap(sp2).Children(func() {
			kitui.Text(c, tok, "配置操作结果待确认", kitui.RoleMeta).Grow(1)
			kitui.SmallButton(c, tok, s.pendingActionLabel(op), kitui.IconRefresh, func() { a.reviewPendingGeneration(op) }).Disabled(s.Busy)
		})
	}
	if s.hasPendingGeneration() && s.Error != "" {
		kitui.Text(c, tok, s.Error, kitui.RoleMeta).TextColor(tok.Danger)
	}
	a.onboardingGenerationProgress(c)
}

func (a *Controller) onboardingGenerationCard(c *ui.Context, title, desc string, icon *ui.SVG, selected, recommended, disabled bool, choose func()) {
	tok := a.tokens()
	bg, stroke, iconBg, iconColor := tok.Bg, tok.Border, tok.Fill2, tok.Text2
	if selected {
		bg, stroke, iconBg, iconColor = tok.AccentSofter, tok.Accent, tok.AccentSoft, tok.Accent
	}
	b := ui.ButtonBase(c.Key(title)).Role(ui.RoleRadio).Label(title).Selected(selected).Disabled(disabled).
		Grow(1).Basis(0).MinWidth(0).MinHeight(110).Padding(sp3).Border(1, stroke).Radius(8).Cursor(ui.CursorPointer).OnClick(choose)
	if disabled {
		b.Background(bg)
	} else {
		b.Background(kitui.HoverColor(b, "onboarding-generation-card-bg", bg, tok.Hover))
	}
	kitui.ButtonPress(b, 0.99)
	b.Children(func() {
		ui.Column(c).FillWidth().Gap(4).Children(func() {
			ui.Row(c).FillWidth().AlignItems(ui.Start).Children(func() {
				ui.Row(c).Size(30, 30).Radius(8).Background(iconBg).AlignItems(ui.Center).Justify(ui.Center).Children(func() {
					ui.Icon(c, icon).FontSize(16).TextColor(iconColor)
				})
				ui.Spacer(c)
				onboardingGenerationRadio(tok, c, selected)
			})
			ui.Row(c).FillWidth().Gap(8).AlignItems(ui.Center).Children(func() {
				kitui.Text(c, tok, title, kitui.RoleBody).FontWeight(600)
				if recommended {
					kitui.Badge(c, tok, "推荐", "accent")
				}
			})
			ui.Text(c, desc).FontSize(fsFootnote).TextColor(tok.Text2).LineHeight(1.55)
		})
	})
}

func onboardingGenerationRadio(tok *kitui.Tokens, c *ui.Context, selected bool) {
	bg, stroke := ui.Transparent, tok.BorderStrong
	if selected {
		bg, stroke = tok.Accent, tok.Accent
	}
	ui.Row(c).Size(16, 16).Shrink(0).Radius(8).Border(1, stroke).Background(bg).AlignItems(ui.Center).Justify(ui.Center).Children(func() {
		if selected {
			ui.Icon(c, kitui.IconCheck).FontSize(12).TextColor(tok.OnAccent)
		}
	})
}

func (a *Controller) firstAvailableOnboardingCLI() string {
	fallback := ""
	for _, cli := range bootstrap.RecommendedProcessingCLIs() {
		if a.integrations.Generation.AgentBridges[cli.Kind].Model == "" {
			continue
		}
		if slices.Contains(a.environment.SelectedAgents, cli.Kind) {
			return cli.Kind
		}
		if fallback == "" {
			fallback = cli.Kind
		}
	}
	return fallback
}

func (a *Controller) onboardingCLIChoice() string {
	s := &a.integrations
	if kind := s.GenerationDrafts[s.GenerationModeSelection["agent_bridge"]].Profile.BridgeKind; s.Generation.AgentBridges[kind].Model != "" {
		return kind
	}
	return a.firstAvailableOnboardingCLI()
}

func (a *Controller) onboardingGenerationAccountHint() string {
	profile := a.integrations.draftProfile()
	if profile.Mode != "agent_bridge" || profile.Model == "" {
		return ""
	}
	for _, cli := range bootstrap.RecommendedProcessingCLIs() {
		if cli.Kind == profile.BridgeKind {
			return fmt.Sprintf("使用 %s 当前账号 · %s", cli.DisplayName, profile.Model)
		}
	}
	return ""
}

func (a *Controller) chooseOnboardingGeneration(mode, kind string) {
	a.onboardingGeneration.automaticDraftID = ""
	a.selectOnboardingGeneration(mode, kind)
}

func (a *Controller) selectOnboardingGeneration(mode, kind string) {
	s, g := &a.integrations, &a.onboardingGeneration
	if s.Busy || (s.Editor && s.DraftMode == mode && (mode == "provider" || s.BridgeKind == kind)) {
		return
	}
	g.failure, g.phase, g.validation = "", onboardingGenerationIdle, GenerationValidation{}
	if mode == "provider" {
		if id := s.GenerationModeSelection[mode]; id != "" {
			if d, found := s.GenerationDrafts[id]; found {
				a.selectGenerationProfile(id, GenerationRow{Profile: d.Profile})
				return
			}
		}
	}
	for _, group := range generationWorkspaceGroups(s.Generation, mode) {
		for _, item := range group.Items {
			if mode == "provider" || kind == item.Icon {
				a.selectGenerationProfile(item.ID, item.Row)
				return
			}
		}
	}
	if mode == "provider" {
		a.selectGenerationProfile("api-"+integrationOperation(), GenerationRow{Profile: GenerationProfile{
			Mode: "provider", Provider: "custom", Endpoint: "https://api.openai.com/v1", Model: "gpt-4.1-mini",
		}})
		return
	}
	a.selectGenerationProfile("agent-"+kind, GenerationRow{Profile: GenerationProfile{Mode: mode, BridgeKind: kind}})
}

func (a *Controller) onboardingGenerationCLIs(c *ui.Context, locked bool) {
	tok, s := a.tokens(), &a.integrations
	hasReady := a.firstAvailableOnboardingCLI() != ""
	title := "用哪个 Agent 提炼"
	if !hasReady && !a.hasDetectedProcessingCLI() {
		title = "未检测到可用于提炼的本机 CLI"
	}
	kitui.Group(c, tok, title, "", func() {
		kitui.GhostButton(c, tok, "重新检测", kitui.IconRefresh, func() { a.refreshLocalHosts(); a.RefreshIntegrations() }).Disabled(locked || s.Loading)
	}, func() {
		for _, cli := range bootstrap.RecommendedProcessingCLIs() {
			profile, ready := s.Generation.AgentBridges[cli.Kind]
			ready = ready && profile.Model != ""
			if !ready && !a.isDetectedProcessingCLI(cli.Kind) {
				continue
			}
			selected := ready && s.BridgeKind == cli.Kind
			login := map[string]string{"codex": "codex login", "pi": "pi", "traex": "traecli login", "antigravity": "agy"}[cli.Kind]
			desc, rowTitle := "尚未登录 · "+cli.LoginHint, cli.DisplayName
			var titleExtra func()
			if ready {
				desc = generationDefaultModel(s.Generation, cli.Kind) + " · 已登录"
			} else {
				rowTitle = ""
				titleExtra = func() { ui.Text(c, cli.DisplayName).FontSize(fsBody).FontWeight(500).TextColor(tok.Text3) }
			}
			kitui.Row(c, tok, kitui.RowOptions{
				Key: "onboarding-cli-" + cli.Kind, Title: rowTitle, TitleExtra: titleExtra, Desc: desc,
				Clickable: ready && !locked, HideChevron: true, Label: "使用 " + cli.DisplayName + " 提炼",
				OnClick: func() { a.chooseOnboardingGeneration("agent_bridge", cli.Kind) },
				Leading: func() {
					ui.Row(c).Gap(sp2).AlignItems(ui.Center).Children(func() {
						onboardingGenerationRadio(tok, c, selected)
						icon := ui.Image(c, agentOriginalIcon(cli.Kind)).Size(24, 24).Fit(ui.Contain)
						if !ready {
							icon.Opacity(0.45)
						}
					})
				},
				Control: func() {
					if selected {
						kitui.Badge(c, tok, "将使用", "accent")
					} else if !ready {
						kitui.SmallButton(c, tok, "复制登录命令", kitui.IconCopy, func() {
							c.WriteClipboard(login)
							a.showOnboardingToast("已复制 " + cli.DisplayName + " 登录命令")
						}).Label("复制 " + cli.DisplayName + " 登录命令")
					}
				},
			})
		}
		if !hasReady {
			ui.Row(c).FillWidth().Gap(sp1).AlignItems(ui.Center).Children(func() {
				kitui.Text(c, tok, "安装受支持的 CLI 并登录后，可重新检测。", kitui.RoleMeta)
				kitui.TextButton(c, tok, "改用模型 API", nil).OnClick(func() { a.chooseOnboardingGeneration("provider", "") })
			})
			a.recommendedProcessingCLIRows(c, &s.Message)
		}
	})
	if hasReady {
		kitui.Text(c, tok, "提炼时，会话和工具记录会交给这个 Agent 配置的模型服务，使用当前账号的额度。", kitui.RoleMeta).TextColor(tok.Text2)
	}
	if s.Message != "" {
		kitui.Text(c, tok, s.Message, kitui.RoleMeta)
	}
}

func (a *Controller) onboardingGenerationAPI(c *ui.Context, locked bool) {
	tok, s, g := a.tokens(), &a.integrations, &a.onboardingGeneration
	halfWidth := (float32(onboardingWidth) - sp3) / 2
	field := func(width float32, label, key string, value *string, placeholder string, password bool) {
		ui.Column(c.Key("onboarding-api-field-" + key)).Width(width).Gap(4).Children(func() {
			ui.Text(c, label).FontSize(fsFootnote).TextColor(tok.Text2)
			inputLabel := label
			if key == "model" {
				inputLabel = "模型 ID"
			}
			input := ui.TextInput(c.Key(fmt.Sprintf("%s-%d", key, s.KeyEpoch)), value).
				Label(inputLabel).Placeholder(placeholder).FillWidth().Height(32).Font(kitui.FontMono).FontSize(fsFootnote).Disabled(locked).OnSubmit(func() {})
			if key == "model" && g.focusModel {
				input.Focus()
				g.focusModel = false
			}
			if password {
				input.Password()
			}
			g.inputFocused = g.inputFocused || input.Focused()
		})
	}
	ui.Column(c.Key("onboarding-generation-api")).FillWidth().Gap(sp3).Children(func() {
		kitui.Text(c, tok, "模型接口", kitui.RoleMeta).FontWeight(600)
		ui.Row(c).FillWidth().Gap(sp3).Children(func() {
			ui.Column(c).Width(halfWidth).Gap(4).Children(func() {
				ui.Text(c, "服务类型").FontSize(fsFootnote).TextColor(tok.Text2)
				ui.Select(c.Key("onboarding-api-protocol"), &s.ProviderLabel, []string{"OpenAI 兼容", "OpenAI", "Anthropic", "Gemini", "Ollama"}).
					Label("服务类型").FillWidth().Height(32).Disabled(locked).OnChange(func() {
					s.CredentialVersion, s.APIKey, s.CredentialConfigured = "", "", false
					if s.ProviderLabel == "Ollama" {
						s.Endpoint = "http://127.0.0.1:11434"
					}
				})
			})
			field(halfWidth, "模型", "model", &s.Model, "实际模型 ID", false)
		})
		field(onboardingWidth, "接口地址", "endpoint", &s.Endpoint, "https://…", false)
		if s.ProviderLabel != "Ollama" {
			placeholder := "只保存在本机受管凭据中"
			if s.CredentialConfigured {
				placeholder = "已保存时留空保留"
			}
			field(onboardingWidth, "API Key", "key", &s.APIKey, placeholder, true)
		}
		kitui.Text(c, tok, onboardingAPITransferHint(s.ProviderLabel, s.Endpoint), kitui.RoleMeta).TextColor(tok.Text2)
		disclosure := kitui.IconChev
		if g.advanced {
			disclosure = kitui.IconDown
		}
		kitui.GhostButton(c, tok, "高级参数（采样温度、最大输出 Token，留空即不发送）", disclosure, func() { g.advanced = !g.advanced }).AlignSelf(ui.Start)
		if g.advanced {
			ui.Row(c).FillWidth().Gap(sp3).Children(func() {
				field(halfWidth, "采样温度", "temperature", &s.Temperature, "未设置", false)
				field(halfWidth, "最大输出 Token", "output-tokens", &s.MaxOutputTokens, "未设置", false)
			})
			if err := s.generationParameterError(); err != nil {
				kitui.Text(c, tok, err.Error(), kitui.RoleMeta).TextColor(tok.Danger)
			}
		}
	})
}

func onboardingAPITransferHint(provider, endpoint string) string {
	if provider == "Ollama" {
		return "提炼请求发送到本机 Ollama，无需 API Key。"
	}
	destination := "配置的模型服务"
	if u, err := url.Parse(strings.TrimSpace(endpoint)); err == nil && (u.Scheme == "https" || u.Scheme == "http") && u.User == nil && u.Hostname() != "" {
		destination = u.Scheme + "://" + u.Host
	}
	return fmt.Sprintf("用于提炼的对话和工具记录会发送到 %s，费用按该服务的规则计算。", destination)
}

func (a *Controller) onboardingProcessAction() (string, bool, func()) {
	s, g := &a.integrations, &a.onboardingGeneration
	if s.Busy && g.phase != onboardingGenerationIdle {
		return "正在验证并启用…", true, nil
	}
	blocked := !a.environment.RuntimeStarted || a.environment.staleRuntimeOwner() || a.environment.Busy ||
		s.Busy || s.Loading || !a.canDispatch() || !s.generationReady() ||
		a.environment.RuntimePreparation.ConfigPath == "" || s.hasPendingGeneration() || generationValidationActive(s.Validation)
	label := "验证并启用"
	if g.failure != "" {
		label = "重新验证"
		if g.phase == onboardingActivating && g.activationRef != nil {
			return "核对启用结果", blocked, a.runOnboardingGeneration
		}
	}
	profile := s.draftProfile()
	eligible := profile.Mode == "agent_bridge" && s.availableProcessingBridge(profile.BridgeKind) && profile.Model != ""
	if profile.Mode == "provider" {
		eligible = profile.Model != "" && profile.Endpoint != "" && s.generationParameterError() == nil &&
			(profile.Provider == "ollama" || strings.TrimSpace(s.APIKey) != "" || s.CredentialConfigured)
	}
	return label, blocked || !eligible, a.runOnboardingGeneration
}

func (a *Controller) onboardingProcessEditAction() func() {
	g := &a.onboardingGeneration
	if g.failure == "" || g.phase == onboardingActivating || a.integrations.Busy || a.integrations.hasPendingGeneration() {
		return nil
	}
	return func() {
		g.failure, g.phase, g.validation, g.focusModel = "", onboardingGenerationIdle, GenerationValidation{}, a.integrations.DraftMode == "provider"
	}
}

func (a *Controller) onboardingGenerationProgress(c *ui.Context) {
	tok, g := a.tokens(), &a.onboardingGeneration
	if g.phase == onboardingGenerationIdle {
		g.shownPhase, g.shownFailure, g.shownSlow = g.phase, "", false
		return
	}
	elapsed := g.validationElapsed
	if g.phase == onboardingValidating && g.failure == "" {
		c.After(time.Second)
		elapsed = time.Since(g.validationStarted)
	}
	slow := g.phase == onboardingValidating && g.failure == "" && elapsed >= 15*time.Second
	progress := ui.Column(c.Key("onboarding-generation-progress")).FillWidth().Radius(8).Background(tok.Fill1).Padding(sp4).Gap(sp1).Role(ui.RoleStatus).Children(func() {
		a.onboardingGenerationProgressRow(c, onboardingSaving, "保存配置", "")
		timing := ""
		if g.phase >= onboardingValidating {
			timing = fmt.Sprintf("%.1f 秒", elapsed.Seconds())
		}
		a.onboardingGenerationProgressRow(c, onboardingValidating, "发送一次简短测试请求", timing)
		if slow {
			ui.Row(c).Gap(sp2).AlignItems(ui.Center).Children(func() {
				kitui.Text(c, tok, "响应较慢… 模型或网络仍在处理。", kitui.RoleMeta).TextColor(tok.Warning)
				kitui.SmallButton(c, tok, "停止验证", nil, a.stopOnboardingValidation).Disabled(g.stopping)
			})
		}
		a.onboardingGenerationProgressRow(c, onboardingSelecting, "启用并启动记忆提炼", "")
		if g.failure == "" {
			return
		}
		kitui.Text(c, tok, g.failure, kitui.RoleMeta).TextColor(tok.Danger)
		if diagnostic := generationValidationDiagnosticLine(g.validation); diagnostic != "" {
			kitui.Text(c, tok, diagnostic, kitui.RoleMeta)
		}
		if suggestion := generationValidationNextStep(g.validation); suggestion != "" {
			kitui.Text(c, tok, suggestion, kitui.RoleMeta)
		} else if g.phase > onboardingSaving && g.phase < onboardingActivating {
			kitui.Text(c, tok, "已保留当前保存的配置，可以核对模型权限、凭据和服务状态后重试。", kitui.RoleMeta)
		} else if g.phase == onboardingActivating {
			kitui.Text(c, tok, "已保留配置与启用回执，可核对原启用结果。", kitui.RoleMeta)
		} else {
			kitui.Text(c, tok, "请检查填写的模型、接口地址和凭据。", kitui.RoleMeta)
		}
	})
	if g.shownPhase != g.phase || g.shownFailure != g.failure || (slow && !g.shownSlow) {
		g.shownPhase, g.shownFailure, g.shownSlow = g.phase, g.failure, slow
		progress.ScrollIntoView()
	}
}

func (a *Controller) onboardingGenerationProgressRow(c *ui.Context, phase onboardingGenerationPhase, label, metric string) {
	tok, g := a.tokens(), &a.onboardingGeneration
	active := g.phase == phase || (phase == onboardingSelecting && g.phase == onboardingActivating)
	ui.Row(c.Key(label)).FillWidth().MinHeight(30).Gap(12).AlignItems(ui.Center).Children(func() {
		ui.Row(c).Size(18, 18).AlignItems(ui.Center).Justify(ui.Center).Children(func() {
			switch {
			case active && g.failure != "":
				ui.Icon(c, kitui.IconClose).FontSize(14).TextColor(tok.Danger)
			case active:
				kitui.Spinner(c, tok)
			case g.phase > phase:
				ui.Icon(c, kitui.IconCheck).FontSize(14).TextColor(tok.OK)
			default:
				kitui.StatusDot(c, tok, "")
			}
		})
		kitui.Text(c, tok, label, kitui.RoleBody).Grow(1)
		if metric != "" {
			ui.Text(c, metric).FontSize(fsFootnote).FontFeatures("tnum").TextColor(tok.Text3)
		}
	})
}

// --- Onboarding generation execution & requests ---

func (a *Controller) runOnboardingGeneration() {
	_, blocked, _ := a.onboardingProcessAction()
	client, accessible := a.accessClient()
	if blocked || !accessible || !a.initialSetup || a.onboardingPage() != onboardingProcess {
		return
	}
	s, g := &a.integrations, &a.onboardingGeneration
	g.automaticDraftID = ""
	config, prepared := a.config, a.environment.RuntimePreparation
	activate, checkComplete := a.activateFirstRuntime, a.firstInitComplete
	if activate == nil {
		activate = bootstrap.ActivateFirstRuntime
	}
	if checkComplete == nil {
		checkComplete = bootstrap.FirstInitializationComplete
	}
	update := a.dispatch
	run := onboardingGenerationRun{client: client, directory: s.Generation, operations: a.generationOperationsDir()}
	profile, id, key := s.draftProfile(), s.ProfileID, s.APIKey
	if profile.Provider == "ollama" {
		key = ""
	}
	if g.phase == onboardingActivating {
		run.phase, run.ref, run.directory = onboardingActivating, g.activationRef, g.activationDirectory
	} else if g.phase > onboardingSaving && s.cleanSaved() {
		ref := *s.Saved
		run.ref = &ref
	}
	s.Busy, s.Loading = true, false
	s.Request++
	g.phase, g.failure, g.validation, g.stopping = onboardingSaving, "", GenerationValidation{}, false
	if run.phase == onboardingActivating {
		g.phase = onboardingActivating
	} else {
		g.validationElapsed = 0
	}
	validationCtx, cancel := context.WithCancel(context.Background())
	g.stopValidation = cancel
	go func() {
		defer cancel()
		firstProgress := true
		err := run.execute(validationCtx, id, profile, key, func(v GenerationValidation, started time.Time) {
			if firstProgress {
				firstProgress = false
				dir := run.directory
				row, ok := dir.row(run.ref)
				update(func() {
					s.Generation = dir
					if ok {
						s.editProfile(id, row)
					}
				})
			}
			update(func() { g.phase, g.validation, g.validationStarted = onboardingValidating, v, started })
		}, func() bool {
			advance := make(chan bool, 1)
			update(func() {
				allowed := validationCtx.Err() == nil
				if allowed {
					g.phase, g.stopValidation, g.validationElapsed = onboardingSelecting, nil, time.Since(g.validationStarted)
				}
				advance <- allowed
			})
			select {
			case allowed := <-advance:
				return allowed
			case <-validationCtx.Done():
				return false
			}
		})
		if err == nil {
			run.phase = onboardingActivating
			update(func() { g.phase = onboardingActivating })
			if err = run.activate(prepared, activate, checkComplete); firstActivationRejected(err) {
				run.phase = onboardingSelecting
			}
		} else if run.phase != onboardingActivating {
			_ = run.refresh()
		}
		pending, pendingErr := loadGenerationOperationsFromDir(run.operations)
		update(func() {
			s.Busy, g.stopping, g.stopValidation = false, false, nil
			if pendingErr == nil {
				s.PendingOperations = pending
			}
			s.Generation = run.directory
			if run.activationRefreshErr != nil {
				s.GenerationError = "启用未写入，暂时无法读取最新提炼配置，请重新检测。"
			}
			if row, found := run.directory.row(run.ref); found && id == run.ref.ID {
				s.editProfile(id, row)
			}
			g.phase, g.validation = run.phase, run.validation
			if !run.validationStarted.IsZero() {
				if g.validationElapsed = generationValidationElapsed(time.Time{}, time.Time{}, run.validation); g.validationElapsed == 0 {
					g.validationElapsed = time.Since(run.validationStarted)
				}
			}
			if err != nil {
				g.failure = onboardingGenerationFailure(run.phase, run.validation, err)
				if run.phase == onboardingActivating {
					g.activationRef, g.activationDirectory = run.ref, run.directory
				} else if firstActivationRejected(err) {
					g.activationRef, g.activationDirectory = nil, GenerationDirectory{}
					g.failure = "启用在写入前被拒绝，配置已保留。可以修改配置、重新验证或稍后配置。"
				}
				return
			}
			g.activationRef, g.activationDirectory = nil, GenerationDirectory{}
			loaded := run.loaded
			if loaded.ConfigFile == "" {
				loaded.ConfigFile = config.ConfigFile
			}
			a.acceptFirstRuntimeActivation(loaded, prepared, run.activationClearErr, false)
			a.showOnboardingDone(generationLabel(s.Generation, run.ref))
		})
	}()
}

func (a *Controller) stopOnboardingValidation() {
	g := &a.onboardingGeneration
	if g.phase == onboardingValidating && !g.stopping && g.stopValidation != nil {
		g.stopping = true
		g.stopValidation()
	}
}

func (r *onboardingGenerationRun) refresh() error {
	dir, err := readOnboardingGenerationDirectory(r.client)
	if err == nil {
		r.directory = dir
	}
	return err
}

func readOnboardingGenerationDirectory(client ProjectControlClient) (GenerationDirectory, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	var dir GenerationDirectory
	return dir, client.request(ctx, http.MethodGet, "/v1/generation", nil, &dir)
}

func (r *onboardingGenerationRun) execute(validationCtx context.Context, id string, profile GenerationProfile, key string,
	progress func(GenerationValidation, time.Time), beginEnabling func() bool) error {
	if r.phase == onboardingActivating {
		return nil
	}
	r.phase = onboardingSaving
	if r.ref == nil {
		if err := r.save(id, profile, key); err != nil {
			return err
		}
	}
	r.phase = onboardingValidating
	if err := r.validate(validationCtx, progress, beginEnabling); err != nil {
		return err
	}
	r.phase = onboardingSelecting
	return r.selectNext()
}

func (r *onboardingGenerationRun) mutate(op generationUIOperation, method, path string, payload map[string]any, out any) error {
	if _, err := recordGenerationOperationAt(r.operations, op); err != nil {
		return errors.New("无法记录配置操作，未发送请求")
	}
	payload["operation_id"], payload["expected_revision"] = op.Operation, r.directory.Revision
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	if err := r.client.request(ctx, method, path, payload, out); err != nil {
		var rejected *ControlResponseError
		if errors.As(err, &rejected) && rejected.Status >= 400 && rejected.Status < 500 &&
			rejected.Phase != "post_mutation" && rejected.Code != "operation_id_conflict" {
			if clearErr := controlplane.FinishUIOperation(r.operations, op.Operation); clearErr != nil {
				return clearErr
			}
		}
		return err
	}
	return nil
}

func (r *onboardingGenerationRun) save(id string, profile GenerationProfile, key string) error {
	op := generationUIOperation{Kind: "save", Operation: integrationOperation(), Profile: id}
	payload := map[string]any{"profile": profile}
	if key != "" {
		payload["api_key"] = key
	}
	var receipt struct {
		Result struct {
			GenerationRef
			Digest string `json:"digest"`
		} `json:"result"`
	}
	if err := r.mutate(op, http.MethodPut, "/v1/generation/profiles/"+url.PathEscape(id), payload, &receipt); err != nil {
		return err
	}
	if err := r.refresh(); err != nil {
		return err
	}
	row, found := r.directory.row(&receipt.Result.GenerationRef)
	if !found || receipt.Result.ID != id || row.Digest == "" || row.Digest != receipt.Result.Digest {
		return errors.New("保存回执与配置不匹配")
	}
	r.ref = &receipt.Result.GenerationRef
	return controlplane.FinishUIOperation(r.operations, op.Operation)
}

func (r *onboardingGenerationRun) validate(parent context.Context, progress func(GenerationValidation, time.Time), beginEnabling func() bool) error {
	op := generationUIOperation{Kind: "validations", Operation: integrationOperation(), Profile: r.ref.ID, Revision: r.ref.Revision}
	r.validationStarted = time.Now()
	progress(GenerationValidation{Status: "queued", Phase: "queued"}, r.validationStarted)
	var receipt struct {
		Result struct {
			Operation string `json:"operation_id"`
		} `json:"result"`
	}
	if err := r.mutate(op, http.MethodPost, "/v1/generation/validations", map[string]any{"profile": r.ref}, &receipt); err != nil {
		if parent.Err() != nil {
			var rejected *ControlResponseError
			if errors.As(err, &rejected) && rejected.Status >= 400 && rejected.Status < 500 &&
				rejected.Phase != "post_mutation" && rejected.Code != "operation_id_conflict" {
				return context.Canceled
			}
			return r.cancelValidation(op.Operation)
		}
		return err
	}
	if parent.Err() != nil {
		return r.cancelValidation(op.Operation)
	}
	if receipt.Result.Operation != op.Operation {
		return errors.New("验证登记回执与请求不匹配")
	}
	ctx, cancel := context.WithTimeout(parent, 7*time.Minute)
	defer cancel()
	for {
		err := r.client.readGenerationValidation(ctx, op.Operation, &r.validation)
		if parent.Err() != nil {
			return r.cancelValidation(op.Operation)
		}
		if err != nil {
			return err
		}
		if !generationValidationActive(r.validation) {
			break
		}
		progress(r.validation, r.validationStarted)
		select {
		case <-time.After(onboardingValidationPollInterval):
		case <-parent.Done():
			return r.cancelValidation(op.Operation)
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	if err := r.refresh(); err != nil {
		return err
	}
	row, saved := r.directory.row(r.ref)
	if !saved || r.validation.Reference == nil || *r.validation.Reference != *r.ref || row.Digest != r.validation.Digest {
		return errors.New("验证回执与所选配置不匹配")
	}
	if parent.Err() != nil {
		return r.cancelValidation(op.Operation)
	}
	if r.validation.Status != "passed" || !r.validation.Plain || !r.validation.Schema || !r.validation.Quality ||
		r.directory.Validations[op.Operation].Digest != row.Digest || !r.directory.validated(r.ref) {
		if generationValidationCanFinish(r.validation) {
			if err := controlplane.FinishUIOperation(r.operations, op.Operation); err != nil {
				return err
			}
		}
		return errors.New("本次测试请求未通过验证")
	}
	if !beginEnabling() {
		return r.cancelValidation(op.Operation)
	}
	return controlplane.FinishUIOperation(r.operations, op.Operation)
}

func (r *onboardingGenerationRun) cancelValidation(operation string) error {
	if err := r.refresh(); err != nil {
		return err
	}
	if err := r.client.stopGenerationValidation(operation, r.directory.Revision); err != nil &&
		!IsControlErrorCode(err, http.StatusNotFound, "generation_validation_not_found") {
		return err
	}
	if err := controlplane.FinishUIOperation(r.operations, operation); err != nil {
		return err
	}
	return context.Canceled
}

func (r *onboardingGenerationRun) selectNext() error {
	op := generationUIOperation{Kind: "next", Operation: integrationOperation(), Profile: r.ref.ID, Revision: r.ref.Revision}
	var receipt struct {
		Result struct {
			Next *GenerationRef `json:"next"`
		} `json:"result"`
	}
	if err := r.mutate(op, http.MethodPut, "/v1/generation/next", map[string]any{"profile": r.ref}, &receipt); err != nil {
		return err
	}
	if err := r.refresh(); err != nil {
		return err
	}
	if receipt.Result.Next == nil || *receipt.Result.Next != *r.ref || r.directory.Next == nil || *r.directory.Next != *r.ref || !r.directory.validated(r.ref) {
		return errors.New("待启用回执与本次验证的配置不匹配")
	}
	return controlplane.FinishUIOperation(r.operations, op.Operation)
}

func (r *onboardingGenerationRun) activate(prepared bootstrap.FirstRuntime,
	activate func(context.Context, bootstrap.FirstRuntime, bootstrap.FirstGenerationReference, string, int64) error,
	checkComplete func(string) (bool, error)) error {
	row, ok := r.directory.row(r.ref)
	if !ok || r.directory.Next == nil || *r.directory.Next != *r.ref || !r.directory.validated(r.ref) {
		return errors.New("当前配置尚无可确认的验证与待启用回执")
	}
	base, cancel := context.WithTimeout(context.Background(), 4*time.Minute)
	defer cancel()
	ctx, end := bootstrap.TrackStartupContext(base)
	defer end()
	if err := activate(ctx, prepared, bootstrap.FirstGenerationReference{ID: r.ref.ID, Revision: r.ref.Revision}, row.Digest, r.directory.Revision); err != nil {
		if firstActivationRejected(err) {
			r.activationRefreshErr = r.refresh()
			if r.activationRefreshErr != nil && errors.Is(err, bootstrap.ErrFirstActivationRejected) {
				prepared.ActivationFile = ""
				if bootstrap.StartFirstRuntime(ctx, prepared) == nil {
					r.activationRefreshErr = r.refresh()
				}
			}
		}
		return err
	}
	loaded, err := LoadConfig(prepared.ConfigPath)
	if err != nil {
		return err
	}
	complete, err := checkComplete(prepared.ConfigPath)
	if err != nil {
		return err
	}
	if !complete {
		return errors.New("初始化完成回执尚未确认")
	}
	if loaded.ProjectControl == nil {
		return errors.New("无法读取启用后的记忆提炼配置")
	}
	active, err := readOnboardingGenerationDirectory(ProjectControlClient{Config: *loaded.ProjectControl, HTTP: r.client.HTTP})
	if err != nil {
		return err
	}
	if activeRow, found := active.row(active.Active); !found || *active.Active != *r.ref || activeRow.Digest != row.Digest {
		return errors.New("实际启用配置与本次已验证配置不同")
	}
	r.loaded, r.directory, r.activationClearErr = loaded, active, bootstrap.ClearFirstSetupDeferred(prepared.ConfigPath)
	return nil
}

func firstActivationRejected(err error) bool {
	var response *ControlResponseError
	return errors.Is(err, bootstrap.ErrFirstActivationRejected) ||
		(errors.As(err, &response) && response.Status == http.StatusConflict && response.Code == "revision_conflict" && response.Phase == "pre_mutation")
}

func onboardingGenerationFailure(phase onboardingGenerationPhase, validation GenerationValidation, err error) string {
	if errors.Is(err, context.Canceled) && phase == onboardingValidating {
		return "已停止验证，配置已保存。"
	}
	prefix := phase.label() + "未完成"
	if message := generationValidationMessage(validation.ErrorCode); message != "" {
		return prefix + " · " + message
	}
	var response *ControlResponseError
	if errors.As(err, &response) {
		detail := fmt.Sprintf("HTTP %d", response.Status)
		if message := generationValidationMessage(response.Code); message != "" {
			detail += " · " + message
		}
		return prefix + " · " + detail
	}
	return prefix + "，请核对本地服务与原操作回执。"
}

// --- First generation setup validation helpers ---

func (a *Controller) firstGenerationEnableBlocker() string {
	s := &a.integrations
	missingCLI := s.Editor && s.DraftMode == "agent_bridge" && !s.availableProcessingBridge(s.BridgeKind)
	switch {
	case !a.environment.RuntimeStarted || a.environment.staleRuntimeOwner():
		return "记忆服务尚未启动，请先返回上一步检查服务。"
	case a.environment.Busy || a.environment.RestartingStaleDaemon:
		return "正在启用记忆提炼，请等待完成。"
	case generationValidationActive(s.Validation):
		if elapsed := generationValidationElapsed(time.Now(), s.ValidationStartedAt, s.Validation); elapsed >= 15*time.Second {
			return fmt.Sprintf("验证响应较慢，已等待 %d 秒。可继续等待或停止验证。", elapsed/time.Second)
		}
		return "正在进行真实验证，验证通过后可继续。"
	case s.Busy:
		return "正在处理配置，请等待操作完成。"
	case s.SaveOperation != "":
		return "保存结果待确认，请核对原操作。"
	case s.Editor && !missingCLI && !s.cleanSaved():
		return "请先保存当前草稿。"
	case s.Validation.Status == "failed" || s.Validation.Status == "result_unknown":
		return "验证尚未通过，已保存的配置可继续使用。请重试或调整配置。"
	case s.hasPendingGeneration():
		return "有操作结果待确认，请先核对原操作。"
	}
	if missingCLI {
		if unconfigured := a.detectedUnconfiguredProcessingCLIs(); len(unconfigured) > 0 {
			for _, cli := range unconfigured {
				if s.BridgeKind == cli.Kind {
					return fmt.Sprintf("已检测到 %s，请先在终端完成登录并选择默认模型后重新检测。", cli.DisplayName)
				}
			}
			return "已检测到本机 CLI，请先在终端完成登录并选择默认模型后重新检测。"
		}
		return "请先安装或重新检测本机 CLI，或先进入 Memlane 稍后配置。"
	}
	if s.Editor && !s.Generation.validated(s.Saved) {
		return "草稿已保存，请先进行真实验证。"
	}
	next := s.Generation.Next
	if next == nil || (s.Editor && *next != *s.Saved) {
		return "请先将当前配置设为待启用。"
	}
	if !s.Generation.validated(next) {
		return "待启用配置尚未通过真实验证。"
	}
	if !a.generationCanUse(next) {
		return "待启用配置的本机 CLI 当前不可用，请重新检测。"
	}
	return ""
}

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
	switch v.Status {
	case "queued":
		return "验证已登记，正在等待执行"
	case "running":
		return firstNonEmptyText(generationPhaseLabels[v.Phase], "正在验证")
	case "passed":
		return "验证通过"
	case "failed":
		return "验证未通过"
	case "result_unknown":
		return "验证结果未确认"
	}
	return ""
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
	validationNetworkErrors = map[string]string{
		"gaierror": "DNS 解析失败", "ConnectTimeout": "连接超时", "ReadTimeout": "读取超时", "WriteTimeout": "写入超时",
		"PoolTimeout": "等待连接超时", "TimeoutError": "等待超时", "ConnectError": "连接失败", "ConnectionRefusedError": "连接被拒绝",
		"ConnectionError": "连接异常", "ConnectionResetError": "连接已重置", "ConnectionAbortedError": "连接中止",
		"BrokenPipeError": "连接已关闭", "ProxyError": "代理连接失败", "OSError": "系统连接异常",
		"ReadError": "读取连接失败", "WriteError": "写入连接失败", "RemoteProtocolError": "远端协议异常",
	}
	validationDiagnosticCodes = map[string]string{
		"dns_resolution_failed": "DNS 解析失败", "connection_refused": "连接被拒绝", "connection_error": "连接异常",
		"probe_output_too_large": "验证回执超过大小上限", "probe_output_invalid_json": "验证回执无法解析",
		"probe_output_invalid_schema": "验证回执格式无效", "ollama_native_schema_unverified": "Ollama 结构化能力回执缺失或不匹配",
	}
	validationBridgeErrors = map[string]string{
		"pi_timeout": "Pi 模型请求超时", "pi_model_failed": "Pi 模型请求失败", "pi_authentication_required": "Pi 需要登录",
		"codex_timeout": "Codex 模型请求超时", "codex_connection_failed": "Codex 连接失败", "codex_model_failed": "Codex 模型请求失败",
		"antigravity_timeout": "Antigravity 模型请求超时", "antigravity_model_failed": "Antigravity 模型请求失败",
		"traex_timeout": "TraeX 模型请求超时", "traex_connection_failed": "TraeX 连接失败", "traex_model_failed": "TraeX 模型请求失败",
	}
)

func generationValidationDiagnosticLine(v GenerationValidation) string {
	var parts []string
	if stage := generationPhaseLabels[firstNonEmptyText(v.DiagnosticStage, v.FailedPhase)]; stage != "" {
		parts = append(parts, "失败阶段："+strings.TrimPrefix(stage, "正在"))
	}
	if v.HTTPStatus >= 100 && v.HTTPStatus <= 599 {
		parts = append(parts, fmt.Sprintf("HTTP %d", v.HTTPStatus))
	}
	if label := validationNetworkErrors[v.NetworkError]; label != "" {
		parts = append(parts, label)
	}
	if label := validationDiagnosticCodes[v.DiagnosticCode]; label != "" && !slices.Contains(parts, label) {
		parts = append(parts, label)
	}
	if label := validationBridgeErrors[v.BridgeErrorCode]; label != "" {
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

func generationValidationNextStep(v GenerationValidation) string {
	if v.Status != "failed" && v.Status != "result_unknown" {
		return ""
	}
	advice := "请核对原验证，或调整模型配置后重新验证。"
	switch {
	case v.ErrorCode == "validation_cleanup_unconfirmed" || v.ErrorCode == "validation_owner_interrupted":
		advice = "请先核对原验证和服务状态，再重新验证。"
	case v.ErrorCode == "generation_bridge_changed_revalidate":
		advice = "请核对 Agent 的当前模型和权限，再重新验证。"
	case v.HTTPStatus == 401 || v.HTTPStatus == 403 || v.ErrorCode == "authentication_failed" || v.ErrorCode == "permission_denied":
		advice = "请检查凭据和模型权限，再重新验证。"
	case v.HTTPStatus == 402 || v.HTTPStatus == 429 || v.ErrorCode == "rate_or_quota_limit" || v.ErrorCode == "payment_required":
		advice = "请检查模型额度和请求限制，稍后重新验证。"
	case v.ErrorCode == "dns_resolution_failed" || v.NetworkError == "gaierror" || v.DiagnosticCode == "dns_resolution_failed":
		advice = "请检查 API 地址与 DNS，再重新验证。"
	case v.HTTPStatus >= 500 && v.HTTPStatus <= 599:
		advice = "请检查模型服务状态，恢复后重新验证。"
	case v.ErrorCode == "validation_timeout" || v.ErrorCode == "provider_timeout":
		advice = "请核对原验证，或在模型服务恢复响应后重新验证。"
	case v.ErrorCode == "provider_connection_unconfirmed":
		advice = "请检查 API 地址、网络和代理设置，再重新验证。"
	}
	return "已保留当前保存的配置，无需重新填写。" + advice
}

func (s *IntegrationState) canRetryGenerationValidation() bool {
	return (s.Validation.Status == "failed" || s.Validation.Status == "result_unknown") &&
		!s.Busy && s.cleanSaved() && (s.DraftMode != "agent_bridge" || s.availableProcessingBridge(s.BridgeKind))
}

func (a *Controller) retryGenerationValidation() {
	s := &a.integrations
	if _, ok := a.accessClient(); !ok || !s.canRetryGenerationValidation() {
		return
	}
	var cleared *generationUIOperation
	if s.Validation.Status == "result_unknown" && s.ValidationOperation != "" {
		for _, pending := range s.PendingOperations {
			if pending.Kind == "validations" && pending.Operation == s.ValidationOperation && pending.Profile == s.Saved.ID {
				cp := pending
				if !a.finishGenerationOperation(pending.Operation) {
					return
				}
				cleared = &cp
				break
			}
		}
	}
	beforeOp := s.ValidationOperation
	a.generationAction("validations")
	if cleared != nil && !s.Busy && s.ValidationOperation == beforeOp {
		_ = a.recordGenerationOperation(*cleared)
	}
}
