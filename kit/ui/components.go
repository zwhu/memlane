package ui

import (
	"fmt"
	"strings"

	mygoui "github.com/egoist/mygo/ui"
)

const (
	PathOverview      = `<rect x="3" y="3" width="6" height="6" rx="1.5"/><rect x="11" y="3" width="6" height="6" rx="1.5"/><rect x="3" y="11" width="6" height="6" rx="1.5"/><rect x="11" y="11" width="6" height="6" rx="1.5"/>`
	PathCommon        = `<path d="M5 3.5h10a1 1 0 0 1 1 1v12l-6-3.2-6 3.2v-12a1 1 0 0 1 1-1z"/>`
	PathProfile       = `<circle cx="10" cy="7" r="3.25"/><path d="M4 16.5c.8-2.9 3.2-4.5 6-4.5s5.2 1.6 6 4.5z"/>`
	PathFolder        = `<path d="M2.75 5.5a1.5 1.5 0 0 1 1.5-1.5h3.4l1.6 1.75h6.5a1.5 1.5 0 0 1 1.5 1.5v7.25a1.5 1.5 0 0 1-1.5 1.5H4.25a1.5 1.5 0 0 1-1.5-1.5z"/>`
	PathSettings      = `<circle cx="10" cy="10" r="2.5"/><path d="M10 3.25a1.2 1.2 0 0 1 1.15.88l.23.82a5.2 5.2 0 0 1 1.25.52l.74-.41a1.2 1.2 0 0 1 1.43.2l.82.82a1.2 1.2 0 0 1 .2 1.43l-.41.74c.23.4.4.82.52 1.25l.82.23a1.2 1.2 0 0 1 .88 1.15v1.16a1.2 1.2 0 0 1-.88 1.15l-.82.23a5.2 5.2 0 0 1-.52 1.25l.41.74a1.2 1.2 0 0 1-.2 1.43l-.82.82a1.2 1.2 0 0 1-1.43.2l-.74-.41a5.2 5.2 0 0 1-1.25.52l-.23.82a1.2 1.2 0 0 1-1.15.88H9.42a1.2 1.2 0 0 1-1.15-.88l-.23-.82a5.2 5.2 0 0 1-1.25-.52l-.74.41a1.2 1.2 0 0 1-1.43-.2l-.82-.82a1.2 1.2 0 0 1-.2-1.43l.41-.74a5.2 5.2 0 0 1-.52-1.25l-.82-.23a1.2 1.2 0 0 1-.88-1.15V9.42a1.2 1.2 0 0 1 .88-1.15l.82-.23c.12-.43.29-.85.52-1.25l-.41-.74a1.2 1.2 0 0 1 .2-1.43l.82-.82a1.2 1.2 0 0 1 1.43-.2l.74.41c.4-.23.82-.4 1.25-.52l.23-.82a1.2 1.2 0 0 1 1.15-.88z" transform="translate(-0.2 -0.2) scale(0.96)"/>`
	PathSettingsSolid = `<path fill-rule="evenodd" clip-rule="evenodd" d="M9.42 3.05a1.2 1.2 0 0 0-1.15.88l-.23.82c-.43.12-.85.29-1.25.52l-.74-.41a1.2 1.2 0 0 0-1.43.2l-.82.82a1.2 1.2 0 0 0-.2 1.43l.41.74c-.23.4-.4.82-.52 1.25l-.82.23a1.2 1.2 0 0 0-.88 1.15v1.16c0 .54.36 1.01.88 1.15l.82.23c.12.43.29.85.52 1.25l-.41.74a1.2 1.2 0 0 0 .2 1.43l.82.82a1.2 1.2 0 0 0 1.43.2l.74-.41c.4.23.82.4 1.25.52l.23.82a1.2 1.2 0 0 0 1.15.88h1.16a1.2 1.2 0 0 0 1.15-.88l.23-.82c.43-.12.85-.29 1.25-.52l.74.41a1.2 1.2 0 0 0 1.43-.2l.82-.82a1.2 1.2 0 0 0 .2-1.43l-.41-.74c.23-.4.4-.82.52-1.25l.82-.23a1.2 1.2 0 0 0 .88-1.15v-1.16a1.2 1.2 0 0 0-.88-1.15l-.82-.23a5.2 5.2 0 0 0-.52-1.25l.41-.74a1.2 1.2 0 0 0-.2-1.43l-.82-.82a1.2 1.2 0 0 0-1.43-.2l-.74.41a5.2 5.2 0 0 0-1.25-.52l-.23-.82a1.2 1.2 0 0 0-1.15-.88H9.42ZM10 12.75a2.75 2.75 0 1 0 0-5.5 2.75 2.75 0 0 0 0 5.5Z"/>`
)

func SolidSVG(color, paths string) *mygoui.SVG {
	return mygoui.MustParseSVG([]byte(fmt.Sprintf(
		`<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 20 20" fill="%s" stroke="%s" stroke-width="1.5" stroke-linecap="round" stroke-linejoin="round">%s</svg>`,
		color, color, paths,
	)))
}

func EvenOddSolidSVG(color, paths string) *mygoui.SVG {
	return mygoui.MustParseSVG([]byte(fmt.Sprintf(
		`<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 20 20" fill="%s">%s</svg>`,
		color, paths,
	)))
}

func HomeSVG(paths string) *mygoui.SVG {
	return mygoui.MustParseSVG([]byte(`<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.75" stroke-linecap="round" stroke-linejoin="round">` + paths + `</svg>`))
}

func MonoIcon(paths string) *mygoui.SVG { return HomeSVG(paths) }

func IconSVG(paths string) *mygoui.SVG {
	return mygoui.MustParseSVG([]byte(`<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 20 20" fill="none" stroke="currentColor" stroke-width="1.7" stroke-linecap="round" stroke-linejoin="round">` + paths + `</svg>`))
}

var (
	IconOverview  = IconSVG(PathOverview)
	IconCommon    = IconSVG(PathCommon)
	IconProfile   = IconSVG(PathProfile)
	IconFolder    = IconSVG(PathFolder)
	IconSettings  = IconSVG(PathSettings)
	IconSearch    = IconSVG(`<circle cx="9" cy="9" r="5.25"/><path d="M13 13l3.5 3.5"/>`)
	IconChev      = IconSVG(`<path d="M8 5l5 5-5 5"/>`)
	IconDown      = IconSVG(`<path d="M5 8l5 5 5-5"/>`)
	IconDoc       = IconSVG(`<path d="M5.5 2.75h6l3.5 3.5v11h-9.5z M11.5 2.75v3.5H15 M8 10h5M8 13h4"/>`)
	IconCopy      = IconSVG(`<rect x="7" y="7" width="9.5" height="9.5" rx="1.5"/><path d="M13 7V4.75a1.5 1.5 0 0 0-1.5-1.5H4.75a1.5 1.5 0 0 0-1.5 1.5v6.75a1.5 1.5 0 0 0 1.5 1.5H7"/>`)
	IconClose     = IconSVG(`<path d="M5 5l10 10M15 5L5 15"/>`)
	IconRecall    = IconSVG(`<path d="M4 10a6 6 0 1 0 1.8-4.3M4 3.5v3h3"/>`)
	IconInfo      = IconSVG(`<circle cx="10" cy="10" r="7"/><path d="M10 9v5M10 6.5v.01"/>`)
	IconCheck     = IconSVG(`<path d="M4.5 10.5l3.5 3.5 7.5-8"/>`)
	IconRefresh   = IconSVG(`<path d="M16 10a6 6 0 1 1-1.6-4.1M16 4v3.5h-3.5"/>`)
	IconPlus      = IconSVG(`<path d="M10 4.5v11M4.5 10h11"/>`)
	IconRefresh24 = HomeSVG(`<path d="M20 9a8 8 0 1 0 0 6M20 3v6h-6"/>`)
	IconCopy24    = HomeSVG(`<path d="M8 8h12v13H8zM4 16V3h12"/>`)
)

func CategoryChip(c *mygoui.Context, tok *Tokens, label, tooltip string) mygoui.Element {
	return mygoui.Text(c, label).Font(FontUI).FontSize(FSCaption).FontWeight(400).SingleLine().Shrink(0).Tooltip(tooltip).Padding(Sp1, Sp2).Radius(RadiusSmall).Background(tok.ChipBg).TextColor(tok.Text2)
}

func AccentChip(c *mygoui.Context, tok *Tokens, label, tip string) mygoui.Element {
	el := mygoui.Text(c, label).Font(FontUI).FontSize(FSCaption).FontWeight(500).SingleLine().Shrink(0).Padding(Sp1, Sp2).Radius(RadiusSmall).Background(tok.AccentSoft).TextColor(tok.Accent)
	if tip != "" {
		el.Tooltip(tip)
	}
	return el
}

func RecallChip(c *mygoui.Context, tok *Tokens, label, tip string, count int) mygoui.Element {
	if count > 0 {
		return mygoui.Row(c).AlignItems(mygoui.Center).Gap(Sp1).Padding(Sp1, Sp2).Radius(RadiusSmall).Background(tok.AccentSoft).Tooltip(tip).Shrink(0).Children(func() {
			mygoui.Icon(c, IconRecall).FontSize(12).TextColor(tok.Accent).Shrink(0)
			mygoui.Text(c, label).Font(FontUI).FontSize(FSCaption).FontWeight(500).FontFeatures("tnum").TextColor(tok.Accent).SingleLine()
		})
	}
	return mygoui.Text(c, label).Font(FontUI).FontSize(FSCaption).FontWeight(400).FontFeatures("tnum").TextColor(tok.Text4).SingleLine().Tooltip(tip).Shrink(0)
}

func Switch(c *mygoui.Context, tok *Tokens, key string, on *bool, label string, onChange func()) mygoui.Element {
	btn := mygoui.ButtonBase(c.Key(key)).Role(mygoui.RoleSwitch).Label(label).
		Cursor(mygoui.CursorPointer).Height(28).Padding(0, 0).Gap(Sp2).
		AlignItems(mygoui.Center).Background(mygoui.Transparent).BorderWidth(0).Shrink(0)
	target, trackTarget, textColor := float32(0), tok.BorderStrong, tok.Text2
	if *on {
		target, trackTarget, textColor = 10, tok.Accent, tok.Text1
	}
	knobX, trackColor := btn.Spring("knob-x", target, Bouncy.Spring), btn.AnimateColor("track-bg", trackTarget, Fast)
	btn.Children(func() {
		mygoui.Box(c).Size(26, 16).Radius(8).Background(trackColor).Shrink(0).DrawOver(func(p *mygoui.Painter, r mygoui.Rect) {
			p.Fill(mygoui.Rect{X: r.X + 2 + knobX, Y: r.Y + 2, W: 12, H: 12}, tok.OnAccent, 6)
		})
		if label != "" {
			mygoui.Text(c, label).Font(FontUI).FontSize(FSFootnote).FontWeight(400).TextColor(textColor).SingleLine()
		}
	}).OnClick(func() {
		*on = !*on
		if onChange != nil {
			onChange()
		}
	})
	return btn
}

func DropdownButton(c *mygoui.Context, tok *Tokens, key, label, prefix, value string, active bool) mygoui.Element {
	b := mygoui.ButtonBase(c.Key(key)).Role(mygoui.RoleButton).Label(label).
		Cursor(mygoui.CursorPointer).Height(28).Padding(0, Sp2).Gap(Sp1).
		Radius(Radius).AlignItems(mygoui.Center).Shrink(0)
	borderColor, bgNormal, valColor := tok.BorderStrong, mygoui.Transparent, tok.Text1
	if active {
		borderColor, bgNormal, valColor = tok.Accent, tok.AccentSofter, tok.Accent
	}
	b.Border(1, borderColor).Background(HoverColor(b, "dd-bg", bgNormal, tok.Hover))
	ButtonPress(b, 0.97)
	b.Children(func() {
		if prefix != "" {
			mygoui.Text(c, prefix).Font(FontUI).FontSize(FSFootnote).FontWeight(400).TextColor(tok.Text3).SingleLine()
		}
		mygoui.Text(c, value).Font(FontUI).FontSize(FSFootnote).FontWeight(400).TextColor(valColor).SingleLine()
		mygoui.Icon(c, IconDown).FontSize(12).TextColor(tok.Text3).Shrink(0)
	})
	return b
}

func OutlineButton(c *mygoui.Context, tok *Tokens, label string, icon *mygoui.SVG, fn func()) mygoui.Element {
	return actionButton(c, label, icon, fn, actionButtonStyle{
		bgKey: "btn-bg", height: 28, padX: Sp3, gap: Sp2, fontSize: FSFootnote, weight: 400, iconSize: 14,
		bgNormal: mygoui.Transparent, bgHover: tok.Hover, border: tok.BorderStrong, hasBorder: true,
		textColor: tok.Text1, iconColor: tok.Text2,
	})
}

func PrimaryButton(c *mygoui.Context, tok *Tokens, label string, fn func()) mygoui.Element {
	return actionButton(c, label, nil, fn, actionButtonStyle{
		bgKey: "pbtn-bg", height: 28, padX: Sp3, gap: Sp2, fontSize: FSFootnote, weight: 500,
		bgNormal: tok.Accent, bgHover: tok.AccentHover, textColor: tok.OnAccent,
	})
}

func horizontalIndicatorKey(kind, key string, labels []string) string {
	if key == "" {
		return ""
	}
	return kind + "|" + key + "|" + strings.Join(labels, "\x00")
}

func UnderlineTabs(c *mygoui.Context, tok *Tokens, key, label string, selected *int, labels []string, onChange func()) mygoui.Element {
	return UnderlineTabsWithReselect(c, tok, key, label, selected, labels, onChange, nil)
}

func UnderlineTabsWithReselect(c *mygoui.Context, tok *Tokens, key, label string, selected *int, labels []string, onChange func(), onReselect func(int)) mygoui.Element {
	tabH := ListHeaderH - 1
	parts := mygoui.TabsBase(c.Key(key), selected, len(labels))
	list := parts.List.Label(label).Height(tabH).Gap(Sp5).AlignItems(mygoui.Stretch).Shrink(0)
	var activeTab mygoui.Element
	anyInteractive := list.Hovered()
	list.Children(func() {
		for idx, text := range labels {
			i := idx
			tab := parts.Tab(i).Cursor(mygoui.CursorPointer).Height(tabH).Padding(0, 0).AlignItems(mygoui.Center).FocusRing(false)
			if tab.Hovered() || tab.Focused() {
				anyInteractive = true
			}
			color, weight := tok.Text2, 400
			if i == *selected {
				color, weight, activeTab = tok.Text1, 550, tab
				if onReselect != nil {
					tab.OnClick(func() { onReselect(i) })
				}
			} else if tab.Hovered() {
				color = tok.Text1
			}
			tab.Children(func() {
				mygoui.Text(c, text).Font(FontUI).FontSize(FSBody).FontWeight(weight).TextColor(color).SingleLine()
			})
		}
	})
	cacheKey := horizontalIndicatorKey("tabs", key, labels)
	activeHandle := bindHorizontalIndicatorHandle(c, cacheKey, activeTab)
	curSelected := *selected
	accent := tok.Accent
	fallbackBox, listBox := activeTab.Bounds(), list.Bounds()
	list.DrawOver(func(p *mygoui.Painter, r mygoui.Rect) {
		var activeBox mygoui.Rect
		if activeHandle != nil {
			activeBox = activeHandle.Bounds(c)
		}
		if activeBox.W <= 0 && fallbackBox.W > 0 {
			activeBox = mygoui.Rect{X: r.X + (fallbackBox.X - listBox.X), Y: r.Y, W: fallbackBox.W, H: r.H}
		}
		if activeBox.W <= 0 {
			return
		}
		x, w := stepHorizontalIndicator(c, p, cacheKey, curSelected, activeBox.X-r.X, activeBox.W, anyInteractive)
		if w <= 0 {
			return
		}
		p.Fill(mygoui.Rect{X: r.X + x, Y: r.Y + r.H - 2, W: w, H: 2}, accent, 1)
	})
	list.OnChange(func() {
		if anyInteractive {
			markHorizontalIndicatorInteractive(c, cacheKey)
		}
		if onChange != nil {
			onChange()
		}
	})
	return list
}

func Segmented(c *mygoui.Context, tok *Tokens, key, label string, selected *int, labels []string, onChange func()) mygoui.Element {
	parts := mygoui.SegmentedBase(c.Key(key), selected, len(labels))
	track := parts.Track.Label(label).Padding(Sp1).Radius(Radius).Background(tok.Fill2).AlignItems(mygoui.Center).Shrink(0)
	var activeSeg mygoui.Element
	anyInteractive := track.Hovered()
	track.Children(func() {
		for idx, text := range labels {
			seg := parts.Segment(idx).Cursor(mygoui.CursorPointer).Height(24).Padding(0, Sp3).Radius(RadiusSmall).Background(mygoui.Transparent).BorderWidth(0)
			if seg.Hovered() || seg.Focused() {
				anyInteractive = true
			}
			color, weight := tok.Text2, 400
			if idx == *selected {
				color, weight, activeSeg = tok.Text1, 500, seg
			}
			seg.Children(func() {
				mygoui.Text(c, text).Font(FontUI).FontSize(FSFootnote).FontWeight(weight).TextColor(color).SingleLine()
			})
		}
	})
	cacheKey := horizontalIndicatorKey("seg", key, labels)
	activeHandle := bindHorizontalIndicatorHandle(c, cacheKey, activeSeg)
	curSelected := *selected
	thumbBg, borderCol, dark := tok.SegThumb, tok.Border, tok.Dark
	fallbackBox, trackBox := activeSeg.Bounds(), track.Bounds()
	track.Draw(func(p *mygoui.Painter, r mygoui.Rect) {
		var activeBox mygoui.Rect
		if activeHandle != nil {
			activeBox = activeHandle.Bounds(c)
		}
		if activeBox.W <= 0 && fallbackBox.W > 0 {
			activeBox = mygoui.Rect{X: r.X + (fallbackBox.X - trackBox.X), Y: r.Y + Sp1, W: fallbackBox.W, H: fallbackBox.H}
		}
		if activeBox.W <= 0 {
			return
		}
		x, w := stepHorizontalIndicator(c, p, cacheKey, curSelected, activeBox.X-r.X, activeBox.W, anyInteractive)
		if w <= 0 {
			return
		}
		thumbH := activeBox.H
		thumbY := activeBox.Y
		if thumbH <= 0 {
			thumbH = 24
			thumbY = r.Y + Sp1
		}
		rect := mygoui.Rect{X: r.X + x, Y: thumbY, W: w, H: thumbH}
		p.Fill(rect, thumbBg, RadiusSmall)
		if !dark {
			p.Stroke(rect, borderCol, RadiusSmall, 1)
		}
	})
	track.OnChange(func() {
		if anyInteractive {
			markHorizontalIndicatorInteractive(c, cacheKey)
		}
		if onChange != nil {
			onChange()
		}
	})
	return track
}

func StripInlineBackticks(s string) string { return strings.ReplaceAll(s, "`", "") }
