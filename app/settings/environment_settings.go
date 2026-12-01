package settings

import (
	"os"
	"path/filepath"
	"strings"

	"github.com/egoist/mygo/ui"
	"github.com/zwhu/memlane/internal/bootstrap"
	kitui "github.com/zwhu/memlane/kit/ui"
)

type environmentLocation struct {
	Label, Path string
}

func environmentLocationRows(items []bootstrap.Item) []environmentLocation {
	rows := []environmentLocation{}
	seen := map[string]int{}
	for _, item := range items {
		path := item.Observation.Path
		if path == "" {
			continue
		}
		name := dependencyDisplayName(item.Requirement)
		if index, ok := seen[path]; ok {
			rows[index].Label += " / " + name
			continue
		}
		seen[path] = len(rows)
		rows = append(rows, environmentLocation{name, path})
	}
	return rows
}

func environmentDisplayPath(path string) string {
	home, err := os.UserHomeDir()
	if err == nil && strings.HasPrefix(path, home+string(filepath.Separator)) {
		return "~" + strings.TrimPrefix(path, home)
	}
	return path
}

func (a *Controller) environmentLocations(c *ui.Context) {
	tok := a.tokens()
	s := &a.environment
	rows := environmentLocationRows(s.Plan.Items)
	if len(rows) == 0 {
		return
	}
	ui.Column(c.Key("environment-locations")).FillWidth().Gap(4).Padding(12, 0, 0, 0).BorderWidth(1, 0, 0, 0).BorderColor(tok.Border).Children(func() {
		ui.Row(c).FillWidth().MinHeight(24).AlignItems(ui.Center).Children(func() {
			kitui.Text(c, tok, "使用位置", kitui.RoleMeta).FontWeight(500).TextColor(tok.Text1)
			ui.Spacer(c)
			if s.CopiedPath != "" {
				kitui.Text(c, tok, "路径已复制", kitui.RoleMeta).TextColor(tok.OK)
			}
		})
		for _, location := range rows {
			row := location
			line := ui.Row(c.Key("environment-location-" + row.Path)).FillWidth().MinWidth(0).MinHeight(26).AlignItems(ui.Center).Gap(12)
			line.Children(func() {
				kitui.Text(c, tok, row.Label, kitui.RoleMeta).Width(132).Shrink(0).SingleLine().Tooltip(row.Label)
				kitui.Text(c, tok, environmentDisplayPath(row.Path), kitui.RoleMeta).FontSize(12).TextColor(tok.Text2).Grow(1).MinWidth(0).SingleLine().Tooltip(row.Path)
				kitui.HoverCopyAction(c, tok, line, kitui.IconCopy, "复制"+row.Label+"位置", func() {
					c.WriteClipboard(row.Path)
					s.CopiedPath = row.Path
				})
			})
		}
	})
}
