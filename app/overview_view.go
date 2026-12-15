package app

import (
	"fmt"
	"strings"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/zwhu/memlane/app/shell"
	kitui "github.com/zwhu/memlane/kit/ui"
)

func (a *overviewPage) RenderHome(c *ui.Context) {
	tok, v, now := a.tokens(), a.State, time.Now()
	if !a.windowHidden() {
		midnight := time.Date(now.Year(), now.Month(), now.Day()+1, 0, 0, 0, 0, now.Location())
		c.After(max(midnight.Sub(now), 500*time.Millisecond))
	}
	ui.Column(c).Grow(1).MinHeight(0).FillWidth().AlignItems(ui.Center).Children(func() {
		page := ui.Column(c.Key(fmt.Sprintf("overview-page-%d", v.PageRun))).Grow(1).MinHeight(0).FillWidth().MaxWidth(1040).Padding(0, sp8).Font(kitui.FontUI).FontWeight(400)
		a.pageEnter(c, page, "overview-page", v.PageRun)
		page.Children(func() {
			if a.app != nil {
				a.app.overviewTopBanners(c)
			}
			if _, err, ready := a.FirstUseDays(now); ready && err != nil && !a.setupOnly() {
				kitui.Text(c, tok, "使用时间暂不可用。", homeAction).Margin(0, 0, sp2, 0)
			}
			if v.Error != "" {
				prefix := "统计读取失败 · "
				if v.Loaded {
					prefix = "未能刷新，显示上次统计 · "
				}
				ui.Row(c).Gap(sp2).AlignItems(ui.Center).Margin(0, 0, sp2, 0).Children(func() {
					kitui.Text(c, tok, prefix+v.Error, homeBody)
					kitui.TextButton(c, tok, "重试读取统计", a.reload)
				})
			}
			if v.Snapshot.RawError != "" {
				ui.Row(c).Gap(sp2).AlignItems(ui.Center).Margin(0, 0, sp2, 0).Children(func() {
					kitui.Text(c, tok, "原始记录统计暂不可用 · "+v.Snapshot.RawError, homeAction)
					kitui.TextButton(c, tok, "重试读取记录统计", a.reload)
				})
			}
			a.RenderHeatmap(c, now)
			ui.Row(c).Key("overview-paired-sections").Grow(1).MinHeight(0).FillWidth().AlignItems(ui.Stretch).Children(func() {
				ui.Column(c).Key("overview-knowledge-section").Width(0).Grow(1.6).MinWidth(0).MinHeight(0).Padding(sp4, sp6, 0, 0).BorderWidth(0, 1, 0, 0).BorderColor(tok.Border).Gap(sp2).Children(func() {
					ui.Row(c).Height(28).Shrink(0).AlignItems(ui.Center).Children(func() {
						title := "最近记忆"
						if v.Day != "" {
							dayCount := len(a.KnowledgeRows(now))
							if dayCount == 0 && v.V2DayBuckets[v.Day] > 0 {
								dayCount = v.V2DayBuckets[v.Day]
							}
							title = fmt.Sprintf("%s · %d 条记忆", v.Day, dayCount)
						}
						kitui.Text(c, tok, title, homeHeading)
						ui.Spacer(c)
						if v.Day != "" {
							kitui.TextButton(c, tok, "返回最近记忆", func() { a.SelectDay("") })
						}
					})
					a.RenderKnowledge(c, now)
					if v.Loaded && v.Day != "" {
						displayed, total := len(a.DisplayedRows(now)), len(a.KnowledgeRows(now))
						ui.Row(c).AlignItems(ui.Center).Gap(sp2).Padding(sp2, 0, sp3, 0).Shrink(0).Children(func() {
							kitui.Text(c, tok, fmt.Sprintf("已显示 %d 条，共 %d 条", displayed, total), homeReadableMeta)
							ui.Spacer(c)
							if total > 20 && !v.ShowAllForDay {
								kitui.TextButton(c, tok, "显示全部", func() { v.ShowAllForDay = true })
							}
						})
					}
				})
				ui.Column(c).Key("overview-activity-section").Width(0).Grow(1).MinWidth(280).MinHeight(0).Padding(sp4, 0, 0, sp6).Gap(sp2).Children(func() {
					ui.Row(c).Height(28).Shrink(0).AlignItems(ui.Center).Children(func() {
						kitui.Text(c, tok, "近期动态", homeHeading)
						ui.Spacer(c)
						a.activityTabs(c)
					})
					a.RenderActivities(c, now)
				})
			})
		})
	})
	a.RenderFailureDialog(c)
}

func (a *overviewPage) knowledgeRow(c *ui.Context, now time.Time, i Item, idx int, prevHovered bool) bool {
	tok, v := a.tokens(), a.State
	row := ui.ButtonBase(c.Key(fmt.Sprintf("recent-%d-%s", v.KnowledgeRun, i.Key()))).Role(ui.RoleButton).Cursor(ui.CursorPointer).
		Label(i.Title).FillWidth().Justify(ui.Start).AlignItems(ui.Center).MinHeight(rowHeight2).Padding(sp2, sp2).Radius(radius).Gap(sp3).BorderWidth(0)
	hovered, hoverBg := row.Hovered(), tok.BgElevated
	if tok.Dark {
		hoverBg = tok.Fill1
	}
	row.Background(kitui.HoverColor(row, "knowledge-surface", ui.Transparent, hoverBg))
	if hovered {
		row.Shadow(0, 2, 10, 0, tok.ShadowLift)
	}
	a.staggerEnter(c, row, "recent-"+i.Key(), idx, v.KnowledgeRun, true)
	if idx > 0 && !hovered && !prevHovered {
		row.DrawOver(func(p *ui.Painter, r ui.Rect) {
			p.Fill(ui.Rect{X: r.X + 42, Y: r.Y, W: max(0, r.W-50), H: 1}, tok.Border, 0)
		})
	}
	row.Children(func() {
		ui.Column(c).Size(22, 22).Shrink(0).AlignItems(ui.Center).Justify(ui.Center).Children(func() {
			if a.app != nil {
				agentLogo(c, recentAgentIcon(i), 20)
			} else {
				ui.Icon(c, kitui.IconDoc).FontSize(20).TextColor(tok.Text3)
			}
		})
		ui.Column(c).Gap(sp1).Grow(1).MinWidth(0).Children(func() {
			if a.app != nil && i.ReadingState != "ready" && i.Preview == "" && (i.Document == nil || readableDocumentTitle(*i.Document) == "") {
				ui.Column(c).FillWidth().MinHeight(32).Justify(ui.Center).Gap(sp2).Children(func() {
					ui.Box(c).FillWidth().Height(12).Radius(radiusSmall).Background(tok.Fill2)
					ui.Box(c).Width(220).Height(12).Radius(radiusSmall).Background(tok.Fill1)
				})
			} else {
				prev := knowledgePreview(i.Title)
				kitui.InlineMarkdown(c, tok, prev, fsBody, 500, 1.45, tok.Text1).FillWidth().MinWidth(0).MaxLines(1).Tooltip(stripInlineBackticks(prev))
			}
			date, ok := a.date(i, now.Location())
			if !ok {
				date = "来源日期未知"
			}
			ui.Row(c).FillWidth().MinWidth(0).AlignItems(ui.Center).Gap(sp2).Children(func() {
				source := a.sourceName(i)
				kitui.Text(c, tok, middleProjectName(source), homeReadableMeta).Tooltip("所属项目：" + source).MaxLines(1)
				if a.app != nil {
					v4ListRecallChip(c, i)
					knowledgeBasisTag(c, i)
				}
				ui.Spacer(c)
				kitui.Text(c, tok, date, homeReadableMeta).FontFeatures("tnum").SingleLine().Shrink(0)
			})
		})
		chevColor := tok.Text4.Alpha(0)
		if hovered {
			chevColor = tok.Text4
		}
		ui.Icon(c, kitui.IconChev).FontSize(13).TextColor(row.AnimateColor("chev-col", chevColor, kitui.Fast)).Shrink(0)
	}).OnClick(func() { a.openItem(i) })
	return hovered
}

func (a *overviewPage) RenderKnowledge(c *ui.Context, now time.Time) {
	tok, v, rows := a.tokens(), a.State, a.DisplayedRows(now)
	ui.Scroll(c.Key("overview-knowledge")).Label("最近记忆内容").Grow(1).MinHeight(0).FillWidth().TrackScroll(&v.KnowledgeScroll).BorderWidth(0).Radius(0).Background(tok.Bg).Padding(0, 0, sp4, 0).DrawOver(scrollFadeOver(tok.Bg, &v.KnowledgeScroll)).Children(func() {
		if !v.Loaded && v.Loading && len(rows) == 0 {
			loadingRows(c, tok, "正在读取记忆", false)
			return
		}
		prevHovered := false
		for index, item := range rows {
			prevHovered = a.knowledgeRow(c, now, item, index, prevHovered)
		}
		if len(rows) == 0 {
			label := "暂无记忆"
			switch {
			case !v.Loaded && v.Error != "":
				label = "记忆读取失败"
			case !v.Loaded:
				label = "记忆尚未载入"
			case v.Day != "":
				label = "这一天没有记忆"
			}
			kitui.EmptyState(c, tok, "overview-knowledge-empty", label, "")
		}
	})
}

func (a *overviewPage) openItem(item Item) {
	if a.app != nil {
		a.app.openOverviewItem(item)
		return
	}
	if a.Shell.Router != nil {
		if err := a.Shell.Router.OpenItem(shell.ItemTarget{DatasetID: item.Dataset, ItemID: item.ID, Kind: item.Kind, SourceDocument: item.SourceDocument, Title: item.Title, Date: item.Date, Preview: item.Preview}); err != nil {
			a.State.Error = a.message(err)
		}
	}
}

func (a *overviewPage) sourceName(item Item) string {
	if a.app != nil {
		return a.app.overviewSourceName(item)
	}
	for _, p := range a.projects() {
		if p.DatasetID == item.Dataset {
			return p.Name
		}
	}
	return "未知项目"
}

func stripInlineBackticks(s string) string { return strings.ReplaceAll(s, "`", "") }
