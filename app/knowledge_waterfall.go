package app

import (
	"context"
	"fmt"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/zwhu/memlane/app/api"
	"github.com/zwhu/memlane/app/reading"
	"github.com/zwhu/memlane/app/settings"
)

const (
	knowledgeBatch                = reading.KnowledgeBatchSize
	knowledgeInset        float32 = pageInset
	knowledgeGap          float32 = sectionGap
	knowledgeBodySize     float32 = fsReading
	knowledgeBodyLine     float32 = 22
	knowledgePreviewLines         = 3
)

// Only presentation metadata is retained beyond the displayed batch. Bodies
// remain process-local and use the existing shared, four-slot reading scheduler.
type knowledgeFeedQuery struct {
	SortByRecalls          bool
	Category, Agent, Event string
}

type knowledgeFeedState struct {
	Initialized, Detail  bool
	ListEnter            uint64
	ListEnterAt          time.Time
	Catalog              []Item
	Columns              map[string]int
	Measurements         map[string]knowledgeCardMeasurement
	Copied               string
	CopyUntil            time.Time
	RecallPending        int
	RecallRequest        uint64
	RecallChecked        map[string]bool
	RecallNext           time.Time
	SortByRecalls        bool
	CountsLoaded         bool
	RecallOrderPending   bool
	CountsError          string
	RecallFilter         map[string]bool
	RecallAgentID        string
	RecallEventID        string
	CategoryFilter       string
	V2Mode               bool
	NextCursor           string
	PrevCursor           string
	HasPrev              bool
	Prepending           bool
	AutoPrependArmed     bool
	TotalFiltered        int
	ServerCategoryCounts map[string]int
	ServerBaseTotal      int
	CatalogVersion       string
	LoadedQuery          knowledgeFeedQuery
	CatalogCheck         uint64
	LatestChange           api.KnowledgeChange
	PendingChange          api.KnowledgeChange
	CheckedVersion         string
	Appending            bool
}

// enforceListSlidingWindow caps active list items to maxActiveListItems (300)
// from the front and releases evicted per-item UI state so deep cursor
// pagination stays bounded in heap and frame time.
func enforceListSlidingWindow(s *pane) {
	enforceListSlidingWindowDir(s, true)
}

func enforceListSlidingWindowDir(s *pane, trimFront bool) {
	if s == nil {
		return
	}
	kept, evicted := reading.EnforceSlidingWindowDir(s.Items, trimFront)
	if len(evicted) == 0 {
		return
	}
	if trimFront {
		drop := len(evicted)
		if s.Knowledge.V2Mode {
			s.Knowledge.HasPrev = true
			s.Knowledge.PrevCursor = ""
		}
		if s.ListSelection >= 0 {
			s.ListSelection -= drop
			if s.ListSelection < 0 {
				s.ListSelection = -1
			}
		}
	} else {
		if s.Knowledge.V2Mode {
			s.More = true
			s.Knowledge.NextCursor = ""
		}
		if s.ListSelection >= maxActiveListItems {
			s.ListSelection = -1
		}
	}
	s.Items = kept
	selectedKey := ""
	if s.Selected != nil {
		selectedKey = s.Selected.Key()
	}
	for _, row := range evicted {
		key := row.Key()
		if key == selectedKey {
			continue
		}
		delete(s.Knowledge.Measurements, key)
		delete(s.Knowledge.Columns, key)
		delete(s.DetailScroll, key)
		delete(s.DetailScroll, key+"/tools")
		delete(s.DetailScroll, key+"/subagents")
		delete(s.Technical, key)
	}
}

type knowledgeCardMeasurement struct {
	Body, State   string
	Width, Height float32
}

var knowledgeQuote = ui.MustParseSVG([]byte(`<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 24 24" fill="currentColor"><path d="M3 13c0-6 3-9 8-10v4c-3 1-4 3-4 5h4v9H3zm12 0c0-6 3-9 8-10v4c-3 1-4 3-4 5h4v9h-8z"/></svg>`))
var knowledgeSource = homeSVG(`<path d="m10 13 4-4M8 16l-2 2a4 4 0 0 1-6-6l5-5a4 4 0 0 1 6 0M16 8l2-2a4 4 0 0 1 6 6l-5 5a4 4 0 0 1-6 0" transform="translate(1 0) scale(.9)"/>`)

func (a *App) startKnowledgeListEntrance(s *pane) {
	a.motionRuns.projectList++
	s.Knowledge.ListEnter = a.motionRuns.projectList
	s.Knowledge.ListEnterAt = time.Now()
}

func (a *App) loadKnowledgeFeed(s *pane) {
	a.requestKnowledgeFeed(s, knowledgeReload)
}

type knowledgeFeedIntent int

const (
	knowledgeReload knowledgeFeedIntent = iota
	knowledgeKeepRange
	knowledgeCheckForChanges
	knowledgeOpenChange
)

func (a *App) requestKnowledgeFeed(s *pane, intent knowledgeFeedIntent) {
	a.syncReadingIdentity()
	p, ok := a.current()
	update := a.Update
	if !ok || update == nil {
		return
	}
	target := s.Knowledge.PendingChange
	if intent != knowledgeCheckForChanges {
		a.cancelTitles(s)
	}
	if s.cancel != nil {
		s.cancel()
	}
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	s.cancel = cancel
	s.request++
	request, epoch, authEpoch := s.request, a.epoch, a.authEpoch
	s.Knowledge.Initialized, s.Loading, s.Error = true, true, ""
	s.Knowledge.Appending = false
	s.Knowledge.Prepending = false
	s.Knowledge.AutoPrependArmed = false
	s.Knowledge.RecallRequest++
	s.Knowledge.RecallPending = 0
	s.Knowledge.RecallChecked = nil
	control, hasControl := a.accessClient()
	query := knowledgeFeedQuery{
		SortByRecalls: s.Knowledge.SortByRecalls, Category: s.Knowledge.CategoryFilter,
		Agent: s.Knowledge.RecallAgentID, Event: s.Knowledge.RecallEventID,
	}
	recallStartedAt := a.overviewState.V2RecallStartedAt
	go func() {
		defer cancel()
		failClosed := func(err error) {
			update(func() {
				if epoch != a.epoch || authEpoch != a.authEpoch || request != s.request || !a.syncReadingIdentity() {
					return
				}
				s.Loading = false
				s.Error = settings.ControlUserError(err)
				if readingUnavailable(err) {
					a.InvalidateReading(p.Dataset)
					s.Knowledge.Catalog = nil
				}
			})
		}
		if !hasControl {
			failClosed(fmt.Errorf("控制面服务不可用，无法加载知识目录"))
			return
		}
		if p.Dataset == "" {
			failClosed(fmt.Errorf("项目正在登记，内容归属尚未确认"))
			return
		}
		sortParam := "date"
		if query.SortByRecalls {
			sortParam = "recall"
		}
		opts := v2KnowledgePageOpts{}
		if intent == knowledgeOpenChange {
			opts.AnchorDocID = target.DocID
		}
		v2Resp, v2Err := control.listKnowledgePage(ctx, p.ID, sortParam, query.Category, query.Agent, query.Event, knowledgeBatch, opts)
		if v2Err == nil {
			mapped := mapKnowledgePage(v2Resp.Items, recallStartedAt)
			baseTotal := v2Resp.TotalFiltered
			if query.Category != "" && len(v2Resp.CategoryCounts) > 0 {
				sum := 0
				for _, cnt := range v2Resp.CategoryCounts {
					sum += cnt
				}
				baseTotal = sum
			}
			update(func() {
				if epoch != a.epoch || authEpoch != a.authEpoch || request != s.request || !a.syncReadingIdentity() {
					return
				}
				s.Loading = false
				s.Error = ""
				s.Knowledge.CheckedVersion = v2Resp.CatalogVersion
				if intent == knowledgeCheckForChanges && !a.applyCatalogChangeNow(s, v2Resp) {
					return
				}
				if intent == knowledgeOpenChange && (len(mapped) == 0 || mapped[0].ID != target.DocID || mapped[0].Dataset != p.Dataset) {
					s.Error = "这条记忆已不在当前列表中"
					return
				}
				// A warm revalidation of the same catalog keeps the loaded cursor
				// range and its hydrated rows, including the current scroll position.
				emptyProject := v2Resp.DatasetID == p.Dataset && len(mapped) == 0 && v2Resp.TotalFiltered == 0 &&
					!v2Resp.HasMore && !v2Resp.HasPrev && !s.Locating && query.Category == "" && query.Agent == "" && query.Event == "" && len(s.Knowledge.RecallFilter) == 0
				if emptyProject {
					a.clearEmptyProjectReading(s)
				}
				if !emptyProject && intent == knowledgeKeepRange && s.Loaded && s.Knowledge.V2Mode && query == s.Knowledge.LoadedQuery &&
					v2Resp.CatalogVersion != "" && v2Resp.CatalogVersion == s.Knowledge.CatalogVersion {
					a.ensureKnowledgeSelection(s)
					return
				}
				s.Knowledge.V2Mode = true
				s.Knowledge.LoadedQuery = query
				s.Knowledge.NextCursor = v2Resp.NextCursor
				s.Knowledge.PrevCursor = v2Resp.PrevCursor
				s.Knowledge.HasPrev = v2Resp.HasPrev
				s.Knowledge.Prepending = false
				s.Knowledge.TotalFiltered = v2Resp.TotalFiltered
				s.Knowledge.ServerCategoryCounts = v2Resp.CategoryCounts
				s.Knowledge.ServerBaseTotal = baseTotal
				s.Knowledge.CatalogVersion = v2Resp.CatalogVersion
				s.Knowledge.LatestChange = v2Resp.LatestChange
				s.Knowledge.PendingChange = api.KnowledgeChange{}
				if intent == knowledgeOpenChange && newerKnowledgeChange(v2Resp.LatestChange, target) {
					s.Knowledge.PendingChange = v2Resp.LatestChange
				}
				s.Knowledge.CountsLoaded = true
				s.Knowledge.CountsError = ""
				s.Knowledge.Catalog = nil
				a.withdrawChangedReadingBody(s, mapped)
				if !s.Loaded && len(s.Items) == 0 && len(mapped) > 0 {
					a.startKnowledgeListEntrance(s)
				}
				s.Items = mapped
				s.More = v2Resp.HasMore
				s.Loaded = true
				a.syncProjectCatalogVersion(p.ID, p.Dataset, v2Resp.CatalogVersion)
				if intent == knowledgeOpenChange {
					s.ListScroll.Y = 0
					s.RevealItem = ""
					s.WidgetList.ScrollTo(0, ui.Start)
					a.projectUI.InfoOpen = false
					a.selectItem(s, mapped[0])
				} else {
					a.ensureKnowledgeSelection(s)
				}
				a.hydrateKnowledgeCards(s)
			})
			return
		}
		failClosed(v2Err)
	}()
}

func (a *App) clearEmptyProjectReading(s *pane) {
	if s.readCancel != nil {
		s.readCancel()
		s.readCancel = nil
	}
	s.readRequest++
	s.Selected, s.HomeAnchor, s.History, s.SourcePage, s.SourceReturn = nil, nil, nil, nil, nil
	s.Reading, s.ReadingSource, s.Knowledge.Detail = false, false, false
	a.projectUI.InfoOpen = false
}

func (a *App) ensureKnowledgeSelection(s *pane) {
	if s.Locating {
		return
	}
	if s.Selected == nil && len(s.Items) > 0 {
		a.selectReadingItem(s, s.Items[0], false)
	} else if s.Selected != nil && s.Selected.Document != nil && !s.Selected.BodyLoaded && !s.Reading {
		// Leaving the project cancels its reader. Resume that selection on return.
		a.selectReadingItem(s, *s.Selected, false)
	}
}

func mapKnowledgePage(rows []v2KnowledgeItem, recallStartedAt string) []Item {
	mapped := make([]Item, 0, len(rows))
	for _, row := range rows {
		if row.DocID != "" {
			mapped = append(mapped, row.toItem(recallStartedAt))
		}
	}
	return mapped
}
