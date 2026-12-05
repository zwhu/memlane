package hooks

import (
	"bytes"
	"cmp"
	"encoding/json"
	"maps"
	"math"
	"path"
	"slices"
	"strconv"
	"strings"
)

// TraceObservation carries control evidence lost when the hook event is projected.
type TraceObservation struct {
	PrimaryResult      *TraceObservation `json:"primary_result,omitempty"`
	noncanonicalExits  []string
	LegacyFailed       bool           `json:"legacy_failed,omitempty"`
	LegacyErrorMessage string         `json:"legacy_error_message,omitempty"`
	ExitEvidence       map[string]any `json:"exit_evidence,omitempty"`
	Evidence           string         `json:"evidence,omitempty"`
	Failed             bool           `json:"failed,omitempty"`
	Succeeded          bool           `json:"succeeded,omitempty"`
	ExitCode           *int32         `json:"exit_code,omitempty"`
	Ambiguous          bool           `json:"ambiguous,omitempty"`
	UnparseableExit    bool           `json:"unparseable_exit,omitempty"`
	ConflictingExit    bool           `json:"conflicting_exit,omitempty"`
	GeneratedTime      bool           `json:"generated_time,omitempty"`
	CallID             string         `json:"call_id,omitempty"`
	ErrorMessage       string         `json:"error_message,omitempty"`
}

type TraceCommand struct {
	Text      string
	Ambiguous bool
}

func (c *TraceCommand) add(value string) {
	value = strings.TrimSpace(value)
	if value == "" || c.Ambiguous {
		return
	}
	if c.Text != "" && c.Text != value {
		*c = TraceCommand{Ambiguous: true}
		return
	}
	c.Text = value
}

func traceCommandKey(key string) string {
	if strings.ContainsFunc(key, func(r rune) bool { return r >= 128 }) {
		return ""
	}
	return traceName(key)
}

func ResolveTraceCommand(fields map[string]any) TraceCommand {
	return resolveTraceCommand(fields, nil, nil)
}

func projectedTraceCommandAmbiguous(fields map[string]any, nativeArgs, params any) bool {
	projected := ResolveTraceCommand(object{"method_params": params})
	raw := resolveTraceCommand(fields, nativeArgs, &projected)
	return raw.Ambiguous
}

func resolveTraceCommand(fields map[string]any, nativeArgs any, projected *TraceCommand) TraceCommand {
	var explicit, input TraceCommand
	collect := func(layer map[string]any) {
		for key, raw := range layer {
			value, _ := raw.(string)
			switch traceCommandKey(key) {
			case "command", "cmd", "commandline", "command_line":
				explicit.add(value)
			case "input":
				input.add(value)
			}
		}
	}
	collect(fields)
	for key, raw := range fields {
		alias := traceCommandKey(key)
		switch alias {
		case "method_params", "tool_input", "params", "arguments", "args", "input":
			switch value := raw.(type) {
			case map[string]any:
				collect(value)
			case string:
				if alias != "input" {
					explicit.add(value)
				}
			}
		}
	}
	switch args := nativeArgs.(type) {
	case map[string]any:
		collect(args)
	case string:
		explicit.add(args)
	}
	if projected != nil {
		return TraceCommand{Ambiguous: projected.Ambiguous || explicit.Ambiguous || input.Ambiguous ||
			explicit.Text != "" && explicit.Text != projected.Text ||
			input.Text != "" && input.Text != projected.Text}
	}
	if explicit.Text != "" || explicit.Ambiguous {
		return explicit
	}
	return input
}

func traceName(name string) string {
	ascii := []byte(strings.TrimSpace(name))
	for i, ch := range ascii {
		if 'A' <= ch && ch <= 'Z' {
			ascii[i] += 'a' - 'A'
		}
	}
	return string(ascii)
}

func IsSelfCaptureTool(name string) bool {
	name = traceName(name)
	if rest, ok := strings.CutPrefix(name, "mcp__"); ok {
		server, tool, found := strings.Cut(rest, "__")
		return found && tool != "" && (server == "memlane" || server == "cognee" || slices.Contains([]string{"memlane-cognee", "memlane_cognee", "memlane-memory"}, server))
	}
	for _, server := range []string{"memlane", "cognee"} {
		if rest, ok := strings.CutPrefix(name, "mcp_"+server+"_"); ok {
			switch rest {
			case "health", "remember", "remember_status", "recall", "read_archive", "query_file_reads":
				return true
			}
			return false
		}
		if rest, ok := strings.CutPrefix(name, server+"_"); ok {
			return rest != ""
		}
		for _, sep := range []string{".", ":"} {
			if rest, ok := strings.CutPrefix(name, server+sep); ok && rest != "" {
				for _, c := range rest {
					if !(c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '_' || c == '-') {
						return false
					}
				}
				return true
			}
		}
	}
	return false
}

func IsShellTraceTool(name string) bool {
	switch traceName(name) {
	case "bash", "shell", "exec_command", "run_command", "terminal":
		return true
	}
	return false
}

// DirectTraceCommand recognizes a conservative subset of one literal command.
func DirectTraceCommand(params any) string {
	fields, _ := params.(object)
	command := stringField(fields, "command", "cmd", "CommandLine", "input")
	if command == "" {
		command, _ = params.(string)
	}
	argv, ok := parseTraceCommand(strings.Trim(command, " \t"), false)
	if !ok {
		return ""
	}
	name := argv[0]
	if strings.Contains(name, "/") && (!path.IsAbs(name) || strings.HasSuffix(name, "/")) {
		return ""
	}
	return path.Base(name)
}

// LiteralTraceArgv parses one command without evaluating shell syntax.
func LiteralTraceArgv(command string) ([]string, bool) {
	return parseTraceCommand(command, true)
}

// The read-only classifier needs literal operands. Outcome handling uses
// the first word and keeps the stricter legacy rules for shell escapes.
func parseTraceCommand(command string, fullArgv bool) ([]string, bool) {
	if fullArgv && strings.ContainsAny(command, "\r\n\x00") {
		return nil, false
	}
	var argv []string
	var word strings.Builder
	var quote byte
	started := false
	for i := 0; i < len(command); i++ {
		c := command[i]
		switch {
		case !fullArgv && quote != '\'' && (c == '\n' || c == '\r'):
			return nil, false
		case quote != 0 && c == quote:
			quote = 0
			continue
		case c == '\\' && quote != '\'':
			if !fullArgv || i+1 == len(command) {
				return nil, false
			}
			if quote != '"' || strings.ContainsRune("$`\"\\", rune(command[i+1])) {
				i++
				c = command[i]
			}
		case quote == '"':
			if c == '$' || c == '`' {
				return nil, false
			}
		case quote == 0:
			switch c {
			case '\'', '"':
				quote, started = c, true
				continue
			case ' ', '\t':
				if started && (fullArgv || len(argv) == 0) {
					argv = append(argv, word.String())
					word.Reset()
				}
				started = false
				continue
			case ']':
				if fullArgv {
					return nil, false
				}
			case '$', '`', '|', '&', ';', '<', '>', '(', ')', '{', '}', '#', '~', '*', '?', '[':
				return nil, false
			}
		}
		if fullArgv || len(argv) == 0 {
			word.WriteByte(c)
		}
		started = true
	}
	if quote != 0 {
		return nil, false
	}
	if started && (fullArgv || len(argv) == 0) {
		argv = append(argv, word.String())
	}
	if len(argv) == 0 {
		return nil, false
	}
	return argv, true
}

// TraceNumberPreserved compares the exact decimal value before and after a
// legacy float64 JSON round trip, including exponent and trailing-zero aliases.
func TraceNumberPreserved(exact json.Number, legacy any) bool {
	encoded, err := json.Marshal(legacy)
	if err != nil {
		return false
	}
	inDigits, inExp := traceDecimalParts(string(exact))
	outDigits, outExp := traceDecimalParts(string(encoded))
	return inDigits != "" && inDigits == outDigits && inExp == outExp
}

func traceDecimalParts(number string) (string, int) {
	mantissa, exponent := number, "0"
	if i := strings.IndexAny(number, "eE"); i >= 0 {
		mantissa, exponent = number[:i], number[i+1:]
	}
	unsigned, negative := strings.CutPrefix(mantissa, "-")
	whole, fraction, _ := strings.Cut(unsigned, ".")
	digits := strings.TrimLeft(whole+fraction, "0")
	if digits == "" {
		return "0", 0
	}
	exp, err := strconv.Atoi(exponent)
	// A nonzero float64 spelling cannot match a larger decimal exponent.
	if err != nil || exp > len(number)+400 || exp < -len(number)-400 {
		return "", 0
	}
	significant := strings.TrimRight(digits, "0")
	scale := exp - len(fraction) + len(digits) - len(significant)
	if negative {
		significant = "-" + significant
	}
	return significant, scale
}

func traceExitCode(value any) (int32, bool) {
	switch v := value.(type) {
	case float64:
		if v >= math.MinInt32 && v <= math.MaxInt32 && v == math.Trunc(v) {
			return int32(v), true
		}
	case json.Number:
		digits, scale := traceDecimalParts(string(v))
		if digits == "" || scale < 0 || len(digits)+scale > 11 {
			return 0, false
		}
		n, err := strconv.ParseInt(digits+strings.Repeat("0", scale), 10, 32)
		return int32(n), err == nil
	case string:
		n, err := strconv.ParseInt(v, 10, 32)
		return int32(n), err == nil
	}
	return 0, false
}

func traceSucceeded(status string) bool {
	switch status {
	case "success", "ok", "succeeded":
		return true
	}
	return false
}

func traceErrorText(value any) string {
	switch detail := value.(type) {
	case string:
		return detail
	case object:
		return stringField(detail, "message", "detail")
	}
	return ""
}

func traceControl(o *TraceObservation, fields object) {
	status := traceName(stringField(fields, "status"))
	detail := fields["error"]
	message := cmp.Or(stringField(fields, "error_message", "errorMessage"), traceErrorText(detail))
	failed := detail == true || fields["is_error"] == true || fields["isError"] == true || status == "error" || status == "failed"
	if strings.TrimSpace(message) != "" {
		failed = true
		o.ErrorMessage = cmp.Or(o.ErrorMessage, message)
	}
	o.Failed = o.Failed || failed
	o.Succeeded = o.Succeeded || traceSucceeded(status) || fields["is_error"] == false || fields["isError"] == false
}

// MergeControl combines outcome evidence from a trusted hook with its projection.
func (o *TraceObservation) MergeControl(other TraceObservation) {
	o.Ambiguous = o.Ambiguous || other.Ambiguous
	o.UnparseableExit = o.UnparseableExit || other.UnparseableExit
	o.Failed = o.Failed || other.Failed
	o.Succeeded = o.Succeeded || other.Succeeded
	o.ConflictingExit = o.ConflictingExit || other.ConflictingExit
	if o.ExitCode == nil {
		o.ExitCode = other.ExitCode
	} else if other.ExitCode != nil && *o.ExitCode != *other.ExitCode {
		o.ConflictingExit = true
	}
	o.ErrorMessage = cmp.Or(o.ErrorMessage, other.ErrorMessage)
}

// TraceControlFailed recognizes failure details without trusting tool identity.
func TraceControlFailed(fields map[string]any) bool {
	var o TraceObservation
	traceControl(&o, fields)
	return o.Failed
}

func (o *TraceObservation) recordExit(key string, value any) {
	if o.ExitEvidence == nil {
		o.ExitEvidence = make(map[string]any)
	}
	o.ExitEvidence[key] = value
}

func traceExit(o *TraceObservation, location string, fields object) {
	for _, key := range []string{"exit_code", "exitCode"} {
		if value := fields[key]; value != nil {
			o.recordExit(location+"."+key, value)
			mergeTraceExit(o, value)
		}
	}
}

func mergeTraceExit(o *TraceObservation, value any) (int32, bool) {
	code, ok := traceExitCode(value)
	switch {
	case !ok:
		o.UnparseableExit = true
	case o.ExitCode != nil && *o.ExitCode != code:
		o.ConflictingExit = true
	default:
		o.ExitCode = &code
	}
	return code, ok
}

// UnmarshalJSON applies the same exit parsing to wire observations and results.
func (o *TraceObservation) UnmarshalJSON(data []byte) error {
	type observation TraceObservation
	wire := struct {
		*observation
		ExitCode      json.RawMessage `json:"exit_code"`
		ExitCodeAlias json.RawMessage `json:"exitCode"`
	}{observation: (*observation)(o)}
	decode := func(raw []byte, target any) error {
		decoder := json.NewDecoder(bytes.NewReader(raw))
		decoder.UseNumber()
		return decoder.Decode(target)
	}
	if err := decode(data, &wire); err != nil {
		return err
	}
	for i, raw := range []json.RawMessage{wire.ExitCode, wire.ExitCodeAlias} {
		if len(raw) == 0 || string(raw) == "null" {
			continue
		}
		var value any
		if err := decode(raw, &value); err != nil {
			return err
		}
		if _, ok := mergeTraceExit(o, value); !ok {
			o.recordExit([]string{"observation.exit_code", "observation.exitCode"}[i], value)
		}
	}
	for _, key := range slices.Sorted(maps.Keys(o.ExitEvidence)) {
		if value := o.ExitEvidence[key]; value != nil {
			code, valid := mergeTraceExit(o, value)
			if number, ok := value.(json.Number); ok && valid {
				if _, err := number.Int64(); err != nil {
					o.noncanonicalExits = append(o.noncanonicalExits, key)
				}
				// Preserve the original wire identity for valid numeric
				// evidence, which previously decoded as float64.
				o.ExitEvidence[key] = float64(code)
			}
		}
	}
	return nil
}

// BeforeIntegralExitAliases reconstructs the observation used before decimal
// and exponent spellings of integral exits were recognized.
func (o TraceObservation) BeforeIntegralExitAliases(aliases []string) (TraceObservation, bool) {
	keys := slices.Clone(aliases)
	for _, key := range o.noncanonicalExits {
		if strings.HasPrefix(key, "event.") {
			keys = append(keys, key)
		}
	}
	if len(keys) == 0 {
		return o, false
	}
	old := o
	old.ExitEvidence = maps.Clone(o.ExitEvidence)
	old.ExitCode = nil
	for _, key := range keys {
		delete(old.ExitEvidence, key)
	}
	for _, key := range slices.Sorted(maps.Keys(old.ExitEvidence)) {
		mergeTraceExit(&old, old.ExitEvidence[key])
	}
	return old, true
}

// ObserveTrace only inspects control fields and structured execution results.
func ObserveTrace(host, event, name string, fields object, responses ...any) TraceObservation {
	o := TraceObservation{Failed: event == PostToolUseFailure, Evidence: "hook_event"}
	traceControl(&o, fields)
	shellTool := IsShellTraceTool(name)
	rest, prefixed := strings.CutPrefix(traceName(name), "mcp__")
	server, tool, found := strings.Cut(rest, "__")
	controlMCP := prefixed && found && server != "" && tool != ""
	if shellTool {
		traceExit(&o, "event", fields)
	}
	for i, response := range responses {
		result, _ := response.(object)
		if shellTool {
			location := "result"
			if i > 0 {
				location += strconv.Itoa(i + 1)
			}
			traceExit(&o, location, result)
			if event == "" || host == HostAntigravity && traceName(name) == "run_command" {
				traceControl(&o, result)
			}
		} else if controlMCP {
			o.Failed = o.Failed || result["isError"] == true
			o.Succeeded = o.Succeeded || result["isError"] == false
		}
	}
	return o
}

// TraceStatus applies host evidence in priority order. Legacy callers retain their fallback.
func TraceStatus(host, name string, params any, o TraceObservation, fallback string) string {
	if o.Failed {
		return "error"
	}
	if IsShellTraceTool(name) {
		if o.ConflictingExit {
			return "unknown"
		}
		if o.ExitCode != nil {
			if *o.ExitCode == 0 {
				return "success"
			}
			if *o.ExitCode == 1 && !o.UnparseableExit && !o.Ambiguous {
				switch DirectTraceCommand(params) {
				case "grep", "rg", "diff":
					return "success"
				}
			}
			return "error"
		}
		if o.UnparseableExit {
			return "unknown"
		}
	}
	if o.Succeeded && !traceSucceeded(traceName(fallback)) {
		return "success"
	}
	if !o.Succeeded && host == HostCodex && o.Evidence == "hook_event" {
		switch traceName(name) {
		case "bash", "shell", "exec_command":
			return "unknown"
		}
	}
	return fallback
}

// TraceCommandKey normalizes ASCII identifiers used by trace producers.
// TraceCommandKey normalizes an ASCII trace field or tool identifier.
func TraceCommandKey(key string) string { return traceCommandKey(key) }
