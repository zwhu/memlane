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
	return fmt.Sprintf("已保存 %d 轮问答 · %d 条工具记录", d.Count, d.ToolCount)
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
	if i.SessionSummary == "" {
		return ""
	}
	if i.Session != nil && i.Session.IsSubagent && sessionHasTopic(i) {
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

func sessionHistoryMissing(i Item) bool {
	return i.Detail != nil && i.Detail.HistoryAvailable != nil && !*i.Detail.HistoryAvailable
}

func sessionSourceAgentDisplay(i Item) string {
	name := sourceAgentName(i)
	if name != "Agent 未记录" {
		return name
	}
	if agent := itemSourceAgentID(i); agent != "" {
		return agent
	}
	return name
}

func codexAuxiliaryLabel(kind string) string { return reading.CodexAuxiliaryLabel(kind) }
