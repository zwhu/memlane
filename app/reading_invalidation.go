package app

import (
	"slices"
	"strings"
	"time"

	"github.com/zwhu/memlane/app/api"
)

type readingInvalidator interface{ invalidateReading(dataset string) }
type readingInvalidatorFunc func(dataset string)
type namedReadingInvalidator struct {
	name        string
	invalidator readingInvalidator
}

func (a *App) cancelOverviewRequests()                            { a.overviewPageController().CancelAll() }
func (f readingInvalidatorFunc) invalidateReading(dataset string) { f(dataset) }
func (c *overviewController) invalidateReading(dataset string)    { c.overview.Invalidate(dataset) }
func matchesDataset(ds, target string) bool                       { return target == "" || api.SameDataset(ds, target) }

func datasetKeyMatches(key, dataset string) bool {
	if dataset == "" {
		return true
	}
	prefix, _, ok := strings.Cut(key, "/")
	return ok && api.SameDataset(prefix, dataset)
}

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
			{"common-editor", readingInvalidatorFunc(a.withdrawCommonEditor)}, {"search", &a.searchController},
			{"project-ui", readingInvalidatorFunc(a.invalidateProjectUI)}, {"user-profiles", readingInvalidatorFunc(a.userProfiles.Invalidate)},
			{"reading", &a.readingController}, {"overview", &a.overviewController},
			{"project-queues", readingInvalidatorFunc(func(ds string) {
				if a.settingsController != nil {
					a.settingsController.ClearProjectQueues(ds)
				}
			})},
		}
	}
	return a.readingInvalidators
}

func (a *App) invalidateProjectUI(dataset string) {
	a.projectUI.InfoOpen = false
	if a.projectUI.DeleteTarget != nil && matchesDataset(a.projectUI.DeleteTarget.Dataset, dataset) {
		a.projectUI.DeleteTarget, a.projectUI.DeleteBusy, a.projectUI.DeleteError, a.projectUI.ArchiveCleanup = nil, false, "", ""
		a.projectUI.DeleteGeneration++
	}
	a.invalidateDocReads(dataset)
}

// InvalidateReading withdraws cached content and fences in-flight callbacks on the UI thread.
func (a *App) InvalidateReading(dataset string) {
	a.authEpoch++
	a.closeForgottenReplacementPopover()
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

func visitPaneDatasets(s *pane, visit func(string)) { visitPaneDatasetsOpt(s, true, visit) }

func visitPaneDatasetsOpt(s *pane, includeCatalog bool, visit func(string)) {
	for _, it := range []*Item{s.Selected, s.HomeAnchor, s.SubagentParent} {
		if it != nil {
			visit(it.Dataset)
		}
	}
	if s.RawRecall != nil {
		visit(s.RawRecall.Dataset)
	}
	if s.SourcePage != nil {
		visit(s.SourcePage.Dataset)
	}
	for _, row := range s.Items {
		visit(row.Dataset)
	}
	if includeCatalog {
		if s.SubagentParentPage != nil {
			visit(s.SubagentParentPage.Dataset)
		}
		for _, rows := range [][]Item{s.RawCatalog, s.History} {
			for _, row := range rows {
				visit(row.Dataset)
			}
		}
	}
}

func paneMatchesDataset(s *pane, ds string) bool {
	matched := ds == ""
	if !matched {
		visitPaneDatasetsOpt(s, false, func(v string) { matched = matched || api.SameDataset(v, ds) })
	}
	return matched
}

func deleteMatchingKeys[V any](m map[string]V, match func(string) bool) {
	for k := range m {
		if match(k) {
			delete(m, k)
		}
	}
}

func scrubPaneState(s *pane, matchKey, matchListKey func(string) bool, matchItem func(Item) bool, matchPage func(*SessionHistoryPage) bool) bool {
	deleteMatchingKeys(s.DetailLists, matchListKey)
	deleteMatchingKeys(s.Knowledge.Measurements, matchKey)
	if s.HomeAnchor != nil && matchItem(*s.HomeAnchor) {
		s.HomeAnchor = nil
	}
	if s.SubagentParent != nil && matchItem(*s.SubagentParent) {
		s.SubagentParent, s.SubagentParentPage, s.SessionSubagents = nil, nil, false
	} else if s.SubagentParent != nil {
		clearItemsIf(s.SubagentParent.Subagents, matchItem)
	}
	if s.SubagentParentPage != nil && matchPage(s.SubagentParentPage) {
		s.SubagentParentPage = nil
	}
	if s.SourcePage != nil && matchPage(s.SourcePage) {
		s.SourcePage = nil
	}
	clearItemsIf(s.Items, matchItem)
	if s.Selected != nil && matchItem(*s.Selected) {
		s.Selected = nil
		s.HighlightReadPath = ""
		s.SessionTools, s.SessionSubagents, s.SessionTab, s.SessionTabKey = false, false, "", ""
		s.SessionReadStartedAt, s.SessionReadDelayArmed = time.Time{}, false
		return true
	}
	return false
}

func invalidateReadingPane(s *pane, dataset string) {
	cancelPaneLoad(s)
	cancelPaneRead(s)
	s.Loading, s.Locating, s.Reading, s.ReadingSource = false, false, false, false
	s.SessionReadStartedAt, s.SessionReadDelayArmed = time.Time{}, false
	s.Knowledge.Appending, s.Knowledge.Prepending, s.RawAppending, s.ForgottenAppending = false, false, false, false
	if paneMatchesDataset(s, dataset) {
		s.request++
		s.RawRecall, s.RawNextCursor, s.ForgottenNextCursor, s.ForgottenMeta = nil, "", "", nil
		s.HighlightReadPath = ""
		s.SessionTools, s.SessionSubagents, s.SessionTab, s.SessionTabKey = false, false, "", ""
		s.Knowledge.NextCursor, s.Knowledge.PrevCursor, s.Knowledge.HasPrev = "", "", false
		resetCommonPagination(s)
	}
	if len(s.RawCatalog) > 0 {
		if s.RawCatalog = filterOutDataset(s.RawCatalog, dataset); len(s.RawCatalog) == 0 {
			s.More = false
		}
	}
	s.History = filterOutDataset(s.History, dataset)
	matchKey := func(k string) bool { return datasetKeyMatches(k, dataset) }
	if scrubPaneState(s, matchKey, matchKey, func(it Item) bool { return matchesDataset(it.Dataset, dataset) }, func(p *SessionHistoryPage) bool { return matchesDataset(p.Dataset, dataset) }) {
		s.readRequest++
		s.Error = "内容已失效或无权读取，请刷新"
	} else if dataset == "" {
		s.readRequest++
	}
}

func clearUnavailableItem(item *Item) {
	item.Body, item.BodyLoaded, item.BodyTruncated, item.Detail = "", false, false, nil
	item.Preview, item.PreviewTruncated, item.SessionSummary, item.ParentTitle = "", false, "", ""
	item.SupersededByContent, item.SupersededByState, item.SupersededByDate = "", "", ""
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

func clearItemsIf(rows []Item, match func(Item) bool) {
	for n := range rows {
		if match(rows[n]) {
			clearUnavailableItem(&rows[n])
		}
	}
}

func (a *App) allReadingPanes() []*pane {
	seen, out := make(map[*pane]bool, len(a.panes)+len(a.docReads)), make([]*pane, 0, len(a.panes)+len(a.docReads))
	for _, s := range a.panes {
		if s != nil && !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	for _, st := range a.docReads {
		if st != nil && !seen[&st.L3Pane] {
			seen[&st.L3Pane] = true
			out = append(out, &st.L3Pane)
		}
	}
	return out
}

func (a *App) clearUserProfileBody(dataset, id string) {
	s := &a.userProfiles
	_, bodyKey, _ := strings.Cut(s.BodyKey, "/")
	bodyDS, bodyID, hasKey := strings.Cut(bodyKey, "/")
	p, hasP := a.selectedUserProfile()
	if dataset == "" || (id == "" && s.BodyKey == "") ||
		(hasKey && api.SameDataset(bodyDS, dataset) && (id == "" || bodyID == id)) ||
		(hasP && p.Document != nil && api.SameDataset(p.Document.Dataset, dataset) && (id == "" || p.Document.ID == id)) {
		s.ClearBody()
	}
}

func sameReadingItem(a, b Item) bool {
	_, ak, _ := strings.Cut(a.Key(), "/")
	_, bk, _ := strings.Cut(b.Key(), "/")
	return ak == bk && api.SameDataset(a.Dataset, b.Dataset)
}

func readingItemKeyMatches(key string, item Item) bool {
	_, suffix, ok := strings.Cut(key, "/")
	_, id, _ := strings.Cut(item.Key(), "/")
	return ok && datasetKeyMatches(key, item.Dataset) &&
		(suffix == id || suffix == id+"/tools" || suffix == id+"/subagents" || suffix == id+"/recalls" || suffix == id+"/doc-reads")
}

func (a *App) unavailableReadingItem(i Item) {
	a.projectUI.InfoOpen = false
	for n := range a.searchUI.Rows {
		if r := &a.searchUI.Rows[n]; api.SameDataset(r.Dataset, i.Dataset) && (r.ID == i.ID || r.SourceDocument == i.ID) {
			r.Body, r.BodyLoaded, r.Detail, r.Preview, r.Subagents, r.Title, r.ReadingState = "", false, nil, "", nil, "内容已失效", "unavailable"
		}
	}
	if a.searchAnchor != nil && api.SameDataset(a.searchAnchor.Dataset, i.Dataset) && (a.searchAnchor.ID == i.ID || a.searchAnchor.SourceDocument == i.ID) {
		a.clearSearchOrigin()
	}
	a.clearUserProfileBody(i.Dataset, i.ID)
	if a.readingRevisions == nil {
		a.readingRevisions = map[string]uint64{}
	}
	a.readingRevisions[i.Key()]++
	for key := range a.readingRevisions {
		if key != i.Key() && readingItemKeyMatches(key, i) {
			a.readingRevisions[key]++
		}
	}
	docReadL3ByPane := make(map[*pane]*projectDocReadsState, len(a.docReads))
	for _, st := range a.docReads {
		if st != nil {
			docReadL3ByPane[&st.L3Pane] = st
		}
	}
	spellings, matchKey := map[string]bool{i.Dataset: true}, func(k string) bool { return readingItemKeyMatches(k, i) }
	matchItem, matchPage := func(it Item) bool { return sameReadingItem(it, i) }, func(p *SessionHistoryPage) bool { return p.ID == i.ID && api.SameDataset(p.Dataset, i.Dataset) }
	for _, s := range a.allReadingPanes() {
		visitPaneDatasets(s, func(ds string) {
			if api.SameDataset(ds, i.Dataset) {
				spellings[ds] = true
			}
		})
		if scrubPaneState(s, matchKey, func(key string) bool {
			if !matchKey(key) {
				return false
			}
			ds, _, _ := strings.Cut(key, "/")
			spellings[ds] = true
			return true
		}, matchItem, matchPage) {
			cancelPaneRead(s)
			s.readRequest++
			s.Reading, s.SessionTools, s.SessionSubagents, s.SessionTab, s.SessionTabKey = false, false, false, "", ""
			s.SessionReadStartedAt, s.SessionReadDelayArmed = time.Time{}, false
			if st := docReadL3ByPane[s]; st != nil {
				st.L3Loading = false
				st.L3Seq++
				st.L3Pane.Error = "内容已失效或无权读取，请刷新"
				st.PromptCopiedKey, st.PromptCopiedAt = "", time.Time{}
			}
		}
		s.History, _ = spliceDeletedItem(s.History, i)
		clearItemsIf(s.RawCatalog, matchItem)
	}
	for _, st := range a.docReads {
		if st == nil || st.SelectedSession == nil {
			continue
		}
		sessDS := orDefault(st.SelectedSession.DatasetID, st.DatasetID)
		if st.SelectedSession.SessionID == i.ID && api.SameDataset(sessDS, i.Dataset) && st.L3Pane.Selected == nil {
			cancelPaneRead(&st.L3Pane)
			st.L3Pane.readRequest++
			st.L3Loading = false
			st.L3Seq++
			st.L3Pane.Error = "内容已失效或无权读取，请刷新"
			st.PromptCopiedKey, st.PromptCopiedAt = "", time.Time{}
		}
	}
	for ds := range spellings {
		a.detailChunks.InvalidateObject(ds, i.ID)
	}
	clearItemsIf(a.overviewState.Snapshot.Knowledge, func(row Item) bool {
		return sameReadingItem(row, i) || (row.Session == nil && i.Session != nil && api.SameDataset(row.Dataset, i.Dataset) && row.Kind == i.Kind && row.ID == i.ID)
	})
}

func spliceDeletedItem(items []Item, item Item) ([]Item, bool) {
	before := len(items)
	kept := slices.DeleteFunc(items, func(row Item) bool { return sameReadingItem(row, item) })
	if len(kept) == before {
		return items, false
	}
	if len(kept) == 0 {
		return nil, true
	}
	return kept, true
}
