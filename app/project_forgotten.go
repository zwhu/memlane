package app

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/egoist/mygo/ui/markdown"
	"github.com/zwhu/memlane/app/api"
	"github.com/zwhu/memlane/app/reading"
	"github.com/zwhu/memlane/app/settings"
	kitui "github.com/zwhu/memlane/kit/ui"
)

const forgottenPageLimit = 30

func isForgottenRouteUnsupported(err error) bool {
	var apiErr *api.APIError
	return errors.As(err, &apiErr) && (apiErr.IsNotFound() || apiErr.IsUnsupportedCapability())
}

func forgottenItemFromAPI(dataset string, row api.ForgottenMemory) Item {
	title := strings.TrimSpace(row.Title)
	if title == "" {
		title = "未命名记忆"
	}
	return Item{ID: row.ID, Dataset: dataset, Kind: "遗忘盒子", Title: title, SourceDocument: row.SupersededBy, ReadingState: "ready"}
}

func (a *App) loadForgottenMemories(s *pane, silent bool) {
	update := a.Update
	if update == nil || s == nil {
		return
	}
	a.syncReadingIdentity()
	p, ok := a.current()
	if !ok || p.ID == "" {
		s.Loading, s.Loaded, s.Items, s.Selected, s.Error = false, true, nil, nil, ""
		return
	}
	control, hasControl := a.accessClient()
	if !hasControl {
		s.Loading, s.Loaded, s.ForgottenUnsupported, s.Items, s.Selected, s.Error = false, true, true, nil, nil, ""
		return
	}
	ctx, cancel, request, epoch, authEpoch := a.beginPaneLoad(s, 30*time.Second)
	if !silent || !s.Loaded {
		s.Loading = true
	}
	s.ForgottenAppending, s.Error = false, ""
	projectID, dataset := p.ID, p.Dataset
	go func() {
		defer cancel()
		page, err := withAPIClient(control, func(cl *api.Client) (api.ForgottenMemoriesPage, error) {
			return cl.ListForgottenMemories(ctx, projectID, api.ForgottenMemoriesOptions{Limit: forgottenPageLimit})
		})
		update(func() {
			if a.epoch != epoch || a.authEpoch != authEpoch || s.request != request {
				return
			}
			s.Loading = false
			if err != nil {
				if isForgottenRouteUnsupported(err) {
					s.Loaded, s.ForgottenUnsupported, s.Items, s.Selected, s.ForgottenMeta, s.ForgottenNextCursor, s.More, s.Error = true, true, nil, nil, nil, "", false, ""
					return
				}
				if readingUnavailable(err) {
					a.InvalidateReading(dataset)
				}
				s.Error = settings.ControlUserError(err)
				return
			}
			s.Loaded, s.ForgottenUnsupported, s.Error = true, false, ""
			s.ForgottenNextCursor, s.More = page.NextCursor, page.NextCursor != ""
			existingBodies := make(map[string]Item, len(s.Items)+1)
			for _, old := range s.Items {
				if old.BodyLoaded || old.ReadingState == "summary_only" {
					existingBodies[old.ID] = old
				}
			}
			if s.Selected != nil && (s.Selected.BodyLoaded || s.Selected.ReadingState == "summary_only") {
				existingBodies[s.Selected.ID] = *s.Selected
			}
			rows, meta := make([]Item, 0, len(page.Items)), make(map[string]api.ForgottenMemory, len(page.Items))
			for _, row := range page.Items {
				if row.ID == "" {
					continue
				}
				meta[row.ID] = row
				item := forgottenItemFromAPI(dataset, row)
				if prev, ok := existingBodies[row.ID]; ok {
					item.Body, item.BodyLoaded, item.ReadingState = prev.Body, prev.BodyLoaded, prev.ReadingState
				}
				rows = append(rows, item)
			}
			s.Items, s.ForgottenMeta = rows, meta
			if len(rows) == 0 {
				s.Selected = nil
				return
			}
			if s.Selected != nil {
				for _, row := range rows {
					if row.ID == s.Selected.ID {
						copyRow := row
						s.Selected = &copyRow
						if !copyRow.BodyLoaded && copyRow.ReadingState != "summary_only" {
							a.selectForgottenMemory(s, copyRow)
						}
						return
					}
				}
			}
			a.selectForgottenMemory(s, rows[0])
		})
	}()
}

func (a *App) appendForgottenMemories(s *pane) {
	update := a.Update
	p, ok := a.current()
	control, hasControl := a.accessClient()
	if update == nil || s == nil || !s.More || s.Loading || s.ForgottenAppending || s.ForgottenNextCursor == "" || !ok || p.ID == "" || !hasControl {
		return
	}
	s.ForgottenAppending = true
	request, epoch, authEpoch, projectID, dataset, cursor := s.request, a.epoch, a.authEpoch, p.ID, p.Dataset, s.ForgottenNextCursor
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		page, err := withAPIClient(control, func(cl *api.Client) (api.ForgottenMemoriesPage, error) {
			return cl.ListForgottenMemories(ctx, projectID, api.ForgottenMemoriesOptions{Limit: forgottenPageLimit, Cursor: cursor})
		})
		update(func() {
			if a.epoch != epoch || a.authEpoch != authEpoch || s.request != request {
				return
			}
			s.ForgottenAppending = false
			if err != nil {
				if readingUnavailable(err) {
					a.InvalidateReading(dataset)
				}
				return
			}
			s.ForgottenNextCursor, s.More = page.NextCursor, page.NextCursor != ""
			seen := make(map[string]bool, len(s.Items))
			for _, item := range s.Items {
				seen[item.ID] = true
			}
			if s.ForgottenMeta == nil {
				s.ForgottenMeta = make(map[string]api.ForgottenMemory, len(page.Items))
			}
			for _, row := range page.Items {
				if row.ID != "" && !seen[row.ID] {
					seen[row.ID], s.ForgottenMeta[row.ID] = true, row
					s.Items = append(s.Items, forgottenItemFromAPI(dataset, row))
				}
			}
		})
	}()
}

func (a *App) selectForgottenMemory(s *pane, item Item) {
	if s == nil {
		return
	}
	selected := item
	s.Selected = &selected
	if selected.BodyLoaded || selected.ReadingState == "summary_only" {
		s.Reading = false
		return
	}
	update := a.Update
	control, hasControl := a.accessClient()
	if update == nil || !hasControl || selected.Dataset == "" || selected.ID == "" {
		selected.ReadingState, s.Selected, s.Reading = "summary_only", &selected, false
		return
	}
	ctx, cancel, readReq, epoch, authEpoch := a.beginPaneRead(s, 20*time.Second)
	dataset, docID := selected.Dataset, selected.ID
	s.Reading = true
	go func() {
		defer cancel()
		body, err := withAPIClient(control, func(cl *api.Client) (api.DocumentBody, error) {
			return cl.GetKnowledgeDocumentBody(ctx, dataset, docID)
		})
		update(func() {
			if a.epoch != epoch || a.authEpoch != authEpoch || s.readRequest != readReq {
				return
			}
			s.Reading = false
			if err != nil && readingUnavailable(err) {
				a.InvalidateReading(dataset)
				return
			}
			apply := func(target *Item) {
				if err != nil {
					target.ReadingState = "summary_only"
				} else {
					target.Body, target.BodyLoaded, target.ReadingState = body.Content, true, "ready"
				}
			}
			if s.Selected != nil && s.Selected.ID == docID {
				apply(s.Selected)
			}
			for n := range s.Items {
				if s.Items[n].ID == docID {
					apply(&s.Items[n])
				}
			}
		})
	}()
}

func (a *App) restoreForgottenMemory(s *pane, target Item) {
	if a.projectUI.RestoreBusy || target.ID == "" {
		return
	}
	p, ok := a.current()
	if !ok || p.ID == "" {
		a.projectUI.RestoreError = "当前项目不可用，无法恢复记忆"
		return
	}
	control, hasControl := a.accessClient()
	if !hasControl {
		a.projectUI.RestoreError = "控制面服务不可用，无法恢复记忆"
		return
	}
	if !a.syncReadingIdentity() || a.projectUI.RestoreTarget == nil || a.projectUI.RestoreTarget.Key() != target.Key() {
		return
	}
	a.projectUI.RestoreBusy, a.projectUI.RestoreError = true, ""
	a.projectUI.RestoreGeneration++
	gen, authEpoch, projectID, projectIdx, dataset := a.projectUI.RestoreGeneration, a.authEpoch, p.ID, a.project, p.Dataset
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		_, err := withAPIClient(control, func(cl *api.Client) (api.RestoreForgottenMemoryResponse, error) {
			return cl.RestoreForgottenMemory(ctx, projectID, target.ID)
		})
		a.Update(func() {
			if gen != a.projectUI.RestoreGeneration {
				return
			}
			a.projectUI.RestoreBusy = false
			if authEpoch != a.authEpoch || !a.syncReadingIdentity() {
				return
			}
			if err != nil {
				if readingUnavailable(err) {
					a.InvalidateReading(dataset)
				}
				a.projectUI.RestoreError = formatControlError(err)
				return
			}
			a.projectUI.RestoreTarget, a.projectUI.RestoreError, a.overview.RefreshAt = nil, "", time.Time{}
			cur, hasCur := a.current()
			sameProject := hasCur && a.page == "知识" && cur.ID == projectID && a.project == projectIdx
			if s != nil {
				selectedWasTarget := s.Selected != nil && s.Selected.ID == target.ID
				s.Items, _ = spliceDeletedItem(s.Items, target)
				if sameProject && a.kind == "遗忘盒子" {
					if selectedWasTarget {
						s.Selected = nil
						if len(s.Items) > 0 {
							a.selectForgottenMemory(s, s.Items[0])
						}
					}
					a.loadForgottenMemories(s, true)
				} else {
					if selectedWasTarget {
						s.Selected = nil
					}
					s.Loaded, s.ForgottenNextCursor, s.More = false, "", false
				}
			}
			if kp := a.paneFor(appRoute{Page: "知识", Project: projectIdx, Kind: "知识"}.Key()); kp != nil {
				kp.Knowledge.CheckedVersion = ""
				if sameProject && kp.Knowledge.Initialized {
					a.requestKnowledgeFeed(kp, knowledgeKeepRange)
				} else {
					kp.Loaded, kp.Knowledge.Initialized = false, false
				}
			}
		})
	}()
}

func (a *App) forgottenPage(c *ui.Context, s *pane) {
	if !s.Loaded && !s.Loading && s.Error == "" && a.Update != nil {
		a.loadForgottenMemories(s, false)
	}
	if s.More && s.Loaded && !s.Loading && !s.ForgottenAppending && s.ListScroll.MaxY > 0 && s.ListScroll.Y >= s.ListScroll.MaxY-160 {
		a.appendForgottenMemories(s)
	}
	opts := kitui.ReadingPaneOptions{
		Key:         "project-reading-split",
		ListWidth:   &a.layout.ProjectListWidth,
		ListPaneKey: "forgotten-list-pane",
		ListHeader:  func() { a.projectNavigation(c) },
		ListToolbar: func() {
			ui.Row(c).FillWidth().Padding(sp3, sp4, sp2, sp4).Gap(sp2).AlignItems(ui.Center).Shrink(0).Children(func() {
				homeText(c, "已被新结论替代的旧记忆", homeMeta).SingleLine().MinWidth(0)
				ui.Spacer(c)
				kitui.RefreshAction(c, &tok.Tokens, "刷新遗忘盒子", func() { a.loadForgottenMemories(s, false) })
			})
			renderReadingErrorRow(c, s.Error, "重试读取", func() { a.loadForgottenMemories(s, false) })
		},
		ListBody:        func() { a.forgottenList(c, s) },
		ListFooterLabel: "遗忘盒子加载状态",
		ListFooter: func() {
			readingCountFooterContent(c, len(s.Items), len(s.Items), s.Loaded, s.More, s.Error != "", true)
		},
		DetailPaneKey:     "forgotten-detail-panel",
		DetailFooterLabel: "遗忘盒子阅读栏",
	}
	if s.Selected == nil {
		opts.DetailFooter = func() { homeText(c, "只读查看 · 可随时恢复", homeMeta) }
		switch {
		case !s.Loaded && s.Loading && s.Error == "":
		case s.Loaded && len(s.Items) == 0 && s.Error == "":
			opts.DetailEmpty, opts.DetailEmptyTitle, opts.DetailEmptyHint = true, "遗忘盒子为空", "被新结论完整替代的旧记忆会收纳在这里，随时可查阅或恢复。"
		default:
			opts.DetailEmpty, opts.DetailEmptyTitle, opts.DetailEmptyHint = true, "选择一条已遗忘记忆", s.Error
		}
		kitui.SplitReadingShell(c, &tok.Tokens, opts)
		return
	}
	i := s.Selected
	key, scroll := i.Key(), projectDetailScroll(s, i.Key())
	opts.DetailHeaderKey = "forgotten-detail-header"
	opts.DetailHeaderBorder = scroll.Y > 2
	opts.DetailHeader = func() {
		detailToolbarRow(c, "遗忘盒子内容工具栏", func() {
			v4CategoryChip(c, "已遗忘")
			if p, ok := a.current(); ok && p.Name != "" {
				homeText(c, p.Name, homeBody).SingleLine()
			}
			if i.SourceDocument != "" {
				homeText(c, "· 已被新结论替代", homeMeta).SingleLine().MinWidth(0)
			}
			ui.Spacer(c)
			if a.Config.ProjectControl != nil {
				kitui.SmallPrimaryButton(c, &tok.Tokens, "恢复记忆", func() {
					itemCopy := *i
					a.projectUI.RestoreTarget, a.projectUI.RestoreError = &itemCopy, ""
				}).Label("恢复已遗忘记忆").Disabled(a.projectUI.RestoreBusy)
			}
		})
		homeText(c, i.Title, homeHeading).FontSize(fsTitle).LineHeight(1.35).MinWidth(0).MaxLines(4)
	}
	opts.DetailLoading = s.Reading && !i.BodyLoaded
	opts.DetailScrollKey = "forgotten-detail-scroll-" + key
	opts.DetailScroll = scroll
	opts.DetailBody = func() {
		if i.BodyLoaded && strings.TrimSpace(i.Body) != "" {
			markdown.View(c.Key("forgotten-body-"+key), i.Body, a.v4MarkdownOptions(fsReading))
		} else {
			ui.Text(c, "该记忆已被新结论替代，当前仅展示标题与替代关系。恢复后将重新生效，并可在「记忆」中查看完整正文。").
				Font(fontUI).FontSize(fsReading).FontWeight(400).LineHeight(1.8).TextColor(tok.Text2)
		}
		ui.Column(c).FillWidth().Margin(sp4, 0, 0, 0).BorderWidth(1, 0, 0, 0).BorderColor(tok.Border).Padding(sp4, 0, 0, 0).Gap(sp2).Children(func() {
			kitui.KVRow(c, &tok.Tokens, "记忆标识", i.ID, true, nil)
			if i.SourceDocument != "" {
				kitui.KVRow(c, &tok.Tokens, "替代记忆", i.SourceDocument, true, nil)
			}
		})
	}
	_, canCopy := reading.CopyBody(i.Body, i.BodyLoaded && strings.TrimSpace(i.Body) != "", false)
	opts.DetailFooter = func() {
		a.detailCopyFooterContent(c, "只读 · 已停止参与自动召回", canCopy, true, func() {
			if s.Selected != nil && s.Selected.Key() == i.Key() {
				c.WriteClipboard(s.Selected.Body)
				a.copyFeedback("正文")
			}
		})
	}
	kitui.SplitReadingShell(c, &tok.Tokens, opts)
	a.forgottenRestoreDialog(c, s, *i)
}

func (a *App) forgottenList(c *ui.Context, s *pane) {
	a.renderReadingList(c, s, readingListSpec{
		ListKey: "forgotten-list-" + a.routeKey(), ThemeKey: "forgotten-list-content",
		ListLabel: "遗忘盒子列表", EmptyKey: "forgotten-empty", EmptyTitle: "暂无已遗忘记忆", Gap: sp1,
		RenderSkeleton: func() {
			ui.Column(c).Grow(1).MinHeight(0).Padding(sp1, sp2, sp3, sp2).Label("正在读取遗忘盒子…").Children(func() {
				kitui.SkeletonGroup(c, &tok.Tokens, 4, 2, false, false)
			})
		},
		RowLabel: func(n int) string { return s.Items[n].Title },
		RenderRow: func(n int) {
			i := s.Items[n]
			kitui.MetaListCard(c, &tok.Tokens, kitui.MetaListCardOptions{
				Key:       "fitem-" + i.Key(),
				TitleSlot: func() { kitui.InlineMarkdown(c, &tok.Tokens, i.Title, fsFootnote, 500, 1.5, tok.Text1).MaxLines(2) },
				Badges: func() {
					v4CategoryChip(c, "已遗忘")
					if i.SourceDocument != "" {
						homeText(c, "已被新结论替代", homeMeta).SingleLine().MinWidth(0)
					}
				},
			})
		},
		OnSelect: func(n int) { a.projectUI.InfoOpen = false; a.selectForgottenMemory(s, s.Items[n]) },
	})
}

func (a *App) forgottenRestoreDialog(c *ui.Context, s *pane, i Item) {
	if a.projectUI.RestoreTarget == nil || a.projectUI.RestoreTarget.Key() != i.Key() {
		return
	}
	open, target := true, *a.projectUI.RestoreTarget
	kitui.Dialog(c, &tok.Tokens, &open, kitui.DialogOptions{
		Key: "project-forgotten-restore-" + target.Key(), Title: fmt.Sprintf("恢复『%s』？", projectDeleteTitle(target)),
		Width: kitui.DialogSmall, CancelText: "取消", CancelDisabled: a.projectUI.RestoreBusy,
		ConfirmText: "确认恢复", ConfirmLabel: "确认恢复已遗忘记忆", ConfirmDisabled: a.projectUI.RestoreBusy,
		OnCancel: func() {
			if !a.projectUI.RestoreBusy {
				a.projectUI.RestoreTarget, a.projectUI.RestoreError = nil, ""
			}
		},
		OnConfirm: func() { a.restoreForgottenMemory(s, target) },
		Body: func() {
			ui.Text(c, "恢复后，这条记忆会重新回到「记忆」列表并参与检索；替代它的结论将移入遗忘盒子。").
				Font(fontUI).FontSize(fsBody).TextColor(tok.Text2).LineHeight(1.6)
			if a.projectUI.RestoreError != "" {
				ui.Text(c, a.projectUI.RestoreError).Font(fontUI).FontSize(fsCaption).TextColor(tok.Danger).LineHeight(1.5)
			}
		},
	})
	if !open && !a.projectUI.RestoreBusy {
		a.projectUI.RestoreTarget, a.projectUI.RestoreError = nil, ""
	}
}
