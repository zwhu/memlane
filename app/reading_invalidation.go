package app

import (
	"context"
	"strings"
	"time"

	"github.com/zwhu/memlane/app/api"
)

func (a *App) cancelOverviewRequests() { a.overviewPageController().CancelAll() }

type readingInvalidator interface {
	invalidateReading(dataset string)
}

type readingInvalidatorFunc func(dataset string)

func (f readingInvalidatorFunc) invalidateReading(dataset string) { f(dataset) }

type namedReadingInvalidator struct {
	name        string
	invalidator readingInvalidator
}

// The registry and controller state belong to the UI thread, like authEpoch.
func (a *App) registerReadingInvalidator(name string, inv readingInvalidator) {
	a.ensureReadingInvalidators()
	for i := range a.readingInvalidators {
		if a.readingInvalidators[i].name == name {
			a.readingInvalidators[i].invalidator = inv
			return
		}
	}
	a.readingInvalidators = append(a.readingInvalidators, namedReadingInvalidator{name, inv})
}

func (a *App) ensureReadingInvalidators() []namedReadingInvalidator {
	if a.readingInvalidators == nil {
		a.overviewPageController()
		a.readingInvalidators = []namedReadingInvalidator{
			{"common-editor", readingInvalidatorFunc(a.withdrawCommonEditor)},
			{"search", &a.searchController},
			{"project-ui", readingInvalidatorFunc(a.invalidateProjectUI)},
			{"user-profiles", readingInvalidatorFunc(a.userProfiles.Invalidate)},
			{"graph", &a.graphController},
			{"reading", &a.readingController},
			{"overview", &a.overviewController},
			{"project-queues", readingInvalidatorFunc(a.invalidateProjectQueues)},
		}
	}
	return a.readingInvalidators
}

func (a *App) invalidateProjectUI(dataset string) {
	a.projectUI.InfoOpen = false
	if a.projectUI.DeleteTarget != nil && (dataset == "" || api.SameDataset(a.projectUI.DeleteTarget.Dataset, dataset)) {
		a.projectUI.DeleteTarget, a.projectUI.DeleteBusy, a.projectUI.DeleteError, a.projectUI.ArchiveCleanup = nil, false, "", ""
		a.projectUI.DeleteGeneration++
	}
	if a.projectUI.RestoreTarget != nil && (dataset == "" || api.SameDataset(a.projectUI.RestoreTarget.Dataset, dataset)) {
		a.projectUI.RestoreTarget, a.projectUI.RestoreBusy, a.projectUI.RestoreError = nil, false, ""
		a.projectUI.RestoreGeneration++
	}
}

// InvalidateReading must be called on the UI thread when access is revoked.
// It withdraws cached content and fences in-flight callbacks before any reset.
func (a *App) InvalidateReading(dataset string) {
	a.authEpoch++
	for s, floor := range a.overviewSourceFloor {
		if paneMatchesDataset(s, dataset) {
			delete(a.overviewSourceFloor, s)
			continue
		}
		for _, item := range s.History[:min(floor, len(s.History))] {
			if api.SameDataset(item.Dataset, dataset) {
				a.overviewSourceFloor[s]--
			}
		}
	}
	for _, entry := range a.ensureReadingInvalidators() {
		entry.invalidator.invalidateReading(dataset)
	}
}

func (c *overviewController) invalidateReading(dataset string) { c.overview.Invalidate(dataset) }

func (a *App) invalidateProjectQueues(dataset string) {
	if a.settingsController != nil {
		a.settingsController.ClearProjectQueues(dataset)
	}
}

func datasetKeyMatches(key, dataset string) bool {
	if dataset == "" {
		return true
	}
	prefix, _, ok := strings.Cut(key, "/")
	return ok && api.SameDataset(prefix, dataset)
}

func visitPaneDatasets(s *pane, visit func(string)) {
	for _, rows := range [][]Item{s.Items, s.RawCatalog, s.Knowledge.Catalog, s.History} {
		for _, row := range rows {
			visit(row.Dataset)
		}
	}
	for _, item := range []*Item{s.Selected, s.HomeAnchor, s.SubagentParent} {
		if item != nil {
			visit(item.Dataset)
		}
	}
	for _, page := range []*SessionHistoryPage{s.SourcePage, s.SubagentParentPage} {
		if page != nil {
			visit(page.Dataset)
		}
	}
	if s.RawRecall != nil {
		visit(s.RawRecall.Dataset)
	}
}

func paneMatchesDataset(s *pane, dataset string) bool {
	if dataset == "" ||
		(s.RawRecall != nil && api.SameDataset(s.RawRecall.Dataset, dataset)) ||
		(s.SourcePage != nil && api.SameDataset(s.SourcePage.Dataset, dataset)) {
		return true
	}
	for _, item := range []*Item{s.Selected, s.HomeAnchor, s.SubagentParent} {
		if item != nil && api.SameDataset(item.Dataset, dataset) {
			return true
		}
	}
	for _, item := range s.Items {
		if api.SameDataset(item.Dataset, dataset) {
			return true
		}
	}
	return false
}

func invalidateReadingPane(s *pane, dataset string) {
	cancelTitles(s)
	cancelPaneLoad(s)
	cancelPaneRead(s)
	s.Loading, s.Locating, s.Reading, s.ReadingSource = false, false, false, false
	s.Knowledge.Appending, s.Knowledge.Prepending, s.RawAppending, s.ForgottenAppending = false, false, false, false
	if paneMatchesDataset(s, dataset) {
		s.request++
		s.RawRecall, s.RawNextCursor = nil, ""
		s.Knowledge.NextCursor, s.Knowledge.PrevCursor, s.Knowledge.HasPrev = "", "", false
		s.ForgottenNextCursor, s.ForgottenMeta = "", nil
		resetCommonPagination(s)
	}
	for k := range s.DetailLists {
		if datasetKeyMatches(k, dataset) {
			delete(s.DetailLists, k)
		}
	}
	for k := range s.Knowledge.Measurements {
		if datasetKeyMatches(k, dataset) {
			delete(s.Knowledge.Measurements, k)
		}
	}
	if len(s.RawCatalog) > 0 {
		s.RawCatalog = filterOutDataset(s.RawCatalog, dataset)
		if len(s.RawCatalog) == 0 {
			s.More = false
		}
	}
	s.Knowledge.Catalog = filterOutDataset(s.Knowledge.Catalog, dataset)
	matchesDS := func(ds string) bool { return dataset == "" || api.SameDataset(ds, dataset) }
	if s.HomeAnchor != nil && matchesDS(s.HomeAnchor.Dataset) {
		s.HomeAnchor = nil
	}
	if s.SubagentParent != nil && matchesDS(s.SubagentParent.Dataset) {
		s.SubagentParent, s.SubagentParentPage, s.SessionSubagents = nil, nil, false
	}
	if s.SubagentParentPage != nil && matchesDS(s.SubagentParentPage.Dataset) {
		s.SubagentParentPage = nil
	}
	if s.SourcePage != nil && matchesDS(s.SourcePage.Dataset) {
		s.SourcePage = nil
	}
	if dataset == "" || (s.Selected != nil && api.SameDataset(s.Selected.Dataset, dataset)) {
		s.readRequest++
		if s.Selected != nil {
			s.Selected, s.Error = nil, "内容已失效或无权读取，请刷新"
		}
	}
	s.History = filterOutDataset(s.History, dataset)
	for n, i := range s.Items {
		if matchesDS(i.Dataset) {
			clearUnavailableItem(&s.Items[n])
		}
	}
}

func clearUnavailableItem(item *Item) {
	item.Body, item.BodyLoaded, item.BodyTruncated, item.Detail = "", false, false, nil
	item.Preview, item.PreviewTruncated, item.SessionSummary, item.ParentTitle = "", false, "", ""
	item.Subagents, item.SubagentsHasMore, item.SubagentsNextCursor, item.SubagentTotalCount, item.SubagentsLoading = nil, false, "", 0, false
	item.RecallStats, item.ReadingState, item.ReadingError = nil, "unavailable", "内容不可用"
	if item.Document != nil {
		doc := *item.Document
		doc.Metadata = nil
		item.Document, item.Title = &doc, documentTitle(doc)
	} else if item.Session != nil {
		item.Title = ""
	}
}

func (a *App) allReadingPanes() []*pane {
	seen := make(map[*pane]bool, len(a.panes))
	out := make([]*pane, 0, len(a.panes))
	for _, s := range a.panes {
		if s != nil && !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	return out
}

func (a *App) clearUserProfileBody(dataset, id string) {
	s := &a.userProfiles
	_, bodyKey, _ := strings.Cut(s.BodyKey, "/")
	bodyDataset, bodyID, hasBodyKey := strings.Cut(bodyKey, "/")
	match := dataset == "" || (id == "" && s.BodyKey == "") ||
		(hasBodyKey && api.SameDataset(bodyDataset, dataset) && (id == "" || bodyID == id))
	if p, ok := a.selectedUserProfile(); ok && p.Document != nil &&
		api.SameDataset(p.Document.Dataset, dataset) && (id == "" || p.Document.ID == id) {
		match = true
	}
	if match {
		s.ClearBody()
	}
}

func sameReadingItem(a, b Item) bool {
	_, aKey, _ := strings.Cut(a.Key(), "/")
	_, bKey, _ := strings.Cut(b.Key(), "/")
	return aKey == bKey && api.SameDataset(a.Dataset, b.Dataset)
}

func readingItemKeyMatches(key string, item Item) bool {
	if !datasetKeyMatches(key, item.Dataset) {
		return false
	}
	_, suffix, _ := strings.Cut(key, "/")
	_, identity, _ := strings.Cut(item.Key(), "/")
	return suffix == identity || suffix == identity+"/tools" || suffix == identity+"/subagents"
}

func (a *App) unavailableReadingItem(i Item) {
	a.projectUI.InfoOpen = false
	for n, r := range a.searchUI.Rows {
		if api.SameDataset(r.Dataset, i.Dataset) && (r.ID == i.ID || r.SourceDocument == i.ID) {
			row := &a.searchUI.Rows[n]
			row.Body, row.BodyLoaded, row.Detail, row.Preview, row.Subagents = "", false, nil, "", nil
			row.Title, row.ReadingState = "内容已失效", "unavailable"
		}
	}
	if a.searchAnchor != nil && api.SameDataset(a.searchAnchor.Dataset, i.Dataset) && (a.searchAnchor.ID == i.ID || a.searchAnchor.SourceDocument == i.ID) {
		a.clearSearchOrigin()
	}
	a.clearUserProfileBody(i.Dataset, i.ID)
	if a.graphController.Host != nil && api.SameDataset(a.graphController.Host.Dataset(), i.Dataset) {
		a.graphController.Host.Clear()
		a.graphController.Selection, a.graphController.Loading = "", false
	} else if a.graphController.Selection != "" && (strings.Contains(a.graphController.Selection, i.ID) || (i.Dataset != "" && strings.Contains(a.graphController.Selection, i.Dataset))) {
		a.graphController.Selection = ""
	}
	a.titles.InvalidateObject(i.Dataset, i.ID)
	spellings := map[string]bool{i.Dataset: true}
	if a.readingRevisions == nil {
		a.readingRevisions = map[string]uint64{}
	}
	a.readingRevisions[i.Key()]++
	for key := range a.readingRevisions {
		if key != i.Key() && readingItemKeyMatches(key, i) {
			a.readingRevisions[key]++
		}
	}
	for _, s := range a.allReadingPanes() {
		visitPaneDatasets(s, func(ds string) {
			if api.SameDataset(ds, i.Dataset) {
				spellings[ds] = true
			}
		})
		for key := range s.DetailLists {
			if readingItemKeyMatches(key, i) {
				ds, _, _ := strings.Cut(key, "/")
				spellings[ds] = true
				delete(s.DetailLists, key)
			}
		}
		for key := range s.Knowledge.Measurements {
			if readingItemKeyMatches(key, i) {
				delete(s.Knowledge.Measurements, key)
			}
		}
		if s.SourcePage != nil && s.SourcePage.ID == i.ID && api.SameDataset(s.SourcePage.Dataset, i.Dataset) {
			s.SourcePage = nil
		}
		if s.SubagentParent != nil && sameReadingItem(*s.SubagentParent, i) {
			s.SubagentParent, s.SubagentParentPage = nil, nil
		} else if s.SubagentParent != nil {
			for idx := range s.SubagentParent.Subagents {
				if sameReadingItem(s.SubagentParent.Subagents[idx], i) {
					clearUnavailableItem(&s.SubagentParent.Subagents[idx])
				}
			}
		}
		if s.SubagentParentPage != nil && s.SubagentParentPage.ID == i.ID && api.SameDataset(s.SubagentParentPage.Dataset, i.Dataset) {
			s.SubagentParentPage = nil
		}
		if s.HomeAnchor != nil && sameReadingItem(*s.HomeAnchor, i) {
			s.HomeAnchor = nil
		}
		if s.Selected != nil && sameReadingItem(*s.Selected, i) {
			s.Selected, s.Reading, s.SessionSubagents = nil, false, false
		}
		s.History, _ = spliceDeletedItem(s.History, i)
		for _, rows := range [][]Item{s.Items, s.RawCatalog, s.Knowledge.Catalog} {
			for n, row := range rows {
				if sameReadingItem(row, i) {
					clearUnavailableItem(&rows[n])
				}
			}
		}
	}
	for ds := range spellings {
		a.detailChunks.InvalidateObject(ds, i.ID)
	}
	for _, rows := range [][]Item{a.overviewState.Snapshot.Knowledge, a.overviewState.DayItems} {
		for n, row := range rows {
			if sameReadingItem(row, i) || (row.Session == nil && i.Session != nil &&
				api.SameDataset(row.Dataset, i.Dataset) && row.Kind == i.Kind && row.ID == i.ID) {
				clearUnavailableItem(&rows[n])
			}
		}
	}
}

func spliceDeletedItem(items []Item, item Item) ([]Item, bool) {
	if len(items) == 0 {
		return items, false
	}
	kept, removed := items[:0], false
	for _, row := range items {
		if sameReadingItem(row, item) {
			removed = true
			continue
		}
		kept = append(kept, row)
	}
	if !removed {
		return items, false
	}
	clear(items[len(kept):])
	if len(kept) == 0 {
		return nil, true
	}
	return kept, true
}

// applyKnowledgeDocumentDeleted synchronizes panes, overview totals/heatmap,
// and advances authEpoch to fence any in-flight reads after a confirmed knowledge deletion.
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
		var removedItems, removedCatalog bool
		s.Items, removedItems = spliceDeletedItem(s.Items, item)
		s.Knowledge.Catalog, removedCatalog = spliceDeletedItem(s.Knowledge.Catalog, item)
		existedLocally = existedLocally || removedItems || removedCatalog
	}
	a.recent, _ = spliceDeletedItem(a.recent, item)

	v := &a.overviewState
	day, ok := overviewItemDate(item, time.Local)
	if !ok && len(item.Date) >= 10 {
		day = item.Date[:10]
	}
	var removedSnap, removedDay bool
	v.Snapshot.Knowledge, removedSnap = spliceDeletedItem(v.Snapshot.Knowledge, item)
	v.DayItems, removedDay = spliceDeletedItem(v.DayItems, item)
	existedLocally = existedLocally || removedSnap || removedDay

	overviewReloaded := false
	if allowOptimisticStats && existedLocally {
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
		if day != "" && a.monitor.Snapshot != nil && a.monitor.Snapshot.Summary != nil &&
			a.monitor.Snapshot.Summary.TodayDay == day && a.monitor.Snapshot.Summary.TodayKnowledgeCount != nil &&
			*a.monitor.Snapshot.Summary.TodayKnowledgeCount > 0 {
			next := *a.monitor.Snapshot.Summary.TodayKnowledgeCount - 1
			a.monitor.Snapshot.Summary.TodayKnowledgeCount = &next
		}
		v.V2LoadedAt = time.Now()
		if (removedDay || (day != "" && v.Day == day)) && v.DayTotal > 0 {
			v.DayTotal--
		}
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

func (a *App) retryReadingTitle(s *pane, i Item) {
	parent := s.titleCtx
	if parent == nil {
		parent = context.Background()
	}
	ctx, cancel := context.WithCancel(parent)
	for n, row := range s.Items {
		if sameReadingItem(row, i) {
			s.Items[n].ReadingState, s.Items[n].ReadingError = "pending", ""
		}
	}
	fence := a.captureTitleFence(s, i.Key())
	client, generation := a.Client, a.readingGeneration(s)
	go func() {
		defer cancel()
		result, err := a.titles.read(ctx, client, i, generation, true, false)
		a.Update(func() {
			if ctx.Err() != nil || !fence.valid(a, s) {
				return
			}
			a.handleReadingFailure(i, err)
			for n, row := range s.Items {
				if sameReadingItem(row, i) {
					if err != nil {
						s.Items[n].ReadingState = "failed"
						return
					}
					s.Items[n].Title, s.Items[n].ReadingState, s.Items[n].ReadingError = result.Title, "ready", ""
				}
			}
		})
	}()
}
