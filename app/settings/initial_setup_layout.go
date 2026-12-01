package settings

import (
	"github.com/egoist/mygo/ui"
	"github.com/zwhu/memlane/internal/bootstrap"
	kitui "github.com/zwhu/memlane/kit/ui"
)

func setupHeading(tok *kitui.Tokens, c *ui.Context, text string) {
	ui.Text(c, text).Font(kitui.FontUI).FontSize(fsTitle).FontWeight(600).TextColor(tok.Text1).LineHeight(1.3)
}

func setupDescription(tok *kitui.Tokens, c *ui.Context, text string) {
	ui.Text(c, text).Font(kitui.FontUI).FontSize(fsBody).FontWeight(400).TextColor(tok.Text2).LineHeight(1.6)
}

func environmentDotState(status bootstrap.Status) string {
	switch status {
	case bootstrap.Available, bootstrap.Ready:
		return "ok"
	case bootstrap.Installing:
		return "run"
	case bootstrap.Failed:
		return "fail"
	case bootstrap.Missing, bootstrap.Incompatible, "unconfirmed":
		return "warn"
	default:
		return ""
	}
}

func environmentStatusColor(tok *kitui.Tokens, status bootstrap.Status) ui.Color {
	switch status {
	case bootstrap.Available, bootstrap.Ready:
		return tok.OK
	case bootstrap.Installing:
		return tok.Accent
	case bootstrap.Failed:
		return tok.Danger
	case bootstrap.Missing, bootstrap.Incompatible, "unconfirmed":
		return tok.Warning
	default:
		return tok.Text3
	}
}

func (a *Controller) setupStageBanner(c *ui.Context, title, subtitle string, stopFn func()) {
	tok := a.tokens()
	ui.Row(c.Key("setup-stage-banner")).FillWidth().Padding(sp4).Gap(sp4).
		Radius(radius).Background(tok.Fill1).AlignItems(ui.Center).Children(func() {
		kitui.StageBlocks(c, tok)
		ui.Column(c).Grow(1).MinWidth(0).Gap(4).Children(func() {
			ui.Text(c, title).Font(kitui.FontUI).FontSize(fsBody).FontWeight(600).TextColor(tok.Text1).LineHeight(1.4)
			if subtitle != "" {
				ui.Text(c, subtitle).Font(kitui.FontUI).FontSize(fsFootnote).FontWeight(400).TextColor(tok.Text2).LineHeight(1.45)
			}
		})
		if stopFn != nil {
			kitui.SmallButton(c, tok, "停止", nil, stopFn)
		}
	})
}

func (a *Controller) initialEnvironmentDetails(c *ui.Context) {
	tok := a.tokens()
	s := &a.environment
	if !s.Details {
		return
	}
	kitui.Dialog(c, tok, &s.Details, kitui.DialogOptions{
		Key:         "first-use-environment-details",
		Title:       "环境详情",
		Width:       kitui.DialogLarge,
		ScrollBody:  true,
		Hint:        "路径与校验结果已脱敏，不含任何密钥或聊天内容",
		CancelText:  "关闭",
		HideConfirm: true,
		ExtraFooter: func() {
			kitui.SmallButton(c, tok, "复制诊断材料", kitui.IconCopy, func() {
				report, _ := a.environmentDiagnostic()
				c.WriteClipboard(report)
				s.Message = "脱敏诊断材料已复制"
			})
			kitui.SmallButton(c, tok, "导出诊断包", nil, a.exportEnvironmentDiagnostic).Disabled(s.Exporting || a.host.ChooseDiagnosticPath == nil)
		},
		Body: func() {
			if s.Error != "" {
				ui.Text(c, s.Error).Font(kitui.FontUI).FontSize(fsFootnote).TextColor(tok.Danger).LineHeight(1.6)
			}
			if len(s.OnboardingLog) > 0 {
				a.onboardingInstallLog(c)
			}
			kitui.Group(c, tok, "已检测组件路径", "", nil, func() {
				for _, item := range s.Plan.Items {
					row := item
					status := row.Observation.Status
					desc := row.Observation.Path
					if reason := bootstrap.RedactInstallerText(row.Observation.Reason); reason != "" {
						if desc != "" {
							desc = desc + " · " + reason
						} else {
							desc = reason
						}
					}
					kitui.Row(c, tok, kitui.RowOptions{
						Key:        "details-" + row.Requirement.ID,
						Title:      dependencyDisplayName(row.Requirement) + " · " + dependencyDisplayVersion(row),
						Desc:       desc,
						DescMono:   true,
						Leading:    func() { kitui.StatusDot(c, tok, environmentDotState(status)) },
						Value:      environmentLabel(status),
						ValueColor: environmentStatusColor(tok, status),
					})
				}
			})
			if s.Manual {
				ui.Column(c).FillWidth().Gap(sp2).Margin(sp2, 0, 0, 0).Children(func() {
					ui.Text(c, "指定已有路径").Font(kitui.FontUI).FontSize(fsCaption).FontWeight(600).TextColor(tok.Text3)
					for _, field := range []struct {
						label string
						value *string
					}{
						{"Python 路径", &s.Python},
						{"uv 路径", &s.UV},
						{"Cognee 源码目录", &s.Source},
						{"固定源码归档", &s.Archive},
						{"已有模型缓存目录", &s.ModelCache},
						{"已有 Agent 插件目录", &s.Plugin},
					} {
						ui.Column(c).FillWidth().Gap(4).Children(func() {
							ui.Text(c, field.label).Font(kitui.FontUI).FontSize(fsFootnote).TextColor(tok.Text2)
							ui.TextInput(c.Key(field.label), field.value).FillWidth().Label(field.label).Disabled(s.Busy || s.Loading)
						})
					}
					ui.Row(c).FillWidth().Padding(sp2, 0, 0, 0).Children(func() {
						kitui.OutlineButton(c, tok, "检测这些路径", nil, func() { a.detectEnvironment(true) }).Disabled(s.Busy || s.Loading)
					})
				})
			}
		},
	})
}
