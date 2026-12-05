package agents

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"
)

func sortedKeys[V any](m map[string]V) []string {
	return slices.Sorted(maps.Keys(m))
}

type jsonNode struct {
	start, end, close int
	members           []jsonMember
}
type jsonMember struct {
	key                         string
	start, keyEnd, colon, comma int
	node                        jsonNode
}

var errJSONC = errors.New("invalid JSON object")

// Mask comments and trailing commas without shifting the offsets used by edits.
func maskJSONC(data []byte) ([]byte, map[int]int, error) {
	clean := slices.Clone(data)
	trailing := map[int]int{}
	previous, comma := byte(0), -1
	var containers []byte
	for i := 0; i < len(data); i++ {
		switch data[i] {
		case ' ', '\r', '\n', '\t':
			continue
		case '"':
			if len(containers) > 128 && (containers[len(containers)-1] != '{' || previous == ':') {
				return nil, nil, errJSONC
			}
			for i++; i < len(data) && data[i] != '"'; i++ {
				if data[i] == '\\' {
					i++
				}
			}
			previous = '"'
			continue
		case '/':
			rest := data[i:]
			end := len(rest)
			switch {
			case bytes.HasPrefix(rest, []byte("//")):
				if newline := bytes.IndexByte(rest, '\n'); newline >= 0 {
					end = newline
				}
			case bytes.HasPrefix(rest, []byte("/*")):
				stop := bytes.Index(rest[2:], []byte("*/"))
				if stop < 0 {
					return nil, nil, errors.New("unterminated JSON comment")
				}
				end = stop + 4
			default:
				return nil, nil, errJSONC
			}
			for j := i; j < i+end; j++ {
				if clean[j] != '\n' {
					clean[j] = ' '
				}
			}
			i += end - 1
			continue
		case '{', '[':
			if len(containers) > 128 {
				return nil, nil, errJSONC
			}
			containers = append(containers, data[i])
		case '}', ']':
			if len(containers) == 0 {
				return nil, nil, errJSONC
			}
			containers = containers[:len(containers)-1]
			if previous == ',' && comma >= 0 {
				clean[comma] = ' '
				trailing[i] = comma
			}
		case ',':
			comma = -1
			if !strings.ContainsRune("{[:,", rune(previous)) {
				comma = i
			}
		default:
			if len(containers) > 128 {
				return nil, nil, errJSONC
			}
		}
		previous = data[i]
	}
	return clean, trailing, nil
}

func ParseJSONC(data []byte) (map[string]any, error) {
	if len(bytes.TrimSpace(data)) == 0 {
		return map[string]any{}, nil
	}
	clean, _, err := maskJSONC(data)
	if err != nil {
		return nil, err
	}
	return decodeJSONObject(clean)
}

func decodeJSONObject(clean []byte) (map[string]any, error) {
	doc, err := jsonConfig[map[string]any](clean)
	if err != nil || doc == nil {
		return nil, errJSONC
	}
	return doc, nil
}

// The decoder has already validated the document. Walk its object members in
// source order, reading other values as opaque spans.
func jsonObjectSpans(d *json.Decoder, clean []byte, trailing map[int]int, start int) jsonNode {
	skipSpace := func(offset int) int {
		return len(clean) - len(bytes.TrimLeft(clean[offset:], " \r\n\t"))
	}
	node := jsonNode{start: start}
	_, _ = d.Token()
	for d.More() {
		offset := int(d.InputOffset())
		keyStart := offset + bytes.IndexByte(clean[offset:], '"')
		key, _ := d.Token()
		keyEnd := int(d.InputOffset())
		colon := keyEnd + bytes.IndexByte(clean[keyEnd:], ':')
		valueStart := skipSpace(colon + 1)
		child := jsonNode{start: valueStart, close: -1}
		if clean[valueStart] == '{' {
			child = jsonObjectSpans(d, clean, trailing, valueStart)
		} else {
			var raw json.RawMessage
			_ = d.Decode(&raw)
			child.end = int(d.InputOffset())
		}

		// Inspect the source comma even when it was masked as trailing.
		tail := skipSpace(child.end)
		comma := -1
		if clean[tail] == ',' {
			comma = tail
		} else if offset, ok := trailing[tail]; ok {
			comma = offset
		}
		node.members = append(node.members, jsonMember{key.(string), keyStart, keyEnd, colon, comma, child})
	}
	_, _ = d.Token()
	node.end = int(d.InputOffset())
	node.close = node.end - 1
	return node
}

func jsonSpans(node jsonNode, before, after map[string]any) ([]spanEdit, error) {
	var spans []spanEdit
	last := -1
	present := map[string]bool{}
	for i, entry := range node.members {
		if present[entry.key] {
			return nil, errors.New("duplicate JSON key")
		}
		present[entry.key] = true
		if _, ok := after[entry.key]; ok {
			last = i
		}
	}
	additions := []string{}
	for _, key := range sortedKeys(after) {
		if present[key] {
			continue
		}
		k, _ := json.Marshal(key)
		value, err := json.Marshal(after[key])
		if err != nil {
			return nil, err
		}
		additions = append(additions, string(k)+": "+string(value))
	}
	for i, entry := range node.members {
		value, ok := after[entry.key]
		if !ok {
			// Keep comments between the key, colon and value as well as after it.
			spans = append(spans, spanEdit{entry.start, entry.keyEnd, ""}, spanEdit{entry.colon, entry.colon + 1, ""}, spanEdit{entry.node.start, entry.node.end, ""})
		} else if !reflect.DeepEqual(before[entry.key], value) {
			a, aOK := before[entry.key].(map[string]any)
			b, bOK := value.(map[string]any)
			if aOK && bOK && entry.node.close >= 0 {
				children, err := jsonSpans(entry.node, a, b)
				if err != nil {
					return nil, err
				}
				spans = append(spans, children...)
			} else {
				raw, err := json.Marshal(value)
				if err != nil {
					return nil, err
				}
				spans = append(spans, spanEdit{entry.node.start, entry.node.end, string(raw)})
			}
		}
		if entry.comma >= 0 && (!ok || i == last && len(additions) == 0 && i != len(node.members)-1) {
			spans = append(spans, spanEdit{entry.comma, entry.comma + 1, ""})
		}
	}
	if len(additions) > 0 {
		if last >= 0 && node.members[last].comma < 0 {
			pos := node.members[last].node.end
			spans = append(spans, spanEdit{pos, pos, ","})
		}
		spans = append(spans, spanEdit{node.close, node.close, "\n  " + strings.Join(additions, ",\n  ") + "\n"})
	}
	return spans, nil
}

func PreviewJSONEdit(path string, mutator func(map[string]any) error, summary string) (EditPreview, error) {
	raw, err := SafeReadFile(path, configLimit)
	if err != nil {
		return EditPreview{}, err
	}
	if raw == nil {
		raw = []byte{}
	}
	var node jsonNode
	node.close = -1
	before, after := map[string]any{}, map[string]any{}
	if len(bytes.TrimSpace(raw)) != 0 {
		clean, trailing, err := maskJSONC(raw)
		if err != nil {
			return EditPreview{}, err
		}
		before, err = decodeJSONObject(clean)
		if err != nil {
			return EditPreview{}, err
		}
		after, _ = decodeJSONObject(clean)
		decoder := json.NewDecoder(bytes.NewReader(clean))
		decoder.UseNumber()
		node = jsonObjectSpans(decoder, clean, trailing, bytes.IndexByte(clean, '{'))
	}
	if err := mutator(after); err != nil {
		return EditPreview{}, err
	}
	result, err := writeJSONEdit(raw, node, before, after)
	if err != nil {
		return EditPreview{}, err
	}
	actual, err := ParseJSONC(result)
	if err != nil {
		return EditPreview{}, err
	}
	a, err := json.Marshal(after)
	if err != nil {
		return EditPreview{}, err
	}
	b, err := json.Marshal(actual)
	if err != nil || !bytes.Equal(a, b) {
		return EditPreview{}, fmt.Errorf("JSON edit did not preserve the intended document")
	}
	return previewEdit(path, raw, result, summary), nil
}

func writeJSONEdit(raw []byte, node jsonNode, before, after map[string]any) ([]byte, error) {
	if node.close < 0 {
		if len(after) == 0 {
			return raw, nil
		}
		formatted, err := json.MarshalIndent(after, "", "  ")
		return append(formatted, '\n'), err
	}
	spans, err := jsonSpans(node, before, after)
	if err != nil {
		return nil, err
	}
	slices.SortStableFunc(spans, func(a, b spanEdit) int { return a.start - b.start })
	return []byte(applySpans(string(raw), spans)), nil
}
