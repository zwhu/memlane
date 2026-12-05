package gateway

import (
	"encoding/json"
	"io"
	"maps"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/zwhu/memlane/core/hooks"
)

var traceReturnKeys = [...]string{"method_return_value", "result", "output", "tool_output"}

const (
	traceDepthLimit  = 16
	traceMemberLimit = 32
	traceOmitted     = "⟦omitted members⟧"
)

var traceMarker = regexp.MustCompile(`⟦(?:media omitted; chars=[0-9]+|omitted [0-9]+ runes|omitted members)⟧`)

var traceDataURIHeader = regexp.MustCompile(`(?i)data:[^,:\s"'<>]*;base64,`)

// %3D is excluded from the body so either spelling of padding ends the match.
var traceDataURIPayload = regexp.MustCompile(`(?i)^(?:[a-z0-9+/_-]|%(?:[0-24-9a-f][0-9a-f]|3[0-9a-cef]))*(?:=|%3d){0,2}`)

func redactTraceDataURIs(s string) string {
	headers := traceDataURIHeader.FindAllStringIndex(s, -1)
	if len(headers) == 0 {
		return s
	}
	var out strings.Builder
	end := 0
	for i, header := range headers {
		out.WriteString(s[end:header[0]])
		limit := len(s)
		if i+1 < len(headers) {
			limit = headers[i+1][0]
		}
		payload := traceDataURIPayload.FindString(s[header[1]:limit])
		out.WriteString(traceMediaMarker(len(payload)))
		end = header[1] + len(payload)
	}
	out.WriteString(s[end:])
	return out.String()
}

func traceMediaMarker(n int) string {
	return "⟦media omitted; chars=" + strconv.Itoa(n) + "⟧"
}

func traceTool(fields map[string]any) string {
	for _, key := range []string{"origin_function", "tool_name"} {
		if name, _ := fields[key].(string); strings.TrimSpace(name) != "" {
			return name
		}
	}
	return ""
}

type traceCommandInfo = hooks.TraceCommand

func resolveTraceCommand(fields map[string]any) traceCommandInfo {
	return hooks.ResolveTraceCommand(fields)
}

func traceCommandKey(key string) string {
	for i := range len(key) {
		if key[i] >= 128 {
			return ""
		}
	}
	return strings.ToLower(strings.TrimSpace(key))
}

var directFileReadTools = map[string]struct{}{
	"read_file":        {},
	"read":             {},
	"view_file":        {},
	"get_file_content": {},
	"file_read":        {},
	"open_file":        {},
	"notebook_read":    {},
	"notebookread":     {},
	"view_code_item":   {},
}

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
	if _, direct := directFileReadTools[name]; direct {
		return 1024, 3
	}
	switch name {
	case "search", "grep", "rg", "find", "ls", "list_directory", "view_image":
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

func traceJSONSize(value any) int {
	encoded, _ := json.Marshal(value)
	return len(encoded)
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

func retainTrace(fields map[string]any) map[string]any {
	return trimTraceContent(fields, resolveTraceCommand(fields))
}

func trimTraceContent(fields map[string]any, command traceCommandInfo) map[string]any {
	out := maps.Clone(fields)
	delete(out, "trace_retention")
	returns := make(map[string]any)
	for _, key := range traceReturnKeys {
		if value, exists := fields[key]; exists {
			returns[key] = value
		}
	}
	budget, headQuarter := traceOutputBudget(fields, command)
	retention := traceBudget{size: traceJSONSize, headQuarter: headQuarter}
	final := retention.fitReturns(returns, budget)
	maps.Copy(out, final)
	var changed []string
	for _, key := range traceReturnKeys {
		old, present := returns[key]
		if !present {
			continue
		}
		projected, kept := final[key]
		oldJSON, _ := json.Marshal(old)
		newJSON, _ := json.Marshal(projected)
		if !kept || string(oldJSON) != string(newJSON) {
			changed = append(changed, key)
		}
	}
	const errorKey = "error_message"
	message, hasMessage := traceErrorText(fields, budget == 8192)
	if hasMessage {
		out[errorKey] = message
		errorBudget := traceBudget{size: traceJSONSize, headQuarter: 0}
		projected := errorBudget.fit(message, 1024-traceJSONSize(map[string]any{errorKey: ""})+2, 0, true)
		if projected != message {
			changed = append(changed, errorKey)
			out[errorKey] = projected
		}
	}
	if len(changed) > 0 {
		out["trace_retention"] = map[string]any{
			"version": 1, "original_bytes": traceJSONSize(returns), "stored_bytes": traceJSONSize(final), "fields": changed,
		}
	}
	return out
}

type traceBudget struct {
	size        func(any) int
	headQuarter int // zero denotes the diagnostic split, one third head
}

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

// cleanTraceValue first removes media and applies structural limits. The result
// is bounded in depth and breadth before the shared byte budget is allocated.
func cleanTraceValue(value any, depth int, unpack bool) any {
	switch v := value.(type) {
	case string:
		if unpack && depth < traceDepthLimit {
			if decoded := decodeTraceContainer(v); decoded != nil {
				projected := cleanTraceValue(decoded, depth, false)
				before, _ := json.Marshal(decoded)
				after, _ := json.Marshal(projected)
				if string(before) != string(after) {
					return string(after)
				}
				return v
			}
		}
		return redactTraceDataURIs(v)
	case []any:
		if depth >= traceDepthLimit && len(v) > 0 {
			return []any{traceOmitted}
		}
		out := make([]any, 0, min(len(v), traceMemberLimit+1))
		for _, child := range v[:min(len(v), traceMemberLimit)] {
			out = append(out, cleanTraceValue(child, depth+1, unpack))
		}
		if len(out) < len(v) {
			out = append(out, traceOmitted)
		}
		return out
	case map[string]any:
		if depth >= traceDepthLimit && len(v) > 0 {
			return map[string]any{traceOmissionKey(v): traceOmitted}
		}
		mediaType, _ := v["type"].(string)
		source, _ := v["source"].(map[string]any)
		sourceType, _ := source["type"].(string)
		media := strings.EqualFold(mediaType, "image") || strings.EqualFold(mediaType, "input_image") ||
			strings.EqualFold(mediaType, "base64") || strings.EqualFold(sourceType, "base64")
		out := make(map[string]any, min(len(v), traceMemberLimit+10))
		ordinary := 0
		for _, key := range traceSortedKeys(v) {
			if tracePriority(key) >= len(traceDiagnosticKeys) {
				if ordinary >= traceMemberLimit {
					out[traceOmissionKey(v)] = traceOmitted
					break
				}
				ordinary++
			}
			if media && (key == "data" || key == "image_url") {
				out[key] = cleanTraceMedia(v[key], depth+1, unpack)
			} else {
				out[key] = cleanTraceValue(v[key], depth+1, unpack)
			}
		}
		return out
	}
	return value
}

func cleanTraceMedia(value any, depth int, unpack bool) any {
	if s, ok := value.(string); ok {
		if traceDataURIHeader.MatchString(s) {
			return cleanTraceValue(s, depth, false)
		}
		if s != "" {
			return traceMediaMarker(utf8.RuneCountInString(s))
		}
	}
	if fields, ok := value.(map[string]any); ok && depth < traceDepthLimit {
		copy := maps.Clone(fields)
		if url, ok := fields["url"].(string); ok {
			copy["url"] = cleanTraceMedia(url, depth+1, false)
		}
		return cleanTraceValue(copy, depth, unpack)
	}
	return cleanTraceValue(value, depth, unpack)
}

func traceSortedKeys(fields map[string]any) []string {
	return slices.SortedFunc(maps.Keys(fields), func(a, b string) int {
		if priority := tracePriority(a) - tracePriority(b); priority != 0 {
			return priority
		}
		return strings.Compare(a, b)
	})
}

// Reserve enough space for every alias before giving a large response any
// remaining space. Smaller aliases return their unused budget to the pool.
func (b traceBudget) fitReturns(fields map[string]any, limit int) map[string]any {
	clean := cleanTraceValue(fields, -1, true).(map[string]any)
	if b.size(clean) <= limit {
		return clean
	}
	final := make(map[string]any, len(clean))
	keys := make([]string, 0, len(clean))
	for _, key := range traceReturnKeys {
		if _, present := clean[key]; present {
			final[key] = nil
			keys = append(keys, key)
		}
	}
	available := limit - b.size(final) + len(keys)*b.size(nil)
	slices.SortStableFunc(keys, func(a, other string) int { return b.size(clean[a]) - b.size(clean[other]) })
	for i, key := range keys {
		share := available / (len(keys) - i)
		child := b.fitClean(clean[key], share, 0, true)
		if child == nil && clean[key] != nil {
			// Even the smallest return share reserves room for these markers.
			child = traceOmitted
			if number, ok := clean[key].(json.Number); ok {
				child = "⟦omitted " + strconv.Itoa(len(number)) + " runes⟧"
			}
		}
		final[key] = child
		available -= b.size(child)
	}
	return final
}

func (b traceBudget) fit(value any, limit, depth int, unpack bool) any {
	return b.fitClean(cleanTraceValue(value, depth, unpack), limit, depth, unpack)
}

// fitClean measures each candidate in its actual JSON encoding, including the
// additional escaping when a structured result was supplied as a JSON string.
func (b traceBudget) fitClean(value any, limit, depth int, unpack bool) any {
	if b.size(value) <= limit {
		return value
	}
	switch v := value.(type) {
	case string:
		if unpack {
			if decoded := decodeTraceContainer(v); decoded != nil {
				nested := b
				nested.size = func(candidate any) int {
					encoded, _ := json.Marshal(candidate)
					return b.size(string(encoded))
				}
				if fitted := nested.fitClean(decoded, limit, depth, false); fitted != nil {
					encoded, _ := json.Marshal(fitted)
					return string(encoded)
				}
				return nil
			}
		}
		return b.fitText(v, limit)
	case map[string]any:
		out := make(map[string]any)
		marker := traceOmissionKey(v)
		out[marker] = traceOmitted
		if b.size(out) > limit {
			return nil
		}
		for _, key := range traceSortedKeys(v) {
			if traceIsOmission(key, v[key]) {
				continue
			}
			out[key] = nil
			overhead := b.size(out) - b.size(nil)
			child := b.fitClean(v[key], limit-overhead, depth+1, unpack)
			if child == nil && (v[key] != nil || b.size(nil) > limit-overhead) {
				delete(out, key)
				continue
			}
			out[key] = child
		}
		return out
	case []any:
		out := []any{traceOmitted}
		if b.size(out) > limit {
			return nil
		}
		for index, item := range v {
			if index == len(v)-1 && item == traceOmitted {
				break
			}
			i := len(out) - 1
			candidate := append(out[:i], nil, traceOmitted)
			overhead := b.size(candidate) - b.size(nil)
			child := b.fitClean(item, limit-overhead, depth+1, unpack)
			if child == nil && (item != nil || b.size(nil) > limit-overhead) {
				out[i] = traceOmitted
				break
			}
			candidate[i] = child
			out = candidate
		}
		return out
	}
	return nil
}

func traceIsOmission(key string, value any) bool {
	suffix, reserved := strings.CutPrefix(key, "_memlane_omitted")
	return reserved && strings.Trim(suffix, "_") == "" && value == traceOmitted
}

func (b traceBudget) fitText(s string, limit int) any {
	const markPrefix = "⟦omitted "
	const markSuffix = " runes⟧"
	count := utf8.RuneCountInString(s)
	marker := markPrefix + strconv.Itoa(count) + markSuffix
	free := limit - b.size(marker)
	if free < 0 {
		return nil
	}
	headBudget := free * b.headQuarter / 4
	if b.headQuarter == 0 {
		headBudget = free / 3
	}
	tailBudget := free - headBudget
	base := b.size("")
	head, tail, removed := 0, len(s), count
	for head < tail {
		_, width := utf8.DecodeRuneInString(s[head:tail])
		cost := b.size(s[head:head+width]) - base
		if cost > headBudget {
			break
		}
		headBudget -= cost
		head += width
		removed--
	}
	for tail > head {
		_, width := utf8.DecodeLastRuneInString(s[head:tail])
		cost := b.size(s[tail-width:tail]) - base
		if cost > tailBudget {
			break
		}
		tailBudget -= cost
		tail -= width
		removed--
	}
	// Keep system markers atomic so evidence readers can discard them.
	for _, span := range traceMarker.FindAllStringIndex(s, -1) {
		if span[0] < head && head < span[1] {
			head = span[0]
		}
		if span[0] < tail && tail < span[1] {
			tail = span[1]
		}
	}
	removed = utf8.RuneCountInString(s[head:tail])
	return s[:head] + markPrefix + strconv.Itoa(removed) + markSuffix + s[tail:]
}

func hookTraceObservation(req captureRequest, host string) *hooks.TraceObservation {
	o := req.TraceObservation
	if o == nil || o.Evidence != "hook_event" || traceAdmissionHost(host) == "" {
		return nil
	}
	return o
}

func traceVersionedDigest(input inboxPayload, fields map[string]any, o *hooks.TraceObservation) string {
	input.Content, _ = json.Marshal(fields)
	observation := *o
	observation.PrimaryResult = nil
	encoded, _ := json.Marshal(struct {
		Payload     inboxPayload
		Observation *hooks.TraceObservation
	}{input, &observation})
	return "trace-v1:" + digest(encoded)
}

// previousTraceExitDigest reconstructs the old projection only when the exit
// observation is fully accounted for by the result body retained on the wire.
func previousTraceExitDigest(input inboxPayload, fields map[string]any, host string, o *hooks.TraceObservation) string {
	if !hooks.IsShellTraceTool(traceTool(fields)) || o.ExitCode == nil || o.ConflictingExit || o.UnparseableExit || o.Ambiguous {
		return ""
	}
	var aliases []string
	for _, resultKey := range []string{"method_return_value", "result"} {
		result, _ := fields[resultKey].(map[string]any)
		for _, exitKey := range []string{"exit_code", "exitCode"} {
			number, ok := result[exitKey].(json.Number)
			evidenceKey := "result." + exitKey
			evidence, observed := o.ExitEvidence[evidenceKey]
			if !ok || !observed || !hooks.TraceNumberPreserved(number, evidence) ||
				!hooks.TraceNumberPreserved(number, *o.ExitCode) {
				continue
			}
			if _, err := number.Int64(); err != nil {
				aliases = append(aliases, evidenceKey)
			}
		}
	}
	old, missed := o.BeforeIntegralExitAliases(aliases)
	if !missed {
		return ""
	}
	params := fields["method_params"]
	if fields["status"] != hooks.TraceStatus(host, traceTool(fields), params, *o, "success") {
		return ""
	}
	previous := maps.Clone(fields)
	previous["status"] = hooks.TraceStatus(host, traceTool(fields), params, old, "success")
	return traceVersionedDigest(input, previous, &old)
}

func traceRequestIdentity(req captureRequest, fields map[string]any, host, legacyHash string) (string, []string, string, func(string) string) {
	host = traceAdmissionHost(host)
	o := hookTraceObservation(req, host)
	input := req.inboxPayload
	oldFields, oldMetadata, lossless := losslessFloatTracePayload(input, fields)
	if o == nil {
		var previous []string
		if lossless {
			input.SourceMeta.ExternalMetadata = oldMetadata
			if fallback := unversionedTraceDigest(input, oldFields); fallback != legacyHash {
				previous = append(previous, fallback)
			}
		}
		return legacyHash, previous, "", nil
	}
	canonical := maps.Clone(fields)
	stableTime := o.GeneratedTime && o.CallID != "" && req.MessageID == "tool:"+o.CallID
	if stableTime {
		delete(canonical, "time")
	}
	current := traceVersionedDigest(input, canonical, o)
	var previous []string
	if candidate := previousTraceExitDigest(input, canonical, host, o); candidate != "" && candidate != current {
		previous = append(previous, candidate)
	}
	primary := previousPrimaryTraceDigest(input, canonical, host, o)
	if !lossless {
		return current, previous, primary, nil
	}
	input.SourceMeta.ExternalMetadata = oldMetadata
	return current, previous, primary, func(firstTime string) string {
		legacy := maps.Clone(oldFields)
		legacy["origin_function"] = strings.TrimSpace(traceTool(legacy))
		legacy["status"] = "success"
		if o.LegacyFailed {
			legacy["status"] = "error"
		}
		delete(legacy, "error_message")
		if o.LegacyErrorMessage != "" {
			legacy["error_message"] = o.LegacyErrorMessage
		}
		if stableTime {
			if _, err := time.Parse(time.RFC3339Nano, firstTime); err != nil {
				return ""
			}
			legacy["time"] = firstTime
		}
		return unversionedTraceDigest(input, legacy)
	}
}

func previousPrimaryTraceDigest(input inboxPayload, fields map[string]any, host string, o *hooks.TraceObservation) string {
	name := traceTool(fields)
	primary := o.PrimaryResult
	if host != hooks.HostAntigravity || !hooks.IsShellTraceTool(name) || primary == nil ||
		primary.ExitCode != nil || len(primary.ExitEvidence) != 0 || primary.Failed ||
		(o.ExitCode == nil && !o.Failed) {
		return ""
	}
	body := hooks.ObserveTrace(host, "", name, nil, fields["method_return_value"])
	if len(body.ExitEvidence) != 0 || body.Failed {
		return ""
	}
	params := fields["method_params"]
	if fields["status"] != hooks.TraceStatus(host, name, params, *o, "success") {
		return ""
	}
	oldFields := maps.Clone(fields)
	oldFields["status"] = hooks.TraceStatus(host, name, params, *primary, "success")
	delete(oldFields, "error_message")
	return traceVersionedDigest(input, oldFields, primary)
}

func losslessFloatTracePayload(input inboxPayload, fields map[string]any) (map[string]any, map[string]any, bool) {
	raw, _ := json.Marshal(fields)
	var oldFields map[string]any
	if json.Unmarshal(raw, &oldFields) != nil || !legacyTraceNumbersMatch(fields, oldFields) {
		return nil, nil, false
	}
	exactMetadata := input.SourceMeta.ExternalMetadata
	raw, _ = json.Marshal(exactMetadata)
	var oldMetadata map[string]any
	if json.Unmarshal(raw, &oldMetadata) != nil || !legacyTraceNumbersMatch(exactMetadata, oldMetadata) {
		return nil, nil, false
	}
	return oldFields, oldMetadata, true
}

func unversionedTraceDigest(input inboxPayload, fields map[string]any) string {
	input.Content, _ = json.Marshal(fields)
	data, _ := json.Marshal(input)
	return digest(data)
}

// tracePrivacySupplements collects text exposed by normalization and decoding.
func tracePrivacySupplements(normalized map[string]any, observation *hooks.TraceObservation, command traceCommandInfo) []any {
	budget, _ := traceOutputBudget(normalized, command)
	errorMessage, _ := traceErrorText(normalized, budget == 8192)
	contents := []any{normalized["call_id"], errorMessage}
	if observation != nil {
		contents = append(contents, observation.CallID, observation.ErrorMessage)
	}
	for _, field := range traceReturnKeys {
		contents = appendTracePrivacyContainers(contents, normalized[field])
	}
	return appendTracePrivacyContainers(contents, errorMessage)
}

func appendTracePrivacyContainers(out []any, value any) []any {
	switch v := value.(type) {
	case string:
		if decoded := decodeTraceContainer(v); decoded != nil {
			out = append(out, decoded)
		}
	case []any:
		for _, child := range v {
			out = appendTracePrivacyContainers(out, child)
		}
	case map[string]any:
		for _, child := range v {
			out = appendTracePrivacyContainers(out, child)
		}
	}
	return out
}

func normalizeTrace(req captureRequest, fields map[string]any, host string) traceCommandInfo {
	command, _ := normalizeTraceAdmission(req, fields, host)
	return command
}

func normalizeTraceAdmission(req captureRequest, fields map[string]any, host string) (traceCommandInfo, bool) {
	command := resolveTraceCommand(fields)
	name := traceTool(fields)
	fallback, _ := fields["status"].(string)
	// Output and stdout aliases contain body data. Only structured result
	// envelopes can supply exit evidence.
	host = traceAdmissionHost(host)
	event := hooks.ObserveTrace(host, "", name, fields, fields["method_return_value"], fields["result"])
	event.Evidence = ""
	if o := hookTraceObservation(req, host); o != nil {
		event.Evidence = o.Evidence
		event.Ambiguous = o.Ambiguous
		event.UnparseableExit = event.UnparseableExit || o.UnparseableExit
		event.Failed = event.Failed || o.Failed
		event.Succeeded = event.Succeeded || o.Succeeded
		event.ConflictingExit = event.ConflictingExit || o.ConflictingExit
		if event.ExitCode == nil {
			event.ExitCode = o.ExitCode
		} else if o.ExitCode != nil && *o.ExitCode != *event.ExitCode {
			event.ConflictingExit = true
		}
		if event.ErrorMessage == "" {
			event.ErrorMessage = o.ErrorMessage
		}
		fallback = "success"
		if o.CallID != "" && req.MessageID == "tool:"+o.CallID {
			fields["call_id"] = o.CallID
		}
	}
	if command.Ambiguous || event.Ambiguous {
		command = traceCommandInfo{Ambiguous: true}
		event.Ambiguous = true
	}
	if status := hooks.TraceStatus(host, name, command.Text, event, fallback); status != "" {
		fields["status"] = status
	}
	if event.ErrorMessage != "" && stringField(fields, "error_message") == "" {
		fields["error_message"] = event.ErrorMessage
	}
	if event.ExitCode != nil && !event.ConflictingExit {
		fields["exit_code"] = *event.ExitCode
	}
	return command, event.ConflictingExit || event.UnparseableExit
}

// Compare decimal values before allowing a lexical rewrite such as 1.0 -> 1.
// A float64 roundoff or underflow must never make distinct requests equivalent.
func legacyTraceNumbersMatch(exact, legacy any) bool {
	switch value := exact.(type) {
	case json.Number:
		return hooks.TraceNumberPreserved(value, legacy)
	case map[string]any:
		reencoded, _ := legacy.(map[string]any)
		for key, child := range value {
			if !legacyTraceNumbersMatch(child, reencoded[key]) {
				return false
			}
		}
	case []any:
		reencoded, _ := legacy.([]any)
		if len(value) != len(reencoded) {
			return false
		}
		for i, child := range value {
			if !legacyTraceNumbersMatch(child, reencoded[i]) {
				return false
			}
		}
	}
	return true
}
