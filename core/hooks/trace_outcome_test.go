package hooks

import (
	"context"
	"encoding/json"
	"net/http"
	"reflect"
	"strings"
	"testing"
)

func TestTraceOutcomeShellEvidence(t *testing.T) {
	for _, tc := range []struct {
		command string
		code    any
		want    string
	}{
		{"grep pattern file", json.Number("0"), "success"},
		{"grep pattern file", json.Number("1"), "success"},
		{"grep pattern file", json.Number("2"), "error"},
		{"/usr/bin/grep 'a | b' file", "1", "success"},
		{"rg 'literal $x' file", "+1", "success"},
		{"rg pattern file", "0", "success"},
		{`rg '\.go$' README.md`, "1", "success"},
		{"rg pattern file", "2", "error"},
		{"diff 'file one' 'file two'", "1", "success"},
		{"diff a b", "0", "success"},
		{"diff a b", "2", "error"},
		{"git diff --exit-code", "1", "error"},
		{"grep a b | cat", "1", "error"},
		{"rg a b && ls", "1", "error"},
		{"diff a b || true", "1", "error"},
		{"grep a b; ls", "1", "error"},
		{"grep a b >log", "1", "error"},
		{"grep a b &", "1", "error"},
		{"sh -c 'grep a b'", "1", "error"},
		{"$tool a b", "1", "error"},
		{"grep \"$(echo a)\" b", "1", "error"},
		{"grep 'a b", "1", "error"},
		{"./grep a b", "1", "error"},
		{"cat /tmp/f", json.Number("-2147483648"), "error"},
		{"cat /tmp/f", "2147483647", "error"},
		{"cat /tmp/f", json.Number("2147483648"), "unknown"},
		{"cat /tmp/f", "-2147483649", "unknown"},
		{"cat /tmp/f", json.Number("1.00000000000000000000001"), "unknown"},
		{"cat /tmp/f", "0.0", "unknown"},
		{"cat /tmp/f", true, "unknown"},
		{"cat /tmp/f", "1 with text", "unknown"},
	} {
		t.Run(tc.command+"/"+tc.want, func(t *testing.T) {
			response := object{"exitCode": tc.code}
			in := object{"tool_name": "Bash", "tool_input": object{"command": tc.command}, "tool_response": response}
			_, _, content, _ := captureWithOptions(HostCodex, in, PostToolUse, false)
			reject(t, content["status"] != tc.want || !reflect.DeepEqual(content["method_return_value"], response), "capture status %v, want %s", content["status"], tc.want)
			if _, exists := content["error_message"]; exists {
				t.Fatal("exit code alone created an error message")
			}
		})
	}
}

func TestTraceOutcomeHostControlAndStdout(t *testing.T) {
	for _, command := range []string{"cat a", "nl a", "sed -n '1p' a", "rg foo a", "go test ./..."} {
		for _, stdout := range []string{"FAIL\n--- FAIL: TestFoo", "Exit code: 1", `{"exit_code":2}`, "Chunk ID: 111\nProcess exited with code 2\nOutput:\nline"} {
			_, _, content, _ := captureWithOptions(HostCodex, object{
				"tool_name": "Bash", "tool_input": object{"command": command}, "tool_response": stdout,
			}, PostToolUse, false)
			reject(t, content["status"] != "unknown" || content["method_return_value"] != stdout || content["error_message"] != nil, "%s: %+v", command, content)
		}
	}
	for _, tc := range []struct {
		host, event, tool string
		fields, result    object
		want              string
	}{
		{HostCodex, PostToolUseFailure, "bash", nil, object{"exit_code": "0"}, "error"},
		{HostCodex, PostToolUse, "bash", object{"status": "failed"}, object{"exit_code": "0"}, "error"},
		{HostCodex, PostToolUse, "bash", object{"is_error": true, "exitCode": "0"}, nil, "error"},
		{HostCodex, PostToolUse, "bash", object{"status": "success", "exitCode": "2"}, nil, "error"},
		{HostCodex, PostToolUse, "bash", object{"exitCode": "0"}, object{"exit_code": "2"}, "unknown"},
		{HostAntigravity, PostToolUse, "run_command", nil, object{"exitCode": "2"}, "error"},
		{HostAntigravity, PostToolUse, "run_command", object{"error": object{"detail": "host failed"}}, object{"exitCode": "0"}, "error"},
		{HostAntigravity, PostToolUse, "run_command", object{"error": object{}}, object{"exitCode": "0"}, "success"},
		{HostTraeIDE, PostToolUse, "bash", nil, nil, "success"},
		{HostTraeX, PostToolUse, "terminal", object{"error": true}, nil, "error"},
		{HostPi, "capture", "bash", object{"isError": false}, nil, "success"},
		{HostPi, "capture", "bash", object{"isError": true}, nil, "error"},
		{HostPi, "capture", "search", nil, object{"error": "search match", "content": []any{object{"isError": true}}}, "success"},
		{HostPi, "capture", "mcp__other__search", nil, object{"isError": true}, "error"},
	} {
		o := ObserveTrace(tc.host, tc.event, tc.tool, tc.fields, tc.result)
		if got := TraceStatus(tc.host, tc.tool, nil, o, "success"); got != tc.want {
			t.Errorf("%s %s %+v: %s, want %s", tc.host, tc.tool, o, got, tc.want)
		}
	}
	reject(t, CanonicalHost(" trae-cli ") != HostTraeX, "trae-cli alias lost")
	for _, unsupported := range []string{"Claude", "Cursor", "OpenCode"} {
		if CanonicalHost(unsupported) != "" {
			t.Errorf("unexpected managed host %s", unsupported)
		}
	}
}

func TestTraceSelfCaptureNamespaces(t *testing.T) {
	for _, name := range []string{
		" MCP__MeMlAnE__remember ", "mcp__cognee__recall", "mcp__memlane-cognee__health",
		"mcp__memlane_cognee__remember_status", "mcp__memlane-memory__query_file_reads",
		"MEMLANE_recall", "cognee_search", "memlane.read_archive", "cognee:recall",
		"mcp_memlane_remember", "mcp_memlane_remember_status", "mcp_memlane_recall",
		"mcp_memlane_read_archive", "mcp_memlane_query_file_reads", "mcp_cognee_health",
	} {
		if !IsSelfCaptureTool(name) {
			t.Errorf("did not recognize %q", name)
		}
	}
	for _, name := range []string{
		"mcp__other__memlane_recall", "mcp__memlane_tools__recall", "mcp_memlane_tools_recall",
		"not_memlane_recall", "mcp__memlane__", "memlane_", "memlane.", "memlane:foo.bar",
		"mcp_cognee_", "recall",
	} {
		if IsSelfCaptureTool(name) {
			t.Errorf("swallowed third-party tool %q", name)
		}
	}
	called := false
	cfg := Config{GatewayURL: "http://127.0.0.1:1234", KeyToken: "fake", HTTPClient: localHandler(func(http.ResponseWriter, *http.Request) { called = true })}
	_, err := Handle(context.Background(), "trae-cli", PostToolUse, []byte(`{"tool_name":" MCP__memlane__remember "}`), cfg)
	reject(t, err != nil || called, "self Capture reached HTTP: called=%t err=%v", called, err)
}

func TestTraceOutcomePreservesEventTimeAndToolSpelling(t *testing.T) {
	in := object{"tool_name": "  BASH  ", "tool_use_id": "tool-1", "time": "2026-12-01T09:00:00+08:00", "tool_response": strings.Repeat("x", 6000)}
	_, id, fields, o := captureWithOptions(HostCodex, in, PostToolUse, false)
	reject(t,
		id != "tool:tool-1" || fields["origin_function"] != in["tool_name"] || fields["time"] != in["time"] ||
			o.CallID != "tool-1" || o.GeneratedTime || fields["method_return_value"] != in["tool_response"],
		"event projection changed host values: %+v", o)
}

func TestIsShellTraceToolRecognizesCommandExecution(t *testing.T) {
	for _, name := range []string{"bash", "shell", "exec_command", "ExecCommand", "execcommand", "run_command", "RunCommand", "runcommand", "terminal", "commandExecution", "commandexecution"} {
		if !IsShellTraceTool(name) {
			t.Errorf("IsShellTraceTool(%q) = false, want true", name)
		}
	}
	for _, name := range []string{"read_file", "exec", "grep", ""} {
		if IsShellTraceTool(name) {
			t.Errorf("IsShellTraceTool(%q) = true, want false", name)
		}
	}
}
