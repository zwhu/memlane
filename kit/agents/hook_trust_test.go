package agents

import (
	"context"
	"encoding/json"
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
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("#!/bin/sh\n"+body+"\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestProbeHostHookTrustAppServerCodexAndTraeX(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	binDir := filepath.Join(root, "bin")

	codexProfile := filepath.Join(root, ".codex")
	if err := os.MkdirAll(codexProfile, 0o700); err != nil {
		t.Fatal(err)
	}
	codexHooksPath := filepath.Join(codexProfile, "hooks.json")
	codexHooksContent := `{
  "hooks": {
    "SessionStart": [{"_memlane_managed":"memlane-hook","hooks":[{"type":"command","command":"'/bin/memlane' hook codex SessionStart --gateway-url 'http://127.0.0.1:18174' --key-file '/tmp/k'","_memlane_managed":"memlane-hook"}]}],
    "UserPromptSubmit": [{"_memlane_managed":"memlane-hook","hooks":[{"type":"command","command":"'/bin/memlane' hook codex UserPromptSubmit --gateway-url 'http://127.0.0.1:18174' --key-file '/tmp/k'","_memlane_managed":"memlane-hook"}]}],
    "PostToolUse": [{"_memlane_managed":"memlane-hook","hooks":[{"type":"command","command":"'/bin/memlane' hook codex PostToolUse --gateway-url 'http://127.0.0.1:18174' --key-file '/tmp/k'","_memlane_managed":"memlane-hook"}]}],
    "PostToolUseFailure": [{"_memlane_managed":"memlane-hook","hooks":[{"type":"command","command":"'/bin/memlane' hook codex PostToolUseFailure --gateway-url 'http://127.0.0.1:18174' --key-file '/tmp/k'","_memlane_managed":"memlane-hook"}]}],
    "Stop": [{"_memlane_managed":"memlane-hook","hooks":[{"type":"command","command":"'/bin/memlane' hook codex Stop --gateway-url 'http://127.0.0.1:18174' --key-file '/tmp/k'","_memlane_managed":"memlane-hook"}]}],
    "PreCompact": [{"_memlane_managed":"memlane-hook","hooks":[{"type":"command","command":"'/bin/memlane' hook codex PreCompact --gateway-url 'http://127.0.0.1:18174' --key-file '/tmp/k'","_memlane_managed":"memlane-hook"}]}],
    "SessionEnd": [{"_memlane_managed":"memlane-hook","hooks":[{"type":"command","command":"'/bin/memlane' hook codex SessionEnd --gateway-url 'http://127.0.0.1:18174' --key-file '/tmp/k'","_memlane_managed":"memlane-hook"}]}]
  }
}`
	if err := os.WriteFile(codexHooksPath, []byte(codexHooksContent), 0o600); err != nil {
		t.Fatal(err)
	}
	codexTOMLPath := filepath.Join(codexProfile, "config.toml")
	codexTOMLContent := "model = \"gpt-5.4\"\n"
	if err := os.WriteFile(codexTOMLPath, []byte(codexTOMLContent), 0o600); err != nil {
		t.Fatal(err)
	}

	codexResponse, err := json.Marshal(map[string]any{
		"id": 2,
		"result": map[string]any{
			"data": []any{
				map[string]any{
					"cwd": "/tmp",
					"hooks": []any{
						// System/third-party hook must be ignored.
						map[string]any{
							"key":         "/Library/CorpLink/resources:pre_tool_use:0:0",
							"eventName":   "preToolUse",
							"command":     "'/Library/CorpLink/resources/corplink-bridge' hook --agent 'codex' --event 'PreToolUse'",
							"sourcePath":  "/Library/CorpLink/resources",
							"enabled":     true,
							"trustStatus": "untrusted",
						},
						// Third-party hook inside the same hooks.json must also be ignored.
						map[string]any{
							"key":         codexHooksPath + ":stop:1:0",
							"eventName":   "stop",
							"command":     "/opt/flux/flux-hook stop",
							"sourcePath":  codexHooksPath,
							"enabled":     true,
							"trustStatus": "untrusted",
						},
						// 1 trusted + 3 untrusted + 2 modified + 1 disabled (trusted but enabled=false).
						map[string]any{
							"key":         codexHooksPath + ":session_start:0:0",
							"eventName":   "sessionStart",
							"command":     "'/bin/memlane' hook codex SessionStart --gateway-url 'http://127.0.0.1:18174' --key-file '/tmp/k'",
							"sourcePath":  codexHooksPath,
							"enabled":     true,
							"trustStatus": "trusted",
						},
						map[string]any{
							"key":         codexHooksPath + ":user_prompt_submit:0:0",
							"eventName":   "userPromptSubmit",
							"command":     "'/bin/memlane' hook codex UserPromptSubmit --gateway-url 'http://127.0.0.1:18174' --key-file '/tmp/k'",
							"sourcePath":  codexHooksPath,
							"enabled":     true,
							"trustStatus": "untrusted",
						},
						map[string]any{
							"key":         codexHooksPath + ":post_tool_use:0:0",
							"eventName":   "postToolUse",
							"command":     "'/bin/memlane' hook codex PostToolUse --gateway-url 'http://127.0.0.1:18174' --key-file '/tmp/k'",
							"sourcePath":  codexHooksPath,
							"enabled":     true,
							"trustStatus": "untrusted",
						},
						map[string]any{
							"key":         codexHooksPath + ":post_tool_use_failure:0:0",
							"eventName":   "postToolUseFailure",
							"command":     "'/bin/memlane' hook codex PostToolUseFailure --gateway-url 'http://127.0.0.1:18174' --key-file '/tmp/k'",
							"sourcePath":  codexHooksPath,
							"enabled":     true,
							"trustStatus": "untrusted",
						},
						map[string]any{
							"key":         codexHooksPath + ":stop:0:0",
							"eventName":   "stop",
							"command":     "'/bin/memlane' hook codex Stop --gateway-url 'http://127.0.0.1:18174' --key-file '/tmp/k'",
							"sourcePath":  codexHooksPath,
							"enabled":     true,
							"trustStatus": "modified",
						},
						map[string]any{
							"key":         codexHooksPath + ":pre_compact:0:0",
							"eventName":   "preCompact",
							"command":     "'/bin/memlane' hook codex PreCompact --gateway-url 'http://127.0.0.1:18174' --key-file '/tmp/k'",
							"sourcePath":  codexHooksPath,
							"enabled":     false,
							"trustStatus": "modified",
						},
						map[string]any{
							"key":         codexHooksPath + ":session_end:0:0",
							"eventName":   "sessionEnd",
							"command":     "'/bin/memlane' hook codex SessionEnd --gateway-url 'http://127.0.0.1:18174' --key-file '/tmp/k'",
							"sourcePath":  codexHooksPath,
							"enabled":     false,
							"trustStatus": "trusted",
						},
					},
				},
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	codexRespFile := filepath.Join(root, "codex_resp.json")
	if err := os.WriteFile(codexRespFile, codexResponse, 0o600); err != nil {
		t.Fatal(err)
	}

	codexScript := fmt.Sprintf(`
if [ "$1" != "app-server" ]; then exit 2; fi
if [ "$CODEX_HOME" != %q ]; then exit 3; fi
if [ -n "$TRAE_HOME" ] || [ -n "$TRAECLI_HOME" ]; then exit 4; fi
while IFS= read -r line; do
  case "$line" in
    *'"method":"initialize"'*)
      printf '%%s\n' '{"method":"remoteControl/status/changed","params":{}}'
      printf '%%s\n' '{"id":1,"result":{"codexHome":"%s"}}'
      ;;
    *'"method":"hooks/list"'*)
      IFS= read -r resp < %q
      printf '%%s\n' "$resp"
      ;;
  esac
done
`, codexProfile, codexProfile, codexRespFile)
	codexBin := writeFakeAppServerScript(t, binDir, "codex", codexScript)

	report := ProbeHostHookTrust(context.Background(), HostCodex, codexBin, codexProfile, []string{codexHooksPath})
	if !report.Evaluated || report.Source != "app_server" || !report.NeedsTrust() {
		t.Fatalf("unexpected codex trust report: %+v", report)
	}
	if report.TotalManaged != 7 || report.TrustedCount != 1 || report.UntrustedCount != 3 || report.ModifiedCount != 2 || report.DisabledCount != 1 {
		t.Fatalf("unexpected codex counts: total=%d trusted=%d untrusted=%d modified=%d disabled=%d",
			report.TotalManaged, report.TrustedCount, report.UntrustedCount, report.ModifiedCount, report.DisabledCount)
	}
	wantEvents := []string{"UserPromptSubmit", "PostToolUse", "PostToolUseFailure", "Stop", "PreCompact", "SessionEnd"}
	if !slices.Equal(report.UntrustedEvents, wantEvents) {
		t.Fatalf("UntrustedEvents = %v, want %v", report.UntrustedEvents, wantEvents)
	}
	// Strictly read-only check: config files must remain untouched byte-for-byte.
	if got, err := os.ReadFile(codexHooksPath); err != nil || string(got) != codexHooksContent {
		t.Fatalf("hooks.json was mutated during probe")
	}
	if got, err := os.ReadFile(codexTOMLPath); err != nil || string(got) != codexTOMLContent {
		t.Fatalf("config.toml was mutated during probe")
	}

	// Verify TRAE CLI receives TRAE_HOME (and never TRAECLI_HOME) and handles all-trusted cleanly.
	traeProfile := filepath.Join(root, ".trae")
	traeHooksPath := filepath.Join(traeProfile, "cli", "hooks.json")
	if err := os.MkdirAll(filepath.Dir(traeHooksPath), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(traeHooksPath, []byte(`{"hooks":{"Stop":[{"_memlane_managed":"memlane-hook","hooks":[{"type":"command","command":"'/bin/memlane' hook traex Stop --gateway-url 'http://127.0.0.1:18174' --key-file '/tmp/k'","_memlane_managed":"memlane-hook"}]}]}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	traeResp, _ := json.Marshal(map[string]any{
		"id": 2,
		"result": map[string]any{
			"data": []any{
				map[string]any{
					"hooks": []any{
						map[string]any{
							"key":         traeHooksPath + ":stop:0:0",
							"eventName":   "stop",
							"command":     "'/bin/memlane' hook traex Stop --gateway-url 'http://127.0.0.1:18174' --key-file '/tmp/k'",
							"sourcePath":  traeHooksPath,
							"enabled":     true,
							"trustStatus": "trusted",
						},
					},
				},
			},
		},
	})
	traeRespFile := filepath.Join(root, "trae_resp.json")
	if err := os.WriteFile(traeRespFile, traeResp, 0o600); err != nil {
		t.Fatal(err)
	}
	traeScript := fmt.Sprintf(`
if [ "$1" != "app-server" ]; then exit 2; fi
if [ "$TRAE_HOME" != %q ]; then exit 3; fi
if [ -n "$TRAECLI_HOME" ] || [ -n "$CODEX_HOME" ]; then exit 4; fi
while IFS= read -r line; do
  case "$line" in
    *'"method":"initialize"'*) printf '%%s\n' '{"id":1,"result":{}}' ;;
    *'"method":"hooks/list"'*) IFS= read -r resp < %q; printf '%%s\n' "$resp" ;;
  esac
done
`, traeProfile, traeRespFile)
	traeBin := writeFakeAppServerScript(t, binDir, "traecli", traeScript)

	traeReport := ProbeHostHookTrust(context.Background(), HostTraeX, traeBin, traeProfile, nil)
	if !traeReport.Evaluated || traeReport.Source != "app_server" || traeReport.NeedsTrust() ||
		traeReport.TotalManaged != 1 || traeReport.TrustedCount != 1 {
		t.Fatalf("unexpected trusted traex report: %+v", traeReport)
	}
}

func TestProbeHostHookTrustAppServerTimeoutKillsProcessGroup(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	profile := filepath.Join(root, ".codex")
	if err := os.MkdirAll(profile, 0o700); err != nil {
		t.Fatal(err)
	}
	hooksPath := filepath.Join(profile, "hooks.json")
	if err := os.WriteFile(hooksPath, []byte(`{"hooks":{"Stop":[{"_memlane_managed":"memlane-hook","hooks":[{"type":"command","command":"/bin/memlane hook codex Stop --gateway-url http://127.0.0.1:18174 --key-file /tmp/k"}]}]}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	pidFile := filepath.Join(root, "child.pid")
	hangBin := writeFakeAppServerScript(t, filepath.Join(root, "bin"), "codex", fmt.Sprintf(`
sleep 30 &
echo $! > %q
wait
`, pidFile))

	ctx, cancel := context.WithTimeout(context.Background(), 250*time.Millisecond)
	defer cancel()
	start := time.Now()
	report := ProbeHostHookTrust(ctx, HostCodex, hangBin, profile, []string{hooksPath})
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("probe took %v, exceeded context timeout", elapsed)
	}
	if report.Source != "none" || report.NeedsTrust() {
		t.Fatalf("expected conservative none fallback without [hooks.state], got %+v", report)
	}
	if rawPID, err := os.ReadFile(pidFile); err == nil {
		if pid, convErr := strconv.Atoi(strings.TrimSpace(string(rawPID))); convErr == nil && pid > 0 {
			deadline := time.Now().Add(time.Second)
			for time.Now().Before(deadline) {
				if err := syscall.Kill(pid, 0); err != nil {
					return
				}
				time.Sleep(20 * time.Millisecond)
			}
			_ = syscall.Kill(pid, syscall.SIGKILL)
			t.Fatalf("child process %d survived app-server probe cleanup", pid)
		}
	}
}

func TestProbeHostHookTrustTOMLFallback(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	profile := filepath.Join(root, ".trae")
	hooksPath := filepath.Join(profile, "cli", "hooks.json")
	if err := os.MkdirAll(filepath.Dir(hooksPath), 0o700); err != nil {
		t.Fatal(err)
	}
	hooksDoc := `{
  "hooks": {
    "SessionStart": [{"_memlane_managed":"memlane-hook","hooks":[{"type":"command","command":"'/bin/memlane' hook traex SessionStart --gateway-url 'http://127.0.0.1:18174' --key-file '/tmp/k'"}]}],
    "UserPromptSubmit": [{"_memlane_managed":"memlane-hook","hooks":[{"type":"command","command":"'/bin/memlane' hook traex UserPromptSubmit --gateway-url 'http://127.0.0.1:18174' --key-file '/tmp/k'"}]}],
    "PostToolUse": [{"_memlane_managed":"memlane-hook","hooks":[{"type":"command","command":"'/bin/memlane' hook traex PostToolUse --gateway-url 'http://127.0.0.1:18174' --key-file '/tmp/k'"}]}],
    "Stop": [{"_memlane_managed":"memlane-hook","hooks":[{"type":"command","command":"'/bin/memlane' hook traex Stop --gateway-url 'http://127.0.0.1:18174' --key-file '/tmp/k'"}]}]
  }
}`
	if err := os.WriteFile(hooksPath, []byte(hooksDoc), 0o600); err != nil {
		t.Fatal(err)
	}
	stubBin := writeFakeAppServerScript(t, filepath.Join(root, "bin"), "traecli", "exit 0")

	// 1. Without [hooks.state], fallback is conservative and returns Source="none".
	tomlPath := filepath.Join(profile, "traecli.toml")
	if err := os.WriteFile(tomlPath, []byte("model = \"doubao-seed-code\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	noneReport := ProbeHostHookTrust(context.Background(), HostTraeX, stubBin, profile, []string{hooksPath})
	if noneReport.Evaluated || noneReport.Source != "none" || noneReport.NeedsTrust() {
		t.Fatalf("expected conservative none report without [hooks.state], got %+v", noneReport)
	}

	// 2. With [hooks.state]: 1 trusted, 1 disabled (enabled=false), 1 missing trusted_hash, 1 absent from table.
	canonHooks := canonicalHookPath(hooksPath)
	tomlWithState := fmt.Sprintf(`
[hooks.state.%q]
enabled = true
trusted_hash = "sha256:aaa111"

[hooks.state.%q]
enabled = false
trusted_hash = "sha256:bbb222"

[hooks.state.%q]
enabled = true
`, canonHooks+":session_start:0:0", canonHooks+":user_prompt_submit:0:0", canonHooks+":post_tool_use:0:0")
	if err := os.WriteFile(tomlPath, []byte(tomlWithState), 0o600); err != nil {
		t.Fatal(err)
	}
	fallbackReport := ProbeHostHookTrust(context.Background(), HostTraeX, stubBin, profile, []string{hooksPath})
	if !fallbackReport.Evaluated || fallbackReport.Source != "toml_fallback" || !fallbackReport.NeedsTrust() {
		t.Fatalf("unexpected toml fallback report: %+v", fallbackReport)
	}
	if fallbackReport.TotalManaged != 4 || fallbackReport.TrustedCount != 1 || fallbackReport.UntrustedCount != 2 || fallbackReport.DisabledCount != 1 {
		t.Fatalf("unexpected fallback counts: total=%d trusted=%d untrusted=%d disabled=%d",
			fallbackReport.TotalManaged, fallbackReport.TrustedCount, fallbackReport.UntrustedCount, fallbackReport.DisabledCount)
	}

	// 3. When all 4 entries have trusted_hash and enabled=true, fallback reports all trusted.
	tomlAllTrusted := fmt.Sprintf(`
[hooks.state.%q]
enabled = true
trusted_hash = "sha256:aaa111"

[hooks.state.%q]
enabled = true
trusted_hash = "sha256:bbb222"

[hooks.state.%q]
enabled = true
trusted_hash = "sha256:ccc333"

[hooks.state.%q]
enabled = true
trusted_hash = "sha256:ddd444"
`, canonHooks+":session_start:0:0", canonHooks+":user_prompt_submit:0:0", canonHooks+":post_tool_use:0:0", canonHooks+":stop:0:0")
	if err := os.WriteFile(tomlPath, []byte(tomlAllTrusted), 0o600); err != nil {
		t.Fatal(err)
	}
	trustedReport := ProbeHostHookTrust(context.Background(), HostTraeX, stubBin, profile, []string{hooksPath})
	if !trustedReport.Evaluated || trustedReport.Source != "toml_fallback" || trustedReport.NeedsTrust() || trustedReport.TrustedCount != 4 {
		t.Fatalf("expected all-trusted fallback report, got %+v", trustedReport)
	}
}

func TestProbeHostHookTrustIgnoresThirdPartyOnlyHooks(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	profile := filepath.Join(root, ".codex")
	if err := os.MkdirAll(profile, 0o700); err != nil {
		t.Fatal(err)
	}
	hooksPath := filepath.Join(profile, "hooks.json")
	thirdPartyHooks := `{
  "hooks": {
    "Stop": [{"hooks":[{"type":"command","command":"/opt/flux/flux-hook stop"}]}],
    "SessionStart": [{"hooks":[{"type":"command","command":"/usr/local/bin/other-tool start"}]}]
  }
}`
	if err := os.WriteFile(hooksPath, []byte(thirdPartyHooks), 0o600); err != nil {
		t.Fatal(err)
	}
	canonHooks := canonicalHookPath(hooksPath)
	tomlPath := filepath.Join(profile, "config.toml")
	tomlWithUntrustedThirdParty := fmt.Sprintf(`
[hooks.state.%q]
enabled = false

[hooks.state.%q]
enabled = true
`, canonHooks+":stop:0:0", canonHooks+":session_start:0:0")
	if err := os.WriteFile(tomlPath, []byte(tomlWithUntrustedThirdParty), 0o600); err != nil {
		t.Fatal(err)
	}

	if HasManagedHostHooks(HostCodex, profile, []string{hooksPath}) {
		t.Fatalf("HasManagedHostHooks must be false for third-party-only hooks.json")
	}

	// 1. Working app-server returns only third-party untrusted/disabled hooks -> must return
	// Evaluated:true, Source:"app_server", TotalManaged:0, NeedsTrust:false without falling into TOML.
	respRaw, err := json.Marshal(map[string]any{
		"id": 2,
		"result": map[string]any{
			"data": []any{
				map[string]any{
					"hooks": []any{
						map[string]any{
							"key":         hooksPath + ":stop:0:0",
							"eventName":   "stop",
							"command":     "/opt/flux/flux-hook stop",
							"sourcePath":  hooksPath,
							"enabled":     false,
							"trustStatus": "untrusted",
						},
					},
				},
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	respFile := filepath.Join(root, "third_party_resp.json")
	if err := os.WriteFile(respFile, respRaw, 0o600); err != nil {
		t.Fatal(err)
	}
	codexBin := writeFakeAppServerScript(t, filepath.Join(root, "bin"), "codex", fmt.Sprintf(`
if [ "$1" != "app-server" ]; then exit 2; fi
while IFS= read -r line; do
  case "$line" in
    *'"method":"initialize"'*) printf '%%s\n' '{"id":1,"result":{}}' ;;
    *'"method":"hooks/list"'*) IFS= read -r resp < %q; printf '%%s\n' "$resp" ;;
  esac
done
`, respFile))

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

func TestProbeHostHookTrustAppServerGracefulExitOnStdinEOF(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	profile := filepath.Join(root, ".codex")
	if err := os.MkdirAll(profile, 0o700); err != nil {
		t.Fatal(err)
	}
	hooksPath := filepath.Join(profile, "hooks.json")
	if err := os.WriteFile(hooksPath, []byte(`{"hooks":{"Stop":[{"_memlane_managed":"memlane-hook","hooks":[{"type":"command","command":"/bin/memlane hook codex Stop --gateway-url http://127.0.0.1:18174 --key-file /tmp/k"}]}]}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	respRaw, err := json.Marshal(map[string]any{
		"id": 2,
		"result": map[string]any{
			"data": []any{
				map[string]any{
					"hooks": []any{
						map[string]any{
							"key":         hooksPath + ":stop:0:0",
							"eventName":   "stop",
							"command":     "/bin/memlane hook codex Stop --gateway-url http://127.0.0.1:18174 --key-file /tmp/k",
							"sourcePath":  hooksPath,
							"enabled":     true,
							"trustStatus": "trusted",
						},
					},
				},
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	respFile := filepath.Join(root, "graceful_resp.json")
	if err := os.WriteFile(respFile, respRaw, 0o600); err != nil {
		t.Fatal(err)
	}
	arg0Dir := filepath.Join(profile, "tmp", "arg0-test")
	cleanMarker := filepath.Join(root, "clean_exit.txt")
	// Simulates codex/traecli creating tmp/arg0*/.lock and cleaning it on stdin EOF.
	// A zero-wait SIGKILL would abort before sleep+cleanup could run.
	gracefulBin := writeFakeAppServerScript(t, filepath.Join(root, "bin"), "codex", fmt.Sprintf(`
if [ "$1" != "app-server" ]; then exit 2; fi
mkdir -p %q
touch %q
while IFS= read -r line; do
  case "$line" in
    *'"method":"initialize"'*) printf '%%s\n' '{"id":1,"result":{}}' ;;
    *'"method":"hooks/list"'*) IFS= read -r resp < %q; printf '%%s\n' "$resp" ;;
  esac
done
sleep 0.05
rm -rf %q
printf 'clean_exit\n' > %q
`, arg0Dir, filepath.Join(arg0Dir, ".lock"), respFile, arg0Dir, cleanMarker))

	report := ProbeHostHookTrust(context.Background(), HostCodex, gracefulBin, profile, []string{hooksPath})
	if !report.Evaluated || report.Source != "app_server" || report.NeedsTrust() || report.TrustedCount != 1 {
		t.Fatalf("unexpected graceful report: %+v", report)
	}
	markerBytes, err := os.ReadFile(cleanMarker)
	if err != nil || strings.TrimSpace(string(markerBytes)) != "clean_exit" {
		t.Fatalf("child did not complete graceful stdin-EOF shutdown (received premature SIGKILL?): err=%v content=%q", err, string(markerBytes))
	}
	if _, err := os.Stat(arg0Dir); !os.IsNotExist(err) {
		t.Fatalf("temporary arg0 directory was leaked: stat err=%v", err)
	}
}

func TestProbeHostHookTrustAppServerKillsProcessIgnoringStdinEOF(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	profile := filepath.Join(root, ".codex")
	if err := os.MkdirAll(profile, 0o700); err != nil {
		t.Fatal(err)
	}
	hooksPath := filepath.Join(profile, "hooks.json")
	if err := os.WriteFile(hooksPath, []byte(`{"hooks":{"Stop":[{"_memlane_managed":"memlane-hook","hooks":[{"type":"command","command":"/bin/memlane hook codex Stop --gateway-url http://127.0.0.1:18174 --key-file /tmp/k"}]}]}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	respRaw, err := json.Marshal(map[string]any{
		"id": 2,
		"result": map[string]any{
			"data": []any{
				map[string]any{
					"hooks": []any{
						map[string]any{
							"key":         hooksPath + ":stop:0:0",
							"eventName":   "stop",
							"command":     "/bin/memlane hook codex Stop --gateway-url http://127.0.0.1:18174 --key-file /tmp/k",
							"sourcePath":  hooksPath,
							"enabled":     true,
							"trustStatus": "untrusted",
						},
					},
				},
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	respFile := filepath.Join(root, "hang_after_reply_resp.json")
	if err := os.WriteFile(respFile, respRaw, 0o600); err != nil {
		t.Fatal(err)
	}
	pidFile := filepath.Join(root, "stuck_child.pid")
	stuckBin := writeFakeAppServerScript(t, filepath.Join(root, "bin"), "codex", fmt.Sprintf(`
if [ "$1" != "app-server" ]; then exit 2; fi
while IFS= read -r line; do
  case "$line" in
    *'"method":"initialize"'*) printf '%%s\n' '{"id":1,"result":{}}' ;;
    *'"method":"hooks/list"'*)
      IFS= read -r resp < %q
      printf '%%s\n' "$resp"
      sleep 30 &
      echo $! > %q
      wait
      ;;
  esac
done
`, respFile, pidFile))

	start := time.Now()
	report := ProbeHostHookTrust(context.Background(), HostCodex, stuckBin, profile, []string{hooksPath})
	if elapsed := time.Since(start); elapsed >= defaultHookTrustProbeTimeout-500*time.Millisecond {
		t.Fatalf("probe took %v waiting on stuck process after reply (expected graceful kill well before %v)", elapsed, defaultHookTrustProbeTimeout)
	}
	if !report.Evaluated || report.Source != "app_server" || !report.NeedsTrust() {
		t.Fatalf("unexpected report from stuck-after-reply child: %+v", report)
	}
	rawPID, err := os.ReadFile(pidFile)
	if err != nil {
		t.Fatalf("expected child pid file: %v", err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(rawPID)))
	if err != nil || pid <= 0 {
		t.Fatalf("invalid child pid %q: %v", string(rawPID), err)
	}
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		if err := syscall.Kill(pid, 0); err != nil {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	_ = syscall.Kill(pid, syscall.SIGKILL)
	t.Fatalf("stuck child process %d survived graceful-timeout SIGKILL escalation", pid)
}

func TestProbeHostHookTrustAppServerTimeoutWatchdogRace(t *testing.T) {
	// Intentionally not t.Parallel so concurrent process-spawn stress does not
	// starve other parallel tests' macOS execve latency under -race.
	root := t.TempDir()
	profile := filepath.Join(root, ".codex")
	if err := os.MkdirAll(profile, 0o700); err != nil {
		t.Fatal(err)
	}
	hooksPath := filepath.Join(profile, "hooks.json")
	if err := os.WriteFile(hooksPath, []byte(`{"hooks":{"Stop":[{"_memlane_managed":"memlane-hook","hooks":[{"type":"command","command":"/bin/memlane hook codex Stop --gateway-url http://127.0.0.1:18174 --key-file /tmp/k"}]}]}}`), 0o600); err != nil {
		t.Fatal(err)
	}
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
		if err := os.WriteFile(file, []byte("test-key"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	insecure := filepath.Join(dir, "insecure.key")
	empty := filepath.Join(dir, "empty.key")
	oversized := filepath.Join(dir, "oversized.key")
	whitespace := filepath.Join(dir, "whitespace.key")
	nonASCII := filepath.Join(dir, "non-ascii.key")
	control := filepath.Join(dir, "control.key")
	if err := os.WriteFile(insecure, []byte("test-key"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(insecure, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(empty, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(oversized, []byte(strings.Repeat("x", 4097)), 0o600); err != nil {
		t.Fatal(err)
	}
	for path, content := range map[string]string{whitespace: "\n", nonASCII: "clé", control: "test\tkey"} {
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	missing := filepath.Join(dir, "missing.key")
	keyLink := filepath.Join(dir, "linked.key")
	dirLink := filepath.Join(t.TempDir(), "linked-dir")
	dangling := filepath.Join(dir, "dangling.key")
	for link, target := range map[string]string{keyLink: key, dirLink: dir, dangling: missing} {
		if err := os.Symlink(target, link); err != nil {
			t.Fatal(err)
		}
	}
	hardLink := filepath.Join(dir, "hard-link.key")
	if err := os.Link(key, hardLink); err != nil {
		t.Fatal(err)
	}
	fifo := filepath.Join(dir, "key.fifo")
	if err := syscall.Mkfifo(fifo, 0o600); err != nil {
		t.Fatal(err)
	}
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
			if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
				t.Fatal(err)
			}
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
			respFile := filepath.Join(profile, "response.json")
			executable := writeFakeAppServerScript(t, profile, "trust-host", fmt.Sprintf(`
while IFS= read -r line; do
  case "$line" in
    *'"method":"initialize"'*) printf '%%s\n' '{"id":1,"result":{}}' ;;
    *'"method":"hooks/list"'*) IFS= read -r resp < %q; printf '%%s\n' "$resp" ;;
  esac
done
`, respFile))
			for _, installed := range []bool{true, false} {
				commands := slices.Clone(users)
				if installed {
					commands = append(commands, managed...)
				}
				var rows, rpc []map[string]any
				for i, cmd := range commands {
					row := map[string]any{"type": "command", "command": cmd}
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
				writeJSON := func(path string, body any) {
					t.Helper()
					raw, err := json.Marshal(body)
					if err != nil {
						t.Fatal(err)
					}
					putFile(t, path, string(raw)+"\n", 0o600)
				}
				writeJSON(path, map[string]any{"hooks": map[string]any{"Stop": []any{
					map[string]any{"_memlane_managed": "memlane-hook", "hooks": rows},
				}}})
				writeJSON(respFile, map[string]any{"id": 2, "result": map[string]any{"hooks": rpc}})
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
	raw, err := json.Marshal(map[string]any{"id": 2, "result": map[string]any{"hooks": items}})
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	response := filepath.Join(dir, "response.json")
	putFile(t, response, string(raw)+"\n", 0o600)
	return writeFakeAppServerScript(t, dir, "trust-host", fmt.Sprintf(`
while IFS= read -r line; do
  case "$line" in
    *'"method":"initialize"'*) printf '%%s\n' '{"id":1,"result":{}}' ;;
    *'"method":"hooks/list"'*) IFS= read -r resp < %q; printf '%%s\n' "$resp" ;;
  esac
done
`, response))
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
	if err := os.Mkdir(child, 0o700); err != nil {
		t.Fatal(err)
	}
	for name, target := range map[string]string{
		"linked-dir": child,
		"alias":      binary,
		"dangling":   filepath.Join(root, "missing", "child"),
	} {
		if err := os.Symlink(target, filepath.Join(root, name)); err != nil {
			t.Fatal(err)
		}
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
	privDir := filepath.Join(root, "private")
	if err := os.MkdirAll(privDir, 0o700); err != nil {
		t.Fatal(err)
	}
	good := filepath.Join(privDir, "good.json")
	if err := os.WriteFile(good, []byte(`{"ok":true}`), 0o600); err != nil {
		t.Fatal(err)
	}

	got, info, err := SafeReadPrivateFile(good, 1024)
	if err != nil {
		t.Fatalf("SafeReadPrivateFile(good) failed: %v", err)
	}
	if string(got) != `{"ok":true}` || info.Mode().Perm() != 0o600 {
		t.Fatalf("unexpected read result: %q, mode=%o", string(got), info.Mode().Perm())
	}

	// Reject symlink file.
	symFile := filepath.Join(privDir, "sym.json")
	if err := os.Symlink(good, symFile); err != nil {
		t.Fatal(err)
	}
	if _, _, err := SafeReadPrivateFile(symFile, 1024); err == nil {
		t.Fatal("expected symlink file to be rejected")
	}

	// Reject symlink parent directory.
	symDir := filepath.Join(root, "symdir")
	if err := os.Symlink(privDir, symDir); err != nil {
		t.Fatal(err)
	}
	if _, _, err := SafeReadPrivateFile(filepath.Join(symDir, "good.json"), 1024); err == nil {
		t.Fatal("expected symlink parent directory to be rejected")
	}

	// Reject 0644 and 0640 permissions.
	for _, perm := range []os.FileMode{0o644, 0o640} {
		badPerm := filepath.Join(privDir, fmt.Sprintf("perm-%o.json", perm))
		if err := os.WriteFile(badPerm, []byte("secret"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(badPerm, perm); err != nil {
			t.Fatal(err)
		}
		if _, _, err := SafeReadPrivateFile(badPerm, 1024); err == nil {
			t.Fatalf("expected perm %04o to be rejected", perm)
		}
	}

	// Reject hardlink (nlink > 1).
	hardTarget := filepath.Join(privDir, "hard-target.json")
	hardLink := filepath.Join(privDir, "hard-link.json")
	if err := os.WriteFile(hardTarget, []byte("secret"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(hardTarget, hardLink); err != nil {
		t.Fatal(err)
	}
	if _, _, err := SafeReadPrivateFile(hardTarget, 1024); err == nil {
		t.Fatal("expected hardlinked file (nlink>1) to be rejected")
	}

	// Reject oversized file.
	if _, _, err := SafeReadPrivateFile(good, 4); err == nil {
		t.Fatal("expected oversized file to be rejected")
	}

	// Reject group/world-writable parent directory with actionable chmod 700 hint.
	wideDir := filepath.Join(root, "wide")
	if err := os.MkdirAll(wideDir, 0o700); err != nil {
		t.Fatal(err)
	}
	wideFile := filepath.Join(wideDir, "binding.json")
	if err := os.WriteFile(wideFile, []byte(`{}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(wideDir, 0o775); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(wideDir, 0o700) })
	_, _, err = SafeReadPrivateFile(wideFile, 1024)
	if err == nil || !strings.Contains(err.Error(), "chmod 700") {
		t.Fatalf("expected group-writable parent dir error with chmod 700 hint, got: %v", err)
	}
}
