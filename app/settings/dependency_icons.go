package settings

import (
	"embed"
	"strings"

	"github.com/egoist/mygo/ui"
	"github.com/zwhu/memlane/internal/bootstrap"
	kitui "github.com/zwhu/memlane/kit/ui"
)

//go:embed dependency_icons/*.svg
var dependencyIconFiles embed.FS

var dependencyBrandIcons = func() map[string]*ui.SVG {
	icons := map[string]*ui.SVG{}
	for id, file := range map[string]string{"native-engine": "runtime", "runtime": "runtime", "agent-plugin": "agent_plugin"} {
		b, err := dependencyIconFiles.ReadFile("dependency_icons/" + file + ".svg")
		if err != nil {
			panic(err)
		}
		icons[id] = ui.MustParseSVG(b)
	}
	return icons
}()

func dependencyMark(tok *kitui.Tokens, c *ui.Context, id string) {
	if mark := dependencyBrandIcons[id]; mark != nil {
		ui.Image(c, mark).Size(22, 22).Fit(ui.Contain)
		return
	}
	ui.Icon(c, kitui.IconCommon).FontSize(20).TextColor(tok.Text2)
}

func dependencyDisplayName(r bootstrap.Requirement) string {
	switch r.ID {
	case "native-engine":
		if r.Name != "" {
			return r.Name
		}
		return "原生记忆引擎"
	case "runtime":
		return "运行库"
	default:
		return r.Name
	}
}

func dependencyDisplayVersion(item bootstrap.Item) string {
	r := item.Requirement
	if item.Observation.Version != "" {
		return item.Observation.Version
	}
	switch r.ID {
	case "agent-plugin":
		parts := strings.SplitN(r.Version, " · ", 3)
		if len(parts) >= 2 {
			return strings.Join(parts[:2], " · ")
		}
	}
	return r.Version
}
