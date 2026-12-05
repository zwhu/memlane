package hooks

import (
	"path"
	"strings"
	"unicode"
)

type shellWordToken struct {
	text                string
	separator, redirect bool
	offset              int
}

func shellTokens(command string) []shellWordToken {
	return tokenizeShell(command, false)
}

func tokenizeShell(command string, skipPatchBodies bool) []shellWordToken {
	var tokens []shellWordToken
	var word strings.Builder
	var quote rune
	var escaped, started bool
	flush := func() {
		if started {
			tokens = append(tokens, shellWordToken{text: word.String()})
			word.Reset()
			started = false
		}
	}
	lineStart, skipUntil := 0, 0
	for offset, ch := range command {
		if offset < skipUntil {
			continue
		}
		switch {
		case escaped:
			if quote == '"' && !strings.ContainsRune("$`\"\\\n", ch) {
				word.WriteRune('\\')
			}
			if ch != '\n' {
				word.WriteRune(ch)
				started = true
			}
			escaped = false
		case ch == '\\' && quote != '\'':
			escaped = true
		case quote != 0:
			if ch == quote {
				quote = 0
			} else {
				word.WriteRune(ch)
			}
		case ch == '\'' || ch == '"':
			quote, started = ch, true
		case ch == '\n':
			flush()
			if skipPatchBodies {
				skipUntil = patchHereDocEnd(command, offset+1, tokens[lineStart:])
			}
			tokens = append(tokens, shellWordToken{separator: true})
			lineStart = len(tokens)
		case strings.ContainsRune(";|&()", ch):
			flush()
			tokens = append(tokens, shellWordToken{separator: true})
		case unicode.IsSpace(ch):
			flush()
		case ch == '>' || ch == '<':
			flush()
			tokens = append(tokens, shellWordToken{text: string(ch), redirect: true, offset: offset})
		default:
			word.WriteRune(ch)
			started = true
		}
	}
	flush()
	return tokens
}

func shellPaths(command string) []string {
	var paths []string
	tokens := tokenizeShell(command, true)
	for len(tokens) > 0 {
		end := 0
		for end < len(tokens) && !tokens[end].separator {
			end++
		}
		paths = append(paths, commandPaths(tokens[:end])...)
		tokens = tokens[min(end+1, len(tokens)):]
	}
	return paths
}

func commandPaths(words []shellWordToken) []string {
	if len(words) == 0 {
		return nil
	}
	cmd := path.Base(words[0].text)
	search := cmd == "grep" || cmd == "rg" || cmd == "egrep" || cmd == "fgrep"
	code := cmd == "echo" || cmd == "printf" || cmd == "awk" || cmd == "sed"
	var paths []string
	var skip, redirected, patternSet, endOptions bool
	for _, word := range words[1:] {
		value := word.text
		switch {
		case word.redirect:
			redirected = true
		case redirected:
			paths = append(paths, value)
			redirected = false
		case skip:
			skip = false
		case value == "--":
			endOptions = true
		case !endOptions && strings.HasPrefix(value, "-"):
			option, argument, inline := strings.Cut(value, "=")
			switch option {
			case "-e", "--regexp":
				if search {
					skip, patternSet = !inline, true
				} else if cmd == "node" || cmd == "ruby" || cmd == "perl" {
					skip = !inline
				}
			case "-c", "--eval", "--print-code":
				if cmd == "sh" || cmd == "bash" || cmd == "zsh" || cmd == "node" || strings.HasPrefix(cmd, "python") {
					skip = !inline
				}
			case "-g", "--glob", "--iglob", "--max-count", "--context", "--color", "--type", "--type-not":
				skip = search && !inline
			case "-f", "--file":
				patternSet = patternSet || search
				if inline {
					paths = append(paths, argument)
				}
			default:
				if inline {
					paths = append(paths, argument)
				}
			}
		case search && !patternSet:
			patternSet = true
		case code || strings.Contains(value, "://"):
			continue
		default:
			paths = append(paths, value)
		}
	}
	return paths
}

func rawPatchInput(command string) bool {
	first, _, _ := strings.Cut(strings.TrimLeftFunc(command, unicode.IsSpace), "\n")
	if first == "*** Begin Patch" || strings.HasPrefix(first, "--- ") || strings.HasPrefix(first, "+++ ") {
		return true
	}
	for _, prefix := range patchHeaders {
		if strings.HasPrefix(first, prefix) {
			return true
		}
	}
	return false
}

// Skip quoted apply_patch heredoc data while retaining surrounding shell
// segments. Patch headers are checked independently by patchTargets.
func patchHereDocEnd(command string, start int, header []shellWordToken) int {
	var executable string
	for i, token := range header {
		switch {
		case token.separator:
			executable = ""
		case executable == "" && !token.redirect:
			executable = path.Base(token.text)
		case executable == "apply_patch" && token.redirect && token.text == "<" && i+2 < len(header):
			next, word := header[i+1], header[i+2]
			if !next.redirect || next.text != "<" || next.offset != token.offset+1 || word.separator || word.redirect {
				continue
			}
			raw := command[next.offset+1 : start-1]
			delimiter := word.text
			stripTabs := strings.HasPrefix(raw, "-")
			if stripTabs {
				raw, delimiter = raw[1:], strings.TrimPrefix(delimiter, "-")
			}
			raw = strings.TrimLeft(raw, " \t")
			if delimiter == "" || raw == "" || raw[0] != '\'' && raw[0] != '"' {
				continue
			}
			for offset := start; offset < len(command); {
				line, _, newline := strings.Cut(command[offset:], "\n")
				candidate := line
				if stripTabs {
					candidate = strings.TrimLeft(candidate, "\t")
				}
				suffix, found := strings.CutPrefix(candidate, delimiter)
				trimmed := strings.TrimLeft(suffix, " \t")
				if found && (trimmed == "" || strings.ContainsRune(";&|", rune(trimmed[0]))) {
					return offset + len(line) - len(trimmed)
				}
				if !newline {
					break
				}
				offset += len(line) + 1
			}
		}
	}
	return start
}
