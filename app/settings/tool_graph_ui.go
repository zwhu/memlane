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

func (p *ToolGraphPreview) IsSupported() bool {
	return p == nil || p.Supported == nil || *p.Supported
}

const toolGraphUnsupportedNotice = "当前原生引擎已融合至会话蒸馏，无需单独建图"

type toolGraphUIState struct {
	Open, Busy     bool
	ScopeChanged   bool
	Unsupported    bool
	Project, Error string
	Request        uint64
	Preview        *ToolGraphPreview
	Job            *ToolGraphJob
	Next           time.Time
}

func (s toolGraphUIState) completedReview() bool {
	return s.Job != nil && s.Job.Status == "completed" &&
		(s.Preview == nil || s.Preview.Sessions == 0 || s.Job.ReviewToken == s.Preview.Token)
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
	labels := map[string]string{"queued": "等待开始", "running": "正在为工具记录建图", "completed": "工具记录图谱已更新", "cancelled": "已停止", "stopping": "正在停止", "result_unknown": "结果待核对", "failed": "工具记录转图谱失败"}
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
				if IsUnsupportedCapabilityError(err) {
					unsupported := false
					a.toolGraph.Unsupported = true
					a.toolGraph.Preview = &ToolGraphPreview{Supported: &unsupported}
					a.toolGraph.Job = nil
					a.toolGraph.Error = ""
					return
				}
				a.toolGraph.Error = err.Error()
				return
			}
			a.toolGraph.Unsupported = !preview.IsSupported()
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
		if s.Unsupported || s.Preview == nil || !s.Preview.IsSupported() || s.Preview.Sessions == 0 || s.completedReview() ||
			ToolGraphActive(s.Job) || s.Job != nil && s.Job.Status == "result_unknown" && !s.Preview.IndependentScope {
			return
		}
		operation = backlogOperation()
		method = "POST"
		body = map[string]any{"operation_id": operation, "review_token": s.Preview.Token}
		s.Preview.IndependentScope = false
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
				if IsUnsupportedCapabilityError(err) {
					unsupported := false
					a.toolGraph.Unsupported = true
					a.toolGraph.Preview = &ToolGraphPreview{Supported: &unsupported}
					a.toolGraph.Job = nil
					a.toolGraph.Error = ""
					return
				}
				a.toolGraph.Error = err.Error()
				var rejected *ControlResponseError
				if method == "POST" && errors.As(err, &rejected) && rejected.Status >= 400 && rejected.Status < 500 {
					a.toolGraph.Job = nil
					if rejected.Code == "tool_graph_scope_changed" {
						a.toolGraph.Preview = nil
						a.toolGraph.ScopeChanged = true
					}
				} else if method != "GET" {
					a.toolGraph.Job = &ToolGraphJob{Operation: operation, Status: "result_unknown"}
				}
				return
			}
			a.toolGraph.Job = &job
			if job.Status == "completed" {
				a.toolGraph.Preview = nil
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
	tok := a.toolGraphTokens()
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
	unknown := s.Job != nil && s.Job.Status == "result_unknown"
	inProgress := ToolGraphActive(s.Job) || unknown
	unsupported := s.Unsupported || (s.Preview != nil && !s.Preview.IsSupported())
	blocked := ToolGraphActive(s.Job) || unknown && (s.Preview == nil || !s.Preview.IndependentScope)
	completed := s.completedReview()
	hint := ""
	if !unsupported && !blocked && !completed && !s.ScopeChanged && s.Preview != nil && s.Preview.Sessions > 0 {
		hint = "开始建图会调用当前模型，消耗较多 LLM Token、成本较高。"
	}
	kitui.Dialog(c, tok, &s.Open, kitui.DialogOptions{
		Key:             "tool-graph-modal",
		Title:           "工具记录建图",
		Label:           "工具记录建图预览",
		Width:           kitui.DialogSmall,
		CancelText:      closeLabel,
		ConfirmText:     "开始建图",
		HideConfirm:     unsupported || blocked || completed || s.ScopeChanged,
		ConfirmDisabled: s.Busy || unsupported || s.Preview == nil || s.Preview.Sessions == 0,
		Hint:            hint,
		OnCancel:        func() { s.Open = false },
		OnConfirm:       func() { a.toolGraphAction("start") },
		ExtraFooter: func() {
			if completed || unknown || s.ScopeChanged {
				kitui.OutlineButton(c, tok, "重新预览", nil, func() { a.PreviewToolGraph(s.Project) }).Disabled(s.Busy)
			}
			if !inProgress {
				return
			}
			kitui.OutlineButton(c, tok, "核对进度", nil, func() { a.toolGraphAction("review") }).Disabled(s.Busy)
			kitui.DangerOutlineButton(c, tok, "停止本次建图", false, func() { a.toolGraphAction("cancel") }).Disabled(s.Busy)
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
