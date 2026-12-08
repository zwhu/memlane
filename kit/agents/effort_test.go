package agents

import "testing"

func TestRecommendedExtractionEffort(t *testing.T) {
	tests := []struct {
		name      string
		supported []string
		want      string
	}{
		{"deepseek_flash_no_mid_tiers", []string{"off", "high", "max"}, "off"},
		{"codex_full_tiers", []string{"none", "minimal", "low", "medium", "high", "xhigh"}, "low"},
		{"trae_mid_and_high", []string{"medium", "high"}, "medium"},
		{"only_high_tiers", []string{"high", "max"}, ""},
		{"opaque_host_empty", nil, ""},
	}
	for _, tc := range tests {
		if got := RecommendedExtractionEffort(tc.supported); got != tc.want {
			t.Errorf("%s: RecommendedExtractionEffort(%v) = %q, want %q", tc.name, tc.supported, got, tc.want)
		}
	}
}

func TestLowerExtractionEffort(t *testing.T) {
	if rec, ok := LowerExtractionEffort([]string{"off", "high", "max"}, "high"); !ok || rec != "off" {
		t.Fatalf("expected off for high deepseek-flash, got (%q, %v)", rec, ok)
	}
	if rec, ok := LowerExtractionEffort([]string{"off", "high", "max"}, "off"); ok || rec != "" {
		t.Fatalf("expected no downgrade when already off, got (%q, %v)", rec, ok)
	}
	if rec, ok := LowerExtractionEffort([]string{"none", "low", "medium", "high", "xhigh"}, "xhigh"); !ok || rec != "low" {
		t.Fatalf("expected low for xhigh codex, got (%q, %v)", rec, ok)
	}
	if rec, ok := LowerExtractionEffort(nil, "high"); ok || rec != "" {
		t.Fatalf("expected silent result for opaque host, got (%q, %v)", rec, ok)
	}
}
