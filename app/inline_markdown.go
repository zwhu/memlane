package app

import (
	"github.com/egoist/mygo/ui"
	kitui "github.com/zwhu/memlane/kit/ui"
)

func v4InlineMarkdown(c *ui.Context, raw string, size float32, weight int, lineHeight float32, color ui.Color) ui.Element {
	return kitui.InlineMarkdown(c, &tok.Tokens, raw, size, weight, lineHeight, color)
}
