package ui

import (
	"math"
	"sync"

	mygoui "github.com/egoist/mygo/ui"
)

// SpringIndicatorOptions configures SyncSpringIndicator.
type SpringIndicatorOptions struct {
	MatchWidth   bool
	ClipToHost   bool              // fade out when active row is scrolled outside host bounds
	ReduceMotion bool              // caller override; c.Preferences().ReduceMotion is also checked when c != nil
	Animation    *mygoui.Animation // defaults to Snappy when nil
}

type springIndicatorKey struct {
	ctx *mygoui.Context
	id  uint64
}

type springIndicatorState struct {
	y, fade     float32
	initialized bool
	animating   bool
	lastUsed    uint64
}

var (
	springIndicatorMu    sync.Mutex
	springIndicatorTick  uint64
	springIndicatorCache = map[springIndicatorKey]*springIndicatorState{}
)

func getSpringIndicatorStateLocked(c *mygoui.Context, id uint64) *springIndicatorState {
	springIndicatorTick++
	k := springIndicatorKey{ctx: c, id: id}
	st := springIndicatorCache[k]
	if st == nil {
		st = &springIndicatorState{}
		springIndicatorCache[k] = st
	}
	st.lastUsed = springIndicatorTick
	if len(springIndicatorCache) > 256 {
		for key, entry := range springIndicatorCache {
			if springIndicatorTick-entry.lastUsed > 128 {
				delete(springIndicatorCache, key)
			}
		}
	}
	return st
}

// SyncSpringIndicator positions and animates a paint-only spring selection pill
// inside host to track active's bounds without triggering layout relayouts.
// Programmatic selection changes, first mount, and unfocused/non-interactive
// updates snap immediately to the exact active item bounds so the indicator
// never freezes behind on a previous item.
func SyncSpringIndicator(c *mygoui.Context, ind, host, active mygoui.Element, lastY *float32, opts SpringIndicatorOptions) {
	hostBox, rowBox := host.Bounds(), active.Bounds()
	var targetY float32
	if lastY != nil {
		targetY = *lastY
	}
	fade := float32(1)
	measured := rowBox.H > 0 && hostBox.W > 0
	if measured {
		targetY = rowBox.Y - hostBox.Y
		if lastY != nil {
			*lastY = targetY
		}
		if !opts.ClipToHost || (targetY+rowBox.H >= 0 && targetY <= hostBox.H) {
			fade = 0
		}
		if opts.MatchWidth {
			ind.Width(rowBox.W)
		}
		ind.Height(rowBox.H)
	} else if active.Valid() && c != nil {
		// Active element exists on this frame but its bounds are not yet committed.
		c.Invalidate()
	}

	snap := func() {
		ind.Transform(mygoui.Translation(0, targetY)).Opacity(1 - fade)
	}
	instant := opts.ReduceMotion || (c != nil && (c.Preferences().ReduceMotion || c.Instant()))
	if instant {
		if indID := ind.ID(); indID != 0 {
			springIndicatorMu.Lock()
			st := getSpringIndicatorStateLocked(c, indID)
			if measured {
				st.initialized = true
				st.y, st.fade = targetY, fade
			} else if !active.Valid() {
				st.fade = fade
			}
			st.animating = false
			springIndicatorMu.Unlock()
		}
		snap()
		return
	}

	anim := Snappy
	if opts.Animation != nil {
		anim = *opts.Animation
	}
	interactive := host.Hovered() || active.Hovered() || active.Focused()
	indID := ind.ID()
	if indID == 0 {
		if interactive {
			ind.AnimatePose(mygoui.Pose{Y: targetY, Scale: 1, Fade: fade}, anim)
		} else {
			snap()
		}
		return
	}

	springIndicatorMu.Lock()
	st := getSpringIndicatorStateLocked(c, indID)
	if !measured {
		if active.Valid() {
			// Wait for first measured frame without seeding a bogus initial position.
			st.animating = false
			springIndicatorMu.Unlock()
			snap()
			return
		}
		if !st.initialized || !interactive {
			st.fade = fade
			st.animating = false
			springIndicatorMu.Unlock()
			snap()
			return
		}
		if fade != st.fade {
			st.fade = fade
			st.animating = true
		}
		springIndicatorMu.Unlock()
		ind.AnimatePose(mygoui.Pose{Y: targetY, Scale: 1, Fade: fade}, anim)
		return
	}

	if !st.initialized {
		st.initialized = true
		st.y, st.fade = targetY, fade
		st.animating = false
		springIndicatorMu.Unlock()
		snap()
		return
	}

	changed := math.Abs(float64(targetY-st.y)) > 0.5 || fade != st.fade
	if changed {
		st.y, st.fade = targetY, fade
		if !interactive {
			st.animating = false
			springIndicatorMu.Unlock()
			snap()
			return
		}
		st.animating = true
		springIndicatorMu.Unlock()
		ind.AnimatePose(mygoui.Pose{Y: targetY, Scale: 1, Fade: fade}, anim)
		return
	}

	if st.animating {
		if !ind.Transitioning() {
			st.animating = false
		}
		springIndicatorMu.Unlock()
		ind.AnimatePose(mygoui.Pose{Y: targetY, Scale: 1, Fade: fade}, anim)
		return
	}

	if interactive {
		springIndicatorMu.Unlock()
		ind.AnimatePose(mygoui.Pose{Y: targetY, Scale: 1, Fade: fade}, anim)
		return
	}

	springIndicatorMu.Unlock()
	snap()
}

// AlertBanner renders an inline tone-tinted notice banner with optional action slot.
func AlertBanner(c *mygoui.Context, tok *Tokens, key, tone, title, desc string, action func()) mygoui.Element {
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
	return mygoui.Row(keyedCtx(c, key)).FillWidth().Padding(Sp3, Sp4).Gap(Sp3).AlignItems(mygoui.Center).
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
	if copyLabel == "" {
		copyLabel = "复制"
	}
	return mygoui.Row(keyedCtx(c, key)).FillWidth().Padding(Sp2, Sp3).Gap(Sp2).AlignItems(mygoui.Center).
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
