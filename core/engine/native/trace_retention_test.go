package native

import (
	"encoding/json"
	"strings"
	"testing"
	"unicode/utf8"
)

func TestTraceRetentionEvidenceUsesOnlyRealFragments(t *testing.T) {
	payload := map[string]any{
		"origin_function": "run_command", "status": "error",
		"method_params":       map[string]any{"command": "cat retained-parameter.go", "Content": "⟦file content omitted; chars=900⟧"},
		"method_return_value": `{"stderr":"real retained start ⟦omitted 420 runes⟧ real retained ending","image":"⟦media omitted; chars=12000⟧","_memlane_omitted":"⟦omitted members⟧"}`,
		"result":              map[string]any{"message": "unique result fragment"},
		"output":              []any{"independent phrase ⟦omitted 83 runes⟧ suffix", "independent phrase suffix", "⟦omitted members⟧"},
		"error_message":       "runner timeout ⟦omitted 4000 runes⟧ process group terminated",
		"trace_retention":     map[string]any{"version": json.Number("1"), "fields": []any{"method_params", "method_return_value", "output", "error_message"}},
	}
	entry := sourceEntryTexts{Kind: RawEntryKindTrace, ToolValues: traceSourceValues(payload)}
	for _, phrase := range []string{"real retained start", "real retained ending", "cat retained-parameter.go", "runner timeout", "process group terminated", "unique result fragment", "independent phrase suffix"} {
		if !matchesSourcePhrase(entry, "tool", phrase) {
			t.Errorf("rejected genuine evidence %q", phrase)
		}
	}
	for _, phrase := range []string{"retained start real retained ending", "runner timeout process group terminated", "omitted 420 runes", "media omitted", "chars=12000", "file content omitted", "chars=900", "omitted members", "removed middle secret", "_memlane_omitted"} {
		if matchesSourcePhrase(entry, "tool", phrase) {
			t.Errorf("accepted generated or missing evidence %q", phrase)
		}
	}
	row := RawEntryRow{Kind: RawEntryKindTrace, Payload: payload}
	distilled, _ := distillTraceContent(row)
	for _, summary := range []string{traceSnippet(row), distilled} {
		if utf8.RuneCountInString(summary) > 400 || !strings.Contains(summary, "runner timeout") {
			t.Errorf("bad summary length or diagnostics: %s", summary)
		}
	}
	legacy := sourceEntryTexts{Kind: RawEntryKindTrace, ToolValues: traceSourceValues(map[string]any{
		"method_return_value": map[string]any{"stderr": "old structure diagnostic"},
		"result":              `{"message":"old inside a string"}`,
	})}
	for _, phrase := range []string{"old structure diagnostic", "old inside a string"} {
		if !matchesSourcePhrase(legacy, "tool", phrase) {
			t.Errorf("old trace rejected %q", phrase)
		}
	}
}

func TestTraceRetentionStructuredDiagnosticsRejectGeneratedKeysAndRoundedNumbers(t *testing.T) {
	payload := map[string]any{
		"error_message":   `{"_memlane_omitted":"⟦omitted members⟧","message":"kept diagnostic"}`,
		"result":          `{"_memlane_omitted_":"⟦omitted members⟧","exitCode":9007199254740993}`,
		"trace_retention": map[string]any{"version": 1, "fields": []string{"error_message", "result"}},
	}
	text := sourceEntryTexts{Kind: RawEntryKindTrace, ToolValues: traceSourceValues(payload)}
	for _, phrase := range []string{"_memlane_omitted", "9007199254740992"} {
		if matchesSourcePhrase(text, "tool", phrase) {
			t.Errorf("accepted text absent from the retained source: %q", phrase)
		}
	}
	for _, phrase := range []string{"kept diagnostic", "9007199254740993"} {
		if !matchesSourcePhrase(text, "tool", phrase) {
			t.Errorf("rejected retained source text: %q", phrase)
		}
	}
}
