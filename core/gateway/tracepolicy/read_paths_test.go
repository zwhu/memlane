package tracepolicy

import (
	"fmt"
	"path"
	"slices"
	"strings"
	"testing"

	"github.com/zwhu/memlane/core/hooks"
)

func testProjector(repoRoot string) PathProjector {
	repoRoot = strings.TrimRight(repoRoot, "/")
	return func(rawPath, cwd string) (string, bool) {
		p := strings.TrimSpace(rawPath)
		if p == "" || p == "-" || strings.HasPrefix(p, "~") || strings.HasPrefix(p, "$") {
			return "", false
		}
		if !strings.HasPrefix(p, "/") {
			cwd = strings.TrimSpace(cwd)
			if !strings.HasPrefix(cwd, "/") {
				return "", false
			}
			p = path.Join(cwd, p)
		}
		p = path.Clean(p)
		if !strings.HasPrefix(p, repoRoot+"/") {
			return "", false
		}
		rel := strings.TrimPrefix(p, repoRoot+"/")
		if rel == "" || hooks.IsSensitiveCapturePath(rel) {
			return "", false
		}
		return rel, true
	}
}

func TestIsDirectReadTool(t *testing.T) {
	allowed := []string{
		"read_file", "read", "Read", "view_file", "get_file_content",
		"file_read", "open_file", "notebook_read", "NotebookRead", "view_code_item",
		"mcp__filesystem__read_file", "default_api:view_file", "tools.read",
	}
	for _, name := range allowed {
		if !IsDirectReadTool(name) {
			t.Errorf("IsDirectReadTool(%q) = false, want true", name)
		}
	}
	rejected := []string{
		"", "ls", "tree", "find", "find_by_name", "rg", "grep", "grep_search",
		"search", "view_image", "write_file", "edit", "apply_patch", "bash", "exec",
	}
	for _, name := range rejected {
		if IsDirectReadTool(name) {
			t.Errorf("IsDirectReadTool(%q) = true, want false", name)
		}
	}
}

func TestExtractShellDirectReadPaths(t *testing.T) {
	cases := []struct {
		name string
		cmd  string
		want []string
	}{
		{"cat single", "cat AGENTS.md", []string{"AGENTS.md"}},
		{"cat with flags and separator", "cat -n -- docs/a.md docs/b.md", []string{"docs/a.md", "docs/b.md"}},
		{"nl -ba", "nl -ba docs/roadmap.md", []string{"docs/roadmap.md"}},
		{"nl -b a", "nl -b a core/AGENTS.md", []string{"core/AGENTS.md"}},
		{"head -n", "head -n 80 CONTEXT.md", []string{"CONTEXT.md"}},
		{"head numeric flag", "head -40 CONTEXT.md", []string{"CONTEXT.md"}},
		{"tail -n", "tail -n 20 docs/overview.md", []string{"docs/overview.md"}},
		{"bat plain", "/opt/homebrew/bin/bat --plain -n README.md", []string{"README.md"}},
		{"sed print range", "sed -n '1,120p' docs/architecture/boundaries.md", []string{"docs/architecture/boundaries.md"}},
		{"sed print single line", "sed -n 42p AGENTS.md", []string{"AGENTS.md"}},
		{"sed -n -e print range", "sed -n -e '1,80p' AGENTS.md", []string{"AGENTS.md"}},
		{"safe env prefix", "LANG=C cat AGENTS.md", []string{"AGENTS.md"}},
		{"safe env command", "env LANG=C cat AGENTS.md", []string{"AGENTS.md"}},
		{"safe read-only pipe cat|head", "cat AGENTS.md | head -n 10", []string{"AGENTS.md"}},
		{"safe read-only pipe nl|sed", "nl -ba docs/roadmap.md | sed -n '1,120p'", []string{"docs/roadmap.md"}},
		{"safe read-only pipe cat|tail|head", "cat docs/a.md | tail -n +10 | head -n 40", []string{"docs/a.md"}},
		// Rejections:
		{"env -C rejected", "env -C /other cat AGENTS.md", nil},
		{"redirect rejected", "cat > out.txt", nil},
		{"heredoc rejected", "cat <<EOF", nil},
		{"pipe to grep rejected", "cat AGENTS.md | grep foo", nil},
		{"pipe to tee rejected", "cat AGENTS.md | tee out.txt", nil},
		{"pipe to wc rejected", "cat AGENTS.md | wc -l", nil},
		{"logical OR rejected", "cat AGENTS.md || true", nil},
		{"compound cd rejected", "cd app && cat AGENTS.md", nil},
		{"glob rejected", "cat docs/*.md", nil},
		{"tilde rejected", "cat ~/.aws/credentials", nil},
		{"var expansion rejected", "cat $HOME/file.md", nil},
		{"subshell rejected", "cat $(echo AGENTS.md)", nil},
		{"rg rejected", "rg foo AGENTS.md", nil},
		{"grep rejected", "grep foo AGENTS.md", nil},
		{"ls rejected", "ls docs", nil},
		{"sed in-place rejected", "sed -i 's/a/b/' AGENTS.md", nil},
		{"sed non-print expr rejected", "sed -n 's/a/b/p' AGENTS.md", nil},
		{"bat cache rejected", "bat cache", nil},
		{"dash operand rejected", "cat -", nil},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := ExtractShellDirectReadPaths(tc.cmd)
			if !slices.Equal(got, tc.want) {
				t.Errorf("ExtractShellDirectReadPaths(%q) = %v, want %v", tc.cmd, got, tc.want)
			}
		})
	}
}

func TestExtractCodeModeExecCommands(t *testing.T) {
	js := `
// tools.exec_command({ cmd: "cat ignored_comment.md" })
const fake = "tools.exec_command({ cmd: 'cat ignored_string.md' })";
const a = await tools.exec_command({ cmd: "nl -ba docs/roadmap.md", workdir: "/repo", yield_time_ms: 1000 });
const b = await tools.exec_command({ 'cmd': 'sed -n "1,80p" AGENTS.md' });
const dynamic1 = await tools.exec_command({ cmd: ` + "`cat ${file}`" + ` });
const dynamic2 = await tools.exec_command({ cmd: "cat " + path });
const dynamic3 = await tools.exec_command({ cmd: myCmd });
const badWorkdir = await tools.exec_command({ cmd: "cat README.md", workdir: dir + "/sub" });
`
	got := ExtractCodeModeExecCommands(js)
	want := []ExecCommandCall{
		{Cmd: "nl -ba docs/roadmap.md", Workdir: "/repo"},
		{Cmd: `sed -n "1,80p" AGENTS.md`, Workdir: ""},
	}
	if !slices.Equal(got, want) {
		t.Fatalf("ExtractCodeModeExecCommands = %+v, want %+v", got, want)
	}
}

func TestExtractTraceDirectReadPaths(t *testing.T) {
	proj := testProjector("/repo")

	// 1. Native direct read tool with nested JSON arguments.
	got := ExtractTraceDirectReadPaths(map[string]any{
		"origin_function": "mcp__fs__view_file",
		"arguments":       `{"AbsolutePath":"/repo/docs/guide.md","cwd":"/repo"}`,
	}, hooks.TraceCommand{}, "", proj)
	if !slices.Equal(got, []string{"docs/guide.md"}) {
		t.Fatalf("native read = %v, want [docs/guide.md]", got)
	}

	// 2. Shell direct read with commandExecution tool name.
	got = ExtractTraceDirectReadPaths(map[string]any{
		"tool_name": "commandExecution",
		"cwd":       "/repo/core",
	}, hooks.TraceCommand{Text: "cat AGENTS.md ../CONTEXT.md"}, "", proj)
	if !slices.Equal(got, []string{"core/AGENTS.md", "CONTEXT.md"}) {
		t.Fatalf("shell read = %v, want [core/AGENTS.md CONTEXT.md]", got)
	}

	// 3. Ambiguous command rejected.
	got = ExtractTraceDirectReadPaths(map[string]any{
		"tool_name": "bash",
		"cwd":       "/repo",
	}, hooks.TraceCommand{Text: "cat AGENTS.md", Ambiguous: true}, "", proj)
	if len(got) != 0 {
		t.Fatalf("ambiguous shell read = %v, want empty", got)
	}

	// 4. Code-mode exec JS unwrapping with per-call workdir and cap at 16.
	var sb strings.Builder
	for i := 1; i <= 20; i++ {
		fmt.Fprintf(&sb, "await tools.exec_command({ cmd: 'cat doc%d.md', workdir: '/repo/docs' });\n", i)
	}
	got = ExtractTraceDirectReadPaths(map[string]any{
		"tool_name": "exec",
		"input":     sb.String(),
	}, hooks.TraceCommand{}, "/repo", proj)
	if len(got) != MaxSingleCallReadPaths {
		t.Fatalf("exec capped len = %d, want %d", len(got), MaxSingleCallReadPaths)
	}
	if got[0] != "docs/doc1.md" || got[15] != "docs/doc16.md" {
		t.Fatalf("exec order mismatch: first=%q last=%q", got[0], got[15])
	}

	// 5. Non-read tools rejected.
	got = ExtractTraceDirectReadPaths(map[string]any{
		"tool_name": "grep_search",
		"arguments": map[string]any{"path": "/repo/AGENTS.md"},
	}, hooks.TraceCommand{}, "/repo", proj)
	if len(got) != 0 {
		t.Fatalf("grep_search = %v, want empty", got)
	}
}

func TestExtractCandidateDirectReadPaths(t *testing.T) {
	proj := testProjector("/repo")

	got := ExtractCandidateDirectReadPaths(DirectReadCandidate{
		ToolName: "read",
		PathArgs: []string{"docs/a.md", "docs/a.md", ".env"},
		CWD:      "/repo",
	}, proj)
	if !slices.Equal(got, []string{"docs/a.md"}) {
		t.Fatalf("candidate native read = %v, want [docs/a.md]", got)
	}

	got = ExtractCandidateDirectReadPaths(DirectReadCandidate{
		ToolName: "exec",
		Command:  `await tools.exec_command({ cmd: "head -n 50 AGENTS.md" })`,
		CWD:      "/repo",
	}, proj)
	if !slices.Equal(got, []string{"AGENTS.md"}) {
		t.Fatalf("candidate exec read = %v, want [AGENTS.md]", got)
	}
}

func TestExtractCodeModeExecAdversarialEscapesRegexAndTemplates(t *testing.T) {
	// 1. Hex/Unicode/octal escapes must be rejected so `cat \x3e` cannot look like a read.
	for _, js := range []string{
		`await tools.exec_command({ cmd: "cat \x3e docs/a.md" })`,
		`await tools.exec_command({ cmd: "cat \u003e docs/a.md" })`,
		`await tools.exec_command({ cmd: "cat \x3b rm docs/a.md" })`,
		`await tools.exec_command({ cmd: "cat \0 docs/a.md" })`,
	} {
		if calls := ExtractCodeModeExecCommands(js); len(calls) != 0 {
			t.Errorf("expected unsafe escape call %q to be skipped, got %+v", js, calls)
		}
	}

	// 2. Regex literal containing single quote must not swallow subsequent real calls.
	jsWithRegexQuote := `
const s = text.replace(/'/g, "");
await tools.exec_command({ cmd: "cat AGENTS.md" });
`
	got := ExtractCodeModeExecCommands(jsWithRegexQuote)
	if !slices.Equal(got, []ExecCommandCall{{Cmd: "cat AGENTS.md"}}) {
		t.Fatalf("regex single-quote flipped state: got %+v", got)
	}

	// 3. Regex literal containing double quote must not flip string state to extract forged calls.
	jsForgedAfterRegex := `
const re = /"/;
const msg = "do not run tools.exec_command({ cmd: 'cat AGENTS.md' })";
`
	if calls := ExtractCodeModeExecCommands(jsForgedAfterRegex); len(calls) != 0 {
		t.Fatalf("forged call inside string after regex was extracted: %+v", calls)
	}

	// 4. Template literal interpolation `${ ... }` extracts real call while skipping text outside.
	jsTemplate := "const msg = `prefix ${await tools.exec_command({ cmd: \"cat docs/guide.md\" })} tools.exec_command({ cmd: 'cat ignored.md' })`;"
	got = ExtractCodeModeExecCommands(jsTemplate)
	if !slices.Equal(got, []ExecCommandCall{{Cmd: "cat docs/guide.md"}}) {
		t.Fatalf("template interpolation got %+v, want [cat docs/guide.md]", got)
	}
}

func TestExtractTraceDirectReadPathsExecJSONAndCWDPriority(t *testing.T) {
	proj := testProjector("/repo")

	// 1. Live gateway trace passes hooks.ResolveTraceCommand(fields) where JSON-stringified
	// arguments populate command.Text with raw JSON. extractExecCodeText must unwrap it first.
	execFields := map[string]any{
		"tool_name": "exec",
		"workspace": "/repo",
		"arguments": `{"code":"await tools.exec_command({cmd:\"nl -ba docs/roadmap.md\"})"}`,
	}
	cmd := hooks.ResolveTraceCommand(execFields)
	got := ExtractTraceDirectReadPaths(execFields, cmd, "", proj)
	if !slices.Equal(got, []string{"docs/roadmap.md"}) {
		t.Fatalf("exec JSON arguments with ResolveTraceCommand = %v, want [docs/roadmap.md]", got)
	}

	// 2. Tool-level workdir inside method_params must override outer workspace/cwd.
	shellFields := map[string]any{
		"tool_name": "bash",
		"workspace": "/repo",
		"cwd":       "/repo",
		"method_params": map[string]any{
			"cmd":     "cat AGENTS.md",
			"workdir": "/repo/app",
		},
	}
	shellCmd := hooks.ResolveTraceCommand(shellFields)
	got = ExtractTraceDirectReadPaths(shellFields, shellCmd, "/repo", proj)
	if !slices.Equal(got, []string{"app/AGENTS.md"}) {
		t.Fatalf("inner workdir priority = %v, want [app/AGENTS.md]", got)
	}
}

func TestExtractTraceDirectReadPathsCamelCaseToolsAndTraeRunCommand(t *testing.T) {
	proj := func(rawPath, cwd string) (string, bool) {
		if strings.HasPrefix(rawPath, "/repo/") {
			return strings.TrimPrefix(rawPath, "/repo/"), true
		}
		if cwd == "/repo" && !strings.HasPrefix(rawPath, "/") {
			return rawPath, true
		}
		return "", false
	}

	// 1. TRAE CN RunCommand invoking literal cat on a Chinese filename.
	traeRunCmd := map[string]any{
		"origin_function": "RunCommand",
		"method_params": map[string]any{
			"command":     "cat 'docs/15-保底组页面.md'",
			"description": "完整阅读保底组页面设计文档",
			"cwd":         "/repo",
		},
	}
	cmd := hooks.ResolveTraceCommand(traeRunCmd)
	got := ExtractTraceDirectReadPaths(traeRunCmd, cmd, "", proj)
	if !slices.Equal(got, []string{"docs/15-保底组页面.md"}) {
		t.Fatalf("TRAE CN RunCommand cat = %v, want [docs/15-保底组页面.md]", got)
	}

	// 2. Namespaced functions.Shell invoking cat.
	fnShell := map[string]any{
		"origin_function": "functions.Shell",
		"method_params": map[string]any{
			"command": "cat 'docs/15-保底组页面.md'",
			"cwd":     "/repo",
		},
	}
	cmd = hooks.ResolveTraceCommand(fnShell)
	got = ExtractTraceDirectReadPaths(fnShell, cmd, "", proj)
	if !slices.Equal(got, []string{"docs/15-保底组页面.md"}) {
		t.Fatalf("functions.Shell cat = %v, want [docs/15-保底组页面.md]", got)
	}

	// 3. CamelCase direct read tools (ReadFile / ViewFile) & batch object arrays (ViewFiles) & file:// URI.
	for _, toolName := range []string{"ReadFile", "ViewFile"} {
		fields := map[string]any{
			"origin_function": toolName,
			"method_params": map[string]any{
				"file_path": "/repo/docs/11-复合Field开发指南.md",
			},
		}
		got = ExtractTraceDirectReadPaths(fields, hooks.TraceCommand{}, "/repo", proj)
		if !slices.Equal(got, []string{"docs/11-复合Field开发指南.md"}) {
			t.Fatalf("%s direct read = %v, want [docs/11-复合Field开发指南.md]", toolName, got)
		}
	}
	batchFields := map[string]any{
		"origin_function": "ViewFiles",
		"method_params": map[string]any{
			"files": []any{
				map[string]any{"path": "docs/a.md", "start_line": 1},
				map[string]any{"file_uri": "file:///repo/docs/b.md"},
			},
		},
	}
	got = ExtractTraceDirectReadPaths(batchFields, hooks.TraceCommand{}, "/repo", proj)
	if !slices.Equal(got, []string{"docs/a.md", "docs/b.md"}) {
		t.Fatalf("ViewFiles object array = %v, want [docs/a.md docs/b.md]", got)
	}
}
