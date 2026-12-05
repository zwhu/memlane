package agents

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

func writeFakeAppServerScript(t *testing.T, dir, name, body string) string {
	t.Helper()
	path := filepath.Join(dir, name)
	putFile(t, path, "#!/bin/sh\n"+body+"\n", 0o700)
	return path
}

const staticHookFlags = " --gateway-url http://127.0.0.1:18174 --key-file /tmp/k"

func testHookConfig(t *testing.T, path, host string, marked bool, events ...string) string {
	t.Helper()
	groups := map[string]any{}
	for _, event := range events {
		handler := hookTestHandler("/bin/memlane hook " + host + " " + event + staticHookFlags)
		group := map[string]any{"_memlane_managed": "memlane-hook", "hooks": []any{handler}}
		if marked {
			handler["_memlane_managed"] = "memlane-hook"
		}
		groups[event] = []any{group}
	}
	body := fixtureJSON(t, map[string]any{"hooks": groups})
	putFile(t, path, body, 0o600)
	return body
}

func testRPCItem(path, keyEvent, event, command, status string, enabled bool) map[string]any {
	return map[string]any{"key": path + ":" + keyEvent, "eventName": event, "command": command,
		"sourcePath": path, "trustStatus": status, "enabled": enabled}
}

func testAppServer(t *testing.T, dir, name, response, setup, notice, afterReply, afterEOF string) string {
	t.Helper()
	return writeFakeAppServerScript(t, dir, name, fmt.Sprintf(`
test "$1" = app-server || exit 2
%s
while IFS= read -r line; do
  case "$line" in
    *'"method":"initialize"'*)
      %s
      printf '%%s\n' '{"id":1,"result":{}}'
      ;;
    *'"method":"hooks/list"'*)
      printf '%%s\n' %s
      %s
      ;;
  esac
done
%s
`,
		setup, notice, shellTestQuote(response), afterReply, afterEOF))
}

func shellTestQuote(value string) string {
	return "'" + strings.ReplaceAll(value, "'", "'\"'\"'") + "'"
}

func groupedHookResponse(t *testing.T, items []map[string]any) string {
	t.Helper()
	return fixtureJSON(t, map[string]any{"id": 2, "result": map[string]any{
		"data": []any{map[string]any{"cwd": "/tmp", "hooks": items}},
	}})
}

func TestProbeHostHookTrustAppServerCodexAndTraeX(t *testing.T) {
	for _, host := range []string{HostCodex, HostTraeX} {
		t.Run(host, func(t *testing.T) {
			profile := t.TempDir()
			hookPaths, tomlPaths := HookTrustConfigFiles(host, profile)
			path := hookPaths[0]
			events := []string{"Stop"}
			statuses := []string{"trusted"}
			enabled := []bool{true}
			setup := fmt.Sprintf("test \"$TRAE_HOME\" = %q && test -z \"$TRAECLI_HOME$CODEX_HOME\" || exit 3\n", profile)
			notice := ""
			var items []map[string]any
			if host == HostCodex {
				events = []string{"SessionStart", "UserPromptSubmit", "PostToolUse", "PostToolUseFailure", "Stop", "PreCompact", "SessionEnd"}
				statuses = []string{"trusted", "untrusted", "untrusted", "untrusted", "modified", "modified", "trusted"}
				enabled = []bool{true, true, true, true, true, false, false}
				setup = fmt.Sprintf("test \"$CODEX_HOME\" = %q && test -z \"$TRAE_HOME$TRAECLI_HOME\" || exit 3\n", profile)
				notice = "printf '%s\\n' '{\"method\":\"remoteControl/status/changed\",\"params\":{}}'"
				items = append(items,
					testRPCItem("/Library/CorpLink/resources", "pre_tool_use:0:0", "preToolUse", "'/Library/CorpLink/resources/corplink-bridge' hook --agent 'codex' --event 'PreToolUse'", "untrusted", true),
					testRPCItem(path, "stop:1:0", "stop", "/opt/flux/flux-hook stop", "untrusted", true))
			}
			hooks := testHookConfig(t, path, host, true, events...)
			const config = "model = \"gpt-5.4\"\n"
			putFile(t, tomlPaths[0], config, 0o600)
			for i, event := range events {
				wireEvent := strings.ToLower(event[:1]) + event[1:]
				items = append(items, testRPCItem(path, snakeHookEventName(event)+":0:0", wireEvent,
					"/bin/memlane hook "+host+" "+event+staticHookFlags, statuses[i], enabled[i]))
			}
			server := testAppServer(t, profile, "host", groupedHookResponse(t, items), setup, notice, "", "")
			if host == HostTraeX {
				hookPaths = nil // Exercise profile-relative discovery.
			}
			report := ProbeHostHookTrust(context.Background(), host, server, profile, hookPaths)
			wantTrust := host == HostCodex
			if !report.Evaluated || report.Source != "app_server" || report.NeedsTrust() != wantTrust ||
				report.TotalManaged != len(events) || report.TrustedCount != 1 {
				t.Fatalf("unexpected report: %+v", report)
			}
			if wantTrust && (report.UntrustedCount != 3 || report.ModifiedCount != 2 || report.DisabledCount != 1 ||
				!slices.Equal(report.UntrustedEvents, events[1:])) {
				t.Fatalf("unexpected Codex trust breakdown: %+v", report)
			}
			for file, want := range map[string]string{path: hooks, tomlPaths[0]: config} {
				got, err := os.ReadFile(file)
				if err != nil || string(got) != want {
					t.Fatalf("probe changed %s: %v", file, err)
				}
			}
		})
	}
}

func TestProbeHostHookTrustTOMLFallback(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	profile := filepath.Join(root, ".trae")
	hooksPath := filepath.Join(profile, "cli", "hooks.json")
	testHookConfig(t, hooksPath, HostTraeX, false, "SessionStart", "UserPromptSubmit", "PostToolUse", "Stop")
	stubBin := writeFakeAppServerScript(t, filepath.Join(root, "bin"), "traecli", "exit 0")

	tomlPath := filepath.Join(profile, "traecli.toml")
	events := []string{"session_start", "user_prompt_submit", "post_tool_use", "stop"}
	for _, tc := range []struct {
		name                                string
		state                               string
		total, trusted, untrusted, disabled int
	}{
		{"missing table", "", 0, 0, 0, 0},
		{"mixed", "tdu", 4, 1, 2, 1},
		{"all trusted", "tttt", 4, 4, 0, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var doc strings.Builder
			doc.WriteString("model = \"doubao-seed-code\"\n")
			for i, status := range tc.state {
				key := canonicalHookPath(hooksPath) + ":" + events[i] + ":0:0"
				fmt.Fprintf(&doc, "[hooks.state.%q]\nenabled = %t\n", key, status != 'd')
				if status != 'u' {
					fmt.Fprintf(&doc, "trusted_hash = \"sha256:%d\"\n", i)
				}
			}
			putFile(t, tomlPath, doc.String(), 0o600)
			report := ProbeHostHookTrust(context.Background(), HostTraeX, stubBin, profile, []string{hooksPath})
			source := "toml_fallback"
			if tc.total == 0 {
				source = "none"
			}
			if report.Source != source || report.Evaluated != (tc.total != 0) ||
				report.NeedsTrust() != (tc.untrusted+tc.disabled > 0) || report.TotalManaged != tc.total ||
				report.TrustedCount != tc.trusted || report.UntrustedCount != tc.untrusted || report.DisabledCount != tc.disabled {
				t.Fatalf("unexpected fallback report: %+v", report)
			}
		})
	}
}

func TestProbeHostHookTrustIgnoresThirdPartyOnlyHooks(t *testing.T) {
	root := t.TempDir()
	profile := filepath.Join(root, ".codex")
	hooksPath := filepath.Join(profile, "hooks.json")
	thirdPartyHooks := `{
  "hooks": {
    "Stop": [{"hooks":[{"type":"command","command":"/opt/flux/flux-hook stop"}]}],
    "SessionStart": [{"hooks":[{"type":"command","command":"/usr/local/bin/other-tool start"}]}]
  }
}`
	putFile(t, hooksPath, thirdPartyHooks, 0o600)
	canonHooks := canonicalHookPath(hooksPath)
	tomlPath := filepath.Join(profile, "config.toml")
	tomlWithUntrustedThirdParty := fmt.Sprintf(`
[hooks.state.%q]
enabled = false

[hooks.state.%q]
enabled = true
`, canonHooks+":stop:0:0", canonHooks+":session_start:0:0")
	putFile(t, tomlPath, tomlWithUntrustedThirdParty, 0o600)

	if HasManagedHostHooks(HostCodex, profile, []string{hooksPath}) {
		t.Fatalf("HasManagedHostHooks must be false for third-party-only hooks.json")
	}

	// 1. Working app-server returns only third-party untrusted/disabled hooks -> must return
	// Evaluated:true, Source:"app_server", TotalManaged:0, NeedsTrust:false without falling into TOML.
	item := testRPCItem(hooksPath, "stop:0:0", "stop", "/opt/flux/flux-hook stop", "untrusted", false)
	codexBin := testAppServer(t, root, "codex", groupedHookResponse(t, []map[string]any{item}), "", "", "", "")
	appReport := ProbeHostHookTrust(context.Background(), HostCodex, codexBin, profile, []string{hooksPath})
	if !appReport.Evaluated || appReport.Source != "app_server" || appReport.TotalManaged != 0 || appReport.NeedsTrust() {
		t.Fatalf("app-server with zero managed hooks fell back or misclassified third-party hook: %+v", appReport)
	}

	// 2. Unavailable/failing app-server must NOT blind-scan TOML [hooks.state] when zero Memlane hooks exist.
	stubBin := writeFakeAppServerScript(t, filepath.Join(root, "bin"), "codex-stub", "exit 0")
	tomlReport := ProbeHostHookTrust(context.Background(), HostCodex, stubBin, profile, []string{hooksPath})
	if tomlReport.Evaluated || tomlReport.Source != "none" || tomlReport.TotalManaged != 0 || tomlReport.NeedsTrust() {
		t.Fatalf("TOML fallback misclassified third-party hooks as Memlane: %+v", tomlReport)
	}
}

func TestProbeHostHookTrustAppServerCleanup(t *testing.T) {
	for _, name := range []string{"RPC timeout", "graceful EOF", "stuck after reply"} {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			profile := filepath.Join(root, ".codex")
			hooks := filepath.Join(profile, "hooks.json")
			testHookConfig(t, hooks, HostCodex, false, "Stop")
			pidFile := filepath.Join(root, "child.pid")
			hang := fmt.Sprintf("sleep 30 & echo $! > %q; wait", pidFile)
			ctx := context.Background()
			switch name {
			case "RPC timeout":
				server := writeFakeAppServerScript(t, root, "codex", hang)
				ctx, cancel := context.WithTimeout(ctx, 250*time.Millisecond)
				defer cancel()
				start := time.Now()
				report := ProbeHostHookTrust(ctx, HostCodex, server, profile, []string{hooks})
				if time.Since(start) > 2*time.Second || report.Source != "none" || report.NeedsTrust() {
					t.Fatalf("RPC timeout after %v returned %+v", time.Since(start), report)
				}
				checkAppServerChildExited(t, pidFile, false)
			case "graceful EOF":
				lock := filepath.Join(profile, "tmp", "arg0-test")
				marker := filepath.Join(root, "clean_exit.txt")
				setup := fmt.Sprintf("mkdir -p %q; touch %q", lock, filepath.Join(lock, ".lock"))
				cleanup := fmt.Sprintf("sleep 0.05; rm -rf %q; printf 'clean_exit\\n' > %q", lock, marker)
				item := testRPCItem(hooks, "stop:0:0", "stop", "/bin/memlane hook codex Stop"+staticHookFlags, "trusted", true)
				server := testAppServer(t, root, "codex", groupedHookResponse(t, []map[string]any{item}), setup, "", "", cleanup)
				report := ProbeHostHookTrust(ctx, HostCodex, server, profile, []string{hooks})
				if !report.Evaluated || report.Source != "app_server" || report.NeedsTrust() || report.TrustedCount != 1 {
					t.Fatalf("unexpected graceful report: %+v", report)
				}
				body, err := os.ReadFile(marker)
				if err != nil || strings.TrimSpace(string(body)) != "clean_exit" {
					t.Fatalf("host did not complete cleanup: content=%q, error=%v", body, err)
				}
				if _, err := os.Stat(lock); !os.IsNotExist(err) {
					t.Fatalf("host leaked the temporary directory: %v", err)
				}
			case "stuck after reply":
				item := testRPCItem(hooks, "stop:0:0", "stop", "/bin/memlane hook codex Stop"+staticHookFlags, "untrusted", true)
				server := testAppServer(t, root, "codex", groupedHookResponse(t, []map[string]any{item}), "", "", hang, "")
				start := time.Now()
				report := ProbeHostHookTrust(ctx, HostCodex, server, profile, []string{hooks})
				if time.Since(start) >= defaultHookTrustProbeTimeout-500*time.Millisecond ||
					!report.Evaluated || report.Source != "app_server" || !report.NeedsTrust() {
					t.Fatalf("stuck probe took %v and returned %+v", time.Since(start), report)
				}
				checkAppServerChildExited(t, pidFile, true)
			}
		})
	}
}

func checkAppServerChildExited(t *testing.T, pidFile string, required bool) {
	t.Helper()
	raw, err := os.ReadFile(pidFile)
	pid, parseErr := strconv.Atoi(strings.TrimSpace(string(raw)))
	if err != nil || parseErr != nil || pid <= 0 {
		if required {
			t.Fatalf("missing or invalid child PID %q: %v, %v", raw, err, parseErr)
		}
		return
	}
	for deadline := time.Now().Add(time.Second); time.Now().Before(deadline); {
		if syscall.Kill(pid, 0) != nil {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	_ = syscall.Kill(pid, syscall.SIGKILL)
	t.Fatalf("child process %d survived app-server cleanup", pid)
}

func TestProbeHostHookTrustAppServerTimeoutWatchdogRace(t *testing.T) {
	// Intentionally not t.Parallel so concurrent process-spawn stress does not
	// starve other parallel tests' macOS execve latency under -race.
	root := t.TempDir()
	profile := filepath.Join(root, ".codex")
	hooksPath := filepath.Join(profile, "hooks.json")
	testHookConfig(t, hooksPath, HostCodex, false, "Stop")
	flakyBin := writeFakeAppServerScript(t, filepath.Join(root, "bin"), "codex", `
sleep 0.03
printf '%s\n' '{"id":1,"result":{}}'
sleep 0.03
`)
	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func(iter int) {
			defer wg.Done()
			timeout := time.Duration(25+(iter%4)*25) * time.Millisecond
			ctx, cancel := context.WithTimeout(context.Background(), timeout)
			defer cancel()
			_ = ProbeHostHookTrust(ctx, HostCodex, flakyBin, profile, []string{hooksPath})
		}(i)
	}
	wg.Wait()
}

func TestClassifyHookCommand(t *testing.T) {
	const flags = " --gateway-url http://localhost:18174 --key-file /tmp/k"
	const current = "/bin/memlane hook codex Stop" + flags
	const ideScript = "/old/managed-marketplaces/trae_ide-0123456789abcdef01234567/0123456789abcdef0123/plugins/cognee/scripts/trae_ide_hook.py"
	for _, tc := range []struct {
		name, command string
		marked        bool
		ctx           HookCommandContext
		want          HookCommandKind
	}{
		{"native_v1_legacy", current, false, HookCommandContext{}, HookCommandManagedLegacy},
		{"quoted_v1_legacy", `'/new'"'"'s path/Memlane' hook trae_ide PostToolUse --gateway-url 'http://127.0.0.1:1/' --key-file '/a key'`, false, HookCommandContext{HostKind: "trae-ide", Event: "PostToolUse"}, HookCommandManagedLegacy},
		{"configured executable", "/opt/./memlane-beta hook traex Stop" + flags, false, HookCommandContext{BinaryPath: "/opt/memlane-beta"}, HookCommandManagedLegacy},
		{"different executable", "/opt/other-tool hook traex Stop" + flags, false, HookCommandContext{BinaryPath: "/opt/memlane-beta"}, HookCommandOther},
		{"snake case CLI event", `'/new'"'"'s path/Memlane' hook trae_ide post_tool_use --gateway-url 'http://127.0.0.1:1/' --key-file '/a key'`, false, HookCommandContext{Event: "postToolUse"}, HookCommandOther},
		{"lowercase CLI event", "/bin/memlane hook codex stop" + flags, false, HookCommandContext{Event: "stop"}, HookCommandOther},
		{"codex pre invocation", "/bin/memlane hook codex PreInvocation" + flags, false, HookCommandContext{}, HookCommandOther},
		{"antigravity pre invocation", "/bin/memlane hook antigravity PreInvocation" + flags, false, HookCommandContext{}, HookCommandManagedLegacy},
		{"camel case display event", "/bin/memlane hook trae_ide PostToolUse" + flags, false, HookCommandContext{Event: "postToolUse"}, HookCommandManagedLegacy},
		{"snake case display event", "/bin/memlane hook trae_ide PostToolUse" + flags, false, HookCommandContext{Event: "post_tool_use"}, HookCommandManagedLegacy},
		{"four words marked v2", "/bin/memlane hook codex Stop", true, HookCommandContext{}, HookCommandManagedCurrent},
		{"four words unmarked v2", "/bin/memlane hook codex Stop", false, HookCommandContext{}, HookCommandManagedCurrent},
		{"six words profile v2", `'/Applications/Memlane.app/Contents/MacOS/Memlane' hook codex SessionStart --profile '/Users/alice/.codex-work'`, false, HookCommandContext{HostKind: HostCodex, Event: "SessionStart"}, HookCommandManagedCurrent},
		{"five words profile equals v2", `/bin/memlane hook traex Stop --profile=/Users/alice/.trae-work`, false, HookCommandContext{HostKind: HostTraeX, Event: "Stop"}, HookCommandManagedCurrent},
		{"profile relative rejected", `/bin/memlane hook codex Stop --profile .codex-work`, true, HookCommandContext{}, HookCommandOther},
		{"standalone", "/bin/MEMLANE-HOOK Stop", false, HookCommandContext{}, HookCommandManagedLegacy},
		{"standalone with host", "/bin/memlane-hook trae-ide stop", false, HookCommandContext{HostKind: HostTraeIDE}, HookCommandManagedLegacy},
		{"standalone with flags", "/bin/memlane-hook codex Stop" + flags, false, HookCommandContext{}, HookCommandManagedLegacy},
		{"agy script", "./scripts/run-agy-hook", false, HookCommandContext{HostKind: HostAntigravity, Event: "Stop", GroupName: "memlane_cognee"}, HookCommandManagedLegacy},
		{"ide python", "/usr/bin/python3.12 -B " + ideScript + " Stop", false, HookCommandContext{HostKind: HostTraeIDE}, HookCommandManagedLegacy},
		{"ide python no flag", "python " + ideScript + " Stop", false, HookCommandContext{}, HookCommandManagedLegacy},
		{"codex script", "/opt/memlane-cognee/scripts/hook.py Stop", false, HookCommandContext{HostKind: HostCodex}, HookCommandManagedLegacy},
		{"codex helper", "/opt/memlane_cognee/legacy-hook Stop", false, HookCommandContext{}, HookCommandManagedLegacy},
		{"traex script", "/opt/memlane-memory/scripts/traex_hook.py Stop", false, HookCommandContext{HostKind: HostTraeX}, HookCommandManagedLegacy},
		{"wrong event", current, true, HookCommandContext{Event: "SessionStart"}, HookCommandOther},
		{"wrong host", current, true, HookCommandContext{HostKind: HostTraeX}, HookCommandOther},
		{"unknown host", "/bin/memlane hook other Stop" + flags, true, HookCommandContext{}, HookCommandOther},
		{"unknown event", "/bin/memlane hook codex PreToolUse" + flags, true, HookCommandContext{}, HookCommandOther},
		{"wrong binary", "/other/binary hook codex Stop" + flags, true, HookCommandContext{}, HookCommandOther},
		{"relative binary", "memlane hook codex Stop" + flags, true, HookCommandContext{}, HookCommandOther},
		{"relative key", "/bin/memlane hook codex Stop --gateway-url http://localhost:18174 --key-file k", true, HookCommandContext{}, HookCommandOther},
		{"extra arg", current + " --verbose", true, HookCommandContext{}, HookCommandOther},
		{"echo", `echo "memlane hook"`, true, HookCommandContext{}, HookCommandOther},
		{"echo helper", `echo "memlane-hook"`, true, HookCommandContext{}, HookCommandOther},
		{"same flag", "/usr/local/bin/my-tool --memlane-hook", true, HookCommandContext{}, HookCommandOther},
		{"wrong group", "./scripts/run-agy-hook", true, HookCommandContext{HostKind: HostAntigravity, GroupName: "memlane"}, HookCommandOther},
		{"wrong script host", "/opt/memlane-cognee/hook.py Stop", true, HookCommandContext{HostKind: HostTraeX}, HookCommandOther},
		{"wrong ide script", "python3 /user/trae_ide_hook.py Stop", true, HookCommandContext{HostKind: HostTraeIDE}, HookCommandOther},
		{"same namespace", "/opt/memlane-cognee/custom-review Stop", true, HookCommandContext{}, HookCommandOther},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := ClassifyHookCommand(tc.command, tc.marked, tc.ctx); got != tc.want {
				t.Fatalf("classification = %v, want %v", got, tc.want)
			}
			if ctxFree := ClassifyHookCommand(tc.command, false, HookCommandContext{}); IsManagedHookCommand(tc.command) != (ctxFree != HookCommandOther) {
				t.Fatal("context-free trust classifier diverged")
			}
		})
	}
	for _, command := range []string{current + "\n", "\n" + current, current + "; echo keep", current + " && true",
		current + " || true", current + " | cat", current + " &", "(" + current + ")", current + " >/tmp/output",
		current + " </tmp/input", current + "$HOME", current + "`pwd`", current + `"$(pwd)"`} {
		if IsManagedHookCommand(command) {
			t.Errorf("accepted nonliteral command %q", command)
		}
	}
	for _, url := range []string{"https://localhost:8080", "http://example.net:8080", "http://localhost",
		"http://localhost:0", "http://localhost:65536", "http://user@localhost:8080", "http://localhost:8080/path",
		"http://localhost:8080?", "http://localhost:8080#fragment", "http://[::1]:8080"} {
		cmd := fmt.Sprintf("/bin/memlane hook codex Stop --gateway-url '%s' --key-file /tmp/k", url)
		if IsManagedHookCommand(cmd) {
			t.Errorf("accepted invalid gateway %q", url)
		}
	}
	if got := ClassifyHookEntry(map[string]any{"type": "prompt", "command": current}, HookCommandContext{}); got != HookCommandOther {
		t.Fatalf("non-command handler classified as %v", got)
	}
}

func TestManagedHookCommandBinding(t *testing.T) {
	const gateway = "http://localhost:18174"
	const key = "/old-store/agent.key"
	const flags = " --gateway-url " + gateway + " --key-file " + key
	const current = "/bin/memlane hook codex Stop" + flags
	for _, tc := range []struct {
		name, entryType, command, host, event string
		wantGateway, wantKey                  string
	}{
		{"current", "command", current, HostCodex, "Stop", gateway, key},
		{"quoted", "command", `'/new'"'"'s path/Memlane' hook codex Stop --gateway-url "http://127.0.0.1:18174/" --key-file '/old store/agent.key'`, HostCodex, "Stop", "http://127.0.0.1:18174/", "/old store/agent.key"},
		{"legacy with flags", "command", "/bin/memlane-hook codex Stop" + flags, HostCodex, "Stop", "", ""},
		{"legacy without flags", "command", "/bin/memlane hook codex Stop", HostCodex, "Stop", "", ""},
		{"non-command", "prompt", current, HostCodex, "Stop", "", ""},
		{"wrong host", "command", current, HostTraeX, "Stop", "", ""},
		{"wrong event", "command", current, HostCodex, "SessionStart", "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			entry := map[string]any{"type": tc.entryType, "command": tc.command, "_memlane_managed": "memlane-hook"}
			ctx := HookCommandContext{HostKind: tc.host, Event: tc.event}
			gotGateway, gotKey, ok := ManagedHookCommandBinding(entry, ctx)
			if gotGateway != tc.wantGateway || gotKey != tc.wantKey || ok != (tc.wantGateway != "") {
				t.Errorf("binding = (%q, %q, %t), want (%q, %q, %t)", gotGateway, gotKey, ok, tc.wantGateway, tc.wantKey, tc.wantGateway != "")
			}
		})
	}
}

func TestInspectManagedHookBinding(t *testing.T) {
	const prefix = "/bin/memlane hook codex Stop"
	const gateway = "http://localhost:18174"
	const key = "/library/agent.key"
	const flags = " --gateway-url=" + gateway + " --key-file=" + key
	const staleGateway = "http://localhost:18175"
	const staleKey = "/previous-library/agent.key"
	ctx := HookCommandContext{HostKind: HostCodex, Event: "Stop", BinaryPath: "/opt/custom-memlane"}
	static := HookBindingInspection{Managed: true, Static: true, BinaryPath: "/bin/memlane", GatewayURL: gateway, KeyFile: key}
	stale := HookBindingInspection{Managed: true, Static: true, BinaryPath: "/bin/memlane", GatewayURL: staleGateway, KeyFile: staleKey}
	unknown := HookBindingInspection{Managed: true, BinaryPath: "/bin/memlane"}
	shellOnly := HookBindingInspection{Managed: true}
	v2Default := HookBindingInspection{Managed: true, Dynamic: true, BinaryPath: "/bin/memlane"}
	v2Profile := HookBindingInspection{Managed: true, Dynamic: true, BinaryPath: "/bin/memlane", ProfileDir: "/Users/alice/.codex-work"}
	for _, tc := range []struct {
		name, command string
		marked        bool
		allowCurrent  bool
		want          HookBindingInspection
	}{
		{name: "equals", command: prefix + " --gateway-url=" + gateway + " --key-file=" + key, want: static},
		{name: "single dash", command: prefix + " -gateway-url " + gateway + " -key-file=" + key, want: static},
		{name: "swapped standalone", command: "/bin/memlane-hook codex Stop -key-file " + key + " -gateway-url=" + gateway, want: HookBindingInspection{Managed: true, Static: true, BinaryPath: "/bin/memlane-hook", GatewayURL: gateway, KeyFile: key}},
		{name: "configured binary", command: "/opt/custom-memlane hook codex Stop --key-file " + key + " --gateway-url " + gateway, want: HookBindingInspection{Managed: true, Static: true, BinaryPath: "/opt/custom-memlane", GatewayURL: gateway, KeyFile: key}},
		{name: "standalone verbose", command: prefix + " --verbose" + flags, want: static},
		{name: "single dash verbose with stale binding", command: prefix + " -verbose=true --gateway-url=" + staleGateway + " --key-file=" + staleKey, want: stale},
		{name: "verbose false and timeout", command: prefix + " --verbose=false --timeout 2s" + flags, want: static},
		{name: "single dash timeout with stale binding", command: prefix + " -timeout=1500ms --gateway-url=" + staleGateway + " --key-file=" + staleKey, want: stale},
		{name: "final flag terminator", command: prefix + " -verbose" + flags + " --", want: static},
		{name: "invalid timeout", command: prefix + flags + " --timeout notaduration", want: unknown},
		{name: "missing timeout value", command: prefix + flags + " --timeout", want: unknown},
		{name: "invalid verbose", command: prefix + flags + " --verbose=maybe", want: unknown},
		{name: "positional argument after verbose", command: prefix + flags + " --verbose true", want: unknown},
		{name: "positional argument after terminator", command: prefix + flags + " -- other", want: unknown},
		{name: "v2 dynamic default", command: prefix, allowCurrent: true, want: v2Default},
		{name: "v2 dynamic profile", command: prefix + " --profile /Users/alice/.codex-work", allowCurrent: true, want: v2Profile},
		{name: "missing key", command: prefix + " --gateway-url " + gateway, want: unknown},
		{name: "duplicate gateway", command: prefix + " -gateway-url=" + gateway + " --key-file=" + key + " --gateway-url=" + gateway, want: unknown},
		{name: "duplicate key", command: prefix + " --key-file " + key + " --gateway-url " + gateway + " -key-file " + key, want: unknown},
		{name: "unknown flag", command: prefix + " --gateway-url=" + gateway + " --key-file=" + key + " --other", want: unknown},
		{name: "trailing argument", command: prefix + " --gateway-url=" + gateway + " --key-file=" + key + " other", want: unknown},
		{name: "remote gateway", command: prefix + " --gateway-url http://example.net:18174 --key-file " + key, want: unknown},
		{name: "relative key", command: prefix + " --gateway-url " + gateway + " --key-file agent.key", want: unknown},
		{name: "shell expansion", command: `'/opt/old app/Memlane' hook codex Stop --gateway-url="$OLD_URL" --key-file "$OLD_KEY"`, want: shellOnly},
		{name: "shell operator", command: prefix + "&& true", want: shellOnly},
		{name: "marked shell wrapper", command: `exec "$MEMLANE" hook codex Stop`, marked: true, want: shellOnly},
		{name: "literal unrelated binary", command: "/opt/unrelated hook codex Stop --gateway-url=" + gateway + " --key-file=" + key, marked: true},
		{name: "unmarked shell wrapper", command: `exec "$MEMLANE" hook codex Stop`},
		{name: "wrong event", command: "/bin/memlane hook codex SessionStart --gateway-url=$OLD_URL"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			entry := map[string]any{"type": "command", "command": tc.command}
			if tc.marked {
				entry["_memlane_managed"] = "memlane-hook"
			}
			if got := InspectManagedHookBinding(entry, ctx); got != tc.want {
				t.Errorf("inspection = %+v, want %+v", got, tc.want)
			}
			if !tc.allowCurrent {
				if got := ClassifyHookEntry(entry, ctx); got != HookCommandOther {
					t.Errorf("diagnostic case acquired rewrite ownership: %v", got)
				}
			}
		})
	}
	for _, entry := range []map[string]any{
		{"type": "prompt", "command": prefix, "_memlane_managed": "memlane-hook"},
		{"type": "command", "command": []string{prefix}, "_memlane_managed": "memlane-hook"},
	} {
		if got := InspectManagedHookBinding(entry, ctx); got != (HookBindingInspection{}) {
			t.Errorf("non-command entry inspection = %+v", got)
		}
	}
}

func TestSameLoopbackGatewayURL(t *testing.T) {
	const gateway = "http://localhost:18174"
	for _, tc := range []struct {
		name, actual, expected string
		want                   bool
	}{
		{"host alias", "http://127.0.0.1:18174", gateway, true},
		{"trailing slash", "http://127.0.0.1:18174/", gateway, true},
		{"leading zero in expected port", gateway, "http://127.0.0.1:018174/", false},
		{"leading zero in actual port", "http://localhost:018174", gateway, false},
		{"different port", "http://localhost:18175", gateway, false},
		{"missing port", "http://localhost", gateway, false},
		{"out of range port", "http://localhost:65536", gateway, false},
		{"https", "https://localhost:18174", gateway, false},
		{"remote", "http://example.net:18174", gateway, false},
		{"invalid expected", gateway, "http://localhost:18174/path", false},
		{"identical invalid URLs", gateway + "?", gateway + "?", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := SameLoopbackGatewayURL(tc.actual, tc.expected); got != tc.want {
				t.Errorf("SameLoopbackGatewayURL(%q, %q) = %t, want %t", tc.actual, tc.expected, got, tc.want)
			}
		})
	}
}

func TestSameHookKeyFile(t *testing.T) {
	dir := t.TempDir()
	key := filepath.Join(dir, "agent.key")
	otherKey := filepath.Join(dir, "other.key")
	for _, file := range []string{key, otherKey} {
		putFile(t, file, "test-key", 0o600)
	}
	insecure := filepath.Join(dir, "insecure.key")
	empty := filepath.Join(dir, "empty.key")
	oversized := filepath.Join(dir, "oversized.key")
	whitespace := filepath.Join(dir, "whitespace.key")
	nonASCII := filepath.Join(dir, "non-ascii.key")
	control := filepath.Join(dir, "control.key")
	mustSucceed(t, os.WriteFile(insecure, []byte("test-key"), 0o644))
	mustSucceed(t, os.Chmod(insecure, 0o644))
	mustSucceed(t, os.WriteFile(empty, nil, 0o600))
	putFile(t, oversized, strings.Repeat("x", 4097), 0o600)
	for path, content := range map[string]string{whitespace: "\n", nonASCII: "clé", control: "test\tkey"} {
		putFile(t, path, content, 0o600)
	}
	missing := filepath.Join(dir, "missing.key")
	keyLink := filepath.Join(dir, "linked.key")
	dirLink := filepath.Join(t.TempDir(), "linked-dir")
	dangling := filepath.Join(dir, "dangling.key")
	for link, target := range map[string]string{keyLink: key, dirLink: dir, dangling: missing} {
		mustSucceed(t, os.Symlink(target, link))
	}
	hardLink := filepath.Join(dir, "hard-link.key")
	mustSucceed(t, os.Link(key, hardLink))
	fifo := filepath.Join(dir, "key.fifo")
	mustSucceed(t, syscall.Mkfifo(fifo, 0o600))
	for _, tc := range []struct {
		name, actual, expected string
		want                   bool
	}{
		{"regular file", key, key, true},
		{"actual leaf symlink", keyLink, key, false},
		{"expected symlink", key, keyLink, false},
		{"symlink parent", filepath.Join(dirLink, filepath.Base(key)), key, true},
		{"expected symlink parent", key, filepath.Join(dirLink, filepath.Base(key)), true},
		{"hard link", hardLink, key, true},
		{"different file with same contents", otherKey, key, false},
		{"insecure mode", insecure, insecure, false},
		{"empty key", empty, empty, false},
		{"whitespace-only key", whitespace, whitespace, false},
		{"non-ASCII key", nonASCII, nonASCII, false},
		{"control character in key", control, control, false},
		{"oversized key", oversized, oversized, false},
		{"missing actual", missing, missing, false},
		{"missing expected", key, missing, false},
		{"dangling symlink", dangling, key, false},
		{"directory actual", dir, dir, false},
		{"directory expected", key, dir, false},
		{"non-regular actual", fifo, fifo, false},
		{"relative actual", filepath.Base(key), key, false},
		{"relative expected", key, filepath.Base(key), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := SameHookKeyFile(tc.actual, tc.expected); got != tc.want {
				t.Errorf("SameHookKeyFile(%q, %q) = %t, want %t", tc.actual, tc.expected, got, tc.want)
			}
		})
	}
}

func TestHookTrustCountsCommandsInMixedGroup(t *testing.T) {
	for _, host := range []string{HostCodex, HostTraeX} {
		t.Run(host, func(t *testing.T) {
			profile := t.TempDir()
			hookPaths, tomlPaths := HookTrustConfigFiles(host, profile)
			path := hookPaths[0]
			mustSucceed(t, os.MkdirAll(filepath.Dir(path), 0o700))
			users := []string{
				`echo "memlane hook"`,
				"/usr/local/bin/my-tool --memlane-hook",
				"/other/binary hook " + host + " Stop --gateway-url http://localhost:18174 --key-file /tmp/k",
				"/bin/memlane hook pi Stop --gateway-url http://localhost:18174 --key-file /tmp/k",
			}
			legacyScript := "/old/memlane-cognee/scripts/hook.py Stop"
			if host == HostTraeX {
				legacyScript = "/old/memlane-cognee/scripts/traex_hook.py Stop"
			}
			managed := []string{"/bin/memlane hook " + host + " Stop --gateway-url http://localhost:18174 --key-file /tmp/k",
				legacyScript, "/old/memlane-hook Stop", "/bin/memlane hook " + host + " Stop"}
			for _, installed := range []bool{true, false} {
				commands := slices.Clone(users)
				if installed {
					commands = append(commands, managed...)
				}
				var rows, rpc []map[string]any
				for i, cmd := range commands {
					row := hookTestHandler(cmd)
					if cmd == managed[len(managed)-1] {
						row["_memlane_managed"] = "memlane-hook"
					}
					rows = append(rows, row)
					rpc = append(rpc, map[string]any{"key": fmt.Sprintf("%s:stop:0:%d", path, i), "eventName": "stop",
						"command": cmd, "sourcePath": path, "trustStatus": "untrusted"})
				}
				// The same four-word command under a different RPC event must not borrow its marker.
				rpc = append(rpc, map[string]any{"event_name": "sessionStart", "command": managed[len(managed)-1],
					"sourcePath": path, "trustStatus": "untrusted"})
				putFile(t, path, fixtureJSON(t, map[string]any{"hooks": map[string]any{"Stop": []any{
					map[string]any{"_memlane_managed": "memlane-hook", "hooks": rows},
				}}}), 0o600)
				executable := writeHookTrustResponse(t, rpc)
				putFile(t, tomlPaths[0], fmt.Sprintf("[hooks.state.%q]\nenabled = false\n", path+":stop:0:0"), 0o600)
				if got := HasManagedHostHooks(host, profile, nil); got != installed {
					t.Fatalf("HasManagedHostHooks = %v, want %v", got, installed)
				}
				wantCount, wantFallback := 0, "none"
				if installed {
					wantCount, wantFallback = len(managed), "toml_fallback"
				}
				for _, probe := range []struct{ bin, source string }{{executable, "app_server"}, {"", wantFallback}} {
					report := ProbeHostHookTrust(context.Background(), host, probe.bin, profile, nil)
					if report.Source != probe.source || report.TotalManaged != wantCount || report.UntrustedCount != wantCount ||
						report.DisabledCount != 0 || report.NeedsTrust() != installed {
						t.Fatalf("installed=%v: report %+v, want source %s with %d untrusted", installed, report, probe.source, wantCount)
					}
				}
			}
		})
	}
}

func TestHookTrustMarkerBelongsToExactHandler(t *testing.T) {
	profile := filepath.Join(t.TempDir(), "profile:with-colon")
	hookPaths, tomlPaths := HookTrustConfigFiles(HostCodex, profile)
	path := hookPaths[0]
	const command = "/bin/memlane hook codex Stop"
	putFile(t, path, fmt.Sprintf(`{"hooks":{"Stop":[{"hooks":[
		{"type":"command","command":%q,"_memlane_managed":"memlane-hook"},
		{"type":"command","command":%q}
	]}]}}`, command, command), 0o600)
	putFile(t, tomlPaths[0], fmt.Sprintf("[hooks.state.%q]\ntrusted_hash = 'hash'\n[hooks.state.%q]\nenabled = false\n",
		path+":stop:0:0", path+":stop:0:1"), 0o600)
	for _, tc := range []struct {
		name     string
		identity map[string]any
	}{
		{"key", map[string]any{"key": path + ":stop:0:0"}},
		{"camelCase", map[string]any{"sourcePath": path, "groupIndex": 0, "handlerIndex": 0}},
		{"snake_case", map[string]any{"source_path": path, "group_index": 0, "handler_index": 0}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tc.identity["eventName"], tc.identity["command"], tc.identity["trustStatus"] = "stop", command, "trusted"
			items := []map[string]any{
				tc.identity,
				{"key": path + ":stop:0:1", "sourcePath": path, "eventName": "stop", "command": command, "enabled": false, "trustStatus": "untrusted"},
				{"sourcePath": path, "eventName": "stop", "command": command, "enabled": false, "trustStatus": "untrusted"},
				{"key": path + ":stop:0:0", "sourcePath": filepath.Join(profile, "other.json"), "eventName": "stop", "command": command, "enabled": false},
				{"key": path + ":stop:0:0", "sourcePath": path, "eventName": "stop", "command": "/other/memlane hook codex Stop", "enabled": false},
			}
			executable := writeHookTrustResponse(t, items)
			// Under V2, four-word native commands are managed even without _memlane_managed,
			// so both handlers in hooks.json are recognized (1 trusted + 1 untrusted/disabled).
			report := ProbeHostHookTrust(context.Background(), HostCodex, executable, profile, nil)
			if report.Source != "app_server" || report.TotalManaged != 3 || report.TrustedCount != 1 || report.UntrustedCount != 2 {
				t.Fatalf("unexpected V2 unmarked handler report from app_server: %+v", report)
			}
			fallback := ProbeHostHookTrust(context.Background(), HostCodex, "", profile, nil)
			if fallback.Source != "toml_fallback" || fallback.TotalManaged != 2 || fallback.TrustedCount != 1 || fallback.UntrustedCount != 1 {
				t.Fatalf("unexpected V2 unmarked handler report from toml_fallback: %+v", fallback)
			}
		})
	}
}

func writeHookTrustResponse(t *testing.T, items []map[string]any) string {
	t.Helper()
	response := fixtureJSON(t, map[string]any{"id": 2, "result": map[string]any{"hooks": items}})
	return testAppServer(t, t.TempDir(), "trust-host", response, "", "", "", "")
}

func TestCustomHookBinaryInTrustAndConflicts(t *testing.T) {
	profile := t.TempDir()
	hookPaths, tomlPaths := HookTrustConfigFiles(HostCodex, profile)
	path := hookPaths[0]
	const binary = "/opt/memlane-beta"
	const args = " hook codex Stop --gateway-url http://localhost:18174 --key-file /tmp/k"
	const current, thirdParty = binary + args, "/opt/other-tool" + args
	putFile(t, path, fmt.Sprintf(`{"hooks":{"Stop":[{"hooks":[
		{"type":"command","command":%q},
		{"type":"command","command":%q}
	]}]}}`, current, thirdParty), 0o600)
	putFile(t, tomlPaths[0], fmt.Sprintf("[hooks.state.%q]\ntrusted_hash = 'hash'\n[hooks.state.%q]\nenabled = false\n",
		path+":stop:0:0", path+":stop:0:1"), 0o600)
	if HasManagedHostHooks(HostCodex, profile, nil) || !HasManagedHostHooksWithBinary(HostCodex, profile, nil, binary) {
		t.Fatal("custom hook should be managed only with its configured binary path")
	}
	executable := writeHookTrustResponse(t, []map[string]any{
		{"key": path + ":stop:0:0", "eventName": "stop", "command": current, "trustStatus": "trusted"},
		{"key": path + ":stop:0:1", "eventName": "stop", "command": thirdParty, "trustStatus": "untrusted", "enabled": false},
	})
	for _, probe := range []struct{ executable, source string }{{executable, "app_server"}, {"", "toml_fallback"}} {
		report := ProbeHostHookTrustWithBinary(context.Background(), HostCodex, probe.executable, profile, nil, binary)
		if report.Source != probe.source || report.TotalManaged != 1 || report.TrustedCount != 1 ||
			report.NeedsTrust() || report.Entries[0].Command != current {
			t.Fatalf("expected only custom hook in %s, got %+v", probe.source, report)
		}
	}
	host := DetectedHost{Kind: HostCodex, ProfileDir: profile}
	policy := ConflictPolicy{ManagedMarkers: []string{"memlane"}, ConflictKeywords: []string{"cognee"}, HookBinaryPath: binary}
	report, err := ScanHostConflicts(host, policy)
	if err != nil || report.Blocked || report.UnrelatedCount != 1 || len(report.ManagedLegacy) != 1 || report.ManagedLegacy[0].EntryName != current {
		t.Fatalf("expected custom managed hook and one unrelated command, got %+v, %v", report, err)
	}
}

func TestConfiguredHookBinaryUsesFileIdentity(t *testing.T) {
	root := t.TempDir()
	binary := filepath.Join(root, "custom")
	other := filepath.Join(root, "other", "custom")
	putFile(t, binary, "first", 0o700)
	putFile(t, other, "second", 0o700)
	child := filepath.Join(root, "other", "child")
	mustSucceed(t, os.Mkdir(child, 0o700))
	for name, target := range map[string]string{
		"linked-dir": child,
		"alias":      binary,
		"dangling":   filepath.Join(root, "missing", "child"),
	} {
		mustSucceed(t, os.Symlink(target, filepath.Join(root, name)))
	}
	for _, tc := range []struct {
		program, binary string
		want            HookCommandKind
	}{
		{root + "/linked-dir/../custom", binary, HookCommandOther},
		{root + "/missing/../missing-binary", root + "/missing-binary", HookCommandOther},
		{root + "/dangling/../missing-binary", root + "/missing-binary", HookCommandOther},
		{root + "/alias", binary, HookCommandManagedCurrent},
		{root + "/linked-dir/future", child + "/future", HookCommandManagedCurrent},
	} {
		cmdV2 := fmt.Sprintf("%q hook codex Stop", tc.program)
		if got := ClassifyHookCommand(cmdV2, false, HookCommandContext{BinaryPath: tc.binary}); got != tc.want {
			t.Errorf("V2 program %s against %s: got %v, want %v", tc.program, tc.binary, got, tc.want)
		}
		wantV1 := tc.want
		if wantV1 == HookCommandManagedCurrent {
			wantV1 = HookCommandManagedLegacy
		}
		cmdV1 := fmt.Sprintf("%q hook codex Stop --gateway-url http://localhost:18174 --key-file /tmp/k", tc.program)
		if got := ClassifyHookCommand(cmdV1, false, HookCommandContext{BinaryPath: tc.binary}); got != wantV1 {
			t.Errorf("V1 program %s against %s: got %v, want %v", tc.program, tc.binary, got, wantV1)
		}
	}
}

func TestHookTrustRejectsMismatchedFullCommandIdentity(t *testing.T) {
	profile := t.TempDir()
	path := filepath.Join(profile, "hooks.json")
	const command = "/bin/memlane hook codex Stop --gateway-url http://localhost:18174 --key-file /tmp/k"
	const different = "/bin/memlane hook codex Stop --gateway-url http://localhost:18175 --key-file /tmp/k"
	putFile(t, path, fmt.Sprintf(`{"Stop":[{"hooks":[{"type":"command","command":%q}]}]}`, command), 0o600)
	for _, tc := range []struct {
		name     string
		identity map[string]any
		command  string
	}{
		{"changed command at same index", map[string]any{"key": path + ":stop:0:0"}, different},
		{"different command at absent index", map[string]any{"key": path + ":stop:0:1"}, different},
		{"matching command at absent index", map[string]any{"key": path + ":stop:0:1"}, command},
		{"conflicting index", map[string]any{"key": path + ":stop:0:0", "handlerIndex": 1}, command},
		{"conflicting event", map[string]any{"key": path + ":session_start:0:0"}, command},
		{"conflicting path", map[string]any{"key": filepath.Join(profile, "other.json") + ":stop:0:0"}, command},
		{"negative key index", map[string]any{"key": path + ":stop:0:-1"}, command},
		{"negative explicit index", map[string]any{"groupIndex": -1, "handlerIndex": 0}, command},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tc.identity["sourcePath"], tc.identity["eventName"] = path, "stop"
			tc.identity["command"], tc.identity["trustStatus"] = tc.command, "untrusted"
			server := writeHookTrustResponse(t, []map[string]any{tc.identity})
			report := ProbeHostHookTrust(context.Background(), HostCodex, server, profile, nil)
			if !report.Evaluated || report.Source != "app_server" || report.TotalManaged != 0 || report.NeedsTrust() {
				t.Fatalf("mismatched handler was counted: %+v", report)
			}
		})
	}
}

func TestHookTrustResamplesAfterConcurrentHookSync(t *testing.T) {
	profile := t.TempDir()
	path := filepath.Join(profile, "hooks.json")
	const old = "/bin/memlane hook codex Stop --gateway-url http://localhost:18174 --key-file /tmp/old"
	const updated = "/bin/memlane hook codex Stop --gateway-url http://localhost:18174 --key-file /tmp/new"
	hookJSON := func(command string) string {
		return fmt.Sprintf(`{"Stop":[{"hooks":[{"type":"command","command":%q}]}]}`, command)
	}
	putFile(t, path, hookJSON(old), 0o600)
	staged := filepath.Join(profile, "next-hooks.json")
	putFile(t, staged, hookJSON(updated), 0o600)
	response := fmt.Sprintf(`{"id":2,"result":{"hooks":[
		{"key":%q,"command":%q,"trustStatus":"trusted"},
		{"key":%q,"command":%q,"trustStatus":"untrusted"}
	]}}`, path+":stop:0:0", updated, path+":stop:0:1", old)
	response = strings.ReplaceAll(response, "\n", "")
	respPath := filepath.Join(profile, "rpc.json")
	putFile(t, respPath, response+"\n", 0o600)
	server := writeFakeAppServerScript(t, t.TempDir(), "codex", fmt.Sprintf(`
while IFS= read -r line; do
  case "$line" in
    *'"method":"initialize"'*) printf '%%s\n' '{"id":1,"result":{}}' ;;
    *'"method":"hooks/list"'*)
      /bin/mv %q %q || exit 1
      /bin/cat %q
      ;;
  esac
done
`, staged, path, respPath))
	report := ProbeHostHookTrust(context.Background(), HostCodex, server, profile, nil)
	if !report.Evaluated || report.Source != "app_server" || report.TotalManaged != 1 ||
		report.TrustedCount != 1 || report.NeedsTrust() || report.Entries[0].Command != updated {
		t.Fatalf("expected only the newly synced trusted hook, got %+v", report)
	}
}

func TestSafeReadPrivateFile(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	dir := filepath.Join(root, "private")
	good := filepath.Join(dir, "good.json")
	putFile(t, good, `{"ok":true}`, 0o600)
	got, info, err := SafeReadPrivateFile(good, 1024)
	mustSucceed(t, err)
	if string(got) != `{"ok":true}` || info.Mode().Perm() != 0o600 {
		t.Fatalf("unexpected read result: %q, mode=%o", got, info.Mode().Perm())
	}
	symFile := workspaceTestLink(t, good, filepath.Join(dir, "symlink"))
	symDir := workspaceTestLink(t, dir, filepath.Join(root, "linked-dir"))
	hard := filepath.Join(dir, "hard")
	putFile(t, hard, "secret", 0o600)
	mustSucceed(t, os.Link(hard, hard+"-link"))
	for _, mode := range []os.FileMode{0o640, 0o644} {
		path := filepath.Join(dir, fmt.Sprint(mode))
		putFile(t, path, "secret", 0o600)
		mustSucceed(t, os.Chmod(path, mode))
	}
	wide := filepath.Join(root, "wide", "binding.json")
	putFile(t, wide, "{}", 0o600)
	mustSucceed(t, os.Chmod(filepath.Dir(wide), 0o775))
	t.Cleanup(func() { _ = os.Chmod(filepath.Dir(wide), 0o700) })
	for _, tc := range []struct {
		name, path, diagnostic string
		limit                  int64
	}{
		{"leaf symlink", symFile, "", 1024},
		{"parent symlink", filepath.Join(symDir, filepath.Base(good)), "", 1024},
		{"hard link", hard, "", 1024},
		{"0640", filepath.Join(dir, fmt.Sprint(os.FileMode(0o640))), "", 1024},
		{"0644", filepath.Join(dir, fmt.Sprint(os.FileMode(0o644))), "", 1024},
		{"too large", good, "", 4},
		{"writable parent", wide, "chmod 700", 1024},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, _, err := SafeReadPrivateFile(tc.path, tc.limit); err == nil || !strings.Contains(err.Error(), tc.diagnostic) {
				t.Fatalf("read %s (limit %d) returned %v, want rejection with %q", tc.path, tc.limit, err, tc.diagnostic)
			}
		})
	}
}
