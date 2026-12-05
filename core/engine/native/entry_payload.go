package native

import (
	"encoding/json"
	"fmt"
	"io"
	"regexp"
	"strings"
)

var (
	sessionRequest      = regexp.MustCompile(`(?is)<USER_REQUEST>\s*(.*?)\s*</USER_REQUEST>`)
	sessionIgnoredBlock = []*regexp.Regexp{
		regexp.MustCompile(`(?is)<ADDITIONAL_METADATA>.*?</ADDITIONAL_METADATA>`),
		regexp.MustCompile(`(?is)<ADDITIONAL_METADATA>.*$`),
		regexp.MustCompile(`(?is)<USER_SETTINGS_CHANGE>.*?</USER_SETTINGS_CHANGE>`),
		regexp.MustCompile(`(?is)<USER_SETTINGS_CHANGE>.*$`),
		regexp.MustCompile(`(?i)</?USER_REQUEST>`),
	}
)

func truncateRunes(text string, limit int) (string, bool) {
	for offset := range text {
		if limit <= 0 {
			return text[:offset], true
		}
		limit--
	}
	return text, false
}
func cleanSessionLabel(raw string) string {
	text := strings.TrimSpace(raw)
	if m := sessionRequest.FindStringSubmatch(text); len(m) == 2 {
		text = m[1]
	}
	for _, pattern := range sessionIgnoredBlock {
		text = pattern.ReplaceAllString(text, "")
	}
	label, _ := truncateRunes(strings.TrimSpace(text), 120)
	return label
}
func formatQA(entry map[string]any) string {
	return "## Question\n\n" + field(entry, "question") + "\n\n## Answer\n\n" + field(entry, "answer")
}

func parseEntryPayload(kind RawEntryKind, payload string) (map[string]any, error) {
	if strings.HasPrefix(payload, `"`) {
		if err := json.Unmarshal([]byte(payload), &payload); err != nil {
			return nil, err
		}
	}
	if kind != RawEntryKindTrace {
		return objectJSON(payload)
	}
	var value map[string]any
	if err := decodeNumberedJSON(payload, &value); err != nil {
		return nil, err
	}
	if value == nil {
		value = map[string]any{}
	}
	return value, nil
}

func decodeNumberedJSON(text string, value any) error {
	decoder := json.NewDecoder(strings.NewReader(text))
	decoder.UseNumber()
	if err := decoder.Decode(value); err != nil {
		return err
	}
	var extra json.RawMessage
	if decoder.Decode(&extra) != io.EOF {
		return fmt.Errorf("invalid Trace payload: trailing JSON")
	}
	return nil
}
