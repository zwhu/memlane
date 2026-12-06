package gateway

import (
	"encoding/json"
	"testing"

	"github.com/zwhu/memlane/core/gateway/tracepolicy"
)

func codexCaptureBody(t *testing.T, fields map[string]any) string {
	t.Helper()
	encoded, err := json.Marshal(fields)
	must(t, err)
	return string(encoded)
}

func TestCodexCapturePolicyConservative(t *testing.T) {
	title := tracepolicy.CodexTitleTemplate + "Write a Go test."
	summary := tracepolicy.CodexSummaryTemplate + "User: Fix a typo."
	for _, tc := range []struct{ question, answer, rule string }{
		{title, `{"title":"Check test"}`, "codex_title"},
		{summary, `{"summary":"Fixed a typo","next_action":null}`, "codex_summary"},
		{summary, `{"next_action":"","summary":"Fixed a typo"}`, "codex_summary"},
		{summary, `{"summary":"Fixed a typo"}`, ""},
		{title, `{"title":"Check test","title":"Check it again"}`, ""},
		{title, `{"title":"Check test","extra":true}`, ""},
		{title, `{"title":"Check test"} Explanation`, ""},
		{tracepolicy.CodexTitleTemplate, `{"title":"Check test"}`, ""},
		{"Review this prompt: " + title, `{"title":"Check test"}`, ""},
	} {
		if rule := tracepolicy.CodexAuxiliaryRule(tc.question, tc.answer); rule != tc.rule {
			t.Errorf("output %s classified as %q, want %q", tc.answer, rule, tc.rule)
		}
	}
}

func TestCodexCapturePairKeepsUncertainSources(t *testing.T) {
	s, store, _ := testServer(t, nil)
	manage(t, s, "PUT", "/api/projects/p/acl/agent", `{"access":"maintain","capture":true,"auto_process":true}`, 200)
	for _, tc := range []struct {
		session, promptTurn, stopTurn, submitTranscript, stopTranscript string
		explicitSource, manual                                          bool
	}{
		{"durable", "t1", "t1", "path", "path", false, false},
		{"missing-submit-fact", "t1", "t1", "", "null", false, false},
		{"missing-stop-fact", "t1", "t1", "null", "", false, false},
		{"known-subagent", "t1", "t1", "null", "null", true, false},
		{"manual", "t1", "t1", "null", "null", false, true},
		{"approximate-pair", "", "t1", "null", "null", false, false},
	} {
		t.Run(tc.session, func(t *testing.T) {
			agentRequest(t, s, "/recall", codexCaptureBody(t, map[string]any{"project_id": "p",
				"session_id": tc.session, "turn_id": tc.promptTurn, "query": tracepolicy.CodexTitleTemplate + "Same title and question.",
				"capture_provenance": map[string]any{"transcript": tc.submitTranscript}}), 200)
			stop := map[string]any{"project_id": "p", "session_id": tc.session, "turn_id": tc.stopTurn, "message_id": "t1", "host": "codex",
				"content":            map[string]any{"answer": `{"title":"Same title"}`},
				"capture_provenance": map[string]any{"transcript": tc.stopTranscript, "explicit_source": tc.explicitSource}}
			if tc.manual {
				stop["mode"] = "manual"
			}
			got := agentRequest(t, s, "/ingest", codexCaptureBody(t, stop), 202)
			if got["archived"] != true || got["auxiliary_kind"] != nil {
				t.Fatalf("ordinary capture receipt: %+v", got)
			}
		})
	}
	var marked int
	must(t, store.DB().QueryRow(`SELECT count(*) FROM messages WHERE kind='capture_qa' AND auxiliary_kind<>''`).Scan(&marked))
	if marked != 0 {
		t.Fatal("uncertain source was labeled auxiliary")
	}
}
