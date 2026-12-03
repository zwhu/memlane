package agents

import (
	"errors"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

type HookCommandKind int

const (
	HookCommandOther HookCommandKind = iota
	HookCommandManagedCurrent
	HookCommandManagedLegacy
)

type HookCommandContext struct {
	HostKind, Event, GroupName, BinaryPath string
}

// The installer uses literal shell words, including adjacent quoted parts
// such as '/path'"'"'s directory/Memlane'. Unquoted shell operators and
// expansions are outside this grammar.
const hookWord = `(?:[-a-zA-Z0-9_./:@%+=,]+|'[^']*'|"[^"$` + "`" + `\\]*")+`

var literalHookCommand = regexp.MustCompile(`^` + hookWord + `(?:[ \t]+` + hookWord + `)*$`)
var literalHookPart = regexp.MustCompile(`[-a-zA-Z0-9_./:@%+=,]+|'[^']*'|"[^"$` + "`" + `\\]*"|[ \t]+`)
var legacyIDEScript = regexp.MustCompile(`/managed-marketplaces/trae_ide-[a-f0-9]{24}/[a-f0-9]{20}/plugins/cognee/scripts/trae_ide_hook\.py$`)
var pythonExecutable = regexp.MustCompile(`^python(?:3(?:\.[0-9]+)?)?$`)
var legacyHookNames = []string{"memlane-cognee", "memlane_cognee", "memlane-memory"}

func literalHookWords(command string) []string {
	if strings.ContainsAny(command, "\r\n\x00") {
		return nil
	}
	command = strings.Trim(command, " \t")
	if !literalHookCommand.MatchString(command) {
		return nil
	}
	var words []string
	var word strings.Builder
	for _, part := range literalHookPart.FindAllString(command, -1) {
		switch part[0] {
		case ' ', '\t':
			words = append(words, word.String())
			word.Reset()
		case '\'', '"':
			word.WriteString(part[1 : len(part)-1])
		default:
			word.WriteString(part)
		}
	}
	return append(words, word.String())
}

// ValidLoopbackHTTPURL reports whether a hook can use this local gateway URL.
func ValidLoopbackHTTPURL(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "http" || u.User != nil || u.RawQuery != "" || u.ForceQuery ||
		strings.Contains(raw, "#") || (u.Path != "" && u.Path != "/") || u.RawPath != "" {
		return false
	}
	host, port := u.Hostname(), u.Port()
	if (host != "localhost" && host != "127.0.0.1") || u.Host != host+":"+port {
		return false
	}
	n, err := strconv.ParseUint(port, 10, 16)
	return err == nil && n != 0
}

// SameLoopbackGatewayURL reports whether both URLs address the same local gateway port.
func SameLoopbackGatewayURL(actual, expected string) bool {
	if !ValidLoopbackHTTPURL(actual) || !ValidLoopbackHTTPURL(expected) {
		return false
	}
	actualURL, _ := url.Parse(actual)
	expectedURL, _ := url.Parse(expected)
	actualPort, _ := strconv.ParseUint(actualURL.Port(), 10, 16)
	expectedPort, _ := strconv.ParseUint(expectedURL.Port(), 10, 16)
	return actualPort == expectedPort
}

// SameHookKeyFile reports whether the hook key is a regular file matching the expected path.
func SameHookKeyFile(actual, expected string) bool {
	if !filepath.IsAbs(actual) || !filepath.IsAbs(expected) {
		return false
	}
	actualInfo, err := os.Stat(actual)
	if err != nil || !actualInfo.Mode().IsRegular() {
		return false
	}
	expectedInfo, err := os.Stat(expected)
	if err == nil {
		return expectedInfo.Mode().IsRegular() && os.SameFile(actualInfo, expectedInfo)
	}
	if !errors.Is(err, os.ErrNotExist) {
		return false
	}
	actualPath, err := filepath.EvalSymlinks(actual)
	expectedPath, ok := canonicalMissingHookBinary(expected)
	return err == nil && ok && actualPath == expectedPath
}

func hookConnectionArgs(words []string) bool {
	return len(words) == 4 && words[0] == "--gateway-url" && ValidLoopbackHTTPURL(words[1]) &&
		words[2] == "--key-file" && filepath.IsAbs(words[3])
}

func hookHostMatches(host, want string) bool {
	host = strings.ReplaceAll(strings.ToLower(host), "_", "-")
	if want != "" && host != strings.ReplaceAll(strings.ToLower(want), "_", "-") {
		return false
	}
	switch host {
	case HostCodex, HostTraeX, "trae-ide", HostAntigravity:
		return true
	default:
		return false
	}
}

func hookDisplayEventMatches(event, want string) bool {
	event = DisplayHookEventName(event)
	return validHookEvent(event, want)
}

func cliHookEventMatches(host, event, want string) bool {
	return (event != "PreInvocation" || hookHostMatches(host, HostAntigravity)) && validHookEvent(event, want)
}

func validHookEvent(event, want string) bool {
	if want != "" && event != DisplayHookEventName(want) {
		return false
	}
	switch event {
	case "SessionStart", "UserPromptSubmit", "PreInvocation", "PostToolUse", "PostToolUseFailure", "Stop", "PreCompact", "SessionEnd":
		return true
	default:
		return false
	}
}

// ClassifyHookCommand matches known Memlane command forms without executing them.
func ClassifyHookCommand(command string, hasManagedMarker bool, ctx HookCommandContext) HookCommandKind {
	words := literalHookWords(command)
	if len(words) == 0 {
		return HookCommandOther
	}
	program := words[0]
	base := filepath.Base(program)
	absolute := filepath.IsAbs(program)
	if absolute && len(words) >= 4 && words[1] == "hook" && hookHostMatches(words[2], ctx.HostKind) &&
		cliHookEventMatches(words[2], words[3], ctx.Event) &&
		(strings.EqualFold(base, "memlane") || sameConfiguredHookBinary(program, ctx.BinaryPath)) {
		switch {
		case hookConnectionArgs(words[4:]):
			return HookCommandManagedCurrent
		case len(words) == 4 && hasManagedMarker:
			return HookCommandManagedLegacy
		}
	}
	if absolute && strings.EqualFold(base, "memlane-hook") {
		if len(words) == 2 && hookDisplayEventMatches(words[1], ctx.Event) ||
			len(words) >= 3 && hookHostMatches(words[1], ctx.HostKind) && hookDisplayEventMatches(words[2], ctx.Event) &&
				(len(words) == 3 || hookConnectionArgs(words[3:])) {
			return HookCommandManagedLegacy
		}
	}
	if len(words) == 1 && program == "./scripts/run-agy-hook" &&
		hookHostMatches(HostAntigravity, ctx.HostKind) && slices.Contains(legacyHookNames, ctx.GroupName) &&
		(ctx.Event == "" || hookDisplayEventMatches(ctx.Event, "")) {
		return HookCommandManagedLegacy
	}
	if hookHostMatches(HostTraeIDE, ctx.HostKind) && pythonExecutable.MatchString(base) {
		args := words[1:]
		if len(args) == 3 && args[0] == "-B" {
			args = args[1:]
		}
		if len(args) == 2 && filepath.IsAbs(args[0]) && legacyIDEScript.MatchString(args[0]) &&
			hookDisplayEventMatches(args[1], ctx.Event) {
			return HookCommandManagedLegacy
		}
	}
	if len(words) == 2 && absolute && hookDisplayEventMatches(words[1], ctx.Event) {
		dir := filepath.Dir(program)
		if filepath.Base(dir) == "scripts" {
			dir = filepath.Dir(dir)
		}
		if slices.Contains(legacyHookNames, filepath.Base(dir)) {
			switch base {
			case "hook.py", "legacy-hook":
				if hookHostMatches(HostCodex, ctx.HostKind) {
					return HookCommandManagedLegacy
				}
			case "traex_hook.py":
				if hookHostMatches(HostTraeX, ctx.HostKind) {
					return HookCommandManagedLegacy
				}
			}
		}
	}
	return HookCommandOther
}

func sameConfiguredHookBinary(program, binaryPath string) bool {
	if !filepath.IsAbs(program) || !filepath.IsAbs(binaryPath) {
		return false
	}
	progInfo, progErr := os.Stat(program)
	binInfo, binErr := os.Stat(binaryPath)
	if progErr == nil && binErr == nil {
		return os.SameFile(progInfo, binInfo)
	}
	if !errors.Is(progErr, os.ErrNotExist) || !errors.Is(binErr, os.ErrNotExist) {
		return false
	}
	progPath, progOK := canonicalMissingHookBinary(program)
	binPath, binOK := canonicalMissingHookBinary(binaryPath)
	return progOK && binOK && progPath == binPath
}

func canonicalMissingHookBinary(path string) (string, bool) {
	sep := string(filepath.Separator)
	if strings.HasSuffix(path, sep) || slices.Contains(strings.Split(path, sep), "..") {
		return "", false
	}
	var suffix []string
	for path = filepath.Clean(path); ; path = filepath.Dir(path) {
		resolved, err := filepath.EvalSymlinks(path)
		if err == nil {
			slices.Reverse(suffix)
			return filepath.Join(append([]string{resolved}, suffix...)...), true
		}
		if !errors.Is(err, os.ErrNotExist) || path == filepath.Dir(path) {
			return "", false
		}
		suffix = append(suffix, filepath.Base(path))
	}
}

func ClassifyHookEntry(entry map[string]any, ctx HookCommandContext) HookCommandKind {
	if entry["type"] != "command" {
		return HookCommandOther
	}
	command, _ := entry["command"].(string)
	return ClassifyHookCommand(command, entry["_memlane_managed"] == "memlane-hook", ctx)
}

// ManagedHookCommandBinding extracts the binding from a current Memlane hook command.
func ManagedHookCommandBinding(entry map[string]any, ctx HookCommandContext) (gatewayURL, keyFile string, ok bool) {
	if ClassifyHookEntry(entry, ctx) != HookCommandManagedCurrent {
		return "", "", false
	}
	words := literalHookWords(entry["command"].(string))
	return words[5], words[7], true
}
