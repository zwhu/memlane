package hooks

import (
	"bytes"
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
	"strings"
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
				if _, noteErr := fmt.Fprintln(cfg.ErrOut, "memlane hook:", err); noteErr != nil {
					// The diagnostic stream is optional. The hook response still goes to stdout.
					_, writeErr := io.WriteString(stdout, neutral+"\n")
					return writeErr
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
	for _, key := range keys {
		if val, ok := in[key].(string); ok && strings.TrimSpace(val) != "" {
			return strings.TrimSpace(val)
		}
	}
	return ""
}

func workspacePath(host string, in object) string {
	workspace := stringField(in, "cwd", "workspace")
	if host != HostTraeIDE {
		if host == HostAntigravity {
			if candidate := stringField(in, "cwd"); filepath.IsAbs(candidate) {
				return filepath.Clean(candidate)
			}
			if candidate := firstStringElem(in["workspacePaths"]); filepath.IsAbs(candidate) {
				return filepath.Clean(candidate)
			}
		}
		for _, name := range []string{"cwd", "workspace", "project_path"} {
			if candidate := stringField(in, name); filepath.IsAbs(candidate) {
				return filepath.Clean(candidate)
			}
		}
		return ""
	}
	if !filepath.IsAbs(workspace) {
		return ""
	}
	workspace = filepath.Clean(workspace)
	if host == HostTraeIDE {
		if raw, present := in["workspace_roots"]; present {
			roots, ok := raw.([]any)
			if !ok || len(roots) != 1 {
				return ""
			}
			root, ok := roots[0].(string)
			if !ok || !filepath.IsAbs(root) || resolvedPath(root) != resolvedPath(workspace) {
				return ""
			}
		}
	}
	return workspace
}

func resolvedPath(path string) string {
	path = filepath.Clean(path)
	if target, err := filepath.EvalSymlinks(path); err == nil {
		return target
	}
	return path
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
	if event == SessionStart && stringField(in, "source") != "compact" {
		return []byte(neutral), nil
	}
	sessionID := stringField(in, "session_id")
	if host == HostAntigravity {
		sessionID = antigravitySessionID(in)
	}
	workspace := workspacePath(host, in)
	projectID := stringField(in, "project_id")
	scope := object{"workspace": workspace, "session_id": sessionID}
	// A rejected IDE workspace must never be replaced by a supplied project ID.
	if host == HostTraeIDE && workspace == "" {
		return []byte(neutral), nil
	}
	switch {
	case event == SessionStart:
		query := []rune(stringField(in, "prompt", "query"))
		scope["project_id"], scope["query"] = projectID, string(query[:min(len(query), 16000)])
		scope["channel"], scope["limit"] = "automatic", 8
		scope["mode"], scope["purpose"] = "hybrid", "compact_restore"
		if sessionID != "" {
			scope["include_session_context"] = true
		}
		if turnID := stringField(in, "turn_id", "turnId"); turnID != "" {
			scope["turn_id"] = turnID
		}
		if promptTime := stringField(in, "prompt_time"); validRFC3339(promptTime) {
			scope["prompt_time"] = promptTime
		}
		return recall(ctx, host, SessionStart, scope, cfg)
	case event == PreCompact:
		// Codex accepts context from SessionStart after compaction.
		if host == HostCodex {
			return []byte(neutral), nil
		}
		query := []rune(stringField(in, "prompt", "query"))
		scope["project_id"], scope["query"] = projectID, string(query[:min(len(query), 16000)])
		scope["channel"], scope["limit"] = "automatic", 5
		scope["mode"], scope["purpose"] = "hybrid", "precompact"
		if sessionID != "" {
			scope["include_session_context"] = true
		}
		if turnID := stringField(in, "turn_id", "turnId"); turnID != "" {
			scope["turn_id"] = turnID
		}
		if promptTime := stringField(in, "prompt_time"); validRFC3339(promptTime) {
			scope["prompt_time"] = promptTime
		}
		return recall(ctx, host, PreCompact, scope, cfg)
	case event == UserPromptSubmit || host == HostAntigravity && event == PreInvocation || host == HostPi && event == "recall":
		prompt := stringField(in, "prompt", "query")
		if host == HostAntigravity {
			prompt = cleanAntigravityUserText(stringField(in, "lastUserInput", "prompt", "query"))
		}
		query := []rune(prompt)
		if len(query) == 0 {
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
		scope["project_id"], scope["query"] = projectID, string(query[:min(len(query), 16000)])
		scope["channel"], scope["limit"] = "automatic", 5
		scope["mode"], scope["kind"] = "hybrid", "distilled"
		if turnID := stringField(in, "turn_id", "turnId"); turnID != "" {
			scope["turn_id"] = turnID
		}
		promptTime := stringField(in, "prompt_time")
		if !validRFC3339(promptTime) {
			promptTime = time.Now().UTC().Format(time.RFC3339)
		}
		scope["prompt_time"] = promptTime
		if host == HostCodex {
			facts := codexCaptureProvenance(in)
			if facts.Transcript == "null" && len(query) > 16000 && len(query) <= MaxCodexCapturePromptRunes {
				scope["capture_prompt"] = prompt
			}
			if len(query) > MaxCodexCapturePromptRunes {
				facts.Incomplete = true
			}
			scope["capture_provenance"] = facts
		}
		return recall(ctx, host, UserPromptSubmit, scope, cfg)
	case event == PostToolUse || event == PostToolUseFailure || event == Stop || event == SessionEnd || host == HostPi && event == "capture":
		payload := in
		allowEmptyQuestion := false
		if host == HostAntigravity {
			normalized, ok, err := normalizeAntigravityCapture(in, event)
			if err != nil {
				return nil, err
			}
			if !ok {
				payload = nil
			} else {
				payload = normalized
				if event == PostToolUse || event == PostToolUseFailure {
					if call, ok := in["toolCall"].(object); ok && stringField(in, "tool_name", "origin_function") == "" {
						if name, ok := call["name"].(string); ok {
							payload["tool_name"] = name
						}
					}
				}
			}
		} else if event == Stop {
			normalized, ok, err := normalizeStopCapture(in, sessionID)
			if err != nil {
				return nil, err
			}
			if !ok {
				payload = nil
			} else {
				payload = normalized
				allowEmptyQuestion = sessionID != ""
			}
		}
		var ingestErr error
		if payload != nil {
			kind, id, content, observation := captureWithOptions(host, payload, event, allowEmptyQuestion)
			if content != nil {
				ingestScope := object{"workspace": workspace, "session_id": sessionID}
				if projectID != "" {
					ingestScope["project_id"] = projectID
				}
				ingestScope["kind"], ingestScope["message_id"], ingestScope["content"] = kind, id, content
				ingestScope["host"] = host
				if observation != nil {
					ingestScope["trace_observation"] = observation
				}
				if host == HostCodex {
					if event == Stop {
						ingestScope["capture_provenance"] = codexCaptureProvenance(in)
					}
					if parent := codexBTWParent(in, sessionID); parent != "" {
						ingestScope["parent_session_id"], ingestScope["subagent_role"] = parent, "btw"
					}
				}
				if turnID := stringField(payload, "turn_id", "turnId"); turnID != "" {
					ingestScope["turn_id"] = turnID
				}
				if host == HostAntigravity {
					parentSessionID, subagentRole, err := resolveAntigravityParent(in)
					if err != nil {
						return nil, err
					}
					if parentSessionID != "" {
						ingestScope["parent_session_id"] = parentSessionID
						if subagentRole != "" {
							ingestScope["subagent_role"] = subagentRole
						}
					}
				}
				if err := forward(ctx, cfg, "/ingest", ingestScope, nil); err != nil {
					if event != SessionEnd {
						return nil, err
					}
					ingestErr = err
				}
			}
		}
		if event == SessionEnd && sessionID != "" && (workspace != "" || projectID != "") {
			endPayload := object{
				"workspace":  workspace,
				"project_id": projectID,
				"session_id": sessionID,
				"host":       host,
			}
			if err := forward(ctx, cfg, "/session-end", endPayload, nil); err != nil {
				if ingestErr != nil {
					return nil, errors.Join(ingestErr, err)
				}
				return nil, err
			}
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

func capture(in object, event string) (kind, id string, content object) {
	kind, id, content, _ = captureWithOptions("", in, event, false)
	return
}

func captureWithOptions(host string, in object, event string, allowEmptyQuestion bool) (kind, id string, content object, observation *TraceObservation) {
	fields := in
	if entry, ok := in["entry"].(object); ok {
		fields = maps.Clone(in)
		maps.Copy(fields, entry)
	}
	now := time.Now()
	timestamp := now.UTC().Format(time.RFC3339)
	id = stringField(fields, "turn_id", "turnId", "event_id", "message_id")
	if event == PostToolUse || event == PostToolUseFailure || event == "capture" && stringField(fields, "type") == "trace" {
		name := stringField(fields, "tool_name", "origin_function")
		if name == "" || IsSelfCaptureTool(name) {
			return "", "", nil, nil
		}
		for _, key := range []string{"tool_name", "origin_function"} {
			if value, ok := fields[key].(string); ok && strings.TrimSpace(value) != "" {
				name = value
				break
			}
		}
		callID := stringField(fields, "tool_use_id", "call_id")
		if callID != "" {
			id = "tool:" + callID
		}
		params, ok := fields["tool_input"]
		if !ok {
			params = fields["method_params"]
		}
		if params == nil {
			params = object{}
		} else if _, ok := params.(object); !ok {
			params = object{"input": params}
		}
		responseKey := "tool_response"
		if _, ok := fields[responseKey]; !ok {
			responseKey = "method_return_value"
		}
		if _, ok := fields[responseKey]; !ok && host == HostAntigravity {
			responseKey = "result"
		}
		response := fields[responseKey]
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
		if hostTime != "" {
			timestamp = hostTime
		}
		// Record the old status and error projection so old receipts can be proved.
		errorMessage := stringField(fields, "error_message", "errorMessage")
		failure := event == PostToolUseFailure || fields["is_error"] == true || stringField(fields, "status") == "error" || errorMessage != ""
		if detail := fields["error"]; detail != nil && detail != false && detail != "" {
			failure = true
			if response == nil {
				response = detail
			}
			if errorMessage == "" {
				switch value := detail.(type) {
				case string:
					errorMessage = value
				case object:
					errorMessage = stringField(value, "message", "detail")
				}
			}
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
		if o.ErrorMessage != "" {
			content["error_message"] = o.ErrorMessage
		}
		return "capture_trace", id, content, &o
	}
	question, answer := stringField(fields, "question", "prompt"), stringField(fields, "answer", "last_assistant_message")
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
	content = object{"question": question, "answer": answer, "time": timestamp}
	if promptTime != "" {
		content["prompt_time"] = promptTime
	}
	if eventTime != "" {
		content["time"] = eventTime
	}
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
				lines = append(lines, "- "+title+": "+snippet)
			} else if title+snippet != "" {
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
	if host == HostAntigravity {
		return formatAntigravityRecall(contextText)
	}
	if contextText == "" {
		return []byte(neutral), nil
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
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.Replace(strings.TrimRight(cfg.GatewayURL, "/"), "http://localhost:", "http://127.0.0.1:", 1)+path, bytes.NewReader(data))
	if err != nil {
		return ErrInvalidGateway
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Api-Key", token)
	resp, err := client.Do(req)
	if err != nil {
		return ErrTransport
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return HTTPError(resp.StatusCode)
	}
	if result != nil {
		raw, err := io.ReadAll(io.LimitReader(resp.Body, (1<<20)+1))
		if err != nil || len(raw) > 1<<20 || json.Unmarshal(raw, result) != nil {
			return ErrResponse
		}
	}
	return nil
}
