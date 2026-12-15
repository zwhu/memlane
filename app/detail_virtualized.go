package app

import (
	"fmt"
	"slices"
	"strings"

	"github.com/egoist/mygo/ui"
	"github.com/egoist/mygo/ui/markdown"
	"github.com/zwhu/memlane/app/api"
	kitui "github.com/zwhu/memlane/kit/ui"
)

type detailContentKey = kitui.ContentKey
type detailChunkCache = kitui.ChunkCache

func newDetailChunkCache() *detailChunkCache { return kitui.NewChunkCache() }
func markdownContentKey(src string) detailContentKey { return kitui.MarkdownContentKey(src) }
func shouldVirtualizeMarkdown(src string) bool       { return kitui.ShouldVirtualizeMarkdown(src) }
func splitMarkdownChunks(src string) []string        { return kitui.SplitMarkdownChunks(src) }
func projectDetailScroll(s *pane, key string) *ui.ScrollState {
	return kitui.ScrollStateFor(&s.DetailScroll, key)
}

type detailRowKind uint8

const (
	detailRowDocChunk detailRowKind = iota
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
	detailRowSessionFooter
)

type detailRow struct {
	kind                                         detailRowKind
	key, text, roleLabel, toolKey, messageID     string
	manualExtractState                           string
	trace                                        Trace
	child                                        Item
	qaReadPaths, qaPostErrorPaths, qaSubagentPaths []string
	qaTruncated                                  int
	expanded, first, last, truncated                                  bool
	showLoadFull, codeSplit, recalled, sourceAnchor, highlightRead, empty bool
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

func buildSessionDetailRows(a *App, s *pane, i Item, paged bool) []detailRow {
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
	if paged && s.SessionSubagents && len(i.Subagents) > 0 {
		rows := make([]detailRow, 0, len(i.Subagents)+2)
		rows = append(rows, detailRow{kind: detailRowSubagentIntro, key: "sub-intro:" + i.Key()})
		for _, child := range i.Subagents {
			rows = append(rows, detailRow{kind: detailRowSubagentCard, key: uniqueKey("sub:" + child.Key()), child: child})
		}
		return appendTail(rows)
	}
	if paged && s.SessionTools {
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
	targetReadLower := strings.ToLower(strings.TrimSpace(s.HighlightReadPath))
	qaReadsTarget := func(q QA) bool {
		if targetReadLower == "" {
			return false
		}
		for _, rp := range q.ReadPaths {
			if strings.ToLower(strings.TrimSpace(rp)) == targetReadLower {
				return true
			}
		}
		for _, rp := range q.SubagentReadPaths {
			if strings.ToLower(strings.TrimSpace(rp)) == targetReadLower {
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
				s.RevealItem = ""
				break
			}
		}
	}
	if s.RevealItem == "__highlight_read__" {
		for idx, row := range rows {
			if row.highlightRead {
				listState.ScrollTo(idx, ui.Center)
				s.RevealItem = ""
				break
			}
		}
	}
	mdOpts := a.v4MarkdownOptions(fsReading)
	kitui.VirtualizedList(c, "detail-list-"+scrollKey, listState, scroll, len(rows),
		func(n int) any { return rows[n].key },
		func(row ui.ListRow) { a.renderDetailRow(row.Context, s, i, rows[row.Index], mdOpts) })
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

func detailWrap(c *ui.Context, padTop, padBot float32, fn func()) ui.Element {
	return ui.Column(c).FillWidth().MaxWidth(readerMaxW).Padding(padTop, 0, padBot, 0).Children(fn)
}

func (a *App) renderDetailRow(c *ui.Context, s *pane, i Item, r detailRow, mdOpts *markdown.Options) {
	switch r.kind {
	case detailRowDocChunk:
		padBot := sp2 + 2
		if r.last {
			padBot = 0
		} else if r.codeSplit {
			padBot = sp1
		}
		kitui.MarkdownChunkRow(c, r.key, r.text, mdOpts, readerMaxW, padBot)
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
		a.renderQAReadPathsRow(c, s, i, r)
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

func (a *App) renderQAReadPathsRow(c *ui.Context, s *pane, i Item, r detailRow) {
	summary := qaReadPathsSummary(r.qaReadPaths, r.qaPostErrorPaths, r.qaSubagentPaths, r.qaTruncated)
	detailWrap(c, 0, sp3, func() {
		rpKey := r.toolKey
		head := ui.ButtonBase(c.Key("qa-rp-toggle-"+rpKey)).Role(ui.RoleButton).Label(summary).
			Cursor(ui.CursorPointer).FillWidth().Padding(sp1, sp2).Gap(sp2).Radius(radiusSmall).AlignItems(ui.Center).Justify(ui.Start).BorderWidth(0)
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
		ui.Column(c).FillWidth().Padding(sp1, 0, 0, sp4).Gap(2).Children(func() {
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
				ui.Text(c, "子会话读取").Font(fontUI).FontSize(fsCaption).FontWeight(500).TextColor(tok.Text3).Padding(sp1, sp2, 0, sp2).SingleLine()
				for _, p := range subOnly {
					a.renderSessionFileRow(c, "qa-rp-s-"+rpKey+"-"+p, i.Dataset, p, s.HighlightReadPath)
				}
			}
		})
	})
}
