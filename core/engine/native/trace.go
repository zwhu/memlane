// SPDX-License-Identifier: Apache-2.0
// Adapted from Cognee ec6f40859e5f2df9e7862dde27d580ac3268ed43,
// coding_turns.py and trace_phases.py. See prompts/NOTICE.

package native

import (
	"cmp"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"maps"
	"path"
	"regexp"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"
)

func wordSet(words string) map[string]bool {
	result := map[string]bool{}
	for word := range strings.FieldsSeq(words) {
		result[word] = true
	}
	return result
}

var (
	exploreTools = wordSet(`glob grep ls notebookread read webfetch websearch read_file view view_file list list_files search
search_files web_search web_fetch find get_file_content`)
	changeTools           = wordSet(`edit multiedit notebookedit write edit_file write_file apply_patch patch replace replace_in_file create_file delete_file update_file`)
	shellTools            = wordSet(`bash shell shell_command shellcommand local_shell localshell exec exec_command execcommand run_command runcommand run_terminal_cmd runterminalcmd terminal terminal_exec terminalexec powershell command`)
	readOnlyPrograms      = wordSet(`[ ag awk basename bat cat cmp column comm cut date df diff dirname du egrep env exa eza fd fgrep file find grep head hexdump hostname id jq less ll locate look ls lsof md5sum mdfind more nl od printenv printf ps pwd readlink realpath rev rg sha256sum shasum sort stat strings tac tail test top tr tree type uname uniq wc whereis which whoami xxd yq gofmt`)
	fileModifyingPrograms = wordSet(`bzip2 chgrp chmod chown cp dd gunzip gzip install ln mkdir mv patch rm rmdir rsync shred sqlite3 tar tee touch truncate unzip xz zip apply_patch`)
	readOnlyGit           = wordSet(`blame cat-file check-ignore config count-objects describe diff diff-index diff-tree for-each-ref grep help log ls-files ls-tree merge-base name-rev reflog remote rev-list rev-parse shortlog show status var version`)
	filterPrograms        = wordSet(`awk cat column cut egrep fgrep fold grep head jq less more nl rg sed sort tac tail tee tr uniq wc xargs yq`)
	noPhasePrograms       = wordSet(`! && . : alias builtin case cd clear command declare do doas done echo elif else esac eval exec exit export false fi for function history if in let local nohup popd pushd read readonly return select set shift sleep source sudo then time trap true typeset ulimit umask unalias unset until wait while { || }`)
	shellWrappers         = wordSet(`builtin command doas env exec nohup sudo time nice timeout`)
	scratchPrefixes       = []string{"/dev/null", "/tmp", "/var/tmp", "/var/folders", "/private/tmp", "/private/var/folders"}
	pythonStdlibShort     = wordSet(`json sys os re math pathlib datetime collections itertools functools base64 hashlib csv io time typing urllib http`)
	wrapperValueOpts      = map[string]map[string]bool{
		"sudo": wordSet(`-u --user -g --group`), "nice": wordSet(`-n --adjustment`),
		"timeout": wordSet(`-k --kill-after -s --signal`), "env": wordSet(`-u --unset -C --chdir`),
		"git": wordSet(`-C -c --git-dir --work-tree`),
	}
)

type shellCommand struct {
	args         []string
	script       string
	piped, write bool
}

// shellCommands splits a shell trace into coarse commands for phase tagging,
// respecting quotes and heredocs without implementing a full shell parser.
func shellCommands(command string) []shellCommand {
	var out []shellCommand
	var cur shellCommand
	var heredocs []struct {
		idx   int
		delim string
	}
	var redir string
	for s := strings.TrimLeft(command, " \t\r"); s != ""; s = strings.TrimLeft(s, " \t\r") {
		if s[0] == '#' {
			if i := strings.IndexByte(s, '\n'); i >= 0 {
				s = s[i:]
				continue
			}
			break
		}
		tok, rest, isOp := scanShellPiece(s)
		if len(rest) == len(s) {
			break
		}
		s = rest
		if !isOp {
			switch redir {
			case "<<", "<<-":
				heredocs = append(heredocs, struct {
					idx   int
					delim string
				}{len(out), tok})
			case ">":
				cur.write = cur.write || !scratch(tok)
			case "":
				cur.args = append(cur.args, tok)
			}
			redir = ""
			continue
		}
		switch tok {
		case "\n", ";", "&&", "&", "||", "|":
			out = append(out, cur)
			cur, redir = shellCommand{piped: tok == "|"}, ""
			if tok == "\n" && len(heredocs) > 0 {
				for _, hd := range heredocs {
					body := s
					for s != "" {
						line, after, _ := strings.Cut(s, "\n")
						end := len(body) - len(s)
						s = after
						if strings.TrimLeft(line, "\t") == hd.delim {
							body = body[:end]
							break
						}
					}
					out[hd.idx].script += body
				}
				heredocs = nil
			}
		case "<<", "<<-", "<", "<<<":
			redir = tok
		default:
			if strings.HasPrefix(strings.TrimLeft(tok, "0123456789&"), ">") && !strings.Contains(strings.TrimPrefix(tok, "&"), ">&") {
				redir = ">"
			}
		}
	}
	return append(out, cur)
}

func scanShellPiece(s string) (string, string, bool) {
	if s[0] == '&' || s[0] >= '0' && s[0] <= '9' {
		t := strings.TrimLeft(s, "0123456789")
		if s[0] == '&' {
			t = s[1:]
		}
		if strings.HasPrefix(t, ">") {
			_, rest, _ := scanShellPiece(t)
			return s[:len(s)-len(rest)], rest, true
		}
	}
	for _, op := range []string{"<<<", "<<-", "<<", "<", "&&", "||", ">>", ">|", ";", "|", "&", "\n", ">"} {
		if !strings.HasPrefix(s, op) {
			continue
		}
		rest := s[len(op):]
		if op == ">" && strings.HasPrefix(rest, "&") {
			if tail := strings.TrimLeft(rest[1:], "0123456789-"); len(tail) < len(rest)-1 {
				return s[:len(s)-len(tail)], tail, true
			}
		}
		return op, rest, true
	}
	var word strings.Builder
	var quote byte
	for i := 0; i < len(s); i++ {
		ch := s[i]
		switch {
		case quote != 0 && ch == quote:
			quote = 0
		case quote == 0 && strings.ContainsRune(" \t\r\n<>&;|", rune(ch)):
			return word.String(), s[i:], false
		case quote == 0 && (ch == '\'' || ch == '"' || ch == '`'):
			quote = ch
		case ch == '\\' && quote != '\'' && i+1 < len(s):
			if quote == '"' && !strings.ContainsRune("$`\"\\\n", rune(s[i+1])) {
				word.WriteByte(ch)
				continue
			}
			i++
			if s[i] != '\n' {
				word.WriteByte(s[i])
			}
		default:
			word.WriteByte(ch)
		}
	}
	if quote != 0 {
		return "", s, false
	}
	return word.String(), "", false
}

func scratch(name string) bool {
	return strings.HasPrefix(name, "$") || slices.ContainsFunc(scratchPrefixes, func(p string) bool {
		return name == p || strings.HasPrefix(name, p+"/")
	})
}

func scratchOnly(args []string) bool {
	found := false
	for _, arg := range args {
		if !strings.HasPrefix(arg, "-") {
			if !scratch(arg) {
				return false
			}
			found = true
		}
	}
	return found
}

func shellPhase(command string, depth int) TracePhase {
	var phase TracePhase
	for _, part := range shellCommands(command) {
		switch commandPhase(part, depth) {
		case PhaseChange:
			return PhaseChange
		case PhaseVerify:
			phase = PhaseVerify
		case PhaseExplore:
			phase = cmp.Or(phase, PhaseExplore)
		}
	}
	return phase
}

func skipShellOpts(args []string, prog string) []string {
	for len(args) > 0 && strings.HasPrefix(args[0], "-") {
		step := 1
		if len(args) > 1 && wrapperValueOpts[prog][args[0]] {
			step = 2
		}
		args = args[step:]
	}
	return args
}

func commandPhase(part shellCommand, depth int) TracePhase {
	if part.write {
		return PhaseChange
	}
	words := part.args
	for len(words) > 0 {
		prog := path.Base(words[0])
		if !shellWrappers[prog] && !strings.Contains(words[0], "=") {
			break
		}
		words = skipShellOpts(words[1:], prog)
		if prog == "timeout" && len(words) > 0 {
			words = words[1:]
		}
	}
	if len(words) == 0 {
		return ""
	}
	prog, args := path.Base(words[0]), words[1:]
	switch {
	case depth < 5 && (prog == "sh" || prog == "bash" || prog == "zsh" || prog == "fish"):
		for i, a := range args {
			if i+1 < len(args) && strings.HasPrefix(a, "-") && strings.Contains(a, "c") {
				return shellPhase(args[i+1], depth+1)
			}
		}
	case prog == "git":
		return gitPhase(skipShellOpts(args, "git"))
	case prog == "sed" && slices.ContainsFunc(args, func(a string) bool { return strings.HasPrefix(a, "-i") || a == "--in-place" }):
		files := slices.DeleteFunc(slices.Clone(args), func(a string) bool { return strings.HasPrefix(a, "-") || !strings.ContainsAny(a, "/.") })
		if scratchOnly(files) {
			return ""
		}
		return PhaseChange
	case prog == "find" && slices.ContainsFunc(args, func(a string) bool { return a == "-delete" || a == "-exec" || a == "-execdir" }),
		prog == "gofmt" && slices.Contains(args, "-w"):
		return PhaseChange
	case prog == "python" || prog == "python2" || prog == "pypy" || prog == "pypy3" || strings.HasPrefix(prog, "python3"):
		if len(args) > 1 && args[0] == "-c" {
			return inlinePythonPhase(args[1])
		}
		if part.script != "" || len(args) > 0 && args[0] == "-" {
			return inlinePythonPhase(part.script)
		}
	case fileModifyingPrograms[prog]:
		if scratchOnly(args) {
			return ""
		}
		return PhaseChange
	case noPhasePrograms[prog], part.piped && filterPrograms[prog]:
		return ""
	case readOnlyPrograms[prog], filterPrograms[prog]:
		return PhaseExplore
	}
	return PhaseVerify
}

func gitPhase(args []string) TracePhase {
	if len(args) == 0 {
		return ""
	}
	sub, rest := args[0], args[1:]
	switch sub {
	case "config":
		if len(rest) < 2 || slices.ContainsFunc(rest, func(a string) bool {
			return slices.Contains([]string{"--get", "--get-all", "--get-regexp", "--get-urlmatch", "-l", "--list", "list", "get"}, a)
		}) {
			return PhaseExplore
		}
		return PhaseChange
	case "stash":
		if len(rest) > 0 && (rest[0] == "list" || rest[0] == "show") {
			return PhaseExplore
		}
	case "branch", "tag", "remote", "worktree":
		if len(rest) == 0 || slices.ContainsFunc(rest, func(a string) bool {
			return slices.Contains([]string{"-l", "--list", "-a", "-r", "-v", "-vv", "--all", "list", "show", "get-url"}, a)
		}) {
			return PhaseExplore
		}
	default:
		if readOnlyGit[sub] {
			return PhaseExplore
		}
	}
	return PhaseChange
}

func inlinePythonPhase(script string) TracePhase {
	for m := range strings.FieldsSeq("write_text write_bytes unlink rename replace touch mkdir remove rmdir makedirs dump safe_dump copy move rmtree") {
		if strings.Contains(script, "."+m+"(") {
			return PhaseChange
		}
	}
	for _, part := range strings.Split(script, "open(")[1:] {
		args, _, _ := strings.Cut(part, ")")
		_, mode, _ := strings.Cut(args, ",")
		mode = strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(mode), "mode="))
		if len(mode) > 1 && strings.ContainsRune(`"'`, rune(mode[0])) && strings.ContainsRune("wax", rune(mode[1])) {
			return PhaseChange
		}
	}
	for _, m := range []string{"subprocess", "os.system(", "os.exec", "os.popen(", "pty."} {
		if strings.Contains(script, m) {
			return PhaseVerify
		}
	}
	for _, stmt := range strings.FieldsFunc(script, func(r rune) bool { return r == '\n' || r == ';' }) {
		kw, imports, _ := strings.Cut(strings.TrimSpace(stmt), " ")
		if kw != "import" && kw != "from" {
			continue
		}
		for item := range strings.SplitSeq(imports, ",") {
			if f := strings.Fields(item); len(f) > 0 {
				if root, _, _ := strings.Cut(f[0], "."); !pythonStdlibShort[root] {
					return PhaseVerify
				}
			}
			if kw == "from" {
				break
			}
		}
	}
	return PhaseExplore
}

func traceCommand(params map[string]any) string {
	return cmp.Or(field(params, "command"), field(params, "cmd"), field(params, "input"))
}

func ClassifyTracePhase(row RawEntryRow) TracePhase {
	return readTraceFields(row).phase()
}

func (t traceFields) phase() TracePhase {
	tool := strings.ToLower(t.tool)
	switch {
	case exploreTools[tool]:
		return PhaseExplore
	case changeTools[tool]:
		for _, key := range []string{"path", "file_path", "filename"} {
			if scratch(field(t.params, key)) {
				return ""
			}
		}
		return PhaseChange
	case shellTools[tool]:
		return shellPhase(traceCommand(t.params), 0)
	}
	return ""
}

var traceSnippetKeys = [...]string{"exit_code", "exitCode", "error_message", "error", "stderr", "message", "file_path", "path", "command", "cmd", "input"}

func isOpaqueOrSensitiveTraceValue(key, value string) bool {
	switch strings.ToLower(strings.TrimSpace(key)) {
	case "password", "passwd", "secret", "token", "access_token", "refresh_token", "api_key", "apikey",
		"authorization", "cookie", "private_key", "ciphertext", "encrypted", "cipher", "fernet",
		"signature", "credential", "credentials":
		return true
	}
	value = strings.TrimSpace(value)
	if strings.HasPrefix(value, "gAAAAA") {
		decoded, err := base64.URLEncoding.DecodeString(value)
		if err == nil && len(decoded) >= 57 && decoded[0] == 0x80 {
			return true
		}
	}
	if parts := strings.SplitN(value, ".", 4); len(parts) == 3 {
		header, headerErr := base64.RawURLEncoding.DecodeString(parts[0])
		_, payloadErr := base64.RawURLEncoding.DecodeString(parts[1])
		_, signatureErr := base64.RawURLEncoding.DecodeString(parts[2])
		if headerErr == nil && len(header) > 0 && header[0] == '{' && json.Valid(header) && payloadErr == nil && signatureErr == nil {
			return true
		}
	}
	if begin, _, _ := strings.Cut(value, "\n"); strings.HasPrefix(begin, "-----BEGIN ") && strings.HasSuffix(strings.TrimSpace(begin), "PRIVATE KEY-----") {
		end := strings.Replace(strings.TrimSpace(begin), "BEGIN", "END", 1)
		if strings.HasSuffix(value, "\n"+end) {
			return true
		}
	}
	if media, data, ok := strings.Cut(value, ";base64,"); ok && strings.HasPrefix(media, "data:") && len(value) > 64 {
		_, err := base64.StdEncoding.DecodeString(data)
		return err == nil && data != ""
	}
	return false
}

const redactedTraceValue = "[redacted]"

func redactTraceParams(key string, value any) any {
	text, _ := value.(string)
	if isOpaqueOrSensitiveTraceValue(key, text) {
		return redactedTraceValue
	}
	switch v := value.(type) {
	case map[string]any:
		clean := make(map[string]any, len(v))
		for key, child := range v {
			clean[key] = redactTraceParams(key, child)
		}
		return clean
	case []any:
		clean := make([]any, len(v))
		for i, child := range v {
			clean[i] = redactTraceParams("", child)
		}
		return clean
	default:
		return value
	}
}

func writeTraceQueryValues(query *strings.Builder, value any, budget *int) {
	if *budget <= 1 {
		return
	}
	switch v := value.(type) {
	case map[string]any:
		for _, key := range slices.Sorted(maps.Keys(v)) {
			writeTraceQueryValues(query, v[key], budget)
		}
	case []any:
		for _, child := range v {
			writeTraceQueryValues(query, child, budget)
		}
	case string:
		if v = strings.TrimSpace(v); v != redactedTraceValue && v != "" {
			v = clipped(v, *budget-1)
			query.WriteByte('\n')
			query.WriteString(v)
			*budget -= 1 + utf8.RuneCountInString(v)
		}
	case float64, int, json.Number, bool:
		writeTraceQueryValues(query, fmt.Sprint(v), budget)
	}
}

func clippedTraceQuote(value string, budget int) string {
	prefix, truncated := truncateRunes(value, budget)
	if !truncated {
		return prefix
	}
	end := 0
	for i, r := range prefix {
		switch {
		case unicode.IsSpace(r):
			end = i
		case strings.ContainsRune("。，；：、！？）】」》", r):
			end = i + utf8.RuneLen(r)
		}
	}
	if next, _ := utf8.DecodeRuneInString(value[len(prefix):]); unicode.IsSpace(next) {
		end = len(prefix)
	}
	if end > 0 {
		return strings.TrimSpace(prefix[:end])
	}
	if hasHan(value) && !strings.ContainsFunc(value, func(r rune) bool {
		return unicode.IsSpace(r) || strings.ContainsRune("。，；：、！？）】」》", r)
	}) {
		return prefix
	}
	return ""
}

var distillTraceKeys = [...]string{"exit_code", "exitCode", "status", "error_message", "error", "stderr", "test_summary", "summary", "message", "file_path", "path", "command", "cmd", "input"}

func explorationRunKey(trace RawEntryRow) string {
	t := readTraceFields(trace)
	if t.phase() != PhaseExplore {
		return ""
	}
	for _, fields := range t.results() {
		switch strings.ToLower(field(fields, "status")) {
		case "", "success", "succeeded", "ok", "unknown":
		default:
			return ""
		}
		for _, key := range []string{"error", "error_message", "stderr", "test_summary", "is_error", "isError", "failed", "timed_out", "exit_code", "exitCode"} {
			switch fmt.Sprint(fields[key]) {
			case "<nil>", "", "0", "false":
			default:
				return ""
			}
		}
	}
	key := strings.ToLower(t.tool)
	if shellTools[key] {
		if args := strings.Fields(traceCommand(t.params)); len(args) > 0 {
			program := strings.ToLower(path.Base(args[0]))
			if readOnlyPrograms[program] || program == "git" {
				return key + "/" + program
			}
			return ""
		}
	}
	return key
}

var backgroundMarkers = strings.NewReplacer("[#", "［#", "[entry_id=", "［entry_id=", "</background_context>", "＜/background_context>")

var verificationSummaryPattern = regexp.MustCompile(`(?i)^(FAIL\b|PASS\b|ok[[:space:]]|FAILED\b|[0-9]+ (passed|failed|tests?)\b|test result:|tests?:|test suites:)`)

func verificationSummary(output string) string {
	var summary string
	for line := range strings.SplitSeq(output, "\n") {
		line = strings.TrimSpace(line)
		if verificationSummaryPattern.MatchString(line) {
			summary = line
		}
	}
	return summary
}

type traceFields struct {
	tool             string
	payload, params  map[string]any
	response, result map[string]any
}

func readTraceFields(trace RawEntryRow) traceFields {
	p := trace.Payload
	tool := cmp.Or(field(p, "origin_function"), field(p, "tool_name"), field(p, "tool"))
	params, _ := p["method_params"].(map[string]any)
	if params == nil {
		params, _ = p["tool_input"].(map[string]any)
	}
	if params == nil {
		params = p
	}
	response, _ := trace.Payload["method_return_value"].(map[string]any)
	result, _ := trace.Payload["result"].(map[string]any)
	return traceFields{tool, trace.Payload, params, response, result}
}

func (t traceFields) results() []map[string]any {
	return []map[string]any{t.response, t.result, t.payload}
}

func (t traceFields) errorDetail() string {
	if field(t.payload, "status") == "error" {
		return field(t.payload, "method_return_value")
	}
	return ""
}

func visitTraceFields(keys []string, fields []map[string]any, visit func(string, any) bool) {
	for _, key := range keys {
		for _, values := range fields {
			if visit(key, values[key]) {
				break
			}
		}
	}
}

func distillTraceContent(trace RawEntryRow) (string, string) {
	t := readTraceFields(trace)
	var summary, query strings.Builder
	toolText := clipped(strings.TrimSpace(t.tool), 160)
	if isOpaqueOrSensitiveTraceValue("", t.tool) {
		toolText = ""
	}
	summary.WriteString(toolText)
	query.WriteString(toolText)
	remaining := 400 - utf8.RuneCountInString(toolText)
	source := sourceEntryTexts{Kind: RawEntryKindTrace, ToolValues: traceSourceValues(trace.Payload)}
	hasField := false
	writeField := func(label, value string, includeInQuery bool) {
		n := utf8.RuneCountInString(label + value)
		if value == "" || n > remaining {
			return
		}
		hasField = true
		summary.WriteString(label)
		summary.WriteString(value)
		remaining -= n
		if includeInQuery {
			query.WriteByte('\n')
			query.WriteString(value)
		}
	}
	appendField := func(key, value string, limit int) {
		contextLabel := "\n" + key + ": "
		if isOpaqueOrSensitiveTraceValue(key, value) {
			writeField(contextLabel, redactedTraceValue, false)
			return
		}
		value = strings.TrimSpace(value)
		quoteLabel := "\n" + key + " (quote the value only):\n"
		budget := min(limit, remaining-utf8.RuneCountInString(quoteLabel))
		if budget >= minSourcePhraseRunes {
			quote := clippedTraceQuote(value, budget)
			if matchesSourcePhrase(source, "tool", quote) {
				writeField(quoteLabel, quote, true)
				return
			}
		}
		budget = min(limit, remaining-utf8.RuneCountInString(contextLabel))
		if budget > 0 {
			writeField(contextLabel, clipped(value, budget), true)
		}
	}
	if detail := t.errorDetail(); detail != "" {
		appendField("error", detail, 120)
	}
	if t.phase() == PhaseVerify {
	findSummary:
		for _, fields := range t.results() {
			for _, key := range []string{"test_summary", "summary", "stdout", "output"} {
				if line := verificationSummary(field(fields, key)); line != "" {
					appendField("test_summary", line, 120)
					break findSummary
				}
			}
		}
	}
	visitTraceFields(distillTraceKeys[:], append(t.results(), t.params), func(key string, value any) bool {
		switch v := value.(type) {
		case string:
			appendField(key, v, 160)
		case float64, int, json.Number, bool:
			writeField("\n"+key+": ", fmt.Sprint(v), true)
		default:
			return false
		}
		return true
	})
	if !hasField && len(t.params) > 0 {
		clean := redactTraceParams("", t.params)
		summary.WriteString(clipped("\nParameters (context): "+jsonList(clean), remaining))
		writeTraceQueryValues(&query, clean, &remaining)
	}
	return summary.String(), strings.TrimSpace(query.String())
}

func traceSnippet(trace RawEntryRow) string {
	t := readTraceFields(trace)
	var parts []string
	appendValue := func(key string, value any, limit int) {
		parts = append(parts, key+"="+clipped(fmt.Sprint(redactTraceParams(key, value)), limit))
	}
	if detail := t.errorDetail(); detail != "" {
		appendValue("error", detail, 120)
	}
	visitTraceFields(traceSnippetKeys[:], []map[string]any{t.params, t.payload, t.response}, func(key string, value any) bool {
		if value == nil || value == "" {
			return false
		}
		appendValue(key, value, 160)
		return true
	})
	if len(parts) == 0 {
		parts = append(parts, jsonList(redactTraceParams("", t.params)))
	}
	tool, _ := redactTraceParams("", t.tool).(string)
	return clipped(strings.TrimSpace(tool+" "+strings.Join(parts, " ")), 400)
}

func (block PhaseBlock) heading() string {
	return fmt.Sprintf("[Phase: %s, %d ops]\n", block.Phase, block.End-block.Start)
}

func SummarizeTraces(traces []RawEntryRow) string {
	var summary strings.Builder
	for _, block := range BuildPhaseBlocks(traces) {
		summary.WriteString(block.heading())
		for _, trace := range traces[block.Start:block.End] {
			fmt.Fprintf(&summary, "[entry_id=%s] %s\n", trace.ID, traceSnippet(trace))
		}
	}
	return summary.String()
}
