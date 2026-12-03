package app

import (
	"context"
	"net/http"
	"time"

	"github.com/zwhu/memlane/app/api"
)

func matchesSessionItem(a, b Item) bool {
	if a.Session == nil || b.Session == nil {
		return a.Key() == b.Key()
	}
	return api.SameDataset(a.Dataset, b.Dataset) && a.ID == b.ID &&
		compatibleRecallSubject(a.Session.User, a.Session.Agent, b.Session.User, b.Session.Agent)
}

func (a *App) selectItem(s *pane, i Item) {
	a.selectReadingItem(s, i, true)
}

func (a *App) selectReadingItem(s *pane, i Item, human bool) {
	if human && s.RawRecall != nil {
		s.RawRecall.RevealMessage = false
		s.RawRecall.AutoAdvancePages = 0
	}
	if human && a.page == "知识" && a.kind == "知识" {
		s.Knowledge.Detail = true
	}
	if s.Locating {
		if s.cancel != nil {
			s.cancel()
		}
		s.request++
		s.Loading, s.Locating = false, false
	}
	if s.HomeAnchor != nil && s.HomeAnchor.Key() != i.Key() {
		s.HomeAnchor = nil
	}
	s.SourcePage, s.SessionTools, s.SessionSubagents, s.SessionLoadMaxY = nil, false, false, 0
	s.SubagentParent, s.SubagentParentPage = nil, nil
	if s.readCancel != nil {
		s.readCancel()
	}
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	s.readCancel = cancel
	s.readRequest++
	request, epoch, authEpoch := s.readRequest, a.epoch, a.authEpoch
	generation := a.readingGeneration(s)
	s.Reading = true
	s.History = nil
	s.SourceReturn = nil
	a.resetOverviewFloor(s)
	s.Error = ""
	sameSelected := s.Selected != nil && s.Selected.Key() == i.Key() && matchesSessionItem(*s.Selected, i)
	if !sameSelected || keyForReading("", *s.Selected, generation) != keyForReading("", i, generation) {
		s.Selected = &i
	}
	update := a.Update
	if update == nil {
		cancel()
		s.Reading = false
		return
	}
	client, titles := a.Client, a.titles
	control, hasControl := a.accessClient()
	revision := a.readingRevisions[i.Key()]
	valid := func() bool {
		return epoch == a.epoch && authEpoch == a.authEpoch && request == s.readRequest &&
			revision == a.readingRevisions[i.Key()] && a.syncReadingIdentity()
	}
	go func() {
		defer cancel()
		var result Item
		var sessionPage *SessionHistoryPage
		var err error
		if i.Document != nil {
			if i.BodyLoaded && !sameSelected {
				if _, idErr := readingIdentity(client); idErr != nil {
					err = idErr
				} else {
					result = i
					result.ReadingState = "ready"
				}
			} else {
				result, err = titles.read(ctx, client, i, generation, true, false)
			}
		} else if i.Session != nil {
			result, sessionPage, err = fetchSessionHistoryPage(ctx, control, hasControl, client, i)
		} else {
			result, err = client.read(ctx, i)
		}
		if result.RecallStats == nil {
			result.RecallStats = i.RecallStats
		}
		update(func() {
			if !valid() {
				return
			}
			s.Reading = false
			recalledSession := sessionMatchesRawRecall(s.RawRecall, &i)
			if err != nil {
				if recalledSession {
					if status, ok := httpStatusCode(err); ok && status == http.StatusNotFound {
						a.unavailableReadingItem(i)
						withdrawRawRecallSession(s)
						return
					}
					withdrawRawRecallBody(s)
				}
				if i.Session != nil && !readingAuthDenied(err) {
					s.Error = "原文暂时无法读取：" + err.Error()
				} else {
					s.Error = err.Error()
				}
				a.handleReadingFailure(i, err)
				return
			}
			if recalledSession && sessionPage != nil &&
				sessionPage.HistoryAvailable != nil && !*sessionPage.HistoryAvailable {
				a.unavailableReadingItem(i)
				withdrawRawRecallSession(s)
				return
			}
			s.Selected = &result
			s.SourcePage = sessionPage
			s.SessionSubagents = false
			if subagentDefaultTools(result, sessionPage) {
				s.SessionTools = true
			}
			a.publishOverviewTitle(result)
			kept := s.Items[:0]
			updatedSession := false
			for _, row := range s.Items {
				rowKey := row.Key()
				if matchesSessionItem(result, row) && (recalledSession || rowKey == result.Key() || (i.Session != nil && rowKey == i.Key())) {
					if result.Session != nil && s.RevealItem == rowKey {
						s.RevealItem = result.Key()
					}
					if updatedSession {
						continue
					}
					row.Title = result.Title
					if result.SessionSummary != "" {
						row.SessionSummary = result.SessionSummary
					}
					if len(result.Subagents) > 0 {
						row.Subagents = result.Subagents
					}
					if result.Session != nil {
						updatedSession = true
						sCopy := *result.Session
						row.Dataset, row.Session = result.Dataset, &sCopy
						if result.Date != "" {
							row.Date = result.Date
						}
					}
					if result.ParentTitle != "" {
						row.ParentTitle = result.ParentTitle
					}
					if result.ReadingState == "ready" {
						row.ReadingState = "ready"
					}
				}
				kept = append(kept, row)
			}
			clear(s.Items[len(kept):])
			s.Items = kept
			a.advanceRawRecallSessionIfNeeded(s)
		})
		// The catalog already supplies available recall counts. Revalidate them
		// independently so a slow stats request cannot hold back readable text.
		if err == nil && result.Kind == "知识" && hasControl {
			statsCtx, statsCancel := context.WithTimeout(ctx, 2*time.Second)
			stats, statsErr := control.knowledgeRecall(statsCtx, result)
			statsCancel()
			if statsErr == nil {
				update(func() {
					if valid() && s.Selected != nil && s.Selected.Key() == result.Key() {
						s.Selected.RecallStats = stats
					}
				})
			}
		}
	}()
}
func (a *App) source(s *pane) {
	if s.Selected == nil || s.Selected.Source == "" && s.Selected.SourceDocument == "" {
		return
	}
	original := *s.Selected
	if s.readCancel != nil {
		s.readCancel()
	}
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	s.readCancel = cancel
	s.readRequest++
	request, epoch, authEpoch := s.readRequest, a.epoch, a.authEpoch
	s.Reading = true
	s.ReadingSource = true
	client := a.Client
	control, hasControl := a.accessClient()
	titles, generation := a.titles, a.readingGeneration(s)
	go func() {
		defer cancel()
		var i Item
		var sessionPage *SessionHistoryPage
		var err error
		if original.SourceDocument != "" {
			i, err = client.documentInfoByID(ctx, original.Dataset, original.SourceDocument)
			if err == nil {
				i, err = titles.read(ctx, client, i, generation, true, false)
			}
		} else if hasControl {
			target := Item{ID: original.Source, Dataset: original.Dataset, Kind: "会话", Session: &Session{ID: original.Source, Dataset: original.Dataset}}
			page, fastErr := control.rawSessionHistory(ctx, target, 0, 0)
			if fastErr == nil {
				i, sessionPage = sessionItemFromHistoryPage(target, page)
			} else if !shouldFallbackFromRawControlError(ctx, fastErr) {
				err = fastErr
			} else {
				i, sessionPage, err = client.sourceWithHistory(ctx, original)
			}
		} else {
			i, sessionPage, err = client.sourceWithHistory(ctx, original)
		}
		a.Update(func() {
			if epoch != a.epoch || authEpoch != a.authEpoch || request != s.readRequest {
				return
			}
			if !a.syncReadingIdentity() {
				return
			}
			s.Reading = false
			s.ReadingSource = false
			if err != nil {
				if !readingAuthDenied(err) && original.Source != "" {
					s.Error = "原文暂时无法读取：" + err.Error()
				} else {
					s.Error = err.Error()
				}
				if i.ID != "" {
					a.handleReadingFailure(i, err)
				} else if status, ok := httpStatusCode(err); ok && status == 401 {
					a.InvalidateReading("")
				}
				return
			}
			// Stay in place on the current reading pane so the memory list
			// remains visible and returning is one click. Users can still jump
			// to the Raw Records tab via the action in the source context bar.
			s.History = append(s.History, original)
			s.Selected = &i
			s.SubagentParent, s.SubagentParentPage = nil, nil
			s.SourcePage, s.SessionTools, s.SessionSubagents = sessionPage, subagentDefaultTools(i, sessionPage), false
		})
	}()
}
