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

type ToolGraphJob struct {
	Operation string `json:"operation_id"`
	Status    string `json:"status"`
}

type ToolGraphPreview struct {
	Sessions int           `json:"session_count"`
	Steps    int           `json:"tool_steps"`
	Token    string        `json:"review_token"`
	Job      *ToolGraphJob `json:"job"`
}

type toolGraphUIState struct {
	Open, Busy     bool
	Project, Error string
	Request        uint64
	Preview        *ToolGraphPreview
	Job            *ToolGraphJob
	Next           time.Time
}

func ToolGraphActive(job *ToolGraphJob) bool {
	return job != nil && (job.Status == "queued" || job.Status == "running" || job.Status == "stopping")
}

// SetToolGraphDialogForTest opens the tool-message graph confirmation dialog
// with synthetic preview counts for headless visual regression capture.
func (a *Controller) SetToolGraphDialogForTest(project string, sessions, steps int) {
	a.toolGraph = toolGraphUIState{
		Open: true, Project: project,
		Preview: &ToolGraphPreview{Sessions: sessions, Steps: steps, Token: "test-token"},
	}
}

func toolGraphStatus(job *ToolGraphJob) string {
	if job == nil {
		return ""
	}
	labels := map[string]string{"queued": "等待开始", "running": "正在将工具调用消息转为图谱", "completed": "工具调用消息图谱已更新", "cancelled": "已停止", "stopping": "正在停止", "result_unknown": "结果待核对"}
	if label := labels[job.Status]; label != "" {
		return label
	}
	return "状态待核对"
}

func (a *Controller) PreviewToolGraph(project string) {
	if a.isSetupOnlyRuntime() {
		return
	}
	client, ok := a.accessClient()
	if !ok || !a.canDispatch() {
		return
	}
	a.toolGraph.Request++
	request := a.toolGraph.Request
	a.toolGraph = toolGraphUIState{Open: true, Busy: true, Project: project, Request: request}
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
		defer cancel()
		var preview ToolGraphPreview
		err := client.request(ctx, "GET", "/v1/projects/"+url.PathEscape(project)+"/tool-graph/preview", nil, &preview)
		a.dispatch(func() {
			if a.toolGraph.Request != request || a.toolGraph.Project != project {
				return
			}
			a.toolGraph.Busy = false
			if err != nil {
				a.toolGraph.Error = err.Error()
				return
			}
			a.toolGraph.Preview, a.toolGraph.Job = &preview, preview.Job
		})
	}()
}

func (a *Controller) toolGraphAction(action string) {
	if a.isSetupOnlyRuntime() {
		return
	}
	s := &a.toolGraph
	client, ok := a.accessClient()
	if !ok || s.Busy || !a.canDispatch() {
		return
	}
	project, request := s.Project, s.Request
	method, path := "GET", "/v1/projects/"+url.PathEscape(project)+"/tool-graph"
	var body any
	operation := ""
	if action == "start" {
		if s.Preview == nil || s.Preview.Sessions == 0 {
			return
		}
		operation = backlogOperation()
		method = "POST"
		body = map[string]any{"operation_id": operation, "review_token": s.Preview.Token}
	} else {
		if s.Job == nil {
			return
		}
		operation = s.Job.Operation
		path += "/" + url.PathEscape(operation)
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
			if a.toolGraph.Request != request || a.toolGraph.Project != project {
				return
			}
			a.toolGraph.Busy = false
			a.toolGraph.Next = time.Now().Add(3 * time.Second)
			if err != nil {
				a.toolGraph.Error = err.Error()
				var rejected *ControlResponseError
				if method == "POST" && errors.As(err, &rejected) && rejected.Status >= 400 && rejected.Status < 500 {
					a.toolGraph.Job = nil
				} else if method != "GET" {
					a.toolGraph.Job = &ToolGraphJob{Operation: operation, Status: "result_unknown"}
				}
				return
			}
			a.toolGraph.Job = &job
			if job.Status == "completed" {
				if current, ok := a.currentProject(); ok && current.ID == project {
					if a.host.RefreshGraph != nil {
						a.host.RefreshGraph()
					}
				}
			}
		})
	}()
}

func (a *Controller) toolGraphDialog(c *ui.Context) {
	tok := a.tokens()
	s := &a.toolGraph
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
	inProgress := s.Job != nil && (ToolGraphActive(s.Job) || s.Job.Status == "result_unknown")
	kitui.Dialog(c, tok, &s.Open, kitui.DialogOptions{
		Key:             "tool-graph-modal",
		Title:           "工具调用消息转图谱",
		Label:           "工具调用消息转图谱确认",
		Width:           kitui.DialogSmall,
		CancelText:      closeLabel,
		ConfirmText:     "仍然转换",
		HideConfirm:     inProgress,
		ConfirmDisabled: s.Busy || s.Preview == nil || s.Preview.Sessions == 0,
		Hint:            "会调用当前模型并消耗大量 Token。",
		OnCancel:        func() { s.Open = false },
		OnConfirm:       func() { a.toolGraphAction("start") },
		ExtraFooter: func() {
			if !inProgress {
				return
			}
			kitui.OutlineButton(c, tok, "核对进度", nil, func() { a.toolGraphAction("review") }).Disabled(s.Busy)
			kitui.DangerOutlineButton(c, tok, "停止本次转换", false, func() { a.toolGraphAction("cancel") }).Disabled(s.Busy)
		},
		Body: func() {
			kitui.Text(c, tok, "将 Agent 会话中的工具调用消息（tool_message，如文件读取、终端输出等）额外提炼成实体关系图谱。普通对话记忆已自动建图，不受此项影响。", kitui.RoleBody).TextColor(tok.Text2).LineHeight(1.5)
			ui.Column(c.Key("tool-graph-cost-warning")).FillWidth().Padding(sp3).Gap(sp1).
				Background(tok.Warning.Alpha(0.10)).Border(1, tok.Warning.Alpha(0.32)).Radius(radius).Children(func() {
				ui.Row(c).AlignItems(ui.Center).Gap(sp2).Children(func() {
					kitui.StatusDot(c, tok, "warn")
					ui.Text(c, "不建议开启或批量转换").Font(kitui.FontUI).FontSize(kitui.FSFootnote).FontWeight(600).TextColor(tok.Warning)
				})
				ui.Text(c, "工具调用消息单条体积较大且数量很多，转成图谱会消耗大量模型 Token 并耗时较长；日常在「原始记录」中直接查看工具记录已够用。").
					Font(kitui.FontUI).FontSize(kitui.FSCaption).FontWeight(400).TextColor(tok.Text2).LineHeight(1.5)
			})
			if s.Preview != nil {
				ui.Column(c).FillWidth().Padding(sp3).Gap(sp1).Background(tok.Fill1).Radius(radius).Children(func() {
					kitui.Text(c, tok, fmt.Sprintf("待转换：%d 个会话 · %d 条工具调用消息", s.Preview.Sessions, s.Preview.Steps), kitui.RoleBody).FontSize(fsBody).FontWeight(500).TextColor(tok.Text1)
					kitui.Text(c, tok, "已转换的会自动跳过；未转换的记录仍保留在「原始记录」中。", kitui.RoleMeta)
				})
				if s.Preview.Sessions == 0 {
					kitui.Text(c, tok, "没有需要转换的新工具调用消息。", kitui.RoleMeta)
				}
			}
			if s.Job != nil {
				kitui.Text(c, tok, toolGraphStatus(s.Job), kitui.RoleHeading).FontSize(fsBody)
			} else if s.Busy {
				kitui.SkeletonRow(c, tok, 1, false, false)
				kitui.Text(c, tok, "正在核对待转换的工具调用消息…", kitui.RoleMeta)
			}
			if s.Error != "" {
				kitui.Text(c, tok, s.Error, kitui.RoleMeta).TextColor(tok.Danger).LineHeight(1.5)
			}
		},
	})
}
