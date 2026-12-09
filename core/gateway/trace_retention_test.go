package gateway

import (
	"encoding/json"
	"fmt"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/zwhu/memlane/core/gateway/tracepolicy"
)

func TestTraceRetentionJSONBudgets(t *testing.T) {
	for _, c := range []struct {
		tool, status, command string
		budget                int
	}{
		{"read", "success", "", 1024}, {"file_read", "success", "", 1024}, {"search", "unknown", "", 1024},
		{"view_image", "unknown", "", 1024}, {"Bash", "success", "/bin/cat 'file name'", 1024},
		{"Bash", "unknown", "cat a | cat", 2048}, {"run_command", "success", "go test ./...", 2048},
		{"read", "error", "", 8192}, {"shell", "failed", "grep foo bar", 8192},
	} {
		t.Run(c.tool+"/"+c.status+"/"+c.command, func(t *testing.T) {
			params := map[string]any{"command": c.command, "workdir": "/work", "path": "pkg/file.go"}
			overhead := tracepolicy.JSONSize(map[string]any{"method_return_value": ""})
			for _, delta := range []int{-1, 0, 1, 6000} {
				result := strings.Repeat("x", c.budget-overhead+delta)
				fields := map[string]any{"origin_function": c.tool, "status": c.status, "method_params": params,
					"method_return_value": result, "call_id": "id", "time": "2026-12-01T10:00:00Z",
					"trace_retention": map[string]any{"version": 999}}
				out := tracepolicy.Retain(fields)
				if !reflect.DeepEqual(out["method_params"], params) || out["call_id"] != "id" || out["time"] != fields["time"] {
					t.Fatal("retention changed request metadata")
				}
				got := tracepolicy.JSONSize(map[string]any{"method_return_value": out["method_return_value"]})
				if got > c.budget {
					t.Fatalf("size = %d, budget = %d", got, c.budget)
				}
				if delta <= 0 {
					if out["method_return_value"] != result || out["trace_retention"] != nil || got != c.budget+delta {
						t.Fatal("small complete result was changed")
					}
					continue
				}
				head, marker, _ := strings.Cut(out["method_return_value"].(string), "⟦omitted ")
				nText, tail, _ := strings.Cut(marker, " runes⟧")
				n, err := strconv.Atoi(nText)
				must(t, err)
				if len(head)+n+len(tail) != len(result) {
					t.Fatalf("omitted rune count = %d", n)
				}
				meta := out["trace_retention"].(map[string]any)
				if meta["original_bytes"] != c.budget+delta || meta["stored_bytes"] != got || meta["version"] != 1 {
					t.Fatalf("bad metadata: %v", meta)
				}
			}
		})
	}
}

func TestTraceRetentionStructureDiagnosticsAndMedia(t *testing.T) {
	complex := strings.Repeat("中🙂e\u0301\"\\<>&\u0000\n", 600)
	many := make([]any, 10000)
	for i := range many {
		many[i] = i
	}
	var deep any = "too-deep"
	for range 19 {
		deep = map[string]any{"nest": deep}
	}
	raw := map[string]any{
		"origin_function": "Bash", "status": "error", "error_message": "failure start " + complex + " real error tail",
		"method_return_value": map[string]any{"any": many, "stdout": complex, "stderr": "real stderr " + complex + " final diagnostic", "exit_code": json.Number("5")},
		"result":              fmt.Sprintf(`{"stdout":%q,"exitCode":5,"stderr":"late diagnostic"}`, strings.Repeat("escape\\\"", 2000)),
		"output":              []any{nil, false, json.Number("39"), deep, map[string]any{strings.Repeat("key", 3000): "giant", "_memlane_omitted": "original value"}},
		"tool_output":         complex,
	}
	out := tracepolicy.Retain(raw)
	returns := make(map[string]any)
	for _, key := range tracepolicy.ReturnKeys {
		if _, exists := out[key]; !exists {
			t.Fatalf("lost alias %s", key)
		}
		returns[key] = out[key]
	}
	encoded, err := json.Marshal(returns)
	must(t, err)
	if len(encoded) > 8192 || !utf8.Valid(encoded) || strings.Contains(string(encoded), "too-deep") {
		t.Fatalf("structured size = %d, valid UTF-8 = %t", len(encoded), utf8.Valid(encoded))
	}
	primary := returns["method_return_value"].(map[string]any)
	if primary["exit_code"] != json.Number("5") || !strings.Contains(primary["stderr"].(string), "final diagnostic") {
		t.Fatalf("lost diagnostic priority: %v", primary)
	}
	decoded := tracepolicy.DecodeContainer(returns["result"].(string)).(map[string]any)
	if decoded["exitCode"] != json.Number("5") || decoded["stderr"] != "late diagnostic" {
		t.Fatalf("lost JSON string diagnostics: %+v", decoded)
	}
	errObj := map[string]any{"error_message": out["error_message"]}
	if tracepolicy.JSONSize(errObj) > 1024 || !strings.Contains(out["error_message"].(string), "real error tail") || !strings.Contains(out["error_message"].(string), "failure start") {
		t.Fatal("error message budget or real tail was lost")
	}

	manyObjects := map[string]any{"_memlane_omitted": "user", "_memlane_omitted_": "user two"}
	for i := range 100 {
		manyObjects[fmt.Sprintf("f%02d", i)] = true
	}
	for _, sample := range []struct {
		value        any
		want, absent string
	}{
		{[]any{map[string]any{"type": "input_image", "image_url": "data:application/octet-stream;base64,AAAABBBB"}}, "chars=8", "AAAABBBB"},
		{map[string]any{"type": "image", "source": map[string]any{"type": "base64", "data": "CCC333=="}}, "chars=8", "CCC333"},
		{"left DATA:;BASE64,AAAA middle data:image/png;charset=utf-8;base64,BBBB== right", "⟦media omitted; chars=4⟧ middle ⟦media omitted; chars=6⟧", "BBBB"},
		{`[{"type":"input_image","image_url":"data:;base64,ZZZZ"}]`, "chars=4", "ZZZZ"},
		{manyObjects, "omitted members", "f99"},
	} {
		fit := tracepolicy.Retain(map[string]any{"origin_function": "view_image", "method_return_value": sample.value})
		bytes, err := json.Marshal(fit["method_return_value"])
		must(t, err)
		if !strings.Contains(string(bytes), sample.want) || strings.Contains(string(bytes), sample.absent) {
			t.Fatalf("wrong sanitized result: %s", bytes)
		}
	}
	hash := strings.Repeat("a", 350)
	exact := map[string]any{"method_return_value": []any{nil, true, json.Number("12.00"), hash, " [ 1, 2 ] ", "{bad json}"}}
	if got := tracepolicy.Retain(exact); !reflect.DeepEqual(got, exact) {
		t.Fatal("small scalars, untouched JSON strings or ordinary hashes changed")
	}
}

func TestTraceRetentionStructuredDiagnosticsDoNotDecideStatus(t *testing.T) {
	fields := map[string]any{"status": "error", "method_return_value": `{"stderr":"human stderr tail","stdout":"FAIL from stdout"}`}
	errorTrace := tracepolicy.Retain(fields)
	if errorTrace["error_message"] != "human stderr tail" {
		t.Fatal("structured stderr did not supply a display summary")
	}
	fields["status"] = "unknown"
	if got := tracepolicy.Retain(fields); got["error_message"] != nil || got["status"] != "unknown" {
		t.Fatal("display parser treated stdout or stderr as a status signal")
	}
	fields["status"] = "error"
	fields["method_return_value"] = `{"stdout":"FAIL","exit_code":2}`
	if got := tracepolicy.Retain(fields); got["error_message"] != nil {
		t.Fatal("stdout supplied a fabricated host error")
	}
}

func TestTraceOutcomeLegacyShellParameterEnvelopes(t *testing.T) {
	s, store, _ := testServer(t, nil)
	manage(t, s, "PUT", "/api/projects/p/acl/agent", `{"access":"maintain"}`, 200)
	for _, wrap := range []string{"arguments", "top-level", "method_params", "params", "input"} {
		t.Run(wrap, func(t *testing.T) {
			withCommand := func(command string, result any) map[string]any {
				f := map[string]any{"tool_name": "Bash", "status": "success", "result": result}
				switch wrap {
				case "top-level":
					f["command"] = command
				case "input":
					f[wrap] = command
				default:
					f[wrap] = map[string]any{"command": command}
				}
				return f
			}
			ingest := func(id string, fields map[string]any) map[string]any {
				t.Helper()
				body, err := json.Marshal(map[string]any{"project_id": "p", "session_id": wrap, "message_id": id, "kind": "capture_trace", "mode": "manual", "content": fields})
				must(t, err)
				receipt := agentRequest(t, s, "/ingest", string(body), 202)
				item, err := store.GetInboxItem(t.Context(), receipt["inbox_id"].(string))
				must(t, err)
				var stored inboxPayload
				must(t, json.Unmarshal([]byte(item.PayloadJSON), &stored))
				return tracepolicy.DecodeContainer(string(stored.Content)).(map[string]any)
			}
			rg := ingest("rg", withCommand(`rg '\.go$' README.md`, map[string]any{"exit_code": json.Number("1")}))
			if rg["status"] != "success" || rg["exit_code"] != json.Number("1") {
				t.Fatalf("direct rg no-match was normalized to %v", rg)
			}
			cat := ingest("cat", withCommand("cat README.md", strings.Repeat("a", 4000)))
			size := tracepolicy.JSONSize(map[string]any{"result": cat["result"]})
			if size != 1024 {
				t.Fatalf("direct cat kept %d bytes", size)
			}
		})
	}
}

func TestTraceRetentionAdjacentDataURIs(t *testing.T) {
	const want = "⟦media omitted; chars=4⟧⟦media omitted; chars=4⟧"
	for _, result := range []string{"data:;base64,AAAAdata:;base64,BBBB", "data:image/png;base64,AAAAdata:image/jpeg;charset=utf-8;base64,BBBB"} {
		out := tracepolicy.Retain(map[string]any{"origin_function": "view_image", "result": result})
		if out["result"] != want {
			t.Fatalf("adjacent payloads not fully omitted: %v", out["result"])
		}
	}
}

func TestTraceRetentionBase64PaddingPreservesFollowingText(t *testing.T) {
	for _, tc := range []struct{ input, want string }{
		{"data:;base64,QQ==note data:;base64,Qg==", "⟦media omitted; chars=4⟧note ⟦media omitted; chars=4⟧"},
		{"data:;base64,QQ==notedata:;base64,Qg==", "⟦media omitted; chars=4⟧note⟦media omitted; chars=4⟧"},
		{"data:;base64,QUI=tail", "⟦media omitted; chars=4⟧tail"},
		{"data:;base64,QQ%3D%3dnote data:;base64,Qg==", "⟦media omitted; chars=8⟧note ⟦media omitted; chars=4⟧"},
		{"data:;base64,QQ=%3Dtail", "⟦media omitted; chars=6⟧tail"},
	} {
		out := tracepolicy.Retain(map[string]any{"origin_function": "view_image", "result": tc.input})
		if out["result"] != tc.want {
			t.Errorf("retaining %q yielded %q, want %q", tc.input, out["result"], tc.want)
		}
	}
}

func TestTraceRetentionOversizedNumberIsDistinctFromNull(t *testing.T) {
	fields := map[string]any{"origin_function": "read", "result": json.Number("0." + strings.Repeat("1", 1200))}
	out := tracepolicy.Retain(fields)
	result, ok := out["result"].(string)
	size := tracepolicy.JSONSize(map[string]any{"result": out["result"]})
	meta, hasMeta := out["trace_retention"].(map[string]any)
	if !ok || !strings.Contains(result, "⟦omitted ") || size > 1024 || !hasMeta || meta["stored_bytes"] != size {
		t.Fatalf("oversized number disguised as a return value: %v size=%d", out, size)
	}
	fields["output"] = nil
	out = tracepolicy.Retain(fields)
	if result, exists := out["output"]; !exists || result != nil {
		t.Fatalf("null alias was changed while another return exceeded budget: %v", out)
	}
	delete(fields, "output")
	fields["result"] = nil
	out = tracepolicy.Retain(fields)
	if result, exists := out["result"]; !exists || result != nil || out["trace_retention"] != nil {
		t.Fatalf("original null did not survive: %v", out)
	}
}

func TestTraceRetentionStructuredStringsKeepExactNumberAndOmissionMarker(t *testing.T) {
	const precise = "9007199254740993"
	original := fmt.Sprintf(`{"exitCode":%s,"stderr":%q}`, precise, strings.Repeat("x", 10000))
	out := tracepolicy.Retain(map[string]any{"origin_function": "Bash", "status": "error", "error_message": original, "result": original})
	meta := out["trace_retention"].(map[string]any)
	if !reflect.DeepEqual(meta["fields"], []string{"result", "error_message"}) {
		t.Fatalf("expected both structured strings to be cropped, metadata: %v", meta)
	}
	for _, key := range []string{"result", "error_message"} {
		result := tracepolicy.DecodeContainer(out[key].(string)).(map[string]any)
		if result["exitCode"] != json.Number(precise) || result["_memlane_omitted"] != tracepolicy.OmittedMarker {
			t.Fatalf("structured %s lost its exact number or omission marker", key)
		}
	}
}

func TestTraceRetentionEscapedSizeMatchesWire(t *testing.T) {
	operatorOutput := "中🙂<>&\"\\\u2028\u2029\x00\n\t\xff"
	value := map[string]any{
		operatorOutput: []any{operatorOutput, false, nil, json.Number("9007199254740993")},
	}
	raw, err := json.Marshal(value)
	must(t, err)
	wrapped, err := json.Marshal(string(raw))
	must(t, err)
	if got := tracepolicy.JSONSize(value); got != len(raw) {
		t.Fatalf("JSON size = %d, encoded = %d", got, len(raw))
	}
	if got := tracepolicy.EscapedJSONSize(value, 1) + 2; got != len(wrapped) {
		t.Fatalf("embedded JSON size = %d, encoded = %d", got, len(wrapped))
	}
}

func TestTraceRetentionStripsFileWriteBodiesAndKeepsPaths(t *testing.T) {
	t.Run("write_file and edit_file keep path metadata and omit content body", func(t *testing.T) {
		writeFields := map[string]any{
			"origin_function": "write_file",
			"status":          "success",
			"method_params": map[string]any{
				"Path":      "/repo/app/foo.go",
				"Content":   "package app\nfunc hello() {}\n",
				"Overwrite": true,
			},
		}
		out := tracepolicy.Retain(writeFields)
		params := out["method_params"].(map[string]any)
		if params["Path"] != "/repo/app/foo.go" || params["Overwrite"] != true {
			t.Fatalf("write_file metadata lost: %+v", params)
		}
		if got, _ := params["Content"].(string); !strings.HasPrefix(got, "⟦file content omitted; chars=") {
			t.Fatalf("write_file Content not omitted: %q", got)
		}
		if orig := writeFields["method_params"].(map[string]any)["Content"]; orig != "package app\nfunc hello() {}\n" {
			t.Fatalf("caller map mutated: %v", orig)
		}

		editFields := map[string]any{
			"origin_function": "edit_file",
			"status":          "success",
			"method_params": map[string]any{
				"Path":        "/repo/app/foo.go",
				"Target":      "old line",
				"Replacement": "new line",
			},
		}
		editOut := tracepolicy.Retain(editFields)
		editParams := editOut["method_params"].(map[string]any)
		if editParams["Path"] != "/repo/app/foo.go" ||
			editParams["Target"] != "⟦file content omitted; chars=8⟧" ||
			editParams["Replacement"] != "⟦file content omitted; chars=8⟧" {
			t.Fatalf("edit_file params = %+v", editParams)
		}
	})

	t.Run("apply_patch extracts file paths and omits patch body", func(t *testing.T) {
		patch := "*** Begin Patch\n*** Update File: core/a.go\n@@\n-old\n+new\n*** Add File: core/b.go\n+hello\n*** End Patch"
		out := tracepolicy.Retain(map[string]any{
			"origin_function": "apply_patch",
			"status":          "success",
			"method_params":   map[string]any{"input": patch},
		})
		params := out["method_params"].(map[string]any)
		gotPaths, _ := params["paths"].([]any)
		if len(gotPaths) != 2 || gotPaths[0] != "core/a.go" || gotPaths[1] != "core/b.go" {
			t.Fatalf("apply_patch extracted paths = %#v", gotPaths)
		}
		if got, _ := params["input"].(string); !strings.HasPrefix(got, "⟦file content omitted; chars=") {
			t.Fatalf("apply_patch input not omitted: %q", got)
		}
	})

	t.Run("git commit preserves full commit message parameter", func(t *testing.T) {
		cmd := `git commit -m "feat(trace): keep commit messages intact"`
		out := tracepolicy.Retain(map[string]any{
			"origin_function": "run_command",
			"status":          "success",
			"method_params":   map[string]any{"CommandLine": cmd},
		})
		if got := out["method_params"].(map[string]any)["CommandLine"]; got != cmd {
			t.Fatalf("git commit CommandLine altered: %v", got)
		}
	})
}

func BenchmarkTraceRetentionLargeResult(b *testing.B) {
	result := strings.Repeat("line of output < 42\n", 1<<16)
	fields := map[string]any{"origin_function": "Bash", "status": "error", "result": result}
	b.SetBytes(int64(len(result)))
	b.ReportAllocs()
	for b.Loop() {
		tracepolicy.Retain(fields)
	}
}
