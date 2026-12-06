package ui

import (
	mygoui "github.com/egoist/mygo/ui"
)

// GroupWrap centers configuration groups within the V4 680px reading column.
func GroupWrap(c *mygoui.Context, content func()) mygoui.Element {
	return mygoui.Column(c).FillWidth().MaxWidth(ReaderMaxW).AlignSelf(mygoui.Center).Gap(Sp8).Children(content)
}

func groupHeader(c *mygoui.Context, tok *Tokens, title, desc string, actions func()) {
	if title == "" && desc == "" && actions == nil {
		return
	}
	mygoui.Row(c).FillWidth().Padding(0, Sp1, Sp2, Sp1).Gap(Sp2).AlignItems(mygoui.Center).Children(func() {
		if title != "" {
			mygoui.Text(c, title).Font(FontUI).FontSize(FSBody).FontWeight(600).TextColor(tok.Text1).SingleLine()
		}
		if desc != "" && actions == nil {
			mygoui.Spacer(c)
			mygoui.Text(c, desc).Font(FontUI).FontSize(FSCaption).FontWeight(400).TextColor(tok.Text3).SingleLine()
		} else if desc != "" {
			mygoui.Text(c, desc).Font(FontUI).FontSize(FSCaption).FontWeight(400).TextColor(tok.Text3).SingleLine()
			mygoui.Spacer(c)
		} else if actions != nil {
			mygoui.Spacer(c)
		}
		if actions != nil {
			mygoui.Row(c).AlignItems(mygoui.Center).Gap(Sp2).Shrink(0).Children(actions)
		}
	})
}

// Group renders a macOS inset-grouped V4 section: primary Text1 heading on top,
// subtle Fill1 rounded container with hairline dividers strictly between rows.
func Group(c *mygoui.Context, tok *Tokens, title, desc string, actions func(), rows func()) mygoui.Element {
	return mygoui.Column(c).FillWidth().Gap(0).Children(func() {
		groupHeader(c, tok, title, desc, actions)
		GroupBox(c, tok, rows)
	})
}

// GroupBox renders a single-layer V4 Fill1 rounded container with 1px hairline
// dividers strictly between adjacent rows (no outer header, no nested cards).
func GroupBox(c *mygoui.Context, tok *Tokens, rows func()) mygoui.Element {
	return mygoui.Column(c).FillWidth().Gap(1).Dividers(1, tok.Border).
		Background(tok.Fill1).Border(1, tok.Border).Radius(RadiusCard).
		Clip().Children(rows)
}

// SectionCard renders a single-layer V4 Fill1 padded container with optional
// header title, description and actions for form sections and dialogs.
func SectionCard(c *mygoui.Context, tok *Tokens, key, title, desc string, actions func(), body func()) mygoui.Element {
	ctx := c
	if key != "" {
		ctx = c.Key(key)
	}
	return mygoui.Column(ctx).FillWidth().Gap(0).Children(func() {
		groupHeader(c, tok, title, desc, actions)
		mygoui.Column(c).FillWidth().Padding(Sp4).Gap(Sp3).
			Background(tok.Fill1).Border(1, tok.Border).Radius(RadiusCard).
			Children(body)
	})
}

// RowOptions configures a single hairline-separated row inside Group.
type RowOptions struct {
	Key         string
	Title       string
	TitleExtra  func()
	Desc        string
	DescMono    bool
	DescExtra   func()
	Error       string
	Value       string
	ValueMono   bool
	ValueColor  mygoui.Color
	Leading     func()
	Control     func()
	Clickable   bool
	Chevron     bool
	HideChevron bool
	Disabled    bool
	NoBorder    bool
	Label       string
	Tooltip     string
	OnClick     func()
}

// Row renders a 32px single-line or 52px double-line V4 settings row.
func Row(c *mygoui.Context, tok *Tokens, opts RowOptions) mygoui.Element {
	ctx := c
	if opts.Key != "" {
		ctx = c.Key(opts.Key)
	}
	double := opts.Desc != "" || opts.DescExtra != nil || opts.Error != ""
	minH := RowHeight1
	padV := Sp2
	colGap := Sp1
	if double {
		minH = 52
		padV = Sp3
		colGap = Sp1
	}
	showChevron := (opts.Clickable || opts.Chevron) && !opts.HideChevron

	buildContent := func(hovered bool) {
		if opts.Leading != nil {
			mygoui.Row(c).Shrink(0).AlignItems(mygoui.Center).Justify(mygoui.Center).Children(opts.Leading)
		}
		mygoui.Column(c).Grow(1).MinWidth(0).Gap(colGap).Children(func() {
			if opts.Title != "" || opts.TitleExtra != nil {
				mygoui.Row(c).FillWidth().AlignItems(mygoui.Center).Gap(Sp2).Children(func() {
					if opts.Title != "" {
						mygoui.Text(c, opts.Title).Font(FontUI).FontSize(FSBody).FontWeight(500).TextColor(tok.Text1).LineHeight(1.4)
					}
					if opts.TitleExtra != nil {
						opts.TitleExtra()
					}
				})
			}
			if opts.Desc != "" {
				t := mygoui.Text(c, opts.Desc).FillWidth().MinWidth(0).FontSize(FSFootnote).FontWeight(400).TextColor(tok.Text3).LineHeight(1.45)
				if opts.DescMono {
					t.Font(FontMono).FontSize(FSCaption).FontFeatures("tnum")
				} else {
					t.Font(FontUI)
				}
			}
			if opts.DescExtra != nil {
				opts.DescExtra()
			}
			if opts.Error != "" {
				mygoui.Text(c, opts.Error).FillWidth().MinWidth(0).Font(FontUI).FontSize(FSCaption).FontWeight(400).TextColor(tok.Danger).LineHeight(1.4)
			}
		})
		if opts.Value != "" || opts.Control != nil || showChevron {
			mygoui.Row(c).Shrink(0).AlignItems(mygoui.Center).Gap(Sp2).Children(func() {
				if opts.Value != "" {
					vc := tok.Text2
					if opts.ValueColor.A > 0 {
						vc = opts.ValueColor
					}
					vt := mygoui.Text(c, opts.Value).FontSize(FSFootnote).FontWeight(400).FontFeatures("tnum").TextColor(vc).SingleLine()
					if opts.ValueMono {
						vt.Font(FontMono).FontSize(FSCaption)
					} else {
						vt.Font(FontUI)
					}
				}
				if opts.Control != nil {
					opts.Control()
				}
				if showChevron {
					chevColor := tok.Text4
					if hovered {
						chevColor = tok.Text2
					}
					mygoui.Icon(c, IconChev).FontSize(14).TextColor(chevColor).Shrink(0)
				}
			})
		}
	}

	if opts.Clickable {
		label := opts.Label
		if label == "" {
			label = opts.Title
		}
		btn := mygoui.ButtonBase(ctx).Role(mygoui.RoleButton).Label(label).
			FillWidth().MinHeight(minH).Padding(padV, Sp4).Gap(Sp3).
			AlignItems(mygoui.Center).Justify(mygoui.Start).Radius(0).
			Cursor(mygoui.CursorPointer).Disabled(opts.Disabled)
		if opts.Tooltip != "" {
			btn.Tooltip(opts.Tooltip)
		}
		hovered := btn.Hovered()
		btn.Background(HoverColor(btn, "v4-row-bg", mygoui.Transparent, tok.Hover))
		ButtonPress(btn, 0.995)
		btn.Children(func() { buildContent(hovered) })
		if opts.OnClick != nil {
			btn.OnClick(opts.OnClick)
		}
		return btn
	}

	row := mygoui.Row(ctx).FillWidth().MinHeight(minH).Padding(padV, Sp4).Gap(Sp3).
		AlignItems(mygoui.Center)
	if opts.Label != "" {
		row.Label(opts.Label)
	}
	if opts.Tooltip != "" {
		row.Tooltip(opts.Tooltip)
	}
	row.Children(func() { buildContent(false) })
	return row
}
