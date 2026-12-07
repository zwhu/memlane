package hooks

import (
	"bytes"
	"cmp"
	"encoding/json"
	"maps"
	"path/filepath"
	"strings"
)

const MaxCodexCapturePromptRunes = 32000

// CaptureProvenance describes source facts without forwarding a host path.
type CaptureProvenance struct {
	Transcript     string `json:"transcript"`
	ExplicitSource bool   `json:"explicit_source,omitempty"`
	Incomplete     bool   `json:"incomplete,omitempty"`
}

func codexCaptureProvenance(in object) CaptureProvenance {
	var out CaptureProvenance
	for _, fields := range []object{in, readEntry(in)} {
		for _, key := range []string{"transcript_path", "transcriptPath"} {
			value, present := fields[key]
			if !present {
				continue
			}
			state := "unknown"
			switch value.(type) {
			case nil:
				state = "null"
			case string:
				if stringField(fields, key) != "" {
					state = "path"
				}
			}
			if out.Transcript != "" && state != out.Transcript {
				out.Transcript = "unknown"
			} else {
				out.Transcript = state
			}
		}
		if stringField(fields, "parent_session_id", "parent_thread_id", "subagent_role", "agent_id", "agent_type", "thread_source", "source") != "" {
			out.ExplicitSource = true
		}
		if fields["source"] != nil || fields["subagent"] != nil || fields["is_subagent"] == true {
			out.ExplicitSource = true
		}
	}
	return out
}

func captureFields(in object) object {
	if entry := readEntry(in); entry != nil {
		fields := maps.Clone(in)
		maps.Copy(fields, entry)
		return fields
	}
	return in
}

func readEntry(in object) object {
	entry, _ := in["entry"].(object)
	return entry
}

// A saved Codex /btw thread has a distinct source in its rollout header.
// Ordinary forks also carry forked_from_id, so that ID alone cannot identify one.
func codexBTWParent(in object, sessionID string) string {
	if !isUUID(sessionID) {
		return ""
	}
	path := stringField(in, "transcript_path", "transcriptPath")
	if entryPath := stringField(readEntry(in), "transcript_path", "transcriptPath"); entryPath != "" {
		path = entryPath
	}
	header, err := readRegularFileHead(path, maxTranscriptHeadBytes)
	if err != nil || len(header) == 0 {
		return ""
	}
	var meta struct {
		Type    string `json:"type"`
		Payload struct {
			ID     string `json:"id"`
			Source string `json:"thread_source"`
			Parent string `json:"forked_from_id"`
		} `json:"payload"`
	}
	line, _, _ := bytes.Cut(header, []byte{'\n'})
	if json.Unmarshal(line, &meta) != nil || meta.Type != "session_meta" ||
		meta.Payload.Source != "tui_side_chat" || meta.Payload.ID != sessionID ||
		!isUUID(meta.Payload.Parent) || strings.EqualFold(meta.Payload.Parent, sessionID) {
		return ""
	}
	return meta.Payload.Parent
}

type codexSessionMeta struct {
	Type    string `json:"type"`
	Payload struct {
		ID             string          `json:"id"`
		ParentThreadID string          `json:"parent_thread_id"`
		ThreadSource   string          `json:"thread_source"`
		ForkedFromID   string          `json:"forked_from_id"`
		AgentPath      string          `json:"agent_path"`
		AgentNickname  string          `json:"agent_nickname"`
		SourceRaw      json.RawMessage `json:"source"`
		Source         struct {
			Subagent struct {
				ThreadSpawn struct {
					ParentThreadID string `json:"parent_thread_id"`
					AgentPath      string `json:"agent_path"`
					AgentNickname  string `json:"agent_nickname"`
					AgentRole      string `json:"agent_role"`
				} `json:"thread_spawn"`
			} `json:"subagent"`
		} `json:"-"`
	} `json:"payload"`
}

func readCodexSessionMeta(path string) (codexSessionMeta, bool) {
	if path == "" {
		return codexSessionMeta{}, false
	}
	header, err := readRegularFileHead(path, maxTranscriptHeadBytes)
	if err != nil || len(header) == 0 {
		return codexSessionMeta{}, false
	}
	var meta codexSessionMeta
	line, _, _ := bytes.Cut(header, []byte{'\n'})
	if json.Unmarshal(line, &meta) != nil || meta.Type != "session_meta" {
		return codexSessionMeta{}, false
	}
	trimmedSource := bytes.TrimSpace(meta.Payload.SourceRaw)
	if len(trimmedSource) > 0 && trimmedSource[0] == '{' {
		_ = json.Unmarshal(trimmedSource, &meta.Payload.Source)
	}
	return meta, true
}

func codexAgentPathRole(rawPath string) string {
	rawPath = strings.TrimSpace(rawPath)
	if rawPath == "" {
		return ""
	}
	base := filepath.Base(strings.TrimRight(rawPath, "/"))
	if base == "" || base == "." || base == "/" || base == "root" {
		return ""
	}
	return base
}

func sanitizeCodexSubagentRole(candidate string) string {
	candidate = strings.TrimSpace(candidate)
	if candidate == "" || strings.EqualFold(candidate, "btw") || !isValidRoleName(candidate) {
		return ""
	}
	return candidate
}

func resolveCodexSubagent(event string, in object, sessionID string) (childSessionID, parentSessionID, role string) {
	fields := captureFields(in)
	agentID := stringField(fields, "agent_id")
	agentType := stringField(fields, "agent_type")
	agentTranscriptPath := stringField(fields, "agent_transcript_path", "agentTranscriptPath")
	transcriptPath := stringField(fields, "transcript_path", "transcriptPath")

	var meta codexSessionMeta
	var hasMeta bool
	if agentTranscriptPath != "" {
		meta, hasMeta = readCodexSessionMeta(agentTranscriptPath)
	} else if event != SubagentStop && transcriptPath != "" {
		meta, hasMeta = readCodexSessionMeta(transcriptPath)
	}

	isSubagentMeta := hasMeta && (meta.Payload.ThreadSource == "subagent" || strings.TrimSpace(meta.Payload.Source.Subagent.ThreadSpawn.ParentThreadID) != "")
	isSubagentInput := (event == SubagentStop || event == PostToolUse || event == PostToolUseFailure) &&
		agentID != "" && !strings.EqualFold(agentID, sessionID)
	if !isSubagentMeta && !isSubagentInput {
		return "", "", ""
	}
	if !isSubagentMeta {
		meta = codexSessionMeta{}
	}

	childSessionID = cmp.Or(agentID, strings.TrimSpace(meta.Payload.ID))
	parentFromInput := ""
	if sessionID != "" && !strings.EqualFold(sessionID, childSessionID) {
		parentFromInput = sessionID
	}
	spawn := meta.Payload.Source.Subagent.ThreadSpawn
	parentSessionID = cmp.Or(
		strings.TrimSpace(meta.Payload.ParentThreadID),
		strings.TrimSpace(spawn.ParentThreadID),
		stringField(fields, "parent_session_id", "parent_thread_id"),
		parentFromInput,
	)
	if childSessionID == "" || parentSessionID == "" || strings.EqualFold(childSessionID, parentSessionID) {
		return "", "", ""
	}

	var candidates []string
	if r := strings.TrimSpace(spawn.AgentRole); r != "" && !strings.EqualFold(r, "default") {
		candidates = append(candidates, r)
	}
	if r := codexAgentPathRole(cmp.Or(meta.Payload.AgentPath, spawn.AgentPath)); r != "" {
		candidates = append(candidates, r)
	}
	if agentType != "" && !strings.EqualFold(agentType, "default") {
		candidates = append(candidates, agentType)
	}
	if r := strings.TrimSpace(cmp.Or(meta.Payload.AgentNickname, spawn.AgentNickname)); r != "" {
		candidates = append(candidates, r)
	}
	if agentType != "" {
		candidates = append(candidates, agentType)
	}
	role = "subagent"
	for _, c := range candidates {
		if valid := sanitizeCodexSubagentRole(c); valid != "" {
			role = valid
			break
		}
	}
	return childSessionID, parentSessionID, role
}
