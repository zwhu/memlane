package domain

import "testing"

func TestToolEvidenceEffectiveFollowsAValidProjectOverride(t *testing.T) {
	for _, raw := range []string{"", " {}", "null", "{", `{"enabled":"true"}`, `{"enabled":null}`} {
		if ParseToolEvidenceEnabled(raw) != nil || !ToolEvidenceEffective(`{"enabled":true}`, raw) ||
			!ToolEvidenceEffective(raw, "") || ToolEvidenceEffective(`{"enabled":false}`, raw) {
			t.Errorf("unexpected fallback for %q", raw)
		}
	}
	if ToolEvidenceEffective(`{"enabled":true}`, `{"enabled":false}`) ||
		!ToolEvidenceEffective(`{"enabled":false}`, `{"enabled":true}`) ||
		ToolEvidenceEffective("", `{"enabled":false}`) {
		t.Fatal("explicit project override did not take precedence")
	}
}
