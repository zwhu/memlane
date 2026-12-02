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
	found, valid := scan.commands(depth, false)
	return valid && found
}

// conflictShellScanner recognizes literal shell words and command boundaries.
// Expansions remain opaque, except for the commands inside substitutions.
type conflictShellScanner struct {
	input   string
	matches func(string) bool
	offset  int
}

func (s *conflictShellScanner) commands(depth int, inParens bool) (found, valid bool) {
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
			if s.offset >= len(s.input) {
				return false, false
			}
			next := s.input[s.offset]
			if quote == '"' && !strings.ContainsRune("\\\"$`\n", rune(next)) {
				word.WriteByte(ch)
				continue
			}
			s.offset++
			if next != '\n' {
				wordStarted = true
				word.WriteByte(next)
			}
		case ch == '$' && strings.HasPrefix(s.input[s.offset:], "("):
			arithmetic := strings.HasPrefix(s.input[s.offset:], "((")
			s.offset++
			matched, ok := s.commands(depth+1, true)
			if !ok {
				return false, false
			}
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
		case ch == ' ' || ch == '\t':
			flushWord()
		case ch == '#' && !wordStarted:
			if end := strings.IndexByte(s.input[s.offset:], '\n'); end >= 0 {
				s.offset += end
			} else {
				s.offset = len(s.input)
			}
		case ch == '(':
			flushCommand()
			matched, ok := s.commands(depth+1, true)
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
				// A here-document body is data. Leave unsupported syntax opaque.
				return false, false
			}
			if len(next) > 0 && strings.ContainsRune(">&|", rune(next[0])) {
				s.offset++
			}
			redirect = true
		case strings.ContainsRune(";&|\n", rune(ch)):
			flushCommand()
			redirect = false
		default:
			wordStarted = true
			word.WriteByte(ch)
		}
	}
	flushCommand()
	return found, quote == 0 && !inParens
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
		switch program {
		case "env", "exec", "nohup", "command", "time", "nice", "timeout", "sudo":
			words = unwrapCommand(program, args)
		case "sh", "bash", "zsh", "dash", "ksh", "fish":
			return matchShellTarget(args, matches, depth)
		case "node", "bun", "deno", "tsx", "ts-node":
			return matchJSTarget(program, args, matches)
		case "npx", "pnpx", "uvx", "pipx", "uv":
			return matchRunnerTarget(program, args, matches, depth)
		case "ruby", "perl", "php", "osascript":
			return matchScriptTarget(program, args, matches)
		default:
			return pythonExecutable.MatchString(program) && matchPythonTarget(args, matches)
		}
	}
	return false
}

func unwrapCommand(program string, args []string) []string {
	var valueFlags []string
	switch program {
	case "env":
		valueFlags = []string{"-u", "--unset", "-C", "--chdir"}
	case "exec":
		valueFlags = []string{"-a"}
	case "time":
		valueFlags = []string{"-f", "--format", "-o", "--output"}
	case "nice":
		valueFlags = []string{"-n", "--adjustment"}
	case "timeout":
		valueFlags = []string{"-s", "--signal", "-k", "--kill-after"}
	case "sudo":
		valueFlags = []string{"-u", "--user", "-g", "--group", "-C", "-D", "-R", "-p", "-r", "-t", "-T", "--chdir"}
	}
	opts, rest := commandOptions(args, valueFlags...)
	switch program {
	case "command":
		if slices.ContainsFunc(opts, func(o commandOption) bool { return o.name == "-v" || o.name == "-V" }) {
			return nil
		}
	case "sudo":
		if slices.ContainsFunc(opts, func(o commandOption) bool {
			switch o.name {
			case "-v", "--validate", "-l", "--list", "-e", "--edit", "-h", "--help", "-V", "--version":
				return true
			}
			return false
		}) {
			return nil
		}
	case "timeout":
		if len(rest) > 0 {
			return rest[1:]
		}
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

func matchJSTarget(program string, args []string, matches func(string) bool) bool {
	for {
		options, rest := commandOptions(args, "-r", "--require", "--import", "--loader", "--experimental-loader",
			"-e", "--eval", "-p", "--print", "--conditions", "--env-file", "--config", "-c", "--project")
		eval := false
		for _, opt := range options {
			switch opt.name {
			case "-r", "--require", "--import", "--loader", "--experimental-loader":
				if matches(opt.value) {
					return true
				}
			case "-e", "--eval", "-p", "--print":
				eval = true
			}
		}
		if eval {
			return false
		}
		if (program == "bun" || program == "deno") && len(rest) > 0 && rest[0] == "run" {
			args, program = rest[1:], ""
			continue
		}
		return matchFirstTarget(rest, matches)
	}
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

func matchScriptTarget(program string, args []string, matches func(string) bool) bool {
	var valueFlags []string
	switch program {
	case "ruby":
		valueFlags = []string{"-e", "-r", "-I", "-C", "-E"}
	case "perl":
		valueFlags = []string{"-e", "-E", "-I", "-M", "-m"}
	case "php":
		valueFlags = []string{"-r", "-f", "-d", "-c", "-B", "-R", "-F", "-E"}
	case "osascript":
		valueFlags = []string{"-e", "-l", "-s"}
	}
	options, script := commandOptions(args, valueFlags...)
	for _, opt := range options {
		switch {
		case opt.name == "-e" && program != "php", opt.name == "-E" && program == "perl",
			program == "php" && slices.Contains([]string{"-r", "-B", "-R", "-E"}, opt.name):
			return false
		case program == "php" && (opt.name == "-f" || opt.name == "-F"):
			return matches(opt.value)
		case opt.name == "-r" && program == "ruby", opt.name == "-M" && program == "perl", opt.name == "-m" && program == "perl":
			if matches(opt.value) {
				return true
			}
		}
	}
	return matchFirstTarget(script, matches)
}
