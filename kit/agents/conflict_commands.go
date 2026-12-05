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

func commandOptions(words []string, takesValue ...string) ([]commandOption, []string) {
	var options []commandOption
	for len(words) > 0 && strings.HasPrefix(words[0], "-") && words[0] != "-" {
		if words[0] == "--" {
			return options, words[1:]
		}
		var option commandOption
		option, words = takeCommandOption(words, takesValue)
		options = append(options, option)
	}
	return options, words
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
		if flags, ok := wrapperFlags[program]; ok {
			words = unwrapCommand(program, args, flags)
			continue
		}
		switch program {
		case "sh", "bash", "zsh", "dash", "ksh", "fish":
			return matchShellTarget(args, matches, depth)
		case "node", "bun", "deno", "tsx", "ts-node":
			return matchJSTarget(program, args, matches)
		case "npx", "pnpx", "uvx", "pipx", "uv":
			return matchRunnerTarget(program, args, matches, depth)
		default:
			if flags, ok := scriptInterpreters[program]; ok {
				return matchScriptTarget(flags, args, matches)
			}
			return pythonExecutable.MatchString(program) && matchPythonTarget(args, matches)
		}
	}
	return false
}

var wrapperFlags = map[string][]string{
	"env":     {"-u", "--unset", "-C", "--chdir"},
	"exec":    {"-a"},
	"time":    {"-f", "--format", "-o", "--output"},
	"nice":    {"-n", "--adjustment"},
	"timeout": {"-s", "--signal", "-k", "--kill-after"},
	"sudo":    {"-u", "--user", "-g", "--group", "-C", "-D", "-R", "-p", "-r", "-t", "-T", "--chdir"},
	"nohup":   nil,
	"command": nil,
}

var nonExecutingWrapperFlags = map[string][]string{
	"command": {"-v", "-V"},
	"sudo":    {"-v", "--validate", "-l", "--list", "-e", "--edit", "-h", "--help", "-V", "--version"},
}

func unwrapCommand(program string, args, valueFlags []string) []string {
	opts, rest := commandOptions(args, valueFlags...)
	for _, opt := range opts {
		if slices.Contains(nonExecutingWrapperFlags[program], opt.name) {
			return nil
		}
	}
	if program == "timeout" && len(rest) > 0 {
		return rest[1:]
	}
	return rest
}

func matchShellTarget(args []string, matches func(string) bool, depth int) bool {
	stdin := false
	for len(args) > 0 && strings.HasPrefix(args[0], "-") && args[0] != "-" {
		flag := args[0]
		if flag == "--" {
			return !stdin && matchFirstTarget(args[1:], matches)
		}
		if flag == "--command" || !strings.HasPrefix(flag, "--") && strings.Contains(flag, "c") {
			return len(args) > 1 && shellCommandMatches(args[1], matches, depth+1)
		}
		stdin = stdin || flag == "-s"
		_, args = takeCommandOption(args, []string{"-o", "-O", "--rcfile", "--init-file"})
	}
	return !stdin && matchFirstTarget(args, matches)
}

func matchPythonTarget(args []string, matches func(string) bool) bool {
	for len(args) > 0 && strings.HasPrefix(args[0], "-") && args[0] != "-" {
		if args[0] == "--" {
			return matchFirstTarget(args[1:], matches)
		}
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
	return matchFirstTarget(args, matches)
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

func matchJSTarget(program string, args []string, matches func(string) bool) bool {
	flags := scriptFlags{values: jsValueOptions, inline: jsInlineFlags, imports: jsModuleFlags}
	if program == "node" {
		flags.inline = append(slices.Clone(jsInlineFlags), "-c", "--check")
	} else {
		flags.values = append(slices.Clone(jsValueOptions), "-c")
	}
	options, rest := commandOptions(args, flags.values...)
	if matched, stop := matchScriptOptions(flags, options, matches, false); stop {
		return matched
	}
	if (program == "bun" || program == "deno") && len(rest) > 0 && rest[0] == "run" {
		subOptions, args := commandOptions(rest[1:], flags.values...)
		if matched, stop := matchScriptOptions(flags, subOptions, matches, false); stop {
			return matched
		}
		rest = args
	}
	return matchFirstTarget(rest, matches)
}

func matchRunnerTarget(program string, args []string, matches func(string) bool, depth int) bool {
	valueFlags := []string{"-p", "--package", "--from", "--with", "--with-editable", "--with-requirements",
		"--python", "--spec", "--pip-args", "--index", "--index-url", "--extra-index-url", "--project", "--directory",
		"--resolution", "--prerelease", "--cache-dir", "-c", "--call"}
	options, rest := commandOptions(args, valueFlags...)
	isRun := (program == "uv" || program == "pipx") && len(rest) > 0 && rest[0] == "run"
	if isRun {
		var runOptions []commandOption
		runOptions, rest = commandOptions(rest[1:], valueFlags...)
		options = append(options, runOptions...)
	} else if program == "uv" || program == "pipx" {
		return false
	}
	for _, opt := range options {
		switch opt.name {
		case "-p", "--package", "--from", "--spec":
			if program != "uv" && matches(opt.value) {
				return true
			}
		case "-c", "--call":
			if (program == "npx" || program == "pnpx") && shellCommandMatches(opt.value, matches, depth+1) {
				return true
			}
		}
	}
	if isRun {
		return matchCommandWords(rest, matches, depth+1)
	}
	return matchFirstTarget(rest, matches)
}

type scriptFlags struct {
	values, inline, targets, imports []string
}

var scriptInterpreters = map[string]scriptFlags{
	"ruby":      {values: []string{"-e", "-r", "-I", "-C", "-E"}, inline: []string{"-e"}, imports: []string{"-r"}},
	"perl":      {values: []string{"-e", "-E", "-I", "-M", "-m"}, inline: []string{"-e", "-E"}, imports: []string{"-M", "-m"}},
	"php":       {values: []string{"-r", "-f", "-d", "-c", "-B", "-R", "-F", "-E"}, inline: []string{"-r", "-B", "-R", "-E"}, targets: []string{"-f", "-F"}},
	"osascript": {values: []string{"-e", "-l", "-s"}, inline: []string{"-e"}},
}

func matchScriptTarget(flags scriptFlags, args []string, matches func(string) bool) bool {
	options, script := commandOptions(args, flags.values...)
	if matched, stop := matchScriptOptions(flags, options, matches, true); stop {
		return matched
	}
	return matchFirstTarget(script, matches)
}

func matchScriptOptions(flags scriptFlags, options []commandOption, matches func(string) bool, inlineStops bool) (matched, stop bool) {
	inline := false
	for _, opt := range options {
		switch {
		case slices.Contains(flags.inline, opt.name):
			if inlineStops {
				return false, true
			}
			inline = true
		case slices.Contains(flags.targets, opt.name):
			return matches(opt.value), true
		case slices.Contains(flags.imports, opt.name) && matches(opt.value):
			return true, true
		}
	}
	return false, inline
}
