package gateway

import (
	"os"
	"path/filepath"
	"slices"
	"testing"
)

func TestExtractAuthorizedFileReadsHostsDeletedAndSecurity(t *testing.T) {
	root := t.TempDir()
	realRoot, err := filepath.EvalSymlinks(root)
	if err != nil {
		t.Fatalf("EvalSymlinks: %v", err)
	}
	if err := os.MkdirAll(filepath.Join(realRoot, "core", "gateway"), 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	existingFile := filepath.Join(realRoot, "core", "gateway", "hooks.go")
	if err := os.WriteFile(existingFile, []byte("package gateway\n"), 0o600); err != nil {
		t.Fatalf("write: %v", err)
	}

	// 1. Direct tools across hosts (Antigravity read_file, Codex Read, TRAE view_file, Pi read).
	cases := []struct {
		name    string
		content map[string]any
		wantRel string
	}{
		{
			name: "antigravity read_file absolute",
			content: map[string]any{
				"origin_function": "read_file",
				"status":          "success",
				"method_params":   map[string]any{"Path": existingFile},
			},
			wantRel: "core/gateway/hooks.go",
		},
		{
			name: "codex Read deleted file ENOENT allowed via deepest ancestor",
			content: map[string]any{
				"tool_name":  "Read",
				"status":     "ok",
				"tool_input": map[string]any{"file_path": filepath.Join(root, "core", "gateway", "deleted_old.go")},
			},
			wantRel: "core/gateway/deleted_old.go",
		},
		{
			name: "trae view_file relative",
			content: map[string]any{
				"tool_name": "view_file",
				"status":    "success",
				"params":    map[string]any{"target_file": "core/gateway/hooks.go"},
			},
			wantRel: "core/gateway/hooks.go",
		},
		{
			name: "shell exec_command cat",
			content: map[string]any{
				"tool_name": "exec_command",
				"status":    "success",
				"arguments": map[string]any{"command": "cat core/gateway/hooks.go | head -n 20"},
			},
			wantRel: "core/gateway/hooks.go",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := extractAuthorizedFileReads([]string{root}, root, tc.content)
			if len(got) != 1 || got[0].RelPath != tc.wantRel {
				t.Fatalf("got %+v, want [%s]", got, tc.wantRel)
			}
		})
	}

	// 2. Reject error status, escape "..", outside repo, and sensitive files (.env / *.key).
	rejected := []struct {
		name    string
		content map[string]any
	}{
		{
			name: "error status",
			content: map[string]any{
				"tool_name": "read_file",
				"status":    "error",
				"params":    map[string]any{"path": existingFile},
			},
		},
		{
			name: "non-empty error_message",
			content: map[string]any{
				"tool_name":     "read_file",
				"status":        "success",
				"error_message": "permission denied",
				"params":        map[string]any{"path": existingFile},
			},
		},
		{
			name: "parent traversal escape",
			content: map[string]any{
				"tool_name": "read_file",
				"status":    "success",
				"params":    map[string]any{"path": "../../etc/passwd"},
			},
		},
		{
			name: "sensitive .env rejected via hooks.SensitivePathRule",
			content: map[string]any{
				"tool_name": "read_file",
				"status":    "success",
				"params":    map[string]any{"path": filepath.Join(root, ".env")},
			},
		},
		{
			name: "sensitive private key rejected",
			content: map[string]any{
				"tool_name": "read_file",
				"status":    "success",
				"params":    map[string]any{"path": filepath.Join(root, "secrets", "server.key")},
			},
		},
		{
			name: "shell write redirection rejected",
			content: map[string]any{
				"tool_name": "bash",
				"status":    "success",
				"params":    map[string]any{"command": "cat core/gateway/hooks.go > out.txt"},
			},
		},
	}

	for _, tc := range rejected {
		t.Run(tc.name, func(t *testing.T) {
			got := extractAuthorizedFileReads([]string{root}, root, tc.content)
			if len(got) != 0 {
				t.Fatalf("expected 0 file reads for %s, got %+v", tc.name, got)
			}
		})
	}
}

func TestShellReadOperandsRespectWorkdirAndCommandBoundaries(t *testing.T) {
	root := t.TempDir()
	pkg := filepath.Join(root, "pkg")
	for _, tc := range []struct {
		name, command, dirKey, dir string
		want                       []string
	}{
		{"workdir", "cat x.go", "workdir", pkg, []string{"pkg/x.go"}},
		{"cwd", "cat x.go", "cwd", pkg, []string{"pkg/x.go"}},
		{"operators", "cat a.go && echo b.go || head -n 3 c.go; nl d.go | tail -n 2\ncat e.go", "", "", []string{"a.go", "d.go", "e.go"}},
		{"skipped fallback", "true || cat never.go", "", "", nil},
		{"directory change in fallback", "false || cd app; cat AGENTS.md", "", "", nil},
		{"builtin directory change in fallback", "false || builtin cd app; cat AGENTS.md", "", "", nil},
		{"prefixed directory change", "false || MODE=test ! command builtin cd app; cat AGENTS.md", "", "", nil},
		{"eval directory change", "false || eval 'cd app'; cat AGENTS.md", "", "", nil},
		{"environment change in fallback", "false || source ./setup.sh; cat AGENTS.md", "", "", nil},
		{"and list", "cat a.go && cat b.go", "", "", []string{"a.go", "b.go"}},
		{"or list", "cat a.go || cat fallback.go", "", "", []string{"a.go"}},
		{"conditional chain", "true || cat a.go | cat b.go && cat c.go; cat d.go", "", "", []string{"d.go"}},
		{"continued fallback", "true ||\n cat never.go\ncat after.go", "", "", []string{"after.go"}},
		{"quoted", "cat 'a;b|c.go' && echo b.go", "", "", []string{"a;b|c.go"}},
		{"unsafe operands", "cat \"$TARGET\"; cat a.go < input; cat b.go > output; cat safe.go", "", "", []string{"safe.go"}},
		{"outside", "cat ../../x.go", "workdir", pkg, nil},
		{"outside workdir", "cat x.go", "workdir", filepath.Dir(root), nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			params := map[string]any{"command": tc.command}
			if tc.dirKey != "" {
				params[tc.dirKey] = tc.dir
			}
			reads := extractAuthorizedFileReads([]string{root}, root, map[string]any{
				"tool_name": "exec_command", "status": "success", "arguments": params,
			})
			var paths []string
			for _, read := range reads {
				paths = append(paths, read.RelPath)
			}
			if !slices.Equal(paths, tc.want) {
				t.Fatalf("paths = %v, want %v", paths, tc.want)
			}
		})
	}
}
