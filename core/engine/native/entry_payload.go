package native

import (
	"encoding/json"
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
		if limit == 0 {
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
func parsePayload(payload string) (map[string]any, error) {
	var nested string
	if len(payload) > 0 && payload[0] == '"' {
		if err := json.Unmarshal([]byte(payload), &nested); err != nil {
			return nil, err
		}
		payload = nested
	}
	return objectJSON(payload)
}

func formatQA(entry map[string]any) string {
	return "## Question\n\n" + field(entry, "question") + "\n\n## Answer\n\n" + field(entry, "answer")
}
