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
)

const forgottenPageLimit = 30

func isForgottenRouteUnsupported(err error) bool {
	var apiErr *api.APIError
	if errors.As(err, &apiErr) {
		return apiErr.IsNotFound() || apiErr.IsUnsupportedCapability()
	}
	return legacyReadingRouteMissing(err)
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
	if s.cancel != nil {
		s.cancel()
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	s.cancel = cancel
	s.request++
	request, epoch, authEpoch := s.request, a.epoch, a.authEpoch
	if !silent || !s.Loaded {
		s.Loading = true
	}
	s.ForgottenAppending, s.Error = false, ""
	projectID, dataset := p.ID, p.Dataset
	go func() {
		defer cancel()
		client, err := newAppAPIClient(control)
		var page api.ForgottenMemoriesPage
		if err == nil {
			page, err = client.ListForgottenMemories(ctx, projectID, api.ForgottenMemoriesOptions{Limit: forgottenPageLimit})
		}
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
	if update == nil || s == nil || !s.More || s.Loading || s.ForgottenAppending || s.ForgottenNextCursor == "" {
		return
	}
	p, ok := a.current()
	control, hasControl := a.accessClient()
	if !ok || p.ID == "" || !hasControl {
		return
	}
	s.ForgottenAppending = true
	request, epoch, authEpoch, projectID, dataset, cursor := s.request, a.epoch, a.authEpoch, p.ID, p.Dataset, s.ForgottenNextCursor
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		client, err := newAppAPIClient(control)
		var page api.ForgottenMemoriesPage
		if err == nil {
			page, err = client.ListForgottenMemories(ctx, projectID, api.ForgottenMemoriesOptions{Limit: forgottenPageLimit, Cursor: cursor})
		}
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
	if s.readCancel != nil {
		s.readCancel()
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	s.readCancel = cancel
	s.readRequest++
	s.Reading = true
	readReq, epoch, authEpoch, dataset, docID := s.readRequest, a.epoch, a.authEpoch, selected.Dataset, selected.ID
	go func() {
		defer cancel()
		client, err := newAppAPIClient(control)
		var body api.DocumentBody
		if err == nil {
			body, err = client.GetKnowledgeDocumentBody(ctx, dataset, docID)
		}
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
		client, err := newAppAPIClient(control)
		if err == nil {
			_, err = client.RestoreForgottenMemory(ctx, projectID, target.ID)
		}
		a.Update(func() {
			if gen != a.projectUI.RestoreGeneration {
				return
			}
			a.projectUI.RestoreBusy = false
			if authEpoch != a.authEpoch || !a.syncReadingIdentity() {
				return
			}
			if err != nil {
				msg := settings.ControlUserError(err)
				if msg == "" {
					msg = err.Error()
				}
				if readingUnavailable(err) {
					a.InvalidateReading(dataset)
				}
				a.projectUI.RestoreError = msg
				return
			}
			a.projectUI.RestoreTarget, a.projectUI.RestoreError, a.overview.RefreshAt = nil, "", time.Time{}
			cur, hasCur := a.current()
			sameProject := hasCur && a.page == "知识" && cur.ID == projectID && a.project == projectIdx
			if s != nil {
				kept := make([]Item, 0, len(s.Items))
				for _, row := range s.Items {
					if row.ID != target.ID {
						kept = append(kept, row)
					}
				}
				s.Items = kept
				if sameProject && a.kind == "遗忘盒子" {
					if s.Selected != nil && s.Selected.ID == target.ID {
						s.Selected = nil
						if len(kept) > 0 {
							a.selectForgottenMemory(s, kept[0])
						}
					}
					a.loadForgottenMemories(s, true)
				} else {
					if s.Selected != nil && s.Selected.ID == target.ID {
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
	readingSplit(c, "project-reading-split", &a.layout.ProjectListWidth, func() {
		ui.Column(c.Key("forgotten-list-pane")).Fill().Background(tok.Bg).Children(func() {
			ui.Row(c.Key("project-view-navigation")).Label("项目列表头部").Height(listHeaderH).Shrink(0).Padding(0, sp4).BorderWidth(0, 0, 1, 0).BorderColor(tok.Border).AlignItems(ui.Center).Children(func() {
				a.projectTabs(c)
				ui.Spacer(c)
			})
			ui.Column(c.Key("forgotten-list-body")).Grow(1).MinHeight(0).FillWidth().Children(func() {
				ui.Row(c).FillWidth().Padding(sp3, sp4, sp2, sp4).Gap(sp2).AlignItems(ui.Center).Shrink(0).Children(func() {
					homeText(c, "已被新结论替代的旧记忆", homeMeta).SingleLine().MinWidth(0)
					ui.Spacer(c)
					refreshAction(c, "刷新遗忘盒子", func() { a.loadForgottenMemories(s, false) })
				})
				if s.Error != "" {
					ui.Row(c).FillWidth().Padding(sp1, sp4).Gap(sp2).AlignItems(ui.Center).Shrink(0).Children(func() {
						homeText(c, "读取未完成 · "+s.Error, homeMeta).MaxLines(2)
						projectLink(c, "重试读取", func() { a.loadForgottenMemories(s, false) })
					})
				}
				ui.Column(c.Key("forgotten-list-viewport")).Grow(1).MinHeight(0).FillWidth().Clip().Children(func() { a.forgottenList(c, s) })
			})
			appFooter(c, "遗忘盒子加载状态").Padding(0, sp4).Children(func() {
				if s.Loaded && len(s.Items) > 0 {
					homeText(c, fmt.Sprintf("已载入 %d 项", len(s.Items)), homeMeta)
				}
				ui.Spacer(c)
				switch {
				case !s.Loaded || s.Error != "":
				case s.More:
					homeText(c, "向下滚动加载更多", homeMeta)
				case len(s.Items) > 0:
					homeText(c, fmt.Sprintf("共 %d 条", len(s.Items)), homeMeta)
				}
			})
		})
	}, func() { a.forgottenDetail(c, s) })
}

func (a *App) forgottenList(c *ui.Context, s *pane) {
	if !s.Loaded && s.Loading && len(s.Items) == 0 {
		ui.Column(c).Grow(1).MinHeight(0).Padding(sp1, sp2, sp3, sp2).Gap(sp1).Label("正在读取遗忘盒子…").Children(func() { v4SkeletonGroup(c, 4, 2, false, false) })
		return
	}
	if s.Loaded && s.Error == "" && len(s.Items) == 0 {
		v4EmptyState(c, "forgotten-empty", "暂无已遗忘记忆", "")
		return
	}
	s.ListSelection = -1
	for n, item := range s.Items {
		if s.Selected != nil && s.Selected.Key() == item.Key() {
			s.ListSelection = n
			break
		}
	}
	s.WidgetList.Key = func(n int) any { return s.Items[n].Key() }
	s.WidgetList.KeepOffset, s.WidgetList.Selected = true, &s.ListSelection
	s.WidgetList.Label = func(n int) string { return s.Items[n].Title }
	ui.Themed(c.Key("forgotten-list-content"), listTheme).Grow(1).MinHeight(0).FillWidth().Background(ui.Transparent).Children(func() {
		ui.List(c.Key("forgotten-list-"+a.routeKey()), &s.WidgetList, len(s.Items), func(n int) {
			i := s.Items[n]
			ui.Column(c.Key("fitem-"+i.Key())).FillWidth().MinWidth(0).Padding(sp3).Gap(sp2).Children(func() {
				v4InlineMarkdown(c, i.Title, fsFootnote, 500, 1.5, tok.Text1).MaxLines(2)
				ui.Row(c).FillWidth().MinWidth(0).AlignItems(ui.Center).Gap(sp2).Children(func() {
					v4CategoryChip(c, "已遗忘")
					if i.SourceDocument != "" {
						homeText(c, "已被新结论替代", homeMeta).SingleLine().MinWidth(0)
					}
				})
			})
		}).Label("遗忘盒子列表").Grow(1).MinHeight(0).TrackScroll(&s.ListScroll).Padding(sp1, sp2, sp3, sp2).Gap(sp1).OnChange(func() {
			if s.ListSelection >= 0 && s.ListSelection < len(s.Items) {
				a.projectUI.InfoOpen = false
				a.selectForgottenMemory(s, s.Items[s.ListSelection])
			}
		})
	})
}

func (a *App) forgottenDetail(c *ui.Context, s *pane) {
	ui.Column(c.Key("forgotten-detail-panel")).Grow(1).MinWidth(0).MinHeight(0).Background(tok.Bg).Children(func() {
		if s.Selected == nil {
			switch {
			case !s.Loaded && s.Loading && s.Error == "":
				ui.Column(c).Grow(1).MinHeight(0).FillWidth()
			case s.Loaded && len(s.Items) == 0 && s.Error == "":
				v4EmptyState(c, "forgotten-reader-empty", "遗忘盒子为空", "被新结论完整替代的旧记忆会收纳在这里，随时可查阅或恢复。")
			default:
				v4EmptyState(c, "forgotten-reader-select", "选择一条已遗忘记忆", s.Error)
			}
			appFooter(c, "遗忘盒子阅读栏").Padding(0, sp6).Children(func() { homeText(c, "只读查看 · 可随时恢复", homeMeta) })
			return
		}
		i := s.Selected
		key, scroll := i.Key(), projectDetailScroll(s, i.Key())
		headerBorder := ui.Transparent
		if scroll.Y > 2 {
			headerBorder = tok.Border
		}
		ui.Column(c.Key("forgotten-detail-header")).FillWidth().Shrink(0).Padding(sp6, sp10, sp2, sp10).BorderWidth(0, 0, 1, 0).BorderColor(headerBorder).Children(func() {
			ui.Column(c).FillWidth().MaxWidth(readerMaxW).Gap(sp3).Children(func() {
				ui.Row(c).Label("遗忘盒子内容工具栏").FillWidth().MinHeight(28).Padding(0, 0, sp4, 0).Gap(sp2).AlignItems(ui.Center).
					BorderWidth(0, 0, 1, 0).BorderColor(tok.Border).Children(func() {
					v4CategoryChip(c, "已遗忘")
					if p, ok := a.current(); ok && p.Name != "" {
						homeText(c, p.Name, homeBody).SingleLine()
					}
					if i.SourceDocument != "" {
						homeText(c, "· 已被新结论替代", homeMeta).SingleLine().MinWidth(0)
					}
					ui.Spacer(c)
					if a.Config.ProjectControl != nil {
						v4SmallPrimaryButton(c, "恢复记忆", func() {
							itemCopy := *i
							a.projectUI.RestoreTarget, a.projectUI.RestoreError = &itemCopy, ""
						}).Label("恢复已遗忘记忆").Disabled(a.projectUI.RestoreBusy)
					}
				})
				homeText(c, i.Title, homeHeading).FontSize(fsTitle).LineHeight(1.35).MinWidth(0).MaxLines(4)
			})
		})
		ui.Column(c.Key("forgotten-detail-body")).Grow(1).MinHeight(0).FillWidth().Children(func() {
			if s.Reading && !i.BodyLoaded {
				ui.Column(c).Grow(1).FillWidth().Padding(sp3, sp10, sp8, sp10).Children(func() {
					ui.Column(c).FillWidth().MaxWidth(readerMaxW).Children(func() { v4SkeletonGroup(c, 3, 2, false, false) })
				})
				return
			}
			ui.Scroll(c.Key("forgotten-detail-scroll-"+key)).Grow(1).MinHeight(0).FillWidth().TrackScroll(scroll).Padding(sp3, sp10, sp8, sp10).Children(func() {
				ui.Column(c).FillWidth().MaxWidth(readerMaxW).Gap(sp4).Children(func() {
					if i.BodyLoaded && strings.TrimSpace(i.Body) != "" {
						markdown.View(c.Key("forgotten-body-"+key), i.Body, a.v4MarkdownOptions(fsReading))
					} else {
						ui.Text(c, "该记忆已被新结论替代，当前仅展示标题与替代关系。恢复后将重新生效，并可在「记忆」中查看完整正文。").
							Font(fontUI).FontSize(fsReading).FontWeight(400).LineHeight(1.8).TextColor(tok.Text2)
					}
					a.forgottenSupersededNote(c, *i)
				})
			})
		})
		_, canCopy := reading.CopyBody(i.Body, i.BodyLoaded && strings.TrimSpace(i.Body) != "", false)
		appFooter(c, "遗忘盒子阅读栏").Padding(0, sp6).Gap(sp2).Children(func() {
			homeText(c, "只读 · 已停止参与自动召回", homeMeta)
			ui.Spacer(c)
			if time.Now().Before(a.projectUI.CopyUntil) {
				homeText(c, a.projectUI.Copied+"已复制", homeMeta)
			}
			if canCopy {
				v4OutlineButton(c, "复制正文", v4IconCopy, func() {
					if s.Selected != nil && s.Selected.Key() == i.Key() {
						c.WriteClipboard(s.Selected.Body)
						a.copyFeedback("正文")
					}
				})
			}
		})
		a.forgottenRestoreDialog(c, s, *i)
	})
}

func (a *App) forgottenSupersededNote(c *ui.Context, i Item) {
	metaRow := func(label, val string) {
		ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(sp2).Children(func() {
			homeText(c, label, homeMeta).Shrink(0)
			ui.Text(c, val).Font(fontMono).FontSize(fsFootnote).TextColor(tok.Text2).SingleLine().MinWidth(0)
		})
	}
	ui.Column(c).FillWidth().Margin(sp4, 0, 0, 0).BorderWidth(1, 0, 0, 0).BorderColor(tok.Border).Padding(sp4, 0, 0, 0).Gap(sp2).Children(func() {
		metaRow("记忆标识", i.ID)
		if i.SourceDocument != "" {
			metaRow("替代记忆", i.SourceDocument)
		}
	})
}

func (a *App) forgottenRestoreDialog(c *ui.Context, s *pane, i Item) {
	if a.projectUI.RestoreTarget == nil || a.projectUI.RestoreTarget.Key() != i.Key() {
		return
	}
	open, target := true, *a.projectUI.RestoreTarget
	v4Dialog(c, &open, v4DialogOptions{
		Key: "project-forgotten-restore-" + target.Key(), Title: fmt.Sprintf("恢复『%s』？", projectDeleteTitle(target)),
		Width: v4DialogSmall, CancelText: "取消", CancelDisabled: a.projectUI.RestoreBusy,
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
