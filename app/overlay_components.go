package app

import (
	"fmt"
	kitui "github.com/zwhu/memlane/kit/ui"
	"strings"

	"github.com/egoist/mygo/ui"
)

func projectOverlayMotion() ui.ElementTransition {
	return kitui.ModalTransition()
}

const appFooterHeight float32 = 48

func appFooter(c *ui.Context, label string) ui.Element {
	return ui.Row(c).Label(label).Height(appFooterHeight).Shrink(0).Padding(0, sp4).BorderWidth(1, 0, 0, 0).BorderColor(tok.Border).AlignItems(ui.Center)
}

type appLayoutState struct{ ProjectListWidth, CommonListWidth, ProfileListWidth float32 }

func readingSplit(c *ui.Context, key string, width *float32, first, second func()) {
	if *width == 0 {
		*width = listPaneW
	}
	ui.Split(c.Key(key), width, first, second).Grow(1).MinHeight(0).FillWidth()
}

// Official List owns selection, keyboard navigation, virtualization and scrolling.
func (a *App) itemList(c *ui.Context, s *pane, common bool) {
	emptyMsg, emptyHint := "此项目暂无"+a.kind, ""
	if common {
		emptyMsg = "还没有通用记忆"
		if a.commonCategoryFilter() != "" {
			emptyMsg = "当前分类还没有记忆"
		}
	} else if a.kind == "原始记录" || a.kind == "会话" {
		emptyHint = "在已连接的 Agent 中开启新会话，对话会自动记录"
	}
	listItem := s.Selected
	if sourceSession(s) && s.SourceReturn == nil {
		listItem = &s.History[len(s.History)-1]
	} else if s.SubagentParent != nil {
		listItem = s.SubagentParent
	}
	recalled := sessionMatchesRawRecall(s.RawRecall, listItem)
	a.renderReadingList(c, s, readingListSpec{
		ListKey:      "items-" + a.routeKey(),
		ListLabel:    "原始记录列表",
		LoadingLabel: "正在读取原始记录…",
		EmptyKey:     "raw-empty",
		EmptyTitle:   emptyMsg,
		EmptyHint:    emptyHint,
		KeepRevealOn: s.Loading && s.RawRecall != nil,
		SelectedIndex: func() int {
			sel := -1
			for n, item := range s.Items {
				if listItem == nil {
					break
				}
				if listItem.Key() == item.Key() {
					return n
				}
				if recalled && s.RevealItem == item.Key() && matchesSessionItem(*listItem, item) {
					sel = n
				}
			}
			return sel
		},
		ShouldReveal: func() bool {
			return s.Selected != nil && s.ListSelection >= 0 &&
				(s.RevealItem == s.Selected.Key() || (recalled && s.RevealItem == s.Items[s.ListSelection].Key()))
		},
		RowLabel: func(n int) string {
			if s.Items[n].Session != nil {
				return itemSessionIdentity(s.Items[n])
			}
			return s.Items[n].Title
		},
		RenderRow: func(n int) {
			i := s.Items[n]
			itemKey := fmt.Sprintf("ritem-%d-%s", a.motionRuns.rawList, i.Key())
			col := ui.Column(c.Key(itemKey)).FillWidth().MinWidth(0).Padding(12, sp3).Gap(8)
			if !common {
				a.poseEnter.StaggerEnter(c, col, "ritem-"+i.Key(), n, a.motionRuns.rawList, false)
			}
			col.Children(func() {
				if i.Session != nil {
					idLabel, hasTopic := itemSessionIdentity(i), sessionHasTopic(i)
					titleSlot := ui.Column(c.Key("session-title-slot")).FillWidth().Shrink(0).Justify(ui.Start)
					if i.ReadingState == "pending" || (!hasTopic && i.ReadingState != "ready") {
						titleSlot.Height(37.2)
					}
					titleSlot.Children(func() {
						switch {
						case hasTopic:
							kitui.InlineMarkdown(c, &tok.Tokens, strings.TrimSpace(i.Title), fsFootnote, 400, 1.55, tok.Text1).MaxLines(2).Tooltip(idLabel)
						case i.ReadingState == "pending":
							ui.Column(c).FillWidth().Gap(8).Children(func() {
								ui.Box(c).FillWidth().Height(11).Radius(radiusSmall).Background(tok.Fill2)
								ui.Box(c).Width(180).Height(11).Radius(radiusSmall).Background(tok.Fill1)
							})
						default:
							ui.Text(c, sessionFallbackTitle(i)).Font(fontUI).FontSize(fsFootnote).FontWeight(400).LineHeight(1.55).TextColor(tok.Text1).MaxLines(2).Tooltip(idLabel)
						}
					})
					ui.Row(c).FillWidth().MinWidth(0).Height(18).Shrink(0).AlignItems(ui.Center).Gap(sp2).Children(func() {
						agentLogo(c, recentAgentIcon(i), 16).Tooltip(idLabel)
						if label := codexAuxiliaryLabel(i.Session.AuxiliaryKind); label != "" {
							v4NeutralChip(c, label, "记录类型："+label)
						} else if i.Session.IsSubagent {
							label := "子会话"
							if subagentRoleLabel(i.Session) == "btw" {
								label = "btw"
							}
							kitui.AccentChip(c, &tok.Tokens, label, subagentBadgeLabel(i.Session))
						} else {
							v4NeutralChip(c, "会话", "记录类型：会话")
						}
						if total := max(i.SubagentTotalCount, len(i.Subagents)); total > 0 {
							kitui.AccentChip(c, &tok.Tokens, fmt.Sprintf("含 %d 子会话", total), fmt.Sprintf("关联了 %d 个子会话", total))
						}
						if summary := sessionCompactListSummary(i); summary != "" {
							homeText(c, summary, homeReadableMeta).SingleLine().Grow(1).MinWidth(0)
						} else if hasTopic {
							homeText(c, idLabel, homeReadableMeta).SingleLine().Grow(1).MinWidth(0)
						} else {
							ui.Spacer(c)
						}
						ui.Text(c, displayDate(i.Date)).Font(fontUI).FontSize(fsCaption).FontFeatures("tnum").TextColor(tok.Text3).SingleLine().Shrink(0)
					})
					if i.ReadingState == "failed" {
						projectLink(c, "标题读取失败 · 重试", func() { a.selectItem(s, i) })
					}
					return
				}
				ui.Column(c.Key("raw-doc-title-slot")).FillWidth().Shrink(0).Justify(ui.Start).Children(func() {
					kitui.InlineMarkdown(c, &tok.Tokens, i.Title, fsFootnote, 400, 1.55, tok.Text1).MaxLines(2).Tooltip(i.Title)
				})
				kind := memoryKindLabel(i.Kind)
				if common {
					kind = commonCategoryLabel(i.CommonCategory)
				}
				ui.Row(c).FillWidth().MinWidth(0).Height(18).Shrink(0).AlignItems(ui.Center).Gap(sp2).Children(func() {
					agentLogo(c, recentAgentIcon(i), 16).Tooltip("来源 Agent：" + sourceAgentName(i))
					if common {
						v4NeutralChip(c, kind, "通用记忆分类："+kind)
					} else {
						v4NeutralChip(c, kind, "记录类型："+kind)
					}
					ui.Spacer(c)
					ui.Text(c, displayDate(i.Date)).Font(fontUI).FontSize(fsCaption).FontFeatures("tnum").TextColor(tok.Text3).SingleLine().Shrink(0)
				})
				if i.ReadingState == "failed" {
					projectLink(c, "标题读取失败 · 重试", func() { a.selectItem(s, i) })
				}
			})
		},
		OnSelect: func(n int) {
			if common {
				a.commonEdit.Open = false
			}
			a.projectUI.InfoOpen = false
			a.selectItem(s, s.Items[n])
		},
	})
}

func appToolbar(c *ui.Context, label string, fn func()) ui.Element {
	return ui.Toolbar(c, fn).Label(label).Height(62).Shrink(0).Padding(0, paneInset).Gap(12)
}
