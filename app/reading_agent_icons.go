package app

import (
	"strings"

	"github.com/egoist/mygo/ui"
	"github.com/zwhu/memlane/app/settings"
	kitui "github.com/zwhu/memlane/kit/ui"
)

func agentBrandIcon(kind string) *ui.SVG          { return settings.AgentBrandIconFor(kind, "") }
func agentBrandIconFor(kind, name string) *ui.SVG { return settings.AgentBrandIconFor(kind, name) }

func agentLogo(c *ui.Context, mark *ui.SVG, size float32) ui.Element {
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

func sourceAgentLabel(c *ui.Context, item Item) {
	ui.Row(c).AlignItems(ui.Center).Gap(8).Children(func() {
		agentLogo(c, recentAgentIcon(item), 13)
		name := sourceAgentName(item)
		if name == "Agent 未记录" {
			name = "Agent"
		}
		if item.Session != nil && item.Session.IsSubagent {
			if role := subagentRoleLabel(item.Session); role != "" {
				name += " · " + role
			}
		}
		homeText(c, name, homeMeta)
	})
}

func firstNonEmptyTrimmed(values ...string) string {
	for _, v := range values {
		if s := strings.TrimSpace(v); s != "" {
			return s
		}
	}
	return ""
}

func itemSourceAgentID(item Item) string {
	var sessAgent, docAgent string
	if item.Session != nil {
		sessAgent = item.Session.Agent
	}
	if item.Document != nil {
		docAgent, _ = item.Document.Metadata["agent_id"].(string)
	}
	return firstNonEmptyTrimmed(sessAgent, item.SourceAgent, docAgent)
}

func itemSourceAgentKind(item Item) string {
	var sessKind, docKind string
	if item.Session != nil {
		sessKind = item.Session.AgentKind
	}
	if item.Document != nil {
		docKind, _ = item.Document.Metadata["agent_kind"].(string)
	}
	return firstNonEmptyTrimmed(sessKind, item.SourceAgentKind, docKind)
}

func itemSourceSession(item Item) string {
	if item.Session != nil {
		return item.Session.ID
	}
	if item.Document != nil {
		if s := documentSession(*item.Document); s != "" {
			return s
		}
	}
	return strings.TrimSpace(item.Source)
}

func resolveItemAgentBrand(item Item) (kind, display string, ok bool) {
	if k, d, ok := agentBrandFromKind(itemSourceAgentKind(item)); ok {
		return k, d, true
	}
	if k, d, ok := agentBrandFromID(itemSourceAgentID(item)); ok {
		return k, d, true
	}
	if session := itemSourceSession(item); session != "" {
		if name, _, found := strings.Cut(sessionIdentity(session), " 会话"); found && name != "Agent" {
			if k, d, ok := agentBrandFromKind(name); ok {
				return k, d, true
			}
			return "", name, true
		}
	}
	return "", "", false
}

// Use the retained source agent kind (preferred) or legacy ID/session identity,
// never the project name or memory text.
func recentAgentIcon(item Item) *ui.SVG {
	if kind, _, ok := resolveItemAgentBrand(item); ok && kind != "" {
		return agentBrandIcon(kind)
	}
	return kitui.IconDoc
}

func sourceAgentName(item Item) string {
	if _, display, ok := resolveItemAgentBrand(item); ok && display != "" {
		return display
	}
	return "Agent 未记录"
}
