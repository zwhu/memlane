package settings

import (
	"context"
	"errors"
	"math"
	"strings"
	"time"
	"unicode"

	"github.com/egoist/mygo/ui"
	"github.com/zwhu/memlane/internal/controlplane"
	kitui "github.com/zwhu/memlane/kit/ui"
)

const (
	unknownEventTime = "时间未知"
	eventTimeLayout  = "2006/01/02 15:04"
)

func ternary[T any](cond bool, a, b T) T {
	if cond {
		return a
	}
	return b
}

func firstNonEmptyText(values ...string) string {
	for _, v := range values {
		if t := strings.TrimSpace(v); t != "" {
			return t
		}
	}
	return ""
}

func formatEventTimeLocal(raw string) string {
	for _, layout := range []string{time.RFC3339Nano, "2006-01-02T15:04:05", "2006-01-02 15:04:05", "2006/01/02 15:04:05"} {
		if parsed, err := time.Parse(layout, raw); err == nil {
			return parsed.Local().Format(eventTimeLayout)
		}
	}
	return unknownEventTime
}

func formatUnixTimeLocal(sec float64) string {
	if sec <= 0 || math.IsNaN(sec) || math.IsInf(sec, 0) || sec >= math.MaxInt64 {
		return unknownEventTime
	}
	return time.Unix(int64(sec), 0).Local().Format(eventTimeLayout)
}

func readableFailure(raw, fallback string) string {
	han := false
	for _, r := range raw {
		if unicode.Is(unicode.Han, r) {
			han = true
		} else if !strings.ContainsRune(" ，。；、！？（）", r) {
			return fallback
		}
	}
	return ternary(han, raw, fallback)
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
	if len(details) > 0 {
		for _, b := range details {
			kitui.Text(c, tok, formatControlConflictMessage(b.Code, b.Phase), kitui.RoleMeta).TextColor(tok.Warning)
		}
		return
	}
	for _, code := range codes {
		kitui.Text(c, tok, formatControlConflictMessage(code, ""), kitui.RoleMeta).TextColor(tok.Warning)
	}
}

func statusDotRow(c *ui.Context, tok *kitui.Tokens, key, title, desc, dot string, control func()) ui.Element {
	return kitui.Row(c, tok, kitui.RowOptions{
		Key: key, Title: title, Desc: desc, LeadingAlignTop: true, Leading: func() { kitui.StatusDot(c, tok, dot) }, Control: control,
	})
}

func paddedMetaRow(c *ui.Context, tok *kitui.Tokens, text string, color ui.Color) {
	ui.Row(c).FillWidth().Padding(kitui.Sp2, kitui.Sp4).Children(func() {
		kitui.Text(c, tok, text, kitui.RoleMeta).TextColor(color).LineHeight(1.5)
	})
}
