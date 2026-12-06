package app

import (
	"fmt"
	"strings"

	"github.com/zwhu/memlane/app/reading"
)

func agentBrandFromKind(raw string) (kind, display string, ok bool) {
	return reading.AgentBrandFromKind(raw)
}

func agentBrandFromID(raw string) (kind, display string, ok bool) {
	return reading.AgentBrandFromID(raw)
}

func sessionIdentity(id string) string { return reading.SessionIdentity(id) }

func sessionIdentityWithAgent(id, agentID string) string {
	return reading.SessionIdentityWithAgent(id, agentID)
}

func sessionIdentityWithAgentKind(id, agentID, agentKind string) string {
	return reading.SessionIdentityWithAgentKind(id, agentID, agentKind)
}

func itemSessionIdentity(i Item) string {
	return reading.SessionIdentityWithAgentKind(i.ID, itemSourceAgentID(i), itemSourceAgentKind(i))
}
func sessionCoverage(d SessionDetail) string {
	return fmt.Sprintf("已保存 %d 轮问答 · %d 条工具轨迹", d.Count, d.ToolCount)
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

// sessionCompactListSummary formats the raw-record row metadata concisely so it
// fits between the "会话" tag and the timestamp in the 360px list pane without
// truncating mid-word (e.g. "2 轮问答", "139 条轨迹", "4 轮 · 153 轨迹").
func sessionCompactListSummary(i Item) string {
	raw := strings.TrimSpace(i.SessionSummary)
	if raw == "" {
		return ""
	}
	compact := compactSessionCoverage(raw)
	if i.Session != nil && i.Session.IsSubagent && sessionHasTopic(i) {
		if role := subagentRoleLabel(i.Session); role != "" {
			return role + " · " + compact
		}
	}
	return compact
}

func compactSessionCoverage(summary string) string {
	var qas, tools int
	if n, err := fmt.Sscanf(summary, "已保存 %d 轮问答 · %d 条工具轨迹", &qas, &tools); err == nil && n == 2 {
		switch {
		case qas > 0 && tools == 0:
			return fmt.Sprintf("%d 轮问答", qas)
		case qas == 0 && tools > 0:
			return fmt.Sprintf("%d 条轨迹", tools)
		case qas == 0 && tools == 0:
			return "暂无问答"
		default:
			return fmt.Sprintf("%d 轮 · %d 轨迹", qas, tools)
		}
	}
	return summary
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

func codexAuxiliaryLabel(kind string) string { return reading.CodexAuxiliaryLabel(kind) }
