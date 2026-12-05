package bridge

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
)

type rpc struct {
	*transport
	seq int
}

func (r *rpc) notify(ctx context.Context, clock *ActivityClock, method string, params map[string]any) error {
	return r.send(ctx, clock, map[string]any{"method": method, "params": params}, false)
}

func (r *rpc) request(ctx context.Context, clock *ActivityClock, method string, params map[string]any) (int, error) {
	r.seq++
	return r.seq, r.send(ctx, clock, map[string]any{"id": r.seq, "method": method, "params": params}, method == "turn/start")
}

func sameRPCID(actual any, expected int) bool {
	n, ok := actual.(json.Number)
	if !ok {
		return false
	}
	i, err := n.Int64()
	return err == nil && i == int64(expected)
}

func (r *rpc) call(ctx context.Context, clock *ActivityClock, method string, params map[string]any) (map[string]any, error) {
	id, err := r.request(ctx, clock, method, params)
	if err != nil {
		return nil, err
	}
	for {
		row, err := r.read(ctx, clock)
		if err != nil {
			return nil, err
		}
		if value, ok := row["id"]; ok {
			if !sameRPCID(value, id) || truth(row["method"]) || truth(row["error"]) {
				return nil, fault("codex_rpc_rejected")
			}
			clock.Touch()
			if err := r.check(ctx, clock); err != nil {
				return nil, err
			}
			return object(row["result"]), nil
		}
		if row["method"] == "error" {
			return nil, remoteError(object(row["params"])["error"])
		}
		if strings.HasPrefix(text(row["method"]), "item/") {
			return nil, fault("codex_tool_or_rpc_rejected")
		}
	}
}

var codexRemoteCodes = map[string]BridgeError{
	"unauthorized":                  {Code: "codex_authentication_failed", Status: 502},
	"usageLimitExceeded":            {Code: "codex_quota_exceeded", Status: 429},
	"sessionBudgetExceeded":         {Code: "codex_quota_exceeded", Status: 429},
	"rateLimitExceeded":             {Code: "codex_rate_limited", Status: 429},
	"modelNotFound":                 {Code: "codex_model_unavailable", Status: 502},
	"contextWindowExceeded":         {Code: "codex_context_exceeded", Status: 400},
	"badRequest":                    {Code: "codex_request_invalid", Status: 400},
	"sandboxError":                  {Code: "codex_isolation_failed", Status: 502},
	"httpConnectionFailed":          {Code: "codex_connection_failed", Status: 502},
	"responseStreamDisconnected":    {Code: "codex_stream_disconnected", Status: 502},
	"responseTooManyFailedAttempts": {Code: "codex_connection_failed", Status: 502},
	"internalServerError":           {Code: "codex_upstream_error", Status: 502},
}

func remoteError(raw any) *BridgeError {
	row := object(raw)
	info := row["codexErrorInfo"]
	tag := text(info)
	if one := object(info); len(one) == 1 {
		for key := range one {
			tag = key
		}
	}
	if tag == "other" {
		var detail map[string]any
		if decode([]byte(text(row["message"])), &detail) == nil {
			body := object(detail["error"])
			if body["code"] == "model_not_found" {
				return fault("codex_model_unavailable", 502)
			}
			if body["code"] == "invalid_json_schema" {
				return fault("codex_schema_unsupported", 400)
			}
			if detail["status"] == json.Number("400") && body["type"] == "invalid_request_error" {
				return fault("codex_request_invalid", 400)
			}
		}
	}
	if code, ok := codexRemoteCodes[tag]; ok {
		return fault(code.Code, code.Status)
	}
	return fault("codex_model_failed")
}

func codexConfig(opts ExecOptions, provider, work string, features []string) []byte {
	lines := []string{"model = " + encodeJSON(opts.Model), "model_provider = " + encodeJSON(provider)}
	if value := opts.Defaults.ReasoningEffort; value != "" {
		lines = append(lines, "model_reasoning_effort = "+encodeJSON(value))
	}
	if value := opts.Defaults.ServiceTier; value != "" {
		lines = append(lines, "service_tier = "+encodeJSON(value))
	}
	lines = append(lines, "default_permissions = "+encodeJSON(opts.PermissionProfile), "web_search = \"disabled\"", "project_doc_max_bytes = 0", "[features]")
	for _, name := range features {
		lines = append(lines, name+" = false")
	}
	permissions := "[permissions." + opts.PermissionProfile
	lines = append(lines, "[memories]", "extract_model = "+encodeJSON(opts.Model), "consolidation_model = "+encodeJSON(opts.Model),
		"[skills]", "include_instructions = false", "[skills.bundled]", "enabled = false",
		"[analytics]", "enabled = false", "[feedback]", "enabled = false",
		permissions+".filesystem]", "\"/\" = \"deny\"", "\":minimal\" = \"read\"", encodeJSON(work)+" = \"read\"",
		permissions+".network]", "enabled = false", "")
	return []byte(strings.Join(lines, "\n"))
}

func ExecuteCodexOrTraeX(ctx context.Context, opts ExecOptions, req *ParsedRequest) (out string, err error) {
	if opts.BridgeKind == "traex" {
		return executeTraeCompletion(ctx, opts, req)
	}
	return executeCodexWithPool(ctx, opts, req, defaultCodexPool)
}

func executeCodexWithPool(ctx context.Context, opts ExecOptions, req *ParsedRequest, pool *codexWorkerPool) (out string, err error) {
	if opts.BridgeKind == "" {
		opts.BridgeKind = "codex"
	}
	if opts.BridgeKind != "codex" && opts.BridgeKind != "traex" {
		return "", fault("unsupported_generation_bridge", 400)
	}
	opts, reqClock, err := prepareExecution(ctx, opts, req, "codex")
	if err != nil {
		return "", err
	}
	provider, config := "openai", "config.toml"
	if opts.BridgeKind == "traex" {
		provider, config = "trae", "traecli.toml"
	}
	if opts.Defaults.Provider != "" && opts.Defaults.Provider != provider {
		return "", fault("bridge_profile_mismatch", 409)
	}
	key, e := featureIdentity(opts)
	if e != nil {
		return "", fault("codex_process_unavailable", 503)
	}
	supported, e := getFeatures(ctx, opts, key, reqClock)
	if e != nil {
		return "", e
	}
	authBytes, authSHA256, e := readCodexAuth(opts)
	if e != nil {
		return "", fault("codex_authentication_required", 409)
	}
	envSHA256 := codexEnvDigest(opts)
	scope := codexPoolScope{
		bridgeKind:    opts.BridgeKind,
		authHome:      opts.AuthHome,
		workspaceRoot: opts.WorkspaceRoot,
	}
	excluded := map[string]bool{}
	for attempt := 0; attempt < 3; attempt++ {
		if err := preflightFailure(ctx, reqClock, "codex"); err != nil {
			return "", err
		}
		features := selectedFeatures(key, supported, excluded)
		poolKey := buildCodexPoolKey(opts, key, authSHA256, provider, features, envSHA256)
		worker, gen, ok := pool.acquire(scope, poolKey)
		if !ok {
			return "", codexPoolClosing(ctx, reqClock)
		}
		if worker != nil {
			var turnSent bool
			out, turnSent, err = worker.runTurn(ctx, opts, req, provider, reqClock)
			if err == nil {
				worker.uses++
				pool.release(worker)
				return out, nil
			}
			if !turnSent && ctx.Err() == nil && isCodexTransportClosed(err) {
				var cleanupErr error
				if !pool.destroyActive(worker, &cleanupErr) {
					return "", cleanupErr
				}
				// Reused idle process died before turn/start; transparently retry once with a fresh worker.
			} else {
				if !pool.destroyActive(worker, &err) {
					out = ""
				}
				return "", err
			}
		}
		if err := preflightFailure(ctx, reqClock, "codex"); err != nil {
			return "", err
		}
		gen, ok = pool.beginSpawn()
		if !ok {
			return "", codexPoolClosing(ctx, reqClock)
		}
		var unsupported string
		worker, unsupported, err = spawnCodexWorker(ctx, reqClock, opts, poolKey, scope, gen, provider, config, features, authBytes)
		if unsupported != "" {
			pool.finishActive()
			excluded[unsupported] = true
			excludeFeature(key, unsupported)
			continue
		}
		if err != nil {
			pool.finishActive()
			return "", err
		}
		out, _, err = worker.runTurn(ctx, opts, req, provider, reqClock)
		if err != nil {
			if !pool.destroyActive(worker, &err) {
				out = ""
			}
			return "", err
		}
		worker.uses++
		pool.release(worker)
		return out, nil
	}
	return "", err
}

func codexPoolClosing(ctx context.Context, clock *ActivityClock) error {
	if err := preflightFailure(ctx, clock, "codex"); err != nil {
		return err
	}
	return NewBridgeError("codex_cancelled", 499, DispatchPhasePreDispatch, ErrPoolClosing)
}

func isCodexTransportClosed(err error) bool {
	var failure *BridgeError
	return errors.As(err, &failure) && failure.Code == "codex_transport_closed"
}

func stageCodexAuth(opts ExecOptions, w workspace, authBytes []byte) error {
	if opts.BridgeKind == "traex" {
		target := filepath.Join(w.private, "cli")
		if err := os.Mkdir(target, 0o700); err != nil {
			return err
		}
		return os.Symlink(filepath.Join(opts.AuthHome, "cli", "auth.json"), filepath.Join(target, "auth.json"))
	}
	return writePrivate(filepath.Join(w.private, "auth.json"), authBytes, 0o600)
}

func spawnCodexWorker(ctx context.Context, clock *ActivityClock, opts ExecOptions, poolKey codexPoolKey, scope codexPoolScope, poolGen uint64, provider, config string, features []string, authBytes []byte) (worker *codexWorker, unsupported string, err error) {
	w, e := createWorkspace(opts, "codex")
	if e != nil {
		return nil, "", fault("codex_process_unavailable", 503)
	}
	remove := true
	defer func() {
		if remove {
			_ = os.RemoveAll(w.root)
		}
	}()
	if e := stageCodexAuth(opts, w, authBytes); e != nil {
		return nil, "", fault("codex_authentication_required", 409)
	}
	if e := writePrivate(filepath.Join(w.private, config), codexConfig(opts, provider, w.task, features), 0o600); e != nil {
		return nil, "", fault("codex_process_unavailable", 503)
	}
	t, e := startTransport(ctx, clock, false, opts, w, "codex", []string{"app-server", "--strict-config", "--stdio"}, codexEnvironment(w, opts), 8<<20, 64<<20)
	if e != nil {
		return nil, "", e
	}
	r := rpc{transport: t}
	initialized := false
	defer func() {
		if worker != nil {
			return
		}
		clean := r.cleanup(&err)
		remove = clean
		var failure *BridgeError
		if clean && !initialized && r.process.waitErr != nil && errors.As(err, &failure) && failure.Code == "codex_transport_closed" {
			unsupported = unknownStartupFeature(r.process.diagnostics(), features)
		}
	}()
	_, err = r.call(ctx, clock, "initialize", map[string]any{
		"clientInfo":   map[string]any{"name": opts.ClientName, "version": "1"},
		"capabilities": map[string]any{"experimentalApi": true},
	})
	if err != nil {
		return nil, "", err
	}
	initialized = true
	if err = r.notify(ctx, clock, "initialized", map[string]any{}); err != nil {
		return nil, "", err
	}
	remove = false
	worker = &codexWorker{
		key:     poolKey,
		scope:   scope,
		poolGen: poolGen,
		w:       w,
		rpc:     r,
	}
	return worker, "", nil
}

type codexTurn struct {
	thread, id, announced, final string
	hasFinal                     bool
	compacted                    bool
	anonymousCompactionStarted   bool
	seenItems                    map[codexProgressKey]struct{}
}

func (t codexTurn) active() string {
	if t.id != "" {
		return t.id
	}
	return t.announced
}

func (t *codexTurn) consume(row map[string]any, id int, opts ExecOptions) (bool, bool, error) {
	identity := fault("codex_event_identity_invalid")
	method := text(row["method"])
	params := object(row["params"])
	matchesTurn := func() bool {
		active := t.active()
		return active != "" && params["threadId"] == t.thread && params["turnId"] == active
	}
	if value, ok := row["id"]; ok {
		switch method {
		case "item/commandExecution/requestApproval", "item/fileChange/requestApproval",
			"item/tool/requestUserInput", "item/permissions/requestApproval", "item/tool/call":
			if !matchesTurn() {
				return false, false, identity
			}
			return false, false, traceRejectedCodexItem(method, nil, fault("codex_unexpected_tool_execution"), opts)
		case "mcpServer/elicitation/request":
			turn := params["turnId"]
			if params["threadId"] != t.thread || turn != nil && !matchesTurn() {
				return false, false, identity
			}
			return false, false, traceRejectedCodexItem(method, nil, fault("codex_unexpected_tool_execution"), opts)
		case "applyPatchApproval", "execCommandApproval":
			if params["conversationId"] != t.thread {
				return false, false, identity
			}
			return false, false, traceRejectedCodexItem(method, nil, fault("codex_unexpected_tool_execution"), opts)
		}
		if strings.HasPrefix(method, "item/") {
			if !matchesTurn() {
				return false, false, identity
			}
			return false, false, traceRejectedCodexItem(method, nil, fault("codex_event_unrecognized"), opts)
		}
		if truth(row["method"]) || !sameRPCID(value, id) || truth(row["error"]) || t.id != "" {
			return false, false, fault("codex_tool_or_rpc_rejected")
		}
		t.id = text(object(object(row["result"])["turn"])["id"])
		if t.id == "" || t.announced != "" && t.id != t.announced {
			return false, false, identity
		}
		return false, true, nil
	}
	switch {
	case method == "error":
		remote := remoteError(params["error"])
		retry, _ := params["willRetry"].(bool)
		active := t.active()
		if retry {
			if active == "" || params["threadId"] != t.thread || params["turnId"] != active {
				return false, false, identity
			}
		} else {
			if thread, present := params["threadId"]; present && thread != t.thread {
				return false, false, identity
			}
			if turn, present := params["turnId"]; present && active != "" && turn != active {
				return false, false, identity
			}
		}
		if opts.OnTrace != nil {
			opts.OnTrace(TraceEvent{RequestID: opts.RequestID, BridgeKind: opts.BridgeKind, Event: "codex_turn_error", Code: remote.Code, WillRetry: retry})
		}
		if retry {
			t.final, t.hasFinal = "", false
			return false, false, nil
		}
		return false, false, remote
	case method == "turn/started":
		announced := text(object(params["turn"])["id"])
		if announced == "" || params["threadId"] != t.thread || t.active() != "" && t.active() != announced {
			return false, false, identity
		}
		first := t.announced == ""
		t.announced = announced
		return false, first, nil
	case method == "thread/compacted":
		// Both hosts can emit this legacy notification alongside the item lifecycle.
		if !matchesTurn() {
			return false, false, identity
		}
		traceCompaction(opts, method)
		first := !t.compacted
		t.compacted = true
		return false, first, nil
	case method == "thread/tokenUsage/updated":
		// A pooled worker may still emit telemetry for a previous thread.
		if opts.OnTrace != nil && matchesTurn() {
			usage := object(params["tokenUsage"])
			opts.OnTrace(TraceEvent{RequestID: opts.RequestID, BridgeKind: opts.BridgeKind, Event: "codex_token_usage",
				LastInputTokens:    traceTokenCount(object(usage["last"])["inputTokens"]),
				ModelContextWindow: traceTokenCount(usage["modelContextWindow"]), AutoCompactTokenLimit: traceTokenCount(usage["autoCompactTokenLimit"])})
		}
	case method == "command/exec/outputDelta":
		return false, false, traceRejectedCodexItem(method, nil, fault("codex_unexpected_tool_execution"), opts)
	case strings.HasPrefix(method, "item/"):
		if !matchesTurn() {
			return false, false, identity
		}
		item := object(params["item"])
		if failure := t.item(method, item); failure != nil {
			return false, false, traceRejectedCodexItem(method, item, failure, opts)
		}
		key := codexProgressKey{method: method, kind: text(item["type"]), id: text(item["id"])}
		progressed := t.itemProgress(key, item, params)
		if key.kind == "contextCompaction" && (key.id == "" || progressed) && (method == "item/started" || method == "item/completed") {
			traceCompaction(opts, method)
		}
		return false, progressed, nil
	case method == "turn/completed":
		turn := object(params["turn"])
		if params["threadId"] != t.thread || t.id == "" || turn["id"] != t.id {
			return false, false, identity
		}
		if turn["status"] == "interrupted" {
			return false, false, NewBridgeError("codex_cancelled", 499, DispatchPhaseTerminal, ErrRemoteInterrupted)
		}
		if turn["error"] != nil {
			return false, false, remoteError(turn["error"])
		}
		switch turn["status"] {
		case "completed":
			return true, true, nil
		case "failed":
			return false, false, fault("codex_model_failed")
		default:
			return false, false, fault("codex_event_unrecognized")
		}
	}
	return false, false, nil
}

type codexProgressKey struct {
	method, kind, id, detail string
}

func codexFinalItem(method string, item map[string]any) bool {
	return method == "item/completed" && item["type"] == "agentMessage" && item["phase"] != "commentary"
}

func (t *codexTurn) creditOnce(key codexProgressKey) bool {
	if _, seen := t.seenItems[key]; seen {
		return false
	}
	if t.seenItems == nil {
		t.seenItems = make(map[codexProgressKey]struct{})
	}
	t.seenItems[key] = struct{}{}
	return true
}

func (t *codexTurn) itemProgress(key codexProgressKey, item, params map[string]any) bool {
	switch key.method {
	case "item/agentMessage/delta", "item/reasoning/summaryTextDelta", "item/reasoning/textDelta":
		return text(params["delta"]) != "" || text(params["text"]) != ""
	case "item/reasoning/summaryPartAdded":
		key.id = text(params["itemId"])
		key.detail = traceTokenCount(params["summaryIndex"])
		return t.creditOnce(key)
	}
	if codexFinalItem(key.method, item) {
		return true
	}
	if key.id != "" {
		return t.creditOnce(key)
	}
	switch key.kind {
	case "contextCompaction":
		if key.method == "item/started" {
			first := t.creditOnce(key)
			if first {
				t.anonymousCompactionStarted = true
			}
			return first
		}
		if t.anonymousCompactionStarted {
			return t.creditOnce(key)
		}
	case "userMessage":
		return t.creditOnce(key)
	case "reasoning":
		if key.method == "item/completed" && (text(item["text"]) != "" || truth(item["summary"]) || truth(item["content"])) {
			return t.creditOnce(key)
		}
	}
	return false
}

func traceCompaction(opts ExecOptions, method string) {
	if opts.OnTrace != nil {
		opts.OnTrace(TraceEvent{RequestID: opts.RequestID, BridgeKind: opts.BridgeKind, Event: "codex_context_compaction", Method: method})
	}
}

func traceTokenCount(value any) string {
	n, ok := value.(json.Number)
	count, err := n.Int64()
	if !ok || err != nil || count < 0 {
		return "unknown"
	}
	return n.String()
}

func traceRejectedCodexItem(method string, item map[string]any, failure *BridgeError, opts ExecOptions) *BridgeError {
	if opts.OnTrace != nil && (failure.Code == "codex_unexpected_tool_execution" || failure.Code == "codex_event_unrecognized") {
		opts.OnTrace(TraceEvent{
			RequestID: opts.RequestID, BridgeKind: opts.BridgeKind,
			Event: "codex_item_rejected", Code: failure.Code,
			Method: codexTraceItemMethod(method), ItemType: codexTraceItemType(text(item["type"])),
		})
	}
	return failure
}

// Only generated protocol names can reach traces. Unrecognized wire values may
// contain arbitrary text, even when they occupy the method or type fields.
func codexTraceItemMethod(method string) string {
	switch method {
	case "item/started", "item/completed", "item/plan/delta",
		"item/autoApprovalReview/started", "item/autoApprovalReview/completed",
		"item/commandExecution/outputDelta", "item/commandExecution/terminalInteraction",
		"item/fileChange/outputDelta", "item/fileChange/patchUpdated", "item/mcpToolCall/progress",
		"item/commandExecution/requestApproval", "item/fileChange/requestApproval",
		"item/tool/requestUserInput", "item/permissions/requestApproval", "item/tool/call",
		"mcpServer/elicitation/request", "applyPatchApproval", "execCommandApproval", "command/exec/outputDelta":
		return method
	default:
		return "unknown"
	}
}

func codexTraceItemType(kind string) string {
	switch kind {
	case "":
		return "none"
	case "agentMessage", "reasoning", "userMessage",
		"plan", "contextCompaction", "functionCallOutput", "taskNotification", "hookPrompt", "sessionPeerMessage",
		"commandExecution", "terminalInteraction", "fileChange", "mcpToolCall", "dynamicToolCall",
		"collabAgentToolCall", "subAgentActivity", "webSearch", "imageView", "imageGeneration",
		"enteredReviewMode", "exitedReviewMode", "worktreeSessionEntered", "worktreeSessionExited", "sleep":
		return kind
	default:
		return "unknown"
	}
}

func (t *codexTurn) item(method string, item map[string]any) *BridgeError {
	switch method {
	case "item/started", "item/completed":
		switch item["type"] {
		case "agentMessage":
			if method == "item/completed" && item["phase"] != "commentary" {
				if t.hasFinal {
					return fault("codex_multiple_final_answers")
				}
				var ok bool
				t.final, ok = item["text"].(string)
				if !ok {
					return fault("codex_schema_failed")
				}
				t.hasFinal = true
			}
		case "reasoning", "userMessage", "contextCompaction":
		case "commandExecution", "terminalInteraction", "fileChange", "mcpToolCall", "dynamicToolCall",
			"collabAgentToolCall", "subAgentActivity", "webSearch", "imageView", "imageGeneration", "sleep", "functionCallOutput":
			return fault("codex_unexpected_tool_execution")
		default:
			return fault("codex_event_unrecognized")
		}
	case "item/agentMessage/delta", "item/reasoning/summaryTextDelta",
		"item/reasoning/summaryPartAdded", "item/reasoning/textDelta":
	case "item/autoApprovalReview/started", "item/autoApprovalReview/completed",
		"item/commandExecution/outputDelta", "item/commandExecution/terminalInteraction",
		"item/fileChange/outputDelta", "item/fileChange/patchUpdated", "item/mcpToolCall/progress",
		"item/commandExecution/requestApproval", "item/fileChange/requestApproval",
		"item/tool/requestUserInput", "item/permissions/requestApproval", "item/tool/call":
		return fault("codex_unexpected_tool_execution")
	default:
		return fault("codex_event_unrecognized")
	}
	return nil
}
