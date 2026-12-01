package settings

import (
	"fmt"
	"strings"
	"time"

	"github.com/egoist/mygo/ui"
	kitui "github.com/zwhu/memlane/kit/ui"
)

const cogneeInstallCommand = `uv pip install "cognee==1.6.7"`

type installOption uint8

const (
	installTerminal installOption = iota + 1
	installAgent
)

var installDisclosureOpen = kitui.IconSVG(`<path d="m5 8 5 5 5-5"/>`)

func (a *Controller) installOptions(c *ui.Context) {
	tok := a.tokens()
	s := &a.environment
	kitui.Group(c, tok, "", "", nil, func() {
		for _, option := range []struct {
			id                  installOption
			icon                *ui.SVG
			title, help, action string
			content             string
		}{
			{installTerminal, onboardingTerminalIcon, "1. 复制命令，在终端安装", "Cognee 1.6.7 支持 Python 3.10–3.14，此命令使用 uv 安装。", "复制命令", cogneeInstallCommand},
			{installAgent, onboardingChatIcon, "2. 让你的 Agent 帮忙安装", "复制给能使用本机终端的 Agent，它会检查环境、启动服务并接入你选择的 Agent。", "复制提示词", agentSetupPrompt},
		} {
			open := s.installOption == option.id
			kitui.Row(c.Key(option.id), tok, kitui.RowOptions{
				Title: option.title, Clickable: true, HideChevron: true,
				Leading: func() { ui.Icon(c, option.icon).FontSize(fsHeading).TextColor(tok.Text2) },
				Control: func() {
					chevron := kitui.IconChev
					if open {
						chevron = installDisclosureOpen
					}
					ui.Icon(c, chevron).FontSize(fsReading).TextColor(tok.Text3)
				},
				OnClick: func() {
					if open {
						s.installOption = 0
					} else {
						s.installOption = option.id
					}
				},
			})
			if !open {
				continue
			}
			ui.Column(c.Key(option.action)).FillWidth().Gap(sp2).Padding(sp3, sp4).Children(func() {
				kitui.Text(c, tok, option.help, kitui.RoleMeta).TextColor(tok.Text2)
				ui.Row(c).FillWidth().Justify(ui.End).Children(func() {
					kitui.SmallButton(c, tok, option.action, kitui.IconCopy, func() {
						c.WriteClipboard(option.content)
						s.Message = "已复制"
						a.showOnboardingToast(s.Message)
					})
				})
				if option.id == installTerminal {
					ui.Text(c, option.content).Font(kitui.FontMono).FontSize(fsBody).TextColor(tok.Text1)
				} else {
					ui.Scroll(c).FillWidth().Height(224).Children(func() {
						ui.Text(c, option.content).FillWidth().Padding(sp2, sp3).Font(kitui.FontUI).FontSize(fsFootnote).TextColor(tok.Text1).LineHeight(1.55)
					})
				}
			})
		}
	})
}

func (s *EnvironmentSetupState) localRuntimeState() string {
	switch {
	case s.Busy && s.RuntimeStage != "":
		return "starting"
	case s.OnboardingRuntimeFailed:
		return "error"
	case s.RuntimeStarted:
		return "ready"
	case s.RuntimeState != "":
		return s.RuntimeState
	case s.Loaded && len(s.Plan.Items) > 0 && !s.Plan.Complete():
		return "needs_install"
	case s.Loaded && s.Plan.Complete():
		return "stopped"
	default:
		return ""
	}
}

func (a *Controller) copyOnboardingDiagnostic(c *ui.Context) {
	_, prompt := a.environmentDiagnostic()
	if s := &a.environment; s.localRuntimeState() == "error" {
		if recovery := a.runtimeRecoveryPrompt(); recovery != "" {
			prompt += "\n\n" + recovery
		}
	}
	c.WriteClipboard(prompt)
	a.showOnboardingToast("已复制诊断，请在 Agent 的新会话中粘贴")
}

func (a *Controller) onboardingEnvironment(c *ui.Context) {
	tok := a.tokens()
	s := &a.environment
	state := s.localRuntimeState()
	title, detail := "正在检查本机环境", ""
	switch state {
	case "needs_install":
		title, detail = "安装本地记忆服务", "完成后回到这里，Memlane 会自动检查安装结果。"
	case "stopped":
		title, detail = "Memlane 服务已停止", "依赖已准备好。启动服务后，可以连接 Agent 或配置记忆提炼。"
	case "starting":
		title, detail = "正在启动 Memlane 服务", "正在等待记忆引擎与接入网关就绪"
		if !s.Busy && !a.windowIsHidden() && !a.windowIsInactive() && !c.Now().Before(s.nextRuntimeCheck) {
			s.nextRuntimeCheck = c.Now().Add(2 * time.Second)
			a.refreshEnvironment()
		}
		if !a.windowIsHidden() && !a.windowIsInactive() {
			c.After(2 * time.Second)
		}
	case "ready":
		title, detail = "本地记忆服务已就绪", "可以先连接 Agent，也可以先选择提炼模型。"
	case "error":
		title, detail = "Memlane 服务需要处理", "查看诊断，处理报告的问题后重新检测。"
		if s.recoverableLockedRuntime() {
			detail = "后台仍在运行。可复制恢复步骤，先检查并停止原进程，再启动服务。"
		}
	}
	ui.Column(c).FillWidth().Gap(sp2).AlignItems(ui.Center).Children(func() {
		setupHeading(tok, c, title)
		if detail != "" {
			setupDescription(tok, c, detail)
		}
	})
	switch state {
	case "needs_install":
		a.installOptions(c)
	case "ready":
		a.onboardingReadyActions(c)
	case "stopped":
		ui.Row(c).FillWidth().Justify(ui.Center).Children(func() {
			kitui.PrimaryButton(c, tok, "启动服务", a.continueEnvironment).Disabled(s.Loading || s.RestartingStaleDaemon || s.staleRuntimeOwner())
		})
	case "error":
		kitui.Group(c, tok, "", "", nil, func() {
			kitui.Row(c, tok, kitui.RowOptions{Key: "runtime-issue", Title: "查看诊断", Clickable: true,
				DescExtra: func() { kitui.Text(c, tok, s.Error, kitui.RoleMeta).TextColor(tok.Text2) },
				OnClick:   func() { s.Details = true },
				Leading:   func() { kitui.StatusDot(c, tok, "warn") }})
		})
	case "starting", "":
		ui.Row(c).FillWidth().Justify(ui.Center).Children(func() { kitui.Spinner(c, tok) })
	}
	if s.Message != "" && s.Message != "已复制" {
		ui.Row(c).FillWidth().Justify(ui.Center).Children(func() { kitui.Text(c, tok, s.Message, kitui.RoleMeta) })
	}
	if state == "needs_install" || state == "error" {
		ui.Row(c).FillWidth().Gap(sp2).Justify(ui.Center).Children(func() {
			kitui.GhostButton(c, tok, "重新检测", kitui.IconRefresh, a.refreshEnvironment).Disabled(s.Loading)
			if state == "error" && s.recoverableLockedRuntime() {
				a.copyRuntimeRecoveryAction(c)
			} else {
				kitui.GhostButton(c, tok, "指定已有 Python", nil, func() {
					s.Details, s.Manual = true, true
				}).Disabled(s.Loading || s.Busy)
			}
		})
	}
}

func (a *Controller) onboardingReadyActions(c *ui.Context) {
	tok := a.tokens()
	s := &a.environment
	var connected, awaiting int
	for _, row := range a.integrations.Connections.Connections {
		label, _ := a.onboardingConnectionStatus(row)
		switch label {
		case "已生效":
			connected++
		case "待新会话":
			awaiting++
		}
	}
	var states []string
	if connected > 0 {
		states = append(states, fmt.Sprintf("%d 个已连接", connected))
	}
	if awaiting > 0 {
		states = append(states, fmt.Sprintf("%d 个待新会话", awaiting))
	}
	kitui.Group(c, tok, "", "", nil, func() {
		kitui.Row(c, tok, kitui.RowOptions{Key: "ready-agents", Value: strings.Join(states, " · "), Title: "连接 Agent",
			DescExtra: func() {
				kitui.Text(c, tok, "选择要记录哪些 Agent 的对话。", kitui.RoleMeta).TextColor(tok.Text2)
			},
			Clickable: true, Disabled: !s.RuntimeStarted, Leading: func() { ui.Icon(c, onboardingChatIcon).FontSize(fsHeading).TextColor(tok.Text2) },
			OnClick: func() { a.navigateOnboarding(onboardingAgents); a.refreshLocalHosts() }})
		kitui.Row(c, tok, kitui.RowOptions{Key: "ready-generation", Title: "配置记忆提炼",
			DescExtra: func() {
				kitui.Text(c, tok, "选择用于提炼记忆的模型。", kitui.RoleMeta).TextColor(tok.Text2)
			},
			Clickable: true, Disabled: !s.RuntimeStarted, Leading: func() { ui.Icon(c, onboardingSparkIcon).FontSize(fsHeading).TextColor(tok.Text2) },
			OnClick: func() { a.setInitialStep(3); a.showOnboardingProcess() }})
	})
	ui.Row(c).FillWidth().Justify(ui.Center).Children(func() {
		kitui.GhostButton(c, tok, "稍后配置，先进入 Memlane", nil, a.deferFirstGenerationSetup).Disabled(!a.canDeferFirstGenerationSetup())
	})
}
