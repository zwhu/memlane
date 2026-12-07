package app

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/egoist/mygo/ui/markdown"
	"github.com/zwhu/memlane/app/api"
	"github.com/zwhu/memlane/app/reading"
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
				s.Items = reading.AppendDistinct(s.Items, extra, Item.Key)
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
			if silent {
				for _, old := range s.Items {
					if old.BodyLoaded && old.ReadingState == "ready" {
						bodies[old.ID] = old
					}
				}
				if s.Selected != nil && s.Selected.BodyLoaded && s.Selected.ReadingState == "ready" {
					bodies[s.Selected.ID] = *s.Selected
				}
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
					}
				}
				rows = append(rows, item)
			}
			s.Items, s.ForgottenMeta = rows, meta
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
			a.selectForgottenMemory(s, rows[0])
		})
	}()
}

func (a *App) selectForgottenMemory(s *pane, item Item) {
	if s == nil {
		return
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
			})
		})
	}()
}

func (a *App) forgottenPage(c *ui.Context, s *pane) {
	if !s.Loaded && !s.Loading && s.Error == "" && a.Update != nil {
		a.loadForgottenMemories(s, false)
	}
	if s.More && s.Loaded && !s.Loading && !s.ForgottenAppending && s.Error == "" && reading.NearRawListEnd(s.ListScroll.Y, s.ListScroll.MaxY) {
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
			a.renderReadingList(c, s, readingListSpec{
				ListKey: "forgotten-list-" + a.routeKey(), ThemeKey: "forgotten-list-content",
				ListLabel: "遗忘盒子列表", LoadingLabel: "正在读取遗忘盒子…", EmptyKey: "forgotten-empty", EmptyTitle: "暂无已遗忘记忆",
				Gap: sp1, SkeletonCount: 4, CompactSkeletonPad: true,
				RowLabel: func(n int) string { return s.Items[n].Title },
				RenderRow: func(n int) {
					i := s.Items[n]
					kitui.MetaListCard(c, &tok.Tokens, kitui.MetaListCardOptions{
						Key:       "fitem-" + i.Key(),
						TitleSlot: func() { kitui.InlineMarkdown(c, &tok.Tokens, i.Title, fsFootnote, 500, 1.5, tok.Text1).MaxLines(2) },
						Badges: func() {
							v4NeutralChip(c, "已遗忘", "记忆状态：已遗忘")
							if i.SourceDocument != "" {
								homeText(c, "已被新结论替代", homeMeta).SingleLine().MinWidth(0)
							}
						},
					})
				},
				OnSelect: func(n int) { a.projectUI.InfoOpen = false; a.selectForgottenMemory(s, s.Items[n]) },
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
		opts.DetailFooter = func() { homeText(c, "只读查看 · 已停止参与自动召回", homeMeta) }
		if s.Loaded && len(s.Items) == 0 && s.Error == "" {
			opts.DetailEmpty, opts.DetailEmptyTitle, opts.DetailEmptyHint = true, "遗忘盒子为空", "被新结论完整替代的旧记忆会收纳在这里，供只读查阅，不再参与自动召回。"
		} else if s.Loaded || !s.Loading || s.Error != "" {
			opts.DetailEmpty, opts.DetailEmptyTitle, opts.DetailEmptyHint = true, "选择一条已遗忘记忆", s.Error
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
				val, mono := i.SourceDocument, true
				if title := strings.TrimSpace(i.ParentTitle); title != "" {
					val, mono = title+"（"+i.SourceDocument+"）", false
				}
				kitui.KVRow(c, &tok.Tokens, "替代记忆", val, mono, nil)
			}
		})
	}
	_, canCopy := reading.CopyBody(i.Body, i.BodyLoaded && i.ReadingState == "ready" && strings.TrimSpace(i.Body) != "", i.ReadingState == "unavailable")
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
