package hooks

import (
	"bytes"
	"encoding/json"
	"maps"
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
