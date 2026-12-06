package settings

import (
	"context"

	"github.com/egoist/mygo/ui"
	"github.com/zwhu/memlane/app/api"
	kitui "github.com/zwhu/memlane/kit/ui"
)

const toolGraphDisabledCopy = "关闭后，新的自动工具记录不再保存。已归档记录仍可查看。"

type ToolGraphSettings struct {
	GlobalEnabled bool   `json:"global_enabled"`
	Override      *bool  `json:"override"`
	Effective     bool   `json:"Effective"`
	Source        string `json:"source"`
}

// ToolGraphJob and ToolGraphPreview are retained for wire-parity contract tests.
type ToolGraphJob struct {
	Operation   string `json:"operation_id"`
	Status      string `json:"status"`
	ReviewToken string `json:"review_token"`
	Sessions    int    `json:"session_count"`
	Steps       int    `json:"tool_steps"`
}

type ToolGraphPreview struct {
	Supported        *bool         `json:"supported,omitempty"`
	Sessions         int           `json:"session_count"`
	Steps            int           `json:"tool_steps"`
	Token            string        `json:"review_token"`
	Job              *ToolGraphJob `json:"job"`
	IndependentScope bool          `json:"independent_scope"`
}

func (p *ToolGraphPreview) IsSupported() bool { return p == nil || p.Supported == nil || *p.Supported }

func (a *Controller) saveToolGraphSetting(project string, enabled *bool) {
	a.mutateAccess(func(ctx context.Context, client *api.Client, revision int64) (AccessDirectory, error) {
		var dir AccessDirectory
		return dir, client.ControlSetToolGraphSetting(ctx, revision, project, enabled, &dir)
	})
}

func (a *Controller) globalToolGraphSettings(c *ui.Context) {
	tok, enabled := a.tokens(), a.access.Directory.ToolGraph.GlobalEnabled
	desc := "正在读取工具消息的提炼设置。"
	if a.access.Loaded {
		desc = ternary(enabled, "开启后，仅保存可参与提炼的工具记录。提炼会消耗较多 LLM Token。项目可单独设置。", toolGraphDisabledCopy)
	}
	if msg := a.access.Message; msg != "" {
		desc = ternary(msg == "设置已保存；生效状态以官方核对结果为准", "已保存；关闭后会立即停止未提炼工具记录参与提炼，开启仅适用于以后接收的新记录。", msg)
	}
	kitui.Row(c, tok, kitui.RowOptions{
		Key: "settings-global-tool-graph", Title: "工具消息参与会话提炼", Desc: desc, Error: a.access.DirectoryError,
		Control: func() {
			if !a.access.Loaded {
				kitui.SmallButton(c, tok, "重新读取", kitui.IconRefresh, a.RefreshProjectDirectory)
				return
			}
			kitui.Switch(c, tok, "global-tool-graph", &enabled, "", func() {
				if a.access.Loaded && !a.access.Busy {
					a.saveToolGraphSetting("", &enabled)
				}
			}).Label("工具消息参与会话提炼").Disabled(a.access.Busy)
		},
	})
}

func (a *Controller) projectToolGraphSettings(c *ui.Context, project AccessProject) {
	tok := a.tokens()
	selected := 0
	if project.ToolGraph.Override != nil {
		selected = ternary(*project.ToolGraph.Override, 1, 2)
	}
	desc := ternary(project.ToolGraph.Effective, "开启后，仅保存可参与提炼的工具记录。提炼会消耗较多 LLM Token。", toolGraphDisabledCopy)
	kitui.Group(c, tok, "工具记录与图谱", "", nil, func() {
		kitui.Row(c, tok, kitui.RowOptions{
			Key: "project-tool-graph-row-" + project.ID, Title: "工具消息参与会话提炼", Desc: desc,
			Control: func() {
				kitui.Segmented(c, tok, "project-tool-graph-"+project.ID, "工具消息参与会话提炼", &selected, []string{"跟随全局", "开启", "关闭"}, func() {
					if a.access.Busy {
						return
					}
					var val *bool
					if selected != 0 {
						enabled := selected == 1
						val = &enabled
					}
					a.saveToolGraphSetting(project.ID, val)
				})
			},
		})
	})
}
