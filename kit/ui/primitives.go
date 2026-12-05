package ui

import (
	mygoui "github.com/egoist/mygo/ui"
)

// Banner renders a single-layer tinted semantic notice banner ("ok", "warn", "danger", or neutral/accent).
func Banner(c *mygoui.Context, tok *Tokens, key, tone, title, body string, actions func()) mygoui.Element {
	ctx := c
	if key != "" {
		ctx = c.Key(key)
	}
	accent := tok.Accent
	switch tone {
	case "ok":
		accent = tok.OK
	case "warn", "warning":
		accent = tok.Warning
	case "danger", "error":
		accent = tok.Danger
	}
	return mygoui.Column(ctx).FillWidth().Padding(Sp4).Gap(Sp2).
		Radius(Radius).Background(accent.Alpha(0.08)).Border(1, accent.Alpha(0.25)).Children(func() {
		if title != "" {
			Text(c, tok, title, RoleBody).FontWeight(600).TextColor(accent)
		}
		if body != "" {
			Text(c, tok, body, RoleMeta)
		}
		if actions != nil {
			mygoui.Row(c).FillWidth().Gap(Sp2).AlignItems(mygoui.Center).Children(actions)
		}
	})
}

// FieldBlock renders a labeled form field with optional hint and inline error text.
func FieldBlock(c *mygoui.Context, tok *Tokens, label, hint, errText string, input func()) mygoui.Element {
	return mygoui.Column(c).FillWidth().Gap(Sp1).Children(func() {
		if label != "" {
			Text(c, tok, label, RoleBody).FontWeight(500)
		}
		if input != nil {
			input()
		}
		if errText != "" {
			Text(c, tok, errText, RoleMeta).TextColor(tok.Danger)
		} else if hint != "" {
			Text(c, tok, hint, RoleMeta)
		}
	})
}
