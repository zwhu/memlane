package settings

import (
	"context"

	"github.com/egoist/mygo/ui"
	"github.com/zwhu/memlane/app/api"
	kitui "github.com/zwhu/memlane/kit/ui"
)

const toolEvidenceDisabledCopy = "关闭后，新的自动工具轨迹不再保存。已归档轨迹仍可查看。"

type ToolEvidenceSettings struct {
	GlobalEnabled bool   `json:"global_enabled"`
	Override      *bool  `json:"override"`
	Effective     bool   `json:"effective"`
	Source        string `json:"source"`
	ChangedAt     string `json:"changed_at,omitempty"`
}

func IsUnsupportedCapabilityError(err error) bool {
	return IsControlErrorCode(err, 501, "unsupported_capability")
}

func (a *Controller) saveToolEvidenceSetting(project string, enabled *bool) {
	a.mutateAccess(func(ctx context.Context, client *api.Client, rev int64) (AccessDirectory, error) {
		var dir AccessDirectory
		return dir, client.ControlSetToolEvidenceSetting(ctx, rev, project, enabled, &dir)
	})
}

func (a *Controller) globalToolEvidenceSettings(c *ui.Context) {
	tok, enabled := a.tokens(), a.access.Directory.ToolEvidence.GlobalEnabled
	desc := ternary(a.access.Loaded, ternary(enabled, "开启后，仅保存可参与提炼的工具轨迹。提炼会消耗较多 LLM Token。项目可单独设置。", toolEvidenceDisabledCopy), "正在读取工具轨迹的提炼设置。")
	if msg := a.access.Message; msg != "" {
		desc = ternary(msg == "设置已保存", "已保存；关闭后会立即停止未提炼工具轨迹参与提炼，开启仅适用于以后接收的新轨迹。", msg)
	}
	kitui.Row(c, tok, kitui.RowOptions{
		Key: "settings-global-tool-evidence", Title: "工具轨迹参与会话提炼", Desc: desc, Error: a.access.DirectoryError,
		Control: func() {
			if !a.access.Loaded {
				kitui.SmallButton(c, tok, "重新读取", kitui.IconRefresh, a.RefreshProjectDirectory)
				return
			}
			kitui.Switch(c, tok, "global-tool-evidence", &enabled, "", func() {
				if a.access.Loaded && !a.access.Busy {
					a.saveToolEvidenceSetting("", &enabled)
				}
			}).Label("工具轨迹参与会话提炼").Disabled(a.access.Busy)
		},
	})
}

func (a *Controller) projectToolEvidenceSettings(c *ui.Context, project AccessProject) {
	tok, selected := a.tokens(), 0
	if project.ToolEvidence.Override != nil {
		selected = ternary(*project.ToolEvidence.Override, 1, 2)
	}
	kitui.Group(c, tok, "工具轨迹提炼", "", nil, func() {
		kitui.Row(c, tok, kitui.RowOptions{
			Key: "project-tool-evidence-row-" + project.ID, Title: "工具轨迹参与会话提炼",
			Desc: ternary(project.ToolEvidence.Effective, "开启后，仅保存可参与提炼的工具轨迹。提炼会消耗较多 LLM Token。", toolEvidenceDisabledCopy),
			Control: func() {
				kitui.Segmented(c, tok, "project-tool-evidence-"+project.ID, "工具轨迹参与会话提炼", &selected, []string{"跟随全局", "开启", "关闭"}, func() {
					if a.access.Busy {
						return
					}
					var val *bool
					if selected != 0 {
						enabled := selected == 1
						val = &enabled
					}
					a.saveToolEvidenceSetting(project.ID, val)
				})
			},
		})
	})
}
