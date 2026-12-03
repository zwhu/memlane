package engine

import "strings"

// ResolveSourceEntryIDs uses explicit source IDs, then extraction receipts,
// then the older QA metadata. A nil lookup is sufficient for enriched items.
func ResolveSourceEntryIDs(metadata map[string]any, lookup func() ([]string, error)) ([]string, error) {
	raw, present := metadata["source_entry_ids"]
	if present {
		return sourceEntryIDs(raw, false), nil
	}
	if lookup != nil {
		ids, err := lookup()
		if err != nil || len(ids) > 0 {
			return ids, err
		}
	}
	raw, present = metadata["source_qa_ids"]
	if !present {
		raw = metadata["qa_ids"]
	}
	return sourceEntryIDs(raw, true), nil
}

func sourceEntryIDs(raw any, legacy bool) []string {
	var ids []string
	seen := make(map[string]bool)
	add := func(value string) {
		id := strings.TrimSpace(value)
		if legacy {
			id = strings.TrimPrefix(id, "rawqa:")
		}
		if id != "" && !seen[id] {
			seen[id] = true
			ids = append(ids, id)
		}
	}
	switch values := raw.(type) {
	case []string:
		for _, value := range values {
			add(value)
		}
	case []any:
		for _, value := range values {
			if id, ok := value.(string); ok {
				add(id)
			}
		}
	}
	return ids
}
