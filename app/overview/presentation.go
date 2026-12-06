package overview

import (
	"strings"

	"github.com/egoist/mygo/ui"
	kitui "github.com/zwhu/memlane/kit/ui"
)

const (
	sp1               = kitui.Sp1
	sp2               = kitui.Sp2
	sp3               = kitui.Sp3
	sp4               = kitui.Sp4
	sp5               = kitui.Sp5
	sp6               = kitui.Sp6
	sp8               = kitui.Sp8
	radius            = kitui.Radius
	radiusSmall       = kitui.RadiusSmall
	rowHeight2        = kitui.RowHeight2
	fsBody            = kitui.FSBody
	fsCaption         = kitui.FSCaption
	fsFootnote        = kitui.FSFootnote
	homeBody          = kitui.RoleBody
	homeHeading       = kitui.RoleHeading
	homeReadableMeta  = kitui.RoleReadableMeta
	homeMeta          = kitui.RoleMeta
	homeAction        = kitui.RoleAction
	homeStatValue     = kitui.RoleStatValue
	homeStatUnit      = kitui.RoleStatUnit
	homeActivityTitle = kitui.RoleActivityTitle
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
	r := []rune(name)
	if len(r) <= 10 {
		return name
	}
	return string(r[:4]) + "…" + string(r[len(r)-5:])
}

func KnowledgePreview(title string) string {
	// A source excerpt, not a newly inferred conclusion. Full text stays in
	// the existing reader; no model call or stored-content rewrite is needed.
	return strings.Join(strings.Fields(title), " ")
}

// Static placeholders match the final row geometry without shifting layout on swap.
func loadingRows(c *ui.Context, tok *kitui.Tokens, label string, compact bool) {
	count, lines := 5, 2
	if compact {
		count, lines = 4, 1
	}
	ui.Column(c).FillWidth().Label(label).Padding(sp1, sp2).Children(func() {
		kitui.SkeletonGroup(c, tok, count, lines, !compact, false)
	})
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
