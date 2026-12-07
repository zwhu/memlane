package app

import (
	"fmt"
	"strings"

	"github.com/egoist/mygo/ui"
	"github.com/egoist/mygo/ui/markdown"
	"github.com/zwhu/memlane/app/reading"
	"github.com/zwhu/memlane/app/settings"
	kitui "github.com/zwhu/memlane/kit/ui"
)

type commonKnowledgePageState struct {
	Options, Discard, MenuOpen bool
	EditorScroll, AccessScroll ui.ScrollState
}

var commonCategoryLabel = reading.CommonCategoryLabel

func commonHasDraft(e commonEditorState) bool { return e.HasDraft() }

func resetCommonPagination(s *pane) {
	s.CommonPageIndex, s.Offset, s.CommonNav, s.CommonCursors = 0, 0, nil, nil
	s.CommonNextCursor, s.CommonPrevCursor, s.CommonHasPrev = "", "", false
}

func (a *App) beginCommonDraft(item *Item) {
	e := &a.commonEdit
	a.projectUI.InfoOpen = false
	if e.HasDraft() || e.Busy {
		e.Open = true
		return
	}
	p, ok := a.current()
	if !ok || p.Dataset == "" || a.Config.ProjectControl == nil {
		return
	}
	a.commonGeneration++
	next := commonEditorState{Generation: a.commonGeneration, Open: true, Target: projectRef(p), Category: e.Category, Draft: CommonDraft{Category: orDefault(a.commonCategoryFilter(), "preference")}}
	if item != nil {
		if item.Document == nil || !item.BodyLoaded || item.Dataset != p.Dataset || commonCategory(*item.Document) == "" {
			return
		}
		d := *item.Document
		next.Existing, next.Draft, next.Baseline = &d, commonDraftFor(*item), reading.BaselineSHA256(item.Body)
	}
	a.commonEdit = next
	a.commonPage = commonKnowledgePageState{Options: next.Draft.Source != "" || next.Draft.Applicability != ""}
}

func (a *App) discardCommonDraft() {
	if !a.commonEdit.CanDiscard() {
		return
	}
	cat := a.commonEdit.Category
	a.commonGeneration++
	a.commonEdit = commonEditorState{Generation: a.commonGeneration, Category: cat}
	a.commonPage = commonKnowledgePageState{}
}

func (a *App) commonKnowledgePage(c *ui.Context) {
	s, e := a.state(), &a.commonEdit
	kitui.SplitReadingShell(c, &tok.Tokens, kitui.ReadingPaneOptions{
		Key: "common-reading-split", ListWidth: &a.layout.CommonListWidth, ListPaneKey: "common-list-pane",
		ListHeaderLabel: "通用记忆列表头部", ListTitle: "记忆库",
		ListActions: func() {
			label, icon := "新增通用记忆", kitui.IconPlus
			if e.HasDraft() {
				label, icon = "继续草稿", nil
			}
			p, ok := a.current()
			add := kitui.SmallButton(c, &tok.Tokens, label, icon, func() { a.beginCommonDraft(nil) }).Disabled(a.Config.ProjectControl == nil || !ok || p.Dataset == "")
			if len(a.Config.Common) == 0 {
				add.Tooltip("通用记忆库准备好后即可新增")
			}
			kitui.RefreshAction(c, &tok.Tokens, "刷新通用记忆", func() { resetCommonPagination(s); a.load(s) })
		},
		ListToolbar: func() {
			ui.Column(c).Shrink(0).Padding(sp3, sp4, sp2, sp4).Gap(sp2).Children(func() {
				labels, selected := []string{"全部", "个人偏好", "通用经验"}, 0
				for n, label := range labels {
					if e.Category == label {
						selected = n
					}
				}
				kitui.Segmented(c, &tok.Tokens, "common-category-seg", "通用记忆分类", &selected, labels, func() {
					e.Category, e.Open = "", false
					if selected > 0 {
						e.Category = labels[selected]
					}
					resetCommonPagination(s)
					a.load(s)
				}).FillWidth()
				if len(a.Config.Common) > 1 {
					options := settings.ProjectLabels(a.Config.Common)
					selectOpts := make([]kitui.SelectOption, len(options))
					for i, opt := range options {
						selectOpts[i] = kitui.SelectOption{Value: opt, Label: opt}
					}
					kitui.Select(c, &tok.Tokens, "common-library-select", "通用记忆库", options[min(max(a.project, 0), len(options)-1)], selectOpts,
						e.Open || e.Busy, false, func(next string) {
							for n, label := range options {
								if label == next {
									a.navigate("通用知识", n)
									return
								}
							}
						}).FillWidth()
				}
				if len(s.Knowledge.RecallFilter) > 0 {
					ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(sp2).Padding(sp1, 0, 0, 0).Children(func() {
						ui.Text(c, fmt.Sprintf("本次召回 · %d 条", len(s.Knowledge.RecallFilter))).Font(fontUI).FontSize(fsCaption).FontWeight(500).TextColor(tok.Accent).SingleLine()
						ui.Spacer(c)
						kitui.SmallButton(c, &tok.Tokens, "显示全部记忆", nil, func() { clearRecallFilter(s); resetCommonPagination(s); a.load(s) })
						kitui.SmallButton(c, &tok.Tokens, "返回动态", nil, func() { a.navigate("总览", 0) })
					})
				}
				if s.Error != "" {
					prefix := "读取失败 · "
					if s.Loaded {
						prefix = "未能刷新，显示上次结果 · "
					}
					ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(sp2).Children(func() {
						ui.Text(c, prefix+s.Error).Font(fontUI).FontSize(fsCaption).TextColor(tok.Danger).Grow(1).MinWidth(0).MaxLines(2)
						kitui.SmallButton(c, &tok.Tokens, "重试读取", nil, func() { a.load(s) })
					})
				}
				if !e.Open && e.Message != "" {
					homeText(c, e.Message, homeMeta).MaxLines(3)
				}
			})
		},
		ListBody: func() {
			label, hint := "还没有通用记忆", "可新增个人偏好或可复用的经验。"
			if a.commonCategoryFilter() != "" || e.Category != "" {
				label, hint = "当前分类没有通用记忆", ""
			}
			if a.commonListQuietEmpty(s) {
				// The reader pane owns the single empty-state message and icon;
				// the list pane only carries a quiet one-line note.
				ui.Column(c.Key("common-list-quiet-empty")).Label("通用记忆列表为空").Grow(1).MinHeight(0).FillWidth().AlignItems(ui.Center).Justify(ui.Center).Children(func() {
					homeText(c, "暂无记忆", homeMeta)
				})
				return
			}
			a.renderReadingList(c, s, readingListSpec{
				ListKey: "common-list-" + a.routeKey(), ListLabel: "通用记忆列表", LoadingLabel: "正在读取通用记忆…",
				EmptyKey: "common-list-empty", EmptyTitle: label, EmptyHint: hint,
				RowLabel: func(n int) string { return firstNonEmptyTrimmed(s.Items[n].Title, commonListPreview(s.Items[n])) },
				RenderRow: func(n int) {
					i := s.Items[n]
					col := kitui.MetaListCard(c, &tok.Tokens, kitui.MetaListCardOptions{
						Key: "citem-" + i.Key(),
						TitleSlot: func() {
							preview := commonListPreview(i)
							switch {
							case i.ReadingState == "failed":
								homeText(c, "标题读取失败", homeMeta)
								kitui.SmallButton(c, &tok.Tokens, "重试读取", nil, func() { a.selectItem(s, i) })
							case preview == "":
								ui.Column(c).FillWidth().MinHeight(38).Gap(8).Justify(ui.Center).Children(func() { renderPreviewSkeleton(c, 11, 11) })
							default:
								colText := tok.Text1
								if !i.BodyLoaded && strings.TrimSpace(i.Preview) == "" {
									colText = tok.Text2
								}
								kitui.InlineMarkdown(c, &tok.Tokens, preview, fsFootnote, 400, 1.55, colText).MaxLines(knowledgePreviewLines)
							}
						},
						Badges: func() {
							agentLogo(c, recentAgentIcon(i), 16).Shrink(0).Tooltip("来源 Agent：" + sourceAgentName(i))
							v4CategoryChip(c, commonCategoryLabel(i.CommonCategory)).Shrink(1).MinWidth(0)
							v4ListRecallChip(c, i)
						},
						Trailing: func() {
							ui.Text(c, displayDate(i.Date)).Font(fontUI).FontSize(fsCaption).FontFeatures("tnum").TextColor(tok.Text3).SingleLine().Shrink(0)
						},
					})
					if n > 0 && n != s.ListSelection && n-1 != s.ListSelection {
						col.BorderWidth(1, 0, 0, 0).BorderColor(tok.Border)
					}
				},
				OnSelect: func(n int) { e.Open, a.projectUI.InfoOpen = false, false; a.selectItem(s, s.Items[n]) },
			})
		},
		ListFooterLabel: "通用记忆分页栏",
		ListFooter: func() {
			homeText(c, projectListStatus(s), homeMeta)
			ui.Spacer(c)
			kitui.SmallButton(c, &tok.Tokens, "上一页", nil, func() { a.stepCommonKnowledge(s, -1) }).Disabled((s.CommonPageIndex == 0 && !s.CommonHasPrev) || s.Loading)
			ui.Text(c, fmt.Sprint(s.CommonPageIndex+1)).Font(fontUI).FontSize(fsCaption).FontFeatures("tnum").TextColor(tok.Text3).SingleLine()
			kitui.SmallButton(c, &tok.Tokens, "下一页", nil, func() { a.stepCommonKnowledge(s, 1) }).Disabled(!s.More || s.Loading || s.CommonNextCursor == "")
		},
		DetailPane: func() {
			if e.Open {
				a.commonKnowledgeEditor(c)
			} else {
				a.commonKnowledgeReader(c, s)
			}
		},
	})
}

// commonListQuietEmpty reports whether the list pane has nothing to show and
// the reader pane is therefore responsible for the empty-state explanation.
func (a *App) commonListQuietEmpty(s *pane) bool {
	if len(a.Config.Common) == 0 {
		return true
	}
	return s.Loaded && s.Error == "" && len(s.Items) == 0
}

func commonListPreview(i Item) string {
	if i.BodyLoaded {
		if parts, canonical := commonReadingParts(i); canonical {
			body, title := strings.TrimSpace(strings.ReplaceAll(parts.Body, "\n", " ")), strings.TrimSpace(parts.Title)
			if title != "" && body != "" {
				return "**" + strings.ReplaceAll(title, "**", "") + "**  " + body
			}
			if res := firstNonEmptyTrimmed(body, title); res != "" {
				return res
			}
		}
		if body := knowledgeCardBody(i); body != "" {
			return strings.ReplaceAll(body, "\n", " ")
		}
	}
	return firstNonEmptyTrimmed(strings.ReplaceAll(i.Preview, "\n", " "), i.Title)
}

func commonEmptyWithAction(c *ui.Context, key, message, hint string, action func()) {
	ui.Column(c).Grow(1).MinHeight(0).FillWidth().AlignItems(ui.Center).Justify(ui.Center).Gap(sp3).Padding(sp6).Children(func() {
		ui.Column(c).FillWidth().MaxHeight(200).AlignItems(ui.Center).Children(func() { kitui.EmptyState(c, &tok.Tokens, key, message, hint) })
		if action != nil {
			action()
		}
	})
}

func commonReadingParts(i Item) (CommonDraft, bool) {
	if i.Document == nil {
		return CommonDraft{}, false
	}
	d := commonDraftFor(i)
	raw, err := d.FormatDocument()
	return d, err == nil && strings.TrimSuffix(raw, "\n") == strings.TrimSuffix(i.Body, "\n")
}

func (a *App) commonKnowledgeReader(c *ui.Context, s *pane) {
	e := &a.commonEdit
	ui.Column(c).Grow(1).MinWidth(0).MinHeight(0).Background(tok.Bg).Children(func() {
		if s.Selected == nil {
			switch {
			case len(a.Config.Common) == 0:
				commonEmptyWithAction(c, "common-unconnected", "通用记忆库尚未准备", "准备后可新增个人偏好与跨项目经验，并按 Agent 开放只读权限。", func() {
					if a.Config.ProjectControl == nil {
						kitui.OutlineButton(c, &tok.Tokens, "前往设置", nil, func() { a.navigate("设置", 0) })
						return
					}
					kitui.OutlineButton(c, &tok.Tokens, "准备通用记忆", nil, func() { a.commonPage.MenuOpen = true })
				})
			case !s.Loaded && s.Error != "":
				kitui.EmptyState(c, &tok.Tokens, "common-loading", "读取失败", "")
			case !s.Loaded:
				ui.Column(c).Grow(1).MinHeight(0).FillWidth()
			case len(s.Items) > 0:
				kitui.EmptyState(c, &tok.Tokens, "common-select", "选择一条记忆", "")
			case s.Error != "":
				kitui.EmptyState(c, &tok.Tokens, "common-refresh", "未能刷新，显示上次结果", "")
			case e.Category != "" || s.Offset > 0:
				commonEmptyWithAction(c, "common-filter-empty", "当前分类没有记忆", "", func() {
					kitui.OutlineButton(c, &tok.Tokens, "显示全部", nil, func() { e.Category, s.Offset = "", 0; a.load(s) })
				})
			default:
				commonEmptyWithAction(c, "common-empty", "还没有通用记忆", "个人偏好和跨项目经验放在这里。", func() {
					if a.Config.ProjectControl != nil {
						kitui.PrimaryButton(c, &tok.Tokens, "添加记忆", func() { a.beginCommonDraft(nil) })
					}
				})
			}
			kitui.PaneFooter(c, &tok.Tokens, "通用记忆阅读栏", func() { homeText(c, "跨项目参考 · 项目明确约定优先", homeMeta) }).Padding(0, sp6)
			return
		}
		i := *s.Selected
		if e.Delete != nil && e.Delete.ID == i.ID && e.Delete.Dataset == i.Dataset {
			asking := true
			reading.ConfirmDelete(c, &tok.Tokens, &asking, i.ID, e.Busy, func() { e.Delete = nil }, func() { a.deleteCommonKnowledge(*i.Document) })
		}
		detailScrollBody(c, "common-detail-"+i.Key(), projectDetailScroll(s, i.Key()), sp6, func() {
			detailToolbarRow(c, "通用记忆内容工具栏", func() {
				agentLogo(c, recentAgentIcon(i), 18)
				v4CategoryChip(c, commonCategoryLabel(i.CommonCategory))
				row := ui.Row(c).MinWidth(0).AlignItems(ui.Center).Gap(4)
				row.Children(func() {
					ui.Text(c, displayDate(i.Date)).Font(fontUI).FontSize(fsCaption).FontFeatures("tnum").TextColor(tok.Text3).SingleLine()
					hoverCopyAction(c, row, "复制内容", func() { c.WriteClipboard(itemPresentation(i).VisibleBody); a.copyFeedback("内容") }).Disabled(!i.BodyLoaded)
				})
				v4RecallChip(c, i)
				knowledgeBasisTag(c, i)
				ui.Spacer(c)
				a.renderInfoPopoverAnchor(c, i.Key(), i)
				if a.Config.ProjectControl != nil && i.Document != nil && commonCategory(*i.Document) != "" && i.BodyLoaded {
					label := "编辑"
					if e.HasDraft() {
						label = "继续草稿"
					}
					kitui.SmallButton(c, &tok.Tokens, label, nil, func() { a.beginCommonDraft(&i) }).Disabled(e.Busy)
					kitui.DangerOutlineButton(c, &tok.Tokens, "删除", true, func() { d := *i.Document; e.Delete, e.Message = &d, "" }).Disabled(e.Busy)
				}
			})
			parts, canonical := commonReadingParts(i)
			title := projectDisplayTitle(i)
			if canonical {
				title = parts.Title
			}
			homeText(c, title, homeHeading).FontSize(fsTitle).LineHeight(1.35)
			if s.Error != "" {
				homeText(c, "内容未刷新 · "+s.Error, homeMeta)
			}
			if !i.BodyLoaded && s.Reading {
				kitui.SkeletonGroup(c, &tok.Tokens, 3, 2, false, false)
			} else if canonical {
				markdown.View(c.Key("common-body-"+i.Key()), parts.Body, a.v4MarkdownOptions(fsReading))
				if parts.Applicability != "" {
					renderDetailSection(c, "适用条件", sp2, func() {
						markdown.View(c.Key("common-conditions-"+i.Key()), parts.Applicability, a.v4MarkdownOptions(fsReading))
					})
				}
				if parts.Source != "" {
					renderDetailSection(c, "原始来源", sp2, func() {
						ui.Text(c, parts.Source).Font(fontUI).FontSize(fsFootnote).TextColor(tok.Text2).LineHeight(1.6)
					})
				}
			} else {
				markdown.View(c.Key("common-original-"+i.Key()), itemPresentation(i).VisibleBody, a.v4MarkdownOptions(fsReading))
			}
			if i.BodyTruncated {
				ui.Text(c, "正文超过 8 MiB，已截断显示").FontSize(fsCaption).TextColor(tok.Text3)
			}
		})
		a.renderDetailCopyFooter(c, "通用记忆阅读栏", "跨项目参考 · 项目明确约定优先", i.BodyLoaded, false, func() {
			c.WriteClipboard(itemPresentation(i).VisibleBody)
			a.copyFeedback("正文")
		})
	})
}

func (a *App) commonKnowledgeEditor(c *ui.Context) {
	e := &a.commonEdit
	_, h := c.Size()
	locked, gen := e.Busy, fmt.Sprint(e.Generation)
	field := func(label, helper string, ctrl func()) {
		kitui.FormField(c, &tok.Tokens, kitui.FormFieldOptions{Label: label, Helper: helper, Control: ctrl})
	}
	ui.Column(c).Grow(1).MinWidth(0).MinHeight(0).Background(tok.Bg).Children(func() {
		ui.Row(c).Label("通用记忆编辑工具栏").Height(listHeaderH).Shrink(0).Padding(0, sp10).AlignItems(ui.Center).
			BorderWidth(0, 0, 1, 0).BorderColor(tok.Border).Children(func() {
			ui.Row(c).FillWidth().MaxWidth(readerMaxW).AlignItems(ui.Center).Gap(sp3).Children(func() {
				title, catIdx := "新增通用记忆", 0
				if e.Existing != nil {
					title = "编辑通用记忆"
				}
				if e.Draft.Category == "experience" {
					catIdx = 1
				}
				ui.Text(c, title).Font(fontUI).FontSize(fsBody).FontWeight(550).TextColor(tok.Text1).SingleLine()
				ui.Spacer(c)
				catDisabled := locked || e.Existing != nil
				seg := kitui.Segmented(c, &tok.Tokens, "common-edit-category", "记忆分类", &catIdx, []string{"个人偏好", "通用经验"}, func() {
					if !catDisabled {
						e.Draft.Category = []string{"preference", "experience"}[catIdx]
					}
				})
				if catDisabled {
					seg.Disabled(true).Opacity(0.55).Tooltip("编辑已有记忆时不可切换分类")
				}
			})
		})
		ui.Scroll(c.Key("common-compact-editor")).Grow(1).MinHeight(0).TrackScroll(&a.commonPage.EditorScroll).Padding(sp6, sp10, sp8, sp10).Children(func() {
			ui.Column(c).FillWidth().MaxWidth(readerMaxW).Gap(sp5).Children(func() {
				if len(a.Config.Common) > 1 {
					homeText(c, "保存到："+e.Target.Name, homeMeta)
				}
				field("标题", "", func() {
					ui.TextInput(c.Key("common-draft-title-"+gen), &e.Draft.Title).Label("通用记忆标题").Placeholder("一句话概括这条记忆").FillWidth().Height(36).FontSize(fsBody).Disabled(locked)
				})
				field("正文", "", func() {
					ui.TextArea(c.Key("common-draft-body-"+gen), &e.Draft.Body).Label("通用记忆正文").Placeholder("写下可复用的约定或经验，支持 Markdown").FillWidth().Height(min(float32(260), max(float32(180), (h-380)/2))).FontSize(fsReading).Disabled(locked)
				})
				renderDetailSection(c, "", 0, func() {
					label := "补充适用条件与来源（可选）"
					if a.commonPage.Options {
						label = "收起补充信息"
					}
					kitui.SmallButton(c, &tok.Tokens, label, nil, func() { a.commonPage.Options = !a.commonPage.Options })
					if a.commonPage.Options {
						field("适用条件", "", func() {
							ui.TextArea(c.Key("common-draft-applicability-"+gen), &e.Draft.Applicability).Label("通用记忆适用条件").Placeholder("例如：适用于 TypeScript 项目").FillWidth().Height(72).FontSize(fsFootnote).Disabled(locked)
						})
						helper := ""
						if e.Existing != nil {
							helper = "编辑保留创建时的分类与原始来源。"
						}
						field("原始来源", helper, func() {
							ui.TextInput(c.Key("common-draft-source-"+gen), &e.Draft.Source).Label("通用记忆来源").Placeholder("可填写出处、链接或说明").FillWidth().Height(34).FontSize(fsFootnote).Disabled(locked || e.Existing != nil)
						})
					}
				})
				if e.Message != "" {
					homeText(c, e.Message, homeBody).FontSize(fsFootnote).LineHeight(1.7)
				}
			})
		})
		kitui.PaneFooter(c, &tok.Tokens, "通用记忆编辑栏", func() {
			status := "仅保存在当前编辑草稿"
			if e.Busy {
				status = "正在保存…"
			}
			homeText(c, status, homeMeta).Grow(1).MinWidth(0).MaxLines(2)
			kitui.SmallButton(c, &tok.Tokens, "放弃草稿", nil, func() { a.commonPage.Discard = true }).Disabled(e.Busy)
			kitui.OutlineButton(c, &tok.Tokens, "返回阅读", nil, func() { e.Open = false }).Disabled(e.Busy)
			_, err := e.Draft.FormatDocument()
			ui.PrimaryButton(c, "保存").OnClick(a.saveCommonKnowledge).Disabled(e.Busy || err != nil)
		}).Padding(0, sp6)
	})
	reading.ConfirmDiscard(c, &tok.Tokens, &a.commonPage.Discard, func() { a.commonPage.Discard = false; a.discardCommonDraft() })
}
