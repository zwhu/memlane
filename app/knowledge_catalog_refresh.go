package app

import (
	"context"
	"errors"
	"time"

	"github.com/zwhu/memlane/app/api"
	"github.com/zwhu/memlane/app/reading"
	"github.com/zwhu/memlane/app/shell"
)

func legacyReadingRouteMissing(err error) bool {
	var e *api.APIError
	return errors.As(err, &e) && e.IsNotFound() && e.Code == ""
}

func (a *App) syncProjectCatalogVersion(projectID, datasetID string, catalogVersion string) {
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
	if !ok || (cur.ID != projectID && cur.Dataset != datasetID) {
		return
	}
	s := a.state()
	if s == nil || !s.Loaded {
		return
	}
	if s.Knowledge.CatalogVersion != "" && s.Knowledge.CatalogVersion == newVersion {
		return
	}
	detailScrolled := false
	if s.Selected != nil {
		if sc := s.DetailScroll[s.Selected.Key()]; sc != nil && sc.Y > 2 {
			detailScrolled = true
		}
	}
	if reading.ShouldSilentRefreshOnCatalogChange(s.ListScroll.Y, s.Knowledge.Detail || detailScrolled, s.Loading || s.Knowledge.Appending) {
		a.loadKnowledgeFeed(s)
		return
	}
	s.Knowledge.NewCatalogAvailable = true
	a.verifySelectedKnowledgeVersion(s)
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
	catalogCheck := s.Knowledge.CatalogCheck
	selected, update := *s.Selected, a.Update
	request, rev := s.readRequest, a.readingRevisions[selected.Key()]
	adapter := appShellAdapter{a}
	fence := shell.CaptureFence(adapter)
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		client, err := newAppAPIClient(control)
		var detail api.DocumentDetail
		if err == nil {
			controller := reading.KnowledgeController{KnowledgeDeps: reading.KnowledgeDeps{Client: client}}
			detail, err = controller.Document(ctx, selected.Dataset, selected.ID)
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
