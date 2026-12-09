package settings

import (
	"embed"
	"strings"

	"github.com/egoist/mygo/ui"
	kitui "github.com/zwhu/memlane/kit/ui"
)

//go:embed agent_icons/*.svg
var agentIconFiles embed.FS

func agentOriginalIcon(kind string) *ui.SVG { return agentBrandIcon(kind) }
func agentLogo(tok *kitui.Tokens, c *ui.Context, mark *ui.SVG, size float32) ui.Element {
	if mark == kitui.IconDoc {
		glyphSize := size
		if glyphSize >= 16 {
			glyphSize = size - 2
		}
		return ui.Box(c).Size(size, size).AlignItems(ui.Center).Justify(ui.Center).Children(func() {
			ui.Icon(c, mark).FontSize(glyphSize).TextColor(tok.Text3)
		})
	}
	return ui.Image(c, mark).Size(size, size).Fit(ui.Contain).TextColor(tok.Text1)
}

var (
	agentBrandIcons = func() map[string]*ui.SVG {
		icons := make(map[string]*ui.SVG)
		for kind, file := range map[string]string{
			"codex": "codex-color", "pi": "pi", "traex": "trae", "trae_ide": "trae",
			"claude_code": "claudecode-color", "claude": "claude-color", "opencode": "opencode", "cursor": "cursor",
			"chatgpt": "openai", "openai": "openai", "gemini": "gemini-color", "antigravity": "gemini-color", "grok": "grok", "deepseek": "deepseek-color",
		} {
			data, err := agentIconFiles.ReadFile("agent_icons/" + file + ".svg")
			if err != nil {
				panic(err)
			}
			icons[kind] = ui.MustParseSVG(data)
		}
		return icons
	}()
	agentCLIIcons = func() map[string]*ui.SVG {
		icons := make(map[string]*ui.SVG)
		for kind, file := range map[string]string{
			"antigravity": "antigravity",
		} {
			data, err := agentIconFiles.ReadFile("agent_icons/" + file + ".svg")
			if err != nil {
				panic(err)
			}
			icons[kind] = ui.MustParseSVG(data)
		}
		return icons
	}()
	agentIconAliases = map[string]string{
		"traecn": "trae_ide", "traeide": "trae_ide", "trae": "traex", "traecli": "traex",
		"claudecode": "claude_code", "agy": "antigravity", "agycli": "antigravity",
		"antigravitycli": "antigravity", "geminiapp": "antigravity", "geminicli": "gemini",
	}
)

func lookupAgentIcon(raw string) *ui.SVG {
	key := strings.ToLower(strings.TrimSpace(raw))
	if icon := agentBrandIcons[key]; icon != nil {
		return icon
	}
	compact := strings.NewReplacer(" ", "", "-", "", "_", "").Replace(key)
	if alias := agentIconAliases[compact]; alias != "" {
		return agentBrandIcons[alias]
	}
	return agentBrandIcons[compact]
}

func agentBrandIcon(kind string) *ui.SVG {
	if icon := lookupAgentIcon(kind); icon != nil {
		return icon
	}
	return kitui.IconDoc
}

// agentCLIIcon 仅用于后台提炼 CLI 列表（设置 › 记忆提炼、首装向导 CLI 列表），
// 优先返回 CLI 专属图标（如 Antigravity CLI 使用 antigravity.svg），未命中回落到宿主图标。
func agentCLIIcon(kind string) *ui.SVG {
	key := strings.ToLower(strings.TrimSpace(kind))
	if icon := agentCLIIcons[key]; icon != nil {
		return icon
	}
	compact := strings.NewReplacer(" ", "", "-", "", "_", "").Replace(key)
	if alias := agentIconAliases[compact]; alias != "" {
		if icon := agentCLIIcons[alias]; icon != nil {
			return icon
		}
	}
	if icon := agentCLIIcons[compact]; icon != nil {
		return icon
	}
	return agentBrandIcon(kind)
}

func AgentBrandIconFor(kind, name string) *ui.SVG {
	if icon := lookupAgentIcon(kind); icon != nil {
		return icon
	}
	if icon := lookupAgentIcon(AgentDisplayName(name)); icon != nil {
		return icon
	}
	return kitui.IconDoc
}

func accessAgentIcon(agent AccessAgent) *ui.SVG {
	if agent.Installation != nil {
		return AgentBrandIconFor(agent.Installation.HostKind, agent.Name)
	}
	return AgentBrandIconFor("", agent.Name)
}
