package reading

import "strings"

type agentBrandSpec struct {
	kind    string
	display string
	aliases []string
}

var knownAgentBrands = []agentBrandSpec{
	{kind: "trae_ide", display: "TRAE CN", aliases: []string{"trae_ide", "trae-ide", "trae_cn", "trae-cn", "traecn"}},
	{kind: "traex", display: "TRAE CLI", aliases: []string{"traex", "trae_cli", "trae-cli", "traecli"}},
	{kind: "claude_code", display: "Claude Code", aliases: []string{"claude_code", "claude-code", "claudecode", "claude"}},
	{kind: "codex", display: "Codex", aliases: []string{"codex"}},
	{kind: "antigravity", display: "Gemini App", aliases: []string{"antigravity", "agy", "gemini_app", "gemini-app", "geminiapp"}},
	{kind: "gemini", display: "Gemini", aliases: []string{"gemini"}},
	{kind: "pi", display: "pi", aliases: []string{"pi"}},
	{kind: "opencode", display: "OpenCode", aliases: []string{"opencode"}},
	{kind: "cursor", display: "Cursor", aliases: []string{"cursor"}},
}

func AgentBrandFromKind(raw string) (kind, display string, ok bool) {
	lower := strings.ToLower(strings.TrimSpace(raw))
	if lower == "" {
		return "", "", false
	}
	for _, spec := range knownAgentBrands {
		if lower == spec.kind || lower == strings.ToLower(spec.display) {
			return spec.kind, spec.display, true
		}
		for _, alias := range spec.aliases {
			if lower == alias {
				return spec.kind, spec.display, true
			}
		}
	}
	return "", "", false
}

func AgentBrandFromID(raw string) (kind, display string, ok bool) {
	lower := strings.ToLower(strings.TrimSpace(raw))
	if lower == "" {
		return "", "", false
	}
	for _, spec := range knownAgentBrands {
		for _, alias := range spec.aliases {
			if lower == alias {
				return spec.kind, spec.display, true
			}
			if strings.HasPrefix(lower, alias) {
				next := lower[len(alias)]
				if next == '-' || next == '_' {
					return spec.kind, spec.display, true
				}
			}
		}
	}
	return "", "", false
}

func ShortenSessionKey(key string) string {
	r := []rune(key)
	if len(r) > 18 {
		return string(r[:8]) + "…" + string(r[len(r)-8:])
	}
	return key
}

// SessionIdentity derives a stable display label from a raw session identifier.
func SessionIdentity(id string) string {
	var host, key string
	lowerID := strings.ToLower(id)
	switch {
	case strings.HasPrefix(lowerID, "antigravity-"), strings.HasPrefix(lowerID, "agy-"):
		host, key = "Gemini App", id
	case strings.HasPrefix(lowerID, "gemini-"):
		host, key = "Gemini", id
	case strings.HasPrefix(lowerID, "trae_ide-"):
		host, key = "TRAE CN", id
	case strings.HasPrefix(lowerID, "traex-"):
		host, key = "TRAE CLI", id
	case strings.HasPrefix(lowerID, "pi-"):
		host, key = "pi", id
	case strings.HasPrefix(lowerID, "opencode-"):
		host, key = "OpenCode", id
	default:
		var ok bool
		host, key, ok = strings.Cut(id, "_")
		if !ok {
			host, key = "Agent", id
		}
		switch strings.ToLower(host) {
		case "codex":
			host = "Codex"
		case "claude":
			host = "Claude Code"
		case "pi":
			host = "pi"
		case "opencode":
			host = "OpenCode"
		case "traex":
			host = "TRAE CLI"
		case "antigravity", "agy":
			host = "Gemini App"
		case "gemini":
			host = "Gemini"
		case "cursor":
			host = "Cursor"
		}
	}
	return host + " 会话 · " + ShortenSessionKey(key)
}

func SessionIdentityWithAgent(id, agentID string) string {
	return SessionIdentityWithAgentKind(id, agentID, "")
}

func SessionIdentityWithAgentKind(id, agentID, agentKind string) string {
	id = strings.TrimSpace(id)
	_, display, ok := AgentBrandFromKind(agentKind)
	if !ok {
		_, display, ok = AgentBrandFromID(agentID)
	}
	if ok {
		key := id
		if prefix, rest, hasUnderscore := strings.Cut(id, "_"); hasUnderscore && rest != "" {
			if _, prefixDisplay, prefixOK := AgentBrandFromID(prefix); prefixOK && prefixDisplay == display {
				key = rest
			}
		}
		return display + " 会话 · " + ShortenSessionKey(key)
	}
	return SessionIdentity(id)
}

func CodexAuxiliaryLabel(kind string) string {
	switch kind {
	case "codex_title":
		return "Codex 标题"
	case "codex_summary":
		return "Codex 摘要"
	default:
		return ""
	}
}
