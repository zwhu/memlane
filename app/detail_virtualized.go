package app

import (
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/egoist/mygo/ui/markdown"
	"github.com/zwhu/memlane/app/api"
	kitui "github.com/zwhu/memlane/kit/ui"
)

type detailContentKey = kitui.ContentKey
type detailChunkCache = kitui.ChunkCache

func newDetailChunkCache() *detailChunkCache         { return kitui.NewChunkCache() }
func markdownContentKey(src string) detailContentKey { return kitui.MarkdownContentKey(src) }
func shouldVirtualizeMarkdown(src string) bool       { return kitui.ShouldVirtualizeMarkdown(src) }
func splitMarkdownChunks(src string) []string        { return kitui.SplitMarkdownChunks(src) }
func projectDetailScroll(s *pane, key string) *ui.ScrollState {
	return kitui.ScrollStateFor(&s.DetailScroll, key)
}

type detailRowKind uint8

const (
	detailRowHeader detailRowKind = iota
	detailRowLoadingSkeleton
	detailRowMissingHistory
	detailRowDocChunk
	detailRowUnrecognized
	detailRowTail
	detailRowSessionCoverage
	detailRowSessionEmpty
	detailRowQAPrompt
	detailRowQAAnswer
	detailRowQAReadPaths
	detailRowTraceHeader
	detailRowTraceBody
	detailRowSubagentIntro
	detailRowSubagentCard
	detailRowRecallHit
	detailRowDocReadGroup
	detailRowDocReadFile
	detailRowSessionFooter
)

type detailRow struct {
	kind                                                                  detailRowKind
	key, text, roleLabel, toolKey, messageID                              string
	manualExtractState, filePath                                          string
	headerFn                                                              func(*ui.Context)
	trace                                                                 Trace
	child                                                                 Item
	recallHit                                                             api.SessionRecallHit
	qaReadPaths, qaPostErrorPaths, qaSubagentPaths                        []string
	qaTruncated                                                           int
	expanded, first, last, truncated, hasBanner                           bool
	showLoadFull, codeSplit, recalled, sourceAnchor, highlightRead, empty bool
}

func headerHasBanner(s *pane, i Item) bool {
	return sourceSession(s) || (i.Session != nil && i.Session.IsSubagent)
}

func prependHeaderRow(key string, hasBanner bool, fn func(*ui.Context), rows []detailRow) []detailRow {
	out := make([]detailRow, 0, len(rows)+1)
	out = append(out, detailRow{kind: detailRowHeader, key: "header:" + key, hasBanner: hasBanner, headerFn: fn})
	return append(out, rows...)
}

func hasDetailTail(i Item) bool {
	return len(knowledgeBasisFields(i)) > 1 || (i.Kind == "知识" && i.RecallStats != nil && i.RecallStats.DetailLoaded) || i.Source != "" || i.SourceDocument != "" || lessonWithoutSource(i)
}

// lessonWithoutSource marks a distilled session lesson whose originating
// conversation is unknown. Direct saves and common memories never come from a
// conversation, so they get no provenance block (and no "未提供出处" note).
func lessonWithoutSource(i Item) bool {
	return i.Kind == "知识" && i.Document != nil && slices.Contains(nodeSets(*i.Document), "session_learnings")
}

func buildDocumentDetailRows(a *App, i Item, pres Presentation) []detailRow {
	chunks := kitui.ResolveMarkdownChunks(pres.VisibleBody, kitui.VirtualizedMarkdownOptions{
		Cache: a.detailChunks, Dataset: i.Dataset, ID: i.ID, Slot: "doc",
	})
	rows, keyPrefix := make([]detailRow, 0, len(chunks)+2), i.Key()
	for idx, ch := range chunks {
		rows = append(rows, detailRow{
			kind: detailRowDocChunk, key: fmt.Sprintf("doc:%s:%d", keyPrefix, idx), text: ch,
			first: idx == 0, last: idx == len(chunks)-1,
			codeSplit: idx+1 < len(chunks) && kitui.IsFenceSplitBoundary(ch, chunks[idx+1]),
		})
	}
	if pres.Unrecognized {
		rows = append(rows, detailRow{kind: detailRowUnrecognized, key: "unrecognized:" + keyPrefix})
	}
	if hasDetailTail(i) {
		rows = append(rows, detailRow{kind: detailRowTail, key: "tail:" + keyPrefix})
	}
	return rows
}

func appendTraceRows(rows []detailRow, a *App, s *pane, i Item, traces []Trace, uniqueKey func(string) string) []detailRow {
	for _, t := range traces {
		toolID := t.ID
		if t.ArchiveID != "" {
			toolID = t.ArchiveID
		}
		toolKey := i.Key() + "/" + toolID
		expanded := s.Tools != nil && s.Tools[toolKey]
		headKey := uniqueKey("th:" + t.ID)
		rows = append(rows, detailRow{kind: detailRowTraceHeader, key: headKey, toolKey: toolKey, trace: t, expanded: expanded})
		if expanded {
			rows = a.appendTraceBodyRows(rows, i, headKey, t)
		}
	}
	return rows
}

const sessionLoadingSkeletonDelay = 120 * time.Millisecond

func normalizeSessionReadRelPath(raw string) string {
	return strings.TrimPrefix(strings.TrimSpace(strings.ReplaceAll(raw, "\\", "/")), "./")
}

func sameNormalizedDocReadPath(a, b string) bool {
	na, nb := normalizeSessionReadRelPath(a), normalizeSessionReadRelPath(b)
	return na != "" && nb != "" && strings.EqualFold(na, nb)
}

func sessionLoadingSkeletonDue(c *ui.Context, s *pane) bool {
	if s == nil || !s.Reading {
		return false
	}
	if !s.SessionReadDelayArmed && s.SessionReadStartedAt.IsZero() {
		return true
	}
	if c == nil {
		return !s.SessionReadStartedAt.IsZero() && time.Since(s.SessionReadStartedAt) >= sessionLoadingSkeletonDelay
	}
	now := c.Now()
	if s.SessionReadStartedAt.IsZero() || s.SessionReadStartedAt.After(now) {
		s.SessionReadStartedAt = now
		c.After(sessionLoadingSkeletonDelay)
		return false
	}
	elapsed := now.Sub(s.SessionReadStartedAt)
	if elapsed >= sessionLoadingSkeletonDelay {
		return true
	}
	c.After(sessionLoadingSkeletonDelay - elapsed)
	return false
}

func buildSessionDetailRows(a *App, s *pane, i Item, paged bool) []detailRow {
	return buildSessionDetailRowsAt(nil, a, s, i, paged)
}

func buildSessionDetailRowsAt(c *ui.Context, a *App, s *pane, i Item, paged bool) []detailRow {
	if i.Detail == nil {
		if sessionLoadingSkeletonDue(c, s) {
			return []detailRow{{kind: detailRowLoadingSkeleton, key: "skeleton:" + i.Key()}}
		}
		return nil
	}
	seen := map[string]int{}
	uniqueKey := func(base string) string {
		n := seen[base]
		seen[base] = n + 1
		if n == 0 {
			return base
		}
		return fmt.Sprintf("%s#%d", base, n)
	}
	appendTail := func(rows []detailRow) []detailRow {
		if hasDetailTail(i) {
			rows = append(rows, detailRow{kind: detailRowTail, key: "tail:" + i.Key()})
		}
		return rows
	}
	tab := activeSessionTab(s, i)
	page := sessionHistoryFor(s, i)
	highlightPath := ""
	if s != nil {
		highlightPath = s.HighlightReadPath
	}
	if paged && tab == sessionTabSubagents && len(i.Subagents) > 0 {
		rows := make([]detailRow, 0, len(i.Subagents)+2)
		rows = append(rows, detailRow{kind: detailRowSubagentIntro, key: "sub-intro:" + i.Key()})
		for _, child := range i.Subagents {
			rows = append(rows, detailRow{kind: detailRowSubagentCard, key: uniqueKey("sub:" + child.Key()), child: child})
		}
		return appendTail(rows)
	}
	if paged && tab == sessionTabRecalls && page != nil {
		recalls := page.SessionRecalls
		rows := make([]detailRow, 0, max(1, len(recalls))+1)
		switch {
		case !page.SessionRecallsRecorded && len(recalls) == 0:
			rows = append(rows, detailRow{kind: detailRowSessionEmpty, key: "empty-recalls-unrecorded:" + i.Key(), text: "该会话早于召回记录功能，未记录"})
		case len(recalls) == 0:
			rows = append(rows, detailRow{kind: detailRowSessionEmpty, key: "empty-recalls:" + i.Key(), text: "本场没有召回记忆"})
		default:
			for idx, hit := range recalls {
				rows = append(rows, detailRow{
					kind:      detailRowRecallHit,
					key:       uniqueKey(fmt.Sprintf("recall:%s:%s:%d", hit.DatasetID, hit.DocumentID, idx)),
					recallHit: hit,
				})
			}
		}
		return appendTail(rows)
	}
	if paged && tab == sessionTabDocReads && page != nil {
		directPaths, subagentOnlyPaths := aggregateSessionReadPaths(page.QAs)
		rows := make([]detailRow, 0, max(1, len(directPaths)+len(subagentOnlyPaths)+2))
		if len(directPaths) == 0 && len(subagentOnlyPaths) == 0 {
			rows = append(rows, detailRow{kind: detailRowSessionEmpty, key: "empty-doc-reads:" + i.Key(), text: "没有读取项目文档"})
		} else {
			for _, p := range directPaths {
				rows = append(rows, detailRow{
					kind:          detailRowDocReadFile,
					key:           uniqueKey("doc-read-d:" + p),
					filePath:      p,
					highlightRead: sameNormalizedDocReadPath(p, highlightPath),
				})
			}
			if len(subagentOnlyPaths) > 0 {
				rows = append(rows, detailRow{kind: detailRowDocReadGroup, key: "doc-read-sub-group:" + i.Key(), text: "子会话读取", first: len(directPaths) == 0})
				for _, p := range subagentOnlyPaths {
					rows = append(rows, detailRow{
						kind:          detailRowDocReadFile,
						key:           uniqueKey("doc-read-s:" + p),
						filePath:      p,
						highlightRead: sameNormalizedDocReadPath(p, highlightPath),
					})
				}
			}
		}
		return appendTail(rows)
	}
	if paged && tab == sessionTabTools {
		rows := make([]detailRow, 0, len(i.Detail.Traces)+3)
		if i.Detail.ToolCount == 0 && len(i.Detail.Traces) == 0 {
			rows = append(rows, detailRow{kind: detailRowSessionEmpty, key: "empty-tools:" + i.Key(), text: "此会话尚无已保存的工具轨迹。"})
		} else {
			rows = appendTraceRows(rows, a, s, i, i.Detail.Traces, uniqueKey)
		}
		return appendTail(append(rows, detailRow{kind: detailRowSessionFooter, key: "footer-tools:" + i.Key()}))
	}

	rows := make([]detailRow, 0, len(i.Detail.QAs)*2+4)
	if !paged {
		rows = append(rows, detailRow{
			kind: detailRowSessionCoverage, key: "coverage:" + i.Key(),
			showLoadFull: len(i.Detail.QAs) < i.Detail.Count || len(i.Detail.Traces) < i.Detail.ToolCount,
		})
	}
	if len(i.Detail.QAs) == 0 {
		msg := "此会话尚无已保存的问答；下方仅为已保存的工具轨迹。"
		if paged {
			msg = "此会话尚无已保存的问答，可切换到工具轨迹查看。"
		}
		rows = append(rows, detailRow{kind: detailRowSessionEmpty, key: "empty-qas:" + i.Key(), text: msg})
	}
	promptRole := "用户"
	if i.Session != nil && i.Session.IsSubagent && subagentRoleLabel(i.Session) != "btw" {
		promptRole = "上游消息"
	}
	recall := s.RawRecall
	showRecall := sessionMatchesRawRecall(recall, &i)
	var sourceEntries map[string]bool
	if sourceSession(s) && len(s.History) > 0 {
		sourceEntries = sourceEntryIDSet(s.History[len(s.History)-1])
	}
	splitQA := func(slot, text string) []string {
		return kitui.ResolveMarkdownChunks(text, kitui.VirtualizedMarkdownOptions{
			Cache: a.detailChunks, Dataset: i.Dataset, ID: i.ID, Slot: slot,
		})
	}
	qaReadsTarget := func(q QA) bool {
		if normalizeSessionReadRelPath(highlightPath) == "" {
			return false
		}
		for _, rp := range q.ReadPaths {
			if sameNormalizedDocReadPath(rp, highlightPath) {
				return true
			}
		}
		for _, rp := range q.SubagentReadPaths {
			if sameNormalizedDocReadPath(rp, highlightPath) {
				return true
			}
		}
		return false
	}
	for _, q := range i.Detail.QAs {
		qBase, aBase := uniqueKey("q:"+q.ID), uniqueKey("a:"+q.ID)
		role := promptRole
		if label := codexAuxiliaryLabel(q.AuxiliaryKind); label != "" && (i.Session == nil || i.Session.AuxiliaryKind == "") {
			role = label
		}
		hlRead := qaReadsTarget(q)
		qChunks := splitQA(qBase, q.Question)
		for idx, ch := range qChunks {
			rows = append(rows, detailRow{
				kind: detailRowQAPrompt, key: fmt.Sprintf("%s:%d", qBase, idx), text: ch, roleLabel: role,
				first: idx == 0, last: idx == len(qChunks)-1, truncated: q.QuestionTruncated,
				messageID: q.ArchiveID, recalled: showRecall && qaMatchesRawRecall(recall, q),
				sourceAnchor: qaMatchesEntrySet(sourceEntries, q), highlightRead: hlRead,
			})
		}
		aChunks := splitQA(aBase, q.Answer)
		for idx, ch := range aChunks {
			rows = append(rows, detailRow{
				kind: detailRowQAAnswer, key: fmt.Sprintf("%s:%d", aBase, idx), text: ch,
				first: idx == 0, last: idx == len(aChunks)-1, truncated: q.AnswerTruncated,
				messageID: q.ArchiveID, manualExtractState: q.ManualExtractState,
			})
		}
		if len(q.ReadPaths) > 0 || len(q.SubagentReadPaths) > 0 {
			rpKey := i.Key() + "/rp/" + qBase
			rpExpanded := s.Tools != nil && s.Tools[rpKey]
			rows = append(rows, detailRow{
				kind:             detailRowQAReadPaths,
				key:              fmt.Sprintf("rp:%s:%t:%d:%d", qBase, rpExpanded, len(q.ReadPaths), len(q.SubagentReadPaths)),
				toolKey:          rpKey,
				expanded:         rpExpanded,
				qaReadPaths:      q.ReadPaths,
				qaPostErrorPaths: q.PostErrorReadPaths,
				qaSubagentPaths:  q.SubagentReadPaths,
				qaTruncated:      q.ReadPathsTruncated,
			})
		}
	}
	if paged {
		rows = append(rows, detailRow{kind: detailRowSessionFooter, key: "footer-qa:" + i.Key()})
	} else {
		rows = appendTraceRows(rows, a, s, i, i.Detail.Traces, uniqueKey)
	}
	return appendTail(rows)
}

func (a *App) renderDetailRowList(c *ui.Context, s *pane, i Item, scrollKey string, scroll *ui.ScrollState, rows []detailRow) {
	a.renderDetailRowListAligned(c, s, i, scrollKey, scroll, rows, false)
}

func (a *App) renderDetailRowListAligned(c *ui.Context, s *pane, i Item, scrollKey string, scroll *ui.ScrollState, rows []detailRow, centerRows bool) {
	listState := kitui.ListStateFor(&s.DetailLists, scrollKey)
	if recall := s.RawRecall; sessionMatchesRawRecall(recall, &i) && recall.RevealMessage {
		for idx, row := range rows {
			if row.recalled {
				listState.ScrollTo(idx, ui.Center)
				recall.RevealMessage = false
				break
			}
		}
		if !s.Reading && (s.SourcePage == nil || !s.SourcePage.QAMore || recall.AutoAdvancePages >= maxRawRecallAutoAdvancePages) {
			recall.RevealMessage = false
		}
	}
	if s.RevealItem == "__source_anchor__" {
		for idx, row := range rows {
			if row.sourceAnchor {
				listState.ScrollTo(idx, ui.Start)
				break
			}
		}
		if !s.Reading {
			s.RevealItem = ""
		}
	}
	if s.RevealItem == "__highlight_read__" {
		for idx, row := range rows {
			if row.highlightRead {
				listState.ScrollTo(idx, ui.Center)
				break
			}
		}
		if !s.Reading {
			s.RevealItem = ""
		}
	}
	mdOpts := a.v4MarkdownOptions(fsReading)
	hasHeader := len(rows) > 0 && rows[0].kind == detailRowHeader
	fadeRun := a.motionRuns.docBodyFade
	kitui.VirtualizedList(c, "detail-list-"+scrollKey, listState, scroll, len(rows),
		func(n int) any { return rows[n].key },
		func(row ui.ListRow) {
			if hasHeader && fadeRun > 0 && row.Index > 0 && row.Index <= 8 {
				fadeEl := ui.Column(row.Context.Key(fmt.Sprintf("vrow-fade-%d", fadeRun))).FillWidth()
				a.poseEnter.ContentFade(row.Context, fadeEl, fmt.Sprintf("vrow:%s:%d", scrollKey, row.Index), fadeRun)
				fadeEl.Children(func() {
					a.renderDetailRowAligned(row.Context, s, i, rows[row.Index], mdOpts, centerRows)
				})
				return
			}
			a.renderDetailRowAligned(row.Context, s, i, rows[row.Index], mdOpts, centerRows)
		})
}

func (a *App) renderReadOnlySessionHeader(c *ui.Context, s *pane, projectName string, item Item) {
	key := item.Key()
	ui.Column(c).FillWidth().Gap(sp3).Children(func() {
		if headerHasBanner(s, item) {
			ui.Column(c).FillWidth().Gap(sp3).Margin(0, 0, sp1, 0).Children(func() {
				if sourceSession(s) {
					a.sourceContext(c, s)
				}
				a.subagentContext(c, s, item)
			})
		}
		detailToolbarRow(c, "会话内容工具栏", func() {
			agentLogo(c, recentAgentIcon(item), 18).Shrink(0)
			status := sessionSourceAgentDisplay(item)
			if projectName != "" {
				status += " · " + projectName
			}
			if item.Date != "" {
				status += " · " + displayDate(item.Date)
			}
			homeText(c, status, homeBody).SingleLine()
			if item.Session != nil {
				if label := codexAuxiliaryLabel(item.Session.AuxiliaryKind); label != "" {
					v4NeutralChip(c, label, "记录类型："+label)
				}
			}
			ui.Spacer(c)
		})
		if title := projectDisplayTitle(item); title != "" {
			ui.Column(c).FillWidth().Gap(sp1).Children(func() {
				t := homeText(c, title, homeHeading).FontSize(fsTitle).LineHeight(1.35).MinWidth(0)
				if !a.projectUI.Expanded[key] {
					t.MaxLines(3)
				}
				if item.Session != nil {
					if idLabel := itemSessionIdentity(item); idLabel != title {
						homeText(c, idLabel, homeMeta)
					}
				}
				if len([]rune(title)) > 80 {
					label := "展开完整标题"
					if a.projectUI.Expanded[key] {
						label = "收起标题"
					}
					projectLink(c, label, func() {
						if a.projectUI.Expanded == nil {
							a.projectUI.Expanded = map[string]bool{}
						}
						a.projectUI.Expanded[key] = !a.projectUI.Expanded[key]
					})
				}
			})
		}
		if s != nil && s.Error != "" {
			homeText(c, "内容未刷新 · "+s.Error, homeMeta)
		}
		paged := item.Detail != nil && sessionHistoryFor(s, item) != nil
		if (paged && (!sessionHistoryMissing(item) || len(item.Subagents) > 0)) || (item.Session != nil && item.Detail == nil && s != nil && s.Reading) {
			a.sessionHistoryControls(c, s, item)
		}
	})
}

func (a *App) renderGlobalSessionDetail(c *ui.Context, s *pane, projectName string, item Item, customHeader func(*ui.Context)) {
	scrollKey := sessionDetailScrollKey(s, item)
	scroll := projectDetailScroll(s, scrollKey)
	paged := item.Detail != nil && sessionHistoryFor(s, item) != nil
	if paged {
		a.checkSessionAutoLoad(s, item, scroll)
	}
	headerFn := customHeader
	if headerFn == nil {
		headerFn = func(hc *ui.Context) {
			a.renderReadOnlySessionHeader(hc, s, projectName, item)
		}
	}
	hasBanner := headerHasBanner(s, item)
	var bodyRows []detailRow
	if sessionHistoryMissing(item) && !(paged && activeSessionTab(s, item) == sessionTabSubagents && len(item.Subagents) > 0) {
		reason := ""
		if item.Detail != nil {
			reason = item.Detail.HistoryMissingReason
		}
		bodyRows = []detailRow{{kind: detailRowMissingHistory, key: "missing-hist:" + item.Key(), text: sessionHistoryUnavailable(reason)}}
	} else {
		bodyRows = buildSessionDetailRowsAt(c, a, s, item, paged)
	}
	rows := prependHeaderRow(item.Key(), hasBanner, headerFn, bodyRows)
	a.renderDetailRowListAligned(c, s, item, scrollKey, scroll, rows, true)
}

func (a *App) renderQATruncatedNotice(c *ui.Context, s *pane, i Item, messageID string) {
	if i.Session != nil && i.Session.ArchiveBacked {
		projectLink(c, "读取完整问答", func() { a.readFullSessionMessage(s, i, messageID, "capture_qa") }).Disabled(s.Reading)
	} else {
		ui.Text(c, "内容已截断").FontSize(fsCaption).TextColor(tok.Text3)
	}
}

func traceStatusColor(trace Trace, tokens *kitui.Tokens) ui.Color {
	status := strings.ToLower(trace.Status)
	switch {
	case status == "unknown":
		return tokens.Text3
	case strings.Contains(status, "err"), strings.Contains(status, "fail"), trace.Error != "":
		return tokens.Danger
	default:
		return tokens.OK
	}
}

func detailWrapAligned(c *ui.Context, center bool, padTop, padBot float32, fn func()) ui.Element {
	if !center {
		return ui.Column(c).FillWidth().MaxWidth(readerMaxW).Padding(padTop, 0, padBot, 0).Children(fn)
	}
	var inner ui.Element
	ui.Column(c).FillWidth().AlignItems(ui.Center).Padding(padTop, 0, padBot, 0).Children(func() {
		inner = ui.Column(c).FillWidth().MaxWidth(readerMaxW).Children(fn)
	})
	return inner
}

func (a *App) renderDetailRowAligned(c *ui.Context, s *pane, i Item, r detailRow, mdOpts *markdown.Options, center bool) {
	detailWrap := func(c *ui.Context, padTop, padBot float32, fn func()) ui.Element {
		return detailWrapAligned(c, center, padTop, padBot, fn)
	}
	switch r.kind {
	case detailRowHeader:
		padTop := sp3
		if r.hasBanner {
			padTop = sp1
		}
		detailWrap(c, padTop, sp4, func() {
			if r.headerFn != nil {
				r.headerFn(c)
			}
		})
	case detailRowLoadingSkeleton:
		detailWrap(c, sp2, sp4, func() {
			kitui.SkeletonGroup(c, &tok.Tokens, 3, 2, false, false)
		})
	case detailRowMissingHistory:
		detailWrap(c, 0, sp4, func() {
			if r.text != "" {
				homeText(c, r.text, homeBody)
				return
			}
			ui.Column(c).FillWidth().Padding(sp4).Gap(sp3).Radius(radius).Background(tok.Fill1).Border(1, tok.Border).Children(func() {
				ui.Text(c, "未找到对应原始会话原文（可能已过期或未留存）").Font(fontUI).FontSize(fsBody).FontWeight(550).TextColor(tok.Text1).LineHeight(1.5)
				ui.Column(c).FillWidth().Gap(sp2).Children(func() {
					row := ui.Row(c).FillWidth().MinWidth(0).AlignItems(ui.Center).Gap(sp2)
					row.Children(func() {
						kitui.KVRow(c, &tok.Tokens, "历史会话 ID", i.ID, true, func() {
							hoverCopyAction(c, row, "复制历史会话 ID", func() { c.WriteClipboard(i.ID); a.copyFeedback("历史会话 ID") })
						})
					})
					kitui.KVRow(c, &tok.Tokens, "来源 Agent", sessionSourceAgentDisplay(i), false, nil)
				})
			})
		})
	case detailRowDocChunk:
		padBot := sp2 + 2
		if r.last {
			padBot = 0
		} else if r.codeSplit {
			padBot = sp1
		}
		detailWrap(c, 0, padBot, func() {
			markdown.View(c.Key(r.key), r.text, mdOpts)
		})
	case detailRowUnrecognized:
		detailWrap(c, sp2, 0, func() { ui.Text(c, "原文格式未识别，保留原文").FontSize(fsCaption).TextColor(tok.Text3) })
	case detailRowTail:
		detailWrap(c, 0, 0, func() { a.projectDetailTail(c, s, &i) })
	case detailRowSessionCoverage:
		detailWrap(c, 0, sp3, func() {
			homeText(c, sessionCoverage(*i.Detail), homeBody).FontSize(fsFootnote)
			if r.showLoadFull {
				homeText(c, "当前是最近记录，可读取按时间排列的完整会话。", homeMeta)
				projectLink(c, "读取完整会话", func() { a.loadSessionPage(s, 0, 0) }).Disabled(s.Reading)
			}
		}).Gap(sp2)
	case detailRowSessionEmpty:
		detailWrap(c, 0, sp3, func() { homeText(c, r.text, homeMeta) })
	case detailRowQAPrompt:
		padOut, padTop, padBot, bwTop, bwBot := float32(0), float32(2), float32(2), float32(0), float32(0)
		if r.first {
			padTop, bwTop = 11, 1
		}
		if r.last {
			padBot, bwBot, padOut = 11, 1, sp3
		}
		bg, outline := tok.Fill1, tok.Border
		if r.recalled || r.sourceAnchor {
			bg, outline = tok.AccentSofter, tok.AccentSoft
		}
		detailWrap(c, 0, padOut, func() {
			card := ui.Column(c).FillWidth().Padding(padTop, 16, padBot, 16).Background(bg).
				BorderWidth(bwTop, 1, bwBot, 1).BorderColor(outline).Gap(8)
			if r.highlightRead && !r.recalled && !r.sourceAnchor {
				accentCol := tok.Accent
				card.DrawOver(func(p *ui.Painter, rect ui.Rect) {
					p.Fill(ui.Rect{X: rect.X, Y: rect.Y, W: 2, H: rect.H}, accentCol, 1)
				})
			}
			switch {
			case r.first && r.last:
				card.Radius(radius)
			case r.first:
				card.Radius(radius, radius, 0, 0)
			case r.last:
				card.Radius(0, 0, radius, radius)
			}
			card.Children(func() {
				if r.first {
					ui.Row(c).Gap(sp2).AlignItems(ui.Center).Children(func() {
						ui.Text(c, r.roleLabel).Font(fontUI).FontSize(fsCaption).FontWeight(500).TextColor(tok.Text3)
						if r.recalled {
							ui.Text(c, "本次召回").Font(fontUI).FontSize(fsCaption).FontWeight(600).TextColor(tok.Accent)
						} else if r.sourceAnchor {
							ui.Text(c, "来源问答").Font(fontUI).FontSize(fsCaption).FontWeight(600).TextColor(tok.Accent)
						}
					})
				}
				markdown.View(c.Key(r.key), r.text, mdOpts)
				if r.last && r.truncated {
					a.renderQATruncatedNotice(c, s, i, r.messageID)
				}
			})
		})
	case detailRowQAAnswer:
		padBot := sp2 + 2
		if r.last {
			padBot = sp4
		}
		detailWrap(c, 0, padBot, func() {
			if r.first {
				sourceAgentLabel(c, i)
			}
			markdown.View(c.Key(r.key), r.text, mdOpts)
			if r.last && r.truncated {
				a.renderQATruncatedNotice(c, s, i, r.messageID)
			}
			if r.last && r.messageID != "" {
				switch r.manualExtractState {
				case "available":
					if p, ok := a.current(); ok && api.SameDataset(p.Dataset, i.Dataset) && a.Config.ProjectControl != nil {
						projectLink(c, "提炼这条问答", func() { a.extractRawSessionQA(s, i, r.messageID) }).Disabled(s.Reading)
					}
				case "queued":
					homeText(c, "已提交提炼", homeMeta)
				}
			}
		}).Gap(sp2)
	case detailRowQAReadPaths:
		a.renderQAReadPathsRow(c, s, i, r, center)
	case detailRowTraceHeader:
		t, padOut, bwBot := r.trace, sp2, float32(1)
		if r.expanded {
			padOut, bwBot = 0, 0
		}
		detailWrap(c, 0, padOut, func() {
			card := ui.Column(c).FillWidth().BorderWidth(1, 1, bwBot, 1).BorderColor(tok.Border).Background(tok.BgElevated)
			if r.expanded {
				card.Radius(radius, radius, 0, 0)
			} else {
				card.Radius(radius)
			}
			card.Children(func() {
				head := ui.ButtonBase(c.Key("tool-head-"+r.key)).Role(ui.RoleButton).Label(t.Name+" · "+t.Status).
					Cursor(ui.CursorPointer).FillWidth().Padding(sp2, sp3).Gap(sp2).AlignItems(ui.Center).Justify(ui.Start).BorderWidth(0)
				if r.expanded {
					head.Radius(radius, radius, 0, 0)
				} else {
					head.Radius(radius)
				}
				if head.Hovered() {
					head.Background(tok.Hover)
				} else {
					head.Background(ui.Transparent)
				}
				toolKey := r.toolKey
				head.Children(func() {
					ico := kitui.IconChev
					if r.expanded {
						ico = kitui.IconDown
					}
					ui.Icon(c, ico).FontSize(12).TextColor(tok.Text3).Shrink(0)
					ui.Box(c).Size(6, 6).Radius(3).Background(traceStatusColor(t, &tok.Tokens)).Shrink(0)
					ui.Text(c, t.Name).Font(fontMono).FontSize(fsFootnote).TextColor(tok.Text1).SingleLine().Grow(1).MinWidth(0)
					if t.Status != "" {
						homeText(c, t.Status, homeMeta).SingleLine().Shrink(0)
					}
				}).OnClick(func() {
					if s.Tools == nil {
						s.Tools = map[string]bool{}
					}
					s.Tools[toolKey] = !s.Tools[toolKey]
				})
				if r.expanded && t.Truncated && i.Session != nil && i.Session.ArchiveBacked {
					projectLink(c, "读取完整工具轨迹", func() { a.readFullSessionMessage(s, i, t.ArchiveID, "capture_trace") }).Disabled(s.Reading)
				}
			})
		})
	case detailRowTraceBody:
		padOut, padTop, padBot, bwTop, bwBot := float32(0), sp1, sp1, float32(0), float32(0)
		if r.first {
			padTop, bwTop = sp2, 1
		} else if r.roleLabel != "" {
			padTop = sp3
		}
		if r.last {
			padBot, bwBot, padOut = sp3, 1, sp2
		}
		detailWrap(c, 0, padOut, func() {
			body := ui.Column(c).FillWidth().Padding(padTop, sp3, padBot, sp3).Gap(sp1).
				BorderWidth(bwTop, 1, bwBot, 1).BorderColor(tok.Border).Background(tok.BgElevated)
			if r.last {
				body.Radius(0, 0, radius, radius)
			}
			body.Children(func() {
				if r.roleLabel != "" {
					ui.Text(c, r.roleLabel).Font(fontUI).FontSize(fsCaption).FontWeight(500).TextColor(tok.Text3).SingleLine()
				}
				if r.empty {
					homeText(c, r.text, homeMeta)
					return
				}
				markdown.View(c.Key(r.key), r.text, mdOpts)
			})
		})
	case detailRowSubagentIntro:
		detailWrap(c, 0, sp3, func() {
			homeText(c, "以下子会话由当前主会话派生，可能包含 Agent 之间的问答对话与工具轨迹，点击查看完整记录。", homeMeta)
		})
	case detailRowSubagentCard:
		detailWrap(c, 0, sp3, func() { a.renderSubagentCard(c, s, i, r.child) })
	case detailRowRecallHit:
		h := r.recallHit
		title := sessionRecallHitTitle(h)
		disabled := h.LifecycleState == "deleted" || (h.HitKind == "raw_qa" && strings.TrimSpace(h.SessionID) == "")
		detailWrap(c, 0, sp1, func() {
			btn := ui.ButtonBase(c.Key("session-recall-row-"+r.key)).Role(ui.RoleButton).Label(title).
				Cursor(ui.CursorPointer).FillWidth().MinHeight(32).Padding(sp2, sp3).Gap(sp2).Radius(radius).AlignItems(ui.Center).Justify(ui.Start).BorderWidth(0)
			if disabled {
				btn.Disabled(true).Background(ui.Transparent)
			} else {
				btn.Background(kitui.HoverColor(btn, "session-recall-bg-"+r.key, ui.Transparent, tok.Hover))
			}
			btn.Children(func() {
				icoColor := tok.Text3
				titleColor := tok.Text1
				if disabled || h.LifecycleState == "superseded" {
					icoColor = tok.Text4
					titleColor = tok.Text3
				}
				ui.Icon(c, kitui.IconRecall).FontSize(13).TextColor(icoColor).Shrink(0)
				ui.Text(c, title).Font(fontUI).FontSize(fsFootnote).FontWeight(400).TextColor(titleColor).SingleLine().Grow(1).MinWidth(0)
				if h.LifecycleState == "superseded" {
					ui.Text(c, "已入遗忘盒子").Font(fontUI).FontSize(fsCaption).FontWeight(500).TextColor(tok.Text3).SingleLine().Shrink(0)
				}
				if !disabled {
					chevColor := tok.Text3
					if btn.Hovered() {
						chevColor = tok.Accent
					}
					ui.Icon(c, kitui.IconChev).FontSize(11).TextColor(chevColor).Shrink(0)
				}
			}).OnClick(func() { a.openSessionRecallHit(s, h) })
		})
	case detailRowDocReadGroup:
		padTop := sp2
		if r.first {
			padTop = 0
		}
		detailWrap(c, padTop, sp1, func() {
			ui.Text(c, r.text).Font(fontUI).FontSize(fsCaption).FontWeight(500).TextColor(tok.Text3).Padding(0, sp3).SingleLine()
		})
	case detailRowDocReadFile:
		hlPath := ""
		if s != nil {
			hlPath = s.HighlightReadPath
		}
		detailWrap(c, 0, sp1, func() {
			a.renderSessionFileRow(c, "session-doc-read-"+r.key, i.Dataset, r.filePath, hlPath)
		})
	case detailRowSessionFooter:
		detailWrap(c, sp1, sp3, func() { a.sessionLoadMore(c, s, i) })
	}
}

func qaReadPathsSummary(readPaths, _ []string, subagentPaths []string, truncated int) string {
	var all []string
	seen := map[string]struct{}{}
	for _, list := range [][]string{readPaths, subagentPaths} {
		for _, p := range list {
			trimmed := strings.TrimSpace(p)
			if trimmed == "" {
				continue
			}
			key := strings.ToLower(trimmed)
			if _, ok := seen[key]; !ok {
				seen[key] = struct{}{}
				name, _ := docIdentityNameAndDir(trimmed)
				all = append(all, name)
			}
		}
	}
	previewCount := min(3, len(all))
	preview := strings.Join(all[:previewCount], "、")
	if len(all) > previewCount {
		preview += "…"
	}
	summary := fmt.Sprintf("读取 %d 个文件 · %s", len(all), preview)
	if truncated > 0 {
		summary += fmt.Sprintf(" · +%d 已截断", truncated)
	}
	return summary
}

func (a *App) renderQAReadPathsRow(c *ui.Context, s *pane, i Item, r detailRow, center bool) {
	summary := qaReadPathsSummary(r.qaReadPaths, r.qaPostErrorPaths, r.qaSubagentPaths, r.qaTruncated)
	detailWrapAligned(c, center, 0, sp3, func() {
		rpKey := r.toolKey
		head := ui.ButtonBase(c.Key("qa-rp-toggle-"+rpKey)).Role(ui.RoleButton).Label(summary).
			Cursor(ui.CursorPointer).FillWidth().MinHeight(28).Padding(sp1, sp2).Gap(sp2).Radius(radius).AlignItems(ui.Center).Justify(ui.Start).BorderWidth(0)
		head.Background(kitui.HoverColor(head, "qa-rp-head-"+rpKey, ui.Transparent, tok.Hover))
		head.Children(func() {
			ico := kitui.IconChev
			if r.expanded {
				ico = kitui.IconDown
			}
			ui.Icon(c, ico).FontSize(fsCaption).TextColor(tok.Text3).Shrink(0)
			ui.Text(c, summary).Font(fontMono).FontSize(fsCaption).FontWeight(400).TextColor(tok.Text3).SingleLine().Grow(1).MinWidth(0)
		}).OnClick(func() {
			if s.Tools == nil {
				s.Tools = map[string]bool{}
			}
			s.Tools[rpKey] = !s.Tools[rpKey]
		})
		if !r.expanded {
			return
		}
		ui.Column(c).FillWidth().Padding(sp2, 0, sp1, 0).Gap(sp1).Children(func() {
			directSeen := map[string]struct{}{}
			for _, p := range r.qaReadPaths {
				trimmed := strings.TrimSpace(p)
				if trimmed == "" {
					continue
				}
				directSeen[strings.ToLower(trimmed)] = struct{}{}
				a.renderSessionFileRow(c, "qa-rp-d-"+rpKey+"-"+trimmed, i.Dataset, trimmed, s.HighlightReadPath)
			}
			var subOnly []string
			for _, p := range r.qaSubagentPaths {
				trimmed := strings.TrimSpace(p)
				if trimmed == "" {
					continue
				}
				if _, ok := directSeen[strings.ToLower(trimmed)]; !ok {
					subOnly = append(subOnly, trimmed)
				}
			}
			if len(subOnly) > 0 {
				ui.Text(c, "子会话读取").Font(fontUI).FontSize(fsCaption).FontWeight(500).TextColor(tok.Text3).Padding(sp2, sp3, sp1, sp3).SingleLine()
				for _, p := range subOnly {
					a.renderSessionFileRow(c, "qa-rp-s-"+rpKey+"-"+p, i.Dataset, p, s.HighlightReadPath)
				}
			}
		})
	})
}
