package settings

import (
	"github.com/egoist/mygo/ui"
	kitui "github.com/zwhu/memlane/kit/ui"
)

func (a *Controller) onboardingConnectionRuntime(c *ui.Context) {
	tok := a.tokens()
	s := &a.environment
	onboardingHeading(tok, c, "接入 Agent", "准备好本地记忆服务后，即可确认接入所选 Agent。")
	if s.Error != "" {
		kitui.Text(c, tok, s.Error, kitui.RoleMeta).TextColor(tok.Danger)
	}
	if s.Busy && s.RuntimeStage != "" {
		a.setupStageBanner(c, s.RuntimeStage+"…", "等待本地服务就绪", s.Cancel)
		return
	}
	if a.config.FirstInstall != nil && (!s.OwnerStatusChecked || s.OwnerStatus == nil) {
		kitui.SmallButton(c, tok, "重新检查", kitui.IconRefresh, a.inspectOwnerRuntimeStatusOnlyAsync).Disabled(s.ownerInspecting)
		return
	}
	kitui.SmallButton(c, tok, "重试启动", kitui.IconRefresh, func() { a.beginFirstRuntime(3) }).
		Disabled(s.Loading || s.selectedAgentsSaving)
}

func (a *Controller) onboardingBar(c *ui.Context, page onboardingPage) {
	tok := a.tokens()
	bar := ui.Row(c.Key("first-use-topbar")).FillWidth().Height(52).Shrink(0).Padding(0, sp4).AlignItems(ui.Center)
	if page != onboardingEnv && page != onboardingDone {
		bar.BorderWidth(0, 0, 1, 0).BorderColor(tok.Border)
	}
	bar.Children(func() {
		ui.Row(c).Width(240).Height(52).Padding(0, 0, 0, 72).Gap(sp2).DragWindow().AlignItems(ui.Center).Children(func() {
			ui.Image(c, a.host.BrandMark).Size(20, 20).Fit(ui.Contain)
			kitui.Text(c, tok, "Memlane", kitui.RoleBody).FontWeight(600)
		})
		ui.Row(c).Grow(1).Height(52).DragWindow()
		ui.Row(c).Width(240).Height(52).Justify(ui.End).AlignItems(ui.Center).DragWindow().Children(func() {
			if page != onboardingDone {
				a.onboardingHelpMenu(c)
			}
		})
	})
}

func (a *Controller) onboardingHelpMenu(c *ui.Context) {
	tok := a.tokens()
	s := &a.environment
	kitui.GhostButton(c, tok, "遇到问题", kitui.IconInfo, nil).PopoverMenuButton(func(m *ui.Menu) {
		if m.Item("查看环境详情").Chosen() {
			s.Details, s.Manual = true, false
		}
		if m.Item("复制诊断，交给 Agent 排查").Chosen() {
			a.copyOnboardingDiagnostic(c)
		}
		if m.Item("导出诊断包…").Disabled(s.Exporting || a.host.ChooseDiagnosticPath == nil).Chosen() {
			a.exportEnvironmentDiagnostic()
		}
		m.Separator()
		if m.Item("指定已有组件路径…").Disabled(a.onboardingBusy() || s.Loading).Chosen() {
			s.Details, s.Manual = true, true
		}
	})
}

func (a *Controller) onboardingFooter(c *ui.Context, page onboardingPage, label string, disabled bool, run func()) {
	tok := a.tokens()
	ui.Row(c.Key("first-use-footer")).FillWidth().Height(64).Shrink(0).Padding(0, sp6).Gap(sp2).
		AlignItems(ui.Center).Background(tok.Bg).BorderWidth(1, 0, 0, 0).BorderColor(tok.Border).Children(func() {
		hint := ""
		switch page {
		case onboardingConnect:
			hint = a.onboardingConnectHint()
			if a.canDeferOnboardingConnections() || a.onboardingConnection.BatchRunning {
				kitui.GhostButton(c, tok, "稍后接入", nil, a.deferOnboardingConnections).Disabled(a.onboardingBusy())
			}
		case onboardingProcess:
			hint = "验证会向所选模型发送测试请求。"
			kitui.GhostButton(c, tok, "稍后配置，先进入 Memlane", nil, a.deferFirstGenerationSetup).Disabled(!a.canDeferFirstGenerationSetup())
		}
		if page == onboardingProcess {
			ui.Column(c).Grow(1).MinWidth(0).AlignItems(ui.End).Gap(sp1).Children(func() {
				if account := a.onboardingGenerationAccountHint(); account != "" {
					ui.Text(c, account).FontSize(fsFootnote).TextColor(tok.Text2).SingleLine()
				}
				ui.Text(c, hint).FontSize(fsFootnote).TextColor(tok.Text2).SingleLine()
			})
		} else {
			ui.Text(c, hint).FontSize(fsFootnote).TextColor(tok.Text3).Grow(1).MinWidth(0).SingleLine().TextAlign(ui.Center)
		}
		backPage, backLabel := onboardingEnv, "返回首页"
		if page == onboardingConnect {
			backPage, backLabel = onboardingAgents, "返回选择 Agent"
		}
		kitui.OutlineButton(c, tok, backLabel, nil, func() { a.navigateOnboarding(backPage) }).Height(32).Padding(0, 16).Disabled(a.onboardingBusy())
		if page == onboardingProcess {
			if edit := a.onboardingProcessEditAction(); edit != nil {
				kitui.OutlineButton(c, tok, "修改配置", nil, edit).Height(32).Padding(0, 16)
			}
		}
		onboardingPrimary(tok, c, label, disabled, run)
	})
}
