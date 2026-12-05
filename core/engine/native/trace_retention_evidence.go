package native

import (
	"encoding/json"
	"io"
	"regexp"
	"strings"
)

var traceRetentionMarker = regexp.MustCompile(`⟦(?:media omitted; chars=[0-9]+|omitted [0-9]+ runes|omitted members)⟧`)

func retainedTraceFields(payload map[string]any) map[string]bool {
	meta, ok := payload["trace_retention"].(map[string]any)
	if !ok {
		return nil
	}
	switch meta["version"] {
	case float64(1), json.Number("1"), 1:
	default:
		return nil
	}
	out := make(map[string]bool)
	switch fields := meta["fields"].(type) {
	case []any:
		for _, key := range fields {
			if name, ok := key.(string); ok {
				out[name] = true
			}
		}
	case []string:
		for _, key := range fields {
			out[key] = true
		}
	}
	return out
}

func appendRetainedTraceValues(out []string, value any, unpack bool) []string {
	switch v := value.(type) {
	case string:
		if unpack {
			var decoded any
			d := json.NewDecoder(strings.NewReader(v))
			d.UseNumber()
			var extra any
			if d.Decode(&decoded) == nil && d.Decode(&extra) == io.EOF {
				switch decoded.(type) {
				case map[string]any, []any:
					return appendRetainedTraceValues(out, decoded, false)
				}
			}
		}
		for _, part := range traceRetentionMarker.Split(v, -1) {
			if normalized := normalizeForPhraseMatch(part); normalized != "" {
				out = append(out, normalized)
			}
		}
	case []any:
		for _, child := range v {
			out = appendRetainedTraceValues(out, child, unpack)
		}
	case map[string]any:
		for key, child := range v {
			if marker, ok := child.(string); ok && marker == "⟦omitted members⟧" && strings.HasPrefix(key, "_memlane_omitted") {
				continue
			}
			out = appendRetainedTraceValues(out, child, unpack)
		}
	case json.Number:
		out = append(out, v.String())
	case bool, float64, int:
		raw, _ := json.Marshal(v)
		out = append(out, string(raw))
	}
	return out
}
