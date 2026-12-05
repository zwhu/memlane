package settings

import (
	"context"
	"errors"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/zwhu/memlane/internal/controlplane"
	kitui "github.com/zwhu/memlane/kit/ui"
)

func ternary[T any](cond bool, a, b T) T {
	if cond {
		return a
	}
	return b
}

func controlDo[T any](ctx context.Context, c ProjectControlClient, method, path string, input any) (T, error) {
	var out T
	return out, c.request(ctx, method, path, input, &out)
}

func (a *Controller) goTimeout(timeout time.Duration, work func(context.Context) func()) {
	update := a.dispatch
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), timeout)
		defer cancel()
		if apply := work(ctx); apply != nil {
			update(apply)
		}
	}()
}

func isClientRejection(err error) (*ControlResponseError, bool) {
	var rejected *ControlResponseError
	if errors.As(err, &rejected) && rejected.Status >= 400 && rejected.Status < 500 {
		return rejected, true
	}
	return nil, false
}

func setMap[K comparable, V any](m *map[K]V, k K, v V) {
	if *m == nil {
		*m = make(map[K]V)
	}
	(*m)[k] = v
}

func toggleMap[K comparable](m *map[K]bool, k K) {
	if *m == nil {
		*m = make(map[K]bool)
	}
	(*m)[k] = !(*m)[k]
}

func renderPreviewBlockers(c *ui.Context, tok *kitui.Tokens, details []controlplane.BlockerDetail, codes []string) {
	for _, b := range details {
		kitui.Text(c, tok, formatControlConflictMessage(b.Code, b.Phase), kitui.RoleMeta).TextColor(tok.Warning)
	}
	if len(details) == 0 {
		for _, code := range codes {
			kitui.Text(c, tok, formatControlConflictMessage(code, ""), kitui.RoleMeta).TextColor(tok.Warning)
		}
	}
}

func statusDotRow(c *ui.Context, tok *kitui.Tokens, key, title, desc, dot string, control func()) ui.Element {
	return kitui.Row(c, tok, kitui.RowOptions{
		Key: key, Title: title, Desc: desc,
		Leading: func() { kitui.StatusDot(c, tok, dot) },
		Control: control,
	})
}

func paddedMetaRow(c *ui.Context, tok *kitui.Tokens, text string, color ui.Color) {
	ui.Row(c).FillWidth().Padding(kitui.Sp2, kitui.Sp4).Children(func() {
		kitui.Text(c, tok, text, kitui.RoleMeta).TextColor(color).LineHeight(1.5)
	})
}
