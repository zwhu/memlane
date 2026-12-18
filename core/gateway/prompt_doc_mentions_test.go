package gateway

import (
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/zwhu/memlane/core/domain"
	"github.com/zwhu/memlane/kit/agents"
)

func TestExtractPromptMentionedDocPathsAcrossAgents(t *testing.T) {
	repoDir := t.TempDir()
	must(t, os.MkdirAll(filepath.Join(repoDir, "docs"), 0o755))
	must(t, os.MkdirAll(filepath.Join(repoDir, "src"), 0o755))
	must(t, os.WriteFile(filepath.Join(repoDir, "AGENTS.md"), []byte("# agents\n"), 0o644))
	must(t, os.WriteFile(filepath.Join(repoDir, "docs", "11-复合Field开发指南.md"), []byte("# guide\n"), 0o644))
	must(t, os.WriteFile(filepath.Join(repoDir, "docs", "09-Fields（字段）设计.md"), []byte("# fields\n"), 0o644))
	must(t, os.WriteFile(filepath.Join(repoDir, "src", "index.ts"), []byte("export {}\n"), 0o644))

	aliases := domain.CanonicalProjectAliases([]string{repoDir})
	absGuide := filepath.Join(repoDir, "docs", "11-复合Field开发指南.md")
	absFields := filepath.Join(repoDir, "docs", "09-Fields（字段）设计.md")
	absCode := filepath.Join(repoDir, "src", "index.ts")

	cases := []struct {
		name      string
		agentKind string
		question  string
		want      []string
	}{
		{
			name:      "trae_ide inline backtick absolute doc path",
			agentKind: agents.HostTraeIDE,
			question:  "`" + absGuide + "`再读一下这个文档",
			want:      []string{"docs/11-复合Field开发指南.md"},
		},
		{
			name:      "trae_ide inline backtick Chinese parens path",
			agentKind: agents.HostTraeIDE,
			question:  "读一下`" + absFields + "` 这个文档",
			want:      []string{"docs/09-Fields（字段）设计.md"},
		},
		{
			name:      "trae_ide ignores non-doc source file and fenced code block",
			agentKind: agents.HostTraeIDE,
			question:  "`" + absCode + "`\n```\n`" + absGuide + "`\n```\n",
			want:      nil,
		},
		{
			name:      "antigravity bracket @ mention with line range",
			agentKind: agents.HostAntigravity,
			question:  "@[" + absGuide + ":L1-L20] 帮我看下这里",
			want:      []string{"docs/11-复合Field开发指南.md"},
		},
		{
			name:      "antigravity ignores ordinary backticks in swarm brief",
			agentKind: agents.HostAntigravity,
			question:  "Your assignment: read `AGENTS.md` and `" + absGuide + "` later.",
			want:      nil,
		},
		{
			name:      "antigravity ignores outside-repo artifact @ mention",
			agentKind: agents.HostAntigravity,
			question:  "@[/Users/demo/.gemini/antigravity/brain/123/plan.md:L1] check this",
			want:      nil,
		},
		{
			name:      "codex and traex bare @ relative doc mention",
			agentKind: agents.HostCodex,
			question:  "请对照 @AGENTS.md 和 @docs/11-复合Field开发指南.md:L10 审查改动",
			want:      []string{"AGENTS.md", "docs/11-复合Field开发指南.md"},
		},
		{
			name:      "traex rejects npm scoped packages, emails, and missing files",
			agentKind: agents.HostTraeX,
			question:  "pkg@1.0.0/AGENTS.md user@AGENTS.md @docs/nonexistent.md @types/react/README.md",
			want:      nil,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := extractPromptMentionedDocPaths(tc.agentKind, tc.question, aliases)
			if !slices.Equal(got, tc.want) {
				t.Fatalf("extractPromptMentionedDocPaths(%q, %q) = %v, want %v", tc.agentKind, tc.question, got, tc.want)
			}
		})
	}
}
