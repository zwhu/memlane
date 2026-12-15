package app

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/egoist/mygo/ui/markdown"
	"github.com/zwhu/memlane/app/api"
	kitui "github.com/zwhu/memlane/kit/ui"
)

const forgottenPageLimit = 30

func isForgottenRouteUnsupported(err error) bool {
	var apiErr *api.APIError
	return errors.As(err, &apiErr) && (apiErr.IsNotFound() || apiErr.IsUnsupportedCapability())
}

func forgottenItemFromAPI(dataset string, row api.ForgottenMemory) Item {
	return Item{
		ID:             row.ID,
		Dataset:        dataset,
		Kind:           "遗忘盒子",
		Title:          orDefault(strings.TrimSpace(row.Title), "未命名记忆"),
		SourceDocument: row.SupersededBy,
		ReadingState:   "ready",
	}
}

func (a *App) invalidateForgottenAuth(dataset string, err error) bool {
	if !readingAuthDenied(err) {
		return false
	}
	if status, ok := httpStatusCode(err); ok && status == http.StatusForbidden {
		a.InvalidateReading(dataset)
	} else {
		a.InvalidateReading("")
	}
	return true
}

func classifyForgottenDetailError(err error) (state, msg string) {
	var apiErr *api.APIError
	status, hasStatus := httpStatusCode(err)
	if hasStatus && status == http.StatusNotFound {
		if errors.As(err, &apiErr) && apiErr.Code == "not_found" {
			return "unavailable", "该记忆已不在遗忘盒子中，请刷新列表"
		}
		return "unavailable", "当前后台暂不支持读取已遗忘记忆正文，请更新或重启后台服务"
	}
	if hasStatus && status == http.StatusRequestEntityTooLarge {
		return "unavailable", "该记忆正文超过读取大小上限，无法展示"
	}
	return "error", formatControlError(err)
}

func stopForgottenDetailRead(s *pane) {
	cancelPaneRead(s)
	s.readRequest++
	s.Reading = false
}

func (a *App) loadForgottenMemories(s *pane, silent bool) { a.fetchForgottenMemories(s, "", silent) }
func (a *App) appendForgottenMemories(s *pane) {
	if s != nil && s.More && !s.Loading && !s.ForgottenAppending && s.ForgottenNextCursor != "" {
		a.fetchForgottenMemories(s, s.ForgottenNextCursor, true)
	}
}

func (a *App) fetchForgottenMemories(s *pane, cursor string, silent bool) {
	update := a.Update
	if update == nil || s == nil {
		return
	}
	appending := cursor != ""
	if !appending {
		a.syncReadingIdentity()
	}
	p, ok := a.current()
	control, hasControl := a.accessClient()
	if !ok || p.ID == "" || !hasControl {
		if !appending {
			stopForgottenDetailRead(s)
			s.Loading, s.Loaded, s.ForgottenUnsupported, s.Items, s.Selected, s.Error = false, true, ok && p.ID != "" && !hasControl, nil, nil, ""
		}
		return
	}
	var ctx context.Context
	var cancel context.CancelFunc
	if appending {
		s.ForgottenAppending = true
		ctx, cancel = context.WithTimeout(context.Background(), 30*time.Second)
	} else {
		ctx, cancel, _, _, _ = a.beginPaneLoad(s, 30*time.Second)
		s.Loading, s.ForgottenAppending, s.Error = !silent || !s.Loaded, false, ""
	}
	fence, projectID, dataset := a.captureLoadFence(s), p.ID, p.Dataset
	go func() {
		defer cancel()
		page, err := withAPIClient(control, func(cl *api.Client) (api.ForgottenMemoriesPage, error) {
			return cl.ListForgottenMemories(ctx, projectID, api.ForgottenMemoriesOptions{Limit: forgottenPageLimit, Cursor: cursor})
		})
		update(func() {
			if !fence.valid(a, s) {
				return
			}
			if appending {
				s.ForgottenAppending = false
				if err != nil {
					if !a.invalidateForgottenAuth(dataset, err) || s.Error == "" {
						s.Error = formatControlError(err)
					}
					return
				}
				s.ForgottenNextCursor, s.More = page.NextCursor, page.NextCursor != ""
				if s.ForgottenMeta == nil {
					s.ForgottenMeta = make(map[string]api.ForgottenMemory, len(page.Items))
				}
				extra := make([]Item, 0, len(page.Items))
				for _, row := range page.Items {
					if row.ID != "" {
						s.ForgottenMeta[row.ID] = row
						extra = append(extra, forgottenItemFromAPI(dataset, row))
					}
				}
				s.Items = AppendDistinct(s.Items, extra, Item.Key)
				return
			}
			s.Loading = false
			if err != nil {
				if isForgottenRouteUnsupported(err) {
					stopForgottenDetailRead(s)
					s.Loaded, s.ForgottenUnsupported, s.Items, s.Selected, s.ForgottenMeta, s.ForgottenNextCursor, s.More, s.Error = true, true, nil, nil, nil, "", false, ""
					return
				}
				if a.invalidateForgottenAuth(dataset, err) {
					if s.Error == "" {
						s.Error = formatControlError(err)
					}
					return
				}
				a.failPaneLoad(s, dataset, err)
				return
			}
			s.Loaded, s.ForgottenUnsupported, s.Error, s.ForgottenNextCursor, s.More = true, false, "", page.NextCursor, page.NextCursor != ""
			bodies := make(map[string]Item)
			pinnedSelected := s.Selected != nil && a.searchPane == s && a.searchAnchor != nil && a.searchAnchor.ID == s.Selected.ID
			if silent {
				for _, old := range s.Items {
					if old.BodyLoaded && old.ReadingState == "ready" {
						bodies[old.ID] = old
					}
				}
			}
			if (silent || pinnedSelected) && s.Selected != nil && s.Selected.BodyLoaded && s.Selected.ReadingState == "ready" {
				bodies[s.Selected.ID] = *s.Selected
			}
			rows, meta := make([]Item, 0, len(page.Items)), make(map[string]api.ForgottenMemory, len(page.Items))
			for _, row := range page.Items {
				if row.ID == "" {
					continue
				}
				meta[row.ID] = row
				item := forgottenItemFromAPI(dataset, row)
				if prev, ok := bodies[row.ID]; ok {
					item.Body, item.BodyLoaded, item.ReadingState, item.ReadingError = prev.Body, true, "ready", ""
					item.Date = prev.Date
					if item.SourceDocument != "" && item.SourceDocument == prev.SourceDocument {
						item.ParentTitle = prev.ParentTitle
						item.SupersededByContent = prev.SupersededByContent
						item.SupersededByState = prev.SupersededByState
						item.SupersededByDate = prev.SupersededByDate
					}
				}
				rows = append(rows, item)
			}
			s.Items, s.ForgottenMeta = rows, meta
			if !silent {
				a.motionRuns.forgottenList++
				a.motionRuns.forgottenDetail++
			}
			if len(rows) == 0 {
				stopForgottenDetailRead(s)
				s.Selected = nil
				return
			}
			for _, row := range rows {
				if s.Selected != nil && row.ID == s.Selected.ID {
					copyRow := row
					s.Selected = &copyRow
					if !copyRow.BodyLoaded || copyRow.ReadingState != "ready" {
						a.selectForgottenMemory(s, copyRow)
					} else {
						stopForgottenDetailRead(s)
					}
					return
				}
			}
			if pinnedSelected {
				pinned := *s.Selected
				s.Items = append([]Item{pinned}, rows...)
				if !pinned.BodyLoaded || pinned.ReadingState != "ready" {
					a.selectForgottenMemory(s, pinned)
				} else {
					stopForgottenDetailRead(s)
				}
				return
			}
			a.selectForgottenMemory(s, rows[0])
		})
	}()
}

func (a *App) selectForgottenMemory(s *pane, item Item) {
	if s == nil {
		return
	}
	if s.Selected == nil || s.Selected.Key() != item.Key() {
		a.closeForgottenReplacementPopover()
	}
	prevIdentity := a.readingIdentity
	if !a.syncReadingIdentity() && (prevIdentity != "" || a.readingIdentity == "unavailable") {
		stopForgottenDetailRead(s)
		return
	}
	p, ok := a.current()
	control, hasControl := a.accessClient()
	selected := item
	if selected.BodyLoaded && selected.ReadingState == "ready" {
		s.Selected = &selected
		stopForgottenDetailRead(s)
		return
	}
	selected.Body, selected.BodyLoaded = "", false
	s.Selected = &selected
	if a.Update == nil {
		stopForgottenDetailRead(s)
		return
	}
	if !ok || p.ID == "" || !hasControl || selected.ID == "" {
		stopForgottenDetailRead(s)
		msg := "控制面服务不可用，无法读取正文"
		if !ok || p.ID == "" {
			msg = "当前项目不可用，无法读取正文"
		}
		updatePaneItem(s, func(it *Item) bool { return it.ID == selected.ID }, func(target *Item) {
			target.Body, target.BodyLoaded, target.ReadingState, target.ReadingError = "", false, "error", msg
		})
		return
	}
	ctx, cancel, _, _, _ := a.beginPaneRead(s, 20*time.Second)
	projectID, dataset, docID := p.ID, p.Dataset, selected.ID
	fence := a.captureReadFence(s, selected.Key())
	s.Reading = true
	update := a.Update
	go func() {
		defer cancel()
		detail, err := withAPIClient(control, func(cl *api.Client) (api.ForgottenMemoryDetail, error) {
			return cl.GetForgottenMemory(ctx, projectID, docID)
		})
		update(func() {
			if !fence.valid(a, s) {
				return
			}
			s.Reading = false
			if err != nil {
				if a.invalidateForgottenAuth(dataset, err) {
					return
				}
				state, msg := classifyForgottenDetailError(err)
				updatePaneItem(s, func(it *Item) bool { return it.ID == docID }, func(target *Item) {
					target.Body, target.BodyLoaded = "", false
					target.ReadingState, target.ReadingError = state, msg
				})
				return
			}
			updatePaneItem(s, func(it *Item) bool { return it.ID == docID }, func(target *Item) {
				target.Title = orDefault(strings.TrimSpace(detail.Title), target.Title)
				target.Body = detail.Content
				target.BodyLoaded = true
				target.ReadingState = "ready"
				target.ReadingError = ""
				target.Date = detail.EffectiveDate
				target.SourceDocument = orDefault(detail.SupersededBy, target.SourceDocument)
				target.ParentTitle = detail.SupersededByTitle
				target.SupersededByContent = detail.SupersededByContent
				target.SupersededByState = detail.SupersededByState
				target.SupersededByDate = detail.SupersededByDate
			})
		})
	}()
}

func (a *App) forgottenPage(c *ui.Context, s *pane) {
	if !s.Loaded && !s.Loading && s.Error == "" && a.Update != nil {
		a.loadForgottenMemories(s, false)
	}
	if s.More && s.Loaded && !s.Loading && !s.ForgottenAppending && s.Error == "" && NearRawListEnd(s.ListScroll.Y, s.ListScroll.MaxY) {
		a.appendForgottenMemories(s)
	}
	opts := kitui.ReadingPaneOptions{
		Key: "project-reading-split", ListWidth: &a.layout.ProjectListWidth, ListPaneKey: "forgotten-list-pane",
		ListHeader: func() { a.projectNavigation(c) },
		ListToolbar: func() {
			ui.Row(c).FillWidth().Padding(sp3, sp4, sp2, sp4).Gap(sp2).AlignItems(ui.Center).Shrink(0).Children(func() {
				homeText(c, "已被新结论替代的旧记忆", homeMeta).SingleLine().MinWidth(0)
				ui.Spacer(c)
				kitui.RefreshAction(c, &tok.Tokens, "刷新遗忘盒子", func() { a.loadForgottenMemories(s, false) })
			})
			renderReadingErrorRow(c, s.Error, "重试读取", func() { a.loadForgottenMemories(s, false) })
		},
		ListBody: func() {
			body := ui.Column(c.Key(fmt.Sprintf("forgotten-list-body-%d", a.motionRuns.forgottenPage))).Grow(1).MinHeight(0).FillWidth()
			a.poseEnter.PageEnter(c, body, "forgotten-list-body", a.motionRuns.forgottenPage)
			body.Children(func() {
				a.renderReadingList(c, s, readingListSpec{
					ListKey: "forgotten-list-" + a.routeKey(), ThemeKey: "forgotten-list-content",
					ListLabel: "遗忘盒子列表", LoadingLabel: "正在读取遗忘盒子…", EmptyKey: "forgotten-empty", EmptyTitle: "暂无已遗忘记忆",
					Gap: sp1, SkeletonCount: 4, CompactSkeletonPad: true,
					RowLabel: func(n int) string { return s.Items[n].Title },
					RenderRow: func(n int) {
						i := s.Items[n]
						card := kitui.MetaListCard(c, &tok.Tokens, kitui.MetaListCardOptions{
							Key:       fmt.Sprintf("fitem-%d-%s", a.motionRuns.forgottenList, i.Key()),
							TitleSlot: func() { kitui.InlineMarkdown(c, &tok.Tokens, i.Title, fsFootnote, 500, 1.5, tok.Text1).MaxLines(2) },
							Badges: func() {
								v4NeutralChip(c, "已遗忘", "记忆状态：已遗忘")
								if i.SourceDocument != "" {
									homeText(c, "已被新结论替代", homeMeta).SingleLine().MinWidth(0)
								}
							},
						})
						if n < 8 {
							a.poseEnter.StaggerEnter(c, card, "fitem-"+i.Key(), n, a.motionRuns.forgottenList, !s.ForgottenAppending)
						}
					},
					OnSelect: func(n int) {
						a.projectUI.InfoOpen = false
						a.motionRuns.forgottenDetail++
						a.selectForgottenMemory(s, s.Items[n])
					},
				})
			})
		},
		ListFooterLabel: "遗忘盒子加载状态",
		ListFooter: func() {
			readingCountFooterContent(c, len(s.Items), len(s.Items), s.Loaded, s.More, s.Error != "", true)
		},
		DetailPaneKey:     "forgotten-detail-panel",
		DetailFooterLabel: "遗忘盒子阅读栏",
	}
	if s.Selected == nil {
		opts.DetailPane = func() {
			emptyTitle, emptyHint := "选择一条已遗忘记忆", s.Error
			if s.Loaded && len(s.Items) == 0 && s.Error == "" {
				emptyTitle, emptyHint = "遗忘盒子为空", "被新结论完整替代的旧记忆会收纳在这里，供只读查阅，不再参与自动召回。"
			}
			ui.Column(c.Key("forgotten-detail-panel")).Grow(1).MinHeight(0).FillWidth().Background(tok.Bg).Children(func() {
				fadeHost := ui.Column(c.Key(fmt.Sprintf("forgotten-detail-empty-%d", a.motionRuns.forgottenDetail))).Grow(1).MinHeight(0).FillWidth()
				a.poseEnter.ContentFade(c, fadeHost, "forgotten-detail-fade", a.motionRuns.forgottenDetail)
				fadeHost.Children(func() {
					kitui.EmptyState(c, &tok.Tokens, "forgotten-detail-empty-state", emptyTitle, emptyHint)
				})
				kitui.PaneFooter(c, &tok.Tokens, "遗忘盒子阅读栏", func() {
					homeText(c, "只读查看 · 已停止参与自动召回", homeMeta)
				})
			})
		}
		kitui.SplitReadingShell(c, &tok.Tokens, opts)
		return
	}
	i := s.Selected
	key, scroll := i.Key(), projectDetailScroll(s, i.Key())
	opts.DetailHeaderKey, opts.DetailHeaderBorder, opts.DetailLoading = "forgotten-detail-header", scroll.Y > 2, s.Reading && !i.BodyLoaded
	opts.DetailScrollKey, opts.DetailScroll = "forgotten-detail-scroll-"+key, scroll
	opts.DetailHeader = func() {
		detailToolbarRow(c, "遗忘盒子内容工具栏", func() {
			v4NeutralChip(c, "已遗忘", "记忆状态：已遗忘")
			if p, ok := a.current(); ok && p.Name != "" {
				homeText(c, p.Name, homeBody).SingleLine()
			}
			if i.SourceDocument != "" {
				homeText(c, "· 已被新结论替代", homeMeta).SingleLine().MinWidth(0)
			}
			ui.Spacer(c)
		})
		homeText(c, i.Title, homeHeading).FontSize(fsTitle).LineHeight(1.35).MinWidth(0).MaxLines(4)
	}
	opts.DetailBody = func() {
		fadeHost := ui.Column(c.Key(fmt.Sprintf("forgotten-detail-body-%s-%d", key, a.motionRuns.forgottenDetail))).FillWidth().Gap(sp3)
		a.poseEnter.ContentFade(c, fadeHost, "forgotten-detail-fade", a.motionRuns.forgottenDetail)
		fadeHost.Children(func() {
			switch {
			case i.BodyLoaded && i.ReadingState == "ready":
				if strings.TrimSpace(i.Body) != "" {
					markdown.View(c.Key("forgotten-body-"+key), i.Body, a.v4MarkdownOptions(fsReading))
				} else {
					ui.Text(c, "该已遗忘记忆暂无正文内容。").Font(fontUI).FontSize(fsReading).LineHeight(1.8).TextColor(tok.Text2)
				}
			case i.ReadingState == "error":
				kitui.AlertBanner(c, &tok.Tokens, "forgotten-detail-err-"+key, "danger", "正文读取失败", orDefault(i.ReadingError, "请稍后重试读取"), func() {
					kitui.SmallButton(c, &tok.Tokens, "重试读取", nil, func() {
						a.selectForgottenMemory(s, *i)
					})
				})
			case i.ReadingState == "unavailable":
				kitui.AlertBanner(c, &tok.Tokens, "forgotten-detail-unavail-"+key, "warn", "内容暂不可用", orDefault(i.ReadingError, "该记忆已不在遗忘盒子中，请刷新列表"), func() {
					kitui.SmallButton(c, &tok.Tokens, "刷新列表", nil, func() {
						a.loadForgottenMemories(s, false)
					})
				})
			}
			renderDetailSection(c, "", sp4, func() {
				kitui.KVRow(c, &tok.Tokens, "记忆标识", i.ID, true, nil)
				if i.Date != "" {
					kitui.KVRow(c, &tok.Tokens, "生效日期", i.Date, true, nil)
				}
				if i.SourceDocument != "" {
					a.renderForgottenReplacementRow(c, s, *i)
				}
			})
		})
	}
	_, canCopy := CopyBody(i.Body, i.BodyLoaded && i.ReadingState == "ready" && strings.TrimSpace(i.Body) != "", i.ReadingState == "unavailable")
	opts.DetailFooter = func() {
		a.detailCopyFooterContent(c, "只读 · 已停止参与自动召回", canCopy, true, func() {
			if s.Selected != nil && s.Selected.Key() == i.Key() && s.Selected.BodyLoaded && s.Selected.ReadingState == "ready" {
				c.WriteClipboard(s.Selected.Body)
				a.copyFeedback("正文")
			}
		})
	}
	kitui.SplitReadingShell(c, &tok.Tokens, opts)
}

type forgottenReplacementPopoverState struct {
	PopoverOpen, btnHover, panelHover bool
	TargetKey                         string
	Scroll                            ui.ScrollState
	panelBounds                       ui.Rect
	intent                            *kitui.HoverIntent
}

func (s *forgottenReplacementPopoverState) hoverIntent() *kitui.HoverIntent {
	if s.intent == nil {
		s.intent = kitui.DefaultHoverIntent()
	}
	return s.intent
}

func (a *App) closeForgottenReplacementPopover() {
	if a.forgottenPopover.intent != nil {
		a.forgottenPopover.intent.SetOpen(false)
	}
	a.forgottenPopover.PopoverOpen = false
	a.forgottenPopover.btnHover = false
	a.forgottenPopover.panelHover = false
	a.forgottenPopover.Scroll.Y = 0
}

func (a *App) syncForgottenReplacementHover(targetKey string, btnHover, panelHover, btnFocus bool) {
	p := &a.forgottenPopover
	if p.TargetKey != targetKey {
		a.closeForgottenReplacementPopover()
		p.TargetKey = targetKey
	}
	intent := p.hoverIntent()
	if intent.Open() != p.PopoverOpen {
		intent.SetOpen(p.PopoverOpen)
	}
	p.btnHover, p.panelHover = btnHover, panelHover
	var updateFn func(func())
	if a.Update != nil {
		updateFn = func(fn func()) {
			a.Update(func() {
				if fn != nil {
					fn()
				}
				p.PopoverOpen = intent.Open()
			})
		}
	}
	intent.Sync(btnHover, panelHover, btnFocus, nil, p.panelBounds, updateFn)
	p.PopoverOpen = intent.Open()
}

func (a *App) openForgottenReplacement(s *pane, i Item) {
	a.closeForgottenReplacementPopover()
	docID := strings.TrimSpace(i.SourceDocument)
	if docID == "" || i.SupersededByState == "deleted" || i.SupersededByState == "missing" {
		return
	}
	if i.SupersededByState == "superseded" {
		if s == nil {
			return
		}
		for _, row := range s.Items {
			if row.ID == docID {
				s.RevealItem = row.Key()
				a.selectForgottenMemory(s, row)
				return
			}
		}
		stub := Item{
			ID:           docID,
			Dataset:      i.Dataset,
			Kind:         "遗忘盒子",
			Title:        orDefault(strings.TrimSpace(i.ParentTitle), docID),
			ReadingState: "ready",
		}
		s.Items = append([]Item{stub}, s.Items...)
		s.RevealItem = stub.Key()
		a.selectForgottenMemory(s, stub)
		return
	}
	proj, ok := a.current()
	if !ok {
		return
	}
	a.switchProjectKind("知识")
	target := a.state()
	target.Knowledge.CategoryFilter = ""
	clearRecallFilter(target)
	if _, hasControl := a.accessClient(); !hasControl {
		for _, row := range target.Items {
			if row.ID == docID {
				target.RevealItem = row.Key()
				a.selectItem(target, row)
				return
			}
		}
	}
	doc := Document{ID: docID, Dataset: proj.Dataset, Name: strings.TrimSpace(i.ParentTitle)}
	a.locateOverviewItem(target, Item{
		ID:       docID,
		Dataset:  proj.Dataset,
		Kind:     "知识",
		Title:    strings.TrimSpace(i.ParentTitle),
		Document: &doc,
	})
}

func (a *App) renderForgottenReplacementRow(c *ui.Context, s *pane, i Item) {
	switch i.SupersededByState {
	case "deleted":
		kitui.KVRow(c, &tok.Tokens, "替代记忆", i.SourceDocument+"（已移除）", true, nil)
		return
	case "missing":
		kitui.KVRow(c, &tok.Tokens, "替代记忆", i.SourceDocument, true, nil)
		return
	}
	title := strings.TrimSpace(i.ParentTitle)
	display, mono := title, false
	if display == "" {
		display, mono = i.SourceDocument, true
	}
	targetKey := i.Key() + "->" + i.SourceDocument
	var anchor ui.Element
	ui.Row(c).FillWidth().MinWidth(0).AlignItems(ui.Center).Gap(sp2).Children(func() {
		kitui.Text(c, &tok.Tokens, "替代记忆", homeMeta).Shrink(0)
		linkBtn := ui.ButtonBase(c.Key("fg-repl-link-" + targetKey)).Role(ui.RoleButton).
			Label("查看替代记忆").Cursor(ui.CursorPointer).
			Padding(2, 6).Margin(0, 0, 0, -6).Gap(sp1).Radius(radiusSmall).BorderWidth(0).
			AlignItems(ui.Center).MinWidth(0)
		btnHovered, btnFocused := linkBtn.Hovered(), linkBtn.Focused()
		linkBtn.Background(kitui.HoverColor(linkBtn, "fg-repl-link-bg", ui.Transparent, tok.AccentSofter)).
			OnClick(func() {
				a.forgottenPopover.hoverIntent().MarkClicked()
				a.openForgottenReplacement(s, i)
			}).
			Children(func() {
				txt := ui.Text(c, display).FontSize(fsFootnote).TextColor(tok.Accent).SingleLine().MinWidth(0)
				if mono {
					txt.Font(fontMono).FontFeatures("tnum").FontWeight(400)
				} else {
					txt.Font(fontUI).FontWeight(500)
				}
				if i.SupersededByState == "superseded" {
					homeText(c, "（后续已更新）", homeMeta).SingleLine().Shrink(0)
				}
				ui.Icon(c, kitui.IconChev).FontSize(12).TextColor(tok.Accent).Shrink(0)
			})
		anchor = linkBtn
		a.syncForgottenReplacementHover(targetKey, btnHovered, a.forgottenPopover.panelHover, btnFocused)
	})
	a.renderForgottenReplacementPopover(c, anchor, targetKey, s, i)
}

func (a *App) renderForgottenReplacementPopover(c *ui.Context, anchor ui.Element, targetKey string, s *pane, i Item) {
	if !a.forgottenPopover.PopoverOpen || a.forgottenPopover.TargetKey != targetKey {
		return
	}
	panelHovered := false
	ui.PopoverBase(c.Key("forgotten-replacement-popover"), anchor, &a.forgottenPopover.PopoverOpen, func(panel ui.Element) {
		panel.AttachTo(anchor, ui.AnchorTopStart, ui.AnchorBottomStart).Margin(0, 0, 8, 0).Width(440).Padding(0).Gap(0).
			Radius(radiusPopover).Background(tok.BgElevated).Border(1, tok.Border).Shadow(0, 10, 28, 0, tok.ShadowLift).
			Label("替代记忆预览").Transition(kitui.DialogTransition())
		panelHovered = panel.Hovered() || panel.FocusWithin()
		a.forgottenPopover.panelBounds = panel.Bounds()
		panel.Children(func() {
			ui.Row(c).FillWidth().Padding(sp2, sp3).Gap(sp2).AlignItems(ui.Center).
				BorderWidth(0, 0, 1, 0).BorderColor(tok.Border).Children(func() {
				if i.SupersededByState == "superseded" {
					v4NeutralChip(c, "已遗忘 · 后续已更新", "")
				} else {
					kitui.AccentChip(c, &tok.Tokens, "新记忆", "")
				}
				if i.SupersededByDate != "" {
					ui.Text(c, i.SupersededByDate).Font(fontMono).FontSize(fsCaption).FontFeatures("tnum").TextColor(tok.Text3).SingleLine()
				}
				ui.Spacer(c)
				shortID := i.SourceDocument
				if len(shortID) > 8 {
					shortID = strings.TrimRight(shortID[:8], "-")
				}
				ui.Text(c, shortID).Font(fontMono).FontSize(fsCaption).FontFeatures("tnum").TextColor(tok.Text3).SingleLine()
			})
			ui.Scroll(c.Key("fg-repl-scroll-" + targetKey)).MaxHeight(300).FillWidth().TrackScroll(&a.forgottenPopover.Scroll).Children(func() {
				ui.Column(c).FillWidth().Padding(sp3).Gap(sp2).Children(func() {
					if title := strings.TrimSpace(i.ParentTitle); title != "" {
						ui.Text(c, title).Font(fontUI).FontSize(fsBody).FontWeight(600).LineHeight(1.45).TextColor(tok.Text1)
					}
					body := strings.TrimSpace(i.SupersededByContent)
					switch {
					case body != "":
						markdown.View(c.Key("fg-repl-body-"+targetKey), body, a.v4MarkdownOptions(fsFootnote))
					case s.Reading && !i.BodyLoaded:
						homeText(c, "正在读取新记忆内容…", homeMeta)
					default:
						homeText(c, "点击下方按钮打开查看完整正文。", homeMeta)
					}
				})
			})
			actionLabel := "在「记忆」中打开"
			if i.SupersededByState == "superseded" {
				actionLabel = "在遗忘盒子中查看"
			}
			ui.Row(c).FillWidth().Padding(sp2, sp3).BorderWidth(1, 0, 0, 0).BorderColor(tok.Border).Children(func() {
				goBtn := ui.ButtonBase(c.Key("fg-repl-open-" + targetKey)).Role(ui.RoleButton).Label(actionLabel).
					Cursor(ui.CursorPointer).FillWidth().Height(28).Padding(0, sp2).Radius(radius).BorderWidth(0).
					AlignItems(ui.Center).Justify(ui.SpaceBetween)
				goBtn.Background(kitui.HoverColor(goBtn, "fg-repl-open-bg", ui.Transparent, tok.AccentSofter)).
					OnClick(func() { a.openForgottenReplacement(s, i) }).
					Children(func() {
						ui.Text(c, actionLabel).Font(fontUI).FontSize(fsFootnote).FontWeight(500).TextColor(tok.Accent).SingleLine()
						ui.Icon(c, kitui.IconChev).FontSize(14).TextColor(tok.Accent).Shrink(0)
					})
			})
		})
	})
	a.syncForgottenReplacementHover(targetKey, a.forgottenPopover.btnHover, panelHovered, false)
}
