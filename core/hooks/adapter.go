package hooks

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"
)

type object = map[string]any

const neutral = "{}"

func Run(ctx context.Context, host, event string, stdin io.Reader, stdout io.Writer, cfg Config) error {
	result := []byte(neutral)
	if os.Getenv("MEMLANE_PROCESSING_SESSION") != "1" {
		raw, err := io.ReadAll(io.LimitReader(stdin, inputLimit(cfg)+1))
		if err != nil {
			err = ErrInput
		} else {
			result, err = Handle(ctx, host, event, raw, cfg)
		}
		if err != nil {
			if cfg.Verbose && cfg.ErrOut != nil {
				if _, err := fmt.Fprintln(cfg.ErrOut, "memlane hook:", err); err != nil {
					_, err = io.WriteString(stdout, neutral+"\n")
					return err
				}
			}
			result = []byte(neutral)
		}
	}
	_, err := stdout.Write(append(result, '\n'))
	return err
}

func inputLimit(cfg Config) int64 {
	if cfg.MaxInputBytes <= 0 {
		return 256 << 10
	}
	return min(cfg.MaxInputBytes, 1<<62)
}

func stringField(in object, keys ...string) string {
	return strings.TrimSpace(rawStringField(in, keys...))
}

func rawStringField(in object, keys ...string) string {
	for _, key := range keys {
		if val, _ := in[key].(string); strings.TrimSpace(val) != "" {
			return val
		}
	}
	return ""
}

// Unlike string aliases, a structured field can explicitly contain null.
func presentField(in object, keys ...string) (any, string) {
	for _, key := range keys {
		if value, present := in[key]; present {
			return value, key
		}
	}
	return nil, ""
}

func workspacePath(host string, in object) string {
	workspace, _ := resolveWorkspacePath(host, in)
	return workspace
}

func resolveWorkspacePath(host string, in object) (string, bool) {
	if host == HostTraeIDE {
		workspace := stringField(in, "cwd", "workspace")
		if !filepath.IsAbs(workspace) {
			return "", true
		}
		if raw, present := in["workspace_roots"]; present {
			roots, _ := raw.([]any)
			if len(roots) != 1 {
				return "", true
			}
			root, _ := roots[0].(string)
			if !filepath.IsAbs(root) || resolvedPath(root) != resolvedPath(workspace) {
				return "", true
			}
		}
		return filepath.Clean(workspace), false
	}
	if host == HostAntigravity {
		if roots, present := stringListField(in["workspacePaths"]); present && len(roots) > 1 {
			cwd := stringField(in, "cwd")
			if !filepath.IsAbs(cwd) {
				return "", true
			}
			canonCWD := resolvedPath(cwd)
			matchedRoot := ""
			for _, root := range roots {
				if !filepath.IsAbs(root) {
					return "", true
				}
				canonRoot := resolvedPath(root)
				if !pathEqualOrUnder(canonCWD, canonRoot) {
					continue
				}
				if matchedRoot != "" && matchedRoot != canonRoot {
					return "", true
				}
				matchedRoot = canonRoot
			}
			if matchedRoot == "" {
				return "", true
			}
			return filepath.Clean(cwd), false
		}
	}
	candidates := []string{stringField(in, "cwd"), stringField(in, "workspace"), stringField(in, "project_path")}
	if host == HostAntigravity {
		candidates = slices.Insert(candidates, 1, firstStringElem(in["workspacePaths"]))
	}
	for _, candidate := range candidates {
		if filepath.IsAbs(candidate) {
			return filepath.Clean(candidate), false
		}
	}
	return "", false
}

func stringListField(raw any) ([]string, bool) {
	switch list := raw.(type) {
	case []any:
		out := make([]string, len(list))
		for i, item := range list {
			if value, ok := item.(string); ok {
				out[i] = strings.TrimSpace(value)
			}
		}
		return out, true
	case []string:
		out := make([]string, len(list))
		for i, item := range list {
			out[i] = strings.TrimSpace(item)
		}
		return out, true
	}
	return nil, false
}

func pathEqualOrUnder(candidate, root string) bool {
	if candidate == "" || root == "" {
		return false
	}
	if candidate == root {
		return true
	}
	prefix := root
	if !strings.HasSuffix(prefix, string(filepath.Separator)) {
		prefix += string(filepath.Separator)
	}
	return strings.HasPrefix(candidate, prefix)
}

func resolvedPath(path string) string {
	_, canonical := CanonicalHookProfileKey(path)
	if canonical != "" {
		return canonical
	}
	return filepath.Clean(path)
}

func Handle(ctx context.Context, host, event string, rawInput []byte, cfg Config) ([]byte, error) {
	if os.Getenv("MEMLANE_PROCESSING_SESSION") == "1" {
		return []byte(neutral), nil
	}
	host = CanonicalHost(host)
	if host == "" {
		return nil, ErrEvent
	}
	if host == HostPi && (event == "resolve" || event == "flush") {
		return []byte(neutral), nil
	}
	if int64(len(rawInput)) > inputLimit(cfg) {
		return nil, ErrInput
	}
	if event == SessionStart && len(bytes.TrimSpace(rawInput)) == 0 {
		return []byte(neutral), nil
	}
	var in object
	decoder := json.NewDecoder(bytes.NewReader(rawInput))
	if event == PostToolUse || event == PostToolUseFailure || host == HostPi && event == "capture" {
		decoder.UseNumber()
	}
	if !json.Valid(rawInput) || decoder.Decode(&in) != nil || in == nil {
		return nil, ErrInput
	}
	// Codex restores context from SessionStart after compaction.
	if event == SessionStart && stringField(in, "source") != "compact" || event == PreCompact && host == HostCodex {
		return []byte(neutral), nil
	}
	sessionID := stringField(in, "session_id")
	if host == HostAntigravity {
		sessionID = antigravitySessionID(in)
	}
	workspace, rejectedWorkspace := resolveWorkspacePath(host, in)
	projectID := stringField(in, "project_id")
	scope := object{"workspace": workspace, "session_id": sessionID}
	// A rejected IDE workspace must never be replaced by a supplied project ID.
	if rejectedWorkspace || (host == HostTraeIDE && workspace == "") {
		return []byte(neutral), nil
	}
	switch {
	case event == SessionStart || event == PreCompact || event == UserPromptSubmit ||
		host == HostAntigravity && event == PreInvocation || host == HostPi && event == "recall":
		prompt := stringField(in, "prompt", "query")
		limit, recallEvent := 5, event
		switch event {
		case SessionStart, PreCompact:
			purpose := "precompact"
			if event == SessionStart {
				limit, purpose = 8, "compact_restore"
			}
			scope["purpose"] = purpose
			if sessionID != "" {
				scope["include_session_context"] = true
			}
		default:
			if host == HostAntigravity {
				prompt = cleanAntigravityUserText(stringField(in, "lastUserInput", "prompt", "query"))
			}
			if prompt == "" {
				return []byte(neutral), nil
			}
			if host == HostAntigravity && event == PreInvocation {
				skip, err := shouldSkipAntigravityRecall(in, prompt)
				if err != nil {
					return nil, err
				}
				if skip {
					return []byte(neutral), nil
				}
			}
			scope["kind"], recallEvent = "distilled", UserPromptSubmit
		}
		query := []rune(prompt)
		scope["project_id"], scope["query"] = projectID, string(query[:min(len(query), 16000)])
		scope["channel"], scope["limit"], scope["mode"] = "automatic", limit, "chunks"
		copyStringField(scope, "turn_id", in, "turn_id", "turnId")
		if promptTime := stringField(in, "prompt_time"); validRFC3339(promptTime) {
			scope["prompt_time"] = promptTime
		} else if recallEvent == UserPromptSubmit {
			scope["prompt_time"] = time.Now().UTC().Format(time.RFC3339)
		}
		if host == HostCodex && recallEvent == UserPromptSubmit {
			facts := codexCaptureProvenance(in)
			if facts.Transcript == "null" && len(query) > 16000 && len(query) <= MaxCodexCapturePromptRunes {
				scope["capture_prompt"] = prompt
			}
			if len(query) > MaxCodexCapturePromptRunes {
				facts.Incomplete = true
			}
			scope["capture_provenance"] = facts
		}
		return recall(ctx, host, recallEvent, scope, cfg)
	case event == PostToolUse || event == PostToolUseFailure || event == Stop || host == HostCodex && event == SubagentStop || event == SessionEnd || host == HostPi && event == "capture":
		payload, ok, err := normalizeCapture(host, event, sessionID, in)
		if err != nil {
			return nil, err
		}
		var ingestErr error
		if ok && payload != nil {
			ingestErr, err = ingest(ctx, cfg, host, event, projectID, sessionID, scope, payload, in)
			if err != nil || ingestErr != nil && event != SessionEnd {
				return nil, cmp.Or(err, ingestErr)
			}
		}
		if event == SessionEnd && sessionID != "" && (workspace != "" || projectID != "") {
			endPayload := object{
				"workspace":  workspace,
				"project_id": projectID,
				"session_id": sessionID,
				"host":       host,
			}
			endErr := forward(ctx, cfg, "/session-end", endPayload, nil)
			if ingestErr != nil && endErr != nil {
				return nil, errors.Join(ingestErr, endErr)
			}
			ingestErr = cmp.Or(ingestErr, endErr)
		}
		if ingestErr != nil {
			return nil, ingestErr
		}
		if host == HostPi && (event == "capture" || event == Stop || event == SessionEnd) {
			return []byte(`{"status":"complete"}`), nil
		}
		return []byte(neutral), nil
	}
	return nil, ErrEvent
}

// Keep payload normalization errors distinct from delivery errors. SessionEnd
// still notifies the gateway when an ingest delivery fails.
func ingest(ctx context.Context, cfg Config, host, event, projectID, sessionID string, scope, payload, in object) (deliveryErr, inputErr error) {
	allowEmptyQuestion := host != HostAntigravity && event == Stop && sessionID != ""
	kind, id, content, observation := captureWithOptions(host, payload, event, allowEmptyQuestion)
	if content == nil {
		return nil, nil
	}
	putString(scope, "project_id", projectID)
	scope["kind"], scope["message_id"], scope["content"], scope["host"] = kind, id, content, host
	if observation != nil {
		scope["trace_observation"] = observation
	}
	copyStringField(scope, "turn_id", payload, "turn_id", "turnId")
	var parent, role string
	switch host {
	case HostCodex:
		if event == Stop || event == SubagentStop {
			scope["capture_provenance"] = codexCaptureProvenance(in)
		}
		if childID, parentID, subRole := resolveCodexSubagent(event, in, sessionID); childID != "" {
			scope["session_id"] = childID
			parent, role = parentID, subRole
		} else if event != SubagentStop {
			parent, role = codexBTWParent(in, sessionID), "btw"
		}
	case HostAntigravity:
		parent, role, inputErr = resolveAntigravityParent(in)
		if inputErr != nil {
			return nil, inputErr
		}
	}
	if parent != "" {
		scope["parent_session_id"] = parent
		putString(scope, "subagent_role", role)
	}
	return forward(ctx, cfg, "/ingest", scope, nil), nil
}

func copyStringField(out object, dest string, in object, keys ...string) {
	putString(out, dest, stringField(in, keys...))
}

func putString(out object, field, value string) {
	if value != "" {
		out[field] = value
	}
}

func normalizeCapture(host, event, sessionID string, in object) (object, bool, error) {
	switch {
	case host == HostAntigravity && (event == PostToolUse || event == PostToolUseFailure):
		return normalizeAntigravityToolCapture(in), true, nil
	case host == HostAntigravity && (event == Stop || event == SessionEnd):
		return normalizeAntigravityStopCapture(in)
	case host == HostCodex && event == SubagentStop:
		return normalizeCodexSubagentStopCapture(event, in, sessionID)
	case host == HostCodex && event == Stop:
		if childID, _, _ := resolveCodexSubagent(event, in, sessionID); childID != "" {
			return normalizeCodexSubagentStopCapture(event, in, sessionID)
		}
		return normalizeStopCapture(in, sessionID)
	case event == Stop:
		return normalizeStopCapture(in, sessionID)
	}
	return in, true, nil
}

func capture(in object, event string) (kind, id string, content object) {
	kind, id, content, _ = captureWithOptions("", in, event, false)
	return
}

func captureWithOptions(host string, in object, event string, allowEmptyQuestion bool) (kind, id string, content object, observation *TraceObservation) {
	fields := captureFields(in)
	now := time.Now()
	timestamp := now.UTC().Format(time.RFC3339)
	id = stringField(fields, "turn_id", "turnId", "event_id", "message_id")
	if (event == PostToolUse || event == PostToolUseFailure) || event == "capture" && stringField(fields, "type") == "trace" {
		name := rawStringField(fields, "tool_name", "origin_function")
		if name == "" || IsSelfCaptureTool(name) {
			return "", "", nil, nil
		}
		callID := stringField(fields, "tool_use_id", "call_id")
		if callID != "" {
			id = "tool:" + callID
		}
		params, _ := presentField(fields, "tool_input", "method_params")
		switch params.(type) {
		case nil:
			params = object{}
		case object:
		default:
			params = object{"input": params}
		}
		responseKeys := []string{"tool_response", "method_return_value"}
		if host == HostAntigravity {
			responseKeys = append(responseKeys, "result")
		}
		response, responseKey := presentField(fields, responseKeys...)
		responses := []any{response}
		for _, key := range []string{"method_return_value", "result"} {
			if key != responseKey && fields[key] != nil {
				responses = append(responses, fields[key])
			}
		}
		o := ObserveTrace(host, event, name, fields, responses...)
		toolCall, _ := fields["toolCall"].(object)
		o.Ambiguous = projectedTraceCommandAmbiguous(fields, toolCall["args"], params)
		for _, alias := range []string{stringField(fields, "tool_name"), stringField(fields, "origin_function"),
			stringField(fields, "tool"), stringField(toolCall, "name")} {
			o.Ambiguous = o.Ambiguous || traceName(alias) != "" && traceName(alias) != traceName(name)
		}
		o.CallID = callID
		hostTime := stringField(fields, "time", "timestamp", "event_at")
		o.GeneratedTime = hostTime == ""
		timestamp = cmp.Or(hostTime, timestamp)
		// Record the old status and error projection so old receipts can be proved.
		errorMessage := stringField(fields, "error_message", "errorMessage")
		failure := event == PostToolUseFailure || fields["is_error"] == true || stringField(fields, "status") == "error" || errorMessage != ""
		if detail := fields["error"]; detail != nil && detail != false && detail != "" {
			failure = true
			if response == nil {
				response = detail
			}
			errorMessage = cmp.Or(errorMessage, traceErrorText(detail))
		}
		o.LegacyFailed, o.LegacyErrorMessage = failure, errorMessage
		if host == HostAntigravity && len(responses) > 1 && IsShellTraceTool(name) {
			primary := ObserveTrace(host, event, name, fields, responses[0])
			primary.Ambiguous, primary.CallID, primary.GeneratedTime = o.Ambiguous, o.CallID, o.GeneratedTime
			primary.LegacyFailed, primary.LegacyErrorMessage = o.LegacyFailed, o.LegacyErrorMessage
			if primary.ExitCode == nil && len(primary.ExitEvidence) == 0 && !primary.Failed &&
				(o.ExitCode != nil || o.Failed) {
				o.PrimaryResult = &primary
			}
		}
		status := TraceStatus(host, name, params, o, "success")
		content = object{"origin_function": name, "method_params": params, "method_return_value": response, "status": status, "time": timestamp}
		putString(content, "error_message", o.ErrorMessage)
		return "capture_trace", id, content, &o
	}
	question, answer := stringField(fields, "question", "prompt"), stringField(fields, "answer", "last_assistant_message")
	if question == "" {
		question = payloadMediaPlaceholder(fields)
	}
	if answer == "" || (!allowEmptyQuestion && question == "") {
		return "", "", nil, nil
	}
	var ctxMap object
	switch incoming := fields["context"].(type) {
	case object:
		ctxMap = maps.Clone(incoming)
	case string:
		if err := json.Unmarshal([]byte(incoming), &ctxMap); err != nil {
			// Discard any partially decoded optional context.
			ctxMap = nil
		}
	}
	promptTime := stringField(fields, "prompt_time")
	eventTime := stringField(fields, "time")
	content = object{"question": question, "answer": answer, "time": cmp.Or(eventTime, timestamp)}
	putString(content, "prompt_time", promptTime)
	if question != "" && stringField(ctxMap, "date") == "" && promptTime == "" && eventTime == "" {
		if ctxMap == nil {
			ctxMap = object{}
		}
		ctxMap["date"] = now.Format("2006-01-02")
	}
	if len(ctxMap) > 0 {
		content["context"] = ctxMap
	}
	return "capture_qa", id, content, nil
}

func recall(ctx context.Context, host, hookEventName string, scope object, cfg Config) ([]byte, error) {
	var out struct {
		Context string `json:"context"`
		Hits    []struct {
			Title   string `json:"title"`
			Snippet string `json:"snippet"`
		} `json:"hits"`
	}
	if err := forward(ctx, cfg, "/recall", scope, &out); err != nil {
		return nil, err
	}
	contextText := strings.TrimSpace(out.Context)
	if contextText == "" {
		var lines []string
		for _, hit := range out.Hits {
			title, snippet := strings.TrimSpace(hit.Title), strings.TrimSpace(hit.Snippet)
			if title != "" && snippet != "" {
				title += ": "
			}
			if title+snippet != "" {
				lines = append(lines, "- "+title+snippet)
			}
		}
		contextText = strings.Join(lines, "\n")
	}
	if hookEventName == PreCompact && contextText != "" && !strings.HasPrefix(contextText, "## Memlane Memory Anchor") {
		contextText = "## Memlane Memory Anchor\n" + contextText
	}
	if host == HostPi {
		return json.Marshal(object{"status": "complete", "context": contextText})
	}
	if contextText == "" {
		return []byte(neutral), nil
	}
	if host == HostAntigravity {
		message := object{"systemMessage": contextText}
		return json.Marshal(object{"injectSteps": []object{{"systemMessage": message}}})
	}
	return json.Marshal(object{"hookSpecificOutput": object{"hookEventName": hookEventName, "additionalContext": contextText}})
}

var localTransport = &http.Transport{DialContext: (&net.Dialer{}).DialContext}

const (
	defaultRecallTimeout = 10 * time.Second
	defaultIngestTimeout = 5 * time.Second
)

func defaultTimeout(path string) time.Duration {
	if path == "/recall" {
		return defaultRecallTimeout
	}
	return defaultIngestTimeout
}

var hookConnRefusedBackoffs = []time.Duration{
	50 * time.Millisecond,
	100 * time.Millisecond,
	200 * time.Millisecond,
	400 * time.Millisecond,
	600 * time.Millisecond,
	800 * time.Millisecond,
	850 * time.Millisecond,
}

func sleepWithContext(ctx context.Context, d time.Duration) bool {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}

func forward(ctx context.Context, cfg Config, path string, payload object, result any) error {
	if err := ValidateGatewayURL(cfg.GatewayURL); err != nil {
		return err
	}
	token := cfg.KeyToken
	if token == "" {
		var err error
		token, err = ReadPrivateKey(cfg.KeyFile)
		if err != nil {
			return err
		}
	}
	timeout := cfg.Timeout
	if timeout <= 0 {
		timeout = defaultTimeout(path)
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	client := http.Client{}
	if cfg.HTTPClient != nil {
		client = *cfg.HTTPClient
	}
	if client.Transport == nil {
		client.Transport = localTransport
	}
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	data, err := json.Marshal(payload)
	if err != nil {
		return ErrInput
	}
	targetURL := strings.Replace(strings.TrimRight(cfg.GatewayURL, "/"), "http://localhost:", "http://127.0.0.1:", 1) + path
	var resp *http.Response
	for attempt := 0; ; attempt++ {
		req, reqErr := http.NewRequestWithContext(ctx, http.MethodPost, targetURL, bytes.NewReader(data))
		if reqErr != nil {
			return ErrInvalidGateway
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Api-Key", token)
		resp, err = client.Do(req)
		if err == nil {
			break
		}
		if !errors.Is(err, syscall.ECONNREFUSED) || attempt >= len(hookConnRefusedBackoffs) {
			return ErrTransport
		}
		if !sleepWithContext(ctx, hookConnRefusedBackoffs[attempt]) {
			return ErrTransport
		}
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return HTTPError(resp.StatusCode)
	}
	if result != nil {
		if raw, err := readBounded(resp.Body, 1<<20, ErrResponse); err != nil || json.Unmarshal(raw, result) != nil {
			return ErrResponse
		}
	}
	return nil
}
