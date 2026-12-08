package agents

import (
	"slices"
	"strings"
)

// extractionEffortPreference orders reasoning/thinking efforts from most
// cost-effective for structured background extraction to higher-overhead tiers.
var extractionEffortPreference = []string{"low", "minimal", "off", "none", "medium"}

// RecommendedExtractionEffort returns the preferred lower-overhead reasoning
// effort for background memory extraction from a model's actually supported
// levels. Returns "" when no lower-overhead level is supported or the host
// manages reasoning effort opaquely.
func RecommendedExtractionEffort(supported []string) string {
	if len(supported) == 0 {
		return ""
	}
	for _, want := range extractionEffortPreference {
		for _, candidate := range supported {
			if strings.EqualFold(strings.TrimSpace(candidate), want) {
				return candidate
			}
		}
	}
	return ""
}

// IsHighReasoningEffort reports whether an effort level corresponds to deep
// thinking that can significantly increase latency and output token usage.
func IsHighReasoningEffort(effort string) bool {
	switch strings.ToLower(strings.TrimSpace(effort)) {
	case "high", "xhigh", "max":
		return true
	default:
		return false
	}
}

// LowerExtractionEffort returns a recommended lower effort when the current
// effective effort is high and the model actually supports a lower level.
func LowerExtractionEffort(supported []string, current string) (string, bool) {
	if !IsHighReasoningEffort(current) {
		return "", false
	}
	rec := RecommendedExtractionEffort(supported)
	if rec == "" || strings.EqualFold(strings.TrimSpace(rec), strings.TrimSpace(current)) {
		return "", false
	}
	if !slices.Contains(supported, rec) {
		return "", false
	}
	return rec, true
}
