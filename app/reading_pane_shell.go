package app

import (
	"context"
	"fmt"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/zwhu/memlane/app/api"
	"github.com/zwhu/memlane/app/settings"
	kitui "github.com/zwhu/memlane/kit/ui"
)

type (
	Document             = api.Document
	Session              = api.Session
	QA                   = api.QA
	Trace                = api.Trace
	SessionDetail        = api.SessionDetail
	Item                 = api.Item
	KnowledgeRecallStats = api.KnowledgeRecallStats
)

// paneFence captures the epoch/request/revision tuple needed to discard stale
// async callbacks on the UI thread without duplicating fence checks everywhere.
type paneFence struct {
	epoch, authEpoch, req, rev uint64
	key                        string
	kind                       uint8 // 0=load, 1=read
}

func (a *App) captureLoadFence(s *pane) paneFence {
	return paneFence{epoch: a.epoch, authEpoch: a.authEpoch, req: s.request}
}

func (a *App) captureReadFence(s *pane, key string) paneFence {
	return paneFence{epoch: a.epoch, authEpoch: a.authEpoch, req: s.readRequest, rev: a.readingRevisions[key], key: key, kind: 1}
}

func (f paneFence) valid(a *App, s *pane) bool {
	if a.epoch != f.epoch || a.authEpoch != f.authEpoch {
		return false
	}
	if (f.kind == 0 && s.request != f.req) || (f.kind == 1 && s.readRequest != f.req) {
		return false
	}
	if f.key != "" && a.readingRevisions[f.key] != f.rev {
		return false
	}
	return a.syncReadingIdentity()
}

func cancelPaneCtx(fn *context.CancelFunc) {
	if *fn != nil {
		(*fn)()
		*fn = nil
	}
}

func cancelPaneLoad(s *pane) { cancelPaneCtx(&s.cancel) }
func cancelPaneRead(s *pane) { cancelPaneCtx(&s.readCancel) }

func (a *App) beginPaneRead(s *pane, timeout time.Duration) (context.Context, context.CancelFunc, uint64, uint64, uint64) {
	cancelPaneRead(s)
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	s.readCancel = cancel
	s.readRequest++
	return ctx, cancel, s.readRequest, a.epoch, a.authEpoch
}

func (a *App) beginPaneLoad(s *pane, timeout time.Duration) (context.Context, context.CancelFunc, uint64, uint64, uint64) {
	cancelPaneLoad(s)
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	s.cancel = cancel
	s.request++
	return ctx, cancel, s.request, a.epoch, a.authEpoch
}

func (a *App) failPaneLoad(s *pane, dataset string, err error) {
	s.Error = settings.ControlUserError(err)
	if readingUnavailable(err) {
		a.InvalidateReading(dataset)
	}
}

func (a *App) runProjectMutation(busy *bool, errText *string, gen *uint64, timeout time.Duration, run func(context.Context) (string, error), onDone func(string, error)) {
	*busy, *errText = true, ""
	*gen++
	runGen, authEpoch := *gen, a.authEpoch
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), timeout)
		defer cancel()
		res, err := run(ctx)
		a.Update(func() {
			if runGen != *gen {
				return
			}
			*busy = false
			if authEpoch != a.authEpoch || !a.syncReadingIdentity() {
				return
			}
			onDone(res, err)
		})
	}()
}

func updatePaneItem(s *pane, match func(*Item) bool, fn func(*Item)) {
	if s.Selected != nil && match(s.Selected) {
		fn(s.Selected)
	}
	for i := range s.Items {
		if match(&s.Items[i]) {
			fn(&s.Items[i])
		}
	}
}

func applyCommonPageMeta(s *pane, resp api.KnowledgePage) {
	s.CommonNextCursor, s.CommonPrevCursor, s.CommonHasPrev, s.CommonTotalFiltered = resp.NextCursor, resp.PrevCursor, resp.HasPrev, resp.TotalFiltered
}

func clearRecallFilter(s *pane) {
	s.Knowledge.RecallFilter, s.Knowledge.RecallAgentID, s.Knowledge.RecallEventID = nil, "", ""
}

func (a *App) returnFromSource(s *pane) {
	s.SubagentParent, s.SubagentParentPage, s.SessionSubagents = nil, nil, false
	if s.SourceReturn != nil {
		location := s.SourceReturn
		s.SourceReturn, s.History = nil, nil
		a.restoreReadingLocation(location)
		return
	}
	if len(s.History) == 0 {
		return
	}
	last := len(s.History) - 1
	original, history, floor := s.History[last], append([]Item(nil), s.History[:last]...), a.overviewSourceFloor[s]
	a.selectItem(s, original)
	s.History = history
	a.clampOverviewFloor(s, floor, len(history))
}

func formatControlError(err error) string {
	if msg := settings.ControlUserError(err); msg != "" {
		return msg
	}
	return err.Error()
}

func filterOutDataset(items []Item, dataset string) []Item {
	if len(items) == 0 {
		return nil
	}
	if dataset == "" {
		clear(items)
		return nil
	}
	kept := items[:0]
	for _, row := range items {
		if !api.SameDataset(row.Dataset, dataset) {
			kept = append(kept, row)
		}
	}
	clear(items[len(kept):])
	if len(kept) == 0 {
		return nil
	}
	return kept
}

func renderReadingErrorRow(c *ui.Context, errText, retryLabel string, onRetry func()) {
	if errText == "" {
		return
	}
	ui.Row(c).FillWidth().Padding(sp1, sp4).Gap(sp2).AlignItems(ui.Center).Shrink(0).Children(func() {
		homeText(c, "读取未完成 · "+errText, homeMeta).MaxLines(2)
		projectLink(c, retryLabel, onRetry)
	})
}

func readingCountFooterContent(c *ui.Context, loadedCount, totalCount int, loaded, hasMore, hasError, unknownTotal bool) {
	if loaded || loadedCount > 0 {
		homeText(c, fmt.Sprintf("已载入 %d 项", loadedCount), homeMeta)
	}
	ui.Spacer(c)
	switch {
	case !loaded || hasError:
	case unknownTotal && hasMore:
		homeText(c, "向下滚动加载更多", homeMeta)
	case hasMore:
		homeText(c, fmt.Sprintf("共 %d 条 · 向下滚动加载", totalCount), homeMeta)
	case totalCount > 0:
		homeText(c, fmt.Sprintf("共 %d 条", totalCount), homeMeta)
	}
}

func detailToolbarRow(c *ui.Context, label string, content func()) {
	ui.Row(c).Label(label).FillWidth().MinHeight(28).Padding(0, 0, sp4, 0).Gap(sp2).AlignItems(ui.Center).
		BorderWidth(0, 0, 1, 0).BorderColor(tok.Border).Children(content)
}

func detailHeaderContainer(c *ui.Context, key string, showBorder bool, content func()) {
	border := ui.Transparent
	if showBorder {
		border = tok.Border
	}
	ui.Column(c.Key(key)).FillWidth().Shrink(0).Padding(sp6, sp10, sp2, sp10).
		BorderWidth(0, 0, 1, 0).BorderColor(border).Children(func() {
		ui.Column(c).FillWidth().MaxWidth(readerMaxW).Gap(sp3).Children(content)
	})
}

func detailScrollBody(c *ui.Context, key string, scroll *ui.ScrollState, topPad float32, content func()) {
	ui.Scroll(c.Key(key)).Grow(1).MinHeight(0).FillWidth().TrackScroll(scroll).Padding(topPad, sp10, sp8, sp10).Children(func() {
		ui.Column(c).FillWidth().MaxWidth(readerMaxW).Gap(sp4).Children(content)
	})
}

func renderDetailSection(c *ui.Context, title string, topMargin float32, body func()) {
	ui.Column(c).FillWidth().Margin(topMargin, 0, 0, 0).Padding(sp4, 0, 0, 0).Gap(sp2).
		BorderWidth(1, 0, 0, 0).BorderColor(tok.Border).Children(func() {
		if title != "" {
			ui.Text(c, title).Font(fontUI).FontSize(fsCaption).FontWeight(600).TextColor(tok.Text3).SingleLine()
		}
		body()
	})
}

func renderPreviewSkeleton(c *ui.Context, barH1, barH2 float32) {
	ui.Box(c).FillWidth().Height(barH1).Radius(radiusSmall).Background(tok.Fill2)
	ui.Box(c).Width(180).Height(barH2).Radius(radiusSmall).Background(tok.Fill1)
}

func (a *App) renderInfoPopoverAnchor(c *ui.Context, key string, i Item) {
	anchor := readingAction(c, "内容信息", readingInfo, func() {
		a.projectUI.InfoOpen, a.projectUI.InfoKey, a.projectUI.MenuOpen = !a.projectUI.InfoOpen, key, false
	})
	if a.projectUI.InfoKey != key {
		a.projectUI.InfoOpen = false
	}
	a.contentInformation(c, anchor, i)
}

func (a *App) detailCopyFooterContent(c *ui.Context, leftText string, canCopy, hideWhenDisabled bool, onCopy func()) {
	if leftText != "" {
		homeText(c, leftText, homeMeta)
	}
	ui.Spacer(c)
	if time.Now().Before(a.projectUI.CopyUntil) {
		homeText(c, a.projectUI.Copied+"已复制", homeMeta)
	}
	if canCopy || !hideWhenDisabled {
		btn := kitui.OutlineButton(c, &tok.Tokens, "复制正文", kitui.IconCopy, onCopy)
		if !hideWhenDisabled {
			btn.Disabled(!canCopy)
		}
	}
}

func (a *App) renderDetailCopyFooter(c *ui.Context, label, leftText string, canCopy, hideWhenDisabled bool, onCopy func()) {
	kitui.PaneFooter(c, &tok.Tokens, label, func() {
		a.detailCopyFooterContent(c, leftText, canCopy, hideWhenDisabled, onCopy)
	}).Padding(0, sp6)
}

type readingListSpec struct {
	ListKey, ThemeKey, ListLabel, LoadingLabel string
	EmptyKey, EmptyTitle, EmptyHint            string
	Gap                                        float32
	SkeletonCount                              int
	CompactSkeletonPad                         bool
	EnterRun                                   uint64
	UseColdStart, KeepRevealOn                 bool
	SelectedIndex                              func() int
	ShouldReveal                               func() bool
	RowLabel                                   func(n int) string
	RenderRow, OnSelect                        func(n int)
}

func (a *App) renderReadingList(c *ui.Context, s *pane, spec readingListSpec) {
	if !s.Loaded && s.Loading && len(s.Items) == 0 {
		cnt := spec.SkeletonCount
		if cnt <= 0 {
			cnt = 5
		}
		col := ui.Column(c).Grow(1).MinHeight(0).Label(spec.LoadingLabel)
		if spec.CompactSkeletonPad {
			col.Padding(sp1, sp2, sp3, sp2)
		} else {
			col.Padding(sp2, sp4)
		}
		col.Children(func() { kitui.SkeletonGroup(c, &tok.Tokens, cnt, 2, false, false) })
		return
	}
	if s.Loaded && s.Error == "" && len(s.Items) == 0 {
		kitui.EmptyState(c, &tok.Tokens, spec.EmptyKey, spec.EmptyTitle, spec.EmptyHint)
		return
	}
	if spec.SelectedIndex != nil {
		s.ListSelection = spec.SelectedIndex()
	} else {
		s.ListSelection = -1
		for n, item := range s.Items {
			if s.Selected != nil && s.Selected.Key() == item.Key() {
				s.ListSelection = n
				break
			}
		}
	}
	s.WidgetList.Key = func(n int) any { return s.Items[n].Key() }
	s.WidgetList.KeepOffset, s.WidgetList.Label, s.WidgetList.Selected = true, spec.RowLabel, &s.ListSelection
	reveal := s.Selected != nil && s.ListSelection >= 0 && s.RevealItem == s.Selected.Key()
	if spec.ShouldReveal != nil {
		reveal = spec.ShouldReveal()
	}
	if reveal {
		s.WidgetList.ScrollTo(s.ListSelection, ui.Center)
		if !spec.KeepRevealOn {
			s.RevealItem = ""
		}
	}
	gap := spec.Gap
	if gap == 0 {
		gap = 4
	}
	themeCtx := c
	if spec.ThemeKey != "" {
		themeCtx = c.Key(spec.ThemeKey)
	}
	themed := ui.Themed(themeCtx, listTheme).Grow(1).MinHeight(0).FillWidth().Background(ui.Transparent)
	if spec.UseColdStart {
		a.poseEnter.ColdStartPageEnter(c, themed, "knowledge-list-content", spec.EnterRun)
	}
	themed.Children(func() {
		ui.List(c.Key(spec.ListKey), &s.WidgetList, len(s.Items), spec.RenderRow).
			Label(spec.ListLabel).Grow(1).MinHeight(0).TrackScroll(&s.ListScroll).
			Padding(sp1, sp2, sp3, sp2).Gap(gap).OnChange(func() {
			if s.ListSelection >= 0 && s.ListSelection < len(s.Items) {
				spec.OnSelect(s.ListSelection)
			}
		})
	})
}
