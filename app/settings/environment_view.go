package settings

import (
	"github.com/egoist/mygo/ui"
	"github.com/zwhu/memlane/internal/bootstrap"
	kitui "github.com/zwhu/memlane/kit/ui"
)

func (a *Controller) environmentSetup(c *ui.Context, initial bool) {
	tok := a.tokens()
	if initial {
		a.onboardingEnvironment(c)
		a.initialEnvironmentDetails(c)
		return
	}
	s := &a.environment
	if !s.Loaded && !s.Loading && a.canDispatch() {
		a.refreshEnvironment()
	}
	state := s.localRuntimeState()
	ui.Column(c.Key("settings-environment-section")).FillWidth().Gap(sp3).Children(func() {
		kitui.Group(c, tok, "运行环境", "", func() {
			switch state {
			case "ready":
				kitui.Badge(c, tok, "服务已就绪", "ok")
			case "stopped":
				kitui.Badge(c, tok, "服务已停止", "warn")
			case "needs_install":
				kitui.Badge(c, tok, "待安装", "warn")
			case "error":
				kitui.Badge(c, tok, "需要处理", "warn")
			}
			if state == "starting" || s.Loading {
				kitui.Spinner(c, tok)
			}
			kitui.SmallButton(c, tok, "重新检测", kitui.IconRefresh, a.refreshEnvironment).Disabled(s.Loading || s.Busy)
			label := "查看详情"
			if s.Details {
				label = "收起详情"
			}
			kitui.SmallButton(c, tok, label, nil, func() { s.Details = !s.Details })
		}, func() {
			if s.Loading && !s.Loaded {
				kitui.SkeletonGroup(c, tok, 3, 2, true, true)
				return
			}
			for _, row := range s.Plan.Items {
				status := row.Observation.Status
				dotState := environmentDotState(status)
				desc := dependencyDisplayVersion(row)
				if row.Observation.Reason != "" && (s.Details || status != bootstrap.Available && status != bootstrap.Ready) {
					desc = desc + "\n" + bootstrap.RedactInstallerText(row.Observation.Reason)
				}
				kitui.Row(c, tok, kitui.RowOptions{
					Key: "environment-" + row.Requirement.ID, Title: dependencyDisplayName(row.Requirement), Desc: desc,
					Leading: func() {
						ui.Row(c).AlignItems(ui.Center).Gap(sp2).Children(func() {
							kitui.StatusDot(c, tok, dotState)
							dependencyMark(tok, c, row.Requirement.ID)
						})
					},
					Value: environmentLabel(status), ValueColor: serviceStatusColor(tok, dotState),
				})
			}
		})
		if s.Error != "" {
			ui.Column(c).FillWidth().Padding(sp3, sp4).Gap(sp1).Radius(radius).Background(tok.Danger.Alpha(0.08)).Children(func() {
				ui.Text(c, "准备未完成").Font(kitui.FontUI).FontSize(fsFootnote).FontWeight(600).TextColor(tok.Danger)
				summary := ui.Text(c, bootstrap.RedactInstallerText(s.Error)).Font(kitui.FontUI).FontSize(fsCaption).TextColor(tok.Text2).LineHeight(1.6)
				if !s.Details {
					summary.MaxLines(2)
				}
			})
		}
		if state == "error" && s.recoverableLockedRuntime() && !a.canRetryDailyRuntimeStartup() {
			a.copyRuntimeRecoveryAction(c)
		}
		if state == "needs_install" {
			a.installOptions(c)
		} else if state == "stopped" && a.config.FirstInstall != nil && !a.canRetryDailyRuntimeStartup() && !s.staleRuntimeOwner() {
			kitui.SmallPrimaryButton(c, tok, "启动服务", func() { a.inspectOwnerRuntimeStatus(ownerInspectRetry) }).
				Disabled(s.Loading || s.Busy || s.ownerInspecting || s.RestartingStaleDaemon)
		}
		if s.Message != "" {
			kitui.Text(c, tok, s.Message, kitui.RoleMeta)
		}
		if s.Details {
			a.environmentLocations(c)
			ui.Row(c.Key("environment-detail-actions")).FillWidth().AlignItems(ui.Center).Gap(sp2).Padding(sp2, 0, 0, 0).Children(func() {
				kitui.SmallButton(c, tok, "复制诊断材料", kitui.IconCopy, func() {
					report, _ := a.environmentDiagnostic()
					c.WriteClipboard(report)
					s.Message = "脱敏诊断材料已复制"
				})
				kitui.SmallButton(c, tok, "导出诊断包", nil, a.exportEnvironmentDiagnostic).Disabled(s.Exporting || a.host.ChooseDiagnosticPath == nil)
				ui.Spacer(c)
				kitui.SmallButton(c, tok, "指定已有路径", nil, a.openEnvironmentPaths).Disabled(s.Busy || s.Loading)
			})
		}
	})
	a.environmentPathsDialog(c)
}
