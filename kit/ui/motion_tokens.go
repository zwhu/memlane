package ui

import (
	"math"
	"time"

	mygoui "github.com/egoist/mygo/ui"
)

// Visual V4 motion tokens (docs/design/visual-standards-v4-20261120.md#6-动效).
var (
	Smooth    = mygoui.Animation{Spring: mygoui.SpringOptions{Duration: 350 * time.Millisecond, Bounce: 0}}
	Snappy    = mygoui.Animation{Spring: mygoui.SpringOptions{Duration: 300 * time.Millisecond, Bounce: 0.15}}
	Bouncy    = mygoui.Animation{Spring: mygoui.SpringOptions{Duration: 420 * time.Millisecond, Bounce: 0.30}}
	Fast      = mygoui.Animation{Duration: 120 * time.Millisecond, Ease: mygoui.Linear}
	QuickFade = mygoui.Animation{Duration: 140 * time.Millisecond, Ease: mygoui.EaseOut}
)

// PoseTracker drives paint-only AnimatePose enter transitions in 2 frames.
type PoseTracker struct {
	armed, launched map[string]uint64
}

func (t *PoseTracker) Apply(c *mygoui.Context, el mygoui.Element, key string, run uint64, start, rest mygoui.Pose, delay time.Duration, restAnim mygoui.Animation) mygoui.Element {
	return t.ApplyWith(c, el, key, run, start, rest, delay, Smooth, restAnim)
}

func (t *PoseTracker) ApplyWith(c *mygoui.Context, el mygoui.Element, key string, run uint64, start, rest mygoui.Pose, delay time.Duration, enterAnim, restAnim mygoui.Animation) mygoui.Element {
	if run == 0 || c.Preferences().ReduceMotion {
		return el.AnimatePose(rest, restAnim)
	}
	if t.armed == nil {
		t.armed, t.launched = map[string]uint64{}, map[string]uint64{}
	}
	if len(t.armed) > 256 {
		clear(t.armed)
		clear(t.launched)
	}
	if t.armed[key] != run {
		t.armed[key] = run
		delete(t.launched, key)
		el.AnimatePose(start, enterAnim)
		c.AnimationFrame()
		return el
	}
	if t.launched[key] != run {
		t.launched[key] = run
		enterAnim.Delay = delay
		return el.AnimatePose(rest, enterAnim)
	}
	return el.AnimatePose(rest, restAnim)
}

func (t *PoseTracker) PageEnter(c *mygoui.Context, el mygoui.Element, key string, run uint64) mygoui.Element {
	return t.Apply(c, el, "page:"+key, run, mygoui.Pose{Y: 10, Scale: 1, Fade: 1}, mygoui.Pose{Scale: 1}, 0, Smooth)
}

func (t *PoseTracker) ColdStartPageEnter(c *mygoui.Context, el mygoui.Element, key string, run uint64) mygoui.Element {
	return t.Apply(c, el, "page:"+key, run, mygoui.Pose{Y: 6, Scale: 1, Fade: 0.15}, mygoui.Pose{Scale: 1}, 0, Smooth)
}

func (t *PoseTracker) StaggerEnter(c *mygoui.Context, el mygoui.Element, key string, index int, run uint64, interactive bool) mygoui.Element {
	return t.staggerEnter(c, el, key, index, run, interactive, mygoui.Pose{Y: 8, Scale: 1, Fade: 1}, time.Duration(index*28+40)*time.Millisecond)
}

func (t *PoseTracker) ColdStartStaggerEnter(c *mygoui.Context, el mygoui.Element, key string, index int, run uint64, interactive bool) mygoui.Element {
	return t.staggerEnter(c, el, key, index, run, interactive, mygoui.Pose{Y: 5, Scale: 1, Fade: 0.15}, time.Duration(index*10)*time.Millisecond)
}

func (t *PoseTracker) staggerEnter(c *mygoui.Context, el mygoui.Element, key string, index int, run uint64, interactive bool, start mygoui.Pose, delay time.Duration) mygoui.Element {
	rest := mygoui.Pose{Scale: 1}
	if interactive {
		if el.Pressed() {
			rest.Scale = 0.99
		} else if el.Hovered() {
			rest.Y = -1
		}
	}
	if index < 0 || index >= 8 {
		if interactive {
			return el.AnimatePose(rest, Snappy)
		}
		return el
	}
	return t.Apply(c, el, "row:"+key, run, start, rest, delay, Snappy)
}

func (t *PoseTracker) ContentFade(c *mygoui.Context, el mygoui.Element, key string, run uint64) mygoui.Element {
	return t.ApplyWith(c, el, "fade:"+key, run, mygoui.Pose{Scale: 1, Fade: 0.85}, mygoui.Pose{Scale: 1}, 0, QuickFade, QuickFade)
}

func HeatmapWaveElapsed(c *mygoui.Context, p *mygoui.Painter, start time.Time, total time.Duration) (float64, bool) {
	if c.Preferences().ReduceMotion || start.IsZero() {
		return total.Seconds(), false
	}
	elapsed := max(time.Duration(0), p.Now().Sub(start))
	if elapsed >= total {
		return total.Seconds(), false
	}
	p.AnimationFrame()
	return elapsed.Seconds(), true
}

func BouncyScale(t float64) float32 {
	if t <= 0 {
		return 0
	}
	if t >= 0.65 {
		return 1
	}
	const w, zeta = 2 * math.Pi / 0.42, 0.62
	sq := math.Sqrt(1 - zeta*zeta)
	wd := w * sq
	return max(float32(0), float32(1-math.Exp(-zeta*w*t)*(math.Cos(wd*t)+(zeta/sq)*math.Sin(wd*t))))
}

func ModalTransition() mygoui.ElementTransition {
	anim := Bouncy
	return mygoui.ElementTransition{Animation: &anim, Enter: &mygoui.Motion{Y: 10, Scale: 0.94, Opacity: 0}}
}

func DialogTransition() mygoui.ElementTransition {
	anim := Snappy
	return mygoui.ElementTransition{Animation: &anim, Enter: &mygoui.Motion{Scale: 0.96, Opacity: 0}}
}

func Spinner(c *mygoui.Context, tok *Tokens) mygoui.Element {
	reduce := c.Preferences().ReduceMotion
	return mygoui.Box(c).Size(12, 12).Shrink(0).Draw(func(p *mygoui.Painter, r mygoui.Rect) {
		cx, cy, rad, angle := r.X+r.W/2, r.Y+r.H/2, float32(4.5), 0.0
		if !reduce {
			p.AnimationFrame()
			angle = math.Mod(float64(p.Now().UnixNano())/1e9/0.7, 1) * 2 * math.Pi
		}
		for i := 0; i < 8; i++ {
			a := float64(i) * (2 * math.Pi / 8)
			p.Fill(mygoui.Rect{X: cx + float32(math.Cos(a))*rad - 0.9, Y: cy + float32(math.Sin(a))*rad - 0.9, W: 1.8, H: 1.8}, tok.BorderStrong, 0.9)
		}
		for i := 0; i < 4; i++ {
			a := angle + float64(i)*0.45
			p.Fill(mygoui.Rect{X: cx + float32(math.Cos(a))*rad - 1.1, Y: cy + float32(math.Sin(a))*rad - 1.1, W: 2.2, H: 2.2}, tok.Accent.Alpha(float32(0.4+0.6*float64(i)/3.0)), 1.1)
		}
	})
}

func SkeletonBar(c *mygoui.Context, tok *Tokens, width, height, cornerRadius float32) mygoui.Element {
	reduce := c.Preferences().ReduceMotion
	box := mygoui.Box(c).Height(height).Radius(cornerRadius).Shrink(0)
	if width > 0 {
		box.Width(width)
	} else {
		box.FillWidth()
	}
	return box.Draw(func(p *mygoui.Painter, r mygoui.Rect) {
		p.Fill(r, tok.Fill2, cornerRadius)
		if reduce || r.W <= 0 {
			return
		}
		p.AnimationFrame()
		phase, bandW := math.Mod(float64(p.Now().UnixNano())/1e9/1.4, 1), r.W*0.36
		x := r.X - bandW + float32(phase)*(r.W+bandW)
		if left, right := max(r.X, x), min(r.X+r.W, x+bandW); right > left {
			shine := tok.BgElevated.Alpha(0.55)
			if tok.Dark {
				shine = tok.Hover.Alpha(0.22)
			}
			p.Fill(mygoui.Rect{X: left, Y: r.Y, W: right - left, H: r.H}, shine, cornerRadius)
		}
	})
}

func ButtonPress(el mygoui.Element, pressedScale float32) mygoui.Element {
	pose := mygoui.Pose{Scale: 1}
	if el.Pressed() {
		pose.Scale = pressedScale
	}
	return el.AnimatePose(pose, Snappy)
}

func StageBlocks(c *mygoui.Context, tok *Tokens) mygoui.Element {
	reduce := c.Preferences().ReduceMotion
	return mygoui.Box(c).Size(19, 12).Shrink(0).Draw(func(p *mygoui.Painter, r mygoui.Rect) {
		now := float64(p.Now().UnixNano()) / 1e9
		if !reduce {
			p.AnimationFrame()
		}
		for k := 0; k < 6; k++ {
			alpha, dy := float32(0.85), float32(0)
			if !reduce {
				phase := math.Mod(now/1.2-float64(k)*0.075, 1)
				if phase < 0 {
					phase += 1
				}
				switch {
				case phase < 0.35:
					t := phase / 0.35
					dy, alpha = float32((1-t)*-4), float32(0.2+0.8*t)
				case phase < 0.75:
					alpha = 1
				default:
					alpha = float32(1 - 0.75*(phase-0.75)/0.25)
				}
			}
			p.Fill(mygoui.Rect{X: r.X + float32(k%3)*7, Y: r.Y + float32(k/3)*7 + dy, W: 5, H: 5}, tok.Accent.Alpha(alpha), 1.5)
		}
	})
}

func EmptyState(c *mygoui.Context, tok *Tokens, key, message, hint string) mygoui.Element {
	reduce := c.Preferences().ReduceMotion
	wrap := mygoui.Column(c.Key(key)).Grow(1).MinHeight(180).FillWidth().AlignItems(mygoui.Center).Justify(mygoui.Center).Gap(Sp3).Padding(Sp5)
	var px, py float32
	if !reduce {
		if x, y, ok := wrap.PointerPosition(); ok {
			if b := wrap.Bounds(); b.W > 1 && b.H > 1 {
				px = max(-10, min(10, -(x-b.W/2)/b.W*12))
				py = max(-8, min(8, -(y-b.H/2)/b.H*10))
			}
		}
	}
	sx, sy := wrap.Spring("empty-px", px, Smooth.Spring), wrap.Spring("empty-py", py, Smooth.Spring)
	return wrap.Children(func() {
		mygoui.Box(c).Size(76, 60).Shrink(0).Draw(func(p *mygoui.Painter, r mygoui.Rect) {
			now := float64(p.Now().UnixNano()) / 1e9
			if !reduce {
				p.AnimationFrame()
			}
			for _, b := range [3]struct {
				x, y, alpha float32
				offset      float64
			}{{6, 22, 0.90, 0}, {30, 8, 0.55, 0.8}, {46, 30, 0.30, 1.6}} {
				dy := float32(0)
				if !reduce {
					dy = float32(math.Sin((now+b.offset)*2*math.Pi/3.2) * -4.5)
				}
				p.Fill(mygoui.Rect{X: r.X + b.x + sx, Y: r.Y + b.y + sy + dy, W: 22, H: 22}, tok.Accent.Alpha(b.alpha), 5)
			}
		})
		if message != "" {
			Text(c, tok, message, RoleBody).TextAlign(mygoui.Center)
		}
		if hint != "" {
			Text(c, tok, hint, RoleMeta).TextAlign(mygoui.Center).MaxLines(3).MaxWidth(320)
		}
	})
}

func SmoothPoseProgress(t float64) float64 {
	if t >= 1 {
		return 1
	}
	return 1 - (1+8*t)*math.Exp(-8*t)
}
