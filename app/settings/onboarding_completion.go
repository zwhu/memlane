package settings

import (
	"fmt"

	"github.com/egoist/mygo/ui"
	kitui "github.com/zwhu/memlane/kit/ui"
)

func (a *Controller) onboardingDoneContent(c *ui.Context, primary string, disabled bool, run func()) {
	tok := a.tokens()
	if a.onboarding.doneAt.IsZero() {
		a.onboarding.doneAt = c.Now()
	}
	onboardingCompletionMark(tok, c, a.onboarding.doneAt)
	ui.Column(c).AlignItems(ui.Center).Gap(8).Children(func() {
		setupHeading(tok, c, "记忆提炼已启用")
		setupDescription(tok, c, "本地记忆服务正在运行。关闭窗口后它会在菜单栏继续工作。")
	})
	rows := a.onboardingConnectionRows()
	var verified, pending int
	for _, row := range rows {
		label, _ := a.onboardingConnectionStatus(row)
		switch label {
		case "已生效":
			verified++
		case "待新会话":
			pending++
		}
	}
	connectionSummary := "暂未接入"
	connectionDot := ""
	if len(rows) > 0 {
		connectionSummary = fmt.Sprintf("%d 个已生效 · %d 个待新会话", verified, pending)
		if left := len(rows) - verified - pending; left > 0 {
			connectionSummary += fmt.Sprintf(" · %d 个未接入", left)
		}
		if pending > 0 {
			connectionDot = "run"
		} else if verified > 0 {
			connectionDot = "ok"
		}
	}
	kitui.Group(c, tok, "", "", nil, func() {
		kitui.Row(c, tok, kitui.RowOptions{Title: "本地记忆服务", Desc: "记忆引擎与接入网关 · 仅本机访问",
			Leading: func() { kitui.StatusDot(c, tok, "ok") }, Value: "运行中", ValueColor: tok.OK})
		kitui.Row(c, tok, kitui.RowOptions{Title: "Agent 接入", Desc: connectionSummary, Leading: func() { kitui.StatusDot(c, tok, connectionDot) },
			Control: func() {
				ui.Row(c).Gap(4).Children(func() {
					for _, row := range rows {
						icon := ui.Image(c, agentOriginalIcon(row.Kind)).Size(18, 18).Fit(ui.Contain).Label(connectionName(row.Kind))
						label, _ := a.onboardingConnectionStatus(row)
						if label != "已生效" && label != "待新会话" {
							icon.Opacity(0.35)
						}
					}
				})
			}})
		kitui.Row(c, tok, kitui.RowOptions{Title: "记忆提炼", Desc: a.onboarding.method, Leading: func() { kitui.StatusDot(c, tok, "ok") }})
	})
	a.ViewFirstMemoryGuide(c)
	onboardingPrimary(tok, c, primary, disabled, run).Height(36).Padding(0, sp5).Margin(sp4, 0, 0, 0)
}
