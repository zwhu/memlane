package overview

import (
	"strings"

	"github.com/egoist/mygo/ui"
	kitui "github.com/zwhu/memlane/kit/ui"
)

const (
	sp1, sp2, sp3, sp4, sp5, sp6, sp8 = kitui.Sp1, kitui.Sp2, kitui.Sp3, kitui.Sp4, kitui.Sp5, kitui.Sp6, kitui.Sp8
	radius, radiusSmall, rowHeight2   = kitui.Radius, kitui.RadiusSmall, kitui.RowHeight2
	fsBody, fsCaption, fsFootnote     = kitui.FSBody, kitui.FSCaption, kitui.FSFootnote
	homeBody, homeHeading, homeMeta   = kitui.RoleBody, kitui.RoleHeading, kitui.RoleMeta
	homeReadableMeta, homeAction      = kitui.RoleReadableMeta, kitui.RoleAction
	homeStatValue, homeStatUnit       = kitui.RoleStatValue, kitui.RoleStatUnit
	homeActivityTitle                 = kitui.RoleActivityTitle
)

var defaultTokens = kitui.LightTokens()

func (a *Controller) tokens() *kitui.Tokens {
	if tok := a.Shell.Tokens(); tok != nil {
		return tok
	}
	return defaultTokens
}

func (a *Controller) pageEnter(c *ui.Context, el ui.Element, key string, run uint64) {
	if a.Shell.ReduceMotion() {
		return
	}
	if a.State.ColdStartMotion {
		a.pose.ColdStartPageEnter(c, el, key, run)
	} else {
		a.pose.PageEnter(c, el, key, run)
	}
}

func (a *Controller) staggerEnter(c *ui.Context, el ui.Element, key string, index int, run uint64, interactive bool) {
	if a.Shell.ReduceMotion() {
		return
	}
	if a.State.ColdStartMotion {
		a.pose.ColdStartStaggerEnter(c, el, key, index, run, interactive)
	} else {
		a.pose.StaggerEnter(c, el, key, index, run, interactive)
	}
}

func MiddleProjectName(name string) string {
	if r := []rune(name); len(r) > 10 {
		return string(r[:4]) + "…" + string(r[len(r)-5:])
	}
	return name
}

func KnowledgePreview(title string) string { return strings.Join(strings.Fields(title), " ") }

func loadingRows(c *ui.Context, tok *kitui.Tokens, label string, compact bool) {
	count, lines := 5, 2
	if compact {
		count, lines = 4, 1
	}
	ui.Column(c).FillWidth().Label(label).Padding(sp1, sp2).Children(func() { kitui.SkeletonGroup(c, tok, count, lines, !compact, false) })
}

func scrollFadeOver(bg ui.Color, scroll *ui.ScrollState) func(*ui.Painter, ui.Rect) {
	return func(p *ui.Painter, r ui.Rect) {
		if scroll.MaxY-scroll.Y > 1 {
			p.FillGradient(ui.Rect{X: r.X, Y: r.Y + r.H - 24, W: r.W - 6, H: 24}, ui.LinearGradient{From: bg.Alpha(0), To: bg, Angle: 180}, 0)
		}
		if scroll.Y > 1 {
			p.FillGradient(ui.Rect{X: r.X, Y: r.Y, W: r.W - 6, H: 16}, ui.LinearGradient{From: bg, To: bg.Alpha(0), Angle: 180}, 0)
		}
	}
}
