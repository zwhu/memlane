package settings

import (
	"context"
	"errors"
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

func toolGraphStatus(job *ToolGraphJob) string {
	if job == nil {
		return ""
	}
	return firstNonEmptyText(map[string]string{
		"queued": "等待开始", "running": "正在为工具记录建图", "completed": "工具记录图谱已更新",
		"cancelled": "已停止", "stopping": "正在停止", "result_unknown": "结果待核对", "failed": "工具记录转图谱失败",
	}[job.Status], "状态待核对")
}

func (a *Controller) toolGraphTokens() *kitui.Tokens {
	tok := *a.tokens()
	tok.Text3 = tok.Text2
	return &tok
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
	if a.isSetupOnlyRuntime() {
		return
	}
	a.mutateAccess(func(ctx context.Context, client ProjectControlClient, revision int64) (AccessDirectory, error) {
		path := "/v1/tool-graph/settings"
		if project != "" {
			path = "/v1/projects/" + url.PathEscape(project) + "/tool-graph/settings"
		}
		var result AccessDirectory
		return result, client.request(ctx, "PUT", path, map[string]any{"expected_revision": revision, "enabled": enabled}, &result)
	})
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
			desc = "开启后，仅保存可参与提炼的工具记录。提炼会消耗较多 LLM Token。项目可单独设置。"
		} else {
			desc = toolGraphDisabledCopy
		}
	}
	if msg := a.access.Message; msg != "" {
		if msg == "设置已保存；生效状态以官方核对结果为准" {
			msg = "已保存；关闭后会立即停止未提炼工具记录参与提炼，开启仅适用于以后接收的新记录。"
		}
		desc = msg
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
	tok := a.toolGraphTokens()
	if a.isSetupOnlyRuntime() {
		kitui.Group(c, tok, "工具记录与图谱", "", nil, func() {
			kitui.Row(c, tok, kitui.RowOptions{
				Key: "project-tool-graph-setup-" + project.ID, Title: "待配置记忆提炼",
				Desc:    "启用记忆提炼后可选择让工具消息作为会话证据，缓存中的工具记录也可手动建图",
				Control: func() { kitui.SmallButton(c, tok, "前往配置记忆提炼", nil, a.openSettingsFromDeferredBanner) },
			})
		})
		return
	}
	selected := 0
	if project.ToolGraph.Override != nil {
		if *project.ToolGraph.Override {
			selected = 1
		} else {
			selected = 2
		}
	}
	desc := toolGraphDisabledCopy
	if project.ToolGraph.Effective {
		desc = "开启后，仅保存可参与提炼的工具记录。提炼会消耗较多 LLM Token。"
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
	if a.isSetupOnlyRuntime() || !ok || !a.canDispatch() {
		return
	}
	a.toolGraph.Request++
	req := a.toolGraph.Request
	a.toolGraph = toolGraphUIState{Open: true, Busy: true, Project: project, Request: req}
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
		defer cancel()
		var preview ToolGraphPreview
		err := client.request(ctx, "GET", "/v1/projects/"+url.PathEscape(project)+"/tool-graph/preview", nil, &preview)
		a.dispatch(func() {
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
		})
	}()
}

func (a *Controller) toolGraphAction(action string) {
	s := &a.toolGraph
	client, ok := a.accessClient()
	if a.isSetupOnlyRuntime() || !ok || s.Busy || !a.canDispatch() {
		return
	}
	project, req, method, path, op := s.Project, s.Request, "GET", "/v1/projects/"+url.PathEscape(s.Project)+"/tool-graph", ""
	var body any
	if action == "start" {
		if s.Unsupported || s.Preview == nil || !s.Preview.IsSupported() || s.Preview.Sessions == 0 || s.completedReview() ||
			ToolGraphActive(s.Job) || (s.Job != nil && s.Job.Status == "result_unknown" && !s.Preview.IndependentScope) {
			return
		}
		op, method = integrationOperation(), "POST"
		body, s.Preview.IndependentScope = map[string]any{"operation_id": op, "review_token": s.Preview.Token}, false
	} else {
		if s.Job == nil {
			return
		}
		op = s.Job.Operation
		path += "/" + url.PathEscape(op)
		if action == "cancel" {
			method = "DELETE"
		}
	}
	s.Busy, s.Error = true, ""
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
		defer cancel()
		var job ToolGraphJob
		err := client.request(ctx, method, path, body, &job)
		a.dispatch(func() {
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
				var rejected *ControlResponseError
				if method == "POST" && errors.As(err, &rejected) && rejected.Status >= 400 && rejected.Status < 500 {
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
		})
	}()
}

func (a *Controller) toolGraphDialog(c *ui.Context) {
	tok, s := a.toolGraphTokens(), &a.toolGraph
	if !s.Open || a.isSetupOnlyRuntime() {
		return
	}
	if ToolGraphActive(s.Job) && !s.Busy && time.Now().After(s.Next) {
		a.toolGraphAction("review")
	}
	closeLabel := "取消"
	if s.Job != nil {
		closeLabel = "关闭"
	}
	unknown := s.Job != nil && s.Job.Status == "result_unknown"
	inProgress := ToolGraphActive(s.Job) || unknown
	unsupported := s.Unsupported || (s.Preview != nil && !s.Preview.IsSupported())
	blocked := ToolGraphActive(s.Job) || (unknown && (s.Preview == nil || !s.Preview.IndependentScope))
	completed := s.completedReview()
	hint := ""
	if !unsupported && !blocked && !completed && !s.ScopeChanged && s.Preview != nil && s.Preview.Sessions > 0 {
		hint = "开始建图会调用当前模型，消耗较多 LLM Token、成本较高。"
	}
	kitui.Dialog(c, tok, &s.Open, kitui.DialogOptions{
		Key: "tool-graph-modal", Title: "工具记录建图", Label: "工具记录建图预览", Width: kitui.DialogSmall,
		CancelText: closeLabel, ConfirmText: "开始建图", HideConfirm: unsupported || blocked || completed || s.ScopeChanged,
		ConfirmDisabled: s.Busy || unsupported || s.Preview == nil || s.Preview.Sessions == 0,
		Hint:            hint, OnCancel: func() { s.Open = false }, OnConfirm: func() { a.toolGraphAction("start") },
		ExtraFooter: func() {
			if completed || unknown || s.ScopeChanged {
				kitui.OutlineButton(c, tok, "重新预览", nil, func() { a.PreviewToolGraph(s.Project) }).Disabled(s.Busy)
			}
			if inProgress {
				kitui.OutlineButton(c, tok, "核对进度", nil, func() { a.toolGraphAction("review") }).Disabled(s.Busy)
				kitui.DangerOutlineButton(c, tok, "停止本次建图", false, func() { a.toolGraphAction("cancel") }).Disabled(s.Busy)
			}
		},
		Body: func() {
			if unsupported {
				kitui.Text(c, tok, toolGraphUnsupportedNotice, kitui.RoleBody).TextColor(tok.Text2).LineHeight(1.5)
				return
			}
			if completed {
				kitui.Text(c, tok, toolGraphStatus(s.Job), kitui.RoleHeading).FontSize(fsBody)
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
				kitui.Text(c, tok, toolGraphStatus(s.Job), kitui.RoleHeading).FontSize(fsBody)
			} else if s.Busy {
				kitui.SkeletonRow(c, tok, 1, false, false)
				kitui.Text(c, tok, "正在核对可建图的工具记录…", kitui.RoleMeta)
			}
			if s.Error != "" {
				kitui.Text(c, tok, s.Error, kitui.RoleMeta).TextColor(tok.Danger).LineHeight(1.5)
			}
		},
	})
}
