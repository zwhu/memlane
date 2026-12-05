package app

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/zwhu/memlane/app/api"
	"github.com/zwhu/memlane/app/reading"
	"github.com/zwhu/memlane/app/settings"
	"github.com/zwhu/memlane/app/shell"
)

const (
	knowledgeBatch                = reading.KnowledgeBatchSize
	knowledgeInset        float32 = pageInset
	knowledgeGap          float32 = sectionGap
	knowledgeBodySize     float32 = fsReading
	knowledgeBodyLine     float32 = 22
	knowledgePreviewLines         = 3
)

type knowledgeFeedQuery struct {
	SortByRecalls          bool
	Category, Agent, Event string
}

type knowledgeCardMeasurement struct {
	Body, State   string
	Width, Height float32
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
	LatestChange         api.KnowledgeChange
	PendingChange        api.KnowledgeChange
	CheckedVersion       string
	Appending            bool
}

type knowledgeFeedIntent int

const (
	knowledgeReload knowledgeFeedIntent = iota
	knowledgeKeepRange
	knowledgeCheckForChanges
	knowledgeOpenChange
)

func enforceListSlidingWindow(s *pane) { enforceListSlidingWindowDir(s, true) }

func enforceListSlidingWindowDir(s *pane, trimFront bool) {
	if s == nil {
		return
	}
	kept, evicted := reading.EnforceSlidingWindowDir(s.Items, trimFront)
	if len(evicted) == 0 {
		return
	}
	if trimFront {
		if s.Knowledge.V2Mode {
			s.Knowledge.HasPrev, s.Knowledge.PrevCursor = true, ""
		}
		if s.ListSelection >= 0 {
			s.ListSelection = max(-1, s.ListSelection-len(evicted))
		}
	} else {
		if s.Knowledge.V2Mode {
			s.More, s.Knowledge.NextCursor = true, ""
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

func (a *App) startKnowledgeListEntrance(s *pane) {
	a.motionRuns.projectList++
	s.Knowledge.ListEnter = a.motionRuns.projectList
	s.Knowledge.ListEnterAt = time.Now()
}

func (a *App) loadKnowledgeFeed(s *pane) { a.requestKnowledgeFeed(s, knowledgeReload) }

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
	s.Knowledge.Appending, s.Knowledge.Prepending, s.Knowledge.AutoPrependArmed = false, false, false
	s.Knowledge.RecallRequest++
	s.Knowledge.RecallPending, s.Knowledge.RecallChecked = 0, nil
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
				s.Loading, s.Error = false, settings.ControlUserError(err)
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
		if v2Err != nil {
			failClosed(v2Err)
			return
		}
		mapped := mapKnowledgePage(v2Resp.Items, recallStartedAt)
		baseTotal := v2Resp.TotalFiltered
		if query.Category != "" && len(v2Resp.CategoryCounts) > 0 {
			baseTotal = 0
			for _, cnt := range v2Resp.CategoryCounts {
				baseTotal += cnt
			}
		}
		update(func() {
			if epoch != a.epoch || authEpoch != a.authEpoch || request != s.request || !a.syncReadingIdentity() {
				return
			}
			s.Loading, s.Error, s.Knowledge.CheckedVersion = false, "", v2Resp.CatalogVersion
			if intent == knowledgeCheckForChanges && !a.applyCatalogChangeNow(s, v2Resp) {
				return
			}
			if intent == knowledgeOpenChange && (len(mapped) == 0 || mapped[0].ID != target.DocID || mapped[0].Dataset != p.Dataset) {
				s.Error = "这条记忆已不在当前列表中"
				return
			}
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
			s.Knowledge.V2Mode, s.Knowledge.LoadedQuery = true, query
			s.Knowledge.NextCursor, s.Knowledge.PrevCursor, s.Knowledge.HasPrev = v2Resp.NextCursor, v2Resp.PrevCursor, v2Resp.HasPrev
			s.Knowledge.Prepending, s.Knowledge.TotalFiltered = false, v2Resp.TotalFiltered
			s.Knowledge.ServerCategoryCounts, s.Knowledge.ServerBaseTotal = v2Resp.CategoryCounts, baseTotal
			s.Knowledge.CatalogVersion, s.Knowledge.LatestChange = v2Resp.CatalogVersion, v2Resp.LatestChange
			s.Knowledge.PendingChange = api.KnowledgeChange{}
			if intent == knowledgeOpenChange && newerKnowledgeChange(v2Resp.LatestChange, target) {
				s.Knowledge.PendingChange = v2Resp.LatestChange
			}
			s.Knowledge.CountsLoaded, s.Knowledge.CountsError, s.Knowledge.Catalog = true, "", nil
			a.withdrawChangedReadingBody(s, mapped)
			if !s.Loaded && len(s.Items) == 0 && len(mapped) > 0 {
				a.startKnowledgeListEntrance(s)
			}
			s.Items, s.More, s.Loaded = mapped, v2Resp.HasMore, true
			a.syncProjectCatalogVersion(p.ID, p.Dataset, v2Resp.CatalogVersion)
			if intent == knowledgeOpenChange {
				s.ListScroll.Y, s.RevealItem = 0, ""
				s.WidgetList.ScrollTo(0, ui.Start)
				a.projectUI.InfoOpen = false
				a.selectItem(s, mapped[0])
			} else {
				a.ensureKnowledgeSelection(s)
			}
			a.hydrateKnowledgeCards(s)
		})
	}()
}

func (a *App) clearEmptyProjectReading(s *pane) {
	if s.readCancel != nil {
		s.readCancel()
		s.readCancel = nil
	}
	s.readRequest++
	s.Selected, s.HomeAnchor, s.History, s.SourcePage, s.SourceReturn = nil, nil, nil, nil, nil
	s.Reading, s.ReadingSource, s.Knowledge.Detail, a.projectUI.InfoOpen = false, false, false, false
}

func (a *App) ensureKnowledgeSelection(s *pane) {
	if s.Locating {
		return
	}
	if s.Selected == nil && len(s.Items) > 0 {
		a.selectReadingItem(s, s.Items[0], false)
	} else if s.Selected != nil && s.Selected.Document != nil && !s.Selected.BodyLoaded && !s.Reading {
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

func (a *App) appendKnowledgeBatch(s *pane) {
	if s.Loading || s.Error != "" || !s.More {
		return
	}
	if s.Knowledge.V2Mode {
		if !s.Knowledge.Appending && a.Update != nil && (s.Knowledge.NextCursor != "" || len(s.Items) > 0) {
			a.loadAdjacentKnowledgePage(s, false, false)
		}
		return
	}
	rows := a.filteredKnowledgeCatalog(s)
	end := min(len(s.Items)+knowledgeBatch, len(rows))
	if end <= len(s.Items) {
		s.More = false
		return
	}
	s.Items, s.More = append(s.Items, rows[len(s.Items):end]...), end < len(rows)
	a.hydrateKnowledgeCards(s)
}

func (a *App) prependKnowledgeBatch(s *pane) { a.prependKnowledgeBatchWithReveal(s, false) }

func (a *App) prependKnowledgeBatchWithReveal(s *pane, centerJunction bool) {
	if s.Loading || s.Error != "" || !s.Knowledge.V2Mode || !s.Knowledge.HasPrev || s.Knowledge.Prepending || a.Update == nil || len(s.Items) == 0 {
		return
	}
	a.loadAdjacentKnowledgePage(s, true, centerJunction)
}

func (a *App) loadAdjacentKnowledgePage(s *pane, backward, centerJunction bool) {
	p, ok := a.current()
	control, hasControl := a.accessClient()
	if !ok || !hasControl || p.ID == "" {
		return
	}
	opts := v2KnowledgePageOpts{Cursor: s.Knowledge.NextCursor, Direction: "next"}
	if backward {
		s.Knowledge.Prepending, s.Knowledge.AutoPrependArmed = true, false
		opts = v2KnowledgePageOpts{Cursor: s.Knowledge.PrevCursor, Direction: "prev"}
		if opts.Cursor == "" {
			opts.AnchorDocID = s.Items[0].ID
		}
	} else {
		s.Knowledge.Appending = true
		if opts.Cursor == "" && len(s.Items) > 0 {
			opts.AnchorDocID = s.Items[len(s.Items)-1].ID
		}
	}
	request, epoch, authEpoch := s.request, a.epoch, a.authEpoch
	sortParam := "date"
	if s.Knowledge.SortByRecalls {
		sortParam = "recall"
	}
	cat, ra, re, recallStartedAt := s.Knowledge.CategoryFilter, s.Knowledge.RecallAgentID, s.Knowledge.RecallEventID, a.overviewState.V2RecallStartedAt
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		resp, err := control.listKnowledgePage(ctx, p.ID, sortParam, cat, ra, re, knowledgeBatch, opts)
		a.Update(func() {
			if epoch != a.epoch || authEpoch != a.authEpoch || request != s.request || !a.syncReadingIdentity() {
				return
			}
			if backward {
				s.Knowledge.Prepending = false
			} else {
				s.Knowledge.Appending = false
			}
			if err != nil {
				if isControlInvalidCursor(err) {
					s.Knowledge.NextCursor, s.Knowledge.PrevCursor, s.Knowledge.HasPrev, s.More, s.Error = "", "", false, false, ""
					a.loadKnowledgeFeed(s)
					return
				}
				s.Error = settings.ControlUserError(err)
				if readingUnavailable(err) {
					a.InvalidateReading(p.Dataset)
				}
				return
			}
			mapped := mapKnowledgePage(resp.Items, recallStartedAt)
			a.withdrawChangedReadingBody(s, mapped)
			if backward {
				if prefix := reading.DistinctPageRows(s.Items, mapped, Item.Key); len(prefix) > 0 {
					s.Items = append(prefix, s.Items...)
					if s.ListSelection >= 0 {
						s.ListSelection += len(prefix)
					}
					enforceListSlidingWindowDir(s, false)
					if centerJunction {
						s.WidgetList.ScrollTo(min(len(prefix), len(s.Items)-1), ui.Center)
					} else if s.ListScroll.MaxY > 0 {
						s.WidgetList.ScrollTo(min(len(prefix), len(s.Items)-1), ui.Start)
					}
				}
				s.Knowledge.PrevCursor, s.Knowledge.HasPrev = resp.PrevCursor, resp.HasPrev
			} else {
				s.Items = reading.AppendDistinct(s.Items, mapped, Item.Key)
				enforceListSlidingWindowDir(s, true)
				s.Knowledge.NextCursor, s.More = resp.NextCursor, resp.HasMore
			}
			s.Knowledge.TotalFiltered = resp.TotalFiltered
			a.hydrateKnowledgeCards(s)
		})
	}()
}

func (a *App) hydrateKnowledgeCards(s *pane) {
	if a.Update == nil {
		return
	}
	if s.titleCtx == nil || s.titleCtx.Err() != nil {
		s.titleCtx, s.titleCancel = context.WithCancel(context.Background())
	}
	ctx, epoch, authEpoch, request, generation := s.titleCtx, a.epoch, a.authEpoch, s.titleRequest, a.readingGeneration(s)
	client, v2Mode := a.Client, s.Knowledge.V2Mode
	scheduleIndex := func(n int) bool {
		row := s.Items[n]
		if row.BodyLoaded || row.Preview != "" || row.ReadingState == "ready" || row.ReadingState == "pending" || row.ReadingState == "failed" || row.ReadingState == "unavailable" {
			return false
		}
		i, revision := row, a.readingRevisions[row.Key()]
		s.Items[n].ReadingState = "pending"
		go func() {
			result, err := a.titles.read(ctx, client, i, generation, false, true)
			a.Update(func() {
				if ctx.Err() != nil || epoch != a.epoch || authEpoch != a.authEpoch || request != s.titleRequest || revision != a.readingRevisions[i.Key()] || !a.syncReadingIdentity() {
					return
				}
				if err != nil {
					a.handleReadingFailure(i, err)
				}
				for idx, cur := range s.Items {
					if cur.Key() != i.Key() {
						continue
					}
					if err != nil {
						s.Items[idx].ReadingState = "failed"
						if readingUnavailable(err) {
							s.Items[idx].ReadingState = "unavailable"
						}
						return
					}
					if v2Mode {
						s.Items[idx].Preview = firstReadingSentenceLimit(strings.TrimSpace(itemPresentation(result).VisibleBody), 240)
						s.Items[idx].ReadingState = "ready"
						if s.Items[idx].Title == "" {
							s.Items[idx].Title = result.Title
						}
					} else {
						s.Items[idx].Body, s.Items[idx].BodyLoaded, s.Items[idx].BodyTruncated, s.Items[idx].ReadingState = result.Body, true, result.BodyTruncated, "ready"
					}
					if s.Selected != nil && s.Selected.Key() == i.Key() && !s.Selected.BodyLoaded && !s.Reading {
						updated := result
						s.Selected = &updated
					}
					return
				}
			})
		}()
		return true
	}
	start, end := titlePreheatRange(s)
	scheduled := 0
	for n := start; n < end && scheduled < maxTitlePreheatWindow; n++ {
		if scheduleIndex(n) {
			scheduled++
		}
	}
	if !v2Mode && scheduled < maxTitlePreheatWindow {
		for n := 0; n < len(s.Items) && scheduled < maxTitlePreheatWindow; n++ {
			if (n < start || n >= end) && scheduleIndex(n) {
				scheduled++
			}
		}
	}
}

func knowledgeCardBody(i Item) string {
	if !i.BodyLoaded {
		return ""
	}
	return strings.TrimSpace(itemPresentation(i).VisibleBody)
}

func knowledgeDateLabel(i Item) string {
	date := i.Date
	if i.Document != nil {
		if day, ok := documentKnowledgeDay(*i.Document, time.Local); ok {
			date = day
		} else {
			date = ""
		}
	}
	if date == "" {
		return "来源日期未知"
	}
	if t, ok := officialTime(date); ok {
		return t.In(time.Local).Format("2006-01-02")
	}
	return date
}

func (c ProjectControlClient) knowledgeRecall(ctx context.Context, i Item) (*KnowledgeRecallStats, error) {
	var result KnowledgeRecallStats
	if err := c.request(ctx, "GET", "/v1/knowledge/recalls?dataset_id="+url.QueryEscape(i.Dataset)+"&document_id="+url.QueryEscape(i.ID), nil, &result); err != nil {
		return nil, err
	}
	if result.Count < 0 || (result.Count > 0 && result.StartedAt == "") {
		return nil, fmt.Errorf("召回统计尚未确认")
	}
	return &result, nil
}

func knowledgeRecallLabel(c *ui.Context, i Item) {
	if i.Kind == "知识" {
		v4RecallChip(c, i)
	}
}

func knowledgeCardRecall(i Item) (string, string) {
	if i.RecallStats == nil {
		return "召回 —", "已记录的检索命中次数尚未读到，请稍后重试。"
	}
	tip := "已记录的检索命中次数（仅统计已落账的 Agent 检索命中，人工阅读不计入；统计写入失败不阻断召回）。"
	if i.RecallStats.StartedAt != "" {
		tip += "自 " + displayDate(i.RecallStats.StartedAt) + " 起记录，旧历史不补算。"
	}
	if i.RecallStats.LastRecalledAt != "" {
		tip += " 最近命中：" + displayDate(i.RecallStats.LastRecalledAt)
	}
	return fmt.Sprintf("召回 %d", i.RecallStats.Count), tip
}

func (a *App) loadKnowledgeCardRecalls(s *pane) {
	if s.Knowledge.V2Mode {
		return
	}
	client, ok := a.accessClient()
	if !ok || a.Update == nil || s.Loading || !s.Loaded || s.Knowledge.RecallPending != 0 {
		return
	}
	if s.Knowledge.RecallChecked == nil || time.Now().After(s.Knowledge.RecallNext) {
		s.Knowledge.RecallChecked, s.Knowledge.RecallNext = map[string]bool{}, time.Now().Add(30*time.Second)
	}
	var rows []Item
	for _, i := range s.Items {
		if i.ReadingState != "unavailable" && !s.Knowledge.RecallChecked[i.Key()] {
			rows = append(rows, i)
			s.Knowledge.RecallChecked[i.Key()] = true
		}
	}
	if len(rows) == 0 {
		return
	}
	s.Knowledge.RecallRequest++
	request, epoch, parent := s.Knowledge.RecallRequest, a.epoch, s.titleCtx
	s.Knowledge.RecallPending = len(rows)
	if parent == nil {
		parent = context.Background()
	}
	jobs := make(chan Item, len(rows))
	for _, i := range rows {
		jobs <- i
	}
	close(jobs)
	for range min(4, len(rows)) {
		go func() {
			for i := range jobs {
				ctx, cancel := context.WithTimeout(parent, 2*time.Second)
				stats, _ := client.knowledgeRecall(ctx, i)
				cancel()
				a.Update(func() {
					if epoch != a.epoch || request != s.Knowledge.RecallRequest {
						return
					}
					s.Knowledge.RecallPending--
					if !a.syncReadingIdentity() {
						return
					}
					for n, row := range s.Items {
						if row.Key() == i.Key() {
							if row.ReadingState == "unavailable" {
								s.Items[n].RecallStats = nil
							} else {
								s.Items[n].RecallStats = stats
							}
							return
						}
					}
				})
			}
		}()
	}
}

func legacyReadingRouteMissing(err error) bool {
	var e *api.APIError
	return errors.As(err, &e) && e.IsNotFound() && e.Code == ""
}

func (a *App) syncProjectCatalogVersion(projectID, datasetID, catalogVersion string) {
	for _, p := range a.access.Directory.Projects {
		if (projectID != "" && p.ID == projectID) || (datasetID != "" && p.Dataset == datasetID) {
			q := a.projectQueueStateForAsync(p)
			if catalogVersion != "" {
				q.KnowledgeCatalogVersion = catalogVersion
			}
			q.StateVersion++
			return
		}
	}
}

func (a *App) handleKnowledgeCatalogVersionChanged(projectID, datasetID, newVersion string) {
	if a.page != "知识" || a.kind != "知识" {
		return
	}
	cur, ok := a.current()
	if !ok || cur.ID != projectID || cur.Dataset != datasetID {
		return
	}
	s := a.state()
	if s == nil || !s.Loaded || s.Loading || s.Knowledge.Appending || s.Knowledge.Prepending || newVersion == "" || newVersion == s.Knowledge.CheckedVersion {
		return
	}
	a.verifySelectedKnowledgeVersion(s)
	a.requestKnowledgeFeed(s, knowledgeCheckForChanges)
}

func newerKnowledgeChange(next, previous api.KnowledgeChange) bool {
	if next.DocID == "" || next == previous {
		return false
	}
	if previous.DocID == "" || next.ChangedAt != previous.ChangedAt {
		return previous.DocID == "" || next.ChangedAt > previous.ChangedAt
	}
	if next.DocID == previous.DocID {
		return next.ContentHash != previous.ContentHash
	}
	return next.DocID > previous.DocID
}

func (a *App) applyCatalogChangeNow(s *pane, page v2ProjectKnowledgeResponse) bool {
	pending := api.KnowledgeChange{}
	if newerKnowledgeChange(page.LatestChange, s.Knowledge.LatestChange) {
		pending = page.LatestChange
	}
	s.Knowledge.PendingChange = pending
	detailScrolled := s.Selected != nil && s.DetailScroll[s.Selected.Key()] != nil && s.DetailScroll[s.Selected.Key()].Y > 2
	return reading.ShouldSilentRefreshOnCatalogChange(s.ListScroll.Y, s.Knowledge.Detail || detailScrolled, false) &&
		(pending.DocID == "" || len(page.Items) > 0 && page.Items[0].DocID == pending.DocID)
}

func (a *App) verifySelectedKnowledgeVersion(s *pane) {
	if s.Selected == nil || s.Selected.Document == nil || !s.Selected.BodyLoaded || a.Update == nil {
		return
	}
	control, ok := a.accessClient()
	if !ok {
		return
	}
	s.Knowledge.CatalogCheck++
	catalogCheck, selected, update := s.Knowledge.CatalogCheck, *s.Selected, a.Update
	request, rev := s.readRequest, a.readingRevisions[selected.Key()]
	adapter := appShellAdapter{a}
	fence := shell.CaptureFence(adapter)
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		client, err := newAppAPIClient(control)
		var detail api.DocumentDetail
		if err == nil {
			detail, err = (reading.KnowledgeController{KnowledgeDeps: reading.KnowledgeDeps{Client: client}}).Document(ctx, selected.Dataset, selected.ID)
		}
		if legacyReadingRouteMissing(err) {
			return
		}
		update(func() {
			if !fence.Valid(adapter) || s.Knowledge.CatalogCheck != catalogCheck || s.readRequest != request || a.readingRevisions[selected.Key()] != rev ||
				s.Selected == nil || s.Selected.Key() != selected.Key() {
				return
			}
			if err != nil {
				a.handleReadingFailure(selected, err)
				return
			}
			row := catalogRowFromAPI(detail.CatalogItem)
			if row.DatasetID != selected.Dataset || row.DocID != selected.ID {
				a.handleReadingFailure(selected, reading.ErrInvalidBody)
				return
			}
			old := selected.Document
			if reading.BodyVersionChanged(old.ContentHash, row.ContentHash, old.Updated, row.UpdatedAt) ||
				detail.Content != selected.Body && !selected.BodyTruncated {
				a.unavailableReadingItem(selected)
				a.selectReadingItem(s, row.toItem(a.overviewState.V2RecallStartedAt), false)
			}
		})
	}()
}
