package settings

import (
	"context"
	"errors"
	"net/http"
	"net/url"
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

func (c ProjectControlClient) requestWithTimeout(timeout time.Duration, method, path string, input, output any) error {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	return c.request(ctx, method, path, input, output)
}

func (c ProjectControlClient) getGenerationDirectory(timeout time.Duration) (GenerationDirectory, error) {
	var dir GenerationDirectory
	return dir, c.requestWithTimeout(timeout, http.MethodGet, "/api/generation", nil, &dir)
}

func (c ProjectControlClient) getGenerationOperation(op string, out any, fetchDir bool) (GenerationDirectory, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	var dir GenerationDirectory
	err := c.request(ctx, http.MethodGet, "/api/generation/operations/"+url.PathEscape(op), nil, out)
	if err == nil && fetchDir {
		err = c.request(ctx, http.MethodGet, "/api/generation", nil, &dir)
	}
	return dir, err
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

func isPreMutationClientRejection(err error) (*ControlResponseError, bool) {
	rejected, ok := isClientRejection(err)
	if ok && rejected.Phase != "post_mutation" && rejected.Code != "operation_id_conflict" {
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

func (s *IntegrationState) needsConnectionAttention(row AgentConnection) bool {
	return s.pendingConnection(row.ID) != nil || connectionNeedsReview(row) ||
		needsHookRepair(row) || needsHookTrust(row) || s.ConnectionPreviews[row.ID].NeedsHookRepair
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
	ui.Row(c).FillWidth().Padding(sp2, sp4).Children(func() {
		kitui.Text(c, tok, text, kitui.RoleMeta).TextColor(color).LineHeight(1.5)
	})
}

func runGenerationOpReview[R any](a *Controller, op string, fetchDir bool, onDone func(s *IntegrationState, recorded bool, result R, dir GenerationDirectory, err error)) {
	client, ok := a.accessClient()
	s := &a.integrations
	if !ok || s.Busy || op == "" || !a.canDispatch() {
		return
	}
	s.Busy = true
	go func() {
		var receipt struct {
			Recorded bool `json:"recorded"`
			Result   R    `json:"result"`
		}
		dir, err := client.getGenerationOperation(op, &receipt, false)
		if err == nil && fetchDir && receipt.Recorded {
			dir, err = client.getGenerationDirectory(20 * time.Second)
		}
		a.dispatch(func() {
			s.Busy = false
			onDone(s, receipt.Recorded, receipt.Result, dir, err)
		})
	}()
}
