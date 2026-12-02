package settings

import (
	"context"
	"net/url"

	"github.com/egoist/mygo/ui"
	kitui "github.com/zwhu/memlane/kit/ui"
)

type ToolGraphSettings struct {
	GlobalEnabled bool   `json:"global_enabled"`
	Override      *bool  `json:"override"`
	Effective     bool   `json:"Effective"`
	Source        string `json:"source"`
}

func (c ProjectControlClient) configureToolGraph(ctx context.Context, revision int64, project string, enabled *bool) (AccessDirectory, error) {
	path := "/v1/tool-graph/settings"
	if project != "" {
		path = "/v1/projects/" + url.PathEscape(project) + "/tool-graph/settings"
	}
	var result AccessDirectory
	err := c.request(ctx, "PUT", path, map[string]any{"expected_revision": revision, "enabled": enabled}, &result)
	return result, err
}

func (a *Controller) saveToolGraphSetting(project string, enabled *bool) {
	if a.isSetupOnlyRuntime() {
		return
	}
	a.mutateAccess(func(ctx context.Context, client ProjectControlClient, revision int64) (AccessDirectory, error) {
		return client.configureToolGraph(ctx, revision, project, enabled)
	})
}

func (a *Controller) toolGraphTokens() *kitui.Tokens {
	tok := *a.tokens()
	// Cost and delivery policy carry information users need to make a choice.
	tok.Text3 = tok.Text2
	return &tok
}

func (a *Controller) globalToolGraphSettings(c *ui.Context) {
	tok := a.toolGraphTokens()
	if a.isSetupOnlyRuntime() {
		return
	}
	enabled := a.access.Directory.ToolGraph.GlobalEnabled
	desc := "正在读取工具消息的提炼设置。"
	if a.access.Loaded {
		if enabled {
			desc = "当前开启，新收到的工具记录会参与会话提炼（消耗较多 LLM Token、成本较高）。项目可单独设置。"
		} else {
			desc = "当前关闭，工具记录仅本地归档，未提炼的工具记录不会再送入会话提炼。项目可单独设置。"
		}
	}
	if a.access.Message != "" {
		message := a.access.Message
		if message == "设置已保存；生效状态以官方核对结果为准" {
			message = "已保存；关闭后会立即停止未提炼工具记录参与提炼，开启仅适用于以后接收的新记录。"
		}
		desc = message
	}
	kitui.Row(c, tok, kitui.RowOptions{
		Key:   "settings-global-tool-graph",
		Title: "工具消息参与会话提炼",
		Desc:  desc,
		Error: a.access.DirectoryError,
		Control: func() {
			if !a.access.Loaded {
				kitui.SmallButton(c, tok, "重新读取", kitui.IconRefresh, a.RefreshProjectDirectory)
				return
			}
			kitui.Switch(c, tok, "global-tool-graph", &enabled, "", func() {
				if !a.access.Loaded || a.access.Busy {
					return
				}
				a.saveToolGraphSetting("", &enabled)
			}).Label("工具消息参与会话提炼").Disabled(a.access.Busy)
		},
	})
}

func (a *Controller) toolGraphSupported() bool {
	if client, ok := a.accessClient(); ok {
		if caps, ok := client.CachedCapabilities(); ok && caps.EngineReady {
			if caps.ToolGraphSupported() {
				a.toolGraph.Unsupported = false
				return true
			}
			return false
		}
	}
	return !a.toolGraph.Unsupported
}

func (a *Controller) codeSearchSupported() bool {
	if client, ok := a.accessClient(); ok {
		if caps, ok := client.CachedCapabilities(); ok {
			return caps.CodeSearchSupported()
		}
	}
	return true
}

func (a *Controller) projectToolGraphSettings(c *ui.Context, project AccessProject) {
	tok := a.toolGraphTokens()
	if a.isSetupOnlyRuntime() {
		kitui.Group(c, tok, "工具记录与图谱", "", nil, func() {
			kitui.Row(c, tok, kitui.RowOptions{
				Key:     "project-tool-graph-setup-" + project.ID,
				Title:   "待配置记忆提炼",
				Desc:    "启用记忆提炼后可选择让工具消息作为会话证据，缓存中的工具记录也可手动建图",
				Control: func() { kitui.SmallButton(c, tok, "前往配置记忆提炼", nil, a.openSettingsFromDeferredBanner) },
			})
		})
		return
	}
	selected := 0
	if project.ToolGraph.Override != nil {
		selected = 2
		if *project.ToolGraph.Override {
			selected = 1
		}
	}
	desc := "当前关闭 · 工具记录仅本地归档，未提炼记录不再送入会话提炼；开启会消耗较多 LLM Token、成本较高。"
	if project.ToolGraph.Effective {
		desc = "当前开启 · 提炼工具记忆会消耗较多 LLM Token、成本较高；关闭后仅本地归档，未提炼记录不再送入提炼。"
	}
	supported := a.toolGraphSupported()
	var headerAction func()
	if supported {
		headerAction = func() {
			kitui.SmallButton(c, tok, "预览建图范围", nil, func() { a.PreviewToolGraph(project.ID) })
		}
	}
	kitui.Group(c, tok, "工具记录与图谱", "", headerAction, func() {
		kitui.Row(c, tok, kitui.RowOptions{
			Key:   "project-tool-graph-row-" + project.ID,
			Title: "工具消息参与会话提炼",
			Desc:  desc,
			Control: func() {
				kitui.Segmented(c, tok, "project-tool-graph-"+project.ID, "工具消息参与会话提炼", &selected, []string{"跟随全局", "开启", "关闭"}, func() {
					if a.access.Busy {
						return
					}
					var value *bool
					if selected != 0 {
						enabled := selected == 1
						value = &enabled
					}
					a.saveToolGraphSetting(project.ID, value)
				})
			},
		})
		if !supported {
			kitui.Row(c, tok, kitui.RowOptions{
				Key:   "project-tool-graph-unsupported-" + project.ID,
				Title: "历史工具轨迹手动建图",
				Desc:  toolGraphUnsupportedNotice,
			})
		}
	})
}
