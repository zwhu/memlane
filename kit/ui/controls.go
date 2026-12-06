package ui

import (
	"fmt"
	"strings"

	mygoui "github.com/egoist/mygo/ui"
)

type actionButtonStyle struct {
	bgKey                                 string
	height, padX, gap, fontSize, iconSize float32
	weight                                int
	bgNormal, bgHover, border             mygoui.Color
	hasBorder, hoverTextDiff              bool
	textColor, hoverTextColor, iconColor  mygoui.Color
}

func actionButton(c *mygoui.Context, label string, icon *mygoui.SVG, fn func(), st actionButtonStyle) mygoui.Element {
	b := mygoui.ButtonBase(c).Role(mygoui.RoleButton).Label(label).
		Cursor(mygoui.CursorPointer).Height(st.height).Padding(0, st.padX).Gap(st.gap).
		Radius(Radius).AlignItems(mygoui.Center).Shrink(0)
	if st.hasBorder {
		b.Border(1, st.border)
	} else {
		b.BorderWidth(0)
	}
	b.Background(HoverColor(b, st.bgKey, st.bgNormal, st.bgHover))
	ButtonPress(b, 0.96)
	txtCol, icoCol := st.textColor, st.iconColor
	if st.hoverTextDiff && b.Hovered() {
		txtCol, icoCol = st.hoverTextColor, st.hoverTextColor
	}
	b.Children(func() {
		if icon != nil {
			mygoui.Icon(c, icon).FontSize(st.iconSize).TextColor(icoCol).Shrink(0)
		}
		mygoui.Text(c, label).Font(FontUI).FontSize(st.fontSize).FontWeight(st.weight).TextColor(txtCol).SingleLine()
	})
	if fn != nil {
		b.OnClick(fn)
	}
	return b
}

func elevatedOrTransparent(tok *Tokens) mygoui.Color {
	if !tok.Dark {
		return tok.BgElevated
	}
	return mygoui.Transparent
}

func SmallButton(c *mygoui.Context, tok *Tokens, label string, icon *mygoui.SVG, fn func()) mygoui.Element {
	return actionButton(c, label, icon, fn, actionButtonStyle{
		bgKey: "sbtn-bg", height: 24, padX: Sp2, gap: Sp1, fontSize: FSCaption, weight: 500, iconSize: 12,
		bgNormal: elevatedOrTransparent(tok), bgHover: tok.Hover, border: tok.BorderStrong, hasBorder: true,
		textColor: tok.Text1, iconColor: tok.Text2,
	})
}

func SmallPrimaryButton(c *mygoui.Context, tok *Tokens, label string, fn func()) mygoui.Element {
	return actionButton(c, label, nil, fn, actionButtonStyle{
		bgKey: "spbtn-bg", height: 24, padX: Sp2, gap: Sp1, fontSize: FSCaption, weight: 500,
		bgNormal: tok.Accent, bgHover: tok.AccentHover, textColor: tok.OnAccent,
	})
}

func DangerButton(c *mygoui.Context, tok *Tokens, label string, fn func()) mygoui.Element {
	return actionButton(c, label, nil, fn, actionButtonStyle{
		bgKey: "dbtn-bg", height: 28, padX: Sp3, gap: Sp2, fontSize: FSFootnote, weight: 500,
		bgNormal: tok.Danger, bgHover: tok.Danger.Alpha(0.88), textColor: tok.OnAccent,
	})
}

func DangerOutlineButton(c *mygoui.Context, tok *Tokens, label string, small bool, fn func()) mygoui.Element {
	h, padX, fs := float32(28), Sp3, FSFootnote
	if small {
		h, padX, fs = 24, Sp2, FSCaption
	}
	return actionButton(c, label, nil, fn, actionButtonStyle{
		bgKey: "dobtn-bg", height: h, padX: padX, gap: Sp1, fontSize: fs, weight: 500,
		bgNormal: elevatedOrTransparent(tok), bgHover: tok.Danger.Alpha(0.10), border: tok.Danger, hasBorder: true,
		textColor: tok.Danger,
	})
}

func GhostButton(c *mygoui.Context, tok *Tokens, label string, icon *mygoui.SVG, fn func()) mygoui.Element {
	return actionButton(c, label, icon, fn, actionButtonStyle{
		bgKey: "gbtn-bg", height: 28, padX: Sp2, gap: Sp1, fontSize: FSFootnote, weight: 500, iconSize: 14,
		bgNormal: mygoui.Transparent, bgHover: tok.Hover,
		textColor: tok.Text2, hoverTextColor: tok.Text1, iconColor: tok.Text2, hoverTextDiff: true,
	})
}

func StatusDot(c *mygoui.Context, tok *Tokens, state string) mygoui.Element {
	col := tok.Text4
	switch state {
	case "ok", "ready":
		col = tok.OK
	case "warn", "warning":
		col = tok.Warning
	case "fail", "error", "degraded", "exited":
		col = tok.Danger
	case "run", "running":
		col = tok.Accent
	}
	return mygoui.Box(c).Size(6, 6).Radius(3).Background(col).Shrink(0)
}

func Badge(c *mygoui.Context, tok *Tokens, label, tone string) mygoui.Element {
	bg, fg := tok.Fill2, tok.Text2
	switch tone {
	case "ok":
		bg, fg = tok.OK.Alpha(0.14), tok.OK
	case "accent":
		bg, fg = tok.AccentSoft, tok.Accent
	case "warn":
		bg, fg = tok.Warning.Alpha(0.14), tok.Warning
	case "danger":
		bg, fg = tok.Danger.Alpha(0.12), tok.Danger
	}
	return mygoui.Row(c).Height(20).Padding(0, Sp2).Radius(RadiusSmall).Background(bg).AlignItems(mygoui.Center).Justify(mygoui.Center).Shrink(0).Children(func() {
		mygoui.Text(c, label).Font(FontUI).FontSize(FSCaption).FontWeight(500).FontFeatures("tnum").TextColor(fg).SingleLine()
	})
}

type MenuItem struct {
	Label                        string
	Checked, Disabled, Separator bool
	OnSelect                     func()
}

func BuildMenu(m *mygoui.Menu, items []MenuItem) {
	for _, it := range items {
		if it.Separator {
			m.Separator()
			continue
		}
		item := m.Item(it.Label)
		if it.Checked {
			item.Checked(true)
		}
		if it.Disabled {
			item.Disabled(true)
		}
		if item.Chosen() && it.OnSelect != nil {
			it.OnSelect()
		}
	}
}

// DropdownMenu renders a V4-styled anchored dropdown menu attached to anchor.
// When alignEnd is true, the menu aligns its trailing edge with anchor's
// trailing edge (AnchorBottomEnd -> AnchorTopEnd) so right-aligned triggers
// near pane splitters stay inside their pane instead of overflowing rightward.
func DropdownMenu(c *mygoui.Context, tok *Tokens, anchor mygoui.Element, key string, open *bool, alignEnd bool, items []MenuItem) {
	if open == nil || !*open || len(items) == 0 {
		return
	}
	hasCheck := false
	for _, it := range items {
		if it.Checked {
			hasCheck = true
			break
		}
	}
	panel := mygoui.PopoverBase(keyedCtx(c, key), anchor, open, func(panel mygoui.Element) {
		panel.Role(mygoui.RoleMenu).MinWidth(148).Margin(Sp1, 0, 0, 0).Padding(Sp1).
			Radius(RadiusMenu).Background(tok.BgElevated).Border(1, tok.Border).
			Shadow(0, 6, 20, 0, tok.ShadowLift).Transition(DialogTransition())
		if alignEnd {
			panel.AttachTo(anchor, mygoui.AnchorBottomEnd, mygoui.AnchorTopEnd)
		} else {
			panel.AttachTo(anchor, mygoui.AnchorBottomStart, mygoui.AnchorTopStart)
		}
		for idx, it := range items {
			if it.Separator {
				mygoui.Box(c).FillWidth().Height(1).Margin(Sp1, Sp2).Background(tok.Border).Shrink(0)
				continue
			}
			item := it
			row := mygoui.ButtonBase(c.Key(fmt.Sprintf("%s-item-%d", key, idx))).
				Role(mygoui.RoleMenuItem).Label(item.Label).FillWidth().Height(28).
				Padding(0, Sp2).Gap(Sp2).Radius(RadiusSmall).BorderWidth(0).
				AlignItems(mygoui.Center).Justify(mygoui.Start).Disabled(item.Disabled)
			if !item.Disabled {
				row.Cursor(mygoui.CursorPointer).Background(HoverColor(row, "dm-bg", mygoui.Transparent, tok.Hover))
			} else {
				row.Background(mygoui.Transparent)
			}
			txtCol, weight := tok.Text1, 400
			if item.Checked {
				weight = 500
			}
			if item.Disabled {
				txtCol = tok.Text4
			}
			row.Children(func() {
				if hasCheck {
					slot := mygoui.Box(c).Size(14, 14).Shrink(0).AlignItems(mygoui.Center).Justify(mygoui.Center)
					if item.Checked {
						slot.Children(func() {
							mygoui.Icon(c, IconCheck).FontSize(12).TextColor(tok.Accent)
						})
					}
				}
				mygoui.Text(c, item.Label).Font(FontUI).FontSize(FSFootnote).FontWeight(weight).TextColor(txtCol).SingleLine()
			})
			if !item.Disabled {
				row.OnClick(func() {
					*open = false
					if item.OnSelect != nil {
						item.OnSelect()
					}
				})
			}
		}
	})
	_ = panel
}

type SelectOption struct{ Value, Label string }

func Select(c *mygoui.Context, tok *Tokens, key, label, value string, options []SelectOption, disabled, errState bool, onSelect func(value string)) mygoui.Element {
	display := value
	for _, opt := range options {
		if opt.Value == value {
			display = opt.Label
			break
		}
	}
	borderCol := tok.BorderStrong
	if errState {
		borderCol = tok.Danger
	}
	btn := mygoui.ButtonBase(c.Key(key)).Role(mygoui.RoleButton).Label(label).
		Cursor(mygoui.CursorPointer).Height(28).MinWidth(96).Padding(0, Sp2).Gap(Sp2).
		Radius(Radius).Border(1, borderCol).AlignItems(mygoui.Center).Justify(mygoui.SpaceBetween).
		Shrink(0).Disabled(disabled)
	btn.Background(HoverColor(btn, "v4-sel-bg", elevatedOrTransparent(tok), tok.Hover))
	ButtonPress(btn, 0.97)
	btn.Children(func() {
		mygoui.Text(c, display).Font(FontUI).FontSize(FSFootnote).FontWeight(400).TextColor(tok.Text1).SingleLine()
		mygoui.Icon(c, IconDown).FontSize(12).TextColor(tok.Text3).Shrink(0)
	})
	if !disabled {
		btn.PopoverMenuButton(func(m *mygoui.Menu) {
			items := make([]MenuItem, 0, len(options))
			for _, opt := range options {
				v := opt.Value
				items = append(items, MenuItem{Label: opt.Label, Checked: v == value, OnSelect: func() {
					if v != value && onSelect != nil {
						onSelect(v)
					}
				}})
			}
			BuildMenu(m, items)
		})
	}
	return btn
}

func SkeletonRow(c *mygoui.Context, tok *Tokens, lines int, avatar, rightPill bool) mygoui.Element {
	minH, padV := float32(44), Sp2
	if lines > 1 {
		minH, padV = 54, Sp3
	}
	return mygoui.Row(c).FillWidth().MinHeight(minH).Padding(padV, Sp4).Gap(Sp3).AlignItems(mygoui.Center).Children(func() {
		if avatar {
			SkeletonBar(c, tok, 20, 20, RadiusSmall)
		}
		mygoui.Column(c).Grow(1).MinWidth(0).Gap(Sp2).Children(func() {
			SkeletonBar(c, tok, 160, 11, RadiusSmall)
			if lines > 1 {
				SkeletonBar(c, tok, 260, 9, RadiusSmall)
			}
		})
		if rightPill {
			SkeletonBar(c, tok, 72, 20, Radius)
		}
	})
}

func SkeletonGroup(c *mygoui.Context, tok *Tokens, count, lines int, avatar, rightPill bool) mygoui.Element {
	return mygoui.Column(c).FillWidth().Gap(1).Dividers(1, tok.Border).Children(func() {
		for i := 0; i < count; i++ {
			SkeletonRow(c, tok, lines, avatar, rightPill)
		}
	})
}

func TextButton(c *mygoui.Context, tok *Tokens, label string, fn func()) mygoui.Element {
	title := strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(label), "›"))
	b := mygoui.ButtonBase(c).Role(mygoui.RoleButton).Label(label).Height(24).MinHeight(24).
		Padding(0, 4).Gap(4).Radius(RadiusSmall).FontSize(FSFootnote).TextColor(tok.Accent).
		AlignItems(mygoui.Center).Cursor(mygoui.CursorPointer)
	b.Background(HoverColor(b, "link-bg", mygoui.Transparent, tok.AccentSofter))
	b.Children(func() {
		mygoui.Text(c, title).SingleLine()
		mygoui.Icon(c, IconChev).FontSize(11).Shrink(0)
	})
	if fn != nil {
		b.OnClick(fn)
	}
	return b
}

func SmallIconAction(c *mygoui.Context, tok *Tokens, label string, icon *mygoui.SVG, fn func()) mygoui.Element {
	return mygoui.Button(c, "").Label(label).Tooltip(label).Cursor(mygoui.CursorPointer).
		Width(IconBox).MinWidth(IconBox).Height(IconBox).MinHeight(IconBox).Shrink(0).
		Padding(Sp1).Gap(0).Radius(RadiusSmall).BorderWidth(0).Background(mygoui.Transparent).
		Children(func() { mygoui.Icon(c, icon).FontSize(14).TextColor(tok.Accent) }).OnClick(fn)
}

func HoverCopyAction(c *mygoui.Context, tok *Tokens, row mygoui.Element, icon *mygoui.SVG, label string, fn func()) mygoui.Element {
	b := SmallIconAction(c, tok, label, icon, fn)
	if !row.Hovered() && !row.FocusWithin() {
		b.Opacity(0)
	}
	return b
}

func CopyableText(c *mygoui.Context, tok *Tokens, display, raw, label string, role TextRole, copyIcon *mygoui.SVG, fn func()) mygoui.Element {
	row := mygoui.Row(c).MinWidth(0).AlignItems(mygoui.Center).Gap(4)
	return row.Children(func() {
		Text(c, tok, display, role).MinWidth(0).SingleLine().Tooltip(raw)
		HoverCopyAction(c, tok, row, copyIcon, label, fn)
	})
}

func RefreshAction(c *mygoui.Context, tok *Tokens, label string, fn func()) mygoui.Element {
	return SmallIconAction(c, tok, label, IconRefresh24, fn)
}

func IntentReveal(c *mygoui.Context, host mygoui.Element, content func()) mygoui.Element {
	row := mygoui.Row(c).AlignItems(mygoui.Center).Gap(Sp2).Shrink(0).Children(content)
	if !host.Hovered() && !host.FocusWithin() {
		row.Opacity(0)
	}
	return row
}
