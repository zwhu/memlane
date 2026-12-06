package ui

import (
	mygoui "github.com/egoist/mygo/ui"
)

// SpringIndicatorOptions configures SyncSpringIndicatorWithOptions.
type SpringIndicatorOptions struct {
	MatchWidth   bool
	ClipToHost   bool              // fade out when active row is scrolled outside host bounds
	ReduceMotion bool              // caller override; c.Preferences().ReduceMotion is also checked when c != nil
	Animation    *mygoui.Animation // defaults to Snappy when nil
}

// SyncSpringIndicator positions and animates a paint-only spring selection pill
// inside host to track active's bounds without triggering layout relayouts.
func SyncSpringIndicator(ind, host, active mygoui.Element, lastY *float32, matchWidth bool) {
	SyncSpringIndicatorWithOptions(nil, ind, host, active, lastY, SpringIndicatorOptions{MatchWidth: matchWidth})
}

// SyncSpringIndicatorWithOptions positions and animates a paint-only spring
// selection pill inside host, honoring ClipToHost, custom Animation, and ReduceMotion.
func SyncSpringIndicatorWithOptions(c *mygoui.Context, ind, host, active mygoui.Element, lastY *float32, opts SpringIndicatorOptions) {
	hostBox := host.Bounds()
	rowBox := active.Bounds()
	hasActive := rowBox.H > 0 && hostBox.W > 0
	var targetY float32
	if lastY != nil {
		targetY = *lastY
	}
	fade := float32(1)
	if hasActive {
		targetY = rowBox.Y - hostBox.Y
		if lastY != nil {
			*lastY = targetY
		}
		if !opts.ClipToHost || (targetY+rowBox.H >= 0 && targetY <= hostBox.H) {
			fade = 0
		}
		if opts.MatchWidth {
			ind.Width(rowBox.W).Height(rowBox.H)
		} else {
			ind.Height(rowBox.H)
		}
	}
	if opts.ReduceMotion || (c != nil && c.Preferences().ReduceMotion) {
		ind.Transform(mygoui.Translation(0, targetY)).Opacity(1 - fade)
		return
	}
	anim := Snappy
	if opts.Animation != nil {
		anim = *opts.Animation
	}
	ind.AnimatePose(mygoui.Pose{Y: targetY, Scale: 1, Fade: fade}, anim)
}

// AlertBanner renders an inline tone-tinted notice banner with optional action slot.
func AlertBanner(c *mygoui.Context, tok *Tokens, key, tone, title, desc string, action func()) mygoui.Element {
	ctx := c
	if key != "" {
		ctx = c.Key(key)
	}
	bg, border, fg := tok.Fill1, tok.Border, tok.Text1
	switch tone {
	case "ok":
		bg, border, fg = tok.OK.Alpha(0.10), tok.OK.Alpha(0.30), tok.OK
	case "warn", "warning":
		bg, border, fg = tok.Warning.Alpha(0.10), tok.Warning.Alpha(0.30), tok.Warning
	case "danger", "error":
		bg, border, fg = tok.Danger.Alpha(0.10), tok.Danger.Alpha(0.30), tok.Danger
	case "accent":
		bg, border, fg = tok.AccentSofter, tok.Accent.Alpha(0.25), tok.Accent
	}
	return mygoui.Row(ctx).FillWidth().Padding(Sp3, Sp4).Gap(Sp3).AlignItems(mygoui.Center).
		Background(bg).Border(1, border).Radius(Radius).Children(func() {
		mygoui.Column(c).Grow(1).MinWidth(0).Gap(Sp1).Children(func() {
			if title != "" {
				Text(c, tok, title, RoleBody).FontWeight(500).TextColor(fg)
			}
			if desc != "" {
				Text(c, tok, desc, RoleMeta).LineHeight(1.5)
			}
		})
		if action != nil {
			action()
		}
	})
}

// CopyableCodeBox renders a monospace command/snippet box with a one-click copy button.
func CopyableCodeBox(c *mygoui.Context, tok *Tokens, key, code, copyLabel string, onCopied func()) mygoui.Element {
	ctx := c
	if key != "" {
		ctx = c.Key(key)
	}
	if copyLabel == "" {
		copyLabel = "复制"
	}
	return mygoui.Row(ctx).FillWidth().Padding(Sp2, Sp3).Gap(Sp2).AlignItems(mygoui.Center).
		Background(tok.Fill1).Border(1, tok.Border).Radius(RadiusSmall).Children(func() {
		mygoui.Text(c, code).Font(FontMono).FontSize(FSCaption).TextColor(tok.Text1).Grow(1).MinWidth(0).LineHeight(1.45)
		SmallButton(c, tok, copyLabel, IconCopy, func() {
			c.WriteClipboard(code)
			if onCopied != nil {
				onCopied()
			}
		})
	})
}
