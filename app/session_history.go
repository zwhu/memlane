package app

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"path"
	"slices"
	"strings"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/zwhu/memlane/app/api"
	"github.com/zwhu/memlane/app/settings"
	kitui "github.com/zwhu/memlane/kit/ui"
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

func orDefault(v, fallback string) string {
	if v != "" {
		return v
	}
	return fallback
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
	if page.QAOffset != qa || page.TraceOffset != trace || page.Limit != 20 || page.Count < qa || page.ToolCount < trace ||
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
			sess.ParentSessionID, sess.SubagentRole = orDefault(sess.ParentSessionID, prev.ParentSessionID), orDefault(sess.SubagentRole, prev.SubagentRole)
			sess.Agent, sess.AgentKind = orDefault(sess.Agent, prev.Agent), orDefault(sess.AgentKind, prev.AgentKind)
			if sess.NestingDepth == 0 {
				sess.NestingDepth = prev.NestingDepth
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
	item.Dataset, item.ID = orDefault(page.Dataset, item.Dataset), orDefault(page.ID, item.ID)
	item.Kind, item.Date = orDefault(item.Kind, "会话"), orDefault(page.Updated, item.Date)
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
	out, p := sessionItemFromHistoryPage(item, page)
	return out, p, nil
}

func (c Client) sessionHistory(ctx context.Context, item Item, qa, trace int) (SessionHistoryPage, error) {
	control, err := c.controlClientOrErr()
	if err != nil {
		return SessionHistoryPage{}, err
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
	out, p := sessionItemFromHistoryPage(item, page)
	return out, p, nil
}

func (a *App) runSessionRead(s *pane, item Item, timeout time.Duration, needSourcePage bool, run func(context.Context) (any, error), apply func(any, error)) {
	ctx, cancel, _, _, _ := a.beginPaneRead(s, timeout)
	fence := a.captureReadFence(s, "")
	s.Reading, s.Error = true, ""
	go func() {
		defer cancel()
		val, err := run(ctx)
		a.Update(func() {
			if !fence.valid(a, s) || s.Selected == nil || s.Selected.Key() != item.Key() || (needSourcePage && s.SourcePage == nil) {
				return
			}
			s.Reading = false
			apply(val, err)
		})
	}()
}

func (a *App) extractRawSessionQA(s *pane, item Item, archiveID string) {
	p, project := a.current()
	control, configured := a.accessClient()
	if !project || !configured || !api.SameDataset(p.Dataset, item.Dataset) || p.ID == "" || item.Session == nil || !item.Session.ArchiveBacked || s.SourcePage == nil || s.Reading {
		return
	}
	a.runSessionRead(s, item, 20*time.Second, true,
		func(ctx context.Context) (any, error) {
			return nil, control.extractRawSessionQA(ctx, p.ID, item, archiveID)
		},
		func(_ any, err error) {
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
}

func (a *App) readFullSessionMessage(s *pane, item Item, id, kind string) {
	control, ok := a.accessClient()
	if !ok || s.Reading || s.SourcePage == nil || item.Session == nil || !item.Session.ArchiveBacked {
		return
	}
	a.runSessionRead(s, item, 30*time.Second, true,
		func(ctx context.Context) (any, error) { return control.fullSessionMessage(ctx, item, id, kind) },
		func(val any, err error) {
			if err != nil {
				s.Error = "完整原文读取失败：" + err.Error()
				return
			}
			body, page := val.(json.RawMessage), *s.SourcePage
			switch kind {
			case "capture_qa":
				var full QA
				if err = json.Unmarshal(body, &full); err == nil {
					page.QAs = slices.Clone(page.QAs)
					for n := range page.QAs {
						if page.QAs[n].ArchiveID == id {
							full.ID, full.ArchiveID, full.EntryID, full.ManualExtractState = page.QAs[n].ID, id, page.QAs[n].EntryID, page.QAs[n].ManualExtractState
							full.ReadPaths, full.PostErrorReadPaths, full.SubagentReadPaths, full.ReadPathsTruncated =
								page.QAs[n].ReadPaths, page.QAs[n].PostErrorReadPaths, page.QAs[n].SubagentReadPaths, page.QAs[n].ReadPathsTruncated
							page.QAs[n] = full
						}
					}
				}
			case "capture_trace":
				var full Trace
				if err = json.Unmarshal(body, &full); err == nil {
					full.Truncated, page.Traces = false, slices.Clone(page.Traces)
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
}

func sourceSession(s *pane) bool {
	return s != nil && len(s.History) > 0 && s.Selected != nil && s.Selected.Session != nil
}
func (a *App) loadSessionPage(s *pane, qa, trace int) { a.readSessionBatch(s, qa, trace, false) }

func mergePagedSlice[T any](prev, next []T, offset int, prevMore, nextMore bool) ([]T, bool, bool) {
	if offset <= 0 {
		return prev, prevMore, true
	}
	if offset != len(prev) {
		return nil, false, false
	}
	return append(slices.Clone(prev), next...), nextMore, true
}

func (a *App) readSessionBatch(s *pane, qa, trace int, appendRows bool) {
	if s.Selected == nil || s.Selected.Session == nil || s.Reading {
		return
	}
	item, historyCursor := *s.Selected, ""
	if s.SourcePage != nil && (qa > 0 || trace > 0) {
		historyCursor = s.SourcePage.HistoryCursor
	}
	control, hasControl := a.accessClient()
	a.runSessionRead(s, item, 45*time.Second, false, func(ctx context.Context) (any, error) {
		if !hasControl {
			return SessionHistoryPage{}, fmt.Errorf("本地网关尚未配置")
		}
		return control.rawSessionHistory(ctx, item, qa, trace, historyCursor)
	}, func(val any, err error) {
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
		page := val.(SessionHistoryPage)
		if page.HistoryAvailable != nil && !*page.HistoryAvailable {
			if recalledSession {
				a.unavailableReadingItem(item)
				withdrawRawRecallSession(s)
				return
			}
			page.QAs, page.Traces, page.SessionRecalls, page.QAOffset, page.TraceOffset, page.QAMore, page.TraceMore = nil, nil, nil, 0, 0, false, false
			mergeSessionHistoryMeta(&item, page, qa == 0 && trace == 0)
			item.Detail, item.Body, item.SessionSummary = &page.SessionDetail, "", sessionHistoryUnavailable(page.HistoryMissingReason)
			s.SessionTools, s.Selected, s.SourcePage = false, &item, &page
			return
		}
		if appendRows && s.SourcePage != nil {
			prev := s.SourcePage
			var okQA, okTr bool
			page.QAs, page.QAMore, okQA = mergePagedSlice(prev.QAs, page.QAs, qa, prev.QAMore, page.QAMore)
			page.Traces, page.TraceMore, okTr = mergePagedSlice(prev.Traces, page.Traces, trace, prev.TraceMore, page.TraceMore)
			if !okQA || !okTr {
				return
			}
			if len(page.SessionRecalls) == 0 && len(prev.SessionRecalls) > 0 {
				page.SessionRecalls = prev.SessionRecalls
			}
			page.SessionRecallsRecorded = page.SessionRecallsRecorded || prev.SessionRecallsRecorded
			page.QAOffset, page.TraceOffset = 0, 0
		}
		mergeSessionHistoryMeta(&item, page, qa == 0 && trace == 0)
		item.Detail, item.Body, item.SessionSummary = &page.SessionDetail, sessionPageBody(page.SessionDetail), sessionCoverage(page.SessionDetail)
		s.Selected, s.SourcePage = &item, &page
		a.advanceRawRecallSessionIfNeeded(s)
	})
}

// Keep the knowledge pane intact while showing the source in its actual record tab.
func (a *App) openSourceRecord(origin *pane, knowledge, session Item, page *SessionHistoryPage) {
	location := a.readingLocation()
	a.clearInlineSource(origin)
	cancelPaneLoad(origin)
	origin.Loading = false
	a.epoch++
	a.kind = "原始记录"
	s := a.state()
	cancelPaneRead(s)
	s.readRequest++
	s.SourceReturn, s.History, s.SubagentParent, s.SubagentParentPage = location, []Item{knowledge}, nil, nil
	s.Selected, s.SourcePage, s.SessionTools, s.SessionSubagents, s.Reading, s.Error = &session, page, subagentDefaultTools(session, page), false, false, ""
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
	matchParent := func(it *Item) bool { return it.Key() == parent.Key() }
	updatePaneItem(s, matchParent, func(t *Item) { t.SubagentsLoading = true })
	fence, cursor, parentTitle, userID, agentID := a.captureReadFence(s, ""), parent.SubagentsNextCursor, sessionReadableParentTitle(parent), parent.Session.User, ""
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
			if err != nil {
				s.Error = settings.ControlUserError(err)
			}
			updatePaneItem(s, matchParent, func(target *Item) {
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
				target.Subagents = AppendDistinct(target.Subagents, mapRawSubagents(parent.Dataset, parentTitle, resp.Items), Item.Key)
				target.SubagentTotalCount = max(target.SubagentTotalCount, len(target.Subagents))
				target.Subagents, _ = EnforceSlidingWindowDir(target.Subagents, true)
				target.SubagentsHasMore, target.SubagentsNextCursor = resp.HasMore, resp.NextCursor
			})
			if err != nil && readingUnavailable(err) {
				a.handleReadingFailure(parent, err)
			}
		})
	}()
}

func sessionTabMeta(s *pane, item Item, p *SessionHistoryPage) (name, scrollKey string, more bool) {
	if s.SessionTools {
		return "工具轨迹", item.Key() + "/tools", p.TraceMore
	}
	return "问答", item.Key(), p.QAMore
}

func (a *App) loadMoreSession(s *pane) {
	if p := s.SourcePage; p != nil && !s.Reading {
		if s.SessionTools && p.TraceMore {
			a.readSessionBatch(s, 0, len(p.Traces), true)
		} else if !s.SessionTools && p.QAMore {
			a.readSessionBatch(s, len(p.QAs), 0, true)
		}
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
	name, key, more := sessionTabMeta(s, item, p)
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

func sourceEntryIDSet(origin Item) map[string]bool {
	out := map[string]bool{}
	for _, id := range origin.SourceEntryIDs {
		if id = strings.TrimSpace(id); id != "" {
			out[id] = true
		}
	}
	if origin.Document != nil && origin.Document.Metadata != nil {
		switch raw := origin.Document.Metadata["source_entry_ids"].(type) {
		case []string:
			for _, id := range raw {
				if id = strings.TrimSpace(id); id != "" {
					out[id] = true
				}
			}
		case []any:
			for _, v := range raw {
				if id, ok := v.(string); ok {
					if id = strings.TrimSpace(id); id != "" {
						out[id] = true
					}
				}
			}
		}
	}
	return out
}

func qaMatchesEntrySet(set map[string]bool, q QA) bool {
	if len(set) == 0 {
		return false
	}
	if eid := strings.TrimSpace(q.EntryID); eid != "" && set[eid] {
		return true
	}
	if aid := strings.TrimSpace(q.ArchiveID); aid != "" && set[aid] {
		return true
	}
	return q.ID != "" && set[strings.TrimSpace(q.ID)]
}

func (a *App) sourceContext(c *ui.Context, s *pane) {
	origin := s.History[len(s.History)-1]
	summary := orDefault(kitui.StripInlineBackticks(knowledgePreview(overviewReadingTitle(origin))), projectDisplayTitle(origin))
	entrySet := sourceEntryIDSet(origin)
	matchedAnchor := false
	if len(entrySet) > 0 && s.Selected != nil && s.Selected.Detail != nil {
		for _, q := range s.Selected.Detail.QAs {
			if qaMatchesEntrySet(entrySet, q) {
				matchedAnchor = true
				break
			}
		}
	}
	ui.Column(c).FillWidth().Padding(sp3).Gap(8).Radius(radius).Background(tok.AccentSofter).Border(1, tok.AccentSoft).Children(func() {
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
		switch {
		case matchedAnchor:
			homeText(c, "已定位到提炼所依据的来源问答。", homeMeta)
		case len(entrySet) > 0 && s.SourcePage != nil && s.SourcePage.QAMore:
			homeText(c, fmt.Sprintf("已记录 %d 条来源问答位置，可加载更多问答查看。", len(entrySet)), homeMeta)
		case len(entrySet) > 0:
			homeText(c, "已记录来源问答位置，当前会话中未找到对应问答。", homeMeta)
		default:
			homeText(c, "会话级出处 · 未提供具体问答或工具轨迹的位置。", homeMeta)
		}
	})
}

func sessionRecallSummary(recalls []api.SessionRecallHit) string {
	total, adopted := len(recalls), 0
	for _, h := range recalls {
		if h.AdoptionStatus == "read" || h.AdoptionStatus == "edit" {
			adopted++
		}
	}
	if adopted > 0 {
		return fmt.Sprintf("召回 %d 条 · %d 条被用到", total, adopted)
	}
	return fmt.Sprintf("召回 %d 条", total)
}

func sessionRecallHitTitle(h api.SessionRecallHit) string {
	if h.HitKind == "raw_qa" {
		return "历史问答片段"
	}
	if h.LifecycleState == "deleted" {
		return "已删除记忆"
	}
	if t := strings.TrimSpace(h.Title); t != "" {
		return t
	}
	return "未命名记忆"
}

func sessionRecallAdoptionLabel(h api.SessionRecallHit) (string, ui.Color) {
	switch h.AdoptionStatus {
	case "edit":
		return "✓ 改过它提到的文件", tok.OK
	case "read":
		return "✓ 读过它提到的文件", tok.Accent
	}
	if h.HitKind == "raw_qa" {
		return "历史问答", tok.Text4
	}
	if h.LifecycleState == "deleted" {
		return "已删除", tok.Text3
	}
	return "未用到", tok.Text3
}

func (a *App) openSessionRecallHit(s *pane, hit api.SessionRecallHit) {
	if hit.LifecycleState == "deleted" || hit.DatasetID == "" || hit.DocumentID == "" {
		return
	}
	if hit.HitKind == "raw_qa" && strings.TrimSpace(hit.SessionID) == "" {
		return
	}
	origin := a.captureSessionRecallOrigin(s)
	if hit.HitKind == "raw_qa" {
		a.openRecalledQA(RecallEvent{Hits: []api.ActivityRecallHit{{
			Dataset:   hit.DatasetID,
			Document:  hit.DocumentID,
			Kind:      "qa",
			SessionID: hit.SessionID,
			EntryID:   hit.EntryID,
			MessageID: hit.MessageID,
			UserID:    hit.UserID,
			AgentID:   hit.AgentID,
			ArchiveID: hit.ArchiveID,
		}}}, hit.DatasetID)
		if target := a.state(); a.page == "知识" && a.kind == "原始记录" {
			a.searchOrigin, a.searchPane, a.searchAnchor = origin, target, nil
		}
		return
	}
	title := sessionRecallHitTitle(hit)
	if hit.LifecycleState == "superseded" {
		for idx, p := range a.Config.Projects {
			if api.SameDataset(p.Dataset, hit.DatasetID) {
				a.navigateKind("知识", idx, "遗忘盒子")
				target := a.state()
				it := Item{ID: hit.DocumentID, Dataset: hit.DatasetID, Kind: "遗忘盒子", Title: title}
				if !containsReadingItem(target.Items, it.Key()) {
					target.Items = append([]Item{it}, target.Items...)
				}
				a.searchOrigin, a.searchPane, a.searchAnchor = origin, target, &it
				a.selectForgottenMemory(target, it)
				return
			}
		}
		return
	}
	_ = a.openReadingResult(Item{
		ID:       hit.DocumentID,
		Dataset:  hit.DatasetID,
		Kind:     "知识",
		Title:    title,
		Document: &Document{ID: hit.DocumentID, Dataset: hit.DatasetID, Name: title},
	}, origin)
}

func isSensitiveReadPath(cleaned string) bool {
	lower := strings.ToLower(cleaned)
	name := path.Base(lower)
	switch name {
	case "credentials", ".secret", ".secrets", "secret", "secrets", ".env", ".env.local", ".env.production", ".env.development":
		return true
	}
	if strings.HasPrefix(name, ".env.") {
		return true
	}
	ext := path.Ext(name)
	switch ext {
	case ".secret", ".secrets", ".pem", ".key", ".p12", ".pfx", ".jks":
		return true
	}
	if strings.Contains(name, "secret") {
		switch ext {
		case ".json", ".yaml", ".yml", ".toml", ".ini", ".conf", ".cfg", ".env", ".txt", ".properties":
			return true
		}
	}
	return false
}

// isProjectDocReadPath mirrors core/gateway/doc_reads.go:isProjectDocPath 1:1.
func isProjectDocReadPath(rel string) bool {
	cleaned := strings.TrimPrefix(strings.TrimSpace(strings.ReplaceAll(rel, "\\", "/")), "./")
	if cleaned == "" || strings.HasPrefix(cleaned, "/") || strings.Contains(cleaned, "..") || isSensitiveReadPath(cleaned) {
		return false
	}
	lower := strings.ToLower(cleaned)
	if lower == ".git" || strings.HasPrefix(lower, ".git/") || strings.Contains(lower, "/.git/") {
		return false
	}
	if strings.HasSuffix(lower, ".md") || strings.HasSuffix(lower, ".mdx") || strings.HasSuffix(lower, ".mdc") {
		return true
	}
	switch strings.ToLower(path.Base(lower)) {
	case "agents.md", "claude.md", "context.md", "skill.md", ".cursorrules":
		return true
	}
	return false
}

func aggregateSessionReadPaths(qas []QA) (direct []string, subagentOnly []string) {
	directSeen := map[string]struct{}{}
	subSeen := map[string]struct{}{}
	for _, q := range qas {
		for _, p := range q.ReadPaths {
			trimmed := strings.TrimSpace(p)
			if !isProjectDocReadPath(trimmed) {
				continue
			}
			key := strings.ToLower(trimmed)
			if _, ok := directSeen[key]; !ok {
				directSeen[key] = struct{}{}
				direct = append(direct, trimmed)
			}
		}
	}
	for _, q := range qas {
		for _, p := range q.SubagentReadPaths {
			trimmed := strings.TrimSpace(p)
			if !isProjectDocReadPath(trimmed) {
				continue
			}
			key := strings.ToLower(trimmed)
			if _, ok := directSeen[key]; ok {
				continue
			}
			if _, ok := subSeen[key]; !ok {
				subSeen[key] = struct{}{}
				subagentOnly = append(subagentOnly, trimmed)
			}
		}
	}
	return direct, subagentOnly
}

func (a *App) renderSessionFileRow(c *ui.Context, key, dataset, filePath, highlightPath string) {
	pathCopy := filePath
	isDoc := isProjectDocReadPath(pathCopy)
	name, dir := docIdentityNameAndDir(pathCopy)
	highlighted := highlightPath != "" && strings.EqualFold(strings.TrimSpace(pathCopy), strings.TrimSpace(highlightPath))
	tip := "复制路径"
	if isDoc {
		tip = "在「文档读取」中查看"
	}
	btn := ui.ButtonBase(c.Key(key)).Role(ui.RoleButton).Label(pathCopy).Tooltip(tip).
		Cursor(ui.CursorPointer).FillWidth().Padding(sp1, sp2).Gap(sp2).Radius(radiusSmall).AlignItems(ui.Center).Justify(ui.Start).BorderWidth(0)
	if highlighted {
		btn.Background(tok.AccentSofter)
	} else {
		btn.Background(kitui.HoverColor(btn, "file-row-bg-"+key, ui.Transparent, tok.Hover))
	}
	btn.Children(func() {
		nameColor := tok.Text1
		nameWeight := 400
		if highlighted {
			nameColor = tok.Accent
			nameWeight = 500
		}
		ui.Text(c, name).Font(fontMono).FontSize(fsCaption).FontWeight(nameWeight).TextColor(nameColor).SingleLine().Shrink(0)
		if dir != "" {
			dirColor := tok.Text3
			if highlighted {
				dirColor = tok.Accent
			}
			ui.Text(c, dir).Font(fontMono).FontSize(fsCaption).FontWeight(400).TextColor(dirColor).SingleLine().Grow(1).MinWidth(0)
		} else {
			ui.Spacer(c)
		}
		if isDoc {
			chevColor := tok.Text3
			if btn.Hovered() || highlighted {
				chevColor = tok.Accent
			}
			ui.Icon(c, kitui.IconChev).FontSize(11).TextColor(chevColor).Shrink(0)
		}
	}).OnClick(func() {
		if isDoc {
			a.openDocReadsForPath(dataset, pathCopy)
			return
		}
		c.WriteClipboard(pathCopy)
		a.copyFeedback("路径")
	})
}

func (a *App) renderSessionRecallsStrip(c *ui.Context, s *pane, item Item, page *SessionHistoryPage) {
	recalls := page.SessionRecalls
	directPaths, subagentOnlyPaths := aggregateSessionReadPaths(page.QAs)
	totalFiles := len(directPaths) + len(subagentOnlyPaths)

	ui.Column(c.Key("session-summary-strip-"+item.Key())).FillWidth().Margin(sp2, 0, sp2, 0).BorderWidth(1, 0, 1, 0).BorderColor(tok.Border).Children(func() {
		// Row 1: Recall summary
		if len(recalls) == 0 {
			ui.Row(c.Key("session-recalls-empty-"+item.Key())).FillWidth().Height(36).Padding(0, sp2).Gap(sp2).AlignItems(ui.Center).Children(func() {
				if !page.SessionRecallsRecorded {
					ui.Icon(c, kitui.IconRecall).FontSize(13).TextColor(tok.Text4).Shrink(0)
					ui.Text(c, "召回记忆").Font(fontUI).FontSize(fsFootnote).FontWeight(400).TextColor(tok.Text4).SingleLine().Shrink(0)
					ui.Spacer(c)
					ui.Text(c, "该会话早于召回记录功能，未记录").Font(fontUI).FontSize(fsCaption).FontWeight(400).TextColor(tok.Text4).SingleLine().Shrink(0)
				} else {
					ui.Icon(c, kitui.IconRecall).FontSize(13).TextColor(tok.Text3).Shrink(0)
					ui.Text(c, "本场没有召回记忆").Font(fontUI).FontSize(fsFootnote).FontWeight(400).TextColor(tok.Text3).SingleLine().Grow(1).MinWidth(0)
				}
			})
		} else {
			toggleKey := "__session_recalls__/" + item.Key()
			expanded := s.Tools != nil && s.Tools[toggleKey]
			summary := sessionRecallSummary(recalls)
			head := ui.ButtonBase(c.Key("session-recalls-toggle-"+item.Key())).Role(ui.RoleButton).Label(summary).
				Cursor(ui.CursorPointer).FillWidth().Height(36).Padding(0, sp2).Gap(sp2).AlignItems(ui.Center).Justify(ui.Start).BorderWidth(0)
			head.Background(kitui.HoverColor(head, "session-recalls-head-"+item.Key(), ui.Transparent, tok.Hover))
			head.Children(func() {
				ico := kitui.IconChev
				if expanded {
					ico = kitui.IconDown
				}
				ui.Icon(c, ico).FontSize(11).TextColor(tok.Text3).Shrink(0)
				ui.Icon(c, kitui.IconRecall).FontSize(13).TextColor(tok.Text2).Shrink(0)
				ui.Text(c, summary).Font(fontUI).FontSize(fsFootnote).FontWeight(500).TextColor(tok.Text2).FontFeatures("tnum").SingleLine().Grow(1).MinWidth(0)
				ui.Icon(c, kitui.IconInfo).FontSize(13).TextColor(tok.Text3).Shrink(0).
					Tooltip("「被用到」表示本场会话中 Agent 读取或修改过该记忆提到的代码或文档路径。")
			}).OnClick(func() {
				if s.Tools == nil {
					s.Tools = map[string]bool{}
				}
				s.Tools[toggleKey] = !s.Tools[toggleKey]
			})
			if expanded {
				ui.Column(c).FillWidth().Padding(0, sp1, sp2, sp4).Gap(2).Children(func() {
					for _, hit := range recalls {
						h := hit
						title := sessionRecallHitTitle(h)
						adoptLabel, adoptColor := sessionRecallAdoptionLabel(h)
						rowKey := "session-recall-row-" + item.Key() + "-" + h.DatasetID + "-" + h.DocumentID
						disabled := h.LifecycleState == "deleted" || (h.HitKind == "raw_qa" && strings.TrimSpace(h.SessionID) == "")
						btn := ui.ButtonBase(c.Key(rowKey)).Role(ui.RoleButton).Label(title).
							Cursor(ui.CursorPointer).FillWidth().Padding(sp1, sp2).Gap(sp2).Radius(radiusSmall).AlignItems(ui.Center).Justify(ui.Start).BorderWidth(0)
						if disabled {
							btn.Disabled(true).Background(ui.Transparent)
						} else {
							btn.Background(kitui.HoverColor(btn, "session-recall-bg-"+rowKey, ui.Transparent, tok.Hover))
						}
						btn.Children(func() {
							titleColor := tok.Text1
							if disabled || h.LifecycleState == "superseded" {
								titleColor = tok.Text3
							}
							ui.Text(c, title).Font(fontUI).FontSize(fsFootnote).FontWeight(400).TextColor(titleColor).SingleLine().Grow(1).MinWidth(0)
							if h.LifecycleState == "superseded" {
								ui.Text(c, "已入遗忘盒子").Font(fontUI).FontSize(fsCaption).FontWeight(500).TextColor(tok.Text3).SingleLine().Shrink(0)
							}
							if adoptLabel != "" {
								ui.Text(c, adoptLabel).Font(fontUI).FontSize(fsCaption).FontWeight(500).TextColor(adoptColor).SingleLine().Shrink(0)
							}
						}).OnClick(func() { a.openSessionRecallHit(s, h) })
					}
				})
			}
		}

		// Row 2: Document reads summary (hairline separated)
		ui.Column(c.Key("session-reads-wrap-"+item.Key())).FillWidth().BorderWidth(1, 0, 0, 0).BorderColor(tok.Border).Children(func() {
			if totalFiles == 0 {
				ui.Row(c.Key("session-reads-empty-"+item.Key())).FillWidth().Height(36).Padding(0, sp2).Gap(sp2).AlignItems(ui.Center).Children(func() {
					ui.Icon(c, kitui.IconDoc).FontSize(13).TextColor(tok.Text3).Shrink(0)
					ui.Text(c, "没有读取项目文档").Font(fontUI).FontSize(fsFootnote).FontWeight(400).TextColor(tok.Text3).SingleLine().Grow(1).MinWidth(0)
				})
				return
			}
			readsKey := "__session_reads__/" + item.Key()
			expanded := s.Tools != nil && s.Tools[readsKey]
			summary := fmt.Sprintf("读取 %d 个文件", totalFiles)
			if len(subagentOnlyPaths) > 0 {
				summary += fmt.Sprintf(" · 含子会话 %d 个", len(subagentOnlyPaths))
			}
			head := ui.ButtonBase(c.Key("session-reads-toggle-"+item.Key())).Role(ui.RoleButton).Label(summary).
				Cursor(ui.CursorPointer).FillWidth().Height(36).Padding(0, sp2).Gap(sp2).AlignItems(ui.Center).Justify(ui.Start).BorderWidth(0)
			head.Background(kitui.HoverColor(head, "session-reads-head-"+item.Key(), ui.Transparent, tok.Hover))
			head.Children(func() {
				ico := kitui.IconChev
				if expanded {
					ico = kitui.IconDown
				}
				ui.Icon(c, ico).FontSize(11).TextColor(tok.Text3).Shrink(0)
				ui.Icon(c, kitui.IconDoc).FontSize(13).TextColor(tok.Text2).Shrink(0)
				ui.Text(c, summary).Font(fontUI).FontSize(fsFootnote).FontWeight(500).TextColor(tok.Text2).FontFeatures("tnum").SingleLine().Grow(1).MinWidth(0)
			}).OnClick(func() {
				if s.Tools == nil {
					s.Tools = map[string]bool{}
				}
				s.Tools[readsKey] = !s.Tools[readsKey]
			})
			if expanded {
				ui.Column(c).FillWidth().Padding(0, sp1, sp2, sp4).Gap(2).Children(func() {
					for _, p := range directPaths {
						a.renderSessionFileRow(c, "session-read-d-"+item.Key()+"-"+p, item.Dataset, p, s.HighlightReadPath)
					}
					if len(subagentOnlyPaths) > 0 {
						ui.Text(c, "子会话读取").Font(fontUI).FontSize(fsCaption).FontWeight(500).TextColor(tok.Text3).Padding(sp1, sp2, 0, sp2).SingleLine()
						for _, p := range subagentOnlyPaths {
							a.renderSessionFileRow(c, "session-read-s-"+item.Key()+"-"+p, item.Dataset, p, s.HighlightReadPath)
						}
					}
				})
			}
		})
	})
}

func (a *App) sessionHistoryControls(c *ui.Context, s *pane, item Item) bool {
	page := sessionHistoryFor(s, item)
	if page == nil {
		return false
	}
	a.renderSessionRecallsStrip(c, s, item, page)
	subTotal, hasSubs := max(item.SubagentTotalCount, len(item.Subagents)), len(item.Subagents) > 0
	if !hasSubs {
		s.SessionSubagents = false
	}
	selected, labels, statusText := 0, []string{"问答", "工具轨迹"}, fmt.Sprintf("问答 · 已加载 %d / %d", len(page.QAs), page.Count)
	if hasSubs {
		labels = append(labels, fmt.Sprintf("子会话 (%d)", subTotal))
	}
	if hasSubs && s.SessionSubagents {
		selected, statusText = 2, fmt.Sprintf("共 %d 个关联子会话", subTotal)
	} else if s.SessionTools {
		selected, statusText = 1, fmt.Sprintf("工具轨迹 · 已加载 %d / %d", len(page.Traces), page.ToolCount)
	}
	ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(sp3).Margin(sp1, 0, sp1, 0).Children(func() {
		kitui.Segmented(c, &tok.Tokens, "session-content-type", "会话内容类型", &selected, labels, func() {
			s.SessionTools, s.SessionSubagents, s.SessionLoadMaxY = selected == 1, hasSubs && selected == 2, 0
		})
		homeText(c, statusText, homeMeta).FontFeatures("tnum")
		ui.Spacer(c)
		if !s.SessionSubagents {
			if name, key, more := sessionTabMeta(s, item, page); more {
				a.renderSessionLoadMoreAction(c, s, name, projectDetailScroll(s, key), true)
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
	if _, _, more := sessionTabMeta(s, item, p); more && scroll.MaxY > 0 && scroll.MaxY > s.SessionLoadMaxY && scroll.Y >= scroll.MaxY-120 {
		s.SessionLoadMaxY = scroll.MaxY
		a.loadMoreSession(s)
	}
}
