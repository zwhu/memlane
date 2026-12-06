package ui

import (
	"fmt"
	"strings"
	"sync"

	mygoui "github.com/egoist/mygo/ui"
)

const (
	PathOverview = `<rect x="3" y="3" width="6" height="6" rx="1.5"/><rect x="11" y="3" width="6" height="6" rx="1.5"/><rect x="3" y="11" width="6" height="6" rx="1.5"/><rect x="11" y="11" width="6" height="6" rx="1.5"/>`
	PathCommon   = `<path d="M5 3.5h10a1 1 0 0 1 1 1v12l-6-3.2-6 3.2v-12a1 1 0 0 1 1-1z"/>`
	PathProfile  = `<circle cx="10" cy="7" r="3.25"/><path d="M4 16.5c.8-2.9 3.2-4.5 6-4.5s5.2 1.6 6 4.5z"/>`
	PathFolder   = `<path d="M2.75 5.5a1.5 1.5 0 0 1 1.5-1.5h3.4l1.6 1.75h6.5a1.5 1.5 0 0 1 1.5 1.5v7.25a1.5 1.5 0 0 1-1.5 1.5H4.25a1.5 1.5 0 0 1-1.5-1.5z"/>`
)

func SolidSVG(color, paths string) *mygoui.SVG {
	return mygoui.MustParseSVG([]byte(fmt.Sprintf(
		`<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 24 24" fill="%s" stroke="%s" stroke-width="1.5" stroke-linecap="round" stroke-linejoin="round"><g transform="translate(2 2)">%s</g></svg>`,
		color, color, paths,
	)))
}

func HomeSVG(paths string) *mygoui.SVG {
	return mygoui.MustParseSVG([]byte(`<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.5" stroke-linecap="round" stroke-linejoin="round">` + paths + `</svg>`))
}

func MonoIcon(paths string) *mygoui.SVG { return HomeSVG(paths) }

func IconSVG(paths string) *mygoui.SVG {
	return HomeSVG(`<g transform="translate(2 2)">` + paths + `</g>`)
}

var (
	IconOverview  = IconSVG(PathOverview)
	IconCommon    = IconSVG(PathCommon)
	IconProfile   = IconSVG(PathProfile)
	IconFolder    = IconSVG(PathFolder)
	IconSettings  = IconSVG(`<circle cx="10" cy="10" r="2.5"/><path d="M10 3.25a1.2 1.2 0 0 1 1.15.88l.23.82a5.2 5.2 0 0 1 1.25.52l.74-.41a1.2 1.2 0 0 1 1.43.2l.82.82a1.2 1.2 0 0 1 .2 1.43l-.41.74c.23.4.4.82.52 1.25l.82.23a1.2 1.2 0 0 1 .88 1.15v1.16a1.2 1.2 0 0 1-.88 1.15l-.82.23a5.2 5.2 0 0 1-.52 1.25l.41.74a1.2 1.2 0 0 1-.2 1.43l-.82.82a1.2 1.2 0 0 1-1.43.2l-.74-.41a5.2 5.2 0 0 1-1.25.52l-.23.82a1.2 1.2 0 0 1-1.15.88H9.42a1.2 1.2 0 0 1-1.15-.88l-.23-.82a5.2 5.2 0 0 1-1.25-.52l-.74.41a1.2 1.2 0 0 1-1.43-.2l-.82-.82a1.2 1.2 0 0 1-.2-1.43l.41-.74a5.2 5.2 0 0 1-.52-1.25l-.82-.23a1.2 1.2 0 0 1-.88-1.15V9.42a1.2 1.2 0 0 1 .88-1.15l.82-.23c.12-.43.29-.85.52-1.25l-.41-.74a1.2 1.2 0 0 1 .2-1.43l.82-.82a1.2 1.2 0 0 1 1.43-.2l.74.41c.4-.23.82-.4 1.25-.52l.23-.82a1.2 1.2 0 0 1 1.15-.88z" transform="translate(-0.2 -0.2) scale(0.96)"/>`)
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
	return mygoui.Text(c, label).Font(FontUI).FontSize(FSCaption).FontWeight(400).SingleLine().Shrink(0).Tooltip(tooltip).Padding(Sp1, Sp2).Radius(RadiusSmall).Background(tok.Fill2).TextColor(tok.Text2)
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

type horizontalIndicatorState struct {
	x, w float32
}

var (
	horizontalIndicatorMu    sync.Mutex
	horizontalIndicatorCache = map[string]horizontalIndicatorState{}
)

func horizontalIndicatorKey(kind, key string, labels []string) string {
	if key == "" {
		return ""
	}
	return kind + "|" + key + "|" + strings.Join(labels, "\x00")
}

func syncHorizontalIndicator(c *mygoui.Context, cacheKey string, bar, container, active mygoui.Element) {
	box, tabBox := container.Bounds(), active.Bounds()
	x, w := tabBox.X-box.X, tabBox.W
	reduce := c != nil && c.Preferences().ReduceMotion
	if w > 0 {
		if cacheKey != "" {
			horizontalIndicatorMu.Lock()
			horizontalIndicatorCache[cacheKey] = horizontalIndicatorState{x: x, w: w}
			horizontalIndicatorMu.Unlock()
		}
		if reduce {
			bar.Width(w).Transform(mygoui.Translation(x, 0))
			return
		}
		bar.Width(w).AnimatePose(mygoui.Pose{X: x, Scale: 1}, Snappy)
		return
	}
	// First frame after mount/remount: Bounds() is not yet measured; request one follow-up frame.
	if c != nil {
		c.Invalidate()
	}
	if cacheKey != "" {
		horizontalIndicatorMu.Lock()
		prev, ok := horizontalIndicatorCache[cacheKey]
		horizontalIndicatorMu.Unlock()
		if ok && prev.w > 0 {
			// Seed at the previous active tab's position so frame 2 animates smoothly from current → next.
			if reduce {
				bar.Width(prev.w).Transform(mygoui.Translation(prev.x, 0))
				return
			}
			bar.Width(prev.w).AnimatePose(mygoui.Pose{X: prev.x, Scale: 1}, Snappy)
			return
		}
	}
	// Brand-new indicator with no prior position: hide until first measured frame instead of sliding from X=0.
	bar.Width(0).Opacity(0)
}

func UnderlineTabs(c *mygoui.Context, tok *Tokens, key, label string, selected *int, labels []string, onChange func()) mygoui.Element {
	tabH := ListHeaderH - 1
	parts := mygoui.TabsBase(c.Key(key), selected, len(labels))
	list := parts.List.Label(label).Height(tabH).Gap(Sp5).AlignItems(mygoui.Stretch).Shrink(0)
	var activeTab, bar mygoui.Element
	list.Children(func() {
		bar = mygoui.Box(c.Key(key + "-bar")).Absolute().Bottom(0).Left(0).Height(2).Radius(1).Background(tok.Accent).PassThrough()
		for idx, text := range labels {
			tab := parts.Tab(idx).Cursor(mygoui.CursorPointer).Height(tabH).Padding(0, 0).AlignItems(mygoui.Center).FocusRing(false)
			color, weight := tok.Text2, 400
			if idx == *selected {
				color, weight, activeTab = tok.Text1, 550, tab
			} else if tab.Hovered() {
				color = tok.Text1
			}
			tab.Children(func() {
				mygoui.Text(c, text).Font(FontUI).FontSize(FSBody).FontWeight(weight).TextColor(color).SingleLine()
			})
		}
	})
	syncHorizontalIndicator(c, horizontalIndicatorKey("tabs", key, labels), bar, list, activeTab)
	if onChange != nil {
		list.OnChange(onChange)
	}
	return list
}

func Segmented(c *mygoui.Context, tok *Tokens, key, label string, selected *int, labels []string, onChange func()) mygoui.Element {
	host := mygoui.Row(c.Key(key + "-host")).Radius(Radius).Background(tok.Fill2).AlignItems(mygoui.Start).Shrink(0)
	var thumb, track, activeSeg mygoui.Element
	host.Children(func() {
		mygoui.Box(c.Key(key+"-bg")).Size(0, 0).Shrink(0).PassThrough().Children(func() {
			thumb = mygoui.Box(c.Key(key+"-thumb")).Margin(Sp1, 0, 0, 0).Height(24).Radius(RadiusSmall).Background(tok.SegThumb).PassThrough()
			if !tok.Dark {
				thumb.Border(1, tok.Border)
			}
		})
		parts := mygoui.SegmentedBase(c.Key(key), selected, len(labels))
		track = parts.Track.Label(label).Padding(Sp1).Radius(Radius).Background(mygoui.Transparent).AlignItems(mygoui.Center).Shrink(0)
		track.Children(func() {
			for idx, text := range labels {
				seg := parts.Segment(idx).Cursor(mygoui.CursorPointer).Height(24).Padding(0, Sp3).Radius(RadiusSmall).Background(mygoui.Transparent).BorderWidth(0)
				color, weight := tok.Text2, 400
				if idx == *selected {
					color, weight, activeSeg = tok.Text1, 500, seg
				}
				seg.Children(func() {
					mygoui.Text(c, text).Font(FontUI).FontSize(FSFootnote).FontWeight(weight).TextColor(color).SingleLine()
				})
			}
		})
	})
	syncHorizontalIndicator(c, horizontalIndicatorKey("seg", key, labels), thumb, track, activeSeg)
	if onChange != nil {
		track.OnChange(onChange)
	}
	return host
}

func StripInlineBackticks(s string) string { return strings.ReplaceAll(s, "`", "") }
