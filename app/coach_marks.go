package app

import (
	"fmt"

	"github.com/egoist/mygo/ui"
	kitui "github.com/zwhu/memlane/kit/ui"
)

type coachMarkTargets struct {
	SearchTrigger ui.Rect
	ProjectsSec   ui.Rect
	CommonNav     ui.Rect
	ServiceStatus ui.Rect
}

func coachRectUnion(a, b ui.Rect) ui.Rect {
	if a.W <= 0 || a.H <= 0 {
		return b
	}
	if b.W <= 0 || b.H <= 0 {
		return a
	}
	minX := min(a.X, b.X)
	minY := min(a.Y, b.Y)
	maxX := max(a.X+a.W, b.X+b.W)
	maxY := max(a.Y+a.H, b.Y+b.H)
	return ui.Rect{X: minX, Y: minY, W: maxX - minX, H: maxY - minY}
}

func coachRectClamp(r, bounds ui.Rect) ui.Rect {
	if r.W <= 0 || r.H <= 0 || bounds.W <= 0 || bounds.H <= 0 {
		return r
	}
	x1 := max(r.X, bounds.X)
	y1 := max(r.Y, bounds.Y)
	x2 := min(r.X+r.W, bounds.X+bounds.W)
	y2 := min(r.Y+r.H, bounds.Y+bounds.H)
	if x2 <= x1 || y2 <= y1 {
		return r
	}
	return ui.Rect{X: x1, Y: y1, W: x2 - x1, H: y2 - y1}
}

type coachMarkStep struct {
	Key   string
	Dir   string // "up" | "left"
	Title string
	Text  string
	Rect  func(t coachMarkTargets) ui.Rect
}

var onboardingCoachMarks = []coachMarkStep{
	{
		Key:   "search",
		Dir:   "up",
		Title: "⌘K 随时检索",
		Text:  "一处搜索全部项目记忆、通用记忆与原始记录。",
		Rect:  func(t coachMarkTargets) ui.Rect { return t.SearchTrigger },
	},
	{
		Key:   "projects",
		Dir:   "left",
		Title: "每个项目一份记忆",
		Text:  "项目页分「记忆｜原始记录｜遗忘盒子｜文档读取｜管理」。被推翻或过时的结论自动移入遗忘盒子，只读保留，不再干扰检索。",
		Rect:  func(t coachMarkTargets) ui.Rect { return t.ProjectsSec },
	},
	{
		Key:   "common",
		Dir:   "left",
		Title: "通用记忆与用户画像",
		Text:  "跨项目的经验与你的协作偏好，在任何项目的新会话里按需召回。",
		Rect:  func(t coachMarkTargets) ui.Rect { return t.CommonNav },
	},
	{
		Key:   "service",
		Dir:   "left",
		Title: "菜单栏海獭",
		Text:  "关掉窗口后，Memlane 在菜单栏继续采集与提炼；海獭的表情告诉你一切是否正常。",
		Rect:  func(t coachMarkTargets) ui.Rect { return t.ServiceStatus },
	},
}

func (a *App) startCoachMarks() {
	a.coachIndex = 0
}

func (a *App) dismissCoachMarks() {
	a.coachIndex = -1
	if a.settingsController != nil {
		a.settingsController.SetCoachMarksDone(true)
	}
}

func (a *App) advanceCoachMarks() {
	if a.coachIndex < 0 {
		return
	}
	if a.coachIndex+1 >= len(onboardingCoachMarks) {
		a.dismissCoachMarks()
		return
	}
	a.coachIndex++
}

func (a *App) coachMarksActive() bool {
	return a.page == "总览" &&
		a.coachIndex >= 0 && a.coachIndex < len(onboardingCoachMarks) &&
		!a.searchUI.Open && !a.projectCreate.Open
}

func (a *App) viewCoachMarksOverlay(c *ui.Context) {
	if !a.coachMarksActive() {
		return
	}
	if c.Shortcut(0, ui.KeyEscape) {
		a.dismissCoachMarks()
		return
	}

	step := onboardingCoachMarks[a.coachIndex]
	target := step.Rect(a.coachTargets)
	winW, winH := c.Size()
	if winW <= 0 {
		winW = 1200
	}
	if winH <= 0 {
		winH = 820
	}

	const cardW float32 = 264
	const estCardH float32 = 148
	var left, top float32
	if target.W > 0 && target.H > 0 {
		if step.Dir == "up" {
			top = target.Y + target.H + 10
			left = min(target.X+target.W-cardW, winW-cardW-16)
			if left < 16 {
				left = 16
			}
		} else {
			left = target.X + target.W + 12
			top = max(float32(12), min(target.Y+target.H/2-24, winH-estCardH-16))
		}
	} else {
		left = sidebarW + 16
		top = titlebarH + 16
	}

	// Highlight ring around target
	if target.W > 0 && target.H > 0 {
		ui.Box(c.Key("coach-ring")).Absolute().
			Left(max(float32(0), target.X-2)).Top(max(float32(0), target.Y-2)).
			Size(target.W+4, target.H+4).Radius(kitui.Radius).
			Border(2, tok.Accent).Background(tok.AccentSoft.Alpha(0.22)).PassThrough()
	}

	// Floating contextual coach card
	card := ui.Column(c.Key("coach-card-"+step.Key)).Absolute().
		Left(left).Top(top).Width(cardW).Padding(kitui.Sp3, kitui.Sp4).Gap(kitui.Sp2).
		Radius(kitui.RadiusCard).Background(tok.BgElevated).Border(1, tok.Border).
		Shadow(0, 10, 28, 0, tok.ShadowLift).Label("界面提示：" + step.Title)
	card.Children(func() {
		ui.Text(c, step.Title).Font(fontUI).FontSize(fsBody).FontWeight(600).TextColor(tok.Text1).SingleLine()
		ui.Text(c, step.Text).Font(fontUI).FontSize(fsFootnote).FontWeight(400).TextColor(tok.Text2).LineHeight(1.55)
		ui.Row(c).FillWidth().Margin(kitui.Sp1, 0, 0, 0).AlignItems(ui.Center).Gap(kitui.Sp2).Children(func() {
			ui.Text(c, fmt.Sprintf("%d/%d", a.coachIndex+1, len(onboardingCoachMarks))).
				Font(fontMono).FontSize(fsCaption).FontFeatures("tnum").TextColor(tok.Text3).SingleLine()
			ui.Spacer(c)
			kitui.GhostButton(c, &tok.Tokens, "跳过", nil, a.dismissCoachMarks).Height(24).Padding(0, kitui.Sp2)
			nextLabel := "下一条"
			if a.coachIndex == len(onboardingCoachMarks)-1 {
				nextLabel = "知道了"
			}
			kitui.SmallPrimaryButton(c, &tok.Tokens, nextLabel, a.advanceCoachMarks)
		})
	})
}

func (a *App) sidebarStarterChecklist(c *ui.Context) {
	if a.settingsController == nil {
		return
	}
	hasAnyMemory := a.overviewState.V2TotalKnowledge > 0 || len(a.overviewState.Snapshot.Knowledge) > 0
	if !a.settingsController.ShouldShowStarterChecklist(hasAnyMemory, a.overviewState.Loaded) {
		return
	}
	items := a.settingsController.StarterChecklistItems(hasAnyMemory)
	doneCount := 0
	for _, it := range items {
		if it.Done {
			doneCount++
		}
	}
	allDone := doneCount == len(items)
	pct := float32(doneCount) / float32(max(1, len(items)))

	ui.Column(c.Key("sidebar-starter-card")).Margin(0, sp2, sp2, sp2).Padding(sp3).Gap(sp2).
		Radius(kitui.RadiusCard).Background(tok.BgElevated).Border(1, tok.Border).Shrink(0).Children(func() {
		ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(sp1).Children(func() {
			title := "开始使用"
			if allDone {
				title = "已全部完成"
			}
			ui.Text(c, title).Font(fontUI).FontSize(fsFootnote).FontWeight(600).TextColor(tok.Text1).SingleLine()
			ui.Spacer(c)
			ui.Text(c, fmt.Sprintf("%d/%d", doneCount, len(items))).
				Font(fontMono).FontSize(fsCaption).FontFeatures("tnum").TextColor(tok.Text3).SingleLine()
			if allDone {
				closeBtn := ui.ButtonBase(c.Key("starter-hide-btn")).Role(ui.RoleButton).Label("收起开始使用清单").
					Cursor(ui.CursorPointer).Size(20, 20).Radius(radiusSmall).BorderWidth(0).
					AlignItems(ui.Center).Justify(ui.Center).Shrink(0)
				closeBtn.Background(kitui.HoverColor(closeBtn, "starter-hide-bg", ui.Transparent, tok.Hover))
				closeBtn.OnClick(a.settingsController.HideStarterChecklist).Children(func() {
					ui.Icon(c, kitui.IconClose).FontSize(11).TextColor(tok.Text3)
				})
			}
		})

		// 3px progress bar
		ui.Box(c).FillWidth().Height(3).Radius(2).Background(tok.Fill2).
			DrawOver(func(p *ui.Painter, r ui.Rect) {
				if pct > 0 {
					p.Fill(ui.Rect{X: r.X, Y: r.Y, W: r.W * pct, H: r.H}, tok.OK, 2)
				}
			})

		ui.Column(c).FillWidth().Gap(2).Children(func() {
			for _, it := range items {
				item := it
				row := ui.ButtonBase(c.Key("starter-item-"+item.ID)).Role(ui.RoleButton).Label(item.Label).
					FillWidth().Height(26).Padding(0, 4).Gap(sp2).Radius(radiusSmall).BorderWidth(0).
					AlignItems(ui.Center).Justify(ui.Start).Disabled(item.Done)
				if !item.Done {
					row.Cursor(ui.CursorPointer).Background(kitui.HoverColor(row, "starter-it-bg", ui.Transparent, tok.Hover)).
						OnClick(func() {
							if item.ID == "first" {
								a.settingsController.OpenOnboardingTry()
							} else {
								a.settingsController.OpenOnboardingReview()
							}
						})
				} else {
					row.Background(ui.Transparent)
				}
				row.Children(func() {
					ck := ui.Box(c).Size(14, 14).Radius(7).Shrink(0).AlignItems(ui.Center).Justify(ui.Center)
					if item.Done {
						ck.Background(tok.OK).Children(func() {
							ui.Icon(c, kitui.IconCheck).FontSize(9).TextColor(tok.OnAccent)
						})
					} else {
						ck.Border(1.5, tok.BorderStrong)
					}
					txtCol := tok.Text2
					if item.Done {
						txtCol = tok.Text3
					}
					ui.Text(c, item.Label).Font(fontUI).FontSize(fsFootnote).FontWeight(400).TextColor(txtCol).SingleLine()
				})
			}
		})
	})
}
