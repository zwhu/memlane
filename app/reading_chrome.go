package app

import "github.com/egoist/mygo/ui"

func listPaneHeader(c *ui.Context, label, title string, actions func()) {
	ui.Row(c).Label(label).Height(listHeaderH).Shrink(0).Padding(0, sp3, 0, sp4).
		BorderWidth(0, 0, 1, 0).BorderColor(tok.Border).AlignItems(ui.Center).Gap(sp2).Children(func() {
		ui.Text(c, title).Font(fontUI).FontSize(fsBody).FontWeight(550).TextColor(tok.Text1).SingleLine()
		ui.Spacer(c)
		if actions != nil {
			actions()
		}
	})
}

func clearRecallFilter(s *pane) {
	s.Knowledge.RecallFilter, s.Knowledge.RecallAgentID, s.Knowledge.RecallEventID = nil, "", ""
}
