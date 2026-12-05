package app

import (
	"fmt"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/zwhu/memlane/app/api"
	"github.com/zwhu/memlane/app/settings"
)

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
	ListKey         string
	ThemeKey        string
	ListLabel       string
	LoadingLabel    string
	EmptyKey        string
	EmptyTitle      string
	EmptyHint       string
	Gap             float32
	EnterRun        uint64
	UseColdStart    bool
	RenderSkeleton  func()
	SelectedIndex   func() int
	ShouldReveal    func() bool
	KeepRevealOn    bool
	RowLabel        func(n int) string
	RenderRow       func(n int)
	OnSelect        func(n int)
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
