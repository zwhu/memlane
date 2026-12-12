package app

import (
	"fmt"
	"strings"
	"time"

	"github.com/egoist/mygo/ui"
	kitui "github.com/zwhu/memlane/kit/ui"
)

func (a *overviewPage) OpenFailureDetail(ev overviewEvent, loc *time.Location) {
	v := a.State
	var source DiagnosticSource
	if a.Diagnostics != nil {
		source = a.Diagnostics()
	}
	if source.ActiveExtraction == "" && v.ActiveExtraction != "" {
		source.ActiveExtraction = v.ActiveExtraction
	}
	detail := BuildFailureDetail(ev, source, loc)
	if v.ExpandedEvent != ev.Key {
		v.CopiedEvent = ""
	}
	v.ExpandedEvent, v.ExpandedDetail, v.ExpandedReport, v.ExpandedTechOpen = ev.Key, &detail, reportForDetail(ev, detail), false
}

func (a *overviewPage) CloseFailureDetail() {
	a.State.ExpandedEvent, a.State.ExpandedDetail, a.State.ExpandedTechOpen = "", nil, false
}

func (a *overviewPage) RenderFailureDialog(c *ui.Context) {
	tok, v := a.tokens(), a.State
	if v.ExpandedEvent == "" || v.ExpandedDetail == nil {
		return
	}
	detail, open, hint := v.ExpandedDetail, true, ""
	if v.CopiedEvent == v.ExpandedEvent {
		hint = "已复制诊断信息"
	}
	kitui.Dialog(c, tok, &open, kitui.DialogOptions{
		Key: "overview-failure-detail", Title: detail.DialogTitle, Label: "任务失败详情", Width: kitui.DialogLarge, ScrollBody: true,
		Leading: func() { kitui.StatusDot(c, tok, "fail") }, Hint: hint, CancelText: "关闭", ConfirmText: "复制诊断信息",
		OnCancel: a.CloseFailureDetail, OnConfirm: func() { c.WriteClipboard(v.ExpandedReport); v.CopiedEvent = v.ExpandedEvent },
		Body: func() {
			var errBadge func()
			if detail.ErrorClass != "" {
				errBadge = func() { kitui.Badge(c, tok, detail.ErrorClass, "") }
			}
			kitui.AlertBanner(c, tok, "fail-banner", "danger", detail.ReasonLabel, strings.TrimSpace(detail.Summary+"\n"+detail.Hint), errBadge)
			stageVal, countVal := detail.StageLabel, ""
			if detail.StageRaw != "" && detail.StageRaw != detail.StageLabel {
				stageVal = fmt.Sprintf("%s (%s)", detail.StageLabel, detail.StageRaw)
			}
			if detail.FailureCount > 1 {
				countVal = fmt.Sprintf("%d 次", detail.FailureCount)
			}
			extractVal := ""
			if detail.ExtractMethod != "" || detail.ActiveExtraction != "" || detail.StageRaw == "cognify" || detail.StageRaw == "cognify_pipeline" || detail.StageRaw == "memify" || detail.StageRaw == "memify_pipeline" {
				extractVal = failureExtractionDisplay(detail.ExtractMethod, detail.ActiveExtraction)
			}
			kitui.SectionCard(c, tok, "fail-overview", "概览", "", nil, func() {
				for _, kv := range []struct {
					label, val string
					mono       bool
				}{
					{"所属项目", detail.Project, false}, {"任务操作", detail.OperationTitle, false}, {"失败环节", stageVal, false},
					{"提炼方式", extractVal, false}, {"对话来源", detail.ConversationOrigin, false},
					{"发生时间", firstNonEmpty(detail.LocalTime, "时间未知"), true}, {"持续耗时", detail.Duration, false}, {"失败次数", countVal, false},
				} {
					if kv.val != "" {
						kitui.KVRow(c, tok, kv.label, kv.val, kv.mono, nil)
					}
				}
			})
			if len(detail.Items) > 1 {
				kitui.Group(c, tok, "失败记录", fmt.Sprintf("共 %d 条", len(detail.Items)), nil, func() {
					for idx, item := range detail.Items {
						var parts []string
						for _, s := range []string{item.LocalTime, prefixIf("耗时 ", item.Duration), item.ErrorClass} {
							if s != "" {
								parts = append(parts, s)
							}
						}
						kitui.Row(c, tok, kitui.RowOptions{
							Key: fmt.Sprintf("fail-item-%d", idx), Title: item.StageLabel, Desc: strings.Join(parts, " · "), DescMono: true,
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
					Key: "overview-failure-tech-toggle", Title: title, Desc: "包含记录 ID、运行 ID、UTC 时间与服务信息",
					Clickable: true, HideChevron: true, Control: func() { ui.Icon(c, ico).FontSize(14).TextColor(tok.Text3).Shrink(0) },
					OnClick: func() { v.ExpandedTechOpen = !v.ExpandedTechOpen },
				})
			})
			if v.ExpandedTechOpen {
				ui.Column(c.Key("overview-failure-tech-body")).FillWidth().Padding(kitui.Sp3, kitui.Sp3).
					Background(tok.Fill1).Border(1, tok.Border).Radius(kitui.RadiusSmall).Children(func() {
					ui.Text(c, v.ExpandedReport).Font(kitui.FontMono).FontSize(kitui.FSCaption).TextColor(tok.Text1).FillWidth().MinWidth(0).LineHeight(1.45)
				})
			}
		},
	})
	if !open {
		a.CloseFailureDetail()
	}
}

func prefixIf(prefix, s string) string {
	if s == "" {
		return ""
	}
	return prefix + s
}
