package app

import (
	"context"
	"fmt"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/zwhu/memlane/app/api"
	"github.com/zwhu/memlane/app/settings"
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
	kind                       uint8 // 0=load, 1=read, 2=title
}

func (a *App) captureLoadFence(s *pane) paneFence {
	return paneFence{epoch: a.epoch, authEpoch: a.authEpoch, req: s.request, kind: 0}
}

func (a *App) captureReadFence(s *pane, key string) paneFence {
	return paneFence{epoch: a.epoch, authEpoch: a.authEpoch, req: s.readRequest, rev: a.readingRevisions[key], key: key, kind: 1}
}

func (a *App) captureTitleFence(s *pane, key string) paneFence {
	return paneFence{epoch: a.epoch, authEpoch: a.authEpoch, req: s.titleRequest, rev: a.readingRevisions[key], key: key, kind: 2}
}

func (f paneFence) valid(a *App, s *pane) bool {
	if a.epoch != f.epoch || a.authEpoch != f.authEpoch {
		return false
	}
	switch f.kind {
	case 0:
		if s.request != f.req {
			return false
		}
	case 1:
		if s.readRequest != f.req {
			return false
		}
	case 2:
		if s.titleRequest != f.req {
			return false
		}
	}
	if f.key != "" && a.readingRevisions[f.key] != f.rev {
		return false
	}
	return a.syncReadingIdentity()
}

func cancelPaneLoad(s *pane) {
	if s.cancel != nil {
		s.cancel()
		s.cancel = nil
	}
}

func cancelPaneRead(s *pane) {
	if s.readCancel != nil {
		s.readCancel()
		s.readCancel = nil
	}
}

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

func listPaneHeader(c *ui.Context, label, title string, actions func()) {
	ui.Row(c).Label(label).Height(listHeaderH).Shrink(0).Padding(0, sp3, 0, sp4).
		BorderWidth(0, 0, 1, 0).BorderColor(tok.Border).AlignItems(ui.Center).Gap(sp2).Children(func() {
		ui.Text(c, title).Font(fontUI).FontSize(fsBody).FontWeight(550).TextColor(tok.Text1).SingleLine()
		ui.Spacer(c)
		if actions != nil {
			actions()
		}
	})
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
	original := s.History[last]
	history := append([]Item(nil), s.History[:last]...)
	floor := a.overviewSourceFloor[s]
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

func renderReadingCountFooter(c *ui.Context, label string, loadedCount, totalCount int, loaded, hasMore, hasError, unknownTotal bool) {
	appFooter(c, label).Padding(0, sp4).Children(func() {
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
	})
}

func renderReadingListSkeleton(c *ui.Context, label string) {
	ui.Column(c).Grow(1).MinHeight(0).Padding(sp2, sp4).Gap(sp3).Label(label).Children(func() {
		for range 5 {
			ui.Column(c).FillWidth().Padding(12, sp2).Gap(8).Children(func() {
				ui.Box(c).FillWidth().Height(11).Radius(radiusSmall).Background(tok.Fill2)
				ui.Box(c).Width(240).Height(11).Radius(radiusSmall).Background(tok.Fill2)
				ui.Box(c).Width(140).Height(9).Radius(3).Background(tok.Fill1)
			})
		}
	})
}

func renderDetailSkeleton(c *ui.Context) {
	ui.Column(c).Grow(1).FillWidth().Padding(sp3, sp10, sp8, sp10).Children(func() {
		ui.Column(c).FillWidth().MaxWidth(readerMaxW).Children(func() {
			v4SkeletonGroup(c, 3, 2, false, false)
		})
	})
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

func (a *App) renderDetailCopyFooter(c *ui.Context, label, leftText string, canCopy, hideWhenDisabled bool, onCopy func()) {
	appFooter(c, label).Padding(0, sp6).Gap(sp2).Children(func() {
		if leftText != "" {
			homeText(c, leftText, homeMeta)
		}
		ui.Spacer(c)
		if time.Now().Before(a.projectUI.CopyUntil) {
			homeText(c, a.projectUI.Copied+"已复制", homeMeta)
		}
		if canCopy || !hideWhenDisabled {
			btn := v4OutlineButton(c, "复制正文", v4IconCopy, onCopy)
			if !hideWhenDisabled {
				btn.Disabled(!canCopy)
			}
		}
	})
}

type readingListSpec struct {
	ListKey        string
	ThemeKey       string
	ListLabel      string
	LoadingLabel   string
	EmptyKey       string
	EmptyTitle     string
	EmptyHint      string
	Gap            float32
	EnterRun       uint64
	UseColdStart   bool
	RenderSkeleton func()
	SelectedIndex  func() int
	ShouldReveal   func() bool
	KeepRevealOn   bool
	RowLabel       func(n int) string
	RenderRow      func(n int)
	OnSelect       func(n int)
}

func (a *App) renderReadingList(c *ui.Context, s *pane, spec readingListSpec) {
	if !s.Loaded && s.Loading && len(s.Items) == 0 {
		if spec.RenderSkeleton != nil {
			spec.RenderSkeleton()
		} else {
			renderReadingListSkeleton(c, spec.LoadingLabel)
		}
		return
	}
	if s.Loaded && s.Error == "" && len(s.Items) == 0 {
		v4EmptyState(c, spec.EmptyKey, spec.EmptyTitle, spec.EmptyHint)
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
	s.WidgetList.KeepOffset = true
	s.WidgetList.Label = spec.RowLabel
	s.WidgetList.Selected = &s.ListSelection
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
		a.v4ColdStartPageEnter(c, themed, "knowledge-list-content", spec.EnterRun)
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
