package tracepolicy

import (
	"encoding/json"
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

var traeDirectTraceTools = map[string]string{
	"read": "", "read_file": "", "get_file_content": "", "file_read": "",
	"grep": "search", "glob": "search", "ls": "search", "list_directory": "search", "search": "search",
}

var directTraceToolsByHost = map[string]map[string]string{
	hooks.HostCodex: {
		"view_image": "", "read": "", "read_file": "", "list_directory": "search",
	},
	"claude": {
		"read": "", "notebookread": "", "glob": "search", "grep": "search", "ls": "search",
	},
	hooks.HostTraeIDE: traeDirectTraceTools,
	hooks.HostTraeX:   traeDirectTraceTools,
	hooks.HostAntigravity: {
		// Legacy names.
		"view_file": "", "view_code_item": "", "grep_search": "search", "find_by_name": "search", "list_dir": "search",
		// Current read-only built-ins and passive swarm-board polling.
		"read_file": "", "list_resources": "resource", "read_resource": "resource",
		"read_board": "board", "swarm_wait": "board",
	},
}

func LowSignalAutoTrace(host string, fields map[string]any, command traceCommandInfo, uncertainExit bool) bool {
	host = AdmissionHost(host)
	// Pi permits extensions to override built-ins, including bash. Its wire
	// format does not attest to which implementation actually ran.
	if host == "" || host == hooks.HostPi || uncertainExit || command.Ambiguous {
		return false
	}
	switch strings.ToLower(strings.TrimSpace(stringField(fields, "status"))) {
	case "", "unknown", "success", "succeeded", "ok":
	default:
		return false
	}
	if traceAdmissionFailure(fields) {
		return false
	}
	name := hooks.TraceCommandKey(traceTool(fields))
	if !traceIdentityMatches(fields, name, hooks.TraceCommandKey, "origin_function", "tool_name") ||
		!traceIdentityMatches(fields, host, AdmissionHost, "host", "agent_kind") {
		return false
	}
	if hooks.IsShellTraceTool(name) {
		argv, literal := LiteralArgv(command.Text)
		return literal && traceAdmissionParams(fields, command.Text, "") && ReadOnlyArgv(argv)
	}
	if command.Text != "" {
		return false
	}
	if group, direct := directTraceToolsByHost[host][name]; direct {
		return traceAdmissionParams(fields, "", group)
	}
	switch name {
	case "clocksleep", "clock.sleep", "clock__sleep", "functions.clocksleep", "functions.clock.sleep", "functions.clock__sleep",
		"clockcurr_time", "clock.curr_time", "clock__curr_time", "functions.clockcurr_time", "functions.clock.curr_time", "functions.clock__curr_time",
		"request_user_input_async", "functions.request_user_input_async",
		"list_agents", "collaboration.list_agents", "collaboration__list_agents", "collaborationlist_agents", "functions.list_agents", "functions.collaboration.list_agents", "functions.collaboration__list_agents",
		"wait_agent", "collaboration.wait_agent", "collaboration__wait_agent", "collaborationwait_agent", "functions.wait_agent", "functions.collaboration.wait_agent", "functions.collaboration__wait_agent":
		return true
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

// Parameters in alternate envelopes are checked too. Top-level fields shared
// with result metadata are left to the outcome and identity checks.
func traceAdmissionParams(fields map[string]any, command, group string) bool {
	for key, value := range fields {
		switch hooks.TraceCommandKey(key) {
		case "method_params", "tool_input", "params", "arguments", "args", "input":
			switch params := value.(type) {
			case map[string]any:
				for field, arg := range params {
					if !passiveTraceParam(field, arg, command, group) {
						return false
					}
				}
			case string:
				if !passiveTraceParam("input", params, command, group) {
					return false
				}
			default:
				return false
			}
		case "origin_function", "tool_name", "host", "agent_kind", "status", "event", "event_name", "hook_event_name",
			"call_id", "tool_use_id", "time", "timestamp", "error", "error_message", "errormessage", "is_error", "iserror",
			"exit_code", "exitcode", "method_return_value", "result", "output", "stdout", "stderr", "content", "tool_output":
			// These fields describe the call or its output.
		default:
			if !passiveTraceParam(key, value, command, group) {
				return false
			}
		}
	}
	return true
}

func passiveTraceParam(key string, value any, command, group string) bool {
	key = hooks.TraceCommandKey(key)
	text, isText := value.(string)
	if command != "" {
		switch key {
		case "command", "cmd", "commandline", "command_line", "input":
			return isText && !strings.ContainsAny(text, "\r\n") && strings.TrimSpace(text) == command
		case "shell":
			switch text {
			case "sh", "bash", "zsh", "/bin/sh", "/bin/bash", "/bin/zsh":
				return true
			}
		case "cwd", "workdir", "working_directory", "description", "session_id":
			return isText
		case "timeout", "timeout_ms", "yield_time_ms", "max_output_tokens":
			return traceNumberParam(value)
		}
		return false
	}
	switch key {
	case "path", "file", "file_path", "filepath", "filename", "file_name", "directory", "dir", "cwd", "uri",
		"notebook_path", "absolute_path", "target_file", "symbol", "code_item", "page_token", "cursor":
		return isText
	case "offset", "limit", "start_line", "end_line", "start", "end", "line", "line_start", "line_end", "page", "page_size", "max_results", "startline", "endline", "byteoffset":
		if isText {
			return traceInteger.MatchString(text)
		}
		return traceNumberParam(value)
	case "range":
		bounds, ok := value.([]any)
		return ok && len(bounds) == 2 && traceNumberParam(bounds[0]) && traceNumberParam(bounds[1])
	case "paths":
		paths, ok := value.([]any)
		return ok && !slices.ContainsFunc(paths, func(path any) bool {
			_, isPath := path.(string)
			return !isPath
		})
	case "query", "pattern", "glob", "filter", "include", "exclude", "file_type":
		return group == "search" && isText
	case "servername":
		return group == "resource" && isText
	case "since":
		if group != "board" {
			return false
		}
		if isText {
			return traceInteger.MatchString(text)
		}
		return traceNumberParam(value)
	case "seqs":
		seqs, ok := value.([]any)
		return group == "board" && ok && !slices.ContainsFunc(seqs, func(seq any) bool { return !traceNumberParam(seq) })
	case "status", "mentions_only":
		_, ok := value.(bool)
		return group == "board" && ok
	case "channel":
		return group == "board" && isText
	case "recursive", "ignore_case", "case_sensitive", "hidden":
		_, ok := value.(bool)
		return group == "search" && ok
	}
	return false
}

func traceNumberParam(value any) bool {
	switch value.(type) {
	case json.Number, float64, int:
		return true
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

var traceFileCommands = map[string]traceCommandRule{
	"cat":   {options: traceArgRule{short: "nbs", separator: true}, minimum: 1},
	"nl":    {options: traceArgRule{flags: "-ba", values: map[string]func(string) bool{"-b": func(v string) bool { return v == "a" }}}, minimum: 1},
	"head":  {options: traceArgRule{numberFlag: true, values: traceLineCountOptions}, minimum: 1},
	"tail":  {options: traceArgRule{numberFlag: true, values: traceLineCountOptions}, minimum: 1},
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
