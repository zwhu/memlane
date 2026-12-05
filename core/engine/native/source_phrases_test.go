package native

import (
	"strings"
	"testing"
)

func TestVerifySourcePhrasesStrictEntryAndRoleMatching(t *testing.T) {
	rows := []RawEntryRow{
		{
			ID:   "e-qa-1",
			Kind: RawEntryKindQA,
			Payload: map[string]any{
				"question": "Why did SQLite throw SQLITE_BUSY 5000ms during concurrent writes?",
				"answer":   "Because writerDB must use SetMaxOpenConns(1) with WAL mode enabled.",
			},
		},
		{
			ID:   "e-qa-2",
			Kind: RawEntryKindQA,
			Payload: map[string]any{
				"question": "Unrelated other entry question about Redis cache.",
				"answer":   "Redis cache is not used here.",
			},
		},
		{
			ID:   "e-trace-1",
			Kind: RawEntryKindTrace,
			Payload: map[string]any{
				"origin_function": "run_command",
				"error_message":   "exit status 31: errCodeIndexUnsupported",
			},
		},
	}
	texts := buildSourceEntryTexts(rows)
	claimed := []string{"e-qa-1", "e-qa-2", "e-trace-1"}
	lessonSources := []string{"e-qa-1", "e-trace-1"}

	candidates := []SourcePhrase{
		{EntryID: "e-qa-1", Role: "user", Phrase: "SQLITE_BUSY 5000ms"},
		{EntryID: "e-qa-1", Role: "assistant", Phrase: "SetMaxOpenConns(1)"},
		{EntryID: "e-trace-1", Role: "tool", Phrase: "errCodeIndexUnsupported"},
		// Negative cases:
		{EntryID: "e-qa-1", Role: "assistant", Phrase: "SQLITE_BUSY 5000ms"},       // wrong role
		{EntryID: "e-qa-2", Role: "user", Phrase: "Redis cache"},                   // not in lessonSources
		{EntryID: "e-qa-1", Role: "user", Phrase: "fabricated paraphrased phrase"}, // not in source
		{EntryID: "e-qa-1", Role: "user", Phrase: "a"},                             // too short (<2 runes)
		{EntryID: "e-qa-1", Role: "user", Phrase: strings.Repeat("x", 161)},        // too long (>160 runes)
		{EntryID: "e-qa-1", Role: "user", Phrase: "sqlite_busy   5000ms"},          // duplicate after normalization
	}

	verified, dropped := verifySourcePhrases(candidates, claimed, lessonSources, texts)
	if len(verified) != 3 {
		t.Fatalf("verified = %+v, want 3", verified)
	}
	if dropped != 5 {
		t.Fatalf("dropped = %d, want 5", dropped)
	}
}

func TestVerifySourcePhrasesDecodesStructuredToolOutput(t *testing.T) {
	const phrase = `unknown column "tenant_id"`
	for _, output := range []any{
		map[string]any{"stderr": []any{map[string]any{"message": phrase}}},
		`{"stderr":[{"message":"unknown column \"tenant_id\""}]}`,
	} {
		texts := buildSourceEntryTexts([]RawEntryRow{{
			ID: "trace", Kind: RawEntryKindTrace,
			Payload: map[string]any{"method_return_value": output},
		}})
		candidates := []SourcePhrase{
			{EntryID: "trace", Role: "tool", Phrase: phrase},
			{EntryID: "trace", Role: "assistant", Phrase: phrase},
		}
		verified, dropped := verifySourcePhrases(candidates, []string{"trace"}, []string{"trace"}, texts)
		if len(verified) != 1 || verified[0] != candidates[0] || dropped != 1 {
			t.Fatalf("output %v: verified=%v dropped=%d", output, verified, dropped)
		}
	}
}
