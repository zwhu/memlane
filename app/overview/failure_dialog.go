package overview

import (
	"fmt"
	"strings"
	"time"

	"github.com/egoist/mygo/ui"
	kitui "github.com/zwhu/memlane/kit/ui"
)

func (a *Controller) OpenFailureDetail(ev Event, loc *time.Location) {
	v := a.State
	var source DiagnosticSource
	if a.Diagnostics != nil {
		source = a.Diagnostics()
	}
	detail := BuildFailureDetail(ev, source, loc)
	if v.ExpandedEvent != ev.Key {
		v.CopiedEvent = ""
	}
	v.ExpandedEvent, v.ExpandedDetail, v.ExpandedReport, v.ExpandedTechOpen = ev.Key, &detail, reportForDetail(ev, detail), false
}

func (a *Controller) CloseFailureDetail() {
	v := a.State
	v.ExpandedEvent, v.ExpandedDetail, v.ExpandedTechOpen = "", nil, false
}

func (a *Controller) RenderFailureDialog(c *ui.Context) {
	tok, v := a.tokens(), a.State
	if v.ExpandedEvent == "" || v.ExpandedDetail == nil {
		return
	}
	detail, open := v.ExpandedDetail, true
	hint := "来自已有官方记录，不含凭据或会话正文"
	if v.CopiedEvent == v.ExpandedEvent {
		hint = "已复制诊断信息 · 不含凭据或会话正文"
	}
	kitui.Dialog(c, tok, &open, kitui.DialogOptions{
		Key: "overview-failure-detail", Title: detail.DialogTitle, Label: "任务失败详情",
		Width: kitui.DialogLarge, ScrollBody: true,
		Leading: func() { kitui.StatusDot(c, tok, "fail") },
		Hint:    hint, CancelText: "关闭", ConfirmText: "复制诊断信息",
		OnCancel: a.CloseFailureDetail,
		OnConfirm: func() {
			c.WriteClipboard(v.ExpandedReport)
			v.CopiedEvent = v.ExpandedEvent
		},
		Body: func() {
			var errBadge func()
			if detail.ErrorClass != "" {
				errBadge = func() { kitui.Badge(c, tok, detail.ErrorClass, "") }
			}
			kitui.AlertBanner(c, tok, "fail-banner", "danger", detail.ReasonLabel, strings.TrimSpace(detail.Summary+"\n"+detail.Hint), errBadge)

			stageVal := detail.StageLabel
			if detail.StageRaw != "" && detail.StageRaw != detail.StageLabel {
				stageVal = fmt.Sprintf("%s (%s)", detail.StageLabel, detail.StageRaw)
			}
			countVal := ""
			if detail.FailureCount > 1 {
				countVal = fmt.Sprintf("%d 次", detail.FailureCount)
			}
			kitui.SectionCard(c, tok, "fail-overview", "概览", "", nil, func() {
				for _, kv := range []struct {
					label, val string
					mono       bool
				}{
					{"所属项目", detail.Project, false},
					{"任务操作", detail.OperationTitle, false},
					{"失败环节", stageVal, false},
					{"发生时间", firstNonEmpty(detail.LocalTime, "时间未知"), true},
					{"持续耗时", detail.Duration, false},
					{"失败次数", countVal, false},
				} {
					if kv.val != "" {
						kitui.KVRow(c, tok, kv.label, kv.val, kv.mono, nil)
					}
				}
			})

			if len(detail.Items) > 1 {
				kitui.Group(c, tok, "失败记录", fmt.Sprintf("共 %d 条", len(detail.Items)), nil, func() {
					for idx, item := range detail.Items {
						meta := strings.Join(nonEmpty(item.LocalTime, prefixIf("耗时 ", item.Duration), item.ErrorClass), " · ")
						kitui.Row(c, tok, kitui.RowOptions{
							Key: fmt.Sprintf("fail-item-%d", idx), Title: item.StageLabel, Desc: meta, DescMono: true,
							Leading: func() { kitui.StatusDot(c, tok, "fail") }, Value: item.ReasonLabel, ValueColor: tok.Danger,
						})
					}
				})
			}

			kitui.Group(c, tok, "技术信息", "", nil, func() {
				title, ico := "展开技术信息", kitui.IconChev
				if v.ExpandedTechOpen {
					title, ico = "收起技术信息", kitui.IconDown
				}
				kitui.Row(c, tok, kitui.RowOptions{
					Key: "overview-failure-tech-toggle", Title: title,
					Desc: "包含记录 ID、运行 ID、UTC 时间与官方服务信息", Clickable: true, HideChevron: true,
					Control: func() { ui.Icon(c, ico).FontSize(14).TextColor(tok.Text3).Shrink(0) },
					OnClick: func() { v.ExpandedTechOpen = !v.ExpandedTechOpen },
				})
			})
			if v.ExpandedTechOpen {
				kitui.CopyableCodeBox(c, tok, "overview-failure-tech-body", v.ExpandedReport, "复制报告", func() {
					v.CopiedEvent = v.ExpandedEvent
				})
			}
		},
	})
	if !open {
		a.CloseFailureDetail()
	}
}

func nonEmpty(items ...string) []string {
	out := make([]string, 0, len(items))
	for _, s := range items {
		if s != "" {
			out = append(out, s)
		}
	}
	return out
}

func prefixIf(prefix, s string) string {
	if s == "" {
		return ""
	}
	return prefix + s
}
