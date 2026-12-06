package app

import (
	"fmt"
	"slices"
	"strings"
)

type agentBrandSpec struct {
	kind, display string
	aliases       []string
}

var knownAgentBrands = []agentBrandSpec{
	{"trae_ide", "TRAE CN", []string{"trae_ide", "trae-ide", "trae_cn", "trae-cn", "traecn", "trae ide"}},
	{"traex", "TRAE CLI", []string{"traex", "trae_cli", "trae-cli", "traecli"}},
	{"claude_code", "Claude Code", []string{"claude_code", "claude-code", "claudecode", "claude"}},
	{"codex", "Codex", []string{"codex"}},
	{"antigravity", "Agy", []string{"antigravity", "agy"}},
	{"gemini", "Gemini", []string{"gemini"}},
	{"pi", "pi", []string{"pi"}},
	{"opencode", "opencode", []string{"opencode"}},
	{"cursor", "Cursor", []string{"cursor"}},
}

func agentBrandFromKind(raw string) (string, string, bool) {
	lower := strings.ToLower(strings.TrimSpace(raw))
	for _, spec := range knownAgentBrands {
		if lower != "" && (lower == spec.kind || lower == strings.ToLower(spec.display) || slices.Contains(spec.aliases, lower)) {
			return spec.kind, spec.display, true
		}
	}
	return "", "", false
}

func agentBrandFromID(raw string) (string, string, bool) {
	lower := strings.ToLower(strings.TrimSpace(raw))
	for _, spec := range knownAgentBrands {
		for _, alias := range spec.aliases {
			if lower == alias || (strings.HasPrefix(lower, alias) && (lower[len(alias)] == '-' || lower[len(alias)] == '_')) {
				return spec.kind, spec.display, true
			}
		}
	}
	return "", "", false
}

func shortenSessionKey(key string) string {
	if r := []rune(key); len(r) > 18 {
		return string(r[:8]) + "…" + string(r[len(r)-8:])
	}
	return key
}

// Stable host identity is separate from the first captured question. A paused
// capture may first see a much later turn, and the official detail is a tail.
func sessionIdentity(id string) string {
	lowerID := strings.ToLower(id)
	for _, p := range []struct{ prefix, host string }{
		{"antigravity-", "Agy"}, {"agy-", "Agy"}, {"gemini-", "Gemini"},
		{"trae_ide-", "TRAE CN"}, {"traex-", "TRAE CLI"}, {"pi-", "pi"}, {"opencode-", "opencode"},
	} {
		if strings.HasPrefix(lowerID, p.prefix) {
			return p.host + " 会话 · " + shortenSessionKey(id)
		}
	}
	host, key, ok := strings.Cut(id, "_")
	if !ok {
		return "Agent 会话 · " + shortenSessionKey(id)
	}
	if _, display, found := agentBrandFromKind(host); found {
		host = display
	}
	return host + " 会话 · " + shortenSessionKey(key)
}

func sessionIdentityWithAgent(id, agentID string) string {
	return sessionIdentityWithAgentKind(id, agentID, "")
}

func sessionIdentityWithAgentKind(id, agentID, agentKind string) string {
	id = strings.TrimSpace(id)
	_, display, ok := agentBrandFromKind(agentKind)
	if !ok {
		_, display, ok = agentBrandFromID(agentID)
	}
	if !ok {
		return sessionIdentity(id)
	}
	key := id
	if prefix, rest, has := strings.Cut(id, "_"); has && rest != "" {
		if _, prefixDisplay, prefixOK := agentBrandFromID(prefix); prefixOK && prefixDisplay == display {
			key = rest
		}
	}
	return display + " 会话 · " + shortenSessionKey(key)
}

func itemSessionIdentity(i Item) string {
	return sessionIdentityWithAgentKind(i.ID, itemSourceAgentID(i), itemSourceAgentKind(i))
}
func sessionCoverage(d SessionDetail) string {
	return fmt.Sprintf("已保存 %d 轮问答 · %d 条工具记录", d.Count, d.ToolCount)
}
func sessionHistoryMissing(i Item) bool {
	return i.Detail != nil && i.Detail.HistoryAvailable != nil && !*i.Detail.HistoryAvailable
}
func sessionHasTopic(i Item) bool {
	t := strings.TrimSpace(i.Title)
	return t != "" && t != i.ID && t != "来源会话"
}

func subagentRoleLabel(s *Session) string {
	if s == nil {
		return ""
	}
	return strings.TrimSpace(s.SubagentRole)
}

func subagentBadgeLabel(s *Session) string {
	if role := subagentRoleLabel(s); role != "" {
		if role == "btw" {
			return role
		}
		return "子会话 · " + role
	}
	return "子会话"
}

func sessionFallbackTitle(i Item) string {
	if i.Session != nil && i.Session.IsSubagent {
		if subagentRoleLabel(i.Session) != "" {
			return subagentBadgeLabel(i.Session)
		}
		return "子会话 · " + itemSessionIdentity(i)
	}
	return itemSessionIdentity(i)
}

func sessionDisplaySummary(i Item) string {
	if i.SessionSummary != "" && i.Session != nil && i.Session.IsSubagent && sessionHasTopic(i) {
		if role := subagentRoleLabel(i.Session); role != "" {
			return role + " · " + i.SessionSummary
		}
	}
	return i.SessionSummary
}

func sessionReadableParentTitle(i Item) string {
	if sessionHasTopic(i) {
		return strings.TrimSpace(i.Title)
	}
	return itemSessionIdentity(i)
}

func sessionSourceAgentDisplay(i Item) string {
	if name := sourceAgentName(i); name != "Agent 未记录" {
		return name
	}
	return orDefault(itemSourceAgentID(i), "Agent 未记录")
}

func codexAuxiliaryLabel(kind string) string {
	return map[string]string{"codex_title": "Codex 标题", "codex_summary": "Codex 摘要"}[kind]
}
