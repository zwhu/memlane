package gateway

import (
	"path/filepath"
	"strings"

	"github.com/zwhu/memlane/core/domain"
	"github.com/zwhu/memlane/core/hooks"
)

const maxIndexedFileReadsPerTrace = 16

var directFileReadTools = map[string]struct{}{
	"read_file":        {},
	"read":             {},
	"view_file":        {},
	"get_file_content": {},
	"file_read":        {},
	"open_file":        {},
	"notebook_read":    {},
	"notebookread":     {},
	"view_code_item":   {},
}

var shellFileReadTools = map[string]struct{}{
	"run_command":  {},
	"bash":         {},
	"shell":        {},
	"exec_command": {},
	"terminal":     {},
}

var fileReadParamKeys = []string{
	"path",
	"file_path",
	"absolute_path",
	"target_file",
	"filename",
	"file",
	"notebook_path",
	"paths",
}

// extractAuthorizedFileReads extracts normalized repo-relative file paths from an
// authorized, successful capture_trace payload. It strictly reuses hooks.SensitivePathRule
// as the single source of truth for sensitive path filtering and never drops historical
// paths solely because the file has since been deleted (ENOENT).
func extractAuthorizedFileReads(projectAliases []string, workspace string, content any) []domain.CaptureFileReadInput {
	fields, ok := content.(map[string]any)
	if !ok || len(fields) == 0 {
		return nil
	}
	status := strings.ToLower(strings.TrimSpace(stringField(fields, "status")))
	if status != "success" && status != "ok" {
		return nil
	}
	if strings.TrimSpace(stringField(fields, "error_message")) != "" {
		return nil
	}

	toolName := strings.TrimSpace(stringField(fields, "origin_function"))
	if toolName == "" {
		toolName = strings.TrimSpace(stringField(fields, "tool_name"))
	}
	if toolName == "" {
		return nil
	}
	toolLower := strings.ToLower(toolName)

	params := unpackTraceParams(fields)
	var rawPaths []string
	var workdir string
	if _, isDirect := directFileReadTools[toolLower]; isDirect {
		rawPaths = extractDirectFileReadPaths(params)
	} else if _, isShell := shellFileReadTools[toolLower]; isShell {
		rawPaths = extractShellReadPaths(params)
		for _, key := range []string{"workdir", "cwd"} {
			workdir = strings.TrimSpace(stringField(params, key))
			if workdir == "" {
				workdir = strings.TrimSpace(stringField(fields, key))
			}
			if workdir != "" {
				break
			}
		}
	} else {
		return nil
	}
	if len(rawPaths) == 0 {
		return nil
	}

	roots := canonicalProjectRoots(projectAliases, workspace)
	if len(roots) == 0 {
		return nil
	}
	canonWorkspace := ""
	if strings.TrimSpace(workspace) != "" {
		canonWorkspace = resolveCanonicalAllowMissing(workspace)
	}
	if workdir != "" {
		if !filepath.IsAbs(workdir) {
			base := canonWorkspace
			if base == "" {
				base = roots[0]
			}
			workdir = filepath.Join(base, workdir)
		}
		canonWorkspace = resolveCanonicalAllowMissing(workdir)
		if !workdirInProject(canonWorkspace, roots) {
			return nil
		}
	}

	seen := make(map[string]struct{}, len(rawPaths))
	out := make([]domain.CaptureFileReadInput, 0, min(len(rawPaths), maxIndexedFileReadsPerTrace))
	for _, raw := range rawPaths {
		rel, ok := normalizeRepoRelativePath(raw, canonWorkspace, roots)
		if !ok {
			continue
		}
		if hooks.SensitivePathRule(rel) != "" || hooks.SensitivePathRule(raw) != "" {
			continue
		}
		if _, dup := seen[rel]; dup {
			continue
		}
		seen[rel] = struct{}{}
		out = append(out, domain.CaptureFileReadInput{
			RelPath:  rel,
			ToolName: toolName,
		})
		if len(out) >= maxIndexedFileReadsPerTrace {
			break
		}
	}
	return out
}

func unpackTraceParams(fields map[string]any) map[string]any {
	for _, key := range []string{"method_params", "tool_input", "params", "arguments"} {
		if value, ok := fields[key]; ok && value != nil {
			if structured, ok := value.(map[string]any); ok {
				return structured
			}
		}
	}
	return fields
}

func extractDirectFileReadPaths(params map[string]any) []string {
	if len(params) == 0 {
		return nil
	}
	lowerMap := make(map[string]any, len(params))
	for k, v := range params {
		lowerMap[strings.ToLower(strings.TrimSpace(k))] = v
	}
	var out []string
	for _, key := range fileReadParamKeys {
		v, ok := lowerMap[key]
		if !ok || v == nil {
			continue
		}
		switch typed := v.(type) {
		case string:
			if p := strings.TrimSpace(typed); p != "" {
				out = append(out, p)
			}
		case []any:
			for _, elem := range typed {
				if s, ok := elem.(string); ok {
					if p := strings.TrimSpace(s); p != "" {
						out = append(out, p)
					}
				}
			}
		case []string:
			for _, s := range typed {
				if p := strings.TrimSpace(s); p != "" {
					out = append(out, p)
				}
			}
		}
	}
	return out
}

func extractShellReadPaths(params map[string]any) []string {
	var cmd string
	for _, key := range []string{"command", "cmd", "commandline", "command_line"} {
		for k, v := range params {
			if strings.EqualFold(strings.TrimSpace(k), key) {
				if s, ok := v.(string); ok && strings.TrimSpace(s) != "" {
					cmd = strings.TrimSpace(s)
					break
				}
			}
		}
		if cmd != "" {
			break
		}
	}
	if cmd == "" {
		return nil
	}
	var paths []string
	for _, tokens := range shellReadSegments(cmd) {
		paths = append(paths, shellReadOperands(tokens)...)
	}
	return paths
}

func shellReadSegments(command string) [][]string {
	// Compound shell constructs can change the interpretation of separators.
	// Leave those commands out of the file-read index.
	var segments [][]string
	var quote byte
	start := 0
	unsafe, conditional := false, false
	addSegment := func(segment string) bool {
		tokens := splitSimpleShellTokens(segment)
		if len(tokens) == 0 {
			return true
		}
		// Even an unindexed branch can change the directory for later reads.
		for _, token := range tokens {
			if strings.Contains(token, "=") {
				continue
			}
			switch token {
			case "builtin", "command", "exec", "env", "nohup", "time", "!":
				continue
			case "cd", "pushd", "popd", "source", ".", "eval":
				return false
			}
			break
		}
		if !unsafe && !conditional {
			segments = append(segments, tokens)
		}
		return true
	}
	for i := 0; i < len(command); i++ {
		ch := command[i]
		if quote != '\'' && ch == '\\' {
			if i+1 == len(command) || command[i+1] == '\n' || quote == '"' {
				return nil
			}
			i++
			continue
		}
		if quote != '\'' && (ch == '`' || ch == '$' && i+1 < len(command) && command[i+1] == '(') {
			return nil
		}
		if quote != 0 {
			if ch == quote {
				quote = 0
			} else if quote == '"' && ch == '$' {
				unsafe = true
			}
			continue
		}
		switch ch {
		case '\'', '"':
			quote = ch
		case '(', ')', '{', '}', '#':
			return nil
		case '$', '<', '>', '~':
			unsafe = true
			if ch == '<' && i+1 < len(command) && command[i+1] == '<' {
				return nil
			}
		case '&', '|', ';', '\n':
			if ch == '&' && (i+1 == len(command) || command[i+1] != '&') {
				return nil
			}
			// A newline immediately after a control operator continues its list.
			segment := command[start:i]
			if ch == '\n' && strings.TrimSpace(segment) == "" {
				start = i + 1
				continue
			}
			if !addSegment(segment) {
				return nil
			}
			if (ch == '&' || ch == '|') && i+1 < len(command) && command[i+1] == ch {
				conditional = conditional || ch == '|'
				i++
			} else if ch == ';' || ch == '\n' {
				conditional = false
			}
			start, unsafe = i+1, false
		}
	}
	if quote != 0 || !addSegment(command[start:]) {
		return nil
	}
	return segments
}

func shellReadOperands(tokens []string) []string {
	if len(tokens) < 2 {
		return nil
	}
	bin := strings.ToLower(filepath.Base(tokens[0]))
	var candidates []string
	switch bin {
	case "cat", "nl", "bat":
		for _, tok := range tokens[1:] {
			if strings.HasPrefix(tok, "-") {
				continue
			}
			candidates = append(candidates, tok)
		}
	case "head", "tail":
		skipNext := false
		for _, tok := range tokens[1:] {
			if skipNext {
				skipNext = false
				continue
			}
			if tok == "-n" || tok == "-c" {
				skipNext = true
				continue
			}
			if strings.HasPrefix(tok, "-") {
				continue
			}
			candidates = append(candidates, tok)
		}
	case "sed":
		// Only allow read-only `sed -n <expr> <file...>`.
		hasN := false
		exprSeen := false
		skipNext := false
		for _, tok := range tokens[1:] {
			if skipNext {
				skipNext = false
				continue
			}
			if tok == "-n" {
				hasN = true
				continue
			}
			if tok == "-e" {
				skipNext = true
				exprSeen = true
				continue
			}
			if strings.HasPrefix(tok, "-") {
				// Reject in-place edit (-i) or unknown flags.
				if strings.Contains(tok, "i") {
					return nil
				}
				continue
			}
			if !exprSeen {
				exprSeen = true
				continue
			}
			candidates = append(candidates, tok)
		}
		if !hasN {
			return nil
		}
	default:
		return nil
	}

	var out []string
	for _, c := range candidates {
		c = strings.TrimSpace(c)
		if c == "" || c == "-" || strings.HasPrefix(c, "/dev/") || strings.ContainsAny(c, "*?[") {
			continue
		}
		out = append(out, c)
	}
	return out
}

func splitSimpleShellTokens(s string) []string {
	var out []string
	var cur strings.Builder
	var quote byte
	escaped := false
	for i := 0; i < len(s); i++ {
		ch := s[i]
		if escaped {
			cur.WriteByte(ch)
			escaped = false
			continue
		}
		if quote == 0 && ch == '\\' {
			escaped = true
			continue
		}
		if quote != 0 {
			if ch == quote {
				quote = 0
			} else {
				cur.WriteByte(ch)
			}
			continue
		}
		if ch == '\'' || ch == '"' {
			quote = ch
			continue
		}
		if ch == ' ' || ch == '\t' || ch == '\n' {
			if cur.Len() > 0 {
				out = append(out, cur.String())
				cur.Reset()
			}
			continue
		}
		cur.WriteByte(ch)
	}
	if cur.Len() > 0 {
		out = append(out, cur.String())
	}
	return out
}

// resolveCanonicalAllowMissing resolves symlinks on the deepest existing ancestor
// of rawPath and appends the remaining suffix, falling back to lexical filepath.Clean
// when no ancestor exists (e.g. deleted files or historical workspaces).
func resolveCanonicalAllowMissing(rawPath string) string {
	cleaned := filepath.Clean(strings.TrimSpace(rawPath))
	if cleaned == "" || cleaned == "." {
		return cleaned
	}
	if resolved, err := filepath.EvalSymlinks(cleaned); err == nil {
		return filepath.Clean(resolved)
	}
	cur := cleaned
	var tail []string
	for {
		parent := filepath.Dir(cur)
		if parent == cur {
			return cleaned
		}
		tail = append(tail, filepath.Base(cur))
		cur = parent
		if resolved, err := filepath.EvalSymlinks(cur); err == nil {
			parts := make([]string, 0, len(tail)+1)
			parts = append(parts, resolved)
			for i := len(tail) - 1; i >= 0; i-- {
				parts = append(parts, tail[i])
			}
			return filepath.Clean(filepath.Join(parts...))
		}
	}
}

func canonicalProjectRoots(aliases []string, workspace string) []string {
	seen := make(map[string]struct{}, len(aliases)+1)
	var roots []string
	add := func(raw string) {
		raw = strings.TrimSpace(raw)
		if raw == "" || !filepath.IsAbs(raw) {
			return
		}
		c := resolveCanonicalAllowMissing(raw)
		if c == "" || c == "/" || c == "." {
			return
		}
		if _, dup := seen[c]; dup {
			return
		}
		seen[c] = struct{}{}
		roots = append(roots, c)
	}
	for _, a := range aliases {
		add(a)
	}
	if len(roots) == 0 && workspace != "" {
		add(workspace)
	}
	return roots
}

func workdirInProject(path string, roots []string) bool {
	for _, root := range roots {
		if path == root || strings.HasPrefix(path, root+string(filepath.Separator)) {
			return true
		}
	}
	return false
}

func normalizeRepoRelativePath(raw, canonWorkspace string, roots []string) (string, bool) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", false
	}
	var candidate string
	if filepath.IsAbs(raw) {
		candidate = resolveCanonicalAllowMissing(raw)
	} else if canonWorkspace != "" {
		candidate = resolveCanonicalAllowMissing(filepath.Join(canonWorkspace, raw))
	} else if len(roots) > 0 {
		candidate = resolveCanonicalAllowMissing(filepath.Join(roots[0], raw))
	} else {
		return "", false
	}

	bestRel := ""
	bestRootLen := -1
	for _, root := range roots {
		rel, err := filepath.Rel(root, candidate)
		if err != nil {
			continue
		}
		rel = filepath.ToSlash(filepath.Clean(rel))
		if rel == "." || rel == "" || rel == ".." || strings.HasPrefix(rel, "../") || strings.HasPrefix(rel, "/") {
			continue
		}
		if len(root) > bestRootLen {
			bestRootLen = len(root)
			bestRel = rel
		}
	}
	if bestRel == "" {
		return "", false
	}
	return bestRel, true
}

func stringField(m map[string]any, key string) string {
	if v, ok := m[key].(string); ok {
		return v
	}
	return ""
}
