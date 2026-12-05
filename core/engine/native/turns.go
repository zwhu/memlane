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
	"time"
	"unicode"
	"unicode/utf8"
)

type RawEntryRow struct {
	ID, DatasetID, SessionID, UserID, AgentID string
	Kind                                      RawEntryKind
	ContentHash                               string
	Payload                                   map[string]any
	ContextDate                               string
	DistillState                              DistillState
	CreatedAt                                 string
}

type Turn struct {
	QAEntryID, QAID, Request, FinalAnswer, Feedback, ContextDate string
	QAContext                                                    map[string]any
	Start, End                                                   time.Time
	Traces                                                       []RawEntryRow
}

type TracePhase string

const (
	PhaseExplore TracePhase = "explore"
	PhaseVerify  TracePhase = "verify"
	PhaseChange  TracePhase = "change"
)

type PhaseBlock struct {
	Phase      TracePhase
	Start, End int // Half-open indexes into the trace slice.
}

type BudgetWindow struct {
	WindowIndex                  int
	LeadInContext, FormattedText string
	ClaimedEntryIDs              []string
	SessionDate                  string
	ReadOnlyQATexts              []string `json:"read_only_qa_texts,omitempty"`
	QueryText                    string   `json:"-"`
}

const (
	DefaultWindowMaxChars = 24000
	MaxQAQuestionRunes    = 3000
	MaxQAAnswerRunes      = 8000
	MaxLeadInRunes        = 1500
	MaxEntriesPerWindow   = 40
	maxWindowsPerRun      = 8
	minPartTraces         = 5
	maxParts              = 4
	smallUnitTraces       = 120
	tracesPerPart         = 30
)

func ParseEventTime(value any) time.Time {
	s, _ := value.(string)
	return parseTimestamp(s)
}

func eventTime(row RawEntryRow) time.Time {
	if t := ParseEventTime(row.Payload["time"]); !t.IsZero() {
		return t
	}
	return ParseEventTime(row.CreatedAt)
}

func sortedEntries(rows []RawEntryRow) []RawEntryRow {
	rows = slices.Clone(rows)
	slices.SortFunc(rows, func(a, b RawEntryRow) int {
		if order := eventTime(a).Compare(eventTime(b)); order != 0 {
			return order
		}
		return cmp.Compare(a.ID, b.ID)
	})
	return rows
}

func BuildTurns(rows []RawEntryRow) []Turn {
	var turns []Turn
	var traces []RawEntryRow
	for _, row := range sortedEntries(rows) {
		if row.Kind == RawEntryKindTrace {
			traces = append(traces, row)
			continue
		}
		if row.Kind != RawEntryKindQA {
			continue
		}
		p := row.Payload
		start := ParseEventTime(p["prompt_time"])
		if start.IsZero() && len(turns) > 0 {
			start = turns[len(turns)-1].End
		}
		qaContext, _ := p["context"].(map[string]any)
		if qaContext == nil {
			qaContext, _ = objectJSON(field(p, "context"))
		}
		turns = append(turns, Turn{QAEntryID: row.ID, QAID: field(p, "qa_id"), Request: field(p, "question"), FinalAnswer: field(p, "answer"), Feedback: field(p, "feedback"), ContextDate: row.ContextDate, QAContext: qaContext, Start: start, End: eventTime(row)})
	}
	return GroupByTurn(turns, traces)
}

func GroupByTurn(turns []Turn, traces []RawEntryRow) []Turn {
	turns = slices.Clone(turns)
	if len(turns) == 0 && len(traces) > 0 {
		turns = append(turns, Turn{})
	}
	for _, trace := range sortedEntries(traces) {
		index := len(turns) - 1
		if stamp := eventTime(trace); !stamp.IsZero() {
			for index > 0 && turns[index].Start.After(stamp) {
				index--
			}
		}
		turn := &turns[index]
		turn.Traces = append(turn.Traces, trace)
		if turn.ContextDate == "" {
			turn.ContextDate = trace.ContextDate
		}
	}
	return turns
}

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
	changeTools = wordSet(`edit multiedit notebookedit write edit_file write_file apply_patch patch replace replace_in_file
create_file delete_file update_file`)
	shellTools       = wordSet(`bash shell exec exec_command run_command terminal terminal_exec powershell command`)
	readOnlyPrograms = wordSet(`[ ag awk basename bat cat cmp column comm cut date df diff dirname du egrep env exa eza fd fgrep
file find grep head hexdump hostname id jq less ll locate look ls lsof md5sum mdfind more nl od
printenv printf ps pwd readlink realpath rev rg sha256sum shasum sort stat strings tac tail test top
tr tree type uname uniq wc whereis which whoami xxd yq gofmt`)
	verifyPrograms = wordSet(`ab bash behave black bun bundle cargo clang cmake conda coverage curl cypress deno docker dotnet
eslint flake8 gcc go gradle gradlew hatch http httpie hypothesis isort java javac jest kubectl make
mocha mvn mypy node nox npm npx pdm pip pip3 pipx playwright pnpm poetry pre-commit prettier pylint
pyright pytest python python3 rake rspec ruff sh swift terraform tox tsc ty uv uvx vitest wget wrk
xcodebuild yarn zsh`)
	fileModifyingPrograms = wordSet(`bzip2 chgrp chmod chown cp dd gunzip gzip install ln mkdir mv patch rm rmdir rsync shred sqlite3 tar
tee touch truncate unzip xz zip apply_patch`)
	readOnlyGit = wordSet(`blame cat-file check-ignore config count-objects describe diff diff-index diff-tree for-each-ref
grep help log ls-files ls-tree merge-base name-rev reflog remote rev-list rev-parse shortlog show
status var version`)
	filterPrograms = wordSet(`awk cat column cut egrep fgrep fold grep head jq less more nl rg sed sort tac tail tee tr uniq wc
xargs yq`)
	noPhasePrograms = wordSet(`! && . : alias builtin case cd clear command declare do doas done echo elif else esac eval exec exit
export false fi for function history if in let local nohup popd pushd read readonly return select
set shift sleep source sudo then time trap true typeset ulimit umask unalias unset until wait while
{ || }`)
	shellWrappers   = wordSet(`builtin command doas env exec nohup sudo time nice timeout`)
	scratchPrefixes = []string{"/dev/null", "/tmp", "/var/tmp", "/var/folders", "/private/tmp", "/private/var/folders"}
	pythonStdlib    = wordSet(`__future__ abc aifc antigravity argparse array ast asyncio atexit audioop base64 bdb binascii bisect
builtins bz2 cProfile calendar cgi cgitb chunk cmath cmd code codecs codeop cognee_scratch
collections colorsys compileall concurrent configparser contextlib contextvars copy copyreg crypt
csv ctypes curses dataclasses datetime dbm decimal difflib dis doctest email encodings ensurepip
enum errno faulthandler fcntl filecmp fileinput fnmatch fractions ftplib functools gc genericpath
getopt getpass gettext glob graphlib grp gzip hashlib heapq hmac html http idlelib imaplib imghdr
importlib inspect io ipaddress itertools json keyword lib2to3 linecache locale logging lzma mailbox
mailcap marshal math mimetypes mmap modulefinder msilib msvcrt multiprocessing netrc nis nntplib nt
ntpath nturl2path numbers opcode operator optparse os ossaudiodev pathlib pdb pickle pickletools
pipes pkgutil platform plistlib poplib posix posixpath pprint profile pstats pty pwd py_compile
pyclbr pydoc pydoc_data pyexpat queue quopri random re readline reprlib resource rlcompleter runpy
sched secrets select selectors shelve shlex shutil signal site smtplib sndhdr socket socketserver
spwd sqlite3 sre_compile sre_constants sre_parse ssl stat statistics string stringprep struct
subprocess sunau symtable sys sysconfig syslog tabnanny tarfile telnetlib tempfile termios textwrap
this threading time timeit tkinter token tokenize tomllib trace traceback tracemalloc tty turtle
turtledemo types typing unicodedata unittest urllib uu uuid venv warnings wave weakref webbrowser
winreg winsound wsgiref xdrlib xml xmlrpc zipapp zipfile zipimport zlib zoneinfo`)
	pythonWrite      = regexp.MustCompile(`open\([^)]*,\s*['"][wax]|\.(?:write_text|write_bytes|unlink|rename|replace|touch|mkdir)\(|\bshutil\.(?:copy|move|rmtree)|\bos\.(?:remove|unlink|rename|replace|makedirs|mkdir|rmdir)\(|\b(?:json|pickle|yaml)\.(?:safe_)?dump\(`)
	pythonSubprocess = regexp.MustCompile(`\bsubprocess\b|\bos\.(?:system\(|exec|popen\()|\bpty\.`)
	pythonImport     = regexp.MustCompile(`(?m)(?:^|;)\s*(?:from\s+([\w.]+)\s+import|import\s+([\w.]+(?:\s*,\s*[\w.]+)*))`)
)

type shellPart struct {
	words     []string
	piped     bool
	redirects []string
	heredoc   string
}

// splitShell keeps quoted separators intact and skips heredoc bodies. It
// records output redirects separately from operands for phase classification.
func splitShell(command string) []shellPart {
	var parts []shellPart
	var part shellPart
	var word strings.Builder
	var quote byte
	type hereDoc struct {
		delimiter string
		partIndex int
	}
	var heredocs []hereDoc
	var redirect, delimiter, started bool
	flushWord := func() {
		if !started {
			return
		}
		value := word.String()
		switch {
		case delimiter:
			heredocs = append(heredocs, hereDoc{delimiter: value, partIndex: len(parts)})
			delimiter = false
		case redirect:
			part.redirects = append(part.redirects, value)
			redirect = false
		default:
			part.words = append(part.words, value)
		}
		word.Reset()
		started = false
	}
	flushPart := func(piped bool) {
		flushWord()
		if len(part.words) > 0 || len(part.redirects) > 0 {
			parts = append(parts, part)
		}
		part = shellPart{piped: piped}
	}
	for i := 0; i < len(command); i++ {
		ch := command[i]
		if ch == '\\' && quote != '\'' && i+1 < len(command) &&
			(quote != '"' || strings.ContainsRune("$`\"\\\n", rune(command[i+1]))) {
			i++
			if command[i] != '\n' {
				word.WriteByte(command[i])
				started = true
			}
			continue
		}
		if quote != 0 {
			if ch == quote {
				quote = 0
			} else {
				word.WriteByte(ch)
			}
			continue
		}
		switch ch {
		case '\'', '"', '`':
			quote = ch
			started = true
		case ' ', '\t', '\r':
			flushWord()
		case '#':
			if started {
				word.WriteByte(ch)
				continue
			}
			for i+1 < len(command) && command[i+1] != '\n' {
				i++
			}
		case ';', '&', '|', '\n':
			if ch == '&' && i+1 < len(command) && command[i+1] == '>' {
				flushWord()
				redirect = true
				i++
				if i+1 < len(command) && command[i+1] == '>' {
					i++
				}
				continue
			}
			piped := ch == '|'
			if i+1 < len(command) && (ch == '&' || ch == '|') && command[i+1] == ch {
				i++
				piped = false
			}
			flushPart(piped)
			if ch == '\n' {
				for _, doc := range heredocs {
					bodyStart := min(i+1, len(command))
					bodyEnd := bodyStart
					for i+1 < len(command) {
						start := i + 1
						offset := strings.IndexByte(command[start:], '\n')
						i = len(command)
						if offset >= 0 {
							i = start + offset
						}
						if strings.TrimLeft(command[start:i], "\t") == doc.delimiter {
							break
						}
						bodyEnd = min(i+1, len(command))
					}
					if doc.partIndex < len(parts) {
						parts[doc.partIndex].heredoc += command[bodyStart:bodyEnd]
					}
				}
				heredocs = nil
			}
		case '<':
			flushWord()
			if i+1 < len(command) && command[i+1] == '<' {
				i++
				if i+1 < len(command) && command[i+1] == '<' {
					i++
					continue
				}
				if i+1 < len(command) && command[i+1] == '-' {
					i++
				}
				delimiter = true
			}
		case '>':
			if value := word.String(); value == "1" || value == "2" {
				word.Reset()
				started = false
			}
			flushWord()
			if i+1 < len(command) && (command[i+1] == '>' || command[i+1] == '|') {
				i++
			}
			if i+1 < len(command) && command[i+1] == '&' {
				i++
				for i+1 < len(command) && (command[i+1] == '-' || command[i+1] >= '0' && command[i+1] <= '9') {
					i++
				}
				continue
			}
			redirect = true
		default:
			word.WriteByte(ch)
			started = true
		}
	}
	flushPart(false)
	return parts
}

func scratch(name string) bool {
	if strings.HasPrefix(name, "$") {
		return true
	}
	for _, prefix := range scratchPrefixes {
		if name == prefix || strings.HasPrefix(name, prefix+"/") {
			return true
		}
	}
	return false
}
func scratchOnly(args []string) bool {
	found := false
	for _, arg := range args {
		if strings.HasPrefix(arg, "-") {
			continue
		}
		if !scratch(arg) {
			return false
		}
		found = true
	}
	return found
}

func phaseRank(phase TracePhase) int {
	switch phase {
	case PhaseChange:
		return 3
	case PhaseVerify:
		return 2
	case PhaseExplore:
		return 1
	default:
		return 0
	}
}

func shellPhase(command string, depth int) TracePhase {
	var highest TracePhase
	for _, part := range splitShell(command) {
		phase := commandPhase(part, depth)
		if phaseRank(phase) > phaseRank(highest) {
			highest = phase
		}
	}
	return highest
}
func wrapperOptionTakesValue(program, option string) bool {
	switch program {
	case "sudo":
		return slices.Contains([]string{"-u", "--user", "-g", "--group"}, option)
	case "nice":
		return option == "-n" || option == "--adjustment"
	case "timeout":
		return option == "-k" || option == "--kill-after" || option == "-s" || option == "--signal"
	case "env":
		return option == "-u" || option == "--unset" || option == "-C" || option == "--chdir"
	}
	return false
}

func commandPhase(part shellPart, depth int) TracePhase {
	for _, target := range part.redirects {
		if !scratch(target) {
			return PhaseChange
		}
	}
	words := part.words
	for len(words) > 0 {
		program := path.Base(words[0])
		if !shellWrappers[program] && !strings.Contains(words[0], "=") {
			break
		}
		words = words[1:]
		for len(words) > 0 && strings.HasPrefix(words[0], "-") {
			opt := words[0]
			words = words[1:]
			if wrapperOptionTakesValue(program, opt) && len(words) > 0 {
				words = words[1:]
			}
		}
		if program == "timeout" && len(words) > 0 {
			words = words[1:]
		}
	}
	if len(words) == 0 {
		return ""
	}
	program, args := path.Base(words[0]), words[1:]
	sedInPlace := program == "sed" && slices.ContainsFunc(args, func(arg string) bool {
		return strings.HasPrefix(arg, "-i") || arg == "--in-place"
	})
	if part.piped && filterPrograms[program] && !sedInPlace {
		return ""
	}
	switch {
	case depth < 5 && (program == "sh" || program == "bash" || program == "zsh" || program == "fish"):
		for i, arg := range args {
			if strings.HasPrefix(arg, "-") && strings.Contains(arg, "c") && i+1 < len(args) {
				return shellPhase(args[i+1], depth+1)
			}
		}
	case program == "git":
		return gitPhase(args)
	case program == "python" || program == "python2" || program == "pypy" || program == "pypy3" || strings.HasPrefix(program, "python3"):
		if len(args) > 1 && args[0] == "-c" {
			return pythonScriptPhase(args[1])
		}
		if part.heredoc != "" || len(args) > 0 && args[0] == "-" {
			return pythonScriptPhase(part.heredoc)
		}
		return PhaseVerify
	case sedInPlace:
		var files []string
		for _, arg := range args {
			if !strings.HasPrefix(arg, "-") && strings.ContainsAny(arg, "/.") {
				files = append(files, arg)
			}
		}
		if scratchOnly(files) {
			return ""
		}
		return PhaseChange
	case program == "find" && (slices.Contains(args, "-delete") || slices.Contains(args, "-exec")):
		return PhaseChange
	case fileModifyingPrograms[program]:
		if scratchOnly(args) {
			return ""
		}
		return PhaseChange
	case noPhasePrograms[program]:
		return ""
	case program == "gofmt" && slices.Contains(args, "-w"):
		return PhaseChange
	case readOnlyPrograms[program] || filterPrograms[program]:
		return PhaseExplore
	case verifyPrograms[program]:
		return PhaseVerify
	}
	return PhaseVerify // A project CLI or script is a run.
}

func gitPhase(args []string) TracePhase {
	for len(args) > 0 && strings.HasPrefix(args[0], "-") {
		option := args[0]
		args = args[1:]
		if len(args) > 0 && slices.Contains([]string{"-C", "-c", "--git-dir", "--work-tree"}, option) {
			args = args[1:]
		}
	}
	if len(args) == 0 {
		return ""
	}
	sub, rest := args[0], args[1:]
	switch sub {
	case "stash":
		if len(rest) > 0 && (rest[0] == "list" || rest[0] == "show") {
			return PhaseExplore
		}
	case "branch", "tag", "remote", "worktree":
		if len(rest) == 0 || slices.ContainsFunc(rest, func(arg string) bool {
			return slices.Contains([]string{"-l", "--list", "-a", "-r", "-v", "-vv", "--all", "list", "show", "get-url"}, arg)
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

func pythonScriptPhase(script string) TracePhase {
	if pythonWrite.MatchString(script) {
		return PhaseChange
	}
	if pythonSubprocess.MatchString(script) {
		return PhaseVerify
	}
	for _, match := range pythonImport.FindAllStringSubmatch(script, -1) {
		for _, name := range strings.Split(match[1]+match[2], ",") {
			root, _, _ := strings.Cut(strings.TrimSpace(name), ".")
			if !pythonStdlib[root] {
				return PhaseVerify
			}
		}
	}
	return PhaseExplore
}

func toolTrace(row RawEntryRow) (string, map[string]any) {
	p := row.Payload
	tool := field(p, "origin_function")
	if tool == "" {
		tool = field(p, "tool_name")
	}
	if tool == "" {
		tool = field(p, "tool")
	}
	params, _ := p["method_params"].(map[string]any)
	if params == nil {
		params, _ = p["tool_input"].(map[string]any)
	}
	if params == nil {
		params = p
	}
	return tool, params
}

func ClassifyTracePhase(row RawEntryRow) TracePhase {
	tool, params := toolTrace(row)
	tool = strings.ToLower(tool)
	switch {
	case exploreTools[tool]:
		return PhaseExplore
	case changeTools[tool]:
		for _, key := range []string{"path", "file_path", "filename"} {
			if scratch(field(params, key)) {
				return ""
			}
		}
		return PhaseChange
	case shellTools[tool]:
		for _, key := range []string{"command", "cmd", "input"} {
			if value := field(params, key); value != "" {
				return shellPhase(value, 0)
			}
		}
	}
	return ""
}

func BuildPhaseBlocks(traces []RawEntryRow) []PhaseBlock {
	var blocks []PhaseBlock
	previous := PhaseExplore
	for i, trace := range traces {
		phase := ClassifyTracePhase(trace)
		if phase == "" {
			phase = previous
		}
		if len(blocks) == 0 || phase != previous {
			blocks = append(blocks, PhaseBlock{Phase: phase, Start: i, End: i + 1})
		} else {
			blocks[len(blocks)-1].End = i + 1
		}
		previous = phase
	}
	if len(traces) < minPartTraces && len(blocks) > 0 {
		return []PhaseBlock{{Phase: blocks[0].Phase, Start: 0, End: len(traces)}}
	}
	limit := maxParts
	if len(traces) > smallUnitTraces {
		limit = (len(traces) + tracesPerPart - 1) / tracesPerPart
	}
	for len(blocks) > 1 {
		index := 0
		for i, block := range blocks {
			if block.End-block.Start < blocks[index].End-blocks[index].Start {
				index = i
			}
		}
		block := blocks[index]
		if len(blocks) <= limit && block.End-block.Start >= minPartTraces {
			break
		}
		neighbor := index - 1
		if index == 0 || index+1 < len(blocks) && blocks[index+1].End-blocks[index+1].Start < blocks[index-1].End-blocks[index-1].Start {
			neighbor = index + 1
		}
		merged := blocks[neighbor]
		merged.Start, merged.End = min(merged.Start, block.Start), max(merged.End, block.End)
		low, high := min(index, neighbor), max(index, neighbor)
		if low > 0 && blocks[low-1].Phase == merged.Phase {
			low--
			merged.Start = blocks[low].Start
		}
		if high+1 < len(blocks) && blocks[high+1].Phase == merged.Phase {
			high++
			merged.End = blocks[high].End
		}
		blocks = slices.Replace(blocks, low, high+1, merged)
	}
	return blocks
}

func clipped(s string, limit int) string {
	text, _ := truncateRunes(s, limit)
	return text
}

func clippedHeadTail(s string, limit int) string {
	if limit <= 0 {
		return ""
	}
	if utf8.RuneCountInString(s) <= limit {
		return s
	}
	const marker = "\n...[truncated]...\n"
	budget := limit - utf8.RuneCountInString(marker)
	if budget <= 20 {
		return clipped(s, limit)
	}
	headRunes := budget * 7 / 10
	tailRunes := budget - headRunes
	head := clipped(s, headRunes)
	tailStart := len(s)
	for range tailRunes {
		_, size := utf8.DecodeLastRuneInString(s[:tailStart])
		tailStart -= size
	}
	return head + marker + s[tailStart:]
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
	if ClassifyTracePhase(trace) != PhaseExplore {
		return ""
	}
	tool, params := toolTrace(trace)
	response, _ := trace.Payload["method_return_value"].(map[string]any)
	result, _ := trace.Payload["result"].(map[string]any)
	for _, fields := range []map[string]any{trace.Payload, response, result} {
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
	key := strings.ToLower(tool)
	if shellTools[key] {
		for _, fieldName := range []string{"command", "cmd", "input"} {
			if command := strings.Fields(field(params, fieldName)); len(command) > 0 {
				program := strings.ToLower(path.Base(command[0]))
				if readOnlyPrograms[program] || program == "git" {
					return key + "/" + program
				}
				return ""
			}
		}
	}
	return key
}

var backgroundMarkers = strings.NewReplacer("[#", "［#", "[entry_id=", "［entry_id=", "</background_context>", "＜/background_context>")

var verificationSummaryPattern = regexp.MustCompile(`(?i)^(FAIL|PASS|ok[[:space:]]|FAILED|[0-9]+ (passed|failed|tests?)|test result:|tests?:|test suites:)`)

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

func distillTraceSnippet(trace RawEntryRow) string {
	snippet, _ := distillTraceContent(trace)
	return snippet
}

func distillTraceContent(trace RawEntryRow) (string, string) {
	tool, params := toolTrace(trace)
	response, _ := trace.Payload["method_return_value"].(map[string]any)
	result, _ := trace.Payload["result"].(map[string]any)
	var summary, query strings.Builder
	var toolText string
	if !isOpaqueOrSensitiveTraceValue("", tool) {
		toolText = clipped(strings.TrimSpace(tool), 160)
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
	if detail, ok := trace.Payload["method_return_value"].(string); ok && field(trace.Payload, "status") == "error" {
		appendField("error", detail, 120)
	}
	if ClassifyTracePhase(trace) == PhaseVerify {
	findSummary:
		for _, fields := range []map[string]any{response, result, trace.Payload} {
			for _, key := range []string{"test_summary", "summary", "stdout", "output"} {
				if line := verificationSummary(field(fields, key)); line != "" {
					appendField("test_summary", line, 120)
					break findSummary
				}
			}
		}
	}
	for _, key := range distillTraceKeys {
		for _, fields := range []map[string]any{response, result, trace.Payload, params} {
			switch v := fields[key].(type) {
			case string:
				appendField(key, v, 160)
			case float64, int, json.Number, bool:
				writeField("\n"+key+": ", fmt.Sprint(v), true)
			default:
				continue
			}
			break
		}
	}
	if !hasField && len(params) > 0 {
		clean := redactTraceParams("", params)
		summary.WriteString(clipped("\nParameters (context): "+jsonList(clean), remaining))
		writeTraceQueryValues(&query, clean, &remaining)
	}
	return summary.String(), strings.TrimSpace(query.String())
}

func traceSnippet(trace RawEntryRow) string {
	tool, params := toolTrace(trace)
	response, _ := trace.Payload["method_return_value"].(map[string]any)
	var parts []string
	for _, key := range traceSnippetKeys {
		for _, fields := range []map[string]any{params, trace.Payload, response} {
			if value := fields[key]; value != nil && value != "" {
				parts = append(parts, fmt.Sprintf("%s=%s", key, clipped(fmt.Sprint(value), 160)))
				break
			}
		}
	}
	if detail, ok := trace.Payload["method_return_value"].(string); ok && field(trace.Payload, "status") == "error" {
		parts = append([]string{"error=" + clipped(detail, 120)}, parts...)
	}
	if len(parts) == 0 {
		parts = append(parts, jsonList(params))
	}
	return clipped(strings.TrimSpace(tool+" "+strings.Join(parts, " ")), 400)
}

func SummarizeTraces(traces []RawEntryRow) string {
	var summary strings.Builder
	for _, block := range BuildPhaseBlocks(traces) {
		fmt.Fprintf(&summary, "[Phase: %s, %d ops]\n", block.Phase, block.End-block.Start)
		for _, trace := range traces[block.Start:block.End] {
			fmt.Fprintf(&summary, "[entry_id=%s] %s\n", trace.ID, traceSnippet(trace))
		}
	}
	return summary.String()
}

func turnHeader(turn Turn) string {
	header := "User: " + clippedHeadTail(turn.Request, MaxQAQuestionRunes) + "\nAssistant: " + clippedHeadTail(turn.FinalAnswer, MaxQAAnswerRunes) + "\n"
	if turn.Feedback != "" {
		header += "Feedback: " + clipped(turn.Feedback, MaxLeadInRunes) + "\n"
	}
	return header
}

type windowFragment struct {
	ids         []string
	text, query string
	readOnly    string
	exploration string
	qa          bool
	phaseStart  int
	phaseLabel  string
}

type windowQAContext struct {
	label, header, question, answer string
}

func renderWindowLeadIn(blocks []windowQAContext, budget int) (string, []string, bool) {
	const userLabel, assistantLabel = "User: ", "\nAssistant: "
	var leadIn strings.Builder
	var texts []string
	var labels int
	allFit := true
	for i, block := range blocks {
		n := utf8.RuneCountInString(block.label)
		// Leave room for text and a newline after each association label.
		if labels+n+(i+1)*(len(userLabel)+2) > budget {
			blocks = blocks[:i]
			allFit = false
			break
		}
		labels += n
	}
	for i, block := range blocks {
		labelRunes := utf8.RuneCountInString(block.label)
		bodyBudget := (budget - labels) / (len(blocks) - i)
		body := clipped(block.header, bodyBudget)
		leadIn.WriteString(block.label)
		bodyRunes := utf8.RuneCountInString(body)
		separatorRunes := 0
		if !strings.HasSuffix(body, "\n") {
			if bodyRunes == bodyBudget {
				bodyRunes--
				body = clipped(body, bodyRunes)
			}
			separatorRunes = 1
		}
		leadIn.WriteString(body)
		if separatorRunes > 0 {
			leadIn.WriteByte('\n')
		}
		if question := clipped(block.question, max(0, bodyRunes-len(userLabel))); question != "" {
			texts = append(texts, question)
		}
		answerStart := len(userLabel) + utf8.RuneCountInString(block.question) + len(assistantLabel)
		if answer := clipped(block.answer, max(0, bodyRunes-answerStart)); answer != "" {
			texts = append(texts, answer)
		}
		budget -= labelRunes + bodyRunes + separatorRunes
		labels -= labelRunes
	}
	return leadIn.String(), texts, allFit
}

// PackBudgetWindows packs claimed entries in turn order, with read-only QA
// context kept separate from the tagged evidence.
func PackBudgetWindows(turns []Turn, expected []string, maxWindows int) ([]BudgetWindow, []string) {
	remaining := make(map[string]bool, len(expected))
	for _, id := range expected {
		remaining[id] = true
	}
	take := func(id string) bool {
		if !remaining[id] {
			return false
		}
		delete(remaining, id)
		return true
	}

	var windows []BudgetWindow
	var deferred []string
	var active BudgetWindow
	var contexts []windowQAContext
	var ordinal int
	var prior windowQAContext
	flush := func() {
		if len(active.ClaimedEntryIDs) == 0 {
			return
		}
		if maxWindows > 0 && len(windows) == maxWindows {
			deferred = append(deferred, active.ClaimedEntryIDs...)
		} else {
			active.WindowIndex = len(windows)
			windows = append(windows, active)
		}
		active, contexts, ordinal = BudgetWindow{}, nil, 0
	}
	for _, turn := range turns {
		qaContext := windowQAContext{
			header:   turnHeader(turn),
			question: clippedHeadTail(turn.Request, MaxQAQuestionRunes),
			answer:   clippedHeadTail(turn.FinalAnswer, MaxQAAnswerRunes),
		}
		hasContext := strings.TrimSpace(turn.Request+turn.FinalAnswer+turn.Feedback) != ""
		started, inWindow := false, false
		lastPhase := -1
		add := func(fragment windowFragment) {
			for {
				nextOrdinal := ordinal
				nextContexts := contexts
				var section string
				if !inWindow {
					nextOrdinal++
					turnLabel := fmt.Sprintf("Turn %d", nextOrdinal)
					heading := turnLabel
					if started {
						heading += " (continued)"
					}
					section = "[" + heading + "]\n"
					switch {
					case !fragment.qa && hasContext:
						block := qaContext
						block.label = "[Context for " + turnLabel + " — read-only, do not cite]\n"
						nextContexts = append(slices.Clip(contexts), block)
					case fragment.qa && ordinal == 0 && prior.header != "":
						nextContexts = []windowQAContext{prior}
					}
				}
				if fragment.phaseLabel != "" && (!inWindow || lastPhase != fragment.phaseStart) {
					section += fragment.phaseLabel
				}
				if fragment.readOnly != "" {
					nextContexts = append(slices.Clip(nextContexts), windowQAContext{label: "Feedback (read-only context): ", header: fragment.readOnly})
				}
				first := len(active.ClaimedEntryIDs) + 1
				tag := fmt.Sprintf("[#%d]", first)
				text := tag + " " + fragment.text
				if fragment.qa {
					text = fmt.Sprintf("%s [role=user] User: %s\n%s [role=assistant] Assistant: %s\n",
						tag, qaContext.question, tag, qaContext.answer)
				}
				if fragment.exploration != "" {
					text = fmt.Sprintf("[#%d]–[#%d] %d consecutive read-only operations (%s)\n",
						first, first+len(fragment.ids)-1, len(fragment.ids), fragment.exploration)
				}
				nextFormatted := active.FormattedText + section + text
				nextLeadIn, readOnlyQA, allContextsFit := renderWindowLeadIn(nextContexts, MaxLeadInRunes)
				formattedRunes := utf8.RuneCountInString(nextFormatted)
				if len(active.ClaimedEntryIDs) > 0 && (!allContextsFit || len(active.ClaimedEntryIDs)+len(fragment.ids) > MaxEntriesPerWindow ||
					formattedRunes+utf8.RuneCountInString(nextLeadIn) > DefaultWindowMaxChars) {
					flush()
					inWindow = false
					continue
				}
				if available := DefaultWindowMaxChars - formattedRunes; utf8.RuneCountInString(nextLeadIn) > available {
					nextLeadIn, readOnlyQA, _ = renderWindowLeadIn(nextContexts, available)
				}
				active.FormattedText, active.LeadInContext, active.ReadOnlyQATexts = nextFormatted, backgroundMarkers.Replace(nextLeadIn), readOnlyQA
				if fragment.query != "" {
					if active.QueryText != "" {
						active.QueryText += "\n"
					}
					active.QueryText += fragment.query
				}
				active.ClaimedEntryIDs = append(active.ClaimedEntryIDs, fragment.ids...)
				active.SessionDate = max(active.SessionDate, turn.ContextDate)
				contexts, ordinal = nextContexts, nextOrdinal
				started, inWindow, lastPhase = true, true, fragment.phaseStart
				return
			}
		}
		if take(turn.QAEntryID) {
			query := clipped(turn.Request, MaxQAQuestionRunes) + "\n" + clipped(turn.FinalAnswer, MaxQAAnswerRunes)
			add(windowFragment{ids: []string{turn.QAEntryID}, query: strings.TrimSpace(query), qa: true,
				readOnly: clipped(turn.Feedback, MaxLeadInRunes)})
		}
		for _, block := range BuildPhaseBlocks(turn.Traces) {
			label := fmt.Sprintf("[Phase: %s, %d ops]\n", block.Phase, block.End-block.Start)
			for i := block.Start; i < block.End; {
				trace := turn.Traces[i]
				i++
				if !take(trace.ID) {
					continue
				}
				fragment := windowFragment{ids: []string{trace.ID}, phaseStart: block.Start, phaseLabel: label}
				key := explorationRunKey(trace)
				limit := max(1, MaxEntriesPerWindow-len(active.ClaimedEntryIDs))
				for key != "" && i < block.End && len(fragment.ids) < limit {
					next := turn.Traces[i]
					if !remaining[next.ID] || explorationRunKey(next) != key {
						break
					}
					take(next.ID)
					fragment.ids = append(fragment.ids, next.ID)
					i++
				}
				if len(fragment.ids) > 1 {
					fragment.exploration = clipped(key, 100)
				} else {
					snippet, query := distillTraceContent(trace)
					fragment.text, fragment.query = snippet+"\n", query
				}
				add(fragment)
			}
		}
		if hasContext {
			prior = qaContext
			prior.label = "[Prior turn context — read-only, do not cite]\n"
		}
	}
	flush()
	return windows, deferred
}

func hasHan(s string) bool {
	return strings.ContainsFunc(s, func(r rune) bool { return unicode.Is(unicode.Han, r) })
}
