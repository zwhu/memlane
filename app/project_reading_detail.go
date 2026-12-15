package app

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/egoist/mygo/ui/markdown"
	"github.com/zwhu/memlane/app/api"
	kitui "github.com/zwhu/memlane/kit/ui"
)

func projectDeleteTitle(i Item) string {
	title := orDefault(strings.TrimSpace(projectDisplayTitle(i)), "这条记忆")
	if runes := []rune(title); len(runes) > 28 {
		return string(runes[:28]) + "…"
	}
	return title
}

func projectDisplayTitle(i Item) string {
	if i.Session != nil {
		if sessionHasTopic(i) {
			return strings.TrimSpace(i.Title)
		}
		return sessionFallbackTitle(i)
	}
	if i.Kind == "知识" {
		if i.Document != nil {
			return readableDocumentTitle(*i.Document)
		}
		return ""
	}
	return itemPresentation(i).DisplayTitle
}

func canCopyProjectDetailItem(i Item) bool {
	_, ok := CopyBody(i.Body, !sessionHistoryMissing(i) && (i.BodyLoaded || i.Detail != nil || (i.Document == nil && i.Preview != "")), i.ReadingState == "unavailable")
	return ok
}

func projectGlobalScrollBody(c *ui.Context, key string, scroll *ui.ScrollState, hasBanner bool, content func()) {
	topPad := sp6
	if hasBanner {
		topPad = sp4
	}
	detailScrollBody(c, key, scroll, topPad, content)
}

func (a *App) projectDetail(c *ui.Context, s *pane) {
	ui.Column(c.Key("project-detail-panel")).Grow(1).MinWidth(0).MinHeight(0).Background(tok.Bg).Children(func() {
		if s.Selected == nil {
			switch {
			case s.Locating:
				kitui.EmptyState(c, &tok.Tokens, "reader-locating", "正在定位记忆…", "")
			case !s.Loaded && s.Loading && s.Error == "":
				ui.Column(c).Grow(1).MinHeight(0).FillWidth()
			default:
				title := "选择一条记忆"
				if a.kind != "知识" {
					title = "选择一条原始记录"
				}
				kitui.EmptyState(c, &tok.Tokens, "reader-empty", title, s.Error)
			}
			kitui.PaneFooter(c, &tok.Tokens, "项目阅读栏", func() {
				if a.kind != "知识" {
					homeText(c, "本地原始记录", homeMeta)
				}
			}).Padding(0, sp6)
			return
		}
		i := s.Selected
		key, paged := i.Key(), i.Detail != nil && sessionHistoryFor(s, *i) != nil
		scrollKey := key
		if i.Session != nil {
			scrollKey = sessionDetailScrollKey(s, *i)
		}
		scroll := projectDetailScroll(s, scrollKey)
		if a.motionRuns.docScrollKey != key {
			a.motionRuns.docScrollKey = key
			a.motionRuns.docEnter++
		}
		bodyLoading := !i.BodyLoaded && i.Detail == nil && i.Preview == "" && i.Body == "" && s.Reading
		previewOnly := a.kind == "知识" && i.Document != nil && !i.BodyLoaded && s.Reading
		bodyState := scrollKey + ":ready"
		if i.Session == nil && (bodyLoading || previewOnly) {
			bodyState = scrollKey + ":loading"
		}
		if a.motionRuns.docBodyKey != bodyState {
			a.motionRuns.docBodyKey = bodyState
			if i.Session != nil || (!bodyLoading && !previewOnly) {
				a.motionRuns.docBodyFade++
			}
		}
		if !bodyLoading && paged {
			a.checkSessionAutoLoad(s, *i, scroll)
		}
		hasBanner := headerHasBanner(s, *i)
		renderHeader := func(hc *ui.Context) {
			a.projectDetailHeader(hc, s, i, paged)
			if i.BodyTruncated {
				homeText(hc, "正文超过 8 MiB，已截断显示", homeMeta)
			}
		}
		ui.Column(c.Key("project-detail-body")).Grow(1).MinHeight(0).FillWidth().Children(func() {
			switch {
			case i.Session != nil:
				var bodyRows []detailRow
				if sessionHistoryMissing(*i) && !(paged && activeSessionTab(s, *i) == sessionTabSubagents && len(i.Subagents) > 0) {
					bodyRows = []detailRow{{kind: detailRowMissingHistory, key: "missing-hist:" + key}}
					if hasDetailTail(*i) {
						bodyRows = append(bodyRows, detailRow{kind: detailRowTail, key: "tail:" + key})
					}
				} else {
					bodyRows = buildSessionDetailRowsAt(c, a, s, *i, paged)
				}
				a.renderDetailRowList(c, s, *i, scrollKey, scroll, prependHeaderRow(key, hasBanner, renderHeader, bodyRows))
			case bodyLoading:
				projectGlobalScrollBody(c, "project-detail-scroll-"+scrollKey, scroll, hasBanner, func() {
					renderHeader(c)
					kitui.SkeletonGroup(c, &tok.Tokens, 3, 2, false, false)
				})
			default:
				p := itemPresentation(*i)
				if shouldVirtualizeMarkdown(p.VisibleBody) {
					bodyRows := buildDocumentDetailRows(a, *i, p)
					a.renderDetailRowList(c, s, *i, scrollKey, scroll, prependHeaderRow(key, hasBanner, renderHeader, bodyRows))
				} else {
					projectGlobalScrollBody(c, "project-detail-scroll-"+scrollKey, scroll, hasBanner, func() {
						renderHeader(c)
						fadeHost := ui.Column(c.Key(fmt.Sprintf("project-detail-md-fade-%d", a.motionRuns.docBodyFade))).FillWidth().Gap(sp4)
						if !previewOnly {
							a.poseEnter.ContentFade(c, fadeHost, "detail-body", a.motionRuns.docBodyFade)
						}
						fadeHost.Children(func() {
							markdown.View(c.Key("body-"+key), p.VisibleBody, a.v4MarkdownOptions(fsReading))
							if p.Unrecognized {
								ui.Text(c, "原文格式未识别，保留原文").FontSize(fsCaption).TextColor(tok.Text3)
							}
							a.projectDetailTail(c, s, i)
						})
					})
				}
			}
		})
		canCopy := canCopyProjectDetailItem(*i)
		leftText := ""
		if i.Kind != "知识" {
			leftText = "只读"
			if i.Session != nil && i.Session.ArchiveBacked {
				leftText = "Memlane 本地归档"
			}
		}
		a.renderDetailCopyFooter(c, "项目阅读栏", leftText, canCopy, false, func() {
			if s.Selected != nil && s.Selected.Key() == i.Key() && canCopyProjectDetailItem(*s.Selected) {
				c.WriteClipboard(sessionCopyBody(s, *s.Selected))
				a.copyFeedback("正文")
			}
		})
		a.projectDeleteDialog(c, s, *i)
	})
}

func (a *App) projectDeleteDialog(c *ui.Context, s *pane, i Item) {
	if a.projectUI.DeleteTarget == nil || a.projectUI.DeleteTarget.Key() != i.Key() {
		return
	}
	open, target := true, *a.projectUI.DeleteTarget
	archived := target.Session != nil && target.Session.ArchiveBacked
	title, cancel, confirm, label, desc := fmt.Sprintf("删除『%s』？", projectDeleteTitle(target)), "保留记忆", "确认删除", "确认删除记忆", "产生这条记忆的原始对话会保留。"
	if archived {
		title, cancel, confirm, label, desc = "清除会话原文？", "保留原文", "确认清除原文", "确认清除会话原文", "清除本地归档的问答、工具轨迹与对应的引擎缓存。已生成的记忆会保留。"
		if a.projectUI.ArchiveCleanup == "pending" {
			title, cancel, confirm, label, desc = "引擎缓存待清除", "关闭", "查看清除进度", "查看引擎缓存清除进度", "本地原文已清除。引擎缓存由后台清除，可在这里查看进度。"
		} else if a.projectUI.ArchiveCleanup == "needs_review" {
			title, cancel, desc = "引擎缓存待核对", "关闭", "本地原文已清除。引擎会话的归属待核对，缓存清除尚未完成。"
		}
	}
	clearDelete := func() { a.projectUI.DeleteTarget, a.projectUI.DeleteError, a.projectUI.ArchiveCleanup = nil, "", "" }
	kitui.Dialog(c, &tok.Tokens, &open, kitui.DialogOptions{
		Key: "project-memory-delete-" + target.Key(), Title: title, Width: kitui.DialogSmall, Danger: true,
		CancelText: cancel, CancelDisabled: a.projectUI.DeleteBusy, ConfirmText: confirm, ConfirmLabel: label,
		ConfirmDisabled: a.projectUI.DeleteBusy || a.projectUI.ArchiveCleanup == "needs_review",
		OnCancel: func() {
			if !a.projectUI.DeleteBusy {
				if a.projectUI.ArchiveCleanup != "" {
					s.Selected = nil
					a.load(s)
				}
				clearDelete()
			}
		},
		OnConfirm: func() {
			if archived {
				a.deleteProjectRawSession(s, target)
			} else {
				a.deleteProjectKnowledge(s, target)
			}
		},
		Body: func() {
			ui.Text(c, desc).Font(fontUI).FontSize(fsBody).TextColor(tok.Text2).LineHeight(1.6)
			if a.projectUI.DeleteError != "" {
				ui.Text(c, a.projectUI.DeleteError).Font(fontUI).FontSize(fsCaption).TextColor(tok.Danger).LineHeight(1.5)
			}
		},
	})
	if !open && !a.projectUI.DeleteBusy {
		clearDelete()
	}
}

func (a *App) deleteProjectKnowledge(s *pane, target Item) {
	if a.projectUI.DeleteBusy || target.Document == nil || target.Dataset == "" || target.ID == "" {
		return
	}
	control, ok := a.accessClient()
	if !ok {
		a.projectUI.DeleteError = "控制面服务不可用，无法删除记忆"
		return
	}
	if !a.syncReadingIdentity() || a.projectUI.DeleteTarget == nil || a.projectUI.DeleteTarget.Key() != target.Key() {
		return
	}
	a.runProjectMutation(&a.projectUI.DeleteBusy, &a.projectUI.DeleteError, &a.projectUI.DeleteGeneration, 60*time.Second,
		func(ctx context.Context) (string, error) {
			_, err := withAPIClient(control, func(cl *api.Client) (struct{}, error) {
				return struct{}{}, cl.DeleteKnowledgeDocument(ctx, target.Dataset, target.ID)
			})
			return "", err
		},
		func(_ string, err error) {
			if err != nil {
				msg := formatControlError(err)
				if readingUnavailable(err) {
					a.InvalidateReading(target.Dataset)
					if s != nil {
						s.Error = "删除失败：" + msg
					}
				}
				a.projectUI.DeleteError = msg
				return
			}
			a.projectUI.DeleteTarget, a.projectUI.DeleteError = nil, ""
			a.applyKnowledgeDocumentDeleted(target, true)
			if cur, ok := a.current(); s != nil && a.page == "知识" && a.kind == "知识" && ok && cur.Dataset == target.Dataset {
				a.load(s)
			}
		})
}

func (a *App) deleteProjectRawSession(s *pane, target Item) {
	project, isProject := a.current()
	control, hasControl := a.accessClient()
	if !isProject || !hasControl || project.ID == "" || !api.SameDataset(project.Dataset, target.Dataset) ||
		target.Session == nil || !target.Session.ArchiveBacked || a.projectUI.DeleteBusy || !a.syncReadingIdentity() {
		return
	}
	reqCleanup := control.deleteRawSession
	if a.projectUI.ArchiveCleanup == "pending" {
		reqCleanup = control.rawSessionCleanupStatus
	}
	a.runProjectMutation(&a.projectUI.DeleteBusy, &a.projectUI.DeleteError, &a.projectUI.DeleteGeneration, 60*time.Second,
		func(ctx context.Context) (string, error) { return reqCleanup(ctx, project.ID, target) },
		func(state string, err error) {
			if err != nil {
				a.projectUI.DeleteError = formatControlError(err)
				return
			}
			a.InvalidateReading(target.Dataset)
			if state == "complete" {
				a.load(s)
			} else {
				tombstone := Item{ID: target.ID, Dataset: target.Dataset, Kind: target.Kind, Session: target.Session, ReadingState: "unavailable"}
				s.Selected, a.projectUI.DeleteTarget, a.projectUI.ArchiveCleanup = &tombstone, &tombstone, state
			}
		})
}

func (a *App) projectDetailHeader(c *ui.Context, s *pane, i *Item, paged bool) {
	key := i.Key()
	ui.Column(c).FillWidth().Gap(sp3).Children(func() {
		if headerHasBanner(s, *i) {
			ui.Column(c).FillWidth().Gap(sp3).Margin(0, 0, sp1, 0).Children(func() {
				if sourceSession(s) {
					a.sourceContext(c, s)
				}
				a.subagentContext(c, s, *i)
			})
		}
		detailToolbarRow(c, "项目内容工具栏", func() {
			agentLogo(c, recentAgentIcon(*i), 18)
			status := sessionSourceAgentDisplay(*i)
			if p, ok := a.current(); ok && p.Name != "" {
				status += " · " + p.Name
			}
			status += " · " + displayDate(i.Date)
			canCopy := canCopyProjectDetailItem(*i)
			row := ui.Row(c).MinWidth(0).AlignItems(ui.Center).Gap(sp1)
			row.Children(func() {
				homeText(c, status, homeBody).SingleLine()
				if i.Session != nil {
					if label := codexAuxiliaryLabel(i.Session.AuxiliaryKind); label != "" {
						v4NeutralChip(c, label, "记录类型："+label)
					}
				}
				hoverCopyAction(c, row, "复制内容", func() {
					if canCopyProjectDetailItem(*i) {
						c.WriteClipboard(sessionCopyBody(s, *i))
						a.copyFeedback("内容")
					}
				}).Disabled(!canCopy)
			})
			knowledgeRecallLabel(c, *i)
			knowledgeBasisTag(c, *i)
			ui.Spacer(c)
			a.renderInfoPopoverAnchor(c, key, *i)
			startDelete := func() {
				itemCopy := *i
				a.projectUI.InfoOpen, a.projectUI.DeleteTarget, a.projectUI.DeleteError, a.projectUI.ArchiveCleanup = false, &itemCopy, "", ""
			}
			if i.Kind == "知识" && i.Document != nil && a.Config.ProjectControl != nil && i.ReadingState != "unavailable" {
				kitui.DangerOutlineButton(c, &tok.Tokens, "删除", true, startDelete).Label("删除记忆").Disabled(a.projectUI.DeleteBusy)
			}
			if p, ok := a.current(); ok && api.SameDataset(p.Dataset, i.Dataset) && p.ID != "" && i.Session != nil && i.Session.ArchiveBacked && a.Config.ProjectControl != nil && i.ReadingState != "unavailable" {
				kitui.DangerOutlineButton(c, &tok.Tokens, "清除原文", true, startDelete).Disabled(a.projectUI.DeleteBusy)
			}
		})
		if title := projectDisplayTitle(*i); title != "" {
			ui.Column(c).FillWidth().Gap(sp1).Children(func() {
				t := homeText(c, title, homeHeading).FontSize(fsTitle).LineHeight(1.35).MinWidth(0)
				if !a.projectUI.Expanded[key] {
					t.MaxLines(3)
				}
				if i.Session != nil {
					if idLabel := itemSessionIdentity(*i); idLabel != title {
						homeText(c, idLabel, homeMeta)
					}
				}
				if len([]rune(title)) > 80 {
					label := "展开完整标题"
					if a.projectUI.Expanded[key] {
						label = "收起标题"
					}
					projectLink(c, label, func() {
						if a.projectUI.Expanded == nil {
							a.projectUI.Expanded = map[string]bool{}
						}
						a.projectUI.Expanded[key] = !a.projectUI.Expanded[key]
					})
				}
			})
		}
		if s.Error != "" {
			homeText(c, "内容未刷新 · "+s.Error, homeMeta)
		}
		if (paged && (!sessionHistoryMissing(*i) || len(i.Subagents) > 0)) || (i.Session != nil && i.Detail == nil && s.Reading) {
			a.sessionHistoryControls(c, s, *i)
		}
	})
}

func knowledgeRecallUsageLines(st *KnowledgeRecallStats) (string, string, bool) {
	if st == nil {
		return "", "", false
	}
	if st.Count <= 0 {
		return "尚未被召回。", "", true
	}
	line1 := fmt.Sprintf("被召回 %d 次 · 自动 %d · 主动 %d", st.Count, st.AutoCount, st.ExplicitCount)
	if !st.HasFileAnchors {
		return line1, "这条记忆不含文件路径，无法判断会话是否用到了它。", true
	}
	if st.AdoptedSessions > 0 {
		line2 := fmt.Sprintf("其中 %d 场会话随后读取或修改了它提到的文件（读 %d 场 · 改 %d 场）", st.AdoptedSessions, st.AdoptedReads, st.AdoptedEdits)
		if st.LastAdoptedAt != "" {
			line2 += "，最近一次 " + displayDate(st.LastAdoptedAt) + "。"
		} else {
			line2 += "。"
		}
		return line1, line2, false
	}
	return line1, "召回后，还没有会话读取或修改它提到的文件。", true
}

func knowledgeRecallUsageSection(c *ui.Context, i Item) {
	if i.Kind != "知识" || i.RecallStats == nil || !i.RecallStats.DetailLoaded {
		return
	}
	line1, line2, line2Muted := knowledgeRecallUsageLines(i.RecallStats)
	if line1 == "" {
		return
	}
	ui.Column(c.Key("knowledge-recall-usage-"+i.Key())).FillWidth().Margin(sp4, 0, 0, 0).BorderWidth(1, 0, 0, 0).BorderColor(tok.Border).Padding(sp4, 0, 0, 0).Gap(sp2).Children(func() {
		ui.Text(c, "召回与使用").Font(fontUI).FontSize(fsFootnote).FontWeight(550).TextColor(tok.Text1).SingleLine()
		l1Color := tok.Text2
		if i.RecallStats.Count <= 0 {
			l1Color = tok.Text3
		}
		ui.Text(c, line1).Font(fontUI).FontSize(fsFootnote).FontWeight(400).TextColor(l1Color).FontFeatures("tnum")
		if line2 != "" {
			l2Color := tok.Text2
			if line2Muted {
				l2Color = tok.Text3
			}
			ui.Text(c, line2).Font(fontUI).FontSize(fsFootnote).FontWeight(400).TextColor(l2Color).FontFeatures("tnum")
		}
	})
}

func (a *App) projectDetailTail(c *ui.Context, s *pane, i *Item) {
	knowledgeBasis(c, *i)
	knowledgeRecallUsageSection(c, *i)
	if i.Source != "" || i.SourceDocument != "" {
		ui.Row(c).FillWidth().Margin(sp4, 0, 0, 0).BorderWidth(1, 0, 0, 0).BorderColor(tok.Border).Padding(sp4, 0, 0, 0).Gap(sp3).AlignItems(ui.Center).Children(func() {
			if i.Source != "" && i.SourceDocument == "" && recentAgentIcon(*i) != kitui.IconDoc {
				agentLogo(c, recentAgentIcon(*i), 16).Shrink(0)
			} else {
				ui.Icon(c, kitui.IconDoc).FontSize(16).TextColor(tok.Text3).Shrink(0)
			}
			ui.Column(c).Grow(1).MinWidth(0).Gap(4).Children(func() {
				ui.Text(c, "出处 · "+readingSourceLabel(*i)).Font(fontUI).FontSize(fsFootnote).FontWeight(550).TextColor(tok.Text1).MaxLines(2)
				sub := "关联材料"
				if i.Source != "" {
					sub = sessionIdentityWithAgentKind(i.Source, itemSourceAgentID(*i), itemSourceAgentKind(*i))
				}
				homeText(c, sub, homeMeta).SingleLine()
			})
			label, loadingSource := "查看来源会话", s.Reading && s.ReadingSource
			if loadingSource {
				label = "正在读取…"
			} else if i.SourceDocument != "" {
				label = "查看来源文档"
			}
			kitui.OutlineButton(c, &tok.Tokens, label, nil, func() { a.projectUI.InfoOpen = false; a.source(s) }).Disabled(loadingSource)
		})
	} else if lessonWithoutSource(*i) {
		homeText(c, "未记录可定位的会话出处", homeMeta).Margin(sp3, 0, 0, 0)
	}
}

func (a *App) copyFeedback(name string) {
	a.projectUI.Copied, a.projectUI.CopyUntil = name, time.Now().Add(3*time.Second)
}

func (a *App) contentInformation(c *ui.Context, anchor ui.Element, i Item) {
	_, h := c.Size()
	fields := itemPresentation(i).TechnicalFields
	if len(fields) == 0 {
		fields = []ReadingField{{"数据组 ID", i.Dataset}, {"对象 ID", i.ID}}
	}
	nonEmpty := fields[:0:0]
	for _, f := range fields {
		if f.Value != "" {
			nonEmpty = append(nonEmpty, f)
		}
	}
	ui.Popover(c, anchor, &a.projectUI.InfoOpen, func() {
		ui.Row(c).Padding(12, 20).Shrink(0).AlignItems(ui.Center).Children(func() {
			homeText(c, "内容信息", homeHeading).FontSize(14)
			ui.Spacer(c)
			if time.Now().Before(a.projectUI.CopyUntil) {
				homeText(c, "已复制", homeMeta)
			}
			readingAction(c, "关闭内容信息", readingClose, func() { a.projectUI.InfoOpen = false })
		})
		ui.Scroll(c.Key("content-info-fields-"+i.Key())).Grow(1).MinHeight(0).TrackScroll(&a.projectUI.InfoScroll).Padding(0, 20, 16, 20).Gap(8).Children(func() {
			for _, f := range nonEmpty {
				value := f.Value
				if strings.Contains(f.Name, "时间") {
					if t, ok := officialTime(f.Value); ok {
						value = t.In(time.Local).Format("2006-01-02 15:04:05 -07:00")
					}
				} else if r := []rune(value); len(r) > 32 {
					value = string(r[:16]) + "…" + string(r[len(r)-12:])
				}
				ui.Column(c).FillWidth().MinHeight(38).Gap(4).Justify(ui.Center).Children(func() {
					homeText(c, f.Name, homeMeta).FontSize(10)
					row := ui.Row(c).MinWidth(0).AlignItems(ui.Center).Gap(4)
					row.Children(func() {
						homeText(c, value, homeBody).FontSize(11).MinWidth(0).SingleLine().TextColor(tok.Text1).Tooltip(f.Value)
						hoverCopyAction(c, row, "复制"+f.Name, func() { c.WriteClipboard(f.Value); a.copyFeedback(f.Name) })
					})
				})
			}
		})
	}).Modal().Role(ui.RoleDialog).Width(360).Height(min(float32(460), max(float32(160), h-120), float32(72+56*len(nonEmpty)))).Padding(0).Transition(projectOverlayMotion())
}
