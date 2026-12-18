package tracepolicy

import (
	"path"
	"regexp"
	"slices"
	"strings"

	"github.com/zwhu/memlane/core/hooks"
)

type GateStatus string

const (
	SkipPolicy    GateStatus = "skipped_tool_policy"
	SkipLowSignal GateStatus = "skipped_low_signal_trace"
)

// Admission also receives compatible host names from externally provisioned
// agents. Keep these aliases local to admission and outcome handling.
func AdmissionHost(host string) string {
	switch hooks.TraceCommandKey(host) {
	case "claude", "claude-code", "claude_code":
		return "claude"
	case "trae":
		return hooks.HostTraeIDE
	default:
		return hooks.CanonicalHost(host)
	}
}

var fileWriteTraceTools = map[string]struct{}{
	"write_file": {}, "edit_file": {}, "multi_edit": {}, "multiedit": {},
	"apply_patch": {}, "replace_file_content": {}, "multi_replace_file_content": {},
	"write_to_file": {}, "create_file": {}, "delete_file": {},
	"edit": {}, "write": {}, "notebookedit": {}, "notebook_edit": {},
	"patch_file": {}, "str_replace_editor": {}, "str_replace_based_edit_tool": {},
	"file_edit": {}, "file_write": {},
}

// IsFileWriteTool reports whether the tool mutates local files directly.
// Matching traces are admitted with file-body parameters stripped so only
// paths and lightweight metadata are stored.
func IsFileWriteTool(name string) bool {
	key := hooks.TraceCommandKey(name)
	if _, ok := fileWriteTraceTools[key]; ok {
		return true
	}
	if _, tool, ok := strings.Cut(key, "__"); ok {
		if _, suffix, hasTool := strings.Cut(tool, "__"); hasTool {
			tool = suffix
		}
		_, matched := fileWriteTraceTools[tool]
		return matched
	}
	if idx := strings.LastIndexAny(key, ".:"); idx >= 0 {
		_, matched := fileWriteTraceTools[key[idx+1:]]
		return matched
	}
	return false
}

// LowSignalAutoTrace implements L2 pre-ingest admission for automatic traces:
// keep every failed or uncertain-exit trace; for successful or non-failing
// unknown traces, admit only high-signal whitelist actions (local file write
// tools, git history mutations, build/test/lint checks, and dependency/env
// changes) across all hosts.
func LowSignalAutoTrace(host string, fields map[string]any, command traceCommandInfo, uncertainExit bool) bool {
	if uncertainExit || traceAdmissionFailure(fields) {
		return false
	}
	switch strings.ToLower(strings.TrimSpace(stringField(fields, "status"))) {
	case "", "unknown", "success", "succeeded", "ok":
	default:
		return false
	}
	name := hooks.TraceCommandKey(traceTool(fields))
	if name == "" {
		return false
	}
	if !traceIdentityMatches(fields, name, hooks.TraceCommandKey, "origin_function", "tool_name") {
		return false
	}
	if host = AdmissionHost(host); host != "" && !traceIdentityMatches(fields, host, AdmissionHost, "host", "agent_kind") {
		return false
	}
	if IsFileWriteTool(name) {
		return false
	}
	if hooks.IsShellTraceTool(name) || command.Text != "" || command.Ambiguous {
		if command.Ambiguous {
			return false
		}
		return !HighSignalShellCommand(command.Text)
	}
	return true
}

// HighSignalShellCommand reports whether any simple command segment in a shell
// command line performs a high-signal mutation or verification action:
// git history mutations (commit/merge/rebase/cherry-pick/revert/reset/tag/push/pull),
// build/test/lint checks, dependency/environment changes, or apply_patch.
func HighSignalShellCommand(command string) bool {
	for _, segment := range splitShellCommandSegments(command) {
		if highSignalShellArgv(segment) {
			return true
		}
	}
	return false
}

// splitShellCommandSegments tokenizes a shell command line into simple command
// argv segments separated by &&, ||, ;, |, &, or unquoted newlines.
func splitShellCommandSegments(command string) [][]string {
	var segments [][]string
	var cur []string
	var word strings.Builder
	inWord := false
	var quote byte
	flushWord := func() {
		if inWord {
			cur = append(cur, word.String())
			word.Reset()
			inWord = false
		}
	}
	flushSeg := func() {
		flushWord()
		if len(cur) > 0 {
			segments = append(segments, cur)
			cur = nil
		}
	}
	for i := 0; i < len(command); i++ {
		c := command[i]
		if quote != 0 {
			if c == quote {
				quote = 0
				continue
			}
			if c == '\\' && quote == '"' && i+1 < len(command) {
				i++
				c = command[i]
			}
			word.WriteByte(c)
			inWord = true
			continue
		}
		switch c {
		case '\'', '"':
			quote = c
			inWord = true
		case '\\':
			if i+1 < len(command) {
				i++
				if command[i] == '\n' {
					continue
				}
				word.WriteByte(command[i])
				inWord = true
			}
		case ' ', '\t', '\r':
			flushWord()
		case '\n', ';':
			flushSeg()
		case '&', '|':
			flushSeg()
			if i+1 < len(command) && command[i+1] == c {
				i++
			}
		case '(', ')', '{', '}':
			flushSeg()
		default:
			word.WriteByte(c)
			inWord = true
		}
	}
	flushSeg()
	return segments
}

func highSignalShellArgv(argv []string) bool {
	argv = unwrapShellPrefix(argv)
	if len(argv) == 0 {
		return false
	}
	rawProg := argv[0]
	prog := strings.ToLower(path.Base(rawProg))
	args := argv[1:]
	switch prog {
	case "sh", "bash", "zsh":
		if len(args) == 0 {
			return false
		}
		if args[0] == "-c" || args[0] == "-lc" {
			if len(args) >= 2 {
				return HighSignalShellCommand(args[1])
			}
			return false
		}
		return highSignalScriptArgv(args[0], args[1:])
	case "git":
		return highSignalGitArgv(args)
	case "go":
		return highSignalGoArgv(args)
	case "devtool":
		return highSignalDevtoolArgv(args)
	case "npm", "pnpm", "yarn", "bun":
		return highSignalNodePkgArgv(args)
	case "npx":
		if len(args) == 0 {
			return false
		}
		sub := strings.ToLower(path.Base(args[0]))
		switch sub {
		case "vitest", "jest", "playwright", "cypress", "tsc", "eslint", "prettier", "vite", "next", "turbo", "nx":
			return true
		}
		return false
	case "cargo":
		if len(args) == 0 {
			return false
		}
		switch strings.ToLower(args[0]) {
		case "test", "build", "check", "clippy", "run", "install", "add", "remove", "update", "fmt":
			return true
		}
		return false
	case "swift":
		if len(args) == 0 {
			return false
		}
		switch strings.ToLower(args[0]) {
		case "test", "build", "package":
			return true
		}
		return false
	case "pip", "pip3", "uv", "poetry", "pdm":
		if len(args) == 0 {
			return false
		}
		switch strings.ToLower(args[0]) {
		case "install", "uninstall", "add", "remove", "sync", "lock", "upgrade", "run":
			if strings.ToLower(args[0]) == "run" {
				return highSignalShellArgv(args[1:])
			}
			return true
		}
		return false
	case "python", "python3":
		if len(args) >= 2 && args[0] == "-m" {
			switch strings.ToLower(args[1]) {
			case "pytest", "unittest", "build", "mypy", "ruff", "flake8", "black":
				return true
			case "pip":
				return highSignalShellArgv(args[1:])
			}
		}
		return false
	case "brew":
		if len(args) == 0 {
			return false
		}
		switch strings.ToLower(args[0]) {
		case "install", "uninstall", "upgrade", "reinstall", "tap", "untap":
			return true
		}
		return false
	case "apt", "apt-get", "dnf", "yum", "apk":
		if len(args) == 0 {
			return false
		}
		switch strings.ToLower(args[0]) {
		case "install", "remove", "upgrade", "purge", "add", "del":
			return true
		}
		return false
	case "dotnet":
		if len(args) == 0 {
			return false
		}
		switch strings.ToLower(args[0]) {
		case "test", "build", "publish", "add", "remove", "restore":
			return true
		}
		return false
	case "make", "cmake", "ninja", "bazel", "just", "xcodebuild",
		"pytest", "vitest", "jest", "playwright", "cypress",
		"golangci-lint", "eslint", "tsc", "mypy", "ruff",
		"mvn", "gradle", "gradlew", "apply_patch":
		return true
	}
	if strings.Contains(rawProg, "/") {
		return highSignalScriptArgv(rawProg, args)
	}
	return false
}

func unwrapShellPrefix(argv []string) []string {
	for len(argv) > 0 {
		head := argv[0]
		if isShellEnvAssignment(head) {
			argv = argv[1:]
			continue
		}
		switch strings.ToLower(path.Base(head)) {
		case "env":
			argv = argv[1:]
			for len(argv) > 0 && (strings.HasPrefix(argv[0], "-") || isShellEnvAssignment(argv[0])) {
				if argv[0] == "-u" && len(argv) >= 2 {
					argv = argv[2:]
					continue
				}
				argv = argv[1:]
			}
		case "command", "builtin", "time", "nohup", "!":
			argv = argv[1:]
		case "timeout":
			argv = argv[1:]
			for len(argv) > 0 && strings.HasPrefix(argv[0], "-") {
				argv = argv[1:]
			}
			if len(argv) > 0 {
				argv = argv[1:] // duration argument
			}
		default:
			return argv
		}
	}
	return argv
}

func isShellEnvAssignment(token string) bool {
	eq := strings.IndexByte(token, '=')
	if eq <= 0 {
		return false
	}
	for i := 0; i < eq; i++ {
		c := token[i]
		if i == 0 && !(c == '_' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z') {
			return false
		}
		if !(c == '_' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9') {
			return false
		}
	}
	return true
}

func highSignalGitArgv(args []string) bool {
	for len(args) > 0 && strings.HasPrefix(args[0], "-") {
		switch args[0] {
		case "-C", "-c", "--git-dir", "--work-tree", "--namespace", "--super-prefix":
			if len(args) < 2 {
				return false
			}
			args = args[2:]
		default:
			args = args[1:]
		}
	}
	if len(args) == 0 {
		return false
	}
	sub := strings.ToLower(args[0])
	rest := args[1:]
	switch sub {
	case "commit", "merge", "rebase", "cherry-pick", "revert", "reset", "push", "pull", "am", "apply", "rm", "mv", "submodule":
		return true
	case "tag":
		if len(rest) == 0 {
			return false
		}
		for _, a := range rest {
			if a == "-l" || a == "--list" || a == "-v" || a == "--verify" {
				return false
			}
		}
		return true
	case "branch":
		for _, a := range rest {
			switch a {
			case "-d", "-D", "-m", "-M", "-c", "-C", "--delete", "--move", "--copy":
				return true
			}
		}
		return false
	case "checkout", "switch":
		for _, a := range rest {
			switch a {
			case "-b", "-B", "-c", "-C", "--orphan":
				return true
			}
		}
		return false
	case "stash":
		if len(rest) == 0 {
			return true
		}
		switch strings.ToLower(rest[0]) {
		case "list", "show":
			return false
		}
		return true
	}
	return false
}

func highSignalGoArgv(args []string) bool {
	if len(args) == 0 {
		return false
	}
	switch strings.ToLower(args[0]) {
	case "test", "build", "vet", "generate", "install", "run", "get":
		return true
	case "mod":
		if len(args) < 2 {
			return false
		}
		switch strings.ToLower(args[1]) {
		case "tidy", "download", "vendor", "init", "edit":
			return true
		}
	}
	return false
}

func highSignalDevtoolArgv(args []string) bool {
	if len(args) == 0 {
		return false
	}
	switch strings.ToLower(args[0]) {
	case "check", "lint", "diff-guard", "build-release", "prepare-release-site":
		return true
	case "task":
		if idx := slices.Index(args[1:], "--"); idx >= 0 && idx+2 < len(args) {
			return highSignalShellArgv(args[idx+2:])
		}
		return false
	}
	return false
}

func highSignalScriptArgv(script string, args []string) bool {
	base := strings.ToLower(path.Base(script))
	switch base {
	case "go.sh":
		return highSignalGoArgv(args)
	case "devtool.sh":
		return highSignalDevtoolArgv(args)
	case "bootstrap.sh", "install-hooks.sh":
		return true
	}
	for _, kw := range []string{"verify", "check", "test", "build", "lint", "release"} {
		if strings.Contains(base, kw) {
			return true
		}
	}
	return false
}

func highSignalNodePkgArgv(args []string) bool {
	if len(args) == 0 {
		return false
	}
	switch strings.ToLower(args[0]) {
	case "test", "t", "build", "lint", "typecheck", "check",
		"install", "i", "add", "remove", "rm", "uninstall", "update", "up", "upgrade", "ci", "dedupe", "prune":
		return true
	case "run":
		if len(args) < 2 {
			return false
		}
		script := strings.ToLower(args[1])
		for _, kw := range []string{"test", "build", "lint", "check", "typecheck", "verify", "e2e", "fmt", "format", "gen", "codegen", "migrate", "release"} {
			if strings.Contains(script, kw) {
				return true
			}
		}
	}
	return false
}

func traceIdentityMatches(fields map[string]any, expected string, normalize func(string) string, keys ...string) bool {
	for _, key := range keys {
		if value := fields[key]; value != nil {
			text, ok := value.(string)
			if !ok || strings.TrimSpace(text) != "" && normalize(text) != expected {
				return false
			}
		}
	}
	return true
}

func traceAdmissionFailure(fields map[string]any) bool {
	if hooks.TraceControlFailed(fields) {
		return true
	}
	for _, key := range []string{"event", "event_name", "hook_event_name"} {
		if strings.EqualFold(stringField(fields, key), hooks.PostToolUseFailure) {
			return true
		}
	}
	for _, key := range []string{"method_return_value", "result"} {
		result, _ := fields[key].(map[string]any)
		if hooks.TraceControlFailed(result) {
			return true
		}
	}
	return false
}

// literalTraceArgv rules out executable aliases and wrappers before classifying a trace.
func LiteralArgv(command string) ([]string, bool) {
	argv, ok := hooks.LiteralTraceArgv(command)
	if !ok || len(argv) == 0 {
		return nil, false
	}
	switch traceExecutable(argv[0]) {
	case "", "sh", "bash", "zsh", "env", "pwsh", "powershell", "powershell.exe", "functions.exec":
		return nil, false
	}
	return argv, true
}

func traceExecutable(program string) string {
	name := path.Base(program)
	switch program {
	case "/bin/" + name, "/usr/bin/" + name, "/opt/homebrew/bin/" + name:
		return name
	case name:
		if !strings.ContainsAny(name, "/=") {
			return name
		}
	}
	return ""
}

type traceArgRule struct {
	short       string
	flags       string // space-separated exact flags
	values      map[string]func(string) bool
	numberFlag  bool
	separator   bool
	optionModes map[string]traceArgMode
	optionsOnly bool
}

var (
	traceInteger   = regexp.MustCompile(`^[0-9]+$`)
	traceSedPrint  = regexp.MustCompile(`^(0*[1-9][0-9]*(,(0*[1-9][0-9]*|\$))?|\$)?p$`)
	traceLineRange = regexp.MustCompile(`^[1-9][0-9]*,[1-9][0-9]*$`)
)

// exact reports a standalone long or short flag. Short bundles consist solely
// of the command's listed no-argument short options.
func (r traceArgRule) exact(arg string) bool {
	if r.flags != "" && strings.Contains(" "+r.flags+" ", " "+arg+" ") && !strings.Contains(arg, " ") {
		return true
	}
	if !strings.HasPrefix(arg, "-") || len(arg) < 2 {
		return false
	}
	for _, flag := range arg[1:] {
		if !strings.ContainsRune(r.short, flag) {
			return false
		}
	}
	return true
}

type traceArgMode uint8

const (
	traceExplicitPattern traceArgMode = 1 << iota
	traceListFiles
	traceListRefs
)

func (r traceArgRule) parse(args []string) ([]string, traceArgMode, bool) {
	var operands []string
	var mode traceArgMode
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "--" && r.separator {
			return append(operands, args[i+1:]...), mode, true
		}
		if !strings.HasPrefix(arg, "-") {
			if r.optionsOnly {
				return nil, 0, false
			}
			operands = append(operands, arg)
			continue
		}
		mode |= r.optionModes[arg]
		if r.exact(arg) || r.numberFlag && traceInteger.MatchString(arg[1:]) {
			continue
		}
		validate := r.values[arg]
		if validate == nil || i+1 == len(args) || !validate(args[i+1]) {
			return nil, 0, false
		}
		i++
	}
	return operands, mode, true
}

func tracePaths(operands []string, minimum, maximum int) bool {
	if len(operands) < minimum || maximum > 0 && len(operands) > maximum {
		return false
	}
	for _, operand := range operands {
		if operand == "" || operand == "-" {
			return false
		}
	}
	return true
}

func traceOptionValue(value string) bool {
	return value != "" && !strings.HasPrefix(value, "-")
}

type traceCommandRule struct {
	options traceArgRule
	minimum int
	maximum int // zero means no upper bound
}

func (r traceCommandRule) accepts(args []string) bool {
	paths, _, ok := r.options.parse(args)
	return ok && tracePaths(paths, r.minimum, r.maximum)
}

var traceLineCountOptions = map[string]func(string) bool{"-n": traceInteger.MatchString}
var traceTailLineCountOptions = map[string]func(string) bool{"-n": func(v string) bool {
	return traceInteger.MatchString(strings.TrimPrefix(v, "+"))
}}

var traceFileCommands = map[string]traceCommandRule{
	"cat":   {options: traceArgRule{short: "nbs", separator: true}, minimum: 1},
	"nl":    {options: traceArgRule{flags: "-ba", values: map[string]func(string) bool{"-b": func(v string) bool { return v == "a" }}}, minimum: 1},
	"head":  {options: traceArgRule{numberFlag: true, values: traceLineCountOptions}, minimum: 1},
	"tail":  {options: traceArgRule{numberFlag: true, values: traceTailLineCountOptions}, minimum: 1},
	"ls":    {options: traceArgRule{short: "aAlh1FRStrd"}},
	"tree":  {options: traceArgRule{values: map[string]func(string) bool{"-L": traceInteger.MatchString}}},
	"wc":    {options: traceArgRule{short: "lwc"}},
	"stat":  {minimum: 1},
	"file":  {options: traceArgRule{short: "b"}, minimum: 1},
	"which": {options: traceArgRule{short: "a"}, minimum: 1},
	"diff":  {options: traceArgRule{short: "uqr"}, minimum: 2, maximum: 2},
}

var traceBatOptions = traceArgRule{short: "n", flags: "--plain"}

func ReadOnlyArgv(argv []string) bool {
	if len(argv) == 0 {
		return false
	}
	name, args := traceExecutable(argv[0]), argv[1:]
	switch name {
	case "git":
		return readOnlyTraceGit(args)
	case "sed":
		return len(args) >= 3 && args[0] == "-n" && traceSedPrint.MatchString(args[1]) &&
			(traceCommandRule{minimum: 1}).accepts(args[2:])
	case "find":
		return readOnlyTraceFind(args)
	case "rg", "grep":
		return readOnlyTraceSearch(name, args)
	case "pwd":
		return len(args) == 0 || len(args) == 1 && args[0] == "-P"
	case "bat":
		paths, _, ok := traceBatOptions.parse(args)
		return ok && tracePaths(paths, 1, 0) && paths[0] != "cache"
	}
	rule, ok := traceFileCommands[name]
	return ok && rule.accepts(args)
}

var traceFindOptions = traceArgRule{
	flags: "-print -print0", optionsOnly: true,
	values: map[string]func(string) bool{
		"-name": traceOptionValue, "-iname": traceOptionValue, "-path": traceOptionValue,
		"-maxdepth": traceInteger.MatchString, "-mindepth": traceInteger.MatchString,
		"-type": func(v string) bool { return len(v) == 1 && strings.Contains("bcdflps", v) },
	},
}

func readOnlyTraceFind(args []string) bool {
	paths := 0
	for paths < len(args) && traceOptionValue(args[paths]) && args[paths] != "!" {
		switch args[paths] {
		case "(", ")", ",":
			return false
		}
		paths++
	}
	_, _, ok := traceFindOptions.parse(args[paths:])
	return paths > 0 && ok
}

var traceSearchOptions = map[string]traceArgRule{
	"grep": {
		short: "niFEwlHr", separator: true,
		values:      map[string]func(string) bool{"-e": anyTracePattern},
		optionModes: map[string]traceArgMode{"-e": traceExplicitPattern},
	},
	// ripgrep's -E selects an encoding and -r replaces matches.
	"rg": {
		short: "niFwlH", flags: "--hidden --files", separator: true,
		values:      map[string]func(string) bool{"-e": anyTracePattern, "-g": traceOptionValue},
		optionModes: map[string]traceArgMode{"-e": traceExplicitPattern, "--files": traceListFiles},
	},
}

func anyTracePattern(string) bool { return true }

func readOnlyTraceSearch(name string, args []string) bool {
	operands, mode, ok := traceSearchOptions[name].parse(args)
	if !ok || mode == traceExplicitPattern|traceListFiles {
		return false
	}
	if mode != 0 {
		return tracePaths(operands, 0, 0)
	}
	return len(operands) > 0 && tracePaths(operands[1:], 0, 0)
}

var traceListRefModes = map[string]traceArgMode{"--list": traceListRefs, "-l": traceListRefs}

var traceGitCommands = map[string]traceCommandRule{
	"status": {options: traceArgRule{short: "sb", flags: "--short --porcelain --branch", separator: true}},
	"log": {options: traceArgRule{
		flags: "--oneline --stat --name-only --name-status --abbrev-ref", separator: true, numberFlag: true,
		values: map[string]func(string) bool{"-n": traceInteger.MatchString, "-L": traceLineRange.MatchString},
	}},
	"diff":      {options: traceArgRule{flags: "--stat --name-only --name-status --cached --staged --exit-code", separator: true}},
	"show":      {options: traceArgRule{flags: "--oneline --stat --name-only --name-status", separator: true}},
	"rev-parse": {options: traceArgRule{flags: "--show-toplevel --abbrev-ref --short"}},
	"ls-files":  {options: traceArgRule{separator: true}},
	"blame":     {options: traceArgRule{separator: true, values: map[string]func(string) bool{"-L": traceLineRange.MatchString}}, minimum: 1, maximum: 2},
}

var traceGitRefOptions = map[string]traceArgRule{
	"branch": {flags: "--list -l -a -r -v -vv", optionModes: traceListRefModes},
	"tag":    {flags: "--list -l", optionModes: traceListRefModes},
}

func readOnlyTraceGit(args []string) bool {
	if len(args) >= 2 && args[0] == "-C" && traceOptionValue(args[1]) {
		args = args[2:]
	}
	if len(args) == 0 {
		return false
	}
	name, args := args[0], args[1:]
	if name == "config" {
		return len(args) == 1 && (args[0] == "--list" || args[0] == "-l") ||
			len(args) == 2 && args[0] == "--get" && traceOptionValue(args[1])
	}
	if refs, ok := traceGitRefOptions[name]; ok {
		paths, mode, valid := refs.parse(args)
		return valid && (len(paths) == 0 || mode == traceListRefs && tracePaths(paths, 1, 0))
	}
	rule, ok := traceGitCommands[name]
	return ok && rule.accepts(args)
}

func HookObservation(observation *hooks.TraceObservation, host string) *hooks.TraceObservation {
	if observation == nil || observation.Evidence != "hook_event" || AdmissionHost(host) == "" {
		return nil
	}
	return observation
}

func NormalizeAdmission(messageID string, observation *hooks.TraceObservation, fields map[string]any, host string) (traceCommandInfo, bool) {
	command := hooks.ResolveTraceCommand(fields)
	name := traceTool(fields)
	fallback, _ := fields["status"].(string)
	// Output and stdout aliases contain body data. Only structured result
	// envelopes can supply exit evidence.
	host = AdmissionHost(host)
	event := hooks.ObserveTrace(host, "", name, fields, fields["method_return_value"], fields["result"])
	event.Evidence = ""
	if o := HookObservation(observation, host); o != nil {
		event.Evidence = o.Evidence
		event.MergeControl(*o)
		fallback = "success"
		if o.CallID != "" && messageID == "tool:"+o.CallID {
			fields["call_id"] = o.CallID
		}
	}
	if command.Ambiguous || event.Ambiguous {
		command = traceCommandInfo{Ambiguous: true}
		event.Ambiguous = true
	}
	if status := hooks.TraceStatus(host, name, command.Text, event, fallback); status != "" {
		fields["status"] = status
	}
	if event.ErrorMessage != "" && stringField(fields, "error_message") == "" {
		fields["error_message"] = event.ErrorMessage
	}
	if event.ExitCode != nil && !event.ConflictingExit {
		fields["exit_code"] = *event.ExitCode
	}
	return command, event.ConflictingExit || event.UnparseableExit
}

func PrivacySupplements(normalized map[string]any, observation *hooks.TraceObservation, command traceCommandInfo) []any {
	budget, _ := traceOutputBudget(normalized, command)
	errorMessage, _ := traceErrorText(normalized, budget == 8192)
	contents := []any{normalized["call_id"], errorMessage}
	if observation != nil {
		contents = append(contents, observation.CallID, observation.ErrorMessage)
	}
	for _, field := range traceReturnKeys {
		contents = appendTracePrivacyContainers(contents, normalized[field])
	}
	return appendTracePrivacyContainers(contents, errorMessage)
}

func appendTracePrivacyContainers(out []any, value any) []any {
	switch v := value.(type) {
	case string:
		if decoded := decodeTraceContainer(v); decoded != nil {
			out = append(out, decoded)
		}
	case []any:
		for _, child := range v {
			out = appendTracePrivacyContainers(out, child)
		}
	case map[string]any:
		for _, child := range v {
			out = appendTracePrivacyContainers(out, child)
		}
	}
	return out
}
