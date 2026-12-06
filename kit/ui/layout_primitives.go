package ui

import mygoui "github.com/egoist/mygo/ui"

func applyFont(el mygoui.Element, mono, tnumOnMono bool, monoSize float32) {
	if mono {
		el.Font(FontMono)
		if monoSize > 0 {
			el.FontSize(monoSize)
		}
		if tnumOnMono {
			el.FontFeatures("tnum")
		}
	} else {
		el.Font(FontUI)
	}
}

// KVRow renders a single horizontal key-value metadata row.
func KVRow(c *mygoui.Context, tok *Tokens, label, value string, mono bool, trailing func()) mygoui.Element {
	return mygoui.Row(c).FillWidth().MinWidth(0).AlignItems(mygoui.Center).Gap(Sp2).Children(func() {
		Text(c, tok, label, RoleMeta).Shrink(0)
		val := mygoui.Text(c, value).FontSize(FSFootnote).TextColor(tok.Text2).SingleLine().MinWidth(0)
		applyFont(val, mono, true, 0)
		if trailing != nil {
			trailing()
		}
	})
}

func selectableButton(c *mygoui.Context, tok *Tokens, key, label string, selected, indicatorActive bool) mygoui.Element {
	btn := mygoui.ButtonBase(keyedCtx(c, key)).Role(mygoui.RoleButton).Label(label).
		Cursor(mygoui.CursorPointer).FillWidth().MinWidth(0).BorderWidth(0).Radius(Radius)
	switch {
	case selected && indicatorActive:
		btn.Background(mygoui.Transparent)
	case selected:
		btn.Background(tok.AccentSoft)
	default:
		btn.Background(HoverColor(btn, key+"-bg", mygoui.Transparent, tok.Hover))
	}
	ButtonPress(btn, 0.99)
	return btn
}

// ListRowOptions configures a selectable horizontal list item row compatible with SyncSpringIndicator.
type ListRowOptions struct {
	Key, Label, Tooltip, Title, Subtitle string
	SubtitleColor                        mygoui.Color
	Leading, TitleSlot, Badges, Trailing func()
	Selected, IndicatorActive, Disabled  bool
	OnClick                              func()
}

// ListRow renders a selectable V4 list row with hover/selected styling compatible with SyncSpringIndicator.
func ListRow(c *mygoui.Context, tok *Tokens, opts ListRowOptions) mygoui.Element {
	label := opts.Label
	if label == "" {
		label = opts.Title
	}
	btn := selectableButton(c, tok, opts.Key, label, opts.Selected, opts.IndicatorActive).
		MinHeight(52).Padding(Sp2).Gap(Sp3).Justify(mygoui.Start).AlignItems(mygoui.Center).Disabled(opts.Disabled)
	if opts.Tooltip != "" {
		btn.Tooltip(opts.Tooltip)
	}
	titleCol, subCol := tok.Text1, tok.Text3
	if opts.Selected {
		titleCol = tok.Accent
	}
	if opts.SubtitleColor.A > 0 {
		subCol = opts.SubtitleColor
	}
	btn.Children(func() {
		if opts.Leading != nil {
			mygoui.Row(c).Shrink(0).AlignItems(mygoui.Center).Children(opts.Leading)
		}
		mygoui.Column(c).Grow(1).MinWidth(0).Gap(Sp1).Children(func() {
			mygoui.Row(c).FillWidth().MinWidth(0).AlignItems(mygoui.Center).Gap(Sp2).Children(func() {
				if opts.TitleSlot != nil {
					opts.TitleSlot()
				} else if opts.Title != "" {
					mygoui.Text(c, opts.Title).Font(FontUI).FontSize(FSBody).FontWeight(500).
						TextColor(titleCol).SingleLine().Grow(1).MinWidth(0)
				}
				if opts.Badges != nil {
					opts.Badges()
				}
			})
			if opts.Subtitle != "" {
				mygoui.Text(c, opts.Subtitle).Font(FontUI).FontSize(FSCaption).FontWeight(400).
					FontFeatures("tnum").TextColor(subCol).SingleLine()
			}
		})
		if opts.Trailing != nil {
			mygoui.Row(c).Shrink(0).AlignItems(mygoui.Center).Gap(Sp2).Children(opts.Trailing)
		}
	})
	if opts.OnClick != nil {
		btn.OnClick(opts.OnClick)
	}
	return btn
}

// MetaListCardOptions configures a vertical reading-list item card with title, meta, badges and trailing slots.
type MetaListCardOptions struct {
	Key, Label, Title, Meta               string
	TitleSlot, MetaSlot, Badges, Trailing func()
	Selected, IndicatorActive             bool
	OnClick                               func() // when nil, renders as a plain Column (e.g. inside ui.List)
}

// MetaListCard renders a V4 reading-list card (Padding Sp3, Gap Sp2, Radius).
func MetaListCard(c *mygoui.Context, tok *Tokens, opts MetaListCardOptions) mygoui.Element {
	body := func() {
		if opts.TitleSlot != nil {
			opts.TitleSlot()
		} else if opts.Title != "" {
			col := tok.Text1
			if opts.Selected {
				col = tok.Accent
			}
			mygoui.Text(c, opts.Title).Font(FontUI).FontSize(FSFootnote).FontWeight(500).LineHeight(1.5).TextColor(col).MaxLines(2)
		}
		if opts.Badges != nil || opts.Meta != "" || opts.MetaSlot != nil || opts.Trailing != nil {
			mygoui.Row(c).FillWidth().MinWidth(0).AlignItems(mygoui.Center).Gap(Sp2).Children(func() {
				mygoui.Row(c).Grow(1).MinWidth(0).Clip().AlignItems(mygoui.Center).Gap(Sp2).Children(func() {
					if opts.Badges != nil {
						opts.Badges()
					}
					if opts.MetaSlot != nil {
						opts.MetaSlot()
					} else if opts.Meta != "" {
						Text(c, tok, opts.Meta, RoleMeta).FontFeatures("tnum").SingleLine().MinWidth(0)
					}
				})
				if opts.Trailing != nil {
					mygoui.Row(c).Shrink(0).AlignItems(mygoui.Center).Gap(Sp2).Children(opts.Trailing)
				}
			})
		}
	}
	if opts.OnClick != nil {
		label := opts.Label
		if label == "" {
			label = opts.Title
		}
		btn := selectableButton(c, tok, opts.Key, label, opts.Selected, opts.IndicatorActive).
			Padding(Sp3).AlignItems(mygoui.Stretch).Justify(mygoui.Start)
		return btn.Children(func() { mygoui.Column(c).FillWidth().MinWidth(0).Gap(Sp2).Children(body) }).OnClick(opts.OnClick)
	}
	col := mygoui.Column(keyedCtx(c, opts.Key)).FillWidth().MinWidth(0).Padding(Sp3).Gap(Sp2).Radius(Radius)
	if opts.Selected && !opts.IndicatorActive {
		col.Background(tok.AccentSoft)
	}
	return col.Children(body)
}

// FormFieldOptions configures a vertical or horizontal labeled form field.
type FormFieldOptions struct {
	Key, Label, Helper, Error string
	Horizontal                bool
	LabelWidth                float32 // defaults to 120 when Horizontal is true
	Control                   func()
}

// FormField renders a labeled vertical or horizontal form field with helper/error text.
func FormField(c *mygoui.Context, tok *Tokens, opts FormFieldOptions) mygoui.Element {
	fieldBody := func() {
		if opts.Control != nil {
			opts.Control()
		}
		if opts.Error != "" {
			Text(c, tok, opts.Error, RoleMeta).TextColor(tok.Danger)
		} else if opts.Helper != "" {
			Text(c, tok, opts.Helper, RoleMeta)
		}
	}
	if opts.Horizontal {
		lw := opts.LabelWidth
		if lw <= 0 {
			lw = 120
		}
		return mygoui.Row(keyedCtx(c, opts.Key)).FillWidth().AlignItems(mygoui.Start).Gap(Sp3).Children(func() {
			if opts.Label != "" {
				mygoui.Text(c, opts.Label).Font(FontUI).FontSize(FSFootnote).FontWeight(500).
					TextColor(tok.Text1).Width(lw).Shrink(0).Padding(Sp1, 0, 0, 0)
			}
			mygoui.Column(c).Grow(1).MinWidth(0).Gap(Sp1).Children(fieldBody)
		})
	}
	return mygoui.Column(keyedCtx(c, opts.Key)).FillWidth().Gap(Sp1).Children(func() {
		if opts.Label != "" {
			mygoui.Text(c, opts.Label).Font(FontUI).FontSize(FSFootnote).FontWeight(500).TextColor(tok.Text1)
		}
		fieldBody()
	})
}

// StatusRowOptions configures a compact status dot + label + trailing metric/action row.
type StatusRowOptions struct {
	Key, State, Label, Metric, Tooltip string
	MetricColor                        mygoui.Color // defaults to tok.Text2 when alpha == 0
	MetricMono                         bool
	Action                             func()
}

// StatusRow renders a compact V4 status row (dot + label + trailing metric/action).
func StatusRow(c *mygoui.Context, tok *Tokens, opts StatusRowOptions) mygoui.Element {
	row := mygoui.Row(keyedCtx(c, opts.Key)).FillWidth().MinHeight(20).AlignItems(mygoui.Center).Gap(Sp2)
	if opts.Tooltip != "" {
		row.Tooltip(opts.Tooltip)
	}
	return row.Children(func() {
		StatusDot(c, tok, opts.State)
		mygoui.Text(c, opts.Label).Font(FontUI).FontSize(FSFootnote).FontWeight(400).TextColor(tok.Text1).SingleLine().MinWidth(0)
		mygoui.Spacer(c)
		if opts.Metric != "" {
			mc := tok.Text2
			if opts.MetricColor.A > 0 {
				mc = opts.MetricColor
			}
			mt := mygoui.Text(c, opts.Metric).FontSize(FSCaption).FontWeight(400).FontFeatures("tnum").TextColor(mc).SingleLine().Shrink(0)
			applyFont(mt, opts.MetricMono, false, 0)
		}
		if opts.Action != nil {
			opts.Action()
		}
	})
}

// MetricRow renders a compact right-aligned label + metric value row with optional trailing slot.
func MetricRow(c *mygoui.Context, tok *Tokens, label, value string, mono bool, trailing func()) mygoui.Element {
	return mygoui.Row(c).FillWidth().MinHeight(20).AlignItems(mygoui.Center).Gap(Sp2).Children(func() {
		Text(c, tok, label, RoleMeta).SingleLine().MinWidth(0)
		mygoui.Spacer(c)
		vt := mygoui.Text(c, value).FontSize(FSCaption).FontWeight(500).FontFeatures("tnum").TextColor(tok.Text1).SingleLine().Shrink(0)
		applyFont(vt, mono, false, 0)
		if trailing != nil {
			trailing()
		}
	})
}
