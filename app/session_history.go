package app

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/zwhu/memlane/app/api"
)

type SessionHistoryPage struct {
	ParentHostNamed bool   `json:"parent_host_named,omitempty"`
	HistoryCursor   string `json:"history_cursor,omitempty"`
	SessionDetail
	Paging      bool              `json:"history_paging"`
	QAOffset    int               `json:"qa_offset"`
	TraceOffset int               `json:"trace_offset"`
	Limit       int               `json:"page_limit"`
	QAMore      bool              `json:"qa_more"`
	TraceMore   bool              `json:"trace_more"`
	ParentLabel string            `json:"parent_label,omitempty"`
	Subagents   []rawSessionEntry `json:"subagents,omitempty"`
}

func sessionPageBody(d SessionDetail) string {
	var body strings.Builder
	for _, q := range d.QAs {
		fmt.Fprintf(&body, "## 用户\n\n%s\n\n## Agent\n\n%s\n\n", q.Question, q.Answer)
	}
	return body.String()
}

func sessionCopyBody(s *pane, item Item) string {
	if s.SessionSubagents && len(item.Subagents) > 0 {
		var body strings.Builder
		for _, child := range item.Subagents {
			fmt.Fprintf(&body, "- [%s] %s (%s) `%s`\n", subagentBadgeLabel(child.Session), projectDisplayTitle(child), child.SessionSummary, child.ID)
		}
		return body.String()
	}
	if s.SessionTools && s.SourcePage != nil && s.SourcePage.ID == item.ID && s.SourcePage.Dataset == item.Dataset && item.Detail != nil {
		body, _ := json.MarshalIndent(item.Detail.Traces, "", "  ")
		return string(body)
	}
	return itemPresentation(item).VisibleBody
}

func validateSessionHistoryPage(page SessionHistoryPage, dataset, sessionID, user string, qa, trace int) error {
	if page.ID != sessionID || !api.SameDataset(page.Dataset, dataset) || (user != "" && page.User != user) || !page.Paging {
		return fmt.Errorf("来源会话身份或分页结果已变化")
	}
	if page.HistoryAvailable != nil && !*page.HistoryAvailable {
		if page.Count != 0 || page.ToolCount != 0 || len(page.QAs) != 0 || len(page.Traces) != 0 || page.QAMore || page.TraceMore {
			return fmt.Errorf("来源会话身份或分页结果已变化")
		}
		return nil
	}
	if page.QAOffset != qa || page.TraceOffset != trace || page.Limit != 20 ||
		page.Count < qa || page.ToolCount < trace ||
		len(page.QAs) != min(20, page.Count-qa) || len(page.Traces) != min(20, page.ToolCount-trace) ||
		page.QAMore != (qa+len(page.QAs) < page.Count) || page.TraceMore != (trace+len(page.Traces) < page.ToolCount) {
		return fmt.Errorf("来源会话身份或分页结果已变化")
	}
	return nil
}

func mergeSessionHistoryMeta(item *Item, page SessionHistoryPage, refreshChildren bool) {
	prevSess := item.Session
	if page.Session.ID != "" {
		sess := page.Session
		if !sess.IsSubagent && prevSess != nil && prevSess.IsSubagent {
			sess.IsSubagent = true
		}
		if sess.ParentSessionID == "" && prevSess != nil {
			sess.ParentSessionID = prevSess.ParentSessionID
		}
		if sess.SubagentRole == "" && prevSess != nil {
			sess.SubagentRole = prevSess.SubagentRole
		}
		if sess.NestingDepth == 0 && prevSess != nil {
			sess.NestingDepth = prevSess.NestingDepth
		}
		if sess.Agent == "" && prevSess != nil {
			sess.Agent = prevSess.Agent
		}
		if sess.AgentKind == "" && prevSess != nil {
			sess.AgentKind = prevSess.AgentKind
		}
		item.Session = &sess
	}
	if strings.TrimSpace(page.ParentLabel) != "" {
		item.ParentTitle = sessionLabelTitle(page.ParentLabel, page.ParentHostNamed)
	}
	if refreshChildren && len(page.Subagents) > 0 {
		item.Subagents = rawSessionEntriesToItems(item.Dataset, page.Subagents, true)
	}
}

func sessionHistoryUnavailable(reason string) string {
	if reason == "legacy_missing" {
		return "早期原文不可用"
	}
	return "原始会话原文已过期或未留存"
}

func sessionItemFromHistoryPage(item Item, page SessionHistoryPage) (Item, *SessionHistoryPage) {
	if page.Dataset != "" {
		item.Dataset = page.Dataset
	}
	if page.ID != "" {
		item.ID = page.ID
	}
	if item.Kind == "" {
		item.Kind = "会话"
	}
	if page.Updated != "" {
		item.Date = page.Updated
	}
	mergeSessionHistoryMeta(&item, page, true)
	item.Detail, item.Body = &page.SessionDetail, sessionPageBody(page.SessionDetail)
	if page.HistoryAvailable != nil && !*page.HistoryAvailable {
		item.SessionSummary = sessionHistoryUnavailable(page.HistoryMissingReason)
	} else {
		item.SessionSummary = sessionCoverage(page.SessionDetail)
	}
	item.ReadingState = "ready"
	if page.Label != "" {
		item.Title = sessionLabelTitle(page.Label, page.HostNamed)
	} else if len(page.QAs) > 0 {
		item.Title = sessionTitle(page.QAs[0].Question)
	}
	return item, &page
}

func subagentDefaultTools(item Item, page *SessionHistoryPage) bool {
	return item.Session != nil && item.Session.IsSubagent && page != nil && page.Count == 0 && page.ToolCount > 0
}

func fetchSessionHistoryPage(ctx context.Context, control ProjectControlClient, hasControl bool, _ Client, item Item) (Item, *SessionHistoryPage, error) {
	if !hasControl {
		return Item{}, nil, fmt.Errorf("本地网关尚未配置")
	}
	page, err := control.rawSessionHistory(ctx, item, 0, 0)
	if err != nil {
		return Item{}, nil, err
	}
	result, sessionPage := sessionItemFromHistoryPage(item, page)
	return result, sessionPage, nil
}

func (c Client) sessionHistory(ctx context.Context, item Item, qa, trace int) (SessionHistoryPage, error) {
	control, ok := c.controlClient()
	if !ok {
		return SessionHistoryPage{}, fmt.Errorf("本地网关尚未配置")
	}
	return control.rawSessionHistory(ctx, item, qa, trace)
}

func (c Client) sourceWithHistory(ctx context.Context, original Item) (Item, *SessionHistoryPage, error) {
	item, err := c.source(ctx, original)
	if err != nil {
		return item, nil, err
	}
	return c.readSessionHistory(ctx, item)
}

func (c Client) readSessionHistory(ctx context.Context, item Item) (Item, *SessionHistoryPage, error) {
	page, err := c.sessionHistory(ctx, item, 0, 0)
	if err != nil {
		return item, nil, err
	}
	out, pagePtr := sessionItemFromHistoryPage(item, page)
	return out, pagePtr, nil
}

func (a *App) extractRawSessionQA(s *pane, item Item, archiveID string) {
	p, project := a.current()
	control, configured := a.accessClient()
	if !project || !configured || !api.SameDataset(p.Dataset, item.Dataset) || p.ID == "" ||
		item.Session == nil || !item.Session.ArchiveBacked || s.SourcePage == nil || s.Reading {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	if s.readCancel != nil {
		s.readCancel()
	}
	s.readCancel = cancel
	s.readRequest++
	request, epoch, authEpoch := s.readRequest, a.epoch, a.authEpoch
	s.Reading, s.Error = true, ""
	go func() {
		defer cancel()
		err := control.extractRawSessionQA(ctx, p.ID, item, archiveID)
		a.Update(func() {
			if epoch != a.epoch || authEpoch != a.authEpoch || request != s.readRequest || s.Selected == nil ||
				s.Selected.Key() != item.Key() || s.SourcePage == nil || !a.syncReadingIdentity() {
				return
			}
			s.Reading = false
			if err != nil {
				s.Error = "问答提交提炼失败：" + err.Error()
				return
			}
			page := *s.SourcePage
			page.QAs = slices.Clone(page.QAs)
			for i := range page.QAs {
				if page.QAs[i].ArchiveID == archiveID {
					page.QAs[i].ManualExtractState = "queued"
					break
				}
			}
			result := *s.Selected
			result.Detail = &page.SessionDetail
			s.SourcePage, s.Selected = &page, &result
		})
	}()
}

func (a *App) readFullSessionMessage(s *pane, item Item, id, kind string) {
	if s.Reading || s.SourcePage == nil || item.Session == nil || !item.Session.ArchiveBacked {
		return
	}
	control, ok := a.accessClient()
	if !ok {
		return
	}
	if s.readCancel != nil {
		s.readCancel()
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	s.readCancel = cancel
	s.readRequest++
	request, epoch, authEpoch := s.readRequest, a.epoch, a.authEpoch
	s.Reading, s.Error = true, ""
	go func() {
		defer cancel()
		body, err := control.fullSessionMessage(ctx, item, id, kind)
		a.Update(func() {
			if epoch != a.epoch || authEpoch != a.authEpoch || request != s.readRequest || s.Selected == nil ||
				s.Selected.Key() != item.Key() || s.SourcePage == nil || !a.syncReadingIdentity() {
				return
			}
			s.Reading = false
			if err != nil {
				s.Error = "完整原文读取失败：" + err.Error()
				return
			}
			page := *s.SourcePage
			switch kind {
			case "capture_qa":
				var full QA
				if err = json.Unmarshal(body, &full); err == nil {
					page.QAs = slices.Clone(page.QAs)
					for n := range page.QAs {
						if page.QAs[n].ArchiveID == id {
							full.ID, full.ArchiveID = page.QAs[n].ID, id
							full.ManualExtractState = page.QAs[n].ManualExtractState
							page.QAs[n] = full
						}
					}
				}
			case "capture_trace":
				var full Trace
				if err = json.Unmarshal(body, &full); err == nil {
					full.Truncated = false
					page.Traces = slices.Clone(page.Traces)
					for n := range page.Traces {
						if page.Traces[n].ArchiveID == id {
							full.ID, full.ArchiveID = page.Traces[n].ID, id
							page.Traces[n] = full
						}
					}
				}
			}
			if err != nil {
				s.Error = "完整原文格式无法读取"
				return
			}
			result := *s.Selected
			result.Detail, result.Body = &page.SessionDetail, sessionPageBody(page.SessionDetail)
			s.SourcePage, s.Selected = &page, &result
		})
	}()
}

func sourceSession(s *pane) bool {
	return s != nil && len(s.History) > 0 && s.Selected != nil && s.Selected.Session != nil
}

func (a *App) loadSessionPage(s *pane, qa, trace int) { a.readSessionBatch(s, qa, trace, false) }

func (a *App) readSessionBatch(s *pane, qa, trace int, appendRows bool) {
	if s.Selected == nil || s.Selected.Session == nil || s.Reading {
		return
	}
	item := *s.Selected
	if s.readCancel != nil {
		s.readCancel()
	}
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	s.readCancel = cancel
	s.readRequest++
	request, epoch, authEpoch := s.readRequest, a.epoch, a.authEpoch
	s.Reading, s.Error = true, ""
	control, hasControl := a.accessClient()
	var historyCursor string
	if s.SourcePage != nil && (qa > 0 || trace > 0) {
		historyCursor = s.SourcePage.HistoryCursor
	}
	go func() {
		defer cancel()
		var page SessionHistoryPage
		var err error
		if hasControl {
			page, err = control.rawSessionHistory(ctx, item, qa, trace, historyCursor)
		} else {
			err = fmt.Errorf("本地网关尚未配置")
		}
		a.Update(func() {
			if epoch != a.epoch || authEpoch != a.authEpoch || request != s.readRequest || s.Selected == nil || s.Selected.Key() != item.Key() || !a.syncReadingIdentity() {
				return
			}
			s.Reading = false
			recalledSession := sessionMatchesRawRecall(s.RawRecall, &item)
			if err != nil {
				if recalledSession {
					if status, ok := httpStatusCode(err); ok && status == http.StatusNotFound {
						a.unavailableReadingItem(item)
						withdrawRawRecallSession(s)
						return
					}
					if appendRows {
						s.RawRecall.RevealMessage = false
					} else {
						withdrawRawRecallBody(s)
					}
				}
				s.Error = "会话读取失败，请重新读取：" + err.Error()
				if readingUnavailable(err) {
					s.SourcePage = nil
				}
				a.handleReadingFailure(item, err)
				return
			}
			if page.HistoryAvailable != nil && !*page.HistoryAvailable {
				if recalledSession {
					a.unavailableReadingItem(item)
					withdrawRawRecallSession(s)
					return
				}
				page.QAs, page.Traces = nil, nil
				page.QAOffset, page.TraceOffset = 0, 0
				page.QAMore, page.TraceMore = false, false
				mergeSessionHistoryMeta(&item, page, qa == 0 && trace == 0)
				item.Detail, item.Body = &page.SessionDetail, ""
				item.SessionSummary = sessionHistoryUnavailable(page.HistoryMissingReason)
				s.SessionTools = false
				s.Selected, s.SourcePage = &item, &page
				return
			}
			if appendRows && s.SourcePage != nil {
				previous := s.SourcePage
				if qa > 0 {
					if qa != len(previous.QAs) {
						return
					}
					page.QAs = append(append([]QA(nil), previous.QAs...), page.QAs...)
				} else {
					page.QAs = previous.QAs
				}
				if trace > 0 {
					if trace != len(previous.Traces) {
						return
					}
					page.Traces = append(append([]Trace(nil), previous.Traces...), page.Traces...)
				} else {
					page.Traces = previous.Traces
				}
				if qa == 0 {
					page.QAMore = previous.QAMore
				}
				if trace == 0 {
					page.TraceMore = previous.TraceMore
				}
				page.QAOffset, page.TraceOffset = 0, 0
			}
			mergeSessionHistoryMeta(&item, page, qa == 0 && trace == 0)
			item.Detail, item.Body = &page.SessionDetail, sessionPageBody(page.SessionDetail)
			item.SessionSummary = sessionCoverage(page.SessionDetail)
			s.Selected, s.SourcePage = &item, &page
			a.advanceRawRecallSessionIfNeeded(s)
		})
	}()
}

// Keep the knowledge pane intact while showing the source in its actual record tab.
func (a *App) openSourceRecord(origin *pane, knowledge, session Item, page *SessionHistoryPage) {
	location := a.readingLocation()
	a.cancelTitles(origin)
	if origin.cancel != nil {
		origin.cancel()
	}
	origin.Loading = false
	a.epoch++
	a.kind = "原始记录"
	s := a.state()
	if s.readCancel != nil {
		s.readCancel()
	}
	s.readRequest++
	s.SourceReturn = location
	s.History = []Item{knowledge}
	s.SubagentParent, s.SubagentParentPage = nil, nil
	s.Selected, s.SourcePage, s.SessionTools, s.SessionSubagents = &session, page, subagentDefaultTools(session, page), false
	s.Reading, s.Error = false, ""
	if !containsReadingItem(s.Items, session.Key()) {
		s.Items = append([]Item{session}, s.Items...)
	}
	s.RevealItem = session.Key()
	a.load(s)
}
