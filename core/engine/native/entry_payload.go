package native

import (
	"encoding/json"
	"fmt"
	"io"
	"strings"

	"github.com/zwhu/memlane/core/engine"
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
	return engine.CleanQATitle(raw)
}
func formatQA(entry map[string]any) string {
	return engine.FormatQABody(field(entry, "question"), field(entry, "answer"))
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
