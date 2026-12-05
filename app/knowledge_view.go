package app

import (
	"fmt"
	kitui "github.com/zwhu/memlane/kit/ui"
	"strings"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/zwhu/memlane/app/reading"
)

const knowledgePreviewHeight = 56

var v4KnowledgeCategories = []string{"项目状态", "踩坑经验", "项目约定", "代码位置与关联", "代码变更", "约束条件", "其他"}

func knowledgeBasisFields(i Item) []ReadingField {
	if i.Kind != "知识" || i.Document == nil || !documentKnowledge(*i.Document) || commonCategory(*i.Document) != "" {
		return nil
	}
	basis := reading.BasisFields(documentDirectMemory(*i.Document), i.Document.Metadata)
	fields := make([]ReadingField, len(basis))
	for n, field := range basis {
		fields[n] = ReadingField(field)
	}
	return fields
}

func knowledgeCategoryLabel(i Item) string {
	if fields := knowledgeBasisFields(i); len(fields) > 0 {
		return fields[0].Value
	}
	return ""
}

func knowledgeBasis(c *ui.Context, i Item) {
	fields := knowledgeBasisFields(i)
	if len(fields) <= 1 {
		return
	}
	ui.Column(c.Key("knowledge-basis-"+i.Key())).FillWidth().Gap(8).Margin(sp4, 0, 0, 0).Padding(sp4, 0, 0, 0).BorderWidth(1, 0, 0, 0).BorderColor(tok.Border).Children(func() {
		ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(sp2).Children(func() {
			ui.Icon(c, kitui.IconInfo).FontSize(14).TextColor(tok.Text3).Shrink(0)
			ui.Text(c, "记忆点").Font(fontUI).FontSize(fsFootnote).FontWeight(600).TextColor(tok.Text1)
		})
		var missing []string
		for _, field := range fields[1:] {
			if field.Value == "未记录" {
				missing = append(missing, strings.TrimPrefix(field.Name, "具体"))
				continue
			}
			text := field.Value
			if field.Name == "学习情境" {
				text = "学习情境：" + text
			}
			homeText(c, text, homeBody).MinWidth(0)
		}
		if len(missing) > 0 {
			homeText(c, strings.Join(missing, "、")+"未记录", homeMeta)
		}
	})
}

func knowledgeBasisTag(c *ui.Context, i Item) {
	if cat := knowledgeCategoryLabel(i); cat != "" {
		v4CategoryChip(c, cat)
	}
}

func (a *App) knowledgeCategoryCounts(s *pane) (int, map[string]int) {
	counts := s.Knowledge.ServerCategoryCounts
	if counts == nil {
		counts = map[string]int{}
	}
	return s.Knowledge.ServerBaseTotal, counts
}

func (a *App) reorderKnowledge(s *pane) {
	s.ListScroll.Y, s.Knowledge.NextCursor = 0, ""
	s.Knowledge.Columns = map[string]int{}
	a.loadKnowledgeFeed(s)
}

func (a *App) knowledgeFilterBar(c *ui.Context, s *pane) {
	ui.Column(c).FillWidth().Padding(sp3, sp4, sp2, sp4).Gap(sp2).Shrink(0).Children(func() {
		ui.Row(c).FillWidth().MinWidth(0).AlignItems(ui.Center).Gap(sp2).Children(func() {
			ui.Row(c).Grow(1).MinWidth(0).AlignItems(ui.Center).Gap(sp2).Children(func() {
				catValue := s.Knowledge.CategoryFilter
				if catValue == "" {
					catValue = "全部"
				}
				total, counts := a.knowledgeCategoryCounts(s)
				kitui.DropdownButton(c, &tok.Tokens, "knowledge-category-btn", "记忆分类筛选", "分类", catValue, s.Knowledge.CategoryFilter != "").Shrink(1).MinWidth(0).PopoverMenuButton(func(m *ui.Menu) {
					check := func(lbl string, active bool) string {
						if active {
							return "✓ " + lbl
						}
						return lbl
					}
					if m.Item(check(fmt.Sprintf("全部 (%d)", total), s.Knowledge.CategoryFilter == "")).Chosen() {
						s.Knowledge.CategoryFilter = ""
						a.reorderKnowledge(s)
					}
					m.Separator()
					for _, cat := range v4KnowledgeCategories {
						if m.Item(check(fmt.Sprintf("%s (%d)", cat, counts[cat]), s.Knowledge.CategoryFilter == cat)).Chosen() {
							s.Knowledge.CategoryFilter = cat
							a.reorderKnowledge(s)
						}
					}
				})
			})
			sortLabel := "按时间"
			if s.Knowledge.SortByRecalls {
				sortLabel = "按召回次数"
			}
			kitui.DropdownButton(c, &tok.Tokens, "knowledge-sort-btn", "记忆排序", "", sortLabel, false).Tooltip("按时间或已记录的检索命中次数排序").PopoverMenuButton(func(m *ui.Menu) {
				tLbl, rLbl := "按时间", "按召回次数"
				if !s.Knowledge.SortByRecalls {
					tLbl = "✓ " + tLbl
				} else {
					rLbl = "✓ " + rLbl
				}
				if m.Item(tLbl).Chosen() {
					s.Knowledge.SortByRecalls = false
					a.reorderKnowledge(s)
				}
				if !s.Knowledge.CountsLoaded {
					rLbl += "（暂不可用）"
				}
				item := m.Item(rLbl)
				if !s.Knowledge.CountsLoaded {
					item.Disabled(true)
				} else if item.Chosen() {
					s.Knowledge.SortByRecalls = true
					a.reorderKnowledge(s)
				}
			})
		})
		if len(s.Knowledge.RecallFilter) > 0 {
			ui.Row(c).FillWidth().Padding(8, sp2, 8, sp3).Radius(radius).Background(tok.AccentSofter).AlignItems(ui.Center).Gap(sp2).Children(func() {
				ui.Icon(c, kitui.IconRecall).FontSize(13).TextColor(tok.Accent).Shrink(0)
				ui.Text(c, fmt.Sprintf("本次召回 · %d 条", len(s.Knowledge.RecallFilter))).Font(fontUI).FontSize(fsFootnote).FontWeight(600).TextColor(tok.Accent).SingleLine()
				if s.Loaded && !s.Loading {
					if missing := len(s.Knowledge.RecallFilter) - s.Knowledge.TotalFiltered; missing > 0 && s.Knowledge.CategoryFilter == "" {
						homeText(c, fmt.Sprintf("%d 条暂不可用", missing), homeMeta)
					}
				}
				ui.Spacer(c)
				kitui.TextButton(c, &tok.Tokens, "显示全部记忆", func() {
					clearRecallFilter(s)
					a.reorderKnowledge(s)
				})
				kitui.TextButton(c, &tok.Tokens, "返回动态", func() { a.navigate("总览", 0) })
			})
		}
		if s.Knowledge.CountsError != "" {
			ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(sp2).Children(func() {
				homeText(c, "已记录的检索命中次数读取失败", homeMeta)
				kitui.TextButton(c, &tok.Tokens, "重试", func() { a.loadKnowledgeFeed(s) })
				if s.Knowledge.SortByRecalls {
					kitui.TextButton(c, &tok.Tokens, "改按时间", func() { s.Knowledge.SortByRecalls = false; a.reorderKnowledge(s) })
				}
			})
		}
	})
}

func (a *App) knowledgePage(c *ui.Context, s *pane) {
	if !s.Knowledge.Initialized {
		a.loadKnowledgeFeed(s)
	}
	if s.More && s.Loaded && s.ListScroll.MaxY > 0 && s.ListScroll.Y >= s.ListScroll.MaxY-160 {
		a.appendKnowledgeBatch(s)
	}
	if s.Knowledge.HasPrev && s.ListScroll.Y > 160 {
		s.Knowledge.AutoPrependArmed = true
	}
	if s.Knowledge.HasPrev && s.Knowledge.AutoPrependArmed && !s.Knowledge.Prepending && s.Loaded && s.RevealItem == "" && s.ListScroll.MaxY > 0 && s.ListScroll.Y <= 120 {
		s.Knowledge.AutoPrependArmed = false
		a.prependKnowledgeBatchWithReveal(s, false)
	}
	readingSplit(c, "project-reading-split", &a.layout.ProjectListWidth, func() {
		ui.Column(c.Key("knowledge-list-pane")).Fill().Background(tok.Bg).Children(func() {
			a.projectNavigation(c)
			ui.Column(c.Key("knowledge-list-body")).Grow(1).MinHeight(0).FillWidth().Children(func() {
				a.knowledgeFilterBar(c, s)
				if s.Knowledge.PendingChange.DocID != "" {
					reading.CatalogUpdateBanner(c, &tok.Tokens, func() {
						kitui.TextButton(c, &tok.Tokens, "查看记忆", func() { a.requestKnowledgeFeed(s, knowledgeOpenChange) })
					})
				}
				if s.Knowledge.HasPrev {
					ui.Row(c.Key("knowledge-prev-window-banner")).FillWidth().Padding(sp1, sp4).Gap(sp2).AlignItems(ui.Center).Background(tok.Fill1).Shrink(0).Children(func() {
						if s.Knowledge.Prepending {
							homeText(c, "正在加载上一批记忆…", homeMeta)
						} else {
							homeText(c, "上方仍有更近的记忆", homeMeta)
							ui.Spacer(c)
							kitui.TextButton(c, &tok.Tokens, "加载上一批", func() { a.prependKnowledgeBatchWithReveal(s, true) })
						}
					})
				}
				renderReadingErrorRow(c, s.Error, "重试读取记忆", func() { a.loadKnowledgeFeed(s) })
				ui.Column(c.Key("knowledge-list-viewport")).Grow(1).MinHeight(0).FillWidth().Clip().Children(func() { a.knowledgeList(c, s) })
			})
			renderReadingCountFooter(c, "记忆加载状态", len(s.Items), s.Knowledge.TotalFiltered, s.Loaded, s.More, false, false)
		})
	}, func() { a.projectDetail(c, s) })
}

func (a *App) knowledgeList(c *ui.Context, s *pane) {
	emptyLabel := "此项目暂无记忆"
	if len(s.Knowledge.RecallFilter) > 0 {
		emptyLabel = "本次召回的记忆暂不可用"
	} else if s.Knowledge.CategoryFilter != "" {
		emptyLabel = "没有符合筛选条件的记忆"
	}
	run := s.Knowledge.ListEnter
	a.renderReadingList(c, s, readingListSpec{
		ListKey:      "knowledge-list-" + a.routeKey(),
		ThemeKey:     fmt.Sprintf("knowledge-list-content-%d", run),
		ListLabel:    "记忆列表",
		EmptyKey:     "knowledge-empty",
		EmptyTitle:   emptyLabel,
		EnterRun:     run,
		UseColdStart: true,
		RenderSkeleton: func() {
			ui.Column(c).Grow(1).MinHeight(0).Padding(sp1, sp2, sp3, sp2).Gap(sp1).Label("正在读取记忆…").Children(func() {
				for range 5 {
					ui.Column(c).FillWidth().Padding(sp3).Gap(sp2).Children(func() {
						ui.Column(c).FillWidth().MinHeight(knowledgePreviewHeight).Gap(sp2).Children(func() {
							ui.Box(c).FillWidth().Height(fsFootnote).Radius(radiusSmall).Background(tok.Fill2)
							ui.Box(c).FillWidth().MaxWidth(240).Height(fsFootnote).Radius(radiusSmall).Background(tok.Fill2)
						})
						ui.Box(c).Width(140).Height(fsHeading).Radius(radiusSmall).Background(tok.Fill1)
					})
				}
			})
		},
		SelectedIndex: func() int {
			listSelected := s.Selected
			if sourceSession(s) && len(s.History) > 0 {
				listSelected = &s.History[len(s.History)-1]
			}
			for n, item := range s.Items {
				if listSelected != nil && listSelected.Key() == item.Key() {
					return n
				}
			}
			return -1
		},
		RowLabel: func(n int) string {
			if body := knowledgeCardBody(s.Items[n]); body != "" {
				return body
			}
			if preview := strings.TrimSpace(s.Items[n].Preview); preview != "" {
				return preview
			}
			return s.Items[n].Title
		},
		RenderRow: func(n int) { a.knowledgeListItem(c, s, s.Items[n], n, n == s.ListSelection) },
		OnSelect: func(n int) {
			a.projectUI.InfoOpen, s.History = false, nil
			a.selectItem(s, s.Items[n])
		},
	})
}

func (a *App) knowledgeListItem(c *ui.Context, s *pane, i Item, index int, selected bool) {
	col := ui.Column(c.Key("kitem-" + i.Key())).FillWidth().MinWidth(0).Padding(sp3).Gap(sp2)
	if time.Since(s.Knowledge.ListEnterAt) < kitui.Smooth.Spring.Duration && !s.Knowledge.Appending && !s.Knowledge.Prepending {
		a.poseEnter.ColdStartStaggerEnter(c, col, "kitem-"+i.Key(), index, s.Knowledge.ListEnter, false)
	}
	col.Children(func() {
		a.knowledgeListPreview(c, s, i)
		ui.Row(c).FillWidth().MinWidth(0).AlignItems(ui.Center).Gap(sp2).Children(func() {
			ui.Row(c).Grow(1).MinWidth(0).Clip().AlignItems(ui.Center).Gap(sp2).Children(func() {
				agentLogo(c, recentAgentIcon(i), 16).Shrink(0).Tooltip("来源 Agent：" + sourceAgentName(i))
				v4RecallChip(c, i)
				if cat := knowledgeCategoryLabel(i); cat != "" {
					v4CategoryChip(c, cat).Shrink(1).MinWidth(0)
				}
			})
			ui.Text(c, knowledgeDateLabel(i)).Font(fontUI).FontSize(fsCaption).FontFeatures("tnum").TextColor(tok.Text3).SingleLine().Shrink(0)
		})
	})
}

func (a *App) knowledgeListPreview(c *ui.Context, s *pane, i Item) {
	slot := ui.Column(c.Key("knowledge-card-preview")).FillWidth().MinWidth(0)
	preview := strings.TrimSpace(i.Preview)
	if !i.BodyLoaded && (preview == "" || (i.Document != nil && readableDocumentTitle(*i.Document) == "")) {
		slot.MinHeight(knowledgePreviewHeight)
	}
	slot.Children(func() {
		switch {
		case i.ReadingState == "failed" || i.ReadingState == "unavailable":
			homeText(c, "记忆暂不可读", homeMeta)
			projectLink(c, "重试读取正文", func() { a.selectItem(s, i) })
		case i.BodyLoaded:
			kitui.InlineMarkdown(c, &tok.Tokens, knowledgeCardBody(i), fsFootnote, 400, 1.55, tok.Text1).MaxLines(knowledgePreviewLines)
		case preview != "":
			kitui.InlineMarkdown(c, &tok.Tokens, preview, fsFootnote, 400, 1.55, tok.Text1).MaxLines(knowledgePreviewLines)
		case strings.TrimSpace(i.Title) != "":
			kitui.InlineMarkdown(c, &tok.Tokens, i.Title, fsFootnote, 400, 1.55, tok.Text2).MaxLines(knowledgePreviewLines)
		default:
			slot.Gap(sp2)
			ui.Box(c).FillWidth().Height(fsFootnote).Radius(radiusSmall).Background(tok.Fill2)
			ui.Box(c).Width(180).Height(fsCaption).Radius(radiusSmall).Background(tok.Fill1)
		}
	})
}

func (a *App) closeKnowledgeDetail(s *pane) {
	s.Knowledge.Detail, a.projectUI.InfoOpen, s.History = false, false, nil
	if s.HomeAnchor != nil {
		s.HomeAnchor = nil
		a.loadKnowledgeFeed(s)
	}
}
