package app

import (
	"context"
	"strconv"
	"strings"

	"github.com/zwhu/memlane/app/api"
	appoverview "github.com/zwhu/memlane/app/overview"
)

type RecallHit = appoverview.RecallHit
type RecallEvent = appoverview.RecallEvent

type rawRecallContext struct {
	Dataset, SessionID, UserID  string
	TotalHits, UnavailableCount int
	UnavailableOnly             bool
	MessageIDs                  map[string]bool
	RevealMessage               bool
	Sessions                    []rawRecallSessionTarget
	SessionIndex                int
}

type rawRecallSessionTarget struct {
	SessionID, UserID string
	MessageIDs        map[string]bool
	HitCount          int
}

func (c ProjectControlClient) recallEvents(ctx context.Context, limit int) ([]RecallEvent, bool, error) {
	var page struct {
		Items []RecallEvent `json:"items"`
		More  bool          `json:"more"`
	}
	err := c.request(ctx, "GET", "/v1/knowledge/recall-events?limit="+strconv.Itoa(min(100, limit)), nil, &page)
	return page.Items, page.More, err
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
		if !s.Knowledge.V2Mode {
			a.reorderKnowledge(s)
		}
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
	bySession := map[string]int{}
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
		index, found := bySession[sessionID]
		if !found {
			index = len(recall.Sessions)
			bySession[sessionID] = index
			recall.Sessions = append(recall.Sessions, rawRecallSessionTarget{SessionID: sessionID, MessageIDs: map[string]bool{}})
		}
		target := &recall.Sessions[index]
		target.HitCount++
		if target.UserID == "" {
			target.UserID = hit.UserID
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
	recall.SessionID, recall.UserID, recall.MessageIDs = primary.SessionID, primary.UserID, primary.MessageIDs
	recall.RevealMessage = len(primary.MessageIDs) > 0
	for index, row := range s.Items {
		if row.Session != nil && row.ID == primary.SessionID &&
			(primary.UserID == "" || row.Session.User == "" || row.Session.User == primary.UserID) {
			if row.Session.User == "" && primary.UserID != "" {
				session := *row.Session
				session.User = primary.UserID
				row.Session = &session
				s.Items[index] = row
			}
			s.RevealItem = row.Key()
			a.selectReadingItem(s, row, false)
			return
		}
	}
	target := Item{ID: primary.SessionID, Dataset: recall.Dataset, Kind: "会话", Title: "会话",
		Session: &Session{ID: primary.SessionID, Dataset: recall.Dataset, User: primary.UserID}}
	s.Items = append([]Item{target}, s.Items...)
	s.RevealItem = target.Key()
	a.selectReadingItem(s, target, false)
}
