package gateway

import (
	"encoding/json"
	"net/http"
	"path"
	"regexp"
	"strings"

	"github.com/zwhu/memlane/core/engine"
	"github.com/zwhu/memlane/core/hooks"
)

type traceGateStatus string

const (
	traceKeep          traceGateStatus = ""
	traceSkipPolicy    traceGateStatus = "skipped_tool_policy"
	traceSkipLowSignal traceGateStatus = "skipped_low_signal_trace"
)

func writeTraceSkip(w http.ResponseWriter, status traceGateStatus) {
	writeJSON(w, http.StatusOK, struct {
		OK       bool            `json:"ok"`
		Accepted bool            `json:"accepted"`
		Status   traceGateStatus `json:"status"`
	}{OK: true, Status: status})
}

func captureDeliveryPurpose(kind engine.IngestKind, manual, canAutoProcess, toolGraphEffective bool) string {
	if manual || canAutoProcess {
		switch {
		case kind == engine.IngestKindCaptureQA:
			return "qa"
		case kind == engine.IngestKindCaptureTrace && toolGraphEffective:
			return "tool_evidence"
		}
	}
	return "archive_only"
}

// Admission also receives compatible host names from externally provisioned
// agents. Keep these aliases local to admission and outcome handling.
func traceAdmissionHost(host string) string {
	switch traceCommandKey(host) {
	case "claude", "claude-code", "claude_code":
		return "claude"
	case "trae":
		return hooks.HostTraeIDE
	default:
		return hooks.CanonicalHost(host)
	}
}

var directTraceToolsByHost = map[string]map[string]string{
	hooks.HostCodex: {
		"view_image": "", "read": "", "read_file": "", "list_directory": "search",
	},
	"claude": {
		"read": "", "notebookread": "", "glob": "search", "grep": "search", "ls": "search",
	},
	hooks.HostTraeIDE: {
		"read": "", "read_file": "", "get_file_content": "", "file_read": "",
		"grep": "search", "glob": "search", "ls": "search", "list_directory": "search", "search": "search",
	},
	hooks.HostTraeX: {
		"read": "", "read_file": "", "get_file_content": "", "file_read": "",
		"grep": "search", "glob": "search", "ls": "search", "list_directory": "search", "search": "search",
	},
	hooks.HostAntigravity: {
		"view_file": "", "view_code_item": "", "grep_search": "search", "find_by_name": "search", "list_dir": "search",
	},
}

func lowSignalAutoTrace(host string, fields map[string]any, command traceCommandInfo, uncertainExit bool) bool {
	host = traceAdmissionHost(host)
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
	if traceAdmissionFailure(host, fields) {
		return false
	}
	name := traceCommandKey(traceTool(fields))
	for _, key := range []string{"origin_function", "tool_name"} {
		if value := fields[key]; value != nil {
			text, ok := value.(string)
			if !ok || strings.TrimSpace(text) != "" && traceCommandKey(text) != name {
				return false
			}
		}
	}
	for _, key := range []string{"host", "agent_kind"} {
		if value := fields[key]; value != nil {
			text, ok := value.(string)
			if !ok || strings.TrimSpace(text) != "" && traceAdmissionHost(text) != host {
				return false
			}
		}
	}
	if hooks.IsShellTraceTool(name) {
		argv, literal := literalTraceArgv(command.Text)
		return literal && traceAdmissionParams(fields, command.Text, "") && readOnlyTraceArgv(argv)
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

func traceAdmissionFailure(host string, fields map[string]any) bool {
	if hooks.ObserveTrace(host, "", "", fields, nil).Failed {
		return true
	}
	for _, key := range []string{"event", "event_name", "hook_event_name"} {
		if strings.EqualFold(stringField(fields, key), hooks.PostToolUseFailure) {
			return true
		}
	}
	for _, key := range []string{"method_return_value", "result"} {
		result, _ := fields[key].(map[string]any)
		if hooks.ObserveTrace(host, "", "", result, nil).Failed {
			return true
		}
	}
	return false
}

// Parameters in alternate envelopes are checked too. Top-level fields shared
// with result metadata are left to the outcome and identity checks.
func traceAdmissionParams(fields map[string]any, command, group string) bool {
	for key, value := range fields {
		switch traceCommandKey(key) {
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
	key = traceCommandKey(key)
	if command != "" {
		switch key {
		case "command", "cmd", "commandline", "command_line", "input":
			text, ok := value.(string)
			return ok && !strings.ContainsAny(text, "\r\n") && strings.TrimSpace(text) == command
		case "shell":
			text, _ := value.(string)
			switch text {
			case "sh", "bash", "zsh", "/bin/sh", "/bin/bash", "/bin/zsh":
				return true
			}
		case "cwd", "workdir", "working_directory", "description", "session_id":
			_, ok := value.(string)
			return ok
		case "timeout", "timeout_ms", "yield_time_ms", "max_output_tokens":
			return traceNumberParam(value)
		}
		return false
	}
	switch key {
	case "path", "file", "file_path", "filepath", "filename", "file_name", "directory", "dir", "cwd", "uri",
		"notebook_path", "absolute_path", "target_file", "symbol", "code_item", "page_token", "cursor":
		_, ok := value.(string)
		return ok
	case "offset", "limit", "start_line", "end_line", "start", "end", "line", "line_start", "line_end", "page", "page_size", "max_results":
		if text, ok := value.(string); ok {
			return traceInteger.MatchString(text)
		}
		return traceNumberParam(value)
	case "range":
		bounds, ok := value.([]any)
		return ok && len(bounds) == 2 && traceNumberParam(bounds[0]) && traceNumberParam(bounds[1])
	case "paths":
		paths, ok := value.([]any)
		if !ok {
			return false
		}
		for _, path := range paths {
			if _, ok := path.(string); !ok {
				return false
			}
		}
		return true
	case "query", "pattern", "glob", "filter", "include", "exclude", "file_type":
		_, ok := value.(string)
		return group == "search" && ok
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

// literalTraceArgv accepts one POSIX command made up entirely of literal words.
func literalTraceArgv(command string) ([]string, bool) {
	if strings.ContainsAny(command, "\r\n\x00") {
		return nil, false
	}
	var argv []string
	var word strings.Builder
	var quote byte
	started := false
	for i := 0; i < len(command); i++ {
		c := command[i]
		switch {
		case quote == '\'':
			if c == quote {
				quote = 0
			} else {
				word.WriteByte(c)
			}
		case c == '\\':
			if i+1 == len(command) {
				return nil, false
			}
			if quote == '"' && !strings.ContainsRune("$`\"\\", rune(command[i+1])) {
				word.WriteByte(c)
				continue
			}
			i++
			word.WriteByte(command[i])
			started = true
		case quote == '"':
			switch c {
			case quote:
				quote = 0
			case '$', '`':
				return nil, false
			default:
				word.WriteByte(c)
			}
		default:
			switch c {
			case '\'', '"':
				quote, started = c, true
			case ' ', '\t':
				if started {
					argv = append(argv, word.String())
					word.Reset()
					started = false
				}
			case '$', '`', '|', '&', ';', '<', '>', '(', ')', '{', '}', '#', '~', '*', '?', '[', ']':
				return nil, false
			default:
				word.WriteByte(c)
				started = true
			}
		}
	}
	if quote != 0 {
		return nil, false
	}
	if started {
		argv = append(argv, word.String())
	}
	if len(argv) == 0 {
		return nil, false
	}
	name := path.Base(argv[0])
	switch argv[0] {
	case "/bin/" + name, "/usr/bin/" + name, "/opt/homebrew/bin/" + name:
	case name:
		if name == "" || strings.ContainsAny(name, "/=") {
			return nil, false
		}
	default:
		return nil, false
	}
	switch name {
	case "sh", "bash", "zsh", "env", "pwsh", "powershell", "powershell.exe", "functions.exec":
		return nil, false
	}
	return argv, true
}

type traceArgRule struct {
	short      string
	flags      string // space-separated exact flags
	values     map[string]func(string) bool
	numberFlag bool
	separator  bool
}

var (
	traceInteger         = regexp.MustCompile(`^[0-9]+$`)
	tracePositiveInteger = regexp.MustCompile(`^0*[1-9][0-9]*$`)
	traceSedPrint        = regexp.MustCompile(`^(0*[1-9][0-9]*(,(0*[1-9][0-9]*|\$))?|\$)?p$`)
	traceLineRange       = regexp.MustCompile(`^[1-9][0-9]*,[1-9][0-9]*$`)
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

func (r traceArgRule) operands(args []string) ([]string, bool) {
	var operands []string
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "--" && r.separator {
			return append(operands, args[i+1:]...), true
		}
		if arg == "" || !strings.HasPrefix(arg, "-") {
			operands = append(operands, arg)
			continue
		}
		if r.exact(arg) || r.numberFlag && traceInteger.MatchString(arg[1:]) {
			continue
		}
		validate := r.values[arg]
		if validate == nil || i+1 == len(args) || !validate(args[i+1]) {
			return nil, false
		}
		i++
	}
	return operands, true
}

func tracePaths(operands []string, minimum, maximum int) bool {
	if len(operands) < minimum || maximum >= 0 && len(operands) > maximum {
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

func readOnlyTraceArgv(argv []string) bool {
	if len(argv) == 0 {
		return false
	}
	name, args := path.Base(argv[0]), argv[1:]
	if argv[0] != name && argv[0] != "/bin/"+name && argv[0] != "/usr/bin/"+name && argv[0] != "/opt/homebrew/bin/"+name {
		return false
	}
	switch name {
	case "git":
		return readOnlyTraceGit(args)
	case "sed":
		return len(args) >= 3 && args[0] == "-n" && traceSedPrint.MatchString(args[1]) &&
			tracePaths(args[2:], 1, -1) && noTraceOptions(args[2:])
	case "find":
		return readOnlyTraceFind(args)
	case "rg", "grep":
		return readOnlyTraceSearch(name, args)
	}
	rule := traceArgRule{}
	minimum, maximum := 1, -1
	switch name {
	case "cat":
		rule.short, rule.separator = "nbs", true
	case "nl":
		rule.flags = "-ba"
		rule.values = map[string]func(string) bool{"-b": func(v string) bool { return v == "a" }}
	case "bat":
		rule.short, rule.flags = "n", "--plain"
	case "head", "tail":
		rule.numberFlag = true
		rule.values = map[string]func(string) bool{"-n": traceInteger.MatchString}
	case "ls":
		rule.short, minimum = "aAlh1FRStrd", 0
	case "tree":
		rule.values, minimum = map[string]func(string) bool{"-L": traceInteger.MatchString}, 0
	case "wc":
		rule.short, minimum = "lwc", 0
	case "stat":
	case "file":
		rule.short = "b"
	case "pwd":
		return len(args) == 0 || len(args) == 1 && args[0] == "-P"
	case "which":
		rule.short = "a"
	case "diff":
		rule.short, minimum, maximum = "uqr", 2, 2
	default:
		return false
	}
	operands, ok := rule.operands(args)
	return ok && tracePaths(operands, minimum, maximum) &&
		(name != "bat" || len(operands) == 0 || operands[0] != "cache")
}

func noTraceOptions(args []string) bool {
	for _, arg := range args {
		if strings.HasPrefix(arg, "-") {
			return false
		}
	}
	return true
}

func readOnlyTraceFind(args []string) bool {
	paths := 0
	for paths < len(args) && traceOptionValue(args[paths]) && args[paths] != "!" {
		// An escaped or quoted parenthesis is still a find primary.
		if args[paths] == "(" || args[paths] == ")" || args[paths] == "," {
			return false
		}
		paths++
	}
	if paths == 0 {
		return false
	}
	for i := paths; i < len(args); i++ {
		switch args[i] {
		case "-print", "-print0":
			continue
		case "-name", "-iname", "-path", "-type", "-maxdepth", "-mindepth":
			if i+1 == len(args) || !traceOptionValue(args[i+1]) {
				return false
			}
			if (args[i] == "-maxdepth" || args[i] == "-mindepth") && !traceInteger.MatchString(args[i+1]) {
				return false
			}
			if args[i] == "-type" && (len(args[i+1]) != 1 || !strings.Contains("bcdflps", args[i+1])) {
				return false
			}
			i++
		default:
			return false
		}
	}
	return true
}

func readOnlyTraceSearch(name string, args []string) bool {
	explicitPattern, files := false, false
	rule := traceArgRule{short: "niFEwlHr", separator: true}
	rule.values = map[string]func(string) bool{"-e": func(string) bool {
		explicitPattern = true
		return true
	}}
	if name == "rg" {
		// ripgrep's -E selects an encoding and -r replaces matches.
		rule.short, rule.flags = "niFwlH", "--hidden --files"
		rule.values["-g"] = traceOptionValue
		// Track --files only when consumed as an option, including when an
		// argument to -e or -g happens to have that spelling.
		for i := 0; i < len(args) && args[i] != "--"; i++ {
			switch args[i] {
			case "-e", "-g":
				i++
			case "--files":
				files = true
			}
		}
	}
	operands, ok := rule.operands(args)
	if !ok || files && explicitPattern {
		return false
	}
	if files || explicitPattern {
		return tracePaths(operands, 0, -1)
	}
	return len(operands) > 0 && tracePaths(operands[1:], 0, -1)
}

func readOnlyTraceGit(args []string) bool {
	if len(args) >= 2 && args[0] == "-C" && traceOptionValue(args[1]) {
		args = args[2:]
	}
	if len(args) == 0 {
		return false
	}
	rule := traceArgRule{separator: true}
	switch args[0] {
	case "status":
		rule.short, rule.flags = "sb", "--short --porcelain --branch"
	case "log":
		rule.flags = "--oneline --stat --name-only --name-status --abbrev-ref"
		rule.numberFlag = true
		rule.values = map[string]func(string) bool{"-n": traceInteger.MatchString, "-L": traceLineRange.MatchString}
	case "diff":
		rule.flags = "--stat --name-only --name-status --cached --staged --exit-code"
	case "show":
		rule.flags = "--oneline --stat --name-only --name-status"
	case "rev-parse":
		rule.flags, rule.separator = "--show-toplevel --abbrev-ref --short", false
	case "ls-files":
	case "blame":
		rule.values = map[string]func(string) bool{"-L": traceLineRange.MatchString}
	case "branch", "tag":
		list := false
		rule.separator = false
		rule.flags = "--list -l"
		if args[0] == "branch" {
			rule.flags += " -a -r -v -vv"
		}
		for _, arg := range args[1:] {
			list = list || arg == "--list" || arg == "-l"
		}
		operands, ok := rule.operands(args[1:])
		return ok && (len(operands) == 0 || list && tracePaths(operands, 1, -1))
	case "config":
		options := args[1:]
		return len(options) == 1 && (options[0] == "--list" || options[0] == "-l") ||
			len(options) == 2 && options[0] == "--get" && traceOptionValue(options[1])
	default:
		return false
	}
	operands, ok := rule.operands(args[1:])
	if args[0] == "blame" && (len(operands) < 1 || len(operands) > 2) {
		return false
	}
	return ok && tracePaths(operands, 0, -1)
}
