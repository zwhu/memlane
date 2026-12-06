package app

import (
	"context"
	"strings"

	"github.com/zwhu/memlane/app/api"
	appoverview "github.com/zwhu/memlane/app/overview"
)

type RecallHit = appoverview.RecallHit
type RecallEvent = appoverview.RecallEvent

const maxRawRecallAutoAdvancePages = 10

type rawRecallContext struct {
	Dataset, SessionID, UserID, AgentID string
	ArchiveBacked                       bool
	ArchiveIDs, EntryIDs, MessageIDs    map[string]bool
	TotalHits, UnavailableCount         int
	UnavailableOnly                     bool
	RevealMessage                       bool
	Sessions                            []rawRecallSessionTarget
	SessionIndex                        int
	InitialListRequest                  uint64
	AutoAdvancePages                    int
}

type rawRecallSessionTarget struct {
	SessionID, UserID, AgentID       string
	ArchiveBacked                    bool
	ArchiveIDs, EntryIDs, MessageIDs map[string]bool
	HitCount                         int
}

func compatibleRecallSubject(user, agent, otherUser, otherAgent string) bool {
	return (user == "" || otherUser == "" || user == otherUser) &&
		(agent == "" || otherAgent == "" || agent == otherAgent)
}

func sessionMatchesRawRecall(recall *rawRecallContext, item *Item) bool {
	return recall != nil && item != nil && item.Session != nil &&
		api.SameDataset(recall.Dataset, item.Dataset) && recall.SessionID == item.ID &&
		compatibleRecallSubject(recall.UserID, recall.AgentID, item.Session.User, item.Session.Agent)
}

func qaMatchesRawRecall(recall *rawRecallContext, q QA) bool {
	if recall == nil || recall.UnavailableOnly {
		return false
	}
	if len(recall.ArchiveIDs) > 0 {
		if archiveID := strings.TrimSpace(q.ArchiveID); archiveID != "" {
			return recall.ArchiveIDs[archiveID]
		}
		return false
	}
	if len(recall.EntryIDs) > 0 {
		if entryID := strings.TrimSpace(q.EntryID); entryID != "" && recall.EntryIDs[entryID] {
			return true
		}
		return q.ID != "" && recall.EntryIDs[strings.TrimSpace(q.ID)]
	}
	if strings.TrimSpace(q.ArchiveID) != "" {
		return false
	}
	return q.ID != "" && recall.MessageIDs[q.ID]
}

func sessionHasRecalledQA(recall *rawRecallContext, qas []QA) bool {
	for _, q := range qas {
		if qaMatchesRawRecall(recall, q) {
			return true
		}
	}
	return false
}

func (a *App) advanceRawRecallSessionIfNeeded(s *pane) {
	if s == nil || s.RawRecall == nil || !s.RawRecall.RevealMessage || s.RawRecall.UnavailableOnly ||
		!sessionMatchesRawRecall(s.RawRecall, s.Selected) || s.Selected.Detail == nil {
		return
	}
	recall := s.RawRecall
	if sessionHasRecalledQA(recall, s.Selected.Detail.QAs) {
		return
	}
	if s.SourcePage != nil && s.SourcePage.QAMore && recall.AutoAdvancePages < maxRawRecallAutoAdvancePages && !s.Reading {
		recall.AutoAdvancePages++
		a.readSessionBatch(s, len(s.SourcePage.QAs), 0, true)
		return
	}
	recall.RevealMessage = false
}

func withdrawRawRecallBody(s *pane) {
	s.Selected, s.SourcePage = nil, nil
	s.SessionTools, s.SessionSubagents = false, false
	s.RawRecall.RevealMessage = false
}

func withdrawRawRecallSession(s *pane) {
	withdrawRawRecallBody(s)
	s.RawRecall.UnavailableOnly = true
	s.RevealItem = ""
}

func (c ProjectControlClient) recallActivityPage(ctx context.Context, limit int) ([]RecallEvent, bool, []activityRow, bool, error) {
	apiCl, err := newControlAPIClient(c)
	if err != nil {
		return nil, false, nil, false, err
	}
	var page struct {
		Items            []RecallEvent `json:"items"`
		More             bool          `json:"more"`
		PipelineRuns     []activityRow `json:"pipeline_runs"`
		PipelineRunsMore bool          `json:"pipeline_runs_more"`
	}
	err = apiCl.ControlRecallEvents(ctx, limit, &page)
	return page.Items, page.More, page.PipelineRuns, page.PipelineRunsMore, err
}

func (c ProjectControlClient) recallEvents(ctx context.Context, limit int) ([]RecallEvent, bool, error) {
	items, more, _, _, err := c.recallActivityPage(ctx, limit)
	return items, more, err
}

func mergeRecallActivity(events []overviewEvent, recalls []RecallEvent, projects []Project, want int) ([]overviewEvent, bool) {
	return appoverview.MergeRecallActivity(events, recalls, overviewProjectRefs(projects), want)
}

func (a *App) openRecalledCards(event RecallEvent, dataset, kind string) {
	switch kind {
	case "qa":
		a.openRecalledQA(event, dataset)
		return
	case "", "knowledge":
	default:
		return
	}
	filter := map[string]bool{}
	for _, hit := range event.Hits {
		if api.SameDataset(hit.Dataset, dataset) && !hit.IsQA() {
			filter[hit.Document] = true
		}
	}
	if len(filter) == 0 {
		return
	}
	for index, p := range a.Config.Projects {
		if !api.SameDataset(p.Dataset, dataset) {
			continue
		}
		a.navigate("知识", index)
		s := a.state()
		s.Knowledge.RecallFilter = filter
		s.Knowledge.RecallAgentID = event.AgentID
		s.Knowledge.RecallEventID = event.ID
		s.Knowledge.Detail = false
		a.loadKnowledgeFeed(s)
		return
	}
	for index, p := range a.Config.Common {
		if !api.SameDataset(p.Dataset, dataset) {
			continue
		}
		a.navigate("通用知识", index)
		s := a.state()
		s.Knowledge.RecallFilter = filter
		s.Knowledge.RecallAgentID, s.Knowledge.RecallEventID = event.AgentID, event.ID
		s.Offset, s.CommonPageIndex = 0, 0
		s.CommonNav, s.CommonCursors = nil, nil
		s.Selected = nil
		a.load(s)
		return
	}
}

func (a *App) openRecalledQA(event RecallEvent, dataset string) {
	recall := &rawRecallContext{}
	bySession := map[string][]int{}
	for _, hit := range event.Hits {
		if !api.SameDataset(hit.Dataset, dataset) || !hit.IsQA() {
			continue
		}
		recall.TotalHits++
		sessionID := strings.TrimSpace(hit.SessionID)
		if sessionID == "" {
			recall.UnavailableCount++
			continue
		}
		index := -1
		for _, candidate := range bySession[sessionID] {
			target := recall.Sessions[candidate]
			if !compatibleRecallSubject(target.UserID, target.AgentID, hit.UserID, hit.AgentID) {
				continue
			}
			if index >= 0 {
				index = -1
				break
			}
			index = candidate
		}
		if index < 0 {
			index = len(recall.Sessions)
			bySession[sessionID] = append(bySession[sessionID], index)
			recall.Sessions = append(recall.Sessions, rawRecallSessionTarget{
				SessionID: sessionID, MessageIDs: map[string]bool{}, ArchiveIDs: map[string]bool{}, EntryIDs: map[string]bool{},
			})
		}
		target := &recall.Sessions[index]
		target.HitCount++
		if target.UserID == "" {
			target.UserID = hit.UserID
		}
		if target.AgentID == "" {
			target.AgentID = hit.AgentID
		}
		if hit.ArchiveID != "" {
			target.ArchiveBacked = true
			target.ArchiveIDs[hit.ArchiveID] = true
		}
		if hit.EntryID != "" {
			target.ArchiveBacked = true
			target.EntryIDs[hit.EntryID] = true
		}
		if hit.MessageID != "" {
			target.MessageIDs[hit.MessageID] = true
		}
	}
	if recall.TotalHits == 0 {
		return
	}
	for index, p := range a.Config.Projects {
		if !api.SameDataset(p.Dataset, dataset) {
			continue
		}
		a.navigateKind("知识", index, "原始记录")
		s := a.state()
		recall.Dataset = p.Dataset
		recall.InitialListRequest = s.request
		recall.UnavailableOnly = len(recall.Sessions) == 0
		s.RawRecall = recall
		if recall.UnavailableOnly {
			s.Selected, s.History, s.SourceReturn, s.SourcePage = nil, nil, nil, nil
			s.SubagentParent, s.SubagentParentPage = nil, nil
			s.Reading, s.ReadingSource = false, false
		} else {
			a.openRawRecallSession(s, 0)
		}
		return
	}
}

func (a *App) openRawRecallSession(s *pane, index int) {
	recall := s.RawRecall
	if recall == nil || index < 0 || index >= len(recall.Sessions) {
		return
	}
	primary := recall.Sessions[index]
	recall.SessionIndex = index
	recall.SessionID, recall.UserID, recall.AgentID = primary.SessionID, primary.UserID, primary.AgentID
	recall.ArchiveBacked, recall.ArchiveIDs, recall.EntryIDs, recall.MessageIDs = primary.ArchiveBacked, primary.ArchiveIDs, primary.EntryIDs, primary.MessageIDs
	recall.UnavailableOnly = false
	recall.AutoAdvancePages = 0
	recall.RevealMessage = len(primary.ArchiveIDs) > 0 || len(primary.EntryIDs) > 0 || len(primary.MessageIDs) > 0
	rowIndex, matches := -1, 0
	for index, row := range s.Items {
		if !sessionMatchesRawRecall(recall, &row) {
			continue
		}
		if row.Session.User == primary.UserID && row.Session.Agent == primary.AgentID {
			rowIndex, matches = index, 1
			break
		}
		rowIndex, matches = index, matches+1
	}
	if matches == 1 {
		target := rawRecallReadTarget(recall, s.Items[rowIndex])
		s.Items[rowIndex] = target
		s.RevealItem = target.Key()
		a.selectReadingItem(s, target, false)
		return
	}
	target := rawRecallSessionItem(recall)
	s.Items = append([]Item{target}, s.Items...)
	s.RevealItem = target.Key()
	a.selectReadingItem(s, target, false)
}

func rawRecallSessionItem(recall *rawRecallContext) Item {
	return Item{ID: recall.SessionID, Dataset: recall.Dataset, Kind: "会话", Title: "会话",
		Session: &Session{ID: recall.SessionID, Dataset: recall.Dataset, User: recall.UserID,
			Agent: recall.AgentID, ArchiveBacked: recall.ArchiveBacked}}
}

func rawRecallReadTarget(recall *rawRecallContext, row Item) Item {
	session := *row.Session
	if session.User == "" {
		session.User = recall.UserID
	}
	if session.Agent == "" {
		session.Agent = recall.AgentID
	}
	session.ArchiveBacked = session.ArchiveBacked || recall.ArchiveBacked
	row.Session = &session
	return row
}
