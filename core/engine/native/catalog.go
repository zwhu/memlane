package native

import (
	"strings"
	"time"
)

func isoText(raw string) string {
	raw = strings.TrimSpace(raw)
	if len(raw) >= 19 && raw[10] == ' ' {
		return raw[:10] + "T" + raw[11:]
	}
	return raw
}
func parseTimestamp(raw string) time.Time {
	raw = isoText(raw)
	if len(raw) < 19 || raw[10] != 'T' || strings.Contains(raw, ",") {
		return time.Time{}
	}
	for _, layout := range []string{time.RFC3339Nano, "2006-01-02T15:04:05"} {
		stamp, err := time.Parse(layout, raw)
		if err == nil && stamp.Year() > 0 {
			return stamp
		}
	}
	return time.Time{}
}

func listField(meta map[string]any, key string) []string {
	switch values := meta[key].(type) {
	case []any:
		out := make([]string, 0, len(values))
		for _, value := range values {
			if s, ok := value.(string); ok && s != "" {
				out = append(out, s)
			}
		}
		return out
	case []string:
		return values
	case string:
		if values != "" {
			return []string{values}
		}
	}
	return []string{}
}
