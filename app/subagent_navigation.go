package app

import (
	"fmt"
	"strings"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/zwhu/memlane/app/api"
	kitui "github.com/zwhu/memlane/kit/ui"
)

func (a *App) openSubagentSession(s *pane, parent, child Item) {
	if s.Locating {
		cancelPaneLoad(s)
		s.request++
		s.Loading, s.Locating = false, false
	}
	if parent.ID != "" && parent.ID != child.ID {
		parentCopy := parent
		s.SubagentParent, s.SubagentParentPage = &parentCopy, s.SourcePage
	}
	if child.ParentTitle == "" && parent.ID != "" {
		child.ParentTitle = sessionReadableParentTitle(parent)
	}
	s.SourcePage, s.SessionTools, s.SessionSubagents, s.SessionTab, s.SessionTabKey, s.SessionLoadMaxY = nil, false, false, "", "", 0
	cancelPaneRead(s)
	client := a.Client
	control, hasControl := a.accessClient()
	if !hasControl && client.Config.ServiceURL == "" && child.Detail != nil {
		result, sessionPage := sessionItemFromHistoryPage(child, SessionHistoryPage{SessionDetail: *child.Detail, Paging: true, Limit: 20, ParentLabel: child.ParentTitle})
		s.Selected, s.SourcePage, s.SessionTools, s.Reading, s.SessionReadStartedAt, s.SessionReadDelayArmed, s.Error = &result, sessionPage, subagentDefaultTools(result, sessionPage), false, time.Time{}, false, ""
		return
	}
	ctx, cancel, _, _, _ := a.beginPaneRead(s, 45*time.Second)
	fence := a.captureReadFence(s, child.Key())
	s.Reading, s.SessionReadStartedAt, s.SessionReadDelayArmed, s.Error, s.Selected = true, time.Time{}, true, "", &child
	go func() {
		defer cancel()
		result, sessionPage, err := fetchSessionHistoryPage(ctx, control, hasControl, client, child)
		a.Update(func() {
			if !fence.valid(a, s) {
				return
			}
			s.Reading, s.SessionReadStartedAt, s.SessionReadDelayArmed = false, time.Time{}, false
			if err != nil {
				s.Error = err.Error()
				a.handleReadingFailure(child, err)
				return
			}
			result.ParentTitle = orDefault(result.ParentTitle, child.ParentTitle)
			s.Selected, s.SourcePage, s.SessionSubagents, s.SessionTools, s.SessionTab, s.SessionTabKey = &result, sessionPage, false, subagentDefaultTools(result, sessionPage), "", ""
		})
	}()
}

func (a *App) returnToParentSession(s *pane) {
	if s == nil {
		return
	}
	if s.SubagentParent != nil {
		cancelPaneRead(s)
		s.readRequest++
		parent, page := *s.SubagentParent, s.SubagentParentPage
		s.SubagentParent, s.SubagentParentPage = nil, nil
		s.Selected, s.SourcePage, s.SessionTools, s.SessionSubagents, s.SessionTab, s.SessionTabKey = &parent, page, false, len(parent.Subagents) > 0, "", ""
		s.SessionLoadMaxY, s.SessionReadStartedAt, s.SessionReadDelayArmed, s.Error, s.Reading = 0, time.Time{}, false, "", false
		return
	}
	if s.Selected == nil || s.Selected.Session == nil || s.Selected.Session.ParentSessionID == "" {
		return
	}
	cur := s.Selected.Session
	parentID, history, ret, rows := cur.ParentSessionID, append([]Item(nil), s.History...), s.SourceReturn, s.RawCatalog
	if rows == nil {
		rows = s.Items
	}
	var parent *Item
	matches := 0
	for i := range rows {
		item := &rows[i]
		if item.Session == nil || item.ID != parentID || !api.SameDataset(s.Selected.Dataset, item.Dataset) {
			continue
		}
		if cur.ArchiveBacked {
			if (cur.User == "" || item.Session.User == cur.User) && (cur.Agent == "" || item.Session.Agent == cur.Agent) {
				parent = item
				break
			}
			continue
		}
		if item.Session.User == cur.User {
			parent = item
			break
		}
		if matches++; matches == 1 {
			parent = item
		} else {
			parent = nil
		}
	}
	if parent == nil {
		dataset, session := s.Selected.Dataset, &Session{ID: parentID, Dataset: s.Selected.Dataset}
		if cur.ArchiveBacked {
			session.User, session.Agent, session.ArchiveBacked = cur.User, cur.Agent, true
		}
		parent = &Item{ID: parentID, Dataset: dataset, Kind: "会话", Title: parentID, Session: session}
	} else {
		s.RevealItem = parent.Key()
	}
	a.selectItem(s, *parent)
	s.History, s.SourceReturn = history, ret
}

func (a *App) subagentContext(c *ui.Context, s *pane, i Item) {
	if i.Session == nil || !i.Session.IsSubagent {
		return
	}
	hasParent, parentTitle := s.SubagentParent != nil || i.Session.ParentSessionID != "", strings.TrimSpace(i.ParentTitle)
	if parentTitle == "" && s.SubagentParent != nil {
		parentTitle = sessionReadableParentTitle(*s.SubagentParent)
	}
	if parentTitle == "" && i.Session.ParentSessionID != "" {
		parentTitle = sessionIdentityWithAgentKind(i.Session.ParentSessionID, itemSourceAgentID(i), itemSourceAgentKind(i))
	}
	badge := subagentBadgeLabel(i.Session)
	if i.Session.NestingDepth > 1 {
		badge += fmt.Sprintf(" · L%d", i.Session.NestingDepth)
	}
	ui.Column(c).FillWidth().Padding(sp3).Gap(8).Radius(radius).Background(tok.AccentSofter).Border(1, tok.AccentSoft).Children(func() {
		ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(sp2).Children(func() {
			if hasParent {
				accentContextBackButton(c, "subagent-return-parent-btn", "sub-back-bg", "返回主会话", func() { a.returnToParentSession(s) })
			}
			kitui.AccentChip(c, &tok.Tokens, badge, "由主会话派生的子会话，可能包含 Agent 对话与工具轨迹")
			if parentTitle != "" {
				homeText(c, parentTitle, homeMeta).SingleLine().Grow(1).MinWidth(0)
			} else {
				ui.Spacer(c)
			}
		})
		if !hasParent {
			homeText(c, "未在本项目找到所属主会话（独立展示）", homeMeta)
		}
	})
}

func (a *App) renderSubagentCard(c *ui.Context, s *pane, parent, child Item) {
	childTitle := projectDisplayTitle(child)
	card := ui.ButtonBase(c.Key("subagent-card-"+child.Key())).Role(ui.RoleButton).Label(fmt.Sprintf("%s：%s", subagentBadgeLabel(child.Session), childTitle)).
		Cursor(ui.CursorPointer).FillWidth().Padding(sp3, sp4).Radius(radius).Border(1, tok.Border).AlignItems(ui.Stretch).Justify(ui.Start)
	card.Background(kitui.HoverColor(card, "sub-card-bg", tok.BgElevated, tok.Hover))
	kitui.ButtonPress(card, 0.99)
	card.Children(func() {
		childIdentity := itemSessionIdentity(child)
		ui.Column(c).FillWidth().Gap(8).Children(func() {
			ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(sp2).Children(func() {
				agentLogo(c, recentAgentIcon(child), 14)
				kitui.AccentChip(c, &tok.Tokens, subagentBadgeLabel(child.Session), childIdentity)
				if child.Session != nil && child.Session.NestingDepth > 1 {
					v4NeutralChip(c, fmt.Sprintf("L%d", child.Session.NestingDepth), fmt.Sprintf("子会话嵌套层级：L%d", child.Session.NestingDepth))
				}
				ui.Spacer(c)
				ui.Text(c, displayDate(child.Date)).Font(fontUI).FontSize(fsCaption).FontFeatures("tnum").TextColor(tok.Text3).SingleLine().Shrink(0)
			})
			if sessionHasTopic(child) {
				kitui.InlineMarkdown(c, &tok.Tokens, strings.TrimSpace(child.Title), fsBody, 500, 1.45, tok.Text1).MaxLines(2)
			} else {
				homeText(c, childIdentity, homeBody).TextColor(tok.Text2).SingleLine()
			}
			ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(sp2).Children(func() {
				homeText(c, orDefault(child.SessionSummary, childIdentity), homeReadableMeta).SingleLine().Grow(1).MinWidth(0)
				ui.Text(c, "查看完整记录 ›").Font(fontUI).FontSize(fsCaption).FontWeight(500).TextColor(tok.Accent).SingleLine().Shrink(0)
			})
		})
	}).OnClick(func() { a.openSubagentSession(s, parent, child) })
}
