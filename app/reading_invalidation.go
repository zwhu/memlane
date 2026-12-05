package app

import (
	"strings"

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
		a.projectUI.DeleteTarget = nil
		a.projectUI.DeleteBusy = false
		a.projectUI.DeleteError = ""
		a.projectUI.ArchiveCleanup = ""
		a.projectUI.DeleteGeneration++
	}
	if a.projectUI.RestoreTarget != nil && (dataset == "" || api.SameDataset(a.projectUI.RestoreTarget.Dataset, dataset)) {
		a.projectUI.RestoreTarget = nil
		a.projectUI.RestoreBusy = false
		a.projectUI.RestoreError = ""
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

func (c *overviewController) invalidateReading(dataset string) {
	c.overview.Invalidate(dataset)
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
	// authEpoch is incremented globally by InvalidateReading, so every in-flight
	// pane load/read callback will be fenced on return; always cancel and clear
	// transient loading flags so empty or unrelated panes never stay stuck loading.
	if s.cancel != nil {
		s.cancel()
		s.cancel = nil
	}
	s.Loading = false
	s.Locating = false
	s.Knowledge.Appending = false
	s.Knowledge.Prepending = false
	s.RawAppending = false
	s.ForgottenAppending = false
	if paneMatchesDataset(s, dataset) {
		s.RawRecall = nil
		s.request++
		s.Knowledge.NextCursor = ""
		s.Knowledge.PrevCursor = ""
		s.Knowledge.HasPrev = false
		s.RawNextCursor = ""
		s.ForgottenNextCursor = ""
		s.ForgottenMeta = nil
		s.CommonNextCursor = ""
		s.CommonPrevCursor = ""
		s.CommonHasPrev = false
		s.CommonNav = nil
		s.CommonCursors = nil
		s.CommonPageIndex = 0
	}
	for k := range s.DetailLists {
		if datasetKeyMatches(k, dataset) {
			delete(s.DetailLists, k)
		}
	}
	if len(s.RawCatalog) > 0 {
		s.RawCatalog = filterOutDataset(s.RawCatalog, dataset)
		if len(s.RawCatalog) == 0 {
			s.More = false
		}
	}
	s.Knowledge.Catalog = filterOutDataset(s.Knowledge.Catalog, dataset)
	for k := range s.Knowledge.Measurements {
		if datasetKeyMatches(k, dataset) {
			delete(s.Knowledge.Measurements, k)
		}
	}
	if s.HomeAnchor != nil && (dataset == "" || api.SameDataset(s.HomeAnchor.Dataset, dataset)) {
		s.HomeAnchor = nil
	}
	if s.SubagentParent != nil && (dataset == "" || api.SameDataset(s.SubagentParent.Dataset, dataset)) {
		s.SubagentParent, s.SubagentParentPage, s.SessionSubagents = nil, nil, false
	}
	if s.SubagentParentPage != nil && (dataset == "" || api.SameDataset(s.SubagentParentPage.Dataset, dataset)) {
		s.SubagentParentPage = nil
	}
	if s.SourcePage != nil && (dataset == "" || api.SameDataset(s.SourcePage.Dataset, dataset)) {
		s.SourcePage = nil
	}
	if s.readCancel != nil {
		s.readCancel()
		s.readCancel = nil
	}
	s.Reading, s.ReadingSource = false, false
	if dataset == "" || (s.Selected != nil && api.SameDataset(s.Selected.Dataset, dataset)) {
		s.readRequest++
		if s.Selected != nil {
			s.Selected = nil
			s.Error = "内容已失效或无权读取，请刷新"
		}
	}
	s.History = filterOutDataset(s.History, dataset)
	for n, i := range s.Items {
		if dataset == "" || api.SameDataset(i.Dataset, dataset) {
			clearUnavailableItem(&s.Items[n])
		}
	}
}

func (a *App) invalidateProjectQueues(dataset string) {
	if a.settingsController != nil {
		a.settingsController.ClearProjectQueues(dataset)
	}
}
