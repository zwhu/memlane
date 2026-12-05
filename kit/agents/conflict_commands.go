package agents

import (
	"path/filepath"
	"slices"
	"strings"
)

var managedHookNamespaces = strings.NewReplacer("memlane-cognee", "", "memlane_cognee", "")

func commandMatchesConflictKeywords(command string, policy ConflictPolicy) bool {
	if command == "" || len(policy.ConflictKeywords) == 0 {
		return false
	}
	targetMatches := func(target string) bool {
		return matchesMarkers(managedHookNamespaces.Replace(strings.ToLower(target)), policy.ConflictKeywords)
	}
	return shellCommandMatches(command, targetMatches, 0)
}

const maxCommandNesting = 32

func shellCommandMatches(command string, matches func(string) bool, depth int) bool {
	scan := conflictShellScanner{input: command, matches: matches}
	var hereDocs []conflictHereDoc
	found, valid := scan.commands(depth, false, &hereDocs)
	return valid && found
}

// conflictShellScanner recognizes literal shell words and command boundaries.
// Expansions remain opaque, except for the commands inside substitutions.
type conflictShellScanner struct {
	input   string
	matches func(string) bool
	offset  int
}

type conflictHereDoc struct {
	delimiter string
	stripTabs bool
}

func (s *conflictShellScanner) commands(depth int, inParens bool, hereDocs *[]conflictHereDoc) (found, valid bool) {
	if depth > maxCommandNesting {
		return false, false
	}
	var words []string
	var word strings.Builder
	var quote byte
	wordStarted, redirect := false, false
	flushWord := func() {
		if wordStarted {
			if !redirect {
				words = append(words, word.String())
			}
			word.Reset()
			wordStarted, redirect = false, false
		}
	}
	flushCommand := func() {
		flushWord()
		found = matchCommandWords(words, s.matches, depth) || found
		words = words[:0]
	}
	for s.offset < len(s.input) {
		ch := s.input[s.offset]
		s.offset++
		switch {
		case quote != 0 && ch == quote:
			quote = 0
		case quote == '\'':
			word.WriteByte(ch)
		case ch == '\\':
			escaped, ok := s.escape(quote)
			if !ok {
				return false, false
			}
			wordStarted = wordStarted || escaped != ""
			word.WriteString(escaped)
		case ch == '$' && strings.HasPrefix(s.input[s.offset:], "("):
			arithmetic := strings.HasPrefix(s.input[s.offset:], "((")
			s.offset++
			var substitutionDocs []conflictHereDoc
			matched, ok := s.commands(depth+1, true, &substitutionDocs)
			if !ok {
				return false, false
			}
			*hereDocs = append(*hereDocs, substitutionDocs...)
			found = found || !arithmetic && matched
			wordStarted = true
			word.WriteByte(0)
		case ch == '`':
			body, ok := s.backtickBody()
			if !ok {
				return false, false
			}
			found = shellCommandMatches(body, s.matches, depth+1) || found
			wordStarted = true
			word.WriteByte(0)
		case quote != 0:
			word.WriteByte(ch)
		case ch == '\'' || ch == '"':
			wordStarted = true
			quote = ch
		case ch == ' ' || ch == '\t' || ch == '\r' && strings.HasPrefix(s.input[s.offset:], "\n"):
			flushWord()
		case ch == '#' && !wordStarted:
			if end := strings.IndexByte(s.input[s.offset:], '\n'); end >= 0 {
				s.offset += end
			} else {
				s.offset = len(s.input)
			}
		case ch == '(':
			flushCommand()
			matched, ok := s.commands(depth+1, true, hereDocs)
			if !ok {
				return false, false
			}
			found = found || matched
		case ch == ')':
			flushCommand()
			return found, inParens
		case ch == '<' || ch == '>':
			// Ignore redirect destinations when looking for executable arguments.
			if digits := word.String(); digits != "" && strings.Trim(digits, "0123456789") == "" {
				word.Reset()
				wordStarted = false
			}
			flushWord()
			next := s.input[s.offset:]
			if ch == '<' && strings.HasPrefix(next, "<") {
				if strings.HasPrefix(next, "<<") {
					s.offset += 2
					redirect = true
					continue
				}
				s.offset++
				stripTabs := strings.HasPrefix(next, "<-")
				if stripTabs {
					s.offset++
				}
				delimiter, ok := s.hereDocDelimiter()
				if !ok {
					return false, false
				}
				*hereDocs = append(*hereDocs, conflictHereDoc{delimiter, stripTabs})
				continue
			}
			if len(next) > 0 && strings.ContainsRune(">&|", rune(next[0])) {
				s.offset++
			}
			redirect = true
		case strings.ContainsRune(";&|\n", rune(ch)):
			flushCommand()
			redirect = false
			if ch == '\n' {
				for _, doc := range *hereDocs {
					if !s.skipHereDoc(doc) {
						return false, false
					}
				}
				*hereDocs = (*hereDocs)[:0]
			}
		default:
			wordStarted = true
			word.WriteByte(ch)
		}
	}
	flushCommand()
	return found, quote == 0 && !inParens && len(*hereDocs) == 0
}

// A here-document delimiter undergoes quote removal, without expansions.
func (s *conflictShellScanner) hereDocDelimiter() (string, bool) {
	for s.offset < len(s.input) && strings.ContainsRune(" \t", rune(s.input[s.offset])) {
		s.offset++
	}
	start := s.offset
	var delimiter strings.Builder
	var quote byte
	for s.offset < len(s.input) {
		ch := s.input[s.offset]
		if quote == 0 && (strings.ContainsRune(" \t\n;&|<>()", rune(ch)) || strings.HasPrefix(s.input[s.offset:], "\r\n")) {
			break
		}
		s.offset++
		switch {
		case quote != 0 && ch == quote:
			quote = 0
		case quote == 0 && (ch == '\'' || ch == '"'):
			quote = ch
		case quote != '\'' && ch == '\\':
			escaped, ok := s.escape(quote)
			if !ok {
				return "", false
			}
			delimiter.WriteString(escaped)
		default:
			delimiter.WriteByte(ch)
		}
	}
	return delimiter.String(), quote == 0 && s.offset > start
}

// The caller has consumed the backslash, but not the byte it may escape.
func (s *conflictShellScanner) escape(quote byte) (string, bool) {
	if s.offset == len(s.input) {
		return "", false
	}
	next := s.input[s.offset]
	if quote == '"' && !strings.ContainsRune("\\\"$`\n", rune(next)) {
		return "\\", true
	}
	s.offset++
	if next == '\n' {
		return "", true
	}
	return s.input[s.offset-1 : s.offset], true
}

func (s *conflictShellScanner) skipHereDoc(doc conflictHereDoc) bool {
	for s.offset < len(s.input) {
		line, rest, newline := strings.Cut(s.input[s.offset:], "\n")
		s.offset = len(s.input) - len(rest)
		if doc.stripTabs {
			line = strings.TrimLeft(line, "\t")
		}
		if strings.TrimSuffix(line, "\r") == doc.delimiter {
			return true
		}
		if !newline {
			break
		}
	}
	return false
}

func (s *conflictShellScanner) backtickBody() (string, bool) {
	var body strings.Builder
	for s.offset < len(s.input) {
		ch := s.input[s.offset]
		s.offset++
		if ch == '`' {
			return body.String(), true
		}
		if ch == '\\' && s.offset < len(s.input) && strings.ContainsRune("\\$`", rune(s.input[s.offset])) {
			ch = s.input[s.offset]
			s.offset++
		}
		body.WriteByte(ch)
	}
	return "", false
}

func isCommandAssignment(word string) bool {
	name, _, ok := strings.Cut(word, "=")
	return ok && name != "" && (name[0] < '0' || name[0] > '9') &&
		strings.IndexFunc(name, func(r rune) bool {
			return r != '_' && (r < 'a' || r > 'z') && (r < 'A' || r > 'Z') && (r < '0' || r > '9')
		}) == -1
}

func skipCommandAssignments(words []string) []string {
	for len(words) > 0 && isCommandAssignment(words[0]) {
		words = words[1:]
	}
	return words
}

type commandOption struct {
	name, value string
}

// takeCommandOption handles both separated and attached values for the options
// whose arguments affect execution. Other flags consume only their own word.
func takeCommandOption(words []string, takesValue []string) (commandOption, []string) {
	option := commandOption{name: words[0]}
	words = words[1:]
	if name, value, ok := strings.Cut(option.name, "="); ok {
		return commandOption{name, value}, words
	}
	for _, flag := range takesValue {
		if option.name == flag {
			if len(words) == 0 {
				return option, nil
			}
			return commandOption{flag, words[0]}, words[1:]
		}
		if len(flag) == 2 && strings.HasPrefix(option.name, flag) {
			return commandOption{flag, strings.TrimPrefix(option.name, flag)}, words
		}
	}
	return option, words
}

func hasCommandOption(words []string) bool {
	return len(words) > 0 && strings.HasPrefix(words[0], "-") && words[0] != "-"
}

func appendCommandOptions(options []commandOption, words, takesValue []string) ([]commandOption, []string) {
	for hasCommandOption(words) && words[0] != "--" {
		var option commandOption
		option, words = takeCommandOption(words, takesValue)
		options = append(options, option)
	}
	return options, afterOptionTerminator(words)
}

func afterOptionTerminator(words []string) []string {
	if len(words) > 0 && words[0] == "--" {
		return words[1:]
	}
	return words
}

func matchFirstTarget(words []string, matches func(string) bool) bool {
	return len(words) > 0 && matches(words[0])
}

func matchCommandWords(words []string, matches func(string) bool, depth int) bool {
	if depth > maxCommandNesting {
		return false
	}
	for words = skipCommandAssignments(words); len(words) > 0; words = skipCommandAssignments(words) {
		if matches(words[0]) {
			return true
		}
		program := filepath.Base(words[0])
		args := words[1:]
		if wrapper, ok := commandWrappers[program]; ok {
			words = wrapper.unwrap(args)
			continue
		}
		switch program {
		case "sh", "bash", "zsh", "dash", "ksh", "fish":
			return matchShellTarget(args, matches, depth)
		}
		if runner, ok := commandRunners[program]; ok {
			return runner.match(args, matches, depth)
		}
		if script, ok := scriptInterpreters[program]; ok {
			return script.match(args, matches)
		}
		return pythonExecutable.MatchString(program) && matchPythonTarget(args, matches)
	}
	return false
}

type commandWrapper struct {
	values, nonExecuting []string
	skipOperand          bool
}

var commandWrappers = map[string]commandWrapper{
	"env":     {values: []string{"-u", "--unset", "-C", "--chdir"}},
	"exec":    {values: []string{"-a"}},
	"time":    {values: []string{"-f", "--format", "-o", "--output"}},
	"nice":    {values: []string{"-n", "--adjustment"}},
	"timeout": {values: []string{"-s", "--signal", "-k", "--kill-after"}, skipOperand: true},
	"sudo": {
		values:       []string{"-u", "--user", "-g", "--group", "-C", "-D", "-R", "-p", "-r", "-t", "-T", "--chdir"},
		nonExecuting: []string{"-v", "--validate", "-l", "--list", "-e", "--edit", "-h", "--help", "-V", "--version"},
	},
	"nohup":   {},
	"command": {nonExecuting: []string{"-v", "-V"}},
}

func (wrapper commandWrapper) unwrap(args []string) []string {
	for hasCommandOption(args) && args[0] != "--" {
		var option commandOption
		option, args = takeCommandOption(args, wrapper.values)
		if slices.Contains(wrapper.nonExecuting, option.name) {
			return nil
		}
	}
	args = afterOptionTerminator(args)
	if wrapper.skipOperand && len(args) > 0 {
		return args[1:]
	}
	return args
}

func matchShellTarget(args []string, matches func(string) bool, depth int) bool {
	stdin := false
	for hasCommandOption(args) {
		flag := args[0]
		if flag == "--" {
			break
		}
		if flag == "--command" || !strings.HasPrefix(flag, "--") && strings.Contains(flag, "c") {
			return len(args) > 1 && shellCommandMatches(args[1], matches, depth+1)
		}
		stdin = stdin || flag == "-s"
		_, args = takeCommandOption(args, []string{"-o", "-O", "--rcfile", "--init-file"})
	}
	return !stdin && matchFirstTarget(afterOptionTerminator(args), matches)
}

func matchPythonTarget(args []string, matches func(string) bool) bool {
	for hasCommandOption(args) && args[0] != "--" {
		// CPython accepts a run of short flags before a value-taking flag.
		if flag := args[0]; !strings.HasPrefix(flag, "--") {
			if i := strings.IndexAny(flag[1:], "cmWX"); i > 0 {
				args = append([]string{"-" + flag[i+1:]}, args[1:]...)
			}
		}
		var opt commandOption
		opt, args = takeCommandOption(args, []string{"-c", "-m", "-W", "-X", "--check-hash-based-pycs"})
		switch opt.name {
		case "-m":
			return matches(opt.value)
		case "-c":
			return false
		}
	}
	return matchFirstTarget(afterOptionTerminator(args), matches)
}

var jsValueOptions = []string{
	"--title", "-C", "--conditions", "-r", "--require", "--import", "--loader", "--experimental-loader",
	"-e", "--eval", "-p", "--print", "--env-file", "--env-file-if-exists", "--max-old-space-size",
	"--max-semi-space-size", "--max-http-header-size", "--redirect-warnings", "--icu-data-dir", "--input-type",
	"--heapsnapshot-signal", "--heapsnapshot-near-heap-limit", "--diagnostic-dir", "--report-directory",
	"--report-dir", "--report-filename", "--report-signal", "--cpu-prof-dir", "--cpu-prof-name",
	"--cpu-prof-interval", "--heap-prof-dir", "--heap-prof-name", "--heap-prof-interval",
	"--trace-event-categories", "--trace-event-file-pattern", "--trace-require-module", "--openssl-config",
	"--tls-cipher-list", "--tls-keylog", "--watch-path", "--disable-warning", "--disable-proto",
	"--dns-result-order", "--unhandled-rejections", "--v8-pool-size", "--stack-size", "--inspect-publish-uid",
	"--localstorage-file", "--experimental-default-type", "--experimental-config-file", "--experimental-sea-config",
	"--experimental-test-isolation", "--test-name-pattern", "--test-reporter", "--test-reporter-destination",
	"--test-shard", "--test-timeout", "--test-concurrency", "--test-skip-pattern", "--secure-heap",
	"--secure-heap-min", "--snapshot-blob", "--build-snapshot-config", "--run", "--config", "--project",
	"--tsconfig", "--preload", "--cwd", "--import-map", "--lock", "--ext", "--cert", "--location", "--seed", "--v8-flags",
}

var jsModuleFlags = []string{"-r", "--require", "--import", "--loader", "--experimental-loader", "--preload"}
var jsInlineFlags = []string{"-e", "--eval", "-p", "--print"}

var runnerValueFlags = []string{
	"-p", "--package", "--from", "--with", "--with-editable", "--with-requirements",
	"--python", "--spec", "--pip-args", "--index", "--index-url", "--extra-index-url",
	"--project", "--directory", "--resolution", "--prerelease", "--cache-dir", "-c", "--call",
}

type commandRunner struct {
	runSubcommand, packageTarget, shellCall bool
}

var commandRunners = map[string]commandRunner{
	"npx":  {packageTarget: true, shellCall: true},
	"pnpx": {packageTarget: true, shellCall: true},
	"uvx":  {packageTarget: true},
	"pipx": {packageTarget: true, runSubcommand: true},
	"uv":   {runSubcommand: true},
}

func (runner commandRunner) match(args []string, matches func(string) bool, depth int) bool {
	options, rest := appendCommandOptions(nil, args, runnerValueFlags)
	if runner.runSubcommand {
		if len(rest) == 0 || rest[0] != "run" {
			return false
		}
		options, rest = appendCommandOptions(options, rest[1:], runnerValueFlags)
	}
	for _, opt := range options {
		switch opt.name {
		case "-p", "--package", "--from", "--spec":
			if runner.packageTarget && matches(opt.value) {
				return true
			}
		case "-c", "--call":
			if runner.shellCall && shellCommandMatches(opt.value, matches, depth+1) {
				return true
			}
		}
	}
	if runner.runSubcommand {
		return matchCommandWords(rest, matches, depth+1)
	}
	return matchFirstTarget(rest, matches)
}

type scriptFlags struct {
	values, inline, targets, imports []string
	runSubcommand, scanAfterInline   bool
}

var jsScriptValues = append(slices.Clone(jsValueOptions), "-c")

func jsScript(runSubcommand bool) scriptFlags {
	return scriptFlags{values: jsScriptValues, inline: jsInlineFlags, imports: jsModuleFlags,
		runSubcommand: runSubcommand, scanAfterInline: true}
}

var scriptInterpreters = map[string]scriptFlags{
	"ruby":      {values: []string{"-e", "-r", "-I", "-C", "-E"}, inline: []string{"-e"}, imports: []string{"-r"}},
	"perl":      {values: []string{"-e", "-E", "-I", "-M", "-m"}, inline: []string{"-e", "-E"}, imports: []string{"-M", "-m"}},
	"php":       {values: []string{"-r", "-f", "-d", "-c", "-B", "-R", "-F", "-E"}, inline: []string{"-r", "-B", "-R", "-E"}, targets: []string{"-f", "-F"}},
	"osascript": {values: []string{"-e", "-l", "-s"}, inline: []string{"-e"}},
	"node":      {values: jsValueOptions, inline: append(slices.Clone(jsInlineFlags), "-c", "--check"), imports: jsModuleFlags, scanAfterInline: true},
	"bun":       jsScript(true), "deno": jsScript(true), "tsx": jsScript(false), "ts-node": jsScript(false),
}

func (flags scriptFlags) match(args []string, matches func(string) bool) bool {
	inline := false
	for {
		for hasCommandOption(args) && args[0] != "--" {
			var opt commandOption
			opt, args = takeCommandOption(args, flags.values)
			switch {
			case slices.Contains(flags.inline, opt.name):
				if !flags.scanAfterInline {
					return false
				}
				inline = true
			case slices.Contains(flags.targets, opt.name):
				return matches(opt.value)
			case slices.Contains(flags.imports, opt.name) && matches(opt.value):
				return true
			}
		}
		if inline {
			return false
		}
		args = afterOptionTerminator(args)
		if !flags.runSubcommand || len(args) == 0 || args[0] != "run" {
			return matchFirstTarget(args, matches)
		}
		args = args[1:]
		flags.runSubcommand = false
	}
}
