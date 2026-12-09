package tracepolicy

import (
	"bytes"
	"encoding/json"
	"io"
	"maps"
	"math"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/zwhu/memlane/core/hooks"
)

var ReturnKeys = [...]string{"method_return_value", "result", "output", "tool_output"}
var traceReturnKeys = ReturnKeys

const (
	traceDepthLimit  = 16
	traceMemberLimit = 32
	OmittedMarker    = "⟦omitted members⟧"
	traceOmitted     = OmittedMarker
)

var traceMarker = regexp.MustCompile(`⟦(?:media omitted; chars=[0-9]+|file content omitted; (?:chars|items)=[0-9]+|omitted [0-9]+ runes|omitted members)⟧`)

var traceFileBodyKeys = map[string]struct{}{
	"content": {}, "codecontent": {}, "code_content": {}, "text": {},
	"target": {}, "replacement": {},
	"targetcontent": {}, "target_content": {},
	"replacementcontent": {}, "replacement_content": {},
	"old_string": {}, "new_string": {}, "old_str": {}, "new_str": {},
	"oldtext": {}, "newtext": {}, "old_text": {}, "new_text": {},
	"patch": {}, "diff": {}, "edits": {},
	"replacementchunks": {}, "replacement_chunks": {},
}

var traceFilePathKeys = map[string]struct{}{
	"path": {}, "paths": {}, "file": {}, "file_path": {}, "filepath": {},
	"target_file": {}, "targetfile": {}, "filename": {}, "file_name": {},
	"absolute_path": {}, "notebook_path": {},
}

func fileContentOmittedMarker(n int) string {
	return "⟦file content omitted; chars=" + strconv.Itoa(n) + "⟧"
}

func fileItemsOmittedMarker(n int) string {
	return "⟦file content omitted; items=" + strconv.Itoa(n) + "⟧"
}

func isApplyPatchTool(name string) bool {
	key := hooks.TraceCommandKey(name)
	return key == "apply_patch" || strings.HasSuffix(key, "__apply_patch") || strings.HasSuffix(key, ".apply_patch")
}

func hasFilePathKey(m map[string]any) bool {
	for k, v := range m {
		if _, ok := traceFilePathKeys[hooks.TraceCommandKey(k)]; !ok {
			continue
		}
		switch x := v.(type) {
		case string:
			if strings.TrimSpace(x) != "" {
				return true
			}
		case []any:
			if len(x) > 0 {
				return true
			}
		}
	}
	return false
}

func extractPatchFilePaths(text string) []string {
	var paths []string
	add := func(p string) {
		p = strings.TrimSpace(p)
		if p == "" || p == "/dev/null" {
			return
		}
		if !slices.Contains(paths, p) {
			paths = append(paths, p)
		}
	}
	for line := range strings.SplitSeq(text, "\n") {
		trimmed := strings.TrimSpace(line)
		for _, prefix := range []string{"*** Update File: ", "*** Add File: ", "*** Delete File: ", "*** Move to: "} {
			if rest, ok := strings.CutPrefix(trimmed, prefix); ok {
				add(rest)
			}
		}
		if rest, ok := strings.CutPrefix(trimmed, "+++ "); ok {
			rest = strings.TrimPrefix(rest, "b/")
			add(rest)
		}
	}
	return paths
}

func stripFileWriteParams(out map[string]any) []string {
	tool := traceTool(out)
	if !IsFileWriteTool(tool) {
		return nil
	}
	applyPatch := isApplyPatchTool(tool)
	var changed []string
	mark := func(key string) {
		if !slices.Contains(changed, key) {
			changed = append(changed, key)
		}
	}
	isBodyKey := func(k string) bool {
		key := hooks.TraceCommandKey(k)
		if _, ok := traceFileBodyKeys[key]; ok {
			return true
		}
		return applyPatch && (key == "input" || key == "command" || key == "cmd")
	}
	for _, containerKey := range []string{"method_params", "tool_input", "params", "arguments", "args"} {
		raw, exists := out[containerKey]
		if !exists {
			continue
		}
		params, ok := raw.(map[string]any)
		if !ok || len(params) == 0 {
			continue
		}
		var cloned map[string]any
		hasPath := hasFilePathKey(params)
		var extractedPaths []string
		for k, v := range params {
			if !isBodyKey(k) {
				continue
			}
			switch val := v.(type) {
			case string:
				if val == "" || traceMarker.MatchString(val) && strings.HasPrefix(val, "⟦file content omitted;") {
					continue
				}
				if !hasPath {
					for _, p := range extractPatchFilePaths(val) {
						if !slices.Contains(extractedPaths, p) {
							extractedPaths = append(extractedPaths, p)
						}
					}
				}
				if cloned == nil {
					cloned = maps.Clone(params)
				}
				cloned[k] = fileContentOmittedMarker(utf8.RuneCountInString(val))
			case []any:
				if len(val) == 0 {
					continue
				}
				if cloned == nil {
					cloned = maps.Clone(params)
				}
				cloned[k] = fileItemsOmittedMarker(len(val))
			}
		}
		if cloned != nil {
			if !hasPath && len(extractedPaths) > 0 {
				pathAny := make([]any, len(extractedPaths))
				for i, p := range extractedPaths {
					pathAny[i] = p
				}
				cloned["paths"] = pathAny
			}
			out[containerKey] = cloned
			mark(containerKey)
		}
	}
	if applyPatch {
		for _, topKey := range []string{"command", "input", "patch", "diff"} {
			if val, ok := out[topKey].(string); ok && val != "" && !strings.HasPrefix(val, "⟦file content omitted;") {
				if paths := extractPatchFilePaths(val); len(paths) > 0 && !hasFilePathKey(out) {
					pathAny := make([]any, len(paths))
					for i, p := range paths {
						pathAny[i] = p
					}
					out["paths"] = pathAny
				}
				out[topKey] = fileContentOmittedMarker(utf8.RuneCountInString(val))
				mark(topKey)
			}
		}
	}
	return changed
}

var traceDataURIHeader = regexp.MustCompile(`(?i)data:[^,:\s"'<>]*;base64,`)

func redactTraceDataURIs(s string) string {
	var out strings.Builder
	end := 0
	first := traceURIHeader(s, 0)
	if first == nil {
		return s
	}
	for header := first; header != nil; {
		next := traceURIHeader(s, header[1])
		limit := len(s)
		if next != nil {
			limit = next[0]
		}
		payload := traceBase64End(s[header[1]:limit])
		out.WriteString(s[end:header[0]])
		out.WriteString(traceMediaMarker(payload))
		end = header[1] + payload
		header = next
	}
	out.WriteString(s[end:])
	return out.String()
}

func traceURIHeader(s string, from int) []int {
	for i := from; i+5 <= len(s); i++ {
		if (s[i] == 'd' || s[i] == 'D') && strings.EqualFold(s[i:i+5], "data:") {
			if span := traceDataURIHeader.FindStringIndex(s[i:]); span != nil {
				span[0] += i
				span[1] += i
				return span
			}
			break
		}
	}
	return nil
}

// Both literal and percent-encoded padding terminate the payload.
func traceBase64End(s string) int {
	padding := 0
	for i := 0; i < len(s); {
		c, width := s[i], 1
		if c == '%' && i+2 < len(s) {
			if decoded, err := strconv.ParseUint(s[i+1:i+3], 16, 8); err == nil {
				c, width = byte(decoded), 3
			}
		}
		switch {
		case c == '=' && padding < 2:
			padding++
		case padding > 0:
			return i
		case width == 3, c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9', c == '+', c == '/', c == '_', c == '-':
		default:
			return i
		}
		i += width
	}
	return len(s)
}

func traceMediaMarker(n int) string {
	return "⟦media omitted; chars=" + strconv.Itoa(n) + "⟧"
}

func ToolName(fields map[string]any) string {
	return traceTool(fields)
}

func JSONSize(value any) int { return traceJSONSize(value) }

func EscapedJSONSize(value any, escaped int) int { return traceValueBytes(value, escaped) }

func traceTool(fields map[string]any) string {
	for _, key := range []string{"origin_function", "tool_name"} {
		if name, _ := fields[key].(string); strings.TrimSpace(name) != "" {
			return name
		}
	}
	return ""
}

type traceCommandInfo = hooks.TraceCommand

func stringField(m map[string]any, key string) string {
	if v, ok := m[key].(string); ok {
		return v
	}
	return ""
}

func traceOutputBudget(fields map[string]any, command traceCommandInfo) (budget, headQuarter int) {
	status, _ := fields["status"].(string)
	status = strings.TrimSpace(status)
	if strings.EqualFold(status, "error") || strings.EqualFold(status, "failed") {
		return 8192, 0
	}
	if command.Ambiguous {
		return 2048, 2
	}
	name := strings.ToLower(strings.TrimSpace(traceTool(fields)))
	switch name {
	case "read_file", "read", "view_file", "get_file_content", "file_read", "open_file", "notebook_read", "notebookread", "view_code_item", "search", "grep", "rg", "find", "ls", "list_directory", "view_image":
		return 1024, 3
	}
	if hooks.IsShellTraceTool(name) {
		switch hooks.DirectTraceCommand(command.Text) {
		case "cat", "nl", "sed", "head", "tail", "rg", "grep", "find", "ls":
			return 1024, 3
		}
	}
	return 2048, 2
}

// traceDiagnosticText is presentation data. It runs only after the status
// and receipt identity have been determined, and never reads stdout or text blocks.
func traceDiagnosticText(fields map[string]any) string {
	for _, key := range traceReturnKeys {
		result := fields[key]
		if encoded, ok := result.(string); ok {
			result = decodeTraceContainer(encoded)
		}
		structured, _ := result.(map[string]any)
		detail, _ := structured["error"].(map[string]any)
		for _, value := range []any{structured["error_message"], structured["errorMessage"], detail["message"], detail["detail"], structured["stderr"], structured["error"]} {
			if text, ok := value.(string); ok && strings.TrimSpace(text) != "" {
				return text
			}
		}
	}
	return ""
}

func traceErrorText(fields map[string]any, failed bool) (string, bool) {
	message, present := fields["error_message"].(string)
	if failed && strings.TrimSpace(message) == "" {
		if diagnostic := traceDiagnosticText(fields); diagnostic != "" {
			return diagnostic, true
		}
	}
	return message, present
}

func DecodeContainer(s string) any { return decodeTraceContainer(s) }

func decodeTraceContainer(s string) any {
	s = strings.TrimSpace(s)
	if !strings.HasPrefix(s, "{") && !strings.HasPrefix(s, "[") {
		return nil
	}
	d := json.NewDecoder(strings.NewReader(s))
	d.UseNumber()
	var value, extra any
	if d.Decode(&value) == nil && d.Decode(&extra) == io.EOF {
		return value
	}
	return nil
}

func traceOmissionKey(fields map[string]any) string {
	key := "_memlane_omitted"
	for {
		if _, exists := fields[key]; !exists {
			return key
		}
		key += "_"
	}
}

var traceDiagnosticKeys = [...]string{"exit_code", "exitCode", "is_error", "isError", "status", "error", "error_message", "stderr", "message"}
var traceContentKeys = [...]string{"method_return_value", "result", "output", "stdout", "content", "tool_output"}

func tracePriority(key string) int {
	if i := slices.Index(traceDiagnosticKeys[:], key); i >= 0 {
		return i
	}
	if i := slices.Index(traceContentKeys[:], key); i >= 0 {
		return len(traceDiagnosticKeys) + i
	}
	return len(traceDiagnosticKeys) + len(traceContentKeys)
}

func traceObjectKeys(fields map[string]any) []string {
	keys := make([]string, 0, min(len(fields), traceMemberLimit+len(traceDiagnosticKeys)))
	for _, key := range traceDiagnosticKeys {
		if _, ok := fields[key]; ok {
			keys = append(keys, key)
		}
	}
	ordinary := keys[len(keys):]
	compare := func(a, b string) int {
		if order := tracePriority(a) - tracePriority(b); order != 0 {
			return order
		}
		return strings.Compare(a, b)
	}
	for key := range fields {
		if slices.Contains(traceDiagnosticKeys[:], key) {
			continue
		}
		index, _ := slices.BinarySearchFunc(ordinary, key, compare)
		switch {
		case len(ordinary) < traceMemberLimit:
			ordinary = slices.Insert(ordinary, index, key)
		case index < len(ordinary):
			copy(ordinary[index+1:], ordinary[index:])
			ordinary[index] = key
		}
	}
	return append(keys, ordinary...)
}

func Retain(fields map[string]any) map[string]any {
	return RetainWithCommand(fields, hooks.ResolveTraceCommand(fields))
}

func RetainWithCommand(fields map[string]any, command traceCommandInfo) map[string]any {
	out := maps.Clone(fields)
	delete(out, "trace_retention")
	budget, split := traceOutputBudget(fields, command)
	sizes := make(map[string]int, len(traceReturnKeys))
	var keys []string
	available := budget - 2
	original := 2
	for _, key := range traceReturnKeys {
		if value, ok := fields[key]; ok {
			overhead := len(key) + 3
			if len(keys) > 0 {
				overhead++
			}
			sizes[key] = traceJSONSize(value)
			available -= overhead
			original += overhead + sizes[key]
			keys = append(keys, key)
		}
	}
	slices.SortStableFunc(keys, func(a, b string) int { return sizes[a] - sizes[b] })
	for i, key := range keys {
		value, ok := fitTraceValue(fields[key], available/(len(keys)-i), split, 0, 0, true)
		if !ok {
			value = traceOmitted
			if number, ok := fields[key].(json.Number); ok {
				value = omittedTraceRunes(len(number))
			}
		}
		out[key] = value
		available -= traceJSONSize(value)
	}
	var changed []string
	for _, key := range traceReturnKeys {
		if old, ok := fields[key]; ok && (traceJSONSize(out[key]) != sizes[key] || !sameTraceValue(old, out[key])) {
			changed = append(changed, key)
		}
	}
	if message, ok := traceErrorText(fields, budget == 8192); ok {
		value, kept := fitTraceValue(message, 1024-len(`{"error_message":}`), 0, 0, 0, true)
		if !kept {
			value = traceOmitted
		}
		out["error_message"] = value
		if out["error_message"] != message {
			changed = append(changed, "error_message")
		}
	}
	if paramChanged := stripFileWriteParams(out); len(paramChanged) > 0 {
		changed = append(changed, paramChanged...)
	}
	if len(changed) > 0 {
		out["trace_retention"] = map[string]any{"version": 1, "original_bytes": original,
			"stored_bytes": budget - available, "fields": changed}
	}
	return out
}

func sameTraceValue(a, b any) bool {
	if text, ok := a.(string); ok {
		other, _ := b.(string)
		return text == other
	}
	before, _ := json.Marshal(a)
	after, _ := json.Marshal(b)
	return bytes.Equal(before, after)
}

func traceJSONSize(value any) int { return traceValueBytes(value, 0) }

func traceValueBytes(value any, escaped int) int {
	return traceSizeAtMost(value, escaped, math.MaxInt)
}

// Stop as soon as a container exceeds its current allocation. A positive
// escaped count accounts for the value being stored as a JSON string.
func traceSizeAtMost(value any, escaped, limit int) int {
	switch v := value.(type) {
	case string:
		if len(v) > limit {
			return limit + 1
		}
		return traceTextBytes(v, escaped) + 2 + 2*escaped
	case json.Number:
		return len(v)
	case map[string]any:
		if v == nil {
			return 4
		}
		size := 2 + max(0, len(v)-1)
		for key, child := range v {
			size += traceValueBytes(key, escaped) + 1
			if size > limit {
				return size
			}
			size += traceSizeAtMost(child, escaped, limit-size)
			if size > limit {
				return size
			}
		}
		return size
	case []any:
		if v == nil {
			return 4
		}
		size := 2 + max(0, len(v)-1)
		for _, child := range v {
			if size > limit {
				return size
			}
			size += traceSizeAtMost(child, escaped, limit-size)
		}
		return size
	case nil:
		return 4
	case bool:
		if v {
			return 4
		}
		return 5
	default:
		raw, _ := json.Marshal(value)
		return len(raw) + escaped*(bytes.Count(raw, []byte{'"'})+bytes.Count(raw, []byte{92}))
	}
}

func traceTextBytes(s string, escaped int) int {
	size := len(s)
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c >= utf8.RuneSelf {
			r, width := utf8.DecodeRuneInString(s[i:])
			switch {
			case width == 1:
				size += 2
			case r == '\u2028' || r == '\u2029':
				size += 3 + escaped
			}
			i += width - 1
		} else if c < ' ' || c == '"' || c == 92 || c == '<' || c == '>' || c == '&' {
			size += traceRuneBytes(rune(c), escaped) - 1
		}
	}
	return size
}

func traceRuneBytes(r rune, escaped int) int {
	switch r {
	case '"', '\\':
		return 2 + 2*escaped
	case '\b', '\f', '\n', '\r', '\t':
		return 2 + escaped
	case '<', '>', '&', '\u2028', '\u2029':
		return 6 + escaped
	}
	if r < ' ' {
		return 6 + escaped
	}
	return utf8.RuneLen(r)
}

func omittedTraceRunes(count int) string {
	return "⟦omitted " + strconv.Itoa(count) + " runes⟧"
}

func fitTraceText(s string, limit, split, escaped int) (any, bool) {
	if traceSizeAtMost(s, escaped, limit) <= limit {
		return s, true
	}
	count := utf8.RuneCountInString(s)
	free := limit - traceValueBytes(omittedTraceRunes(count), escaped)
	if free < 0 {
		return nil, false
	}
	headBudget := free * split / 4
	if split == 0 {
		headBudget = free / 3
	}
	tailBudget := free - headBudget
	head, tail := 0, len(s)
	for head < tail {
		r, width := utf8.DecodeRuneInString(s[head:tail])
		cost := traceRuneBytes(r, escaped)
		if r == utf8.RuneError && width == 1 {
			cost = 6 + escaped
		}
		if cost > headBudget {
			break
		}
		headBudget -= cost
		head += width
	}
	for head < tail {
		r, width := utf8.DecodeLastRuneInString(s[head:tail])
		cost := traceRuneBytes(r, escaped)
		if r == utf8.RuneError && width == 1 {
			cost = 6 + escaped
		}
		if cost > tailBudget {
			break
		}
		tailBudget -= cost
		tail -= width
	}
	head = traceMarkerBoundary(s, head, false)
	tail = traceMarkerBoundary(s, tail, true)
	return s[:head] + omittedTraceRunes(utf8.RuneCountInString(s[head:tail])) + s[tail:], true
}

func traceMarkerBoundary(s string, offset int, tail bool) int {
	start := strings.LastIndex(s[max(0, offset-64):offset], "⟦")
	if start >= 0 {
		start += max(0, offset-64)
		if span := traceMarker.FindStringIndex(s[start:min(len(s), start+64)]); span != nil && span[0] == 0 && offset < start+span[1] {
			if tail {
				return start + span[1]
			}
			return start
		}
	}
	return offset
}

// Fit containers from highest to lowest priority. Reserve the omission marker
// up front when pruning, so truncation never changes a container into text.
func fitTraceValue(value any, limit, split, depth, escaped int, unpack bool) (any, bool) {
	if limit < 1 {
		return nil, false
	}
	switch v := value.(type) {
	case string:
		if unpack && depth < traceDepthLimit {
			if decoded := decodeTraceContainer(v); decoded != nil {
				projected, ok := fitTraceValue(decoded, limit-2, split, depth, 1, false)
				if !ok {
					return nil, false
				}
				if traceValueBytes(v, 0) <= limit && sameTraceValue(decoded, projected) {
					return v, true
				}
				raw, _ := json.Marshal(projected)
				return string(raw), true
			}
		}
		return fitTraceText(redactTraceDataURIs(v), limit, split, escaped)
	case []any:
		return fitTraceArray(v, limit, split, depth, escaped, unpack)
	case map[string]any:
		return fitTraceObject(v, limit, split, depth, escaped, unpack)
	default:
		return value, traceValueBytes(value, escaped) <= limit
	}
}

func fitTraceArray(v []any, limit, split, depth, escaped int, unpack bool) (any, bool) {
	count := min(len(v), traceMemberLimit)
	if depth >= traceDepthLimit {
		count = 0
	}
	prune := count < len(v) || traceSizeAtMost(v, escaped, limit) > limit
	available := limit - 2
	out := make([]any, 0, count+1)
	if prune {
		available -= traceValueBytes(traceOmitted, escaped)
		if available < 0 {
			return nil, false
		}
	}
	for _, child := range v[:count] {
		comma := 0
		if len(out) > 0 || prune {
			comma = 1
		}
		item, ok := fitTraceValue(child, available-comma, split, depth+1, escaped, unpack)
		if !ok {
			if !prune {
				return []any{traceOmitted}, traceValueBytes([]any{traceOmitted}, escaped) <= limit
			}
			break
		}
		available -= traceValueBytes(item, escaped) + comma
		out = append(out, item)
	}
	if prune {
		out = append(out, traceOmitted)
	}
	return out, true
}

func fitTraceObject(v map[string]any, limit, split, depth, escaped int, unpack bool) (any, bool) {
	var keys []string
	if depth < traceDepthLimit {
		keys = traceObjectKeys(v)
	}
	prune := len(keys) < len(v) || traceSizeAtMost(v, escaped, limit) > limit
	available := limit - 2
	out := make(map[string]any, len(keys)+1)
	marker := traceOmissionKey(v)
	markerBytes := traceValueBytes(marker, escaped) + 1 + traceValueBytes(traceOmitted, escaped)
	if prune {
		available -= markerBytes
		if available < 0 {
			return nil, false
		}
		out[marker] = traceOmitted
	}
	for _, key := range keys {
		cost := traceValueBytes(key, escaped) + 1
		if len(out) > 0 {
			cost++
		}
		item, ok := fitTraceValue(traceMediaField(v, key), available-cost, split, depth+1, escaped, unpack)
		if ok {
			out[key] = item
			available -= traceValueBytes(item, escaped) + cost
		} else if !prune {
			if available < markerBytes+1 {
				return map[string]any{marker: traceOmitted}, markerBytes+2 <= limit
			}
			available -= markerBytes + 1
			out[marker] = traceOmitted
			prune = true
		}
	}
	return out, true
}

func traceMediaField(fields map[string]any, key string) any {
	value := fields[key]
	if key != "data" && key != "image_url" {
		return value
	}
	kind, _ := fields["type"].(string)
	source, _ := fields["source"].(map[string]any)
	sourceKind, _ := source["type"].(string)
	switch {
	case strings.EqualFold(kind, "image"), strings.EqualFold(kind, "input_image"), strings.EqualFold(kind, "base64"), strings.EqualFold(sourceKind, "base64"):
		switch v := value.(type) {
		case string:
			return redactTraceMedia(v)
		case map[string]any:
			if url, ok := v["url"].(string); ok {
				copy := maps.Clone(v)
				copy["url"] = redactTraceMedia(url)
				return copy
			}
		}
	}
	return value
}

func redactTraceMedia(s string) string {
	clean := redactTraceDataURIs(s)
	if clean == s && s != "" {
		return traceMediaMarker(utf8.RuneCountInString(s))
	}
	return clean
}
