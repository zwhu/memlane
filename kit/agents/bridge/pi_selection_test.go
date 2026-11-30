package bridge

import (
	"testing"

	"github.com/zwhu/memlane/kit/agents"
)

func TestPiRejectsUnconfirmedExplicitThinkingLevelBeforePrompt(t *testing.T) {
	opts, _ := cliOptions(t, "pi", "normal")
	opts.Defaults.Source = agents.ExplicitModelSource
	_, err := ExecutePi(t.Context(), opts, makeRequest(t, true))
	requireBridgeError(t, err, "pi_thinking_level_changed")
}
