package hooks

import "testing"

func TestCaptureFilterExplicitPathSurvivesPatchLikeReturn(t *testing.T) {
	const patch = "*** Begin Patch\n*** Update File: safe.go\n@@\n-before\n+after\n*** End Patch"
	for _, tc := range []struct {
		key, pathKey, path, rule string
		body                     any
	}{
		{"result", "file_path", ".env", ".env", patch},
		{"method_return_value", "path", "~/.ssh/id_rsa", "id_rsa", map[string]any{"output": patch}},
	} {
		t.Run(tc.key, func(t *testing.T) {
			got := EvaluateCaptureFilter(CaptureFilterInput{Host: HostCodex, Kind: "capture_trace", Content: map[string]any{
				"origin_function": "Read", tc.pathKey: tc.path, tc.key: tc.body,
			}})
			reject(t, !got.Blocked || got.Rule != tc.rule || got.Source != "tool_path", "explicit path rule was bypassed: %+v", got)
		})
	}
}

func TestCaptureFilterChecksEveryInputContainer(t *testing.T) {
	for _, key := range []string{"tool_input", "params", "arguments", "args", "input"} {
		fields := map[string]any{"origin_function": "Read", "method_params": map[string]any{"path": "README.md"},
			key: map[string]any{"target_file": ".env"}, "result": "first line\nsecond line"}
		got := EvaluateCaptureFilter(CaptureFilterInput{Kind: "capture_trace", Content: fields})
		if !got.Blocked || got.Source != "tool_path" || got.Category != "sensitive_path" {
			t.Errorf("%s: %+v", key, got)
		}
	}
}

func TestCaptureFilterNormalizesTopLevelPatchAndPathAliases(t *testing.T) {
	const patch = "*** Begin Patch\n*** Update File: .env\n@@\n-old\n+new\n*** End Patch"
	for _, key := range []string{"command", "cmd", "CommandLine", "patch", "diff", "input"} {
		got := EvaluateCaptureFilter(CaptureFilterInput{Kind: "capture_trace", Content: map[string]any{"origin_function": "apply_patch", key: patch}})
		if !got.Blocked || got.Category != "sensitive_path" || got.Source != "tool_path" {
			t.Errorf("%s: %+v", key, got)
		}
	}
	for _, key := range []string{"filePath", "File_Path", "FILE-PATH"} {
		for _, fields := range []map[string]any{{key: ".env"}, {"Tool_Input": map[string]any{key: ".env"}}} {
			got := EvaluateCaptureFilter(CaptureFilterInput{Kind: "capture_trace", Content: fields})
			if !got.Blocked || got.Source != "tool_path" {
				t.Errorf("%v: %+v", fields, got)
			}
		}
	}
}

func TestCaptureFilterChecksShellCommandsAroundBenignPatch(t *testing.T) {
	const patch = "apply_patch <<'EOF'\n*** Begin Patch\n*** Update File: safe.go\n@@\n+++ b/private.key\n*** End Patch\nEOF"
	for _, tc := range []struct {
		command string
		blocked bool
	}{
		{patch, false},
		{patch + " && cat .env", true},
		{patch + "\ncat .env", true},
		{"cat .env; " + patch, true},
	} {
		got := EvaluateCaptureFilter(CaptureFilterInput{Kind: "capture_trace", Content: map[string]any{
			"origin_function": "Bash", "method_params": map[string]any{"command": tc.command},
		}})
		if got.Blocked != tc.blocked || tc.blocked && got.Category != "sensitive_path" {
			t.Errorf("%q: %+v", tc.command, got)
		}
	}
}

func TestIsSensitiveCapturePath(t *testing.T) {
	blocked := []string{
		".env",
		"config/.env.production",
		"~/.aws/credentials",
		"/Users/alice/.aws/config",
		"sub/credentials",
		"credentials.json",
		".ssh/config",
		"~/.ssh/id_rsa",
		"/home/dev/.kube/config",
		".gnupg/secring.gpg",
		".npmrc",
		".pypirc",
		".netrc",
		"certs/server.pem",
		"certs/private.key",
		"config/client_secret.json",
		"deploy/secrets.yaml",
		".secrets",
		"secret",
	}
	for _, p := range blocked {
		if !IsSensitiveCapturePath(p) {
			t.Errorf("IsSensitiveCapturePath(%q) = false, want true", p)
		}
	}
	allowed := []string{
		"",
		"AGENTS.md",
		"docs/architecture/boundaries.md",
		"core/hooks/secret_scanner_test.go",
		"core/hooks/capture_filter.go",
		"docs/secrets.md",
		"pkg/auth/credentials_loader.go",
		"scripts/devtool.sh",
	}
	for _, p := range allowed {
		if IsSensitiveCapturePath(p) {
			t.Errorf("IsSensitiveCapturePath(%q) = true, want false", p)
		}
	}
}
