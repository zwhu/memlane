package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"
)

// GraphHost's mutable state belongs to the UI thread. A render worker receives
// only this immutable snapshot; it never reads or modifies the host's state.
type graphRender struct {
	epoch uint64
	frame map[string]any
}

// Binding calls run on SDK workers. Enqueue the state operation on the UI and
// return its receipt to that worker; UI code must never call this waiting seam.
func (g *GraphHost) OnUI(ctx context.Context, fn func() error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if g.update == nil {
		return fmt.Errorf("graph page unavailable")
	}
	done := make(chan error, 1)
	g.update(func() {
		if err := ctx.Err(); err != nil {
			done <- err
			return
		}
		done <- fn()
	})
	select {
	case err := <-done:
		return err
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Flush schedules, rather than waits for, JS. At most one evaluation is active
// and one latest snapshot is pending. Leaving a page cancels the old wait.
func (g *GraphHost) Flush(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if g.closed {
		return fmt.Errorf("graph page closed")
	}
	if !g.ready {
		return nil
	}
	if g.eval == nil || g.update == nil {
		return fmt.Errorf("graph renderer unavailable")
	}
	g.pending = &graphRender{epoch: g.epoch, frame: g.frame}
	if g.renderCancel != nil {
		g.renderCancel()
	}
	g.startRender()
	return nil
}

func (g *GraphHost) startRender() {
	if g.closed || g.rendering || g.pending == nil {
		return
	}
	job := *g.pending
	g.pending = nil
	timeout := 10 * time.Second
	if job.frame == nil {
		timeout = 3 * time.Second
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	g.rendering, g.renderCancel = true, cancel
	eval, update := g.eval, g.update
	go func() {
		defer cancel()
		code := "window.memlaneOfficialGraph.clear(" + fmt.Sprint(job.epoch) + ")"
		var err error
		if job.frame != nil {
			var raw []byte
			raw, err = json.Marshal(job.frame)
			code = "window.memlaneOfficialGraph.apply(" + string(raw) + ")"
		}
		if err == nil {
			err = ctx.Err()
		}
		var result any
		if err == nil {
			result, err = eval(ctx, code)
		}
		if err == nil && job.frame != nil {
			if applied, ok := result.(bool); ok && !applied {
				err = fmt.Errorf("图谱渲染器拒绝了当前数据帧")
			}
		}
		update(func() {
			g.rendering, g.renderCancel = false, nil
			if g.closed {
				return
			}
			if err == nil && job.epoch == g.epoch {
				g.renderedEpoch = job.epoch
			}
			if job.epoch == g.epoch && err != nil && !errors.Is(err, context.Canceled) && g.onRenderError != nil {
				g.onRenderError(err)
			}
			g.startRender()
		})
	}()
}
