package ui

import mygoui "github.com/egoist/mygo/ui"

// KVRow renders a single horizontal key-value metadata row.
func KVRow(c *mygoui.Context, tok *Tokens, label, value string, mono bool, trailing func()) mygoui.Element {
	return mygoui.Row(c).FillWidth().MinWidth(0).AlignItems(mygoui.Center).Gap(Sp2).Children(func() {
		Text(c, tok, label, RoleMeta).Shrink(0)
		val := mygoui.Text(c, value).FontSize(FSFootnote).TextColor(tok.Text2).SingleLine().MinWidth(0)
		if mono {
			val.Font(FontMono).FontFeatures("tnum")
		} else {
			val.Font(FontUI)
		}
		if trailing != nil {
			trailing()
		}
	})
}
