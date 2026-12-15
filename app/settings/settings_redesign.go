package settings

import (
	"context"
	"slices"
	"strings"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/zwhu/memlane/app/api"
	kitui "github.com/zwhu/memlane/kit/ui"
)

var appearanceModes = []string{"system", "light", "dark"}

func appearanceModeIndex(mode string) int {
	return max(0, slices.Index(appearanceModes, strings.ToLower(strings.TrimSpace(mode))))
}

func (a *Controller) globalSettingsPage(c *ui.Context) {
	tok := a.tokens()
	if alias := map[string]string{"服务与连接": "服务", "知识处理": "记忆提炼", "记忆处理": "记忆提炼", "Agent 与模型": "Agent 连接"}[a.access.SettingsSection]; alias != "" {
		a.access.SettingsSection = alias
	}
	tabs := []string{"Agent 连接", "记忆提炼", "服务", "通用"}
	selected := max(0, slices.Index(tabs, a.access.SettingsSection))
	a.access.SettingsSection = tabs[selected]
	ui.Row(c).Height(kitui.ListHeaderH).FillWidth().Shrink(0).Padding(0, kitui.Sp8).BorderWidth(0, 0, 1, 0).BorderColor(tok.Border).Justify(ui.Center).AlignItems(ui.Center).Children(func() {
		ui.Row(c).FillWidth().MaxWidth(kitui.ReaderMaxW).AlignItems(ui.Center).Children(func() {
			kitui.UnderlineTabs(c, tok, "settings-tabs", "设置分类", &selected, tabs, func() { a.access.SettingsSection = tabs[selected] })
		})
	})
	ui.Scroll(c.Key("global-settings-"+a.access.SettingsSection)).Grow(1).MinHeight(0).FillWidth().Padding(kitui.Sp6, kitui.Sp8, kitui.Sp10, kitui.Sp8).Background(tok.Bg).Children(func() {
		kitui.GroupWrap(c, func() {
			switch a.access.SettingsSection {
			case "Agent 连接":
				if a.config.ProjectControl != nil {
					if !a.windowIsHidden() && !a.windowIsInactive() && a.integrations.hasPendingAgentReceipts() {
						c.After(2 * time.Second)
					}
					a.agentConnectionSettings(c)
				} else {
					kitui.Group(c, tok, "本机编码 Agent", "", nil, func() {
						kitui.Row(c, tok, kitui.RowOptions{
							Key:   "agents-control-unavailable",
							Title: "Agent 连接暂不可用",
							Desc:  "当前运行配置未启用本地控制服务，无法检测本机编码 Agent。",
						})
					})
				}
			case "记忆提炼":
				a.generationConfiguration(c)
				kitui.Group(c, tok, "提炼策略", "", nil, func() { a.globalToolEvidenceSettings(c) })
			case "服务":
				a.ViewServiceOverview(c)
			case "通用":
				a.generalSettingsGroups(c)
				if a.host.RenderVersionUpdate != nil {
					a.host.RenderVersionUpdate(c)
				}
			}
		})
	})
}

func (a *Controller) generalSettingsGroups(c *ui.Context) {
	tok, selected := a.tokens(), appearanceModeIndex(a.AppearancePreference())
	kitui.Group(c, tok, "外观与语言", "", nil, func() {
		kitui.Row(c, tok, kitui.RowOptions{
			Key: "settings-appearance-row", Title: "外观模式", Desc: "可与侧栏右下角外观按钮实时同步切换",
			Control: func() {
				kitui.Segmented(c, tok, "settings-appearance", "外观模式", &selected, []string{"跟随系统", "浅色", "深色"}, func() {
					if a.host.Prefs != nil {
						a.host.Prefs.SetAppearance(appearanceModes[selected])
					}
				})
			},
		})
		kitui.Row(c, tok, kitui.RowOptions{Key: "settings-language-row", Title: "记忆语言", Desc: "记忆提炼与整理结果默认输出简体中文", Value: "简体中文", ValueColor: tok.Text3})
	})
	keepAlive, openAtLogin, loginError := a.KeepAliveOnQuit(), a.OpenAtLogin(), ""
	if a.host.Prefs != nil {
		loginError = a.host.Prefs.OpenAtLoginError()
	}
	prefSwitch := func(key, title, desc, label, errText string, val *bool, onToggle func(bool)) {
		kitui.Row(c, tok, kitui.RowOptions{
			Key: key + "-row", Title: title, Desc: desc, Error: errText,
			Control: func() {
				kitui.Switch(c, tok, key, val, "", func() {
					if a.host.Prefs != nil {
						onToggle(*val)
					}
				}).Label(label)
			},
		})
	}
	kitui.Group(c, tok, "桌面端运行方式", "与顶部菜单栏状态面板实时同步", nil, func() {
		prefSwitch("settings-keep-alive", "退出时保持后台运行", "关闭桌面窗口或退出界面时，本地原生记忆引擎与接入网关继续在后台运行", "退出时保持后台运行开关", "", &keepAlive, func(v bool) { a.host.Prefs.SetKeepAliveOnQuit(v) })
		prefSwitch("settings-open-at-login", "登录时静默启动", "系统登录时在后台启动 Memlane 与顶部菜单栏图标，不自动弹出主窗口", "登录时静默启动开关", loginError, &openAtLogin, func(v bool) { a.host.Prefs.ToggleOpenAtLogin(v) })
	})
}

func (a *Controller) OpenProjectManagement(projectID string) {
	if slices.ContainsFunc(a.config.Projects, func(p Project) bool { return p.ID == projectID }) {
		a.access.OpenProject = projectID
		if a.host.OpenProjectManagement != nil {
			a.host.OpenProjectManagement(projectID)
		}
	}
}
func (a *Controller) OpenProjectQueue(projectID string) {
	a.OpenProjectManagement(projectID)
	if a.access.OpenProject == projectID {
		a.access.RevealQueueProject = projectID
	}
}

func (a *Controller) projectSettingsPage(c *ui.Context) {
	tok := a.tokens()
	idx := slices.IndexFunc(a.access.Directory.Projects, func(row AccessProject) bool { return row.ID == a.access.OpenProject })
	if idx < 0 {
		ui.Scroll(c.Key("project-settings-unloaded")).Grow(1).MinHeight(0).FillWidth().Padding(kitui.Sp6, kitui.Sp8, kitui.Sp10, kitui.Sp8).Background(tok.Bg).Children(func() {
			kitui.GroupWrap(c, func() {
				kitui.Group(c, tok, "项目设置", "", nil, func() {
					kitui.Row(c, tok, kitui.RowOptions{
						Key:   "project-settings-unloaded-row",
						Title: "项目设置尚未载入",
						Desc:  "当前项目的配置信息尚未就绪，可点击右侧重新读取。",
						Control: func() {
							kitui.SmallButton(c, tok, "重新读取项目", kitui.IconRefresh, a.RefreshProjectDirectory).Disabled(a.access.Loading || a.access.Busy)
						},
					})
				})
			})
		})
		return
	}
	p := a.access.Directory.Projects[idx]
	q := a.ProjectQueue(p)
	ui.Scroll(c.Key("project-settings-"+p.ID)).Grow(1).MinHeight(0).FillWidth().TrackScroll(&q.Scroll).Padding(kitui.Sp6, kitui.Sp8, kitui.Sp10, kitui.Sp8).Background(tok.Bg).Children(func() {
		kitui.GroupWrap(c, func() {
			a.projectQueueSection(c, p)
			kitui.Group(c, tok, "项目信息", "", nil, func() {
				kitui.Row(c, tok, kitui.RowOptions{
					Key: "proj-info-name-" + p.ID, Title: "项目名称", Value: p.Name,
					Control: func() {
						kitui.SmallButton(c, tok, "编辑名称", nil, func() {
							if a.host.EditProject != nil {
								a.host.EditProject(p.ID)
							}
						})
					},
				})
				for i, path := range p.Aliases {
					if path != "" {
						pathCopy := path
						kitui.Row(c, tok, kitui.RowOptions{
							Key: "proj-info-path-" + pathCopy, Title: ternary(i == 0, "项目路径", "关联路径"), Desc: pathCopy, DescMono: true,
							Control: func() {
								kitui.SmallButton(c, tok, "复制路径", kitui.IconCopy, func() { c.WriteClipboard(pathCopy) }).Label("复制项目路径")
							},
						})
					}
				}
			})
			ready := p.PermissionsReady(a.access.Directory.Agents...)
			var permActions func()
			if !ready {
				permActions = func() {
					kitui.SmallButton(c, tok, "核对权限", kitui.IconRefresh, func() {
						a.mutateAccess(func(ctx context.Context, client *api.Client, rev int64) (AccessDirectory, error) {
							var dir AccessDirectory
							return dir, client.ControlReconcileProject(ctx, rev, p.ID, &dir)
						})
					}).Disabled(a.access.Busy)
				}
			}
			kitui.Group(c, tok, "Agent 访问权限", ternary(ready, "三档权限立即保存并核对", "权限尚未同步完成"), permActions, func() {
				if len(a.access.Directory.Agents) == 0 {
					kitui.Row(c, tok, kitui.RowOptions{Title: "尚无已连接的 Agent", Desc: "请先在全局设置中连接 Agent。"})
				}
				for _, row := range a.access.Directory.Agents {
					a.projectPermissionCard(c, p, row)
				}
				if a.access.Message != "" && a.access.Message != "设置已保存" {
					paddedMetaRow(c, tok, a.access.Message, tok.Text3)
				}
				if a.access.DirectoryError != "" {
					paddedMetaRow(c, tok, a.access.DirectoryError, tok.Danger)
				}
			})
			a.projectToolEvidenceSettings(c, p)
			if !p.IsProtected() {
				a.projectHistoryImportSection(c, p)
				a.projectRemoveSection(c, p)
			}
		})
	})
}
