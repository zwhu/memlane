package gateway

import (
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/zwhu/memlane/core/domain"
	"github.com/zwhu/memlane/core/gateway/mcp"
	"github.com/zwhu/memlane/core/gateway/tracepolicy"
	"github.com/zwhu/memlane/core/hooks"
)

func TestPreIngestTraceLiteralArgv(t *testing.T) {
	argv, ok := tracepolicy.LiteralArgv(`'/usr/bin/grep' -e '\.go$' "" "a b" a\ b 'a'"b"`)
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
		if argv, ok := tracepolicy.LiteralArgv(command); ok {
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
			argv, ok := tracepolicy.LiteralArgv(command)
			if got := ok && tracepolicy.ReadOnlyArgv(argv); got != group.drop {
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
		// Low-signal read/search/browse/collaboration tools are skipped across ALL hosts (including pi).
		{"read", "codex", `{"origin_function":"Read","status":"success","method_params":{"path":"a","limit":2}}`, true},
		{"piRead", "pi", `{"origin_function":"read","method_params":{"path":"a","offset":1,"limit":2}}`, true},
		{"piBashRead", "pi", `{"origin_function":"bash","method_params":{"command":"cat a"}}`, true},
		{"piBashCurl", "pi", `{"origin_function":"bash","status":"success","method_params":{"command":"curl -s https://wttr.in/Hangzhou"}}`, true},
		{"claudeRead", "claude", `{"origin_function":"Read","method_params":{"file_path":"a"}}`, true},
		{"traeRead", "trae", `{"origin_function":"Read","method_params":{"path":"a"}}`, true},
		{"image", "codex", `{"origin_function":"view_image","status":"unknown","params":{"path":"a.png"}}`, true},
		{"search", "traex", `{"tool_name":"grep","params":{"query":"abc","glob":"*.go","page":1}}`, true},
		{"mcpRead", "codex", `{"origin_function":"mcp__other__read","status":"success"}`, true},
		{"otherSearch", "codex", `{"origin_function":"other.search","status":"success"}`, true},
		{"unknownHostRead", "other", `{"origin_function":"Read","status":"success"}`, true},
		{"clock", "codex", `{"origin_function":" Functions.Clock__Sleep ","status":"success","method_params":{"duration_ms":10}}`, true},
		{"wait", "codex", `{"origin_function":"functions.collaboration.wait_agent","status":"unknown"}`, true},
		{"spawn", "codex", `{"origin_function":"collaboration.spawn_agent","status":"success"}`, true},
		{"send", "codex", `{"origin_function":"collaboration.send_message","status":"success"}`, true},
		{"grepNoMatch", "codex", `{"origin_function":"Bash","command":"grep pattern file","exit_code":1}`, true},
		{"rgNoMatch", "codex", `{"origin_function":"Bash","command":"rg pattern file","exit_code":1}`, true},
		{"diffDifferent", "codex", `{"origin_function":"Bash","command":"diff a b","exit_code":1}`, true},
		{"stdoutOnlyRead", "codex", `{"origin_function":"Bash","command":"cat a","stdout":"error, exit 1","status":"unknown"}`, true},
		{"gitStatus", "antigravity", `{"origin_function":"run_command","status":"success","method_params":{"CommandLine":"git status -sb"}}`, true},
		{"gitLogPipe", "antigravity", `{"origin_function":"run_command","status":"success","method_params":{"CommandLine":"git log -n 20 --oneline | head -n 5"}}`, true},
		{"sqliteQuery", "antigravity", `{"origin_function":"run_command","status":"success","method_params":{"CommandLine":"sqlite3 db.sqlite3 'SELECT count(*) FROM messages'"}}`, true},
		{"gitTagList", "codex", `{"origin_function":"Bash","status":"success","method_params":{"command":"git tag -l 'v*'"}}`, true},
		{"gitBranchList", "codex", `{"origin_function":"Bash","status":"success","method_params":{"command":"git branch -vv"}}`, true},
		{"goDoc", "antigravity", `{"origin_function":"run_command","status":"success","method_params":{"CommandLine":"sh scripts/go.sh doc github.com/egoist/mygo/ui"}}`, true},
		{"agyReadFile", "antigravity", `{"origin_function":"read_file","status":"success","method_params":{"Path":"/a/AGENTS.md","StartLine":1,"EndLine":80,"ByteOffset":0},"method_return_value":null}`, true},
		{"agyListResources", "antigravity", `{"origin_function":"list_resources","status":"success","method_params":{"ServerName":"memlane"}}`, true},
		{"agyReadResource", "antigravity", `{"origin_function":"read_resource","status":"success","method_params":{"ServerName":"memlane","Uri":"file:///a"}}`, true},
		{"agyReadBoard", "antigravity", `{"origin_function":"read_board","status":"success","method_params":{"since":30,"limit":20,"seqs":[1,2],"status":true}}`, true},
		{"agySwarmWait", "antigravity", `{"origin_function":"swarm_wait","status":"success","method_params":{"since":30,"mentions_only":true}}`, true},
		{"agyPostMessage", "antigravity", `{"origin_function":"post_message","status":"success","method_params":{"text":"done"}}`, true},
		{"agySwarm", "antigravity", `{"origin_function":"swarm","status":"success","method_params":{"action":"status"}}`, true},
		{"agyCallMCP", "antigravity", `{"origin_function":"call_mcp_tool","status":"success","method_params":{"ServerName":"s","ToolName":"t","Arguments":"{}"}}`, true},
		{"agyManageTask", "antigravity", `{"origin_function":"manage_task","status":"success","method_params":{"Action":"list"}}`, true},
		{"agySchedule", "antigravity", `{"origin_function":"schedule","status":"success","method_params":{"DurationSeconds":60,"Prompt":"x"}}`, true},
		{"agySearchWeb", "antigravity", `{"origin_function":"search_web","status":"success","method_params":{"query":"x"}}`, true},
		{"agySendMessage", "antigravity", `{"origin_function":"send_message","status":"success","method_params":{"text":"x"}}`, true},
		{"agyInvokeSubagent", "antigravity", `{"origin_function":"invoke_subagent","status":"success","method_params":{"name":"x"}}`, true},

		// ALL failures and uncertain/conflicting identity or exit signals MUST be kept.
		{"readError", "codex", `{"origin_function":"read_file","status":"error","params":{"path":"a"}}`, false},
		{"readErrorMessage", "codex", `{"origin_function":"read_file","status":"success","error_message":"permission denied","params":{"path":"a"}}`, false},
		{"piCurlFailed", "pi", `{"origin_function":"bash","status":"error","method_params":{"command":"curl https://example.com"}}`, false},
		{"clockFailed", "codex", `{"origin_function":"clocksleep","status":"failed"}`, false},
		{"waitFailed", "codex", `{"origin_function":"wait_agent","result":{"isError":true}}`, false},
		{"catFailed", "codex", `{"origin_function":"Bash","command":"cat missing.txt","exit_code":1}`, false},
		{"rgError", "codex", `{"origin_function":"Bash","command":"rg pattern file","exit_code":2}`, false},
		{"gitDiffError", "codex", `{"origin_function":"Bash","command":"git diff --exit-code","exit_code":1}`, false},
		{"failureEvent", "codex", `{"origin_function":"Bash","command":"grep pattern file","exit_code":1,"event":"PostToolUseFailure"}`, false},
		{"agyReadFileError", "antigravity", `{"origin_function":"read_file","status":"error","method_params":{"Path":"/a/x"}}`, false},
		{"agyReadFileFailureEvent", "antigravity", `{"origin_function":"read_file","status":"success","event":"PostToolUseFailure","method_params":{"Path":"/a/x"}}`, false},
		{"agyReadFileIsError", "antigravity", `{"origin_function":"read_file","status":"success","is_error":true,"method_params":{"Path":"/a/x"}}`, false},
		{"agyReadResourceError", "antigravity", `{"origin_function":"read_resource","status":"error","method_params":{"ServerName":"memlane","Uri":"file:///a"}}`, false},
		{"agyReadBoardFailure", "antigravity", `{"origin_function":"read_board","status":"failed","method_params":{"since":30}}`, false},
		{"agySwarmWaitError", "antigravity", `{"origin_function":"swarm_wait","status":"error","method_params":{"since":30}}`, false},
		{"hostConflict", "codex", `{"origin_function":"Read","host":"pi"}`, false},
		{"toolConflict", "codex", `{"origin_function":"Read","tool_name":"Edit"}`, false},
		{"toolMalformed", "codex", `{"origin_function":"Read","tool_name":[]}`, false},
		{"aliasesConflict", "codex", `{"origin_function":"Bash","command":"cat a","params":{"cmd":"go test"}}`, false},
		{"exitConflict", "codex", `{"origin_function":"Bash","command":"cat a","exit_code":0,"exitCode":1}`, false},
		{"resultAliasConflict", "codex", `{"origin_function":"Bash","command":"cat a","method_return_value":{"exitCode":0},"result":{"exit_code":1}}`, false},

		// High-signal success whitelist: local file writes (3a) + git history mutations + build/test/lint + dependency changes.
		{"agyEditFile", "antigravity", `{"origin_function":"edit_file","status":"success","method_params":{"Path":"a.go","Target":"x","Replacement":"y"}}`, false},
		{"agyWriteFile", "antigravity", `{"origin_function":"write_file","status":"success","method_params":{"Path":"a.go","Content":"x","Overwrite":true}}`, false},
		{"codexApplyPatch", "codex", `{"origin_function":"apply_patch","status":"success","method_params":{"input":"*** Begin Patch\n*** Update File: a.go\n*** End Patch"}}`, false},
		{"claudeEdit", "claude", `{"origin_function":"Edit","status":"success","method_params":{"file_path":"a.go","old_string":"a","new_string":"b"}}`, false},
		{"piWrite", "pi", `{"origin_function":"write","status":"success","method_params":{"path":"a.go","content":"hi"}}`, false},
		{"gitCommit", "antigravity", `{"origin_function":"run_command","status":"success","method_params":{"CommandLine":"git add -A && git commit -m \"feat(trace): keep high-signal actions\""}}`, false},
		{"gitCommitMultiline", "pi", `{"origin_function":"bash","status":"success","method_params":{"command":"git commit -m \"title\n\nbody details\""}}`, false},
		{"gitCommitWithDir", "codex", `{"origin_function":"Bash","status":"success","method_params":{"command":"git -C /repo commit -m 'fix: bug'"}}`, false},
		{"gitRebase", "codex", `{"origin_function":"Bash","status":"success","method_params":{"command":"git rebase main"}}`, false},
		{"gitTagCreate", "codex", `{"origin_function":"Bash","status":"success","method_params":{"command":"git tag v0.2.0"}}`, false},
		{"gitBranchDelete", "codex", `{"origin_function":"Bash","status":"success","method_params":{"command":"git branch -D tmp"}}`, false},
		{"agyRunGoTest", "antigravity", `{"origin_function":"run_command","status":"success","method_params":{"CommandLine":"go test ./...","WaitMsBeforeAsync":500}}`, false},
		{"devtoolTaskCheck", "antigravity", `{"origin_function":"run_command","status":"success","method_params":{"CommandLine":"sh scripts/devtool.sh task -- sh scripts/devtool.sh check --changed"}}`, false},
		{"scriptsGoTest", "antigravity", `{"origin_function":"run_command","status":"success","method_params":{"CommandLine":"sh scripts/go.sh test ./core/gateway/..."}}`, false},
		{"npmInstall", "pi", `{"origin_function":"bash","status":"success","method_params":{"command":"pnpm add zod"}}`, false},
		{"brewInstall", "pi", `{"origin_function":"bash","status":"success","method_params":{"command":"brew install jq"}}`, false},
		{"goModTidy", "codex", `{"origin_function":"Bash","status":"success","method_params":{"command":"go mod tidy"}}`, false},
		{"pytest", "codex", `{"origin_function":"Bash","status":"success","method_params":{"command":"python3 -m pytest tests/"}}`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var fields map[string]any
			must(t, json.Unmarshal([]byte(tc.body), &fields))
			command, conflicting := tracepolicy.NormalizeAdmission("", nil, fields, tc.host)
			for range 3 {
				if got := tracepolicy.LowSignalAutoTrace(tc.host, fields, command, conflicting); got != tc.drop {
					t.Fatalf("drop = %t, want %t (fields=%v, command=%+v, conflicting exit=%t)", got, tc.drop, fields, command, conflicting)
				}
			}
		})
	}
	for _, command := range []string{"go test", "go build", "go run .", "sh scripts/devtool.sh check --changed", "make", "npm test", "./scripts/verify", "devtool lint"} {
		fields := map[string]any{"origin_function": "exec_command", "command": command, "result": "exit_code: 0 (stdout only)"}
		obs := &hooks.TraceObservation{Evidence: "hook_event"}
		info, conflicting := tracepolicy.NormalizeAdmission("", obs, fields, hooks.HostCodex)
		if fields["status"] != "unknown" || tracepolicy.LowSignalAutoTrace(hooks.HostCodex, fields, info, conflicting) {
			t.Errorf("stdout-only high-signal execution %q was not preserved as unknown: %+v", command, fields)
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
	manage(t, s, "PUT", "/api/tool-evidence/settings", `{"enabled":false}`, 200)
	if got := agentRequest(t, s, "/ingest", plain, 403); got["error"] != "capture_paused" || got["capture_scope"] != "agent" {
		t.Fatal(got)
	}
	if diag := s.getHookErrors("agent").capture; diag == nil || diag.ErrorType != "project_disabled" ||
		diag.Reason != "capture_paused" || diag.ProjectID != "p" {
		t.Fatalf("capture pause diagnostic = %+v", diag)
	}
	manage(t, s, "PUT", "/api/projects/p/acl/agent", `{"access":"maintain","capture":true}`, 200)
	const invalid = `{"project_id":"p","kind":"capture_trace","content":[]}`
	if got := agentRequest(t, s, "/ingest", invalid, 400); got["error"] != "invalid_content" {
		t.Fatal(got)
	}
	const explicit = `{"project_id":"p","kind":"capture_trace","extract_mode":"tool_graph","content":{"origin_function":"Read"}}`
	if got := agentRequest(t, s, "/ingest", explicit, 400); got["error"] != "invalid_extract_mode" {
		t.Fatal(got)
	}
	const selfTool = `{"project_id":"p","kind":"capture_trace","content":{"origin_function":"mcp__memlane__remember"}}`
	if got := agentRequest(t, s, "/ingest", selfTool, 200); got["status"] != "skipped_self_tool" {
		t.Fatal(got)
	}
}

func TestPreIngestTraceExplicitRememberAndArchiveOnlyQA(t *testing.T) {
	fake := &mcpFastPathEngine{fakeEngine: newFakeEngine()}
	s, store, handler, token := setupMCPGateway(t, true, fake)
	startMCPWorker(t, s)
	ctx := t.Context()
	off := false
	must(t, store.UpdateToolEvidenceSettings(ctx, "", &off, domain.NowUTCMicro()))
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
		{"pi", "read", `{"path":"a","offset":1,"limit":2}`, false},
		{"pi", "bash", `{"command":"curl -s https://wttr.in/Hangzhou"}`, false},
		{"pi", "bash", `{"command":"git commit -m \"fix: keep commit msg\""}`, true},
		{"pi", "write", `{"path":"a.go","content":"package main"}`, true},
		{"codex", "view_image", `{"path":"a.png"}`, false},
		{"claude", "Read", `{"file_path":"a"}`, false},
		{"trae-ide", "Read", `{"path":"a"}`, false},
		{"antigravity", "view_file", `{"path":"a"}`, false},
		{"antigravity", "read_file", `{"Path":"a","StartLine":1,"EndLine":9,"ByteOffset":0}`, false},
		{"antigravity", "read_board", `{"since":3,"limit":5}`, false},
		{"antigravity", "swarm_wait", `{"since":3,"mentions_only":true}`, false},
		{"antigravity", "edit_file", `{"Path":"a","Target":"x","Replacement":"y"}`, true},
		{"antigravity", "post_message", `{"text":"x"}`, false},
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
