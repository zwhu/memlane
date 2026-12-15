package app

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/zwhu/memlane/app/api"
)

const (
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

func (q knowledgeFeedQuery) sortParam() string {
	if q.SortByRecalls {
		return "recall"
	}
	return "date"
}

type knowledgeCardMeasurement struct {
	Body, State   string
	Width, Height float32
}

type knowledgeFeedState struct {
	Initialized, Detail, SortByRecalls, CountsLoaded  bool
	HasPrev, Prepending, AutoPrependArmed, Appending  bool
	ListEnter, CatalogCheck                           uint64
	ListEnterAt, CopyUntil                            time.Time
	Columns, ServerCategoryCounts                     map[string]int
	Measurements                                      map[string]knowledgeCardMeasurement
	RecallFilter                                      map[string]bool
	Copied, CountsError, RecallAgentID, RecallEventID string
	CategoryFilter, NextCursor, PrevCursor            string
	CatalogVersion, CheckedVersion                    string
	TotalFiltered, ServerBaseTotal                    int
	LoadedQuery                                       knowledgeFeedQuery
	LatestChange, PendingChange                       api.KnowledgeChange
}

func (k knowledgeFeedState) currentQuery() knowledgeFeedQuery {
	return knowledgeFeedQuery{k.SortByRecalls, k.CategoryFilter, k.RecallAgentID, k.RecallEventID}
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
	kept, evicted := EnforceSlidingWindowDir(s.Items, trimFront)
	if len(evicted) == 0 {
		return
	}
	if trimFront {
		s.Knowledge.HasPrev, s.Knowledge.PrevCursor = true, ""
		if s.ListSelection >= 0 {
			s.ListSelection = max(-1, s.ListSelection-len(evicted))
		}
	} else {
		s.More, s.Knowledge.NextCursor = true, ""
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
		if key := row.Key(); key != selectedKey {
			delete(s.Knowledge.Measurements, key)
			delete(s.Knowledge.Columns, key)
			delete(s.DetailScroll, key)
			delete(s.DetailScroll, key+"/tools")
			delete(s.DetailScroll, key+"/subagents")
			delete(s.Technical, key)
		}
	}
}

func (a *App) startKnowledgeListEntrance(s *pane) {
	a.motionRuns.projectList++
	s.Knowledge.ListEnter, s.Knowledge.ListEnterAt = a.motionRuns.projectList, time.Now()
}

func (a *App) applyKnowledgePageMeta(s *pane, p Project, resp api.KnowledgePage, baseTotal int) {
	k := &s.Knowledge
	k.NextCursor, k.PrevCursor, k.HasPrev, k.Prepending, k.AutoPrependArmed = resp.NextCursor, resp.PrevCursor, resp.HasPrev, false, false
	k.TotalFiltered, k.ServerCategoryCounts, k.ServerBaseTotal = resp.TotalFiltered, resp.CategoryCounts, baseTotal
	k.CatalogVersion, k.CheckedVersion, k.LatestChange, k.PendingChange, k.CountsLoaded, k.CountsError = resp.CatalogVersion, resp.CatalogVersion, resp.LatestChange, api.KnowledgeChange{}, true, ""
	a.syncProjectCatalogVersion(p.ID, p.Dataset, resp.CatalogVersion)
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
	ctx, cancel, _, _, _ := a.beginPaneLoad(s, 45*time.Second)
	fence, control, hasControl := a.captureLoadFence(s), ProjectControlClient{}, false
	control, hasControl = a.accessClient()
	s.Knowledge.Initialized, s.Loading, s.Error = true, true, ""
	s.Knowledge.Appending, s.Knowledge.Prepending, s.Knowledge.AutoPrependArmed = false, false, false
	query, recallStartedAt := s.Knowledge.currentQuery(), a.overviewState.V2RecallStartedAt
	go func() {
		defer cancel()
		var resp api.KnowledgePage
		var err error
		switch {
		case !hasControl:
			err = fmt.Errorf("控制面服务不可用，无法加载知识目录")
		case p.Dataset == "":
			err = fmt.Errorf("项目正在登记，内容归属尚未确认")
		default:
			var opts api.KnowledgePageOptions
			if intent == knowledgeOpenChange {
				opts.AnchorDocID = target.DocID
			}
			resp, err = control.listKnowledgePage(ctx, p.ID, query.sortParam(), query.Category, query.Agent, query.Event, knowledgeBatch, opts)
		}
		mapped, baseTotal := mapKnowledgePage(resp.Items, recallStartedAt), resp.TotalFiltered
		if err == nil && query.Category != "" && len(resp.CategoryCounts) > 0 {
			baseTotal = 0
			for _, cnt := range resp.CategoryCounts {
				baseTotal += cnt
			}
		}
		update(func() {
			if !fence.valid(a, s) {
				return
			}
			s.Loading = false
			if err != nil {
				a.failPaneLoad(s, p.Dataset, err)
				return
			}
			s.Error, s.Knowledge.CheckedVersion = "", resp.CatalogVersion
			if intent == knowledgeCheckForChanges && !a.applyCatalogChangeNow(s, resp) {
				return
			}
			if intent == knowledgeOpenChange && (len(mapped) == 0 || mapped[0].ID != target.DocID || mapped[0].Dataset != p.Dataset) {
				s.Error = "这条记忆已不在当前列表中"
				return
			}
			emptyProject := resp.DatasetID == p.Dataset && len(mapped) == 0 && resp.TotalFiltered == 0 &&
				!resp.HasMore && !resp.HasPrev && !s.Locating && query.Category == "" && query.Agent == "" && query.Event == "" && len(s.Knowledge.RecallFilter) == 0
			if emptyProject {
				a.clearEmptyProjectReading(s)
			}
			if !emptyProject && intent == knowledgeKeepRange && s.Loaded && query == s.Knowledge.LoadedQuery &&
				resp.CatalogVersion != "" && resp.CatalogVersion == s.Knowledge.CatalogVersion {
				a.ensureKnowledgeSelection(s)
				return
			}
			s.Knowledge.LoadedQuery = query
			a.applyKnowledgePageMeta(s, p, resp, baseTotal)
			if intent == knowledgeOpenChange && newerKnowledgeChange(resp.LatestChange, target) {
				s.Knowledge.PendingChange = resp.LatestChange
			}
			a.withdrawChangedReadingBody(s, mapped)
			if !s.Loaded && len(s.Items) == 0 && len(mapped) > 0 {
				a.startKnowledgeListEntrance(s)
			}
			s.Items, s.More, s.Loaded = mapped, resp.HasMore, true
			if intent == knowledgeOpenChange {
				s.ListScroll.Y, s.RevealItem, a.projectUI.InfoOpen = 0, "", false
				s.WidgetList.ScrollTo(0, ui.Start)
				a.selectItem(s, mapped[0])
			} else {
				a.ensureKnowledgeSelection(s)
			}
		})
	}()
}

func (a *App) clearEmptyProjectReading(s *pane) {
	cancelPaneRead(s)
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

func mapKnowledgePage(rows []api.CatalogItem, recallStartedAt string) []Item {
	mapped := make([]Item, 0, len(rows))
	for _, row := range rows {
		if catalogItemDocID(row) != "" {
			mapped = append(mapped, catalogItemToItem(row, recallStartedAt))
		}
	}
	return mapped
}

func (a *App) appendKnowledgeBatch(s *pane) {
	if !s.Loading && s.Error == "" && s.More && !s.Knowledge.Appending && a.Update != nil && (s.Knowledge.NextCursor != "" || len(s.Items) > 0) {
		a.loadAdjacentKnowledgePage(s, false, false)
	}
}

func (a *App) prependKnowledgeBatch(s *pane) { a.prependKnowledgeBatchWithReveal(s, false) }

func (a *App) prependKnowledgeBatchWithReveal(s *pane, centerJunction bool) {
	if !s.Loading && s.Error == "" && s.Knowledge.HasPrev && !s.Knowledge.Prepending && a.Update != nil && len(s.Items) > 0 {
		a.loadAdjacentKnowledgePage(s, true, centerJunction)
	}
}

func (a *App) loadAdjacentKnowledgePage(s *pane, backward, centerJunction bool) {
	p, ok := a.current()
	control, hasControl := a.accessClient()
	if !ok || !hasControl || p.ID == "" {
		return
	}
	opts := api.KnowledgePageOptions{Cursor: s.Knowledge.NextCursor, Direction: "next"}
	if backward {
		s.Knowledge.Prepending, s.Knowledge.AutoPrependArmed = true, false
		opts = api.KnowledgePageOptions{Cursor: s.Knowledge.PrevCursor, Direction: "prev"}
		if opts.Cursor == "" {
			opts.AnchorDocID = s.Items[0].ID
		}
	} else {
		s.Knowledge.Appending = true
		if opts.Cursor == "" && len(s.Items) > 0 {
			opts.AnchorDocID = s.Items[len(s.Items)-1].ID
		}
	}
	fence, query, recallStartedAt := a.captureLoadFence(s), s.Knowledge.currentQuery(), a.overviewState.V2RecallStartedAt
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		resp, err := control.listKnowledgePage(ctx, p.ID, query.sortParam(), query.Category, query.Agent, query.Event, knowledgeBatch, opts)
		a.Update(func() {
			if !fence.valid(a, s) {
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
				a.failPaneLoad(s, p.Dataset, err)
				return
			}
			mapped := mapKnowledgePage(resp.Items, recallStartedAt)
			a.withdrawChangedReadingBody(s, mapped)
			if backward {
				if prefix := DistinctPageRows(s.Items, mapped, Item.Key); len(prefix) > 0 {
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
				s.Items = AppendDistinct(s.Items, mapped, Item.Key)
				enforceListSlidingWindowDir(s, true)
				s.Knowledge.NextCursor, s.More = resp.NextCursor, resp.HasMore
			}
			s.Knowledge.TotalFiltered = resp.TotalFiltered
		})
	}()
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
	result, err := withControlDecode(c, func(cl *api.Client, out *KnowledgeRecallStats) error {
		return cl.ControlKnowledgeRecalls(ctx, i.Dataset, i.ID, out)
	})
	if err != nil {
		return nil, err
	}
	if result.Count < 0 || (result.Count > 0 && result.StartedAt == "") {
		return nil, fmt.Errorf("召回统计尚未确认")
	}
	result.DetailLoaded = true
	return &result, nil
}

func knowledgeRecallLabel(c *ui.Context, i Item) {
	if i.Kind != "知识" {
		return
	}
	v4RecallChip(c, i)
	if sub := knowledgeDetailAdoptionSubtext(i.RecallStats); sub != "" {
		_, tip := knowledgeCardRecall(i)
		homeText(c, sub, homeMeta).FontFeatures("tnum").SingleLine().Shrink(0).Tooltip(tip)
	}
}

func knowledgeDetailAdoptionSubtext(st *KnowledgeRecallStats) string {
	if st == nil || !st.HasFileAnchors || st.AdoptedSessions <= 0 {
		return ""
	}
	return fmt.Sprintf("· %d 场会话用到", st.AdoptedSessions)
}

func knowledgeCardRecall(i Item) (string, string) {
	if i.RecallStats == nil {
		return "召回 —", "已记录的检索命中次数尚未读到，请稍后重试。"
	}
	st := i.RecallStats
	tip := "已记录的检索命中次数（仅统计已落账的 Agent 检索命中，人工阅读不计入；统计写入失败不阻断召回）。"
	if st.AutoCount > 0 || st.ExplicitCount > 0 {
		tip += fmt.Sprintf(" 自动 %d 次 / 主动 %d 次。", st.AutoCount, st.ExplicitCount)
	}
	if st.DetailLoaded || st.HasFileAnchors || st.AdoptedSessions > 0 {
		if st.HasFileAnchors {
			if st.AdoptedSessions > 0 {
				tip += fmt.Sprintf(" 已在 %d 场自动召回会话中读取或修改关联文件（读 %d 场 / 改 %d 场）。", st.AdoptedSessions, st.AdoptedReads, st.AdoptedEdits)
				if st.LastAdoptedAt != "" {
					tip += " 最近采纳：" + displayDate(st.LastAdoptedAt) + "。"
				}
			} else {
				tip += " 含仓库文件锚点，暂未观测到关联文件读写采纳。"
			}
		} else {
			tip += " 不含单仓文件路径锚点，不统计文件读写采纳。"
		}
	}
	if st.StartedAt != "" {
		tip += " 自 " + displayDate(st.StartedAt) + " 起记录，旧历史不补算。"
	}
	if st.LastRecalledAt != "" {
		tip += " 最近命中：" + displayDate(st.LastRecalledAt)
	}
	return fmt.Sprintf("召回 %d", st.Count), tip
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
	cur, ok := a.current()
	s := a.state()
	if a.page != "知识" || a.kind != "知识" || !ok || cur.ID != projectID || cur.Dataset != datasetID ||
		s == nil || !s.Loaded || s.Loading || s.Knowledge.Appending || s.Knowledge.Prepending || newVersion == "" || newVersion == s.Knowledge.CheckedVersion {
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

func (a *App) applyCatalogChangeNow(s *pane, page api.KnowledgePage) bool {
	pending := api.KnowledgeChange{}
	if newerKnowledgeChange(page.LatestChange, s.Knowledge.LatestChange) {
		pending = page.LatestChange
	}
	s.Knowledge.PendingChange = pending
	detailScrolled := s.Selected != nil && s.DetailScroll[s.Selected.Key()] != nil && s.DetailScroll[s.Selected.Key()].Y > 2
	return ShouldSilentRefreshOnCatalogChange(s.ListScroll.Y, s.Knowledge.Detail || detailScrolled, false) &&
		(pending.DocID == "" || len(page.Items) > 0 && catalogItemDocID(page.Items[0]) == pending.DocID)
}

func (a *App) verifySelectedKnowledgeVersion(s *pane) {
	control, ok := a.accessClient()
	if !ok || s.Selected == nil || s.Selected.Document == nil || !s.Selected.BodyLoaded || a.Update == nil {
		return
	}
	s.Knowledge.CatalogCheck++
	catalogCheck, selected, fence := s.Knowledge.CatalogCheck, *s.Selected, a.captureReadFence(s, s.Selected.Key())
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		detail, err := withAPIClient(control, func(cl *api.Client) (api.DocumentDetail, error) {
			return cl.GetKnowledgeDocument(ctx, selected.Dataset, selected.ID)
		})
		a.Update(func() {
			if !fence.valid(a, s) || s.Knowledge.CatalogCheck != catalogCheck || s.Selected == nil || s.Selected.Key() != selected.Key() {
				return
			}
			if err != nil {
				a.handleReadingFailure(selected, err)
				return
			}
			row := detail.CatalogItem
			if row.DatasetID != selected.Dataset || catalogItemDocID(row) != selected.ID {
				a.handleReadingFailure(selected, ErrInvalidBody)
				return
			}
			if old := selected.Document; BodyVersionChanged(old.ContentHash, row.ContentHash, old.Updated, row.UpdatedAt) || (detail.Content != selected.Body && !selected.BodyTruncated) {
				a.unavailableReadingItem(selected)
				a.selectReadingItem(s, catalogItemToItem(row, a.overviewState.V2RecallStartedAt), false)
			}
		})
	}()
}

func (a *App) applyKnowledgeDocumentDeleted(item Item, allowOptimisticStats bool) {
	var curPane *pane
	curPaneWasLoading, curDataset := false, ""
	if a.page == "知识" || a.page == "通用知识" {
		if p, ok := a.current(); ok {
			curDataset, curPane = p.Dataset, a.state()
			curPaneWasLoading = curPane != nil && curPane.Loading
		}
	}
	overviewWasBusy := a.overviewState.Loading || a.overviewState.ActivityLoading
	if overviewWasBusy {
		a.overviewPageController().CancelAll()
		a.overviewState.Loading, a.overviewState.ActivityLoading = false, false
		a.overviewState.ActivityRun++
	}
	a.authEpoch++
	a.unavailableReadingItem(item)
	existedLocally := false
	for _, s := range a.allReadingPanes() {
		cancelPaneLoad(s)
		cancelPaneRead(s)
		if s.Loading {
			s.Loading = false
			s.request++
		}
		s.Reading, s.Knowledge.Appending, s.Knowledge.Prepending, s.RawAppending = false, false, false, false
		var removed bool
		s.Items, removed = spliceDeletedItem(s.Items, item)
		existedLocally = existedLocally || removed
	}
	a.recent, _ = spliceDeletedItem(a.recent, item)
	v := &a.overviewState
	day, ok := overviewItemDate(item, time.Local)
	if !ok && len(item.Date) >= 10 {
		day = item.Date[:10]
	}
	var removedSnap bool
	v.Snapshot.Knowledge, removedSnap = spliceDeletedItem(v.Snapshot.Knowledge, item)
	overviewReloaded := false
	if allowOptimisticStats && (existedLocally || removedSnap) {
		if v.V2TotalKnowledge > 0 {
			v.V2TotalKnowledge--
		}
		if day != "" && v.V2DayBuckets != nil {
			if cnt := v.V2DayBuckets[day]; cnt > 1 {
				v.V2DayBuckets[day] = cnt - 1
			} else {
				delete(v.V2DayBuckets, day)
			}
		}
		if day != "" && a.monitor.Snapshot != nil && a.monitor.Snapshot.Summary != nil && a.monitor.Snapshot.Summary.TodayDay == day &&
			a.monitor.Snapshot.Summary.TodayKnowledgeCount != nil && *a.monitor.Snapshot.Summary.TodayKnowledgeCount > 0 {
			next := *a.monitor.Snapshot.Summary.TodayKnowledgeCount - 1
			a.monitor.Snapshot.Summary.TodayKnowledgeCount = &next
		}
		v.V2LoadedAt = time.Now()
	} else if v.Loaded && a.Update != nil {
		a.loadOverview(true)
		overviewReloaded = true
	}
	v.SnapshotVersion++
	v.BucketCache, v.HeatmapCache = nil, nil
	if overviewWasBusy && !overviewReloaded && a.Update != nil {
		a.loadOverview(true)
	}
	if curPane != nil && curPaneWasLoading && !api.SameDataset(curDataset, item.Dataset) && a.Update != nil {
		a.load(curPane)
	}
}
