package app

import (
	"fmt"
	"strings"

	"github.com/egoist/mygo/ui"
	"github.com/zwhu/memlane/app/shell"
	kitui "github.com/zwhu/memlane/kit/ui"
)

func markBackground(tok *kitui.Tokens) ui.Color {
	if tok.Dark {
		return tok.Accent.Alpha(0.26)
	}
	return tok.Accent.Alpha(0.18)
}

func dangerSoftBg(tok *kitui.Tokens) ui.Color {
	if tok.Dark {
		return tok.Danger.Alpha(0.16)
	}
	return tok.Danger.Alpha(0.10)
}

// highlightInlineMarkdown applies keyword highlighting after parsing Markdown.
func highlightInlineMarkdown(c *ui.Context, tok *kitui.Tokens, raw, query string, size float32, weight int, lineHeight float32, color ui.Color) ui.Element {
	terms := queryTerms(query)
	if len(terms) == 0 {
		return kitui.InlineMarkdown(c, tok, raw, size, weight, lineHeight, color)
	}
	preview := kitui.PreviewMarkdownSource(raw)
	baseSpans := kitui.ParseInlineMarkdown(preview, size, color, tok.Fill2, tok.Accent)
	if len(baseSpans) == 0 {
		baseSpans = []ui.Span{{Text: preview}}
	}
	markBg, out := markBackground(tok), make([]ui.Span, 0, len(baseSpans)+4)
	for _, sp := range baseSpans {
		out = append(out, HighlightSpans(sp, terms, markBg)...)
	}
	return ui.RichText(c, out...).Font(kitui.FontUI).FontSize(size).FontWeight(weight).LineHeight(lineHeight).TextColor(color)
}

func scopeChip(c *ui.Context, tok *kitui.Tokens, key, label, text string, active bool, onClick func()) ui.Element {
	b := ui.ButtonBase(c.Key(key)).Role(ui.RoleButton).Label(label).Tooltip(text).Cursor(ui.CursorPointer).
		Height(26).MaxWidth(210).Padding(0, kitui.Sp2).Gap(8).Radius(kitui.Radius).AlignItems(ui.Center).Shrink(0)
	borderCol, bgNormal, fgCol, weight, ico := tok.BorderStrong, ui.Transparent, tok.Text2, 400, kitui.IconFolder
	if active {
		borderCol, bgNormal, fgCol, weight, ico = tok.Accent, tok.AccentSoft, tok.Accent, 500, kitui.SolidSVG(tok.AccentHex, kitui.PathFolder)
	}
	b.Border(1, borderCol).Background(kitui.HoverColor(b, key+"-bg", bgNormal, tok.Hover))
	kitui.ButtonPress(b, 0.97)
	return b.Children(func() {
		ui.Icon(c, ico).FontSize(13).TextColor(fgCol).Shrink(0)
		ui.Text(c, text).Font(kitui.FontUI).FontSize(kitui.FSFootnote).FontWeight(weight).TextColor(fgCol).SingleLine().MinWidth(0)
	}).OnClick(onClick)
}

func searchKeyboardHint(c *ui.Context, tok *kitui.Tokens, keycap, desc string) {
	ui.Row(c).AlignItems(ui.Center).Gap(kitui.Sp1).Shrink(0).Children(func() {
		ui.Row(c).MinWidth(20).Height(20).Padding(0, kitui.Sp1).Radius(kitui.RadiusSmall).Background(tok.Fill2).AlignItems(ui.Center).Justify(ui.Center).Shrink(0).Children(func() {
			ui.Text(c, keycap).Font(kitui.FontUI).FontSize(kitui.FSCaption).FontWeight(500).TextColor(tok.Text2).SingleLine()
		})
		ui.Text(c, desc).Font(kitui.FontUI).FontSize(kitui.FSCaption).TextColor(tok.Text3).SingleLine()
	})
}

func (a *searchPageController) RenderDialog(c *ui.Context) {
	tok, s := a.tokens(c), a.State
	if !s.Open {
		return
	}
	w, h := c.Size()
	rows, signature := a.VisibleRows(), a.Signature()
	if len(rows) > 0 && s.Selection >= len(rows) {
		s.Selection = 0
	}
	panelW, topInset := min(float32(640), max(0, w-64)), float32(120)
	if h < 500 {
		topInset = max(float32(24), (h-360)/2)
	}
	panelH := min(float32(540), max(0, h-topInset-40))
	panel := ui.DialogBase(c.Key("unified-search-modal"), &s.Open, func(backdrop, panel ui.Element) {
		backdrop.Background(tok.Backdrop).Justify(ui.Start).AlignItems(ui.Center).Padding(topInset, 0, 0, 0)
		panel.Width(panelW).Height(panelH).Padding(0).Gap(0).Background(tok.BgElevated).Radius(kitui.RadiusDialog).
			Border(1, tok.Border).Shadow(0, 12, 32, 0, tok.ShadowLift).Label("搜索记忆与原始记录弹框").Transition(kitui.DialogTransition()).Children(func() {
			// 1. Input bar (52px)
			ui.Row(c).Height(52).Shrink(0).Padding(0, kitui.Sp4).Gap(kitui.Sp3).AlignItems(ui.Center).BorderWidth(0, 0, 1, 0).BorderColor(tok.Border).Children(func() {
				ui.Icon(c, kitui.IconSearch).FontSize(18).TextColor(tok.Text3).Shrink(0)
				input := ui.TextInput(c.Key("unified-query"), &s.Query).Label("搜索关键词").Placeholder("搜索记忆与原始记录…").
					Grow(1).MinWidth(0).FontSize(kitui.FSHeading).Background(ui.Transparent).BorderWidth(0).OnSubmit(a.SubmitOrOpen)
				if input.Changed() {
					s.HistoryDirty = true
					a.CancelChanged()
				}
				if s.Focus {
					input.Focus()
					s.Focus = false
				}
				if s.Query != "" {
					clearBtn := ui.ButtonBase(c.Key("cmdk-clear")).Role(ui.RoleButton).Label("清空关键词").Tooltip("清空关键词").Cursor(ui.CursorPointer).
						Height(22).Padding(0, 8).Radius(kitui.RadiusSmall).BorderWidth(0).AlignItems(ui.Center).Justify(ui.Center).Shrink(0)
					clearBtn.Background(kitui.HoverColor(clearBtn, "cmdk-clear-bg", tok.Fill1, tok.Hover))
					kitui.ButtonPress(clearBtn, 0.96)
					clearBtn.Children(func() {
						ui.Text(c, "清空").Font(kitui.FontUI).FontSize(kitui.FSCaption).FontWeight(500).TextColor(tok.Text2).SingleLine()
					}).OnClick(func() {
						s.Query, s.HistoryDirty, s.Focus = "", false, true
						a.CancelChanged()
						a.Submit()
					})
				}
				kitui.SmallIconAction(c, tok, "关闭搜索", kitui.IconClose, a.Close)
			})

			// 2. Filters and match statistics
			ui.Row(c).Shrink(0).Padding(kitui.Sp2, kitui.Sp4).Gap(kitui.Sp2).AlignItems(ui.Center).BorderWidth(0, 0, 1, 0).BorderColor(tok.Border).Children(func() {
				labels, selected := []string{"全部", "知识", "原始记录"}, 0
				for n, label := range labels {
					if s.Type == label {
						selected = n
					}
				}
				kitui.Segmented(c, tok, "cmdk-scope-seg", "搜索内容类型", &selected, []string{"全部", "记忆", "原始记录"}, func() { a.SetType(labels[selected]) })
				if proj, ok := a.targetProject(); ok {
					scopeChip(c, tok, "cmdk-proj-chip", "仅当前项目", "仅当前项目 · "+proj.Name, s.Scope == proj.ID, func() { a.ToggleCurrentProject(proj.ID) })
				}
				ui.Spacer(c)
				q := strings.TrimSpace(s.Query)
				stat := ""
				switch {
				case s.Loading && len(rows) > 0:
					stat = "正在检索全文结果…"
				case s.Loading:
					stat = "搜索中…"
				case q != "" && s.Loaded && s.Submitted == signature && len(rows) > 0:
					kw := 0
					for _, row := range rows {
						if row.SearchMatch == "关键词匹配" {
							kw++
						}
					}
					stat = fmt.Sprintf("关键词匹配 %d · 全文相关 %d", kw, len(rows)-kw)
				case q == "" && s.Loaded && s.Submitted == signature && len(rows) > 0:
					stat = fmt.Sprintf("最近 %d 项", len(rows))
				}
				if stat != "" {
					kitui.Text(c, tok, stat, kitui.RoleMeta).FontFeatures("tnum").SingleLine()
				}
			})

			// 3. Error bar
			if s.Error != "" {
				ui.Row(c).Shrink(0).Padding(kitui.Sp2, kitui.Sp4).Gap(kitui.Sp3).AlignItems(ui.Center).Background(dangerSoftBg(tok)).BorderWidth(0, 0, 1, 0).BorderColor(tok.Border).Children(func() {
					kitui.Text(c, tok, s.Error, kitui.RoleMeta).TextColor(tok.Danger).MaxLines(2).Grow(1).MinWidth(0)
					kitui.OutlineButton(c, tok, "重试", nil, a.Retry).Disabled(s.Loading)
				})
			}

			// 4. Result list with spring selection indicator
			var ind, activeRow, listCol ui.Element
			hasList := false
			ui.Scroll(c.Key("unified-results")).Grow(1).MinHeight(0).TrackScroll(&s.Scroll).Padding(kitui.Sp2).Children(func() {
				if s.Loading && len(rows) == 0 {
					ui.Column(c).FillWidth().Padding(kitui.Sp2).Label("搜索中…").Children(func() { kitui.SkeletonGroup(c, tok, 4, 2, true, false) })
					return
				}
				if len(rows) == 0 {
					if s.Error != "" {
						return
					}
					kitui.EmptyState(c, tok, "cmdk-empty", EmptyMessage(s.Query, s.Type, s.Submitted == signature, len(s.Rows)), "")
					return
				}
				hasList = true
				listCol = ui.Column(c.Key("cmdk-list-host")).FillWidth().MinWidth(0)
				listCol.Children(func() {
					ui.Box(c.Key("cmdk-sel-bg")).Size(0, 0).Shrink(0).PassThrough().Children(func() {
						ind = ui.Box(c.Key("cmdk-sel-ind")).Width(max(float32(0), panelW-2*kitui.Sp2)).Height(62).Radius(kitui.Radius).Background(tok.AccentSoft).PassThrough()
					})
					group, q := "", strings.TrimSpace(s.Query)
					for n, row := range rows {
						kind := "原始记录"
						if isKnowledge(row) {
							kind = "记忆"
						}
						if kind != group {
							title, topPad := kind, kitui.Sp2
							if q == "" {
								title = "最近" + kind
							}
							if group == "" {
								topPad = kitui.Sp1
							}
							ui.Text(c, title).Font(kitui.FontUI).FontSize(kitui.FSCaption).FontWeight(600).TextColor(tok.Text3).Padding(topPad, kitui.Sp2, kitui.Sp1, kitui.Sp2)
							group = kind
						}
						selected := s.KeyboardSelection && s.Selection == n
						el := a.cmdkResultRow(c, tok, row, n, q, selected, s.Submitted != signature || row.ReadingState == "unavailable")
						if selected {
							activeRow = el
							if s.Reveal {
								el.ScrollIntoView()
							}
						}
					}
				})
			})
			if hasList {
				active := activeRow
				if !s.KeyboardSelection {
					active = ui.Element{}
				}
				kitui.SyncSpringIndicator(c, ind, listCol, active, &s.lastSelIndY, kitui.SpringIndicatorOptions{MatchWidth: true, ReduceMotion: a.Shell.ReduceMotion()})
			}
			s.Reveal = false

			// 5. Footer shortcut hint bar
			ui.Row(c).Height(38).Shrink(0).Padding(0, kitui.Sp4).Gap(kitui.Sp4).AlignItems(ui.Center).BorderWidth(1, 0, 0, 0).BorderColor(tok.Border).Children(func() {
				searchKeyboardHint(c, tok, "↑↓", "选择")
				searchKeyboardHint(c, tok, "↵", "打开")
				searchKeyboardHint(c, tok, "Esc", "关闭")
				ui.Spacer(c)
				if !s.Loading && len(rows) > 0 {
					kitui.Text(c, tok, fmt.Sprintf("共 %d 项", len(rows)), kitui.RoleMeta).FontFeatures("tnum").SingleLine()
				}
			})
		})
	})

	if s.Open && len(rows) > 0 {
		step := func(delta int) {
			if !s.KeyboardSelection {
				if delta > 0 {
					s.Selection = 0
				} else {
					s.Selection = len(rows) - 1
				}
			} else {
				s.Selection = (s.Selection + delta + len(rows)) % len(rows)
			}
			s.KeyboardSelection, s.Reveal = true, true
		}
		if panel.OverlayShortcut(0, ui.KeyDown) {
			step(1)
		}
		if panel.OverlayShortcut(0, ui.KeyUp) {
			step(-1)
		}
	}
	if !s.Open {
		a.Close()
	}
}

func (a *searchPageController) cmdkResultRow(c *ui.Context, tok *kitui.Tokens, row Item, index int, query string, selected, disabled bool) ui.Element {
	title, preview := resultText(row, query)
	if a.app != nil {
		title, preview = searchItemPrimaryText(row, query)
	}
	title, preview = CleanMarkdownText(title), CleanMarkdownText(preview)
	b := ui.ButtonBase(c.Key("search-hit-"+itemKey(row))).Role(ui.RoleButton).Cursor(ui.CursorPointer).Label(title).
		FillWidth().MinWidth(0).Justify(ui.Start).AlignItems(ui.Start).Padding(9, kitui.Sp3).BorderWidth(0).Radius(kitui.Radius).Gap(kitui.Sp3).Disabled(disabled)
	if selected {
		b.Background(ui.Transparent)
	} else {
		b.Background(kitui.HoverColor(b, "cmdk-row-bg", ui.Transparent, tok.Hover))
	}
	kitui.ButtonPress(b, 0.99)
	tip := title
	if preview != "" {
		tip += "\n\n" + preview
	}
	if v := []rune(tip); len(v) > 800 {
		tip = string(v[:800]) + "…"
	}
	return b.Tooltip(tip).Children(func() {
		ui.Box(c).Margin(4, 0, 0, 0).Shrink(0).Children(func() {
			if a.app != nil {
				agentLogo(c, recentAgentIcon(row), 20)
			} else {
				ui.Icon(c, kitui.IconDoc).FontSize(20).TextColor(tok.Text3)
			}
		})
		ui.Column(c).Grow(1).MinWidth(0).Gap(4).Children(func() {
			displayBody := title
			if query != "" && preview != "" {
				displayBody = title + " — " + preview
			}
			displayBody = TruncateText(displayBody, 260)
			highlightInlineMarkdown(c, tok, displayBody, query, kitui.FSBody, 400, 1.5, tok.Text1).MaxLines(2)
			ui.Row(c).FillWidth().MinWidth(0).AlignItems(ui.Center).Gap(kitui.Sp2).Children(func() {
				if a.app != nil {
					if name := a.app.searchProjectName(row.Dataset); name != "" {
						ui.Text(c, name).Font(kitui.FontUI).FontSize(kitui.FSCaption).TextColor(tok.Text3).SingleLine().Shrink(0)
					}
					renderSearchMetadata(c, row)
				}
				if row.SearchMatch != "" {
					kitui.Badge(c, tok, row.SearchMatch, "accent")
				}
				ui.Spacer(c)
				date := row.Date
				if a.app != nil {
					date = searchItemDate(row)
				}
				ui.Text(c, date).Font(kitui.FontUI).FontSize(kitui.FSCaption).FontFeatures("tnum").TextColor(tok.Text3).SingleLine().Shrink(0)
			})
		})
	}).OnClick(func() { a.State.Selection = index; a.OpenResult(row) })
}

func (a *searchPageController) RenderTrigger(c *ui.Context) {
	tok := a.tokens(c)
	b := ui.ButtonBase(c.Key("unified-search-trigger")).Role(ui.RoleButton).Cursor(ui.CursorPointer).Label("搜索记忆与原始记录").
		Width(260).Height(28).Padding(0, kitui.Sp2).Gap(kitui.Sp2).Background(tok.Fill1).Radius(kitui.Radius).AlignItems(ui.Center).Shrink(0)
	borderCol := ui.Transparent
	if b.Hovered() {
		borderCol = tok.BorderStrong
	}
	b.Border(1, b.AnimateColor("search-border", borderCol, kitui.Fast))
	kitui.ButtonPress(b, 0.98)
	b.Children(func() {
		ui.Icon(c, kitui.IconSearch).FontSize(14).TextColor(tok.Text3).Shrink(0)
		ui.Text(c, "搜索记忆与原始记录").Font(kitui.FontUI).FontSize(kitui.FSFootnote).TextColor(tok.Text3).SingleLine()
		ui.Spacer(c)
		ui.Text(c, "⌘ K").Font(kitui.FontUI).FontSize(kitui.FSCaption).TextColor(tok.Text4).SingleLine()
	}).OnClick(func() {
		if a.app != nil {
			a.app.OpenSearch()
			return
		}
		p, ok := a.targetProject()
		a.Open(false, "", p, ok)
	})
}

func (a *searchPageController) targetProject() (shell.ProjectRef, bool) {
	if a.TargetProject != nil {
		return a.TargetProject()
	}
	if a.app != nil {
		p, ok := a.app.searchTargetProject()
		return projectRef(p), ok
	}
	return shell.ProjectRef{}, false
}

func resultText(i Item, query string) (string, string) {
	title, preview := CleanMarkdownText(stripSearchWrapperPrefixes(i.Title)), CleanMarkdownText(stripSearchWrapperPrefixes(i.Preview))
	if strings.TrimSpace(query) != "" && preview != "" {
		preview = HitExcerpt(preview, query)
	}
	if looksLikeBareUUID(title) || title == "" {
		title, preview = TruncateText(preview, 140), ""
	}
	if title == "" {
		if isKnowledge(i) {
			return "记忆", preview
		}
		return "原始记录", preview
	}
	return title, preview
}

// EmptyMessage is the single empty-state sentence of the search dialog. The
// recent-items header is never rendered with zero rows; this text stands in.
// total is the number of loaded rows before the 记忆/原始记录 type filter.
func EmptyMessage(query, kind string, submitted bool, total int) string {
	q := strings.TrimSpace(query)
	if q != "" && !submitted {
		return "按回车开始搜索"
	}
	scope := "记忆或原始记录"
	switch kind {
	case "知识", "记忆":
		scope = "记忆"
	case "原始记录":
		scope = "原始记录"
	}
	if q == "" {
		if total > 0 {
			return "暂无最近" + scope + "，切换到「全部」查看其他内容"
		}
		return "暂无最近" + scope
	}
	if total > 0 && scope != "记忆或原始记录" {
		return "没有找到匹配的" + scope + "，切换到「全部」查看其他结果"
	}
	return "没有找到结果"
}
