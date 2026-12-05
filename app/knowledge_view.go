package app

import (
	"fmt"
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
			ui.Icon(c, v4IconInfo).FontSize(14).TextColor(tok.Text3).Shrink(0)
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

func sortKnowledgeRows(rows []Item, byRecalls bool) {
	reading.SortByRecalls(rows, byRecalls, Item.Key, func(i Item) string { return i.Date }, func(i Item) int64 {
		if i.RecallStats == nil {
			return -1
		}
		return i.RecallStats.Count
	})
}

func (a *App) knowledgeBaseRows(s *pane) []Item {
	rows := s.Knowledge.Catalog
	if len(rows) == 0 && len(s.Items) > 0 {
		rows = s.Items
	}
	return reading.FilterKnowledge(rows, reading.KnowledgeFilter{RecallFilter: s.Knowledge.RecallFilter},
		func(i Item) string { return i.ID }, knowledgeCategoryLabel)
}

func (a *App) filteredKnowledgeCatalog(s *pane) []Item {
	return reading.FilterKnowledge(a.knowledgeBaseRows(s), reading.KnowledgeFilter{CategoryFilter: s.Knowledge.CategoryFilter},
		func(i Item) string { return i.ID }, knowledgeCategoryLabel)
}

func (a *App) knowledgeCategoryCounts(s *pane) (int, map[string]int) {
	if s.Knowledge.V2Mode {
		counts := s.Knowledge.ServerCategoryCounts
		if counts == nil {
			counts = map[string]int{}
		}
		return s.Knowledge.ServerBaseTotal, counts
	}
	base, counts := a.knowledgeBaseRows(s), map[string]int{}
	for _, row := range base {
		if cat := knowledgeCategoryLabel(row); cat != "" {
			counts[cat]++
		}
	}
	return len(base), counts
}

func (a *App) reorderKnowledge(s *pane) {
	if s.Knowledge.V2Mode {
		s.ListScroll.Y, s.Knowledge.NextCursor, s.Knowledge.RecallOrderPending = 0, "", false
		s.Knowledge.Columns = map[string]int{}
		a.loadKnowledgeFeed(s)
		return
	}
	a.startKnowledgeListEntrance(s)
	a.reorderKnowledgeRange(s, knowledgeBatch, true)
}

func (a *App) reorderKnowledgeRange(s *pane, limit int, resetScroll bool) {
	before := map[string]Item{}
	for _, row := range s.Items {
		before[row.Key()] = row
	}
	sortKnowledgeRows(s.Knowledge.Catalog, s.Knowledge.SortByRecalls)
	rows := a.filteredKnowledgeCatalog(s)
	s.Items = append([]Item(nil), rows[:min(limit, len(rows))]...)
	for n, row := range s.Items {
		if old, ok := before[row.Key()]; ok {
			s.Items[n].Body, s.Items[n].BodyLoaded, s.Items[n].ReadingState = old.Body, old.BodyLoaded, old.ReadingState
		}
	}
	s.More = len(s.Items) < len(rows)
	if resetScroll {
		s.ListScroll.Y = 0
		if len(s.Items) > 0 {
			s.WidgetList.ScrollTo(0, ui.Start)
		}
	}
	s.Knowledge.RecallOrderPending, s.Knowledge.Columns = false, map[string]int{}
	a.hydrateKnowledgeCards(s)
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
				v4DropdownButton(c, "knowledge-category-btn", "记忆分类筛选", "分类", catValue, s.Knowledge.CategoryFilter != "").Shrink(1).MinWidth(0).PopoverMenuButton(func(m *ui.Menu) {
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
			v4DropdownButton(c, "knowledge-sort-btn", "记忆排序", "", sortLabel, false).Tooltip("按时间或已记录的检索命中次数排序").PopoverMenuButton(func(m *ui.Menu) {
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
				ui.Icon(c, v4IconRecall).FontSize(13).TextColor(tok.Accent).Shrink(0)
				ui.Text(c, fmt.Sprintf("本次召回 · %d 条", len(s.Knowledge.RecallFilter))).Font(fontUI).FontSize(fsFootnote).FontWeight(600).TextColor(tok.Accent).SingleLine()
				if s.Loaded && !s.Loading {
					shown := s.Knowledge.TotalFiltered
					if !s.Knowledge.V2Mode {
						shown = len(a.filteredKnowledgeCatalog(s))
					}
					if missing := len(s.Knowledge.RecallFilter) - shown; missing > 0 && s.Knowledge.CategoryFilter == "" {
						homeText(c, fmt.Sprintf("%d 条暂不可用", missing), homeMeta)
					}
				}
				ui.Spacer(c)
				homeLink(c, "显示全部记忆", func() {
					s.Knowledge.RecallFilter, s.Knowledge.RecallAgentID, s.Knowledge.RecallEventID = nil, "", ""
					a.reorderKnowledge(s)
				})
				homeLink(c, "返回动态", func() { a.navigate("总览", 0) })
			})
		}
		if s.Knowledge.CountsError != "" {
			ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(sp2).Children(func() {
				homeText(c, "已记录的检索命中次数读取失败", homeMeta)
				homeLink(c, "重试", func() { a.loadKnowledgeFeed(s) })
				if s.Knowledge.SortByRecalls {
					homeLink(c, "改按时间", func() { s.Knowledge.SortByRecalls = false; a.reorderKnowledge(s) })
				}
			})
		}
	})
}

func (a *App) knowledgePage(c *ui.Context, s *pane) {
	if !s.Knowledge.Initialized {
		a.loadKnowledgeFeed(s)
	}
	if s.titleCtx != nil && s.titleCtx.Err() != nil {
		for n := range s.Items {
			if s.Items[n].ReadingState == "pending" {
				s.Items[n].ReadingState = ""
			}
		}
		a.hydrateKnowledgeCards(s)
	}
	if !s.Knowledge.V2Mode {
		a.loadKnowledgeCardRecalls(s)
		if s.Knowledge.RecallOrderPending && s.ListScroll.Y <= 0 {
			a.reorderKnowledgeRange(s, max(knowledgeBatch, len(s.Items)), false)
		}
	}
	ready := true
	if !s.Knowledge.V2Mode {
		for _, i := range s.Items {
			if !i.BodyLoaded && i.Preview == "" && i.ReadingState != "failed" && i.ReadingState != "unavailable" {
				ready = false
			}
		}
	}
	if s.More && s.Loaded && ready && s.ListScroll.MaxY > 0 && s.ListScroll.Y >= s.ListScroll.MaxY-160 {
		a.appendKnowledgeBatch(s)
	}
	if s.Knowledge.V2Mode && s.Knowledge.HasPrev && s.ListScroll.Y > 160 {
		s.Knowledge.AutoPrependArmed = true
	}
	if s.Knowledge.V2Mode && s.Knowledge.HasPrev && s.Knowledge.AutoPrependArmed && !s.Knowledge.Prepending && s.Loaded && s.RevealItem == "" && s.ListScroll.MaxY > 0 && s.ListScroll.Y <= 120 {
		s.Knowledge.AutoPrependArmed = false
		a.prependKnowledgeBatchWithReveal(s, false)
	}
	readingSplit(c, "project-reading-split", &a.layout.ProjectListWidth, func() {
		ui.Column(c.Key("knowledge-list-pane")).Fill().Background(tok.Bg).Children(func() {
			ui.Row(c.Key("project-view-navigation")).Label("项目列表头部").Height(listHeaderH).Shrink(0).Padding(0, sp4).BorderWidth(0, 0, 1, 0).BorderColor(tok.Border).AlignItems(ui.Center).Children(func() {
				a.projectTabs(c)
				ui.Spacer(c)
			})
			ui.Column(c.Key("knowledge-list-body")).Grow(1).MinHeight(0).FillWidth().Children(func() {
				a.knowledgeFilterBar(c, s)
				if s.Knowledge.PendingChange.DocID != "" {
					reading.CatalogUpdateBanner(c, &tok.Tokens, func() {
						homeLink(c, "查看记忆", func() { a.requestKnowledgeFeed(s, knowledgeOpenChange) })
					})
				}
				if s.Knowledge.V2Mode && s.Knowledge.HasPrev {
					ui.Row(c.Key("knowledge-prev-window-banner")).FillWidth().Padding(sp1, sp4).Gap(sp2).AlignItems(ui.Center).Background(tok.Fill1).Shrink(0).Children(func() {
						if s.Knowledge.Prepending {
							homeText(c, "正在加载上一批记忆…", homeMeta)
						} else {
							homeText(c, "上方仍有更近的记忆", homeMeta)
							ui.Spacer(c)
							homeLink(c, "加载上一批", func() { a.prependKnowledgeBatchWithReveal(s, true) })
						}
					})
				}
				if s.Error != "" {
					ui.Row(c).Padding(sp1, sp4).Gap(sp2).AlignItems(ui.Center).Shrink(0).Children(func() {
						homeText(c, "读取未完成 · "+s.Error, homeMeta).MaxLines(2)
						projectLink(c, "重试读取记忆", func() { a.loadKnowledgeFeed(s) })
					})
				}
				ui.Column(c.Key("knowledge-list-viewport")).Grow(1).MinHeight(0).FillWidth().Clip().Children(func() { a.knowledgeList(c, s) })
			})
			totalFiltered := s.Knowledge.TotalFiltered
			if !s.Knowledge.V2Mode {
				totalFiltered = len(a.filteredKnowledgeCatalog(s))
			}
			appFooter(c, "记忆加载状态").Padding(0, sp4).Children(func() {
				if s.Loaded || len(s.Items) > 0 {
					homeText(c, fmt.Sprintf("已载入 %d 项", len(s.Items)), homeMeta)
				}
				ui.Spacer(c)
				switch {
				case !s.Loaded:
				case s.More:
					homeText(c, fmt.Sprintf("共 %d 条 · 向下滚动加载", totalFiltered), homeMeta)
				case totalFiltered > 0:
					homeText(c, fmt.Sprintf("共 %d 条", totalFiltered), homeMeta)
				}
			})
		})
	}, func() { a.projectDetail(c, s) })
}

func (a *App) knowledgeList(c *ui.Context, s *pane) {
	if !s.Loaded && s.Loading && len(s.Items) == 0 {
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
		return
	}
	if s.Loaded && s.Error == "" && len(s.Items) == 0 {
		label := "此项目暂无记忆"
		if len(s.Knowledge.RecallFilter) > 0 {
			label = "本次召回的记忆暂不可用"
		} else if s.Knowledge.CategoryFilter != "" {
			label = "没有符合筛选条件的记忆"
		}
		v4EmptyState(c, "knowledge-empty", label, "")
		return
	}
	s.ListSelection = -1
	listSelected := s.Selected
	if sourceSession(s) && len(s.History) > 0 {
		listSelected = &s.History[len(s.History)-1]
	}
	for n, item := range s.Items {
		if listSelected != nil && listSelected.Key() == item.Key() {
			s.ListSelection = n
			break
		}
	}
	s.WidgetList.Key = func(n int) any { return s.Items[n].Key() }
	s.WidgetList.KeepOffset = true
	s.WidgetList.Label = func(n int) string {
		if body := knowledgeCardBody(s.Items[n]); body != "" {
			return body
		}
		if preview := strings.TrimSpace(s.Items[n].Preview); preview != "" {
			return preview
		}
		return s.Items[n].Title
	}
	s.WidgetList.Selected = &s.ListSelection
	if s.Selected != nil && s.RevealItem == s.Selected.Key() && s.ListSelection >= 0 {
		s.WidgetList.ScrollTo(s.ListSelection, ui.Center)
		s.RevealItem = ""
	}
	run := s.Knowledge.ListEnter
	list := ui.Themed(c.Key(fmt.Sprintf("knowledge-list-content-%d", run)), listTheme).Grow(1).MinHeight(0).FillWidth().Background(ui.Transparent)
	a.v4ColdStartPageEnter(c, list, "knowledge-list-content", run)
	list.Children(func() {
		ui.List(c.Key("knowledge-list-"+a.routeKey()), &s.WidgetList, len(s.Items), func(n int) {
			a.knowledgeListItem(c, s, s.Items[n], n, n == s.ListSelection)
		}).Label("记忆列表").Grow(1).MinHeight(0).TrackScroll(&s.ListScroll).Padding(sp1, sp2, sp3, sp2).Gap(4).OnChange(func() {
			if s.ListSelection < 0 || s.ListSelection >= len(s.Items) {
				return
			}
			a.projectUI.InfoOpen, s.History = false, nil
			a.selectItem(s, s.Items[s.ListSelection])
		})
	})
}

func (a *App) knowledgeListItem(c *ui.Context, s *pane, i Item, index int, selected bool) {
	col := ui.Column(c.Key("kitem-" + i.Key())).FillWidth().MinWidth(0).Padding(sp3).Gap(sp2)
	if time.Since(s.Knowledge.ListEnterAt) < v4Smooth.Spring.Duration && !s.Knowledge.Appending && !s.Knowledge.Prepending {
		a.v4ColdStartStaggerEnter(c, col, "kitem-"+i.Key(), index, s.Knowledge.ListEnter, false)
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
	if !i.BodyLoaded && (preview == "" || (s.Knowledge.V2Mode && i.Document != nil && readableDocumentTitle(*i.Document) == "")) {
		slot.MinHeight(knowledgePreviewHeight)
	}
	slot.Children(func() {
		switch {
		case i.ReadingState == "failed" || i.ReadingState == "unavailable":
			homeText(c, "记忆暂不可读", homeMeta)
			projectLink(c, "重试读取正文", func() {
				for n, row := range s.Items {
					if row.Key() == i.Key() {
						s.Items[n].ReadingState = ""
					}
				}
				a.hydrateKnowledgeCards(s)
			})
		case i.BodyLoaded:
			v4InlineMarkdown(c, knowledgeCardBody(i), fsFootnote, 400, 1.55, tok.Text1).MaxLines(knowledgePreviewLines)
		case preview != "":
			v4InlineMarkdown(c, preview, fsFootnote, 400, 1.55, tok.Text1).MaxLines(knowledgePreviewLines)
		case strings.TrimSpace(i.Title) != "":
			v4InlineMarkdown(c, i.Title, fsFootnote, 400, 1.55, tok.Text2).MaxLines(knowledgePreviewLines)
		default:
			slot.Gap(sp2)
			ui.Box(c).FillWidth().Height(fsFootnote).Radius(radiusSmall).Background(tok.Fill2)
			ui.Box(c).Width(180).Height(fsCaption).Radius(radiusSmall).Background(tok.Fill1)
		}
	})
}

func (a *App) knowledgeDialog(c *ui.Context) {}

func (a *App) closeKnowledgeDetail(s *pane) {
	s.Knowledge.Detail, a.projectUI.InfoOpen, s.History = false, false, nil
	if s.HomeAnchor != nil {
		s.HomeAnchor = nil
		a.loadKnowledgeFeed(s)
	}
}
