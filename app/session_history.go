package app

import (
	"context"
	"encoding/json"
	"fmt"
	kitui "github.com/zwhu/memlane/kit/ui"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/zwhu/memlane/app/api"
	"github.com/zwhu/memlane/app/reading"
	"github.com/zwhu/memlane/app/settings"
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
	if s.SessionTools && sessionHistoryFor(s, item) != nil && item.Detail != nil {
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
	if page.Session.ID != "" {
		sess := page.Session
		if prev := item.Session; prev != nil {
			sess.IsSubagent = sess.IsSubagent || prev.IsSubagent
			if sess.ParentSessionID == "" {
				sess.ParentSessionID = prev.ParentSessionID
			}
			if sess.SubagentRole == "" {
				sess.SubagentRole = prev.SubagentRole
			}
			if sess.NestingDepth == 0 {
				sess.NestingDepth = prev.NestingDepth
			}
			if sess.Agent == "" {
				sess.Agent = prev.Agent
			}
			if sess.AgentKind == "" {
				sess.AgentKind = prev.AgentKind
			}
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
	item.Detail, item.Body, item.ReadingState = &page.SessionDetail, sessionPageBody(page.SessionDetail), "ready"
	if page.HistoryAvailable != nil && !*page.HistoryAvailable {
		item.SessionSummary = sessionHistoryUnavailable(page.HistoryMissingReason)
	} else {
		item.SessionSummary = sessionCoverage(page.SessionDetail)
	}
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
	ctx, cancel, _, _, _ := a.beginPaneRead(s, 20*time.Second)
	fence := a.captureReadFence(s, "")
	s.Reading, s.Error = true, ""
	go func() {
		defer cancel()
		err := control.extractRawSessionQA(ctx, p.ID, item, archiveID)
		a.Update(func() {
			if !fence.valid(a, s) || s.Selected == nil || s.Selected.Key() != item.Key() || s.SourcePage == nil {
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
	control, ok := a.accessClient()
	if !ok || s.Reading || s.SourcePage == nil || item.Session == nil || !item.Session.ArchiveBacked {
		return
	}
	ctx, cancel, _, _, _ := a.beginPaneRead(s, 30*time.Second)
	fence := a.captureReadFence(s, "")
	s.Reading, s.Error = true, ""
	go func() {
		defer cancel()
		body, err := control.fullSessionMessage(ctx, item, id, kind)
		a.Update(func() {
			if !fence.valid(a, s) || s.Selected == nil || s.Selected.Key() != item.Key() || s.SourcePage == nil {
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
							full.ID, full.ArchiveID, full.ManualExtractState = page.QAs[n].ID, id, page.QAs[n].ManualExtractState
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
	ctx, cancel, _, _, _ := a.beginPaneRead(s, 45*time.Second)
	fence := a.captureReadFence(s, "")
	s.Reading, s.Error = true, ""
	control, hasControl := a.accessClient()
	var historyCursor string
	if s.SourcePage != nil && (qa > 0 || trace > 0) {
		historyCursor = s.SourcePage.HistoryCursor
	}
	go func() {
		defer cancel()
		var page SessionHistoryPage
		err := fmt.Errorf("本地网关尚未配置")
		if hasControl {
			page, err = control.rawSessionHistory(ctx, item, qa, trace, historyCursor)
		}
		a.Update(func() {
			if !fence.valid(a, s) || s.Selected == nil || s.Selected.Key() != item.Key() {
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
				page.QAs, page.Traces, page.QAOffset, page.TraceOffset, page.QAMore, page.TraceMore = nil, nil, 0, 0, false, false
				mergeSessionHistoryMeta(&item, page, qa == 0 && trace == 0)
				item.Detail, item.Body, item.SessionSummary = &page.SessionDetail, "", sessionHistoryUnavailable(page.HistoryMissingReason)
				s.SessionTools, s.Selected, s.SourcePage = false, &item, &page
				return
			}
			if appendRows && s.SourcePage != nil {
				prev := s.SourcePage
				if qa > 0 {
					if qa != len(prev.QAs) {
						return
					}
					page.QAs = append(slices.Clone(prev.QAs), page.QAs...)
				} else {
					page.QAs, page.QAMore = prev.QAs, prev.QAMore
				}
				if trace > 0 {
					if trace != len(prev.Traces) {
						return
					}
					page.Traces = append(slices.Clone(prev.Traces), page.Traces...)
				} else {
					page.Traces, page.TraceMore = prev.Traces, prev.TraceMore
				}
				page.QAOffset, page.TraceOffset = 0, 0
			}
			mergeSessionHistoryMeta(&item, page, qa == 0 && trace == 0)
			item.Detail, item.Body, item.SessionSummary = &page.SessionDetail, sessionPageBody(page.SessionDetail), sessionCoverage(page.SessionDetail)
			s.Selected, s.SourcePage = &item, &page
			a.advanceRawRecallSessionIfNeeded(s)
		})
	}()
}

// Keep the knowledge pane intact while showing the source in its actual record tab.
func (a *App) openSourceRecord(origin *pane, knowledge, session Item, page *SessionHistoryPage) {
	location := a.readingLocation()
	cancelPaneLoad(origin)
	origin.Loading = false
	a.epoch++
	a.kind = "原始记录"
	s := a.state()
	cancelPaneRead(s)
	s.readRequest++
	s.SourceReturn, s.History = location, []Item{knowledge}
	s.SubagentParent, s.SubagentParentPage = nil, nil
	s.Selected, s.SourcePage, s.SessionTools, s.SessionSubagents = &session, page, subagentDefaultTools(session, page), false
	s.Reading, s.Error = false, ""
	if !containsReadingItem(s.Items, session.Key()) {
		s.Items = append([]Item{session}, s.Items...)
	}
	s.RevealItem = session.Key()
	a.load(s)
}

func (a *App) loadMoreSubagents(s *pane, parent Item) {
	p, ok := a.current()
	control, hasControl := a.accessClient()
	if s == nil || parent.Session == nil || parent.SubagentsLoading || a.Update == nil || !ok || !hasControl || p.ID == "" {
		return
	}
	setLoading := func(target *Item) {
		if target != nil && target.Key() == parent.Key() {
			target.SubagentsLoading = true
		}
	}
	setLoading(s.Selected)
	for idx := range s.Items {
		setLoading(&s.Items[idx])
	}
	fence := a.captureReadFence(s, "")
	cursor, parentTitle, userID, agentID := parent.SubagentsNextCursor, sessionReadableParentTitle(parent), parent.Session.User, ""
	if parent.Session.ArchiveBacked {
		agentID = parent.Session.Agent
	}
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		resp, err := control.rawChildren(ctx, p.ID, p.Dataset, parent.ID, userID, agentID, cursor)
		reloaded := cursor != "" && isControlInvalidCursor(err)
		if reloaded {
			resp, err = control.rawChildren(ctx, p.ID, p.Dataset, parent.ID, userID, agentID, "")
		}
		a.Update(func() {
			if !fence.valid(a, s) {
				return
			}
			applyTarget := func(target *Item) {
				if target == nil || target.Key() != parent.Key() {
					return
				}
				target.SubagentsLoading = false
				if err != nil {
					if readingUnavailable(err) {
						target.Subagents, target.SubagentsHasMore, target.SubagentsNextCursor, target.SubagentTotalCount = nil, false, "", 0
					} else if isControlInvalidCursor(err) {
						target.SubagentsNextCursor = ""
					}
					return
				}
				if reloaded {
					target.Subagents = nil
				}
				children := make([]Item, 0, len(resp.Items))
				for _, raw := range resp.Items {
					entry := rawSessionFromAPI(raw)
					if entry.ID != "" {
						child := rawSessionEntryToItem(parent.Dataset, entry, true)
						child.ParentTitle = parentTitle
						children = append(children, child)
					}
				}
				target.Subagents = reading.AppendDistinct(target.Subagents, children, Item.Key)
				target.SubagentTotalCount = max(target.SubagentTotalCount, len(target.Subagents))
				target.Subagents, _ = reading.EnforceSlidingWindowDir(target.Subagents, true)
				target.SubagentsHasMore, target.SubagentsNextCursor = resp.HasMore, resp.NextCursor
			}
			if err != nil {
				s.Error = settings.ControlUserError(err)
			}
			applyTarget(s.Selected)
			for idx := range s.Items {
				applyTarget(&s.Items[idx])
			}
			if err != nil && readingUnavailable(err) {
				a.handleReadingFailure(parent, err)
			}
		})
	}()
}

func (a *App) loadMoreSession(s *pane) {
	p := s.SourcePage
	if p == nil || s.Reading {
		return
	}
	if s.SessionTools {
		if p.TraceMore {
			a.readSessionBatch(s, 0, len(p.Traces), true)
		}
	} else if p.QAMore {
		a.readSessionBatch(s, len(p.QAs), 0, true)
	}
}

func (a *App) renderSessionLoadMoreAction(c *ui.Context, s *pane, name string, scroll *ui.ScrollState, inline bool) {
	if s.Reading {
		el := homeText(c, "正在加载更多"+name+"…", homeMeta)
		if inline {
			el.Shrink(0)
		}
		return
	}
	link := projectLink(c, "继续加载"+name, func() {
		if scroll != nil {
			s.SessionLoadMaxY = scroll.MaxY
		}
		a.loadMoreSession(s)
	})
	if inline {
		link.AlignSelf(ui.Center).Shrink(0)
	}
}

func (a *App) sessionLoadMore(c *ui.Context, s *pane, item Item) {
	p := s.SourcePage
	if p == nil {
		return
	}
	name, more, key := "问答", p.QAMore, item.Key()
	if s.SessionTools {
		name, more, key = "工具记录", p.TraceMore, key+"/tools"
	}
	if !more {
		homeText(c, "已加载全部"+name, homeMeta)
		return
	}
	scroll := s.DetailScroll[key]
	a.checkSessionAutoLoad(s, item, scroll)
	a.renderSessionLoadMoreAction(c, s, name, scroll, false)
}

func accentContextBackButton(c *ui.Context, key, bgKey, label string, onClick func()) {
	back := ui.ButtonBase(c.Key(key)).Role(ui.RoleButton).Label(label).
		Cursor(ui.CursorPointer).Height(24).Padding(0, sp2).Gap(4).Radius(radiusSmall).BorderWidth(0).AlignItems(ui.Center).Shrink(0)
	back.Background(kitui.HoverColor(back, bgKey, ui.Transparent, tok.AccentSoft))
	kitui.ButtonPress(back, 0.96)
	back.Children(func() {
		ui.Icon(c, readingBack).FontSize(12).TextColor(tok.Accent).Shrink(0)
		ui.Text(c, label).Font(fontUI).FontSize(fsFootnote).FontWeight(500).TextColor(tok.Accent).SingleLine()
	}).OnClick(onClick)
	ui.Box(c).Size(1, 12).Background(tok.Border).Shrink(0)
}

func (a *App) sourceContext(c *ui.Context, s *pane) {
	origin := s.History[len(s.History)-1]
	summary := kitui.StripInlineBackticks(knowledgePreview(overviewReadingTitle(origin)))
	if summary == "" {
		summary = projectDisplayTitle(origin)
	}
	ui.Column(c).FillWidth().Padding(sp3, sp3).Gap(8).Radius(radius).Background(tok.AccentSofter).Border(1, tok.AccentSoft).Children(func() {
		ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(sp2).Children(func() {
			accentContextBackButton(c, "source-return-btn", "src-back-bg", "返回来源记忆", func() { a.returnFromSource(s) })
			homeText(c, "来源记忆", homeMeta).Shrink(0)
			ui.Spacer(c)
			if a.page == "知识" && a.kind == "知识" && s.Selected != nil && s.Selected.Session != nil {
				selectedCopy, pageCopy := *s.Selected, s.SourcePage
				kitui.TextButton(c, &tok.Tokens, "在原始记录中打开", func() { a.openSourceRecord(s, origin, selectedCopy, pageCopy) }).FontSize(fsCaption).Shrink(0)
			}
		})
		if summary != "" {
			ui.Text(c, summary).Font(fontUI).FontSize(fsFootnote).TextColor(tok.Text1).MaxLines(2).LineHeight(1.5)
		}
		homeText(c, "会话级出处 · 未提供具体问答或工具记录的位置。", homeMeta)
	})
}

func (a *App) sessionHistoryControls(c *ui.Context, s *pane, item Item) bool {
	page := sessionHistoryFor(s, item)
	if page == nil {
		return false
	}
	subagentTotal, hasSubs := max(item.SubagentTotalCount, len(item.Subagents)), len(item.Subagents) > 0
	if !hasSubs {
		s.SessionSubagents = false
	}
	selected := 0
	if hasSubs && s.SessionSubagents {
		selected = 2
	} else if s.SessionTools {
		selected = 1
	}
	labels := []string{"问答", "工具记录"}
	if hasSubs {
		labels = append(labels, fmt.Sprintf("子会话 (%d)", subagentTotal))
	}
	statusText := fmt.Sprintf("问答 · 已加载 %d / %d", len(page.QAs), page.Count)
	if hasSubs && s.SessionSubagents {
		statusText = fmt.Sprintf("共 %d 个关联子会话", subagentTotal)
	} else if s.SessionTools {
		statusText = fmt.Sprintf("工具记录 · 已加载 %d / %d", len(page.Traces), page.ToolCount)
	}
	ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(sp3).Margin(sp1, 0, sp1, 0).Children(func() {
		kitui.Segmented(c, &tok.Tokens, "session-content-type", "会话内容类型", &selected, labels, func() {
			s.SessionTools, s.SessionSubagents, s.SessionLoadMaxY = selected == 1, hasSubs && selected == 2, 0
		})
		homeText(c, statusText, homeMeta).FontFeatures("tnum")
		ui.Spacer(c)
		if !s.SessionSubagents {
			name, more, scrollKey := "问答", page.QAMore, item.Key()
			if s.SessionTools {
				name, more, scrollKey = "工具记录", page.TraceMore, scrollKey+"/tools"
			}
			if more {
				a.renderSessionLoadMoreAction(c, s, name, projectDetailScroll(s, scrollKey), true)
			}
		}
		kitui.RefreshAction(c, &tok.Tokens, "重新读取会话", func() { s.SessionLoadMaxY = 0; a.loadSessionPage(s, 0, 0) }).Disabled(s.Reading)
	})
	return true
}

func sessionHistoryFor(s *pane, item Item) *SessionHistoryPage {
	if p := s.SourcePage; p != nil && p.ID == item.ID && p.Dataset == item.Dataset {
		return p
	}
	return nil
}

func (a *App) checkSessionAutoLoad(s *pane, item Item, scroll *ui.ScrollState) {
	p := sessionHistoryFor(s, item)
	if p == nil || s.SessionSubagents || s.Reading || s.Error != "" || scroll == nil {
		return
	}
	more := p.QAMore
	if s.SessionTools {
		more = p.TraceMore
	}
	if more && scroll.MaxY > 0 && scroll.MaxY > s.SessionLoadMaxY && scroll.Y >= scroll.MaxY-120 {
		s.SessionLoadMaxY = scroll.MaxY
		a.loadMoreSession(s)
	}
}
