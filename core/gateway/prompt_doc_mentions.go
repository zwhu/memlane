package gateway

import (
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"unicode"

	"github.com/zwhu/memlane/core/domain"
	"github.com/zwhu/memlane/core/gateway/tracepolicy"
	"github.com/zwhu/memlane/kit/agents"
)

// extractPromptMentionedDocPaths extracts project-relative, on-disk document
// paths explicitly @-mentioned by the user in a capture_qa prompt:
//   - TRAE CN (trae_ide): expands `@file` into inline backticked absolute paths
//     like "`/abs/repo/docs/guide.md`" and injects content without PostToolUse.
//   - Antigravity (agy / agy-cli): uses `@[path]` or `@[path:L1-L20]`.
//   - Codex / TraeX / Claude Code / Pi: uses `@path` or `@[path]` at token start.
//
// Fenced code blocks (```...```) are always skipped, and every candidate must
// anchor inside the project aliases, pass isProjectDocPath, and exist on disk
// as a regular file inside the repo root (preventing false positives from
// prose, npm scopes, emails, or fictional paths).
func extractPromptMentionedDocPaths(agentKind, question string, aliases []string) []string {
	if strings.TrimSpace(question) == "" || len(aliases) == 0 {
		return nil
	}
	stripped := stripFencedCodeBlocks(question)
	if strings.TrimSpace(stripped) == "" {
		return nil
	}

	var candidates []string
	kind := strings.ToLower(strings.TrimSpace(agentKind))
	isTraeIDE := kind == agents.HostTraeIDE || kind == "trae-ide" || kind == "trae_cn" || kind == "trae-cn"

	if isTraeIDE {
		candidates = append(candidates, extractInlineBacktickAbsPaths(stripped)...)
	}
	candidates = append(candidates, extractAtMentionPaths(stripped)...)
	if len(candidates) == 0 {
		return nil
	}

	defaultCWD := ""
	if len(aliases) == 1 {
		defaultCWD = aliases[0]
	}

	var out []string
	seen := make(map[string]struct{})
	for _, raw := range candidates {
		if len(out) >= tracepolicy.MaxSingleCallReadPaths {
			break
		}
		cleaned := stripMentionLineSuffix(raw)
		if cleaned == "" {
			continue
		}
		if rest, ok := strings.CutPrefix(cleaned, "file://"); ok && strings.HasPrefix(rest, "/") {
			cleaned = rest
		}
		rel, ok := domain.ProjectRelativeReadPath(cleaned, defaultCWD, aliases)
		if !ok || !isProjectDocPath(rel) {
			continue
		}
		lower := strings.ToLower(rel)
		if _, dup := seen[lower]; dup {
			continue
		}
		if !docRelExistsOnDisk(aliases, rel) {
			continue
		}
		seen[lower] = struct{}{}
		out = append(out, rel)
	}
	return out
}

func stripFencedCodeBlocks(text string) string {
	if !strings.Contains(text, "```") {
		return text
	}
	var b strings.Builder
	b.Grow(len(text))
	inFence := false
	for _, line := range strings.SplitAfter(text, "\n") {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "```") {
			inFence = !inFence
			b.WriteByte('\n')
			continue
		}
		if !inFence {
			b.WriteString(line)
		}
	}
	return b.String()
}

// extractInlineBacktickAbsPaths extracts single-line inline backtick spans
// whose content starts with "/" (TRAE CN @-file expansion format).
func extractInlineBacktickAbsPaths(text string) []string {
	var out []string
	for i := 0; i < len(text); i++ {
		if text[i] != '`' {
			continue
		}
		end := strings.IndexByte(text[i+1:], '`')
		if end < 0 {
			break
		}
		span := strings.TrimSpace(text[i+1 : i+1+end])
		i = i + 1 + end
		if span == "" || strings.ContainsAny(span, "\r\n") || !filepath.IsAbs(span) {
			continue
		}
		out = append(out, span)
	}
	return out
}

// extractAtMentionPaths extracts `@[path]` (Antigravity) and boundary-anchored
// `@path` tokens (Codex / TraeX / Claude Code / Pi).
func extractAtMentionPaths(text string) []string {
	var out []string
	runes := []rune(text)
	for i := 0; i < len(runes); i++ {
		if runes[i] != '@' {
			continue
		}
		// Require start of text or boundary before '@' to reject emails and npm versions (pkg@1.0.0/file).
		if i > 0 && !isAtMentionPrefixBoundary(runes[i-1]) {
			continue
		}
		if i+1 >= len(runes) {
			break
		}
		if runes[i+1] == '[' {
			end := -1
			for j := i + 2; j < len(runes); j++ {
				if runes[j] == ']' || runes[j] == '\n' || runes[j] == '\r' {
					if runes[j] == ']' {
						end = j
					}
					break
				}
			}
			if end > i+2 {
				if cand := strings.TrimSpace(string(runes[i+2 : end])); cand != "" {
					out = append(out, cand)
				}
				i = end
			}
			continue
		}
		// Bare @path token: stop at whitespace or common prose delimiters.
		j := i + 1
		for j < len(runes) && !isAtMentionStopRune(runes[j]) {
			j++
		}
		if j > i+1 {
			cand := strings.TrimRight(string(runes[i+1:j]), ".,;:!?")
			if cand != "" {
				out = append(out, cand)
			}
			i = j - 1
		}
	}
	return out
}

func isAtMentionPrefixBoundary(r rune) bool {
	if unicode.IsSpace(r) {
		return true
	}
	switch r {
	case '(', '[', '{', '<', '"', '\'', '（', '【', '「', '《', ',', '，', ';', '；', ':', '：':
		return true
	}
	return false
}

func isAtMentionStopRune(r rune) bool {
	if unicode.IsSpace(r) {
		return true
	}
	switch r {
	case '`', '"', '\'', '<', '>', '[', ']', '{', '}', '(', ')', '，', '。', '；', '！', '？', '、', '「', '」', '《', '》':
		return true
	}
	return false
}

// stripMentionLineSuffix trims trailing line-range suffixes such as
// `:L1`, `:L1-L20`, `#L1-L20`, or `:42` from an @-mentioned file path.
func stripMentionLineSuffix(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	if idx := strings.LastIndexByte(s, '#'); idx > 0 {
		frag := s[idx+1:]
		if isLineRangeSpec(frag) {
			s = s[:idx]
		}
	}
	if idx := strings.LastIndexByte(s, ':'); idx > 0 {
		spec := s[idx+1:]
		if isLineRangeSpec(spec) {
			s = s[:idx]
		}
	}
	return strings.TrimSpace(s)
}

func isLineRangeSpec(spec string) bool {
	if spec == "" {
		return false
	}
	trimmed := strings.TrimPrefix(strings.TrimPrefix(spec, "L"), "l")
	if trimmed == "" {
		return false
	}
	hasDigit := false
	for _, r := range trimmed {
		switch {
		case r >= '0' && r <= '9':
			hasDigit = true
		case r == '-' || r == 'L' || r == 'l':
		default:
			return false
		}
	}
	return hasDigit
}

func hookDebugLoggingEnabled() bool {
	v := strings.TrimSpace(os.Getenv("MEMLANE_DEBUG_HOOKS"))
	return v == "1" || strings.EqualFold(v, "true")
}

// sanitizedParamKeys returns sorted top-level parameter key names only (never
// values, paths, commands, or content) for privacy-safe hook diagnostics.
func sanitizedParamKeys(fields map[string]any) []string {
	keys := make(map[string]struct{})
	addMapKeys := func(m map[string]any) {
		for k := range m {
			if trimmed := strings.TrimSpace(k); trimmed != "" {
				keys[trimmed] = struct{}{}
			}
		}
	}
	for _, envKey := range []string{"method_params", "tool_input", "params", "arguments", "args", "input"} {
		if nested, ok := fields[envKey].(map[string]any); ok {
			addMapKeys(nested)
		}
	}
	if len(keys) == 0 {
		for k := range fields {
			if trimmed := strings.TrimSpace(k); trimmed != "" {
				keys[trimmed] = struct{}{}
			}
		}
	}
	return slices.Sorted(maps.Keys(keys))
}
