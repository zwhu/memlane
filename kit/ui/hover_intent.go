package ui

import (
	"sync"
	"time"

	mygoui "github.com/egoist/mygo/ui"
)

// Point represents a 2D logical coordinate in window space.
type Point struct{ X, Y float32 }

// PointInSafeTriangle reports whether cursor lies inside (or on the boundary of)
// the safe triangle formed by anchor and the two target edge corners of target.
func PointInSafeTriangle(cursor, anchor Point, target mygoui.Rect) bool {
	if target.W <= 0 || target.H <= 0 {
		return false
	}
	l, r, t, b := target.X, target.X+target.W, target.Y, target.Y+target.H
	var c1, c2 Point
	switch {
	case anchor.X < l:
		c1, c2 = Point{l, t}, Point{l, b}
	case anchor.X > r:
		c1, c2 = Point{r, t}, Point{r, b}
	case anchor.Y < t:
		c1, c2 = Point{l, t}, Point{r, t}
	default:
		c1, c2 = Point{l, b}, Point{r, b}
	}
	cross := func(p1, p2, p3 Point) float32 { return (p1.X-p3.X)*(p2.Y-p3.Y) - (p2.X-p3.X)*(p1.Y-p3.Y) }
	const eps = 1e-4
	d1, d2, d3 := cross(cursor, anchor, c1), cross(cursor, c1, c2), cross(cursor, c2, anchor)
	return !((d1 < -eps || d2 < -eps || d3 < -eps) && (d1 > eps || d2 > eps || d3 > eps))
}

// HoverIntent manages open delay, close delay, keyboard focus opening, and
// safe-triangle cursor protection for desktop menus and hover popovers using
// one-shot timers (zero idle polling).
type HoverIntent struct {
	OpenDelay, CloseDelay time.Duration

	mu                                              sync.Mutex
	open, triggerHov, panelHov, triggerFoc, clicked bool
	leaveAnchor                                     Point
	hasAnchor                                       bool
	showTimer, hideTimer                            *time.Timer
}

// DefaultHoverIntent returns a HoverIntent configured with 300ms open / 200ms close.
func DefaultHoverIntent() *HoverIntent {
	return &HoverIntent{OpenDelay: 300 * time.Millisecond, CloseDelay: 200 * time.Millisecond}
}

func (h *HoverIntent) Open() bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.open
}

func (h *HoverIntent) SetOpen(open bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.stopTimersLocked()
	h.open = open
	if !open {
		h.triggerHov, h.panelHov, h.hasAnchor = false, false, false
	}
}

func (h *HoverIntent) MarkClicked() {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.clicked = true
	h.stopTimersLocked()
	h.open, h.triggerHov, h.panelHov, h.hasAnchor = false, false, false, false
}

func (h *HoverIntent) Cancel() {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.stopTimersLocked()
}

func stopTimer(t **time.Timer) {
	if *t != nil {
		(*t).Stop()
		*t = nil
	}
}

func (h *HoverIntent) stopTimersLocked() {
	stopTimer(&h.showTimer)
	stopTimer(&h.hideTimer)
}

// Sync updates hover/focus/cursor state and schedules one-shot open/close timers
// through updateFn (typically App.Update).
func (h *HoverIntent) Sync(triggerHover, panelHover, triggerFocus bool, cursor *Point, targetRect mygoui.Rect, updateFn func(func())) {
	h.mu.Lock()
	defer h.mu.Unlock()

	openDelay, closeDelay := h.OpenDelay, h.CloseDelay
	if openDelay <= 0 {
		openDelay = 300 * time.Millisecond
	}
	if closeDelay <= 0 {
		closeDelay = 200 * time.Millisecond
	}
	prevFocus := h.triggerFoc
	h.triggerFoc = triggerFocus
	if !triggerFocus {
		h.clicked = false
	}
	if triggerFocus && !prevFocus && !h.clicked {
		h.stopTimersLocked()
		h.triggerHov, h.open = true, true
		return
	}
	if h.clicked && triggerFocus {
		return
	}
	if triggerHover && cursor != nil {
		h.leaveAnchor, h.hasAnchor = *cursor, true
	}
	inSafe := h.open && !triggerHover && !panelHover && cursor != nil && h.hasAnchor &&
		PointInSafeTriangle(*cursor, h.leaveAnchor, targetRect)
	prevActive, nextActive := h.triggerHov || h.panelHov, triggerHover || panelHover || inSafe
	h.triggerHov, h.panelHov = triggerHover, panelHover || inSafe
	if prevActive == nextActive {
		return
	}
	if nextActive {
		stopTimer(&h.hideTimer)
		if h.open || h.showTimer != nil || updateFn == nil {
			return
		}
		h.showTimer = time.AfterFunc(openDelay, func() {
			updateFn(func() {
				h.mu.Lock()
				h.showTimer = nil
				if h.triggerHov || h.panelHov {
					h.open = true
				}
				h.mu.Unlock()
			})
		})
		return
	}
	stopTimer(&h.showTimer)
	if !h.open || h.hideTimer != nil {
		return
	}
	if updateFn == nil {
		h.open = false
		return
	}
	h.hideTimer = time.AfterFunc(closeDelay, func() {
		updateFn(func() {
			h.mu.Lock()
			h.hideTimer = nil
			if !h.triggerHov && !h.panelHov {
				h.open, h.hasAnchor = false, false
			}
			h.mu.Unlock()
		})
	})
}
