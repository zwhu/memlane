package app

import (
	"fmt"

	"github.com/egoist/mygo/ui"
	kitui "github.com/zwhu/memlane/kit/ui"
)

func isRawRecordKind(kind string) bool {
	return kind == "原始记录" || kind == "会话" || kind == "文档"
}

// clearInlineSource leaves the inline "来源会话 / 返回来源记忆" view without any
// network round trip: the memory that opened it becomes the selection again and
// every source-session cursor is dropped, so coming back to 记忆 later never
// shows a stale provenance session.
func (a *App) clearInlineSource(s *pane) {
	if s == nil {
		return
	}
	if len(s.History) == 0 {
		if s.ReadingSource {
			cancelPaneRead(s)
			s.readRequest++
			s.Reading, s.ReadingSource = false, false
		}
		return
	}
	if s.SourceReturn != nil {
		// Raw-records pane opened via openSourceRecord keeps its real session
		// selection and only drops the return-to-memory banner.
		s.History, s.SourceReturn = nil, nil
		a.clampOverviewFloor(s, 0, 0)
		return
	}
	original := s.History[0]
	cancelPaneRead(s)
	s.readRequest++
	s.Selected, s.History, s.SourcePage, s.SourceReturn = &original, nil, nil, nil
	s.SubagentParent, s.SubagentParentPage, s.SessionSubagents, s.SessionTools = nil, nil, false, false
	s.Reading, s.ReadingSource = false, false
	a.clampOverviewFloor(s, 0, 0)
}

func (a *App) switchProjectKind(kind string) {
	if a.page != "知识" {
		a.navigateKind("知识", a.project, kind)
		return
	}
	if a.kind == kind {
		return
	}
	a.closeForgottenReplacementPopover()
	oldKind, old := a.kind, a.state()
	a.clearInlineSource(old)
	cancelPaneLoad(old)
	cancelPaneRead(old)
	old.RawRecall, old.Knowledge.ListEnter, old.Loading, old.Reading = nil, 0, false, false
	a.epoch++
	a.kind, a.projectUI.InfoOpen = kind, false
	n := a.state()
	n.RawRecall = nil
	switch kind {
	case "管理":
		a.motionRuns.mgmtPage++
		if p, ok := a.current(); ok {
			a.access.OpenProject = p.ID
		}
		return
	case "知识":
		a.requestKnowledgeFeed(n, knowledgeKeepRange)
		return
	case "遗忘盒子":
		a.motionRuns.forgottenPage++
		a.motionRuns.forgottenList++
		a.motionRuns.forgottenDetail++
		a.loadForgottenMemories(n, false)
		return
	case "文档读取":
		if p, ok := a.current(); ok {
			st := a.docReadsStateFor(p)
			st.EnterRun++
			if !st.Loaded && !st.Loading {
				a.loadProjectDocReads(p, false)
			} else if st.Loaded && st.Stale && !st.Loading {
				a.loadProjectDocReadsSilent(p)
			}
		}
		return
	}
	if isRawRecordKind(kind) {
		if isRawRecordKind(oldKind) && !n.Loaded && len(old.RawCatalog) > 0 {
			seed := make([]Item, 0, len(old.RawCatalog))
			for _, item := range old.RawCatalog {
				if kind == "原始记录" || item.Kind == kind {
					seed = append(seed, item)
				}
			}
			end := min(30, len(seed))
			n.RawCatalog, n.Items, n.More, n.Loaded = seed, append([]Item(nil), seed[:end]...), end < len(seed), true
			if n.Selected == nil && len(n.Items) > 0 {
				a.selectReadingItem(n, n.Items[0], false)
			}
		}
		if n.Loaded && len(n.Items) > 0 {
			if !isRawRecordKind(oldKind) {
				a.motionRuns.rawPage++
			}
			a.motionRuns.rawList++
		} else {
			if !isRawRecordKind(oldKind) {
				a.motionRuns.rawPage = 0
			}
			a.motionRuns.rawList = 0
		}
	}
	a.load(n)
}

func projectListStatus(s *pane) string {
	if !s.Loaded {
		if s.Error != "" && !s.Loading {
			return "尚未载入"
		}
		return ""
	}
	return fmt.Sprintf("已载入 %d 条", len(s.Items))
}

func projectLink(c *ui.Context, label string, fn func()) ui.Element {
	return kitui.TextButton(c, &tok.Tokens, label, fn).AlignSelf(ui.Start).Justify(ui.Start)
}
