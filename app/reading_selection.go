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

func (a *App) selectItem(s *pane, i Item) { a.selectReadingItem(s, i, true) }

func (a *App) selectReadingItem(s *pane, i Item, human bool) {
	if human && s.RawRecall != nil {
		s.RawRecall.RevealMessage, s.RawRecall.AutoAdvancePages = false, 0
	}
	if human && a.page == "知识" && a.kind == "知识" {
		s.Knowledge.Detail = true
	}
	if s.Locating {
		cancelPaneLoad(s)
		s.request++
		s.Loading, s.Locating = false, false
	}
	if s.HomeAnchor != nil && s.HomeAnchor.Key() != i.Key() {
		s.HomeAnchor = nil
	}
	sameSelected := s.Selected != nil && s.Selected.Key() == i.Key() && matchesSessionItem(*s.Selected, i)
	keepSessionTab := !human && sameSelected && i.Session != nil
	if !keepSessionTab {
		s.SourcePage, s.HighlightReadPath, s.SessionTools, s.SessionSubagents, s.SessionTab, s.SessionTabKey, s.SessionLoadMaxY = nil, "", false, false, "", "", 0
	}
	s.SubagentParent, s.SubagentParentPage, s.History, s.SourceReturn, s.Error = nil, nil, nil, nil, ""
	if !keepSessionTab {
		a.resetOverviewFloor(s)
	}
	ctx, cancel, _, _, _ := a.beginPaneRead(s, 45*time.Second)
	fence := a.captureReadFence(s, i.Key())
	s.Reading = true
	if i.Session != nil && !keepSessionTab {
		s.SessionReadStartedAt, s.SessionReadDelayArmed = time.Time{}, true
	} else if i.Session == nil {
		s.SessionReadStartedAt, s.SessionReadDelayArmed = time.Time{}, false
	}
	if !sameSelected || keyForReading("", *s.Selected, a.readingGeneration(s)) != keyForReading("", i, a.readingGeneration(s)) {
		s.Selected = &i
	}
	update := a.Update
	if update == nil {
		cancel()
		s.Reading, s.SessionReadStartedAt, s.SessionReadDelayArmed = false, time.Time{}, false
		return
	}
	client := a.Client
	control, hasControl := a.accessClient()
	go func() {
		defer cancel()
		var result Item
		var sessionPage *SessionHistoryPage
		var err error
		switch {
		case i.Document != nil && i.BodyLoaded && !sameSelected:
			if _, err = readingIdentity(client); err == nil {
				result = i
				result.ReadingState = "ready"
			}
		case i.Document != nil:
			result, err = readDocumentItem(ctx, client, i)
		case i.Session != nil:
			result, sessionPage, err = fetchSessionHistoryPage(ctx, control, hasControl, client, i)
		default:
			result, err = client.read(ctx, i)
		}
		if result.RecallStats == nil {
			result.RecallStats = i.RecallStats
		}
		update(func() {
			if !fence.valid(a, s) {
				return
			}
			s.Reading, s.SessionReadStartedAt, s.SessionReadDelayArmed = false, time.Time{}, false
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
			if recalledSession && sessionPage != nil && sessionPage.HistoryAvailable != nil && !*sessionPage.HistoryAvailable {
				a.unavailableReadingItem(i)
				withdrawRawRecallSession(s)
				return
			}
			if keepSessionTab {
				s.Selected, s.SourcePage = &result, sessionPage
				s.SessionSubagents = s.SessionSubagents && len(result.Subagents) > 0
				if s.SessionTab != "" {
					s.SessionTabKey = result.Key()
				}
			} else {
				s.Selected, s.SourcePage, s.SessionSubagents, s.SessionTab, s.SessionTabKey = &result, sessionPage, false, "", ""
				if subagentDefaultTools(result, sessionPage) {
					s.SessionTools = true
				}
			}
			a.publishOverviewTitle(result)
			kept, updatedSession := s.Items[:0], false
			for _, row := range s.Items {
				if rowKey := row.Key(); matchesSessionItem(result, row) && (recalledSession || rowKey == result.Key() || (i.Session != nil && rowKey == i.Key())) {
					if result.Session != nil && s.RevealItem == rowKey {
						s.RevealItem = result.Key()
					}
					if updatedSession {
						continue
					}
					row.Title = result.Title
					row.SessionSummary = orDefault(result.SessionSummary, row.SessionSummary)
					row.ParentTitle = orDefault(result.ParentTitle, row.ParentTitle)
					if len(result.Subagents) > 0 {
						row.Subagents = result.Subagents
					}
					if result.Session != nil {
						sCopy := *result.Session
						updatedSession, row.Dataset, row.Session, row.Date = true, result.Dataset, &sCopy, orDefault(result.Date, row.Date)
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
		if err == nil && result.Kind == "知识" && hasControl {
			statsCtx, statsCancel := context.WithTimeout(ctx, 2*time.Second)
			stats, statsErr := control.knowledgeRecall(statsCtx, result)
			statsCancel()
			if statsErr == nil {
				update(func() {
					if fence.valid(a, s) && s.Selected != nil && s.Selected.Key() == result.Key() {
						s.Selected.RecallStats = stats
					}
				})
			}
		}
	}()
}

func (a *App) source(s *pane) {
	if s.Selected == nil || (s.Selected.Source == "" && s.Selected.SourceDocument == "") {
		return
	}
	original := *s.Selected
	ctx, cancel, _, _, _ := a.beginPaneRead(s, 45*time.Second)
	fence := a.captureReadFence(s, "")
	s.Reading, s.ReadingSource = true, true
	client := a.Client
	control, hasControl := a.accessClient()
	go func() {
		defer cancel()
		var i Item
		var sessionPage *SessionHistoryPage
		var err error
		switch {
		case original.SourceDocument != "":
			if i, err = client.documentInfoByID(ctx, original.Dataset, original.SourceDocument); err == nil {
				i, err = readDocumentItem(ctx, client, i)
			}
		case hasControl:
			target := Item{ID: original.Source, Dataset: original.Dataset, Kind: "会话", Session: &Session{ID: original.Source, Dataset: original.Dataset}}
			if page, fastErr := control.rawSessionHistory(ctx, target, 0, 0); fastErr == nil {
				i, sessionPage = sessionItemFromHistoryPage(target, page)
			} else if !shouldFallbackFromRawControlError(ctx, fastErr) {
				err = fastErr
			} else {
				i, sessionPage, err = client.sourceWithHistory(ctx, original)
			}
		default:
			i, sessionPage, err = client.sourceWithHistory(ctx, original)
		}
		a.Update(func() {
			if !fence.valid(a, s) {
				return
			}
			s.Reading, s.ReadingSource = false, false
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
			s.History = append(s.History, original)
			s.Selected, s.SubagentParent, s.SubagentParentPage = &i, nil, nil
			s.SourcePage, s.SessionTools, s.SessionSubagents, s.SessionTab, s.SessionTabKey = sessionPage, subagentDefaultTools(i, sessionPage), false, "", ""
			s.SessionReadStartedAt, s.SessionReadDelayArmed = time.Time{}, false
			if len(sourceEntryIDSet(original)) > 0 {
				s.RevealItem = "__source_anchor__"
			}
		})
	}()
}
