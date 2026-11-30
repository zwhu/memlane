package hooks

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

func readEntry(in object) object {
	entry, _ := in["entry"].(object)
	return entry
}
