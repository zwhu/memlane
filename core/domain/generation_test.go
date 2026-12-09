package domain

import (
	"errors"
	"testing"
)

func TestValidateGenerationProfileAntigravityCustomSelection(t *testing.T) {
	validCases := []GenerationProfile{
		{
			Mode:            "agent_bridge",
			BridgeKind:      "antigravity",
			Model:           "Gemini 4 Neon (XHigh)",
		},
		{
			Mode:            "agent_bridge",
			BridgeKind:      "antigravity",
			Model:           "gemini-4-neon",
			AgentModelMode:  "custom",
		},
		{
			Mode:            "agent_bridge",
			BridgeKind:      "antigravity",
			Model:           "gemini-4-neon",
			AgentModelMode:  "custom",
			ReasoningEffort: "low",
		},
	}
	for _, p := range validCases {
		if err := ValidateGenerationProfile(p); err != nil {
			t.Errorf("ValidateGenerationProfile(%+v) = %v, want nil", p, err)
		}
	}

	invalidCases := []GenerationProfile{
		{
			Mode:            "agent_bridge",
			BridgeKind:      "antigravity",
			Model:           "gemini-4-neon",
			ReasoningEffort: "low", // missing AgentModelMode="custom"
		},
		{
			Mode:            "agent_bridge",
			BridgeKind:      "antigravity",
			BridgeProvider:  "google", // fixed-provider CLI must omit BridgeProvider
			Model:           "gemini-4-neon",
			AgentModelMode:  "custom",
			ReasoningEffort: "low",
		},
		{
			Mode:            "agent_bridge",
			BridgeKind:      "antigravity",
			Model:           "gemini-4-neon",
			AgentModelMode:  "custom",
			ReasoningEffort: "bad effort!",
		},
	}
	for _, p := range invalidCases {
		if err := ValidateGenerationProfile(p); !errors.Is(err, ErrInvalidArgument) {
			t.Errorf("ValidateGenerationProfile(%+v) = %v, want ErrInvalidArgument", p, err)
		}
	}
}
