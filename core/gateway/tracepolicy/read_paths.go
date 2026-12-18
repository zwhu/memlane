package tracepolicy

import (
	"encoding/json"
	"maps"
	"path"
	"slices"
	"strings"

	"github.com/zwhu/memlane/core/hooks"
)

// MaxSingleCallReadPaths bounds the number of unique direct-read paths returned
// for a single tool call.
const MaxSingleCallReadPaths = 16

// PathProjector anchors and validates a raw path (with optional working
// directory) into a clean, non-sensitive, repo-relative path.
type PathProjector func(rawPath, cwd string) (string, bool)

// DirectReadCandidate is the host-agnostic structured input for extracting
// strict direct-read paths from historical transcript tool calls.
type DirectReadCandidate struct {
	ToolName string
	Command  string
	PathArgs []string
	CWD      string
}

// ExecCommandCall holds one literal tools.exec_command({...}) invocation
// extracted from Codex / TraeX Code-Mode JS payloads.
type ExecCommandCall struct {
	Cmd     string
	Workdir string
}

var directReadTraceTools = map[string]struct{}{
	"readfile":        {},
	"readfiles":       {},
	"read":            {},
	"viewfile":        {},
	"viewfiles":       {},
	"viewfilecontent": {},
	"readfilecontent": {},
	"getfilecontent":  {},
	"getfile":         {},
	"fileread":        {},
	"openfile":        {},
	"notebookread":    {},
	"viewcodeitem":    {},
}

var directReadPathKeys = map[string]bool{
	"path": true, "file_path": true, "filepath": true,
	"target_file": true, "targetfile": true,
	"target_path": true, "targetpath": true,
	"file": true, "filename": true,
	"absolute_path": true, "absolutepath": true,
	"abs_path": true, "abspath": true,
	"file_uri": true, "fileuri": true, "uri": true,
	"notebook_path": true, "notebookpath": true,
}

var directReadPathListKeys = map[string]bool{
	"paths": true, "file_paths": true, "filepaths": true,
	"files": true, "items": true, "targets": true,
}

var directReadEnvelopeKeys = map[string]bool{
	"method_params": true, "tool_input": true, "params": true,
	"arguments": true, "args": true, "input": true,
}

var directReadSedRule = traceArgRule{separator: true}

func normalizeReadToolName(name string) string {
	return hooks.CanonicalToolName(name)
}

// IsDirectReadTool reports whether name is a whitelisted native direct file
// read tool (stripping namespace prefixes and ignoring case/underscores/hyphens).
func IsDirectReadTool(name string) bool {
	_, ok := directReadTraceTools[normalizeReadToolName(name)]
	return ok
}

// ExtractShellDirectReadPaths parses a literal stateless shell read command
// (cat, nl, head, tail, bat, or `sed -n [-e] <print-expr> <files...>`),
// optionally piped into pure read-only slicing/numbering filters
// (head, tail, sed -n <print-expr>, nl, cat), while rejecting redirects,
// subshells, globs, variables, tildes, compound chains, and non-read pipes.
func ExtractShellDirectReadPaths(cmdText string) []string {
	stages, ok := splitSafeShellReadPipeline(cmdText)
	if !ok || len(stages) == 0 {
		return nil
	}
	operands := extractSingleShellReadStage(stages[0])
	if len(operands) == 0 {
		return nil
	}
	for _, filterStage := range stages[1:] {
		if !isSafeReadOnlyPipeFilter(filterStage) {
			return nil
		}
	}
	return operands
}

// splitSafeShellReadPipeline splits cmdText on unquoted single `|` tokens
// while rejecting `||`, redirects, compound operators, subshells, etc.
func splitSafeShellReadPipeline(cmdText string) ([]string, bool) {
	trimmed := strings.TrimSpace(cmdText)
	if trimmed == "" {
		return nil, false
	}
	var stages []string
	var cur strings.Builder
	var quote byte
	escaped := false
	for i := 0; i < len(trimmed); i++ {
		ch := trimmed[i]
		if escaped {
			cur.WriteByte(ch)
			escaped = false
			continue
		}
		if quote != '\'' && ch == '\\' {
			cur.WriteByte(ch)
			escaped = true
			continue
		}
		if quote != 0 {
			if ch == quote {
				quote = 0
			}
			cur.WriteByte(ch)
			continue
		}
		if ch == '\'' || ch == '"' {
			quote = ch
			cur.WriteByte(ch)
			continue
		}
		if ch == '|' {
			if i+1 < len(trimmed) && trimmed[i+1] == '|' {
				return nil, false // reject logical OR ||
			}
			part := strings.TrimSpace(cur.String())
			if part == "" {
				return nil, false
			}
			stages = append(stages, part)
			cur.Reset()
			continue
		}
		cur.WriteByte(ch)
	}
	if quote != 0 || escaped {
		return nil, false
	}
	last := strings.TrimSpace(cur.String())
	if last == "" {
		return nil, false
	}
	stages = append(stages, last)
	if len(stages) > 4 {
		return nil, false
	}
	return stages, true
}

func extractSingleShellReadStage(stage string) []string {
	argv, ok := hooks.LiteralTraceArgv(stage)
	if !ok || len(argv) == 0 {
		return nil
	}
	argv = unwrapSafeReadShellPrefix(argv)
	if len(argv) == 0 {
		return nil
	}
	name, args := traceExecutable(argv[0]), argv[1:]
	switch name {
	case "cat", "nl", "head", "tail":
		rule := traceFileCommands[name]
		operands, _, valid := rule.options.parse(args)
		if !valid || !tracePaths(operands, rule.minimum, rule.maximum) {
			return nil
		}
		return operands
	case "bat":
		operands, _, valid := traceBatOptions.parse(args)
		if !valid || !tracePaths(operands, 1, 0) || operands[0] == "cache" {
			return nil
		}
		return operands
	case "sed":
		exprIdx := 1
		if len(args) >= 4 && args[0] == "-n" && args[1] == "-e" {
			exprIdx = 2
		}
		if len(args) < exprIdx+2 || args[0] != "-n" || !traceSedPrint.MatchString(args[exprIdx]) {
			return nil
		}
		operands, _, valid := directReadSedRule.parse(args[exprIdx+1:])
		if !valid || !tracePaths(operands, 1, 0) {
			return nil
		}
		return operands
	default:
		return nil
	}
}

func isSafeReadOnlyPipeFilter(stage string) bool {
	argv, ok := hooks.LiteralTraceArgv(stage)
	if !ok || len(argv) == 0 {
		return false
	}
	argv = unwrapSafeReadShellPrefix(argv)
	if len(argv) == 0 {
		return false
	}
	name, args := traceExecutable(argv[0]), argv[1:]
	switch name {
	case "head", "tail", "nl", "cat":
		rule := traceFileCommands[name]
		operands, _, valid := rule.options.parse(args)
		return valid && len(operands) == 0
	case "sed":
		if len(args) == 2 && args[0] == "-n" && traceSedPrint.MatchString(args[1]) {
			return true
		}
		if len(args) == 3 && args[0] == "-n" && args[1] == "-e" && traceSedPrint.MatchString(args[2]) {
			return true
		}
		return false
	default:
		return false
	}
}

// unwrapSafeReadShellPrefix strips only stateless command wrappers (KEY=VAL
// assignments, `command`, `time`, and flagless `env KEY=VAL`). Wrappers that
// could alter working directory (e.g. `env -C`) are not stripped.
func unwrapSafeReadShellPrefix(argv []string) []string {
	for len(argv) > 0 {
		head := argv[0]
		if isShellEnvAssignment(head) {
			argv = argv[1:]
			continue
		}
		switch strings.ToLower(path.Base(head)) {
		case "command", "time":
			argv = argv[1:]
		case "env":
			rest := argv[1:]
			for len(rest) > 0 && isShellEnvAssignment(rest[0]) {
				rest = rest[1:]
			}
			// Reject env flags such as -C that can change cwd or execution semantics.
			if len(rest) > 0 && strings.HasPrefix(rest[0], "-") {
				return nil
			}
			argv = rest
		default:
			return argv
		}
	}
	return argv
}

// ExtractTraceDirectReadPaths extracts up to MaxSingleCallReadPaths unique,
// order-preserving repo-relative direct-read paths from a gateway trace event.
func ExtractTraceDirectReadPaths(fields map[string]any, command hooks.TraceCommand, defaultCWD string, proj PathProjector) []string {
	if proj == nil || len(fields) == 0 {
		return nil
	}
	tool := ToolName(fields)
	normTool := normalizeReadToolName(tool)
	if normTool == "" {
		return nil
	}

	cwd := extractTraceCWD(fields)
	if cwd == "" {
		cwd = strings.TrimSpace(defaultCWD)
	}

	var out []string
	add := func(rawPath, callCWD string) {
		if len(out) >= MaxSingleCallReadPaths {
			return
		}
		if rel, ok := proj(rawPath, callCWD); ok && !slices.Contains(out, rel) {
			out = append(out, rel)
		}
	}

	switch {
	case IsDirectReadTool(tool):
		for _, rawPath := range extractTraceReadPathArgs(fields) {
			add(rawPath, cwd)
		}
	case normTool == "exec":
		if command.Ambiguous {
			return nil
		}
		js := extractExecCodeText(fields)
		if js == "" {
			js = command.Text
		}
		for _, call := range ExtractCodeModeExecCommands(js) {
			callCWD := call.Workdir
			if callCWD == "" {
				callCWD = cwd
			}
			for _, rawPath := range ExtractShellDirectReadPaths(call.Cmd) {
				add(rawPath, callCWD)
			}
		}
	case hooks.IsShellTraceTool(tool) || hooks.IsShellTraceTool(normTool):
		if command.Ambiguous || command.Text == "" {
			return nil
		}
		for _, rawPath := range ExtractShellDirectReadPaths(command.Text) {
			add(rawPath, cwd)
		}
	}
	return out
}

// ExtractCandidateDirectReadPaths extracts up to MaxSingleCallReadPaths unique,
// order-preserving repo-relative direct-read paths from a historical candidate.
func ExtractCandidateDirectReadPaths(cand DirectReadCandidate, proj PathProjector) []string {
	if proj == nil {
		return nil
	}
	normTool := normalizeReadToolName(cand.ToolName)
	if normTool == "" {
		return nil
	}
	cwd := strings.TrimSpace(cand.CWD)
	var out []string
	add := func(rawPath, callCWD string) {
		if len(out) >= MaxSingleCallReadPaths {
			return
		}
		if rel, ok := proj(rawPath, callCWD); ok && !slices.Contains(out, rel) {
			out = append(out, rel)
		}
	}

	switch {
	case IsDirectReadTool(cand.ToolName):
		for _, rawPath := range cand.PathArgs {
			add(rawPath, cwd)
		}
	case normTool == "exec":
		for _, call := range ExtractCodeModeExecCommands(cand.Command) {
			callCWD := call.Workdir
			if callCWD == "" {
				callCWD = cwd
			}
			for _, rawPath := range ExtractShellDirectReadPaths(call.Cmd) {
				add(rawPath, callCWD)
			}
		}
	case hooks.IsShellTraceTool(cand.ToolName) || hooks.IsShellTraceTool(normTool):
		for _, rawPath := range ExtractShellDirectReadPaths(cand.Command) {
			add(rawPath, cwd)
		}
	}
	return out
}

var directReadCWDPriority = []string{"cwd", "workdir", "working_directory", "workspace", "root_path"}

func extractLayerCWD(layer map[string]any) string {
	keys := slices.Sorted(maps.Keys(layer))
	for _, want := range directReadCWDPriority {
		for _, key := range keys {
			if strings.ToLower(strings.TrimSpace(key)) != want {
				continue
			}
			if text, ok := layer[key].(string); ok {
				if trimmed := strings.TrimSpace(text); trimmed != "" {
					return trimmed
				}
			}
		}
	}
	return ""
}

// extractTraceCWD resolves the effective working directory for a trace event.
// Tool-level parameter containers (depth 1) take precedence over outer event
// metadata (depth 0), and within each layer keys are checked in deterministic
// priority order: cwd -> workdir -> working_directory -> workspace -> root_path.
func extractTraceCWD(fields map[string]any) string {
	for _, key := range slices.Sorted(maps.Keys(fields)) {
		if !directReadEnvelopeKeys[strings.ToLower(strings.TrimSpace(key))] {
			continue
		}
		switch v := fields[key].(type) {
		case map[string]any:
			if found := extractLayerCWD(v); found != "" {
				return found
			}
		case string:
			var nested map[string]any
			if json.Unmarshal([]byte(v), &nested) == nil {
				if found := extractLayerCWD(nested); found != "" {
					return found
				}
			}
		}
	}
	return extractLayerCWD(fields)
}

func normalizeRawReadPathValue(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	if rest, ok := strings.CutPrefix(trimmed, "file://"); ok {
		if strings.HasPrefix(rest, "/") {
			return rest
		}
	}
	return trimmed
}

func extractTraceReadPathArgs(fields map[string]any) []string {
	var paths []string
	addPath := func(raw string) {
		if normalized := normalizeRawReadPathValue(raw); normalized != "" {
			paths = append(paths, normalized)
		}
	}
	var visit func(layer map[string]any, depth int)
	visit = func(layer map[string]any, depth int) {
		for _, key := range slices.Sorted(maps.Keys(layer)) {
			raw := layer[key]
			name := strings.ToLower(strings.TrimSpace(key))
			switch value := raw.(type) {
			case string:
				switch {
				case directReadPathKeys[name]:
					addPath(value)
				case directReadEnvelopeKeys[name] && depth == 0:
					var nested map[string]any
					if json.Unmarshal([]byte(value), &nested) == nil {
						visit(nested, depth+1)
					}
				}
			case []any:
				if directReadPathListKeys[name] {
					for _, item := range value {
						switch entry := item.(type) {
						case string:
							addPath(entry)
						case map[string]any:
							if depth < 2 {
								visit(entry, depth+1)
							}
						}
					}
				}
			case []string:
				if directReadPathListKeys[name] {
					for _, text := range value {
						addPath(text)
					}
				}
			case map[string]any:
				if directReadEnvelopeKeys[name] && depth == 0 {
					visit(value, depth+1)
				}
			}
		}
	}
	visit(fields, 0)
	return paths
}

func extractLayerExecCode(layer map[string]any) string {
	keys := slices.Sorted(maps.Keys(layer))
	for _, want := range []string{"code", "script", "input", "cmd", "command"} {
		for _, key := range keys {
			if strings.ToLower(strings.TrimSpace(key)) != want {
				continue
			}
			if text, ok := layer[key].(string); ok {
				if trimmed := strings.TrimSpace(text); trimmed != "" {
					return trimmed
				}
			}
		}
	}
	return ""
}

func extractExecCodeText(fields map[string]any) string {
	// Prefer decoded nested parameter envelopes before outer raw fields so
	// JSON-encoded arguments like `{"code":"..."}` are unwrapped properly.
	for _, key := range slices.Sorted(maps.Keys(fields)) {
		if !directReadEnvelopeKeys[strings.ToLower(strings.TrimSpace(key))] {
			continue
		}
		switch v := fields[key].(type) {
		case map[string]any:
			if code := extractLayerExecCode(v); code != "" {
				return code
			}
		case string:
			var nested map[string]any
			if json.Unmarshal([]byte(v), &nested) == nil {
				if code := extractLayerExecCode(nested); code != "" {
					return code
				}
			} else if trimmed := strings.TrimSpace(v); trimmed != "" {
				return trimmed
			}
		}
	}
	return extractLayerExecCode(fields)
}

// ExtractCodeModeExecCommands scans a JS snippet for literal
// `tools.exec_command({ ... })` invocations and extracts pure single/double
// quoted string literal `cmd` and optional `workdir` fields. Calls with
// template literals, concatenations, unsafe escape sequences, or non-literal
// `cmd`/`workdir` values are conservatively skipped.
func ExtractCodeModeExecCommands(js string) []ExecCommandCall {
	if !strings.Contains(js, "exec_command") {
		return nil
	}
	var calls []ExecCommandCall
	var tmplBraceDepths []int
	canStartRegex := true
	n := len(js)
	for i := 0; i < n; {
		c := js[i]
		// Skip whitespace without changing regex context.
		if c == ' ' || c == '\t' || c == '\r' || c == '\n' {
			i++
			continue
		}
		// Skip JS line comments.
		if c == '/' && i+1 < n && js[i+1] == '/' {
			i += 2
			for i < n && js[i] != '\n' {
				i++
			}
			continue
		}
		// Skip JS block comments.
		if c == '/' && i+1 < n && js[i+1] == '*' {
			i += 2
			for i+1 < n && !(js[i] == '*' && js[i+1] == '/') {
				i++
			}
			if i+1 < n {
				i += 2
			}
			continue
		}
		// Skip JS regex literal when in expression-start context.
		if c == '/' && canStartRegex {
			i = skipJSRegexLiteral(js, i)
			canStartRegex = false
			continue
		}
		// Skip single/double-quoted JS string literals.
		if c == '\'' || c == '"' {
			i = skipJSString(js, i)
			canStartRegex = false
			continue
		}
		// Handle JS template literals, including nested `${ ... }` expressions.
		if c == '`' {
			var enteredExpr bool
			i, enteredExpr = scanJSTemplateSegment(js, i+1)
			if enteredExpr {
				tmplBraceDepths = append(tmplBraceDepths, 0)
				canStartRegex = true
			} else {
				canStartRegex = false
			}
			continue
		}
		// Track brace depth inside template `${ ... }` interpolations.
		if c == '{' {
			if len(tmplBraceDepths) > 0 {
				tmplBraceDepths[len(tmplBraceDepths)-1]++
			}
			canStartRegex = true
			i++
			continue
		}
		if c == '}' {
			if len(tmplBraceDepths) > 0 {
				top := len(tmplBraceDepths) - 1
				if tmplBraceDepths[top] == 0 {
					tmplBraceDepths = tmplBraceDepths[:top]
					var enteredExpr bool
					i, enteredExpr = scanJSTemplateSegment(js, i+1)
					if enteredExpr {
						tmplBraceDepths = append(tmplBraceDepths, 0)
						canStartRegex = true
					} else {
						canStartRegex = false
					}
					continue
				}
				tmplBraceDepths[top]--
			}
			canStartRegex = false
			i++
			continue
		}
		if strings.HasPrefix(js[i:], "tools") && (i == 0 || !isJSIdentChar(js[i-1])) {
			j := skipJSWSAndComments(js, i+len("tools"))
			if j < n && js[j] == '.' {
				j = skipJSWSAndComments(js, j+1)
				if strings.HasPrefix(js[j:], "exec_command") &&
					(j+len("exec_command") == n || !isJSIdentChar(js[j+len("exec_command")])) {
					j = skipJSWSAndComments(js, j+len("exec_command"))
					if j < n && js[j] == '(' {
						j = skipJSWSAndComments(js, j+1)
						if j < n && js[j] == '{' {
							call, nextPos, ok := parseExecCommandObject(js, j)
							if ok {
								calls = append(calls, call)
							}
							i = nextPos
							canStartRegex = false
							continue
						}
					}
				}
			}
		}
		// Scan identifiers/keywords to keep regex-start context accurate.
		if isJSIdentStart(c) {
			start := i
			i++
			for i < n && isJSIdentChar(js[i]) {
				i++
			}
			canStartRegex = jsKeywordAllowsRegex(js[start:i])
			continue
		}
		if c >= '0' && c <= '9' {
			i++
			for i < n && (isJSIdentChar(js[i]) || js[i] == '.') {
				i++
			}
			canStartRegex = false
			continue
		}
		switch c {
		case '(', '[', ',', ';', ':', '=', '!', '?', '&', '|', '^', '~', '+', '-', '*', '%', '<', '>', '/':
			canStartRegex = true
		case ')', ']':
			canStartRegex = false
		}
		i++
	}
	return calls
}

func jsKeywordAllowsRegex(word string) bool {
	switch word {
	case "return", "typeof", "void", "delete", "throw", "new", "in", "instanceof", "case", "of", "await", "yield":
		return true
	}
	return false
}

func skipJSRegexLiteral(s string, i int) int {
	n := len(s)
	i++ // consume opening '/'
	inClass := false
	for i < n {
		c := s[i]
		if c == '\\' {
			i += 2
			continue
		}
		if c == '\n' || c == '\r' {
			// Unterminated regex literal; stop at line end.
			return i
		}
		if c == '[' {
			inClass = true
		} else if c == ']' {
			inClass = false
		} else if c == '/' && !inClass {
			i++ // consume closing '/'
			for i < n && ((s[i] >= 'a' && s[i] <= 'z') || (s[i] >= 'A' && s[i] <= 'Z')) {
				i++
			}
			return i
		}
		i++
	}
	return n
}

func scanJSTemplateSegment(s string, i int) (int, bool) {
	n := len(s)
	for i < n {
		c := s[i]
		if c == '\\' {
			i += 2
			continue
		}
		if c == '`' {
			return i + 1, false
		}
		if c == '$' && i+1 < n && s[i+1] == '{' {
			return i + 2, true
		}
		i++
	}
	return n, false
}

func isJSIdentChar(c byte) bool {
	return c == '_' || c == '$' || (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9')
}

func isJSIdentStart(c byte) bool {
	return c == '_' || c == '$' || (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')
}

func skipJSWSAndComments(s string, i int) int {
	n := len(s)
	for i < n {
		c := s[i]
		if c == ' ' || c == '\t' || c == '\r' || c == '\n' {
			i++
			continue
		}
		if c == '/' && i+1 < n && s[i+1] == '/' {
			i += 2
			for i < n && s[i] != '\n' {
				i++
			}
			continue
		}
		if c == '/' && i+1 < n && s[i+1] == '*' {
			i += 2
			for i+1 < n && !(s[i] == '*' && s[i+1] == '/') {
				i++
			}
			if i+1 < n {
				i += 2
			}
			continue
		}
		break
	}
	return i
}

func skipJSString(s string, i int) int {
	quote := s[i]
	i++
	n := len(s)
	for i < n {
		c := s[i]
		if c == '\\' {
			i += 2
			continue
		}
		if c == quote {
			return i + 1
		}
		i++
	}
	return n
}

func parseJSStringLiteral(s string, i int) (string, int, bool) {
	if i >= len(s) || (s[i] != '\'' && s[i] != '"') {
		return "", i, false
	}
	quote := s[i]
	i++
	var b strings.Builder
	for i < len(s) {
		c := s[i]
		if c == quote {
			return b.String(), i + 1, true
		}
		if c == '\n' || c == '\r' {
			return "", i, false
		}
		if c == '\\' {
			if i+1 >= len(s) {
				return "", i, false
			}
			i++
			switch s[i] {
			case '\\', '\'', '"', '/':
				b.WriteByte(s[i])
			case 'n':
				b.WriteByte('\n')
			case 'r':
				b.WriteByte('\r')
			case 't':
				b.WriteByte('\t')
			default:
				// Reject hex/unicode/octal/unknown escapes (e.g. \x3e, \u003e, \0)
				// so obfuscated shell operators can never be misread as literals.
				return "", i, false
			}
			i++
			continue
		}
		b.WriteByte(c)
		i++
	}
	return "", len(s), false
}

// parseExecCommandObject parses a JS object literal starting at '{' (pos i)
// and returns (call, indexAfterClosingBrace, ok).
func parseExecCommandObject(s string, i int) (ExecCommandCall, int, bool) {
	n := len(s)
	if i >= n || s[i] != '{' {
		return ExecCommandCall{}, i + 1, false
	}
	i++ // consume '{'
	var call ExecCommandCall
	seenCmd := false
	seenWorkdir := false
	invalid := false

	for i < n {
		i = skipJSWSAndComments(s, i)
		if i >= n {
			return ExecCommandCall{}, n, false
		}
		if s[i] == '}' {
			i++
			return call, i, !invalid && seenCmd && call.Cmd != ""
		}

		// Parse property key (identifier or single/double-quoted string).
		var key string
		if s[i] == '\'' || s[i] == '"' {
			var ok bool
			key, i, ok = parseJSStringLiteral(s, i)
			if !ok {
				return ExecCommandCall{}, skipToClosingBrace(s, i), false
			}
		} else if isJSIdentStart(s[i]) {
			start := i
			i++
			for i < n && isJSIdentChar(s[i]) {
				i++
			}
			key = s[start:i]
		} else {
			// Computed property or spread syntax (e.g. ...opts) -> bail conservatively.
			return ExecCommandCall{}, skipToClosingBrace(s, i), false
		}

		i = skipJSWSAndComments(s, i)
		if i >= n || s[i] != ':' {
			// Shorthand property like { cmd } is a variable reference, not a literal.
			return ExecCommandCall{}, skipToClosingBrace(s, i), false
		}
		i++ // consume ':'
		i = skipJSWSAndComments(s, i)

		switch key {
		case "cmd", "workdir":
			val, nextPos, ok := parseJSStringLiteral(s, i)
			if !ok {
				invalid = true
				i = skipJSPropertyValue(s, i)
			} else {
				after := skipJSWSAndComments(s, nextPos)
				// Value must terminate at ',' or '}' — reject concatenations like "cat " + file.
				if after >= n || (s[after] != ',' && s[after] != '}') {
					invalid = true
					i = skipJSPropertyValue(s, nextPos)
				} else {
					i = after
					if key == "cmd" {
						if seenCmd {
							invalid = true
						}
						seenCmd = true
						call.Cmd = val
					} else {
						if seenWorkdir {
							invalid = true
						}
						seenWorkdir = true
						call.Workdir = val
					}
				}
			}
		default:
			i = skipJSPropertyValue(s, i)
		}

		i = skipJSWSAndComments(s, i)
		if i < n && s[i] == ',' {
			i++
			continue
		}
		if i < n && s[i] == '}' {
			i++
			return call, i, !invalid && seenCmd && call.Cmd != ""
		}
		return ExecCommandCall{}, skipToClosingBrace(s, i), false
	}
	return ExecCommandCall{}, n, false
}

func skipJSPropertyValue(s string, i int) int {
	n := len(s)
	depthBrace, depthBrack, depthParen := 0, 0, 0
	for i < n {
		c := s[i]
		if c == '/' && i+1 < n && (s[i+1] == '/' || s[i+1] == '*') {
			i = skipJSWSAndComments(s, i)
			continue
		}
		if c == '\'' || c == '"' || c == '`' {
			i = skipJSString(s, i)
			continue
		}
		switch c {
		case '{':
			depthBrace++
		case '}':
			if depthBrace == 0 && depthBrack == 0 && depthParen == 0 {
				return i
			}
			if depthBrace > 0 {
				depthBrace--
			}
		case '[':
			depthBrack++
		case ']':
			if depthBrack > 0 {
				depthBrack--
			}
		case '(':
			depthParen++
		case ')':
			if depthParen > 0 {
				depthParen--
			}
		case ',':
			if depthBrace == 0 && depthBrack == 0 && depthParen == 0 {
				return i
			}
		}
		i++
	}
	return n
}

func skipToClosingBrace(s string, i int) int {
	n := len(s)
	depth := 1
	for i < n && depth > 0 {
		c := s[i]
		if c == '/' && i+1 < n && (s[i+1] == '/' || s[i+1] == '*') {
			i = skipJSWSAndComments(s, i)
			continue
		}
		if c == '\'' || c == '"' || c == '`' {
			i = skipJSString(s, i)
			continue
		}
		if c == '{' {
			depth++
		} else if c == '}' {
			depth--
		}
		i++
	}
	return i
}
