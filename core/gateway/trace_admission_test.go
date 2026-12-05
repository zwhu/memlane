package gateway

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/zwhu/memlane/core/domain"
	"github.com/zwhu/memlane/core/engine"
	"github.com/zwhu/memlane/core/gateway/mcp"
	"github.com/zwhu/memlane/core/hooks"
	"modernc.org/sqlite"
)

func TestPreIngestTraceLiteralArgv(t *testing.T) {
	argv, ok := literalTraceArgv(`'/usr/bin/grep' -e '\.go$' "" "a b" a\ b 'a'"b"`)
	if !ok || !slices.Equal(argv, []string{"/usr/bin/grep", "-e", `\.go$`, "", "a b", "a b", "ab"}) {
		t.Fatalf("literal argv = %q, %t", argv, ok)
	}
	for _, command := range []string{
		"cat a\nb", "cat 'a\nb'", "cat a\\\nb", `FOO=bar cat a`, `cat $(pwd)`, "cat `pwd`",
		`cat "$HOME"`, `cat a > b`, `cat a >> b`, `cat < a`, `cat a | tee b`, `cat a; go test`,
		`cat a && go test`, `cat a || go test`, `cat a &`, `(cat a)`, `{ cat a; }`, `cat 'a`,
		`sh -c 'cat a'`, `bash -c 'cat a'`, `zsh -c 'cat a'`, `env cat a`, `pwsh cat a`,
		`functions.exec "cat a"`, "./cat a", "/custom/bin/cat a", "tools/cat a",
	} {
		if argv, ok := literalTraceArgv(command); ok {
			t.Errorf("accepted %q as %q", command, argv)
		}
	}
}

func TestPreIngestTraceClosedCommandTables(t *testing.T) {
	for _, group := range []struct {
		drop     bool
		commands []string
	}{
		{true, []string{
			"cat -nbs -- a", "nl -b a foo", "nl -ba foo", "bat --plain -n foo",
			"head -n 20 foo", "tail -20 foo", "tail -n 0 foo", "sed -n p foo", "sed -n 3p foo",
			"sed -n 2,7p foo", "sed -n '3,$p' foo", "sed -n '$p' foo",
			"rg --files --hidden -g '*.go'", "rg -n -e 'foo$' .", "grep -rinFE -e '' dir",
			"find . other -iname '*.go' -maxdepth 4 -type f -print0", "find . -mindepth 1 -path '*/a' -print",
			"ls -laRh", "tree -L 2", "wc -l foo", "stat foo", "file -b foo", "pwd -P", "which -a go",
			"diff -uqr a b", "git -C /project status --short -- src", "git status -sb --porcelain",
			"git log --oneline -8 --stat HEAD -- src", "git log -n 10 -L 10,20",
			"git diff --cached --name-status --exit-code", "git show HEAD:README.md",
			"git rev-parse --short HEAD", "git ls-files src", "git blame -L 1,3 -- foo",
			"git branch", "git branch -vv", "git branch -a --list 'topic/*'",
			"git tag -l 'v*'", "git config --get user.name", "git config --list",
		}},
		{false, []string{
			"apply_patch a", "sed -i p a", "sed -n '1w out' a", "sed -n p -e p a", "sed -n 0p a",
			"cat --output b a", "bat cache", "bat -n cache", "bat --output-file o a", "head -n -2 a",
			"tail -f a", "head -n a", "tail -n 1.0 a", "find . -delete", "find . -exec cat {} +",
			"find . -ok cat a", "find . -fprint out", "find . -maxdepth no", "find . -type fd", "xargs cat",
			"rg --pre cat foo", "rg --replace x foo", "rg -r x foo", "rg -E UTF-8 foo",
			"grep -e", "rg -g", "tree -o out", "file -C", "stat -f path", "diff foo", "diff foo bar baz",
			"git -c color.ui=always status", "git --git-dir sample log", "git diff --output out",
			"git diff --ext-diff", "git show --textconv", "git branch -D foo", "git branch -m foo",
			"git branch foo", "git branch -v foo", "git branch --list -D foo", "git tag v1",
			"git tag -d v1", "git config user.name x", "git config --get", "git config --list extra",
			"false || builtin cd app; cat AGENTS.md", "false || MODE=test ! command builtin cd app; cat AGENTS.md",
			"false || eval 'cd app'; cat AGENTS.md", "false || source ./setup.sh; cat AGENTS.md",
			`cat "$TARGET"`, "cat a.go < input", "cat b.go > output",
			"git fetch", "git checkout HEAD", "gofmt -w a.go", "tee out",
		}},
	} {
		for _, command := range group.commands {
			argv, ok := literalTraceArgv(command)
			if got := ok && readOnlyTraceArgv(argv); got != group.drop {
				t.Errorf("%q drop = %t, want %t", command, got, group.drop)
			}
		}
	}
}

func TestPreIngestTraceToolIdentityAndOutcome(t *testing.T) {
	for _, tc := range []struct {
		name, host, body string
		drop             bool
	}{
		{"read", "codex", `{"origin_function":"Read","status":"success","method_params":{"path":"a","limit":2}}`, true},
		{"piRead", "pi", `{"origin_function":"read","method_params":{"path":"a","offset":1,"limit":2}}`, false},
		{"piBash", "pi", `{"origin_function":"bash","method_params":{"command":"cat a"}}`, false},
		{"claudeRead", "claude", `{"origin_function":"Read","method_params":{"file_path":"a"}}`, true},
		{"traeRead", "trae", `{"origin_function":"Read","method_params":{"path":"a"}}`, true},
		{"readError", "codex", `{"origin_function":"read_file","status":"error","params":{"path":"a"}}`, false},
		{"readErrorMessage", "codex", `{"origin_function":"read_file","status":"success","error_message":"permission denied","params":{"path":"a"}}`, false},
		{"image", "codex", `{"origin_function":"view_image","status":"unknown","params":{"path":"a.png"}}`, true},
		{"search", "traex", `{"tool_name":"grep","params":{"query":"abc","glob":"*.go","page":1}}`, true},
		{"mcpRead", "codex", `{"origin_function":"mcp__other__read"}`, false},
		{"otherSearch", "codex", `{"origin_function":"other.search"}`, false},
		{"unknownHost", "other", `{"origin_function":"Read"}`, false},
		{"hostConflict", "codex", `{"origin_function":"Read","host":"pi"}`, false},
		{"toolConflict", "codex", `{"origin_function":"Read","tool_name":"Edit"}`, false},
		{"toolMalformed", "codex", `{"origin_function":"Read","tool_name":[]}`, false},
		{"outputTarget", "codex", `{"origin_function":"view_image","method_params":{"path":"a","output_path":"b"}}`, false},
		{"editMode", "pi", `{"origin_function":"read","params":{"mode":"write"}}`, false},
		{"sideCommand", "pi", `{"origin_function":"read","params":{"command":"cat a"}}`, false},
		{"topLevelOutputTarget", "codex", `{"origin_function":"search","output_file":"out"}`, false},
		{"clock", "codex", `{"origin_function":" Functions.Clock__Sleep ","status":"success","method_params":{"duration_ms":10}}`, true},
		{"clockFailed", "codex", `{"origin_function":"clocksleep","status":"failed"}`, false},
		{"wait", "codex", `{"origin_function":"functions.collaboration.wait_agent","status":"unknown"}`, true},
		{"waitFailed", "codex", `{"origin_function":"wait_agent","result":{"isError":true}}`, false},
		{"unknownCollaboration", "codex", `{"origin_function":"collaborationwait_anything"}`, false},
		{"spawn", "codex", `{"origin_function":"collaboration.spawn_agent"}`, false},
		{"send", "codex", `{"origin_function":"collaboration.send_message"}`, false},
		{"followup", "codex", `{"origin_function":"collaboration.followup_task"}`, false},
		{"interrupt", "codex", `{"origin_function":"collaboration.interrupt_agent"}`, false},
		{"aliasesConflict", "codex", `{"origin_function":"Bash","command":"cat a","params":{"cmd":"go test"}}`, false},
		{"exitConflict", "codex", `{"origin_function":"Bash","command":"cat a","exit_code":0,"exitCode":1}`, false},
		{"resultAliasConflict", "codex", `{"origin_function":"Bash","command":"cat a","method_return_value":{"exitCode":0},"result":{"exit_code":1}}`, false},
		{"catFailed", "codex", `{"origin_function":"Bash","command":"cat missing.txt","exit_code":1}`, false},
		{"grepNoMatch", "codex", `{"origin_function":"Bash","command":"grep pattern file","exit_code":1}`, true},
		{"rgNoMatch", "codex", `{"origin_function":"Bash","command":"rg pattern file","exit_code":1}`, true},
		{"diffDifferent", "codex", `{"origin_function":"Bash","command":"diff a b","exit_code":1}`, true},
		{"rgError", "codex", `{"origin_function":"Bash","command":"rg pattern file","exit_code":2}`, false},
		{"gitDiffError", "codex", `{"origin_function":"Bash","command":"git diff --exit-code","exit_code":1}`, false},
		{"failureEvent", "codex", `{"origin_function":"Bash","command":"grep pattern file","exit_code":1,"event":"PostToolUseFailure"}`, false},
		{"stdout", "codex", `{"origin_function":"Bash","command":"cat a","stdout":"error, exit 1","status":"unknown"}`, true},
		{"powershell", "codex", `{"origin_function":"Bash","params":{"command":"cat a","shell":"pwsh"}}`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var fields map[string]any
			must(t, json.Unmarshal([]byte(tc.body), &fields))
			command, conflicting := normalizeTraceAdmission(captureRequest{}, fields, tc.host)
			for range 3 {
				if got := lowSignalAutoTrace(tc.host, fields, command, conflicting); got != tc.drop {
					t.Fatalf("drop = %t, want %t (fields=%v, command=%+v, conflicting exit=%t)", got, tc.drop, fields, command, conflicting)
				}
			}
		})
	}
	for _, command := range []string{"go test", "go build", "go run .", "sh scripts/devtool.sh check --changed", "make", "npm test", "./scripts/verify", "devtool lint"} {
		fields := map[string]any{"origin_function": "exec_command", "command": command, "result": "exit_code: 0 (stdout only)"}
		req := captureRequest{TraceObservation: &hooks.TraceObservation{Evidence: "hook_event"}}
		info, conflicting := normalizeTraceAdmission(req, fields, hooks.HostCodex)
		if fields["status"] != "unknown" || lowSignalAutoTrace(hooks.HostCodex, fields, info, conflicting) {
			t.Errorf("stdout-only execution %q was not preserved as unknown: %+v", command, fields)
		}
	}
}

func checkTraceSkip(t *testing.T, s *Server, body string, status traceGateStatus) {
	t.Helper()
	got := request(t, s, http.MethodPost, "/ingest", body, map[string]string{"X-Api-Key": testAgent}, http.StatusOK)
	want := fmt.Sprintf(`{"ok":true,"accepted":false,"status":%q}`, status)
	if got.Body.String() != want {
		t.Fatalf("neutral response = %s, want %s", got.Body, want)
	}
}

func TestPreIngestTraceAuthorizationAndOrdering(t *testing.T) {
	s, _, _ := testServer(t, nil)
	const plain = `{"project_id":"p","kind":"capture_trace","content":{"origin_function":"Read"}}`
	requireCode(t, request(t, s, "POST", "/ingest", plain, nil, 401), "unauthorized")
	manage(t, s, "PUT", "/api/projects/p/acl/agent", `{"access":"read"}`, 200)
	if got := agentRequest(t, s, "/ingest", plain, 403); got["error"] != "dataset_write_denied" {
		t.Fatal(got)
	}
	manage(t, s, "POST", "/api/projects", `{"id":"protected","name":"ml-user-profiles","dataset_name":"Profiles","dataset_id":"profiles"}`, 201)
	if got := agentRequest(t, s, "/ingest", strings.Replace(plain, `"p"`, `"protected"`, 1), 403); got["error"] != "project_protected" {
		t.Fatal(got)
	}
	manage(t, s, "PUT", "/api/projects/p/acl/agent", `{"access":"maintain","capture":false}`, 200)
	manage(t, s, "PUT", "/api/tool-graph/settings", `{"enabled":false}`, 200)
	if got := agentRequest(t, s, "/ingest", plain, 403); got["error"] != "capture_paused" || got["capture_scope"] != "agent" {
		t.Fatal(got)
	}
	if diag := s.getHookErrors("agent").capture; diag == nil || diag.ErrorType != "project_disabled" ||
		diag.Reason != "capture_paused" || diag.ProjectID != "p" {
		t.Fatalf("capture pause diagnostic = %+v", diag)
	}
	manage(t, s, "PUT", "/api/projects/p/acl/agent", `{"access":"maintain","capture":true}`, 200)
	const invalid = `{"project_id":"p","kind":"capture_trace","extract_mode":"tool_graph","content":[]}`
	if got := agentRequest(t, s, "/ingest", invalid, 400); got["error"] != "invalid_content" {
		t.Fatal(got)
	}
	const explicit = `{"project_id":"p","kind":"capture_trace","extract_mode":"tool_graph","content":{"origin_function":"Read"}}`
	if got := agentRequest(t, s, "/ingest", explicit, 501); got["error"] != "unsupported_capability" {
		t.Fatal(got)
	}
	if got := agentRequest(t, s, "/ingest", strings.Replace(explicit, "Read", "mcp__memlane__remember", 1), 200); got["status"] != "skipped_self_tool" {
		t.Fatal(got)
	}
}

func TestPreIngestTracePolicySnapshot(t *testing.T) {
	for _, denyAt := range []int{2, 3} {
		t.Run(fmt.Sprintf("deny_read_%d", denyAt), func(t *testing.T) {
			s, store, _ := testServer(t, nil)
			manage(t, s, "PUT", "/api/projects/p/acl/agent", `{"access":"maintain"}`, 200)
			enableToolEvidence(t, store)
			db := store.DB()
			db.SetMaxOpenConns(1)
			conn, err := db.Conn(t.Context())
			must(t, err)
			var reads int
			must(t, conn.Raw(func(raw any) error {
				return raw.(sqlite.AuthorizerRegisterer).RegisterAuthorizer(func(action sqlite.AuthorizerActionCode, table, column, _, view string) sqlite.AuthorizerReturnCode {
					if action == sqlite.AuthRead && table == "registry" && column == "tool_graph_json" && view == "defaults" {
						reads++
						if reads >= denyAt {
							return sqlite.AuthorizerDeny
						}
					}
					return sqlite.AuthorizerOK
				})
			}))
			must(t, conn.Close())
			const body = `{"project_id":"p","kind":"capture_trace","content":{"origin_function":"apply_patch"}}`
			if denyAt == 2 {
				agentRequest(t, s, "/ingest", body, 500)
				if countRows(t, store, "capture_messages") != 0 {
					t.Fatal("settings read failure persisted a capture")
				}
			} else if got := agentRequest(t, s, "/ingest", body, 202); got["delivery_purpose"] != "tool_evidence" {
				t.Fatal(got)
			}
			// The ACL loads defaults once. L1 loads the archive settings once.
			if reads != 2 {
				t.Fatalf("defaults read %d times, want 2", reads)
			}
		})
	}
}

func TestPreIngestTracePolicyOverridesAndReplay(t *testing.T) {
	s, store, _ := testServer(t, nil)
	manage(t, s, "PUT", "/api/projects/p/acl/agent", `{"access":"maintain","auto_process":true}`, 200)
	manage(t, s, "PUT", "/api/tool-graph/settings", `{"enabled":false}`, 200)
	const patch = `{"project_id":"p","session_id":"policy","message_id":"edit","kind":"capture_trace","content":{"origin_function":"apply_patch","status":"error"}}`
	checkTraceSkip(t, s, patch, traceSkipPolicy)
	manage(t, s, "PUT", "/api/projects/p/tool-graph/settings", `{"enabled":true}`, 200)
	got := agentRequest(t, s, "/ingest", patch, 202)
	if got["delivery_purpose"] != "tool_evidence" || got["deduplicated"] != false {
		t.Fatal(got)
	}
	ctx := t.Context()
	d, err := store.GetRegistryDefaults(ctx)
	must(t, err)
	p, err := store.GetProject(ctx, "p")
	must(t, err)
	acl, err := store.EvaluateProjectACL(ctx, "p", "agent")
	must(t, err)
	var version string
	must(t, store.DB().QueryRowContext(ctx, "SELECT delivery_policy_version FROM capture_messages WHERE capture_key=?", got["capture_key"]).Scan(&version))
	if want := tupleDigest("2", strconv.Itoa(acl.AutoCaptureVersion), strconv.Itoa(d.Revision), d.ToolGraphJSON, p.ToolGraphJSON); version != want {
		t.Fatalf("policy version = %s, want %s", version, want)
	}
	manage(t, s, "PUT", "/api/tool-graph/settings", `{"enabled":true}`, 200)
	manage(t, s, "PUT", "/api/projects/p/tool-graph/settings", `{"enabled":false}`, 200)
	checkTraceSkip(t, s, patch, traceSkipPolicy)
	manage(t, s, "PUT", "/api/projects/p/tool-graph/settings", `{"enabled":null}`, 200)
	if duplicate := agentRequest(t, s, "/ingest", patch, 200); duplicate["deduplicated"] != true || duplicate["archive_id"] != got["archive_id"] {
		t.Fatal(duplicate)
	}
	manage(t, s, "PUT", "/api/projects/p/acl/agent", `{"access":"maintain","auto_process":false}`, 200)
	checkTraceSkip(t, s, patch, traceSkipPolicy)

	for _, tc := range []struct{ enabled, purpose string }{
		{"true", "tool_evidence"}, {"false", "archive_only"},
	} {
		manage(t, s, "PUT", "/api/tool-graph/settings", `{"enabled":`+tc.enabled+`}`, 200)
		body := fmt.Sprintf(`{"project_id":"p","session_id":"policy","message_id":%q,"kind":"capture_trace","content":{"origin_function":"Read","method_params":{"path":"safe.go"}}}`, tc.enabled)
		headers := map[string]string{"X-Api-Key": testAgent, "X-Memlane-Capture-Mode": "MaNuAl"}
		manual := decodeRecMap(t, request(t, s, "POST", "/ingest", body, headers, 202))
		if manual["delivery_purpose"] != tc.purpose {
			t.Fatal(manual)
		}
		d, err := store.GetRegistryDefaults(ctx)
		must(t, err)
		p, err := store.GetProject(ctx, "p")
		must(t, err)
		acl, err := store.EvaluateProjectACL(ctx, "p", "agent")
		must(t, err)
		must(t, store.DB().QueryRowContext(ctx, "SELECT delivery_policy_version FROM capture_messages WHERE capture_key=?", manual["capture_key"]).Scan(&version))
		if want := tupleDigest("1", strconv.Itoa(acl.AutoCaptureVersion), strconv.Itoa(d.Revision), d.ToolGraphJSON, p.ToolGraphJSON); version != want {
			t.Fatalf("manual policy version = %s, want %s", version, want)
		}
	}
}

func traceAdmissionSnapshot(t *testing.T, store *domain.Store) map[string][]string {
	t.Helper()
	snapshot := make(map[string][]string)
	for _, table := range []string{"catalog", "conversation", "operations", "registry"} {
		rows, err := store.DB().QueryContext(t.Context(), "SELECT * FROM "+table+" ORDER BY rowid")
		must(t, err)
		t.Cleanup(func() { _ = rows.Close() })
		columns, err := rows.Columns()
		must(t, err)
		for rows.Next() {
			values, destinations := make([]any, len(columns)), make([]any, len(columns))
			for i := range values {
				destinations[i] = &values[i]
			}
			must(t, rows.Scan(destinations...))
			encoded, err := json.Marshal(values)
			must(t, err)
			snapshot[table] = append(snapshot[table], string(encoded))
		}
		must(t, rows.Err())
		must(t, rows.Close())
	}
	return snapshot
}

func TestPreIngestTraceSkipsHaveNoSideEffects(t *testing.T) {
	s, store, fake := testServer(t, nil)
	manage(t, s, "PUT", "/api/projects/p/acl/agent", `{"access":"maintain"}`, 200)
	const secret = "sk-proj-1234567890abcdefghijklmnopqrstuvwxyz"
	for _, tc := range []struct {
		enabled, tool, status string
		skip                  traceGateStatus
	}{
		{"false", "apply_patch", "error", traceSkipPolicy},
		{"true", "Read", "success", traceSkipLowSignal},
	} {
		manage(t, s, "PUT", "/api/tool-graph/settings", `{"enabled":`+tc.enabled+`}`, 200)
		before := traceAdmissionSnapshot(t, store)
		if len(before["conversation"]) != 0 {
			t.Fatal("expected a fresh conversation table")
		}
		// The worker has no consumer in this harness. An empty channel with
		// positive capacity records every would-be first wake without races.
		if len(s.inbox.wake) != 0 || cap(s.inbox.wake) == 0 || s.inbox.cfg.InboxWorkers == 0 {
			t.Fatal("test requires an idle wake channel with room for a notification")
		}
		body := fmt.Sprintf(`{"project_id":"p","session_id":%q,"parent_session_id":"parent","subagent_role":"worker",
			"kind":"capture_trace","content":{"origin_function":%q,"status":%q,"method_params":{"path":"safe.go"},"result":%q}}`,
			tc.enabled, tc.tool, tc.status, secret)
		checkTraceSkip(t, s, body, tc.skip)
		after := traceAdmissionSnapshot(t, store)
		for _, table := range []string{"catalog", "conversation", "operations", "registry"} {
			if !slices.Equal(before[table], after[table]) {
				t.Fatalf("%s changed in %s", table, tc.skip)
			}
		}
		filters, err := store.CountCaptureFilterEvents(t.Context(), "p")
		must(t, err)
		if filters != 0 || len(fake.ingest) != 0 || len(fake.extract) != 0 || len(s.inbox.wake) != 0 {
			t.Fatalf("skip %s created audit, engine work or an inbox wake", tc.skip)
		}
	}
	const positive = `{"project_id":"p","session_id":"saved","kind":"capture_trace","content":{"origin_function":"apply_patch"}}`
	agentRequest(t, s, "/ingest", positive, 202)
	if len(s.inbox.wake) == 0 {
		t.Fatal("accepted tool evidence did not wake the inbox")
	}
	for _, body := range []string{
		fmt.Sprintf(`{"kind":"capture_trace","content":{"origin_function":"apply_patch","result":%q}}`, secret),
		fmt.Sprintf(`{"kind":"capture_trace","mode":"manual","content":{"origin_function":"Read","result":%q}}`, secret),
		fmt.Sprintf(`{"kind":"capture_trace","trace_observation":{"evidence":"hook_event","failed":true,"error_message":%q},"content":{"origin_function":"Read"}}`, secret),
		`{"kind":"capture_trace","content":{"origin_function":"Read","status":"error","result":"{\"stderr\":\"\\u0073k-proj-1234567890abcdefghijklmnopqrstuvwxyz\"}"}}`,
	} {
		got := agentRequest(t, s, "/ingest", strings.Replace(body, "{", `{"project_id":"p","session_id":"blocked",`, 1), 200)
		if got["status"] != "filtered" || got["filter_rule"] != "api_token" {
			t.Fatal(got)
		}
	}
	filters, err := store.CountCaptureFilterEvents(t.Context(), "p")
	must(t, err)
	if filters != 4 || countRows(t, store, "capture_messages") != 1 {
		t.Fatalf("filters=%d, messages=%d", filters, countRows(t, store, "capture_messages"))
	}
}

func TestPreIngestTraceContinuousArchive(t *testing.T) {
	s, store, fake := testServer(t, nil)
	manage(t, s, "PUT", "/api/projects/p/acl/agent", `{"access":"maintain"}`, 200)
	enableToolEvidence(t, store)
	body := func(id, kind, content string) string {
		return fmt.Sprintf(`{"project_id":"p","session_id":"workflow","message_id":%q,"kind":%q,"content":%s}`, id, kind, content)
	}
	checkTraceSkip(t, s, body("read", "capture_trace", `{"origin_function":"Read","method_params":{"path":"main.go"}}`), traceSkipLowSignal)
	edit := agentRequest(t, s, "/ingest", body("edit", "capture_trace", `{"origin_function":"apply_patch","time":"2026-12-01T09:02:00Z"}`), 202)
	verify := agentRequest(t, s, "/ingest", body("verify", "capture_trace", `{"origin_function":"exec_command","command":"go test","stdout":"PASS","time":"2026-12-01T09:03:00Z"}`), 202)
	qa := agentRequest(t, s, "/ingest", body("answer", "capture_qa", `{"question":"Verify the change","answer":"Tests pass","prompt_time":"2026-12-01T09:01:00Z","time":"2026-12-01T09:04:00Z"}`), 202)
	for range 3 {
		worked, err := s.Inbox().ProcessOnce(t.Context())
		must(t, err)
		if !worked {
			t.Fatal("expected worker delivery")
		}
	}
	if len(fake.ingest) != 3 {
		t.Fatalf("engine deliveries = %d", len(fake.ingest))
	}
	const endpoint = "/api/raw-records/session-history?dataset_id=ds&session_id=workflow&limit=1"
	first := decodeResponse[archivedHistoryPage](t, manage(t, s, "GET", endpoint, "", 200))
	if first.ToolCalls != 2 || first.HistoryCursor == "" || len(first.Traces) != 1 {
		t.Fatal(first)
	}
	second := decodeResponse[archivedHistoryPage](t, manage(t, s, "GET", endpoint+"&trace_offset=1&history_cursor="+url.QueryEscape(first.HistoryCursor), "", 200))
	if second.ToolCalls != 2 || len(second.Traces) != 1 || first.Traces[0].ID != "edit" || second.Traces[0].ID != "verify" {
		t.Fatalf("trace pages = %+v, %+v", first, second)
	}
	entryIDs := make(map[string]string)
	for _, accepted := range []map[string]any{edit, verify, qa} {
		receipt, err := store.GetCaptureReceipt(t.Context(), accepted["capture_key"].(string))
		must(t, err)
		if receipt.EntryID == "" || receipt.Status != "saved" {
			t.Fatalf("accepted archive lacks saved entry identity: %+v", receipt)
		}
		entryIDs[accepted["archive_id"].(string)] = receipt.EntryID
	}
	agent, err := store.GetAgent(t.Context(), "agent")
	must(t, err)
	limit := 2
	args := mcp.ReadArchiveRequest{ProjectID: "p", SessionID: "workflow", IncludeTraces: "full", Limit: &limit}
	page, err := s.ReadArchive(t.Context(), agent, args)
	must(t, err)
	if len(page.Messages) != 2 || !page.HasNext || page.NextAfterArchiveID == "" {
		t.Fatalf("MCP first page = %+v", page)
	}
	args.AfterArchiveID = page.NextAfterArchiveID
	last, err := s.ReadArchive(t.Context(), agent, args)
	must(t, err)
	if len(last.Messages) != 1 || last.HasNext {
		t.Fatalf("MCP final page = %+v", last)
	}
	for _, archived := range append(page.Messages, last.Messages...) {
		if want := entryIDs[archived.ArchiveID]; want == "" || archived.EntryID != want {
			t.Fatalf("MCP archive entry identity = %+v, want %q", archived, want)
		}
		delete(entryIDs, archived.ArchiveID)
	}
	var userID string
	must(t, store.DB().QueryRowContext(t.Context(), "SELECT user_id FROM capture_messages WHERE capture_key=?", verify["capture_key"]).Scan(&userID))
	messageBase := "/api/raw-records/session-message?dataset_id=ds&session_id=workflow&agent_id=agent&user_id=" + url.QueryEscape(userID)
	for _, accepted := range []struct {
		row           map[string]any
		kind, content string
	}{
		{edit, string(engine.IngestKindCaptureTrace), "apply_patch"},
		{verify, string(engine.IngestKindCaptureTrace), "PASS"},
		{qa, string(engine.IngestKindCaptureQA), "Tests pass"},
	} {
		message := manage(t, s, "GET", messageBase+"&kind="+accepted.kind+"&archive_id="+url.QueryEscape(accepted.row["archive_id"].(string)), "", 200).Body.String()
		if !strings.Contains(message, accepted.content) {
			t.Fatalf("readback lost %s: %s", accepted.content, message)
		}
	}
	if rows := countRows(t, store, "capture_messages"); rows != 3 {
		t.Fatalf("archived %d messages, want 3", rows)
	}
}

func TestPreIngestTraceExplicitRememberAndArchiveOnlyQA(t *testing.T) {
	fake := &mcpFastPathEngine{fakeEngine: newFakeEngine()}
	s, store, handler, token := setupMCPGateway(t, true, fake)
	startMCPWorker(t, s)
	ctx := t.Context()
	off := false
	must(t, store.UpdateToolGraphSettings(ctx, "", &off, domain.NowUTCMicro()))
	maintain := domain.AccessMaintain
	must(t, store.SetACLOverride(ctx, domain.ACLOverride{
		TargetKind: "project", TargetID: "p", AgentID: "agent-a", Access: &maintain, AutoProcess: &off,
	}))
	args := map[string]any{
		"project_id": "p", "kind": "capture_trace", "idempotency_key": "explicit",
		"content": `{"origin_function":"Read","status":"success","method_params":{"path":"safe.go"},"result":"explicit tool result"}`,
	}
	saved, message := callMCPTool(t, handler, token, "remember", args)
	if message != "" || saved["saved"] != true || saved["task_id"] == "" {
		t.Fatalf("explicit MCP save with both policies off = %v, %s", saved, message)
	}
	agent, err := store.GetAgent(ctx, "agent-a")
	must(t, err)
	readback, err := s.ReadArchive(ctx, agent, mcp.ReadArchiveRequest{ProjectID: "p", SessionID: "explicit", IncludeTraces: "full"})
	must(t, err)
	if len(readback.Messages) != 1 || readback.Messages[0].Result != "explicit tool result" || readback.Messages[0].EntryID == "" {
		t.Fatalf("explicit MCP archive = %+v", readback)
	}
	replay, message := callMCPTool(t, handler, token, "remember", args)
	if message != "" || replay["deduplicated"] != true || replay["task_id"] != saved["task_id"] {
		t.Fatalf("explicit MCP replay = %v, %s", replay, message)
	}
	headers := map[string]string{"X-Api-Key": token}
	qa := decodeRecMap(t, request(t, s, "POST", "/ingest", `{"project_id":"p","session_id":"archive-qa","kind":"capture_qa",
		"content":{"question":"Keep this answer","answer":"Archived answer"}}`, headers, 202))
	if qa["delivery_purpose"] != "archive_only" {
		t.Fatal(qa)
	}
	_, err = store.PruneSucceededInboxPayloads(ctx, "2099-01-01T00:00:00.000000+00:00")
	must(t, err)
	readback, err = s.ReadArchive(ctx, agent, mcp.ReadArchiveRequest{ProjectID: "p", SessionID: "archive-qa"})
	must(t, err)
	if len(readback.Messages) != 1 || readback.Messages[0].Answer != "Archived answer" {
		t.Fatalf("archive-only answer after pruning = %+v", readback)
	}
}

func TestPreIngestTraceDeliveryPurpose(t *testing.T) {
	for _, tc := range []struct {
		kind                           engine.IngestKind
		manual, autoProcess, effective bool
		want                           string
	}{
		{engine.IngestKindCaptureQA, false, false, true, "archive_only"},
		{engine.IngestKindCaptureQA, false, true, false, "qa"},
		{engine.IngestKindCaptureQA, true, false, false, "qa"},
		{engine.IngestKindCaptureTrace, false, true, false, "archive_only"},
		{engine.IngestKindCaptureTrace, true, false, true, "tool_evidence"},
	} {
		if got := captureDeliveryPurpose(tc.kind, tc.manual, tc.autoProcess, tc.effective); got != tc.want {
			t.Errorf("%+v: got %q", tc, got)
		}
	}
}

func TestPreIngestTraceMergesHTTPExitEvidence(t *testing.T) {
	s, store, _ := testServer(t, nil)
	manage(t, s, "PUT", "/api/projects/p/acl/agent", `{"access":"maintain"}`, 200)
	enableToolEvidence(t, store)
	for _, tc := range []struct {
		name, command, primary, exit, status string
	}{
		{"failed-second", "cat missing", `{}`, "2", "error"},
		{"grep-second", "grep foo a.go", `{}`, "1", "skip"},
		{"conflicting", "cat a", `{"exit_code":0}`, "2", "unknown"},
		{"decimal", "cat a", `{}`, "2.0", "error"},
		{"exponent", "cat a", `{}`, "2e0", "error"},
		{"fraction", "cat a", `{}`, "2.5", "unknown"},
		{"out-of-range", "cat a", `{}`, "999999999999999", "unknown"},
		{"overflow", "cat a", `{}`, "1e309", "unknown"},
		{"string", "cat a", `{}`, `"err"`, "unknown"},
		{"malformed-blocks-grep-exception", "grep foo a.go", `{"exit_code":1}`, "true", "error"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := fmt.Sprintf(`{"project_id":"p","session_id":"exit-tests","message_id":%q,"kind":"capture_trace",
				"content":{"origin_function":"exec_command","method_params":{"command":%q},"method_return_value":%s,"result":{"exit_code":%s}}}`,
				tc.name, tc.command, tc.primary, tc.exit)
			if tc.status == "skip" {
				checkTraceSkip(t, s, body, traceSkipLowSignal)
				return
			}
			got := agentRequest(t, s, "/ingest", body, 202)
			var status string
			must(t, store.DB().QueryRowContext(t.Context(), `SELECT json_extract(payload_json,'$.content.status') FROM capture_messages WHERE id=?`, got["inbox_id"]).Scan(&status))
			if status != tc.status {
				t.Fatalf("status = %q, want %q", status, tc.status)
			}
		})
	}
}

func TestPreIngestTraceParsesHTTPObservationExit(t *testing.T) {
	s, store, _ := testServer(t, nil)
	manage(t, s, "PUT", "/api/projects/p/acl/agent", `{"access":"maintain"}`, 200)
	enableToolEvidence(t, store)
	for _, tc := range []struct{ observation, status string }{
		{`"exit_code":2.0`, "error"},
		{`"exitCode":"err"`, "unknown"},
		{`"exit_code":1,"exitCode":true`, "error"},
		{`"exit_code":1,"exit_evidence":{"result.exit_code":1.00000000000000000001}`, "error"},
	} {
		body := fmt.Sprintf(`{"project_id":"p","session_id":"observed-exits","kind":"capture_trace",
			"trace_observation":{"evidence":"hook_event",%s},
			"content":{"origin_function":"exec_command","command":"grep foo a"}}`, tc.observation)
		got := agentRequest(t, s, "/ingest", body, 202)
		var status string
		must(t, store.DB().QueryRowContext(t.Context(), `SELECT json_extract(payload_json,'$.content.status') FROM capture_messages WHERE id=?`, got["inbox_id"]).Scan(&status))
		if status != tc.status {
			t.Fatalf("%s: status = %q, want %q", tc.observation, status, tc.status)
		}
	}
}

func TestPreIngestTraceDirectToolsRespectHTTPHost(t *testing.T) {
	s, store, _ := testServer(t, nil)
	manage(t, s, "PUT", "/api/projects/p/acl/agent", `{"access":"maintain"}`, 200)
	enableToolEvidence(t, store)
	agent, err := store.GetAgent(t.Context(), "agent")
	must(t, err)
	for _, tc := range []struct {
		host, tool, params string
		keep               bool
	}{
		{"pi", "read", `{"path":"a","offset":1,"limit":2}`, true},
		{"pi", "bash", `{"command":"cat a"}`, true},
		{"codex", "view_image", `{"path":"a.png"}`, false},
		{"claude", "Read", `{"file_path":"a"}`, false},
		{"trae-ide", "Read", `{"path":"a"}`, false},
		{"antigravity", "view_file", `{"path":"a"}`, false},
	} {
		t.Run(tc.host+"/"+tc.tool, func(t *testing.T) {
			agent.Kind = tc.host
			must(t, store.UpsertAgent(t.Context(), agent))
			body := fmt.Sprintf(`{"project_id":"p","session_id":"host-tools","kind":"capture_trace",
				"content":{"origin_function":%q,"method_params":%s,"status":"success"}}`, tc.tool, tc.params)
			if tc.keep {
				agentRequest(t, s, "/ingest", body, 202)
			} else {
				checkTraceSkip(t, s, body, traceSkipLowSignal)
			}
		})
	}
}
