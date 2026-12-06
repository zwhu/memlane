package domain

import "testing"

func TestToolGraphEffectiveFollowsAValidProjectOverride(t *testing.T) {
	for _, raw := range []string{"", " {}", "null", "{", `{"enabled":"true"}`, `{"enabled":null}`} {
		if ParseToolGraphEnabled(raw) != nil || !ToolGraphEffective(`{"enabled":true}`, raw) ||
			!ToolGraphEffective(raw, "") || ToolGraphEffective(`{"enabled":false}`, raw) {
			t.Errorf("unexpected fallback for %q", raw)
		}
	}
	if ToolGraphEffective(`{"enabled":true}`, `{"enabled":false}`) ||
		!ToolGraphEffective(`{"enabled":false}`, `{"enabled":true}`) ||
		ToolGraphEffective("", `{"enabled":false}`) {
		t.Fatal("explicit project override did not take precedence")
	}
}
