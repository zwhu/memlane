package settings

import (
	"context"
	"fmt"
	"net/url"
	"time"

	"github.com/egoist/mygo/ui"
	kitui "github.com/zwhu/memlane/kit/ui"
)

const (
	toolGraphDisabledCopy      = "关闭后，新的自动工具记录不再保存。已归档记录仍可查看。"
	toolGraphUnsupportedNotice = "当前原生引擎已融合至会话蒸馏，无需单独建图"
)

type ToolGraphSettings struct {
	GlobalEnabled bool   `json:"global_enabled"`
	Override      *bool  `json:"override"`
	Effective     bool   `json:"Effective"`
	Source        string `json:"source"`
}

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

type toolGraphUIState struct {
	Open, Busy, ScopeChanged, Unsupported bool
	Project, Error                        string
	Request                               uint64
	Preview                               *ToolGraphPreview
	Job                                   *ToolGraphJob
	Next                                  time.Time
}

func (s toolGraphUIState) completedReview() bool {
	return s.Job != nil && s.Job.Status == "completed" && (s.Preview == nil || s.Preview.Sessions == 0 || s.Job.ReviewToken == s.Preview.Token)
}

func ToolGraphActive(job *ToolGraphJob) bool {
	return job != nil && (job.Status == "queued" || job.Status == "running" || job.Status == "stopping")
}

func (a *Controller) SetToolGraphDialogForTest(project string, sessions, steps int) {
	a.toolGraph = toolGraphUIState{Open: true, Project: project, Preview: &ToolGraphPreview{Sessions: sessions, Steps: steps, Token: "test-token"}}
}

var toolGraphStatusLabels = map[string]string{
	"queued": "等待开始", "running": "正在为工具记录建图", "completed": "工具记录图谱已更新",
	"cancelled": "已停止", "stopping": "正在停止", "result_unknown": "结果待核对", "failed": "工具记录转图谱失败",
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

func (a *Controller) saveToolGraphSetting(project string, enabled *bool) {
	a.mutateAccess(func(ctx context.Context, client ProjectControlClient, revision int64) (AccessDirectory, error) {
		path := ternary(project != "", "/api/projects/"+url.PathEscape(project)+"/tool-graph/settings", "/api/tool-graph/settings")
		return controlDo[AccessDirectory](ctx, client, "PUT", path, map[string]any{"expected_revision": revision, "enabled": enabled})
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
	supported := a.toolGraphSupported()
	var headerAction func()
	if supported {
		headerAction = func() { kitui.SmallButton(c, tok, "预览建图范围", nil, func() { a.PreviewToolGraph(project.ID) }) }
	}
	kitui.Group(c, tok, "工具记录与图谱", "", headerAction, func() {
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
		if !supported {
			kitui.Row(c, tok, kitui.RowOptions{Key: "project-tool-graph-unsupported-" + project.ID, Title: "历史工具轨迹手动建图", Desc: toolGraphUnsupportedNotice})
		}
	})
}

func (a *Controller) markToolGraphUnsupported() {
	unsupported := false
	a.toolGraph.Unsupported, a.toolGraph.Preview, a.toolGraph.Job, a.toolGraph.Error = true, &ToolGraphPreview{Supported: &unsupported}, nil, ""
}

func (a *Controller) PreviewToolGraph(project string) {
	client, ok := a.accessClient()
	if !ok || !a.canDispatch() {
		return
	}
	req := a.toolGraph.Request + 1
	a.toolGraph = toolGraphUIState{Open: true, Busy: true, Project: project, Request: req}
	a.goTimeout(45*time.Second, func(ctx context.Context) func() {
		preview, err := controlDo[ToolGraphPreview](ctx, client, "GET", "/api/projects/"+url.PathEscape(project)+"/tool-graph/preview", nil)
		return func() {
			if a.toolGraph.Request != req || a.toolGraph.Project != project {
				return
			}
			a.toolGraph.Busy = false
			if err != nil {
				if IsUnsupportedCapabilityError(err) {
					a.markToolGraphUnsupported()
				} else {
					a.toolGraph.Error = err.Error()
				}
				return
			}
			a.toolGraph.Unsupported, a.toolGraph.Preview, a.toolGraph.Job = !preview.IsSupported(), &preview, preview.Job
		}
	})
}

func (a *Controller) toolGraphAction(action string) {
	s := &a.toolGraph
	client, ok := a.accessClient()
	if !ok || s.Busy || !a.canDispatch() {
		return
	}
	project, req, method, path := s.Project, s.Request, "GET", "/api/projects/"+url.PathEscape(s.Project)+"/tool-graph"
	var body any
	if action == "start" {
		if s.Unsupported || s.Preview == nil || !s.Preview.IsSupported() || s.Preview.Sessions == 0 || s.completedReview() ||
			ToolGraphActive(s.Job) || (s.Job != nil && s.Job.Status == "result_unknown" && !s.Preview.IndependentScope) {
			return
		}
		method, body = "POST", map[string]any{"operation_id": integrationOperation(), "review_token": s.Preview.Token}
		s.Preview.IndependentScope = false
	} else {
		if s.Job == nil {
			return
		}
		path = path + "/" + url.PathEscape(s.Job.Operation)
		if action == "cancel" {
			method = "DELETE"
		}
	}
	op := ""
	if m, ok := body.(map[string]any); ok {
		op, _ = m["operation_id"].(string)
	}
	s.Busy, s.Error = true, ""
	a.goTimeout(45*time.Second, func(ctx context.Context) func() {
		job, err := controlDo[ToolGraphJob](ctx, client, method, path, body)
		return func() {
			if a.toolGraph.Request != req || a.toolGraph.Project != project {
				return
			}
			a.toolGraph.Busy, a.toolGraph.Next = false, time.Now().Add(3*time.Second)
			if err != nil {
				if IsUnsupportedCapabilityError(err) {
					a.markToolGraphUnsupported()
					return
				}
				a.toolGraph.Error = err.Error()
				if rejected, ok := isClientRejection(err); method == "POST" && ok {
					a.toolGraph.Job = nil
					if rejected.Code == "tool_graph_scope_changed" {
						a.toolGraph.Preview, a.toolGraph.ScopeChanged = nil, true
					}
				} else if method != "GET" {
					a.toolGraph.Job = &ToolGraphJob{Operation: op, Status: "result_unknown"}
				}
				return
			}
			a.toolGraph.Job = &job
			if job.Status == "completed" {
				a.toolGraph.Preview = nil
				if cur, ok := a.currentProject(); ok && cur.ID == project && a.host.RefreshGraph != nil {
					a.host.RefreshGraph()
				}
			}
		}
	})
}

func (a *Controller) toolGraphDialog(c *ui.Context) {
	tok, s := a.tokens(), &a.toolGraph
	if !s.Open {
		return
	}
	if ToolGraphActive(s.Job) && !s.Busy && time.Now().After(s.Next) {
		a.toolGraphAction("review")
	}
	active := ToolGraphActive(s.Job)
	unsupported := s.Unsupported || (s.Preview != nil && !s.Preview.IsSupported())
	completed := s.completedReview()
	hint := ""
	if !unsupported && !active && !completed && !s.ScopeChanged && s.Preview != nil && s.Preview.Sessions > 0 {
		hint = "开始建图会调用当前模型，消耗较多 LLM Token、成本较高。"
	}
	kitui.Dialog(c, tok, &s.Open, kitui.DialogOptions{
		Key: "tool-graph-modal", Title: "工具记录建图", Label: "工具记录建图预览", Width: kitui.DialogSmall,
		CancelText: ternary(s.Job != nil, "关闭", "取消"), ConfirmText: "开始建图", HideConfirm: unsupported || active || completed || s.ScopeChanged,
		ConfirmDisabled: s.Busy || unsupported || s.Preview == nil || s.Preview.Sessions == 0,
		Hint:            hint, OnCancel: func() { s.Open = false }, OnConfirm: func() { a.toolGraphAction("start") },
		ExtraFooter: func() {
			if completed || s.ScopeChanged {
				kitui.OutlineButton(c, tok, "重新预览", nil, func() { a.PreviewToolGraph(s.Project) }).Disabled(s.Busy)
			}
			if active {
				kitui.DangerOutlineButton(c, tok, "停止本次建图", false, func() { a.toolGraphAction("cancel") }).Disabled(s.Busy)
			}
		},
		Body: func() {
			if unsupported {
				kitui.Text(c, tok, toolGraphUnsupportedNotice, kitui.RoleBody).TextColor(tok.Text2).LineHeight(1.5)
				return
			}
			if completed {
				kitui.Text(c, tok, firstNonEmptyText(toolGraphStatusLabels[s.Job.Status], "已完成"), kitui.RoleHeading).FontSize(fsBody)
				if s.Job.Sessions > 0 {
					kitui.Text(c, tok, fmt.Sprintf("本次已处理：%d 个会话 · %d 条工具记录", s.Job.Sessions, s.Job.Steps), kitui.RoleBody)
				}
				return
			}
			kitui.Text(c, tok, "采集到的工具记录会自动保存在「原始记录」中。需要在图谱中查看工具、文件等关系时，可以手动建图。", kitui.RoleBody).TextColor(tok.Text2).LineHeight(1.5)
			if s.Preview != nil {
				ui.Column(c).FillWidth().Padding(sp3).Gap(sp1).Background(tok.Fill1).Radius(radius).Children(func() {
					kitui.Text(c, tok, fmt.Sprintf("可建图：%d 个会话 · %d 条工具记录", s.Preview.Sessions, s.Preview.Steps), kitui.RoleBody).FontSize(fsBody).FontWeight(500).TextColor(tok.Text1)
					kitui.Text(c, tok, "仅统计本地记忆引擎中仍可用且尚未建图的工具记录。", kitui.RoleMeta)
				})
				if s.Preview.Sessions == 0 {
					kitui.Text(c, tok, "当前没有可建图的工具记录。", kitui.RoleMeta)
				}
			}
			if s.Job != nil && s.Job.Status != "completed" {
				kitui.Text(c, tok, firstNonEmptyText(toolGraphStatusLabels[s.Job.Status], s.Job.Status), kitui.RoleHeading).FontSize(fsBody)
			} else if s.Busy {
				kitui.SkeletonRow(c, tok, 1, false, false)
				kitui.Text(c, tok, "正在读取可建图的工具记录…", kitui.RoleMeta)
			}
			if s.Error != "" {
				kitui.Text(c, tok, s.Error, kitui.RoleMeta).TextColor(tok.Danger).LineHeight(1.5)
			}
		},
	})
}
