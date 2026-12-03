package app

import (
	"context"
	"strings"
	"time"

	"github.com/zwhu/memlane/app/api"
)

func clearUnavailableItem(item *Item) {
	item.Body = ""
	item.BodyLoaded = false
	item.BodyTruncated = false
	item.Detail = nil
	item.Preview = ""
	item.PreviewTruncated = false
	item.Subagents = nil
	item.SubagentsHasMore = false
	item.SubagentsNextCursor = ""
	item.SubagentTotalCount = 0
	item.SubagentsLoading = false
	item.SessionSummary = ""
	item.ParentTitle = ""
	item.RecallStats = nil
	item.ReadingState = "unavailable"
	item.ReadingError = "内容不可用"
	if item.Document != nil {
		doc := *item.Document
		doc.Metadata = nil
		item.Document = &doc
		item.Title = documentTitle(doc)
	} else if item.Session != nil {
		item.Title = ""
	}
}

func (a *App) allReadingPanes() []*pane {
	seen := make(map[*pane]bool, len(a.panes)+len(a.access.Queues))
	out := make([]*pane, 0, len(a.panes)+len(a.access.Queues))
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
			a.searchUI.Rows[n].Body = ""
			a.searchUI.Rows[n].BodyLoaded = false
			a.searchUI.Rows[n].Detail = nil
			a.searchUI.Rows[n].Preview = ""
			a.searchUI.Rows[n].Subagents = nil
			a.searchUI.Rows[n].Title = "内容已失效"
			a.searchUI.Rows[n].ReadingState = "unavailable"
		}
	}
	if a.searchAnchor != nil && api.SameDataset(a.searchAnchor.Dataset, i.Dataset) && (a.searchAnchor.ID == i.ID || a.searchAnchor.SourceDocument == i.ID) {
		a.clearSearchOrigin()
	}
	a.clearUserProfileBody(i.Dataset, i.ID)
	if a.graphController.Host != nil && api.SameDataset(a.graphController.Host.Dataset(), i.Dataset) {
		a.graphController.Host.Clear()
		a.graphController.Selection = ""
		a.graphController.Loading = false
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
		if s.SourcePage != nil && s.SourcePage.ID == i.ID && api.SameDataset(s.SourcePage.Dataset, i.Dataset) {
			s.SourcePage = nil
		}
		if s.SubagentParent != nil && sameReadingItem(*s.SubagentParent, i) {
			s.SubagentParent = nil
			s.SubagentParentPage = nil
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
			s.Selected = nil
			s.Reading = false
			s.SessionSubagents = false
		}
		history := s.History[:0]
		for _, h := range s.History {
			if !sameReadingItem(h, i) {
				history = append(history, h)
			}
		}
		clear(s.History[len(history):])
		s.History = history
		for n, row := range s.Items {
			if sameReadingItem(row, i) {
				clearUnavailableItem(&s.Items[n])
			}
		}
		for n, row := range s.RawCatalog {
			if sameReadingItem(row, i) {
				clearUnavailableItem(&s.RawCatalog[n])
			}
		}
		for n, row := range s.Knowledge.Catalog {
			if sameReadingItem(row, i) {
				clearUnavailableItem(&s.Knowledge.Catalog[n])
			}
		}
		for key := range s.Knowledge.Measurements {
			if readingItemKeyMatches(key, i) {
				delete(s.Knowledge.Measurements, key)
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
	kept := items[:0]
	removed := false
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
// When allowOptimisticStats is false (e.g. reconciliation after an unknown delete response)
// or the item was no longer in local snapshots, overview counts are refreshed authoritatively
// instead of optimistically decremented to avoid double-decrement.
func (a *App) applyKnowledgeDocumentDeleted(item Item, allowOptimisticStats bool) {
	var curPane *pane
	curPaneWasLoading := false
	curDataset := ""
	if a.page == "知识" || a.page == "通用知识" {
		if p, ok := a.current(); ok {
			curDataset = p.Dataset
			curPane = a.state()
			curPaneWasLoading = curPane != nil && curPane.Loading
		}
	}
	overviewWasBusy := a.overviewState.Loading || a.overviewState.ActivityLoading
	if overviewWasBusy {
		a.overviewPageController().CancelAll()
		a.overviewState.Loading = false
		a.overviewState.ActivityLoading = false
		a.overviewState.ActivityRun++
	}

	a.authEpoch++
	a.unavailableReadingItem(item)

	existedLocally := false
	for _, s := range a.allReadingPanes() {
		if s.cancel != nil {
			s.cancel()
			s.cancel = nil
		}
		if s.readCancel != nil {
			s.readCancel()
			s.readCancel = nil
		}
		if s.Loading {
			s.Loading = false
			s.request++
		}
		s.Reading = false
		s.Knowledge.Appending = false
		s.Knowledge.Prepending = false
		s.RawAppending = false
		var removedItems, removedCatalog bool
		s.Items, removedItems = spliceDeletedItem(s.Items, item)
		s.Knowledge.Catalog, removedCatalog = spliceDeletedItem(s.Knowledge.Catalog, item)
		if removedItems || removedCatalog {
			existedLocally = true
		}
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
	if removedSnap || removedDay {
		existedLocally = true
	}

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
	v.BucketCache = nil
	v.HeatmapCache = nil

	if overviewWasBusy && !overviewReloaded && a.Update != nil {
		a.loadOverview(true)
	}

	// If another visible pane had an in-flight load canceled by authEpoch++, restart it
	// so it never gets stranded in an empty/loading state.
	if curPane != nil && curPaneWasLoading && !api.SameDataset(curDataset, item.Dataset) && a.Update != nil {
		a.load(curPane)
	}
}
func (a *App) retryReadingTitle(s *pane, i Item) {
	// A retry is user initiated and bounded to this object, with no retry loop.
	parent := s.titleCtx
	if parent == nil {
		parent = context.Background()
	}
	ctx, cancel := context.WithCancel(parent)
	for n, row := range s.Items {
		if sameReadingItem(row, i) {
			s.Items[n].ReadingState = "pending"
			s.Items[n].ReadingError = ""
		}
	}
	request, epoch, authEpoch, generation := s.titleRequest, a.epoch, a.authEpoch, a.readingGeneration(s)
	client := a.Client
	revision := a.readingRevisions[i.Key()]
	go func() {
		defer cancel()
		result, err := a.titles.read(ctx, client, i, generation, true, false)
		a.Update(func() {
			if request != s.titleRequest || epoch != a.epoch || authEpoch != a.authEpoch || revision != a.readingRevisions[i.Key()] || ctx.Err() != nil || !a.syncReadingIdentity() {
				return
			}
			a.handleReadingFailure(i, err)
			for n, row := range s.Items {
				if sameReadingItem(row, i) {
					if err != nil {
						s.Items[n].ReadingState = "failed"
						return
					}
					s.Items[n].Title = result.Title
					s.Items[n].ReadingState = "ready"
					s.Items[n].ReadingError = ""
				}
			}
		})
	}()
}
