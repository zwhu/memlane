package agents

import (
	"errors"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"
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
var literalHookInvocation = regexp.MustCompile(`^(` + hookWord + `(?:[ \t]+` + hookWord + `){2,3})(?:[ \t;&|<>()\r\n]|$)`)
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
	return err == nil && n != 0 && strconv.FormatUint(n, 10) == port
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

// SameHookKeyFile reports whether both paths identify the same valid private hook key.
func SameHookKeyFile(actual, expected string) bool {
	actualInfo, ok := ValidPrivateKeyFile(actual)
	if !ok {
		return false
	}
	expectedInfo, ok := ValidPrivateKeyFile(expected)
	return ok && os.SameFile(actualInfo, expectedInfo)
}

// ValidPrivateKeyFile checks an absolute hook key path and returns the validated file's identity.
func ValidPrivateKeyFile(path string) (os.FileInfo, bool) {
	if !filepath.IsAbs(path) {
		return nil, false
	}
	valid := func(info os.FileInfo) bool {
		return info.Mode() == 0o600 && info.Size() >= 1 && info.Size() <= 4096
	}
	initial, err := os.Lstat(path)
	if err != nil || !valid(initial) {
		return nil, false
	}
	fd, err := syscall.Open(path, syscall.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK|syscall.O_CLOEXEC, 0)
	if err != nil {
		return nil, false
	}
	f := os.NewFile(uintptr(fd), path)
	defer f.Close()
	info, err := f.Stat()
	if err != nil || !valid(info) || !os.SameFile(initial, info) {
		return nil, false
	}
	data, err := io.ReadAll(io.LimitReader(f, 4097))
	key := strings.TrimSpace(string(data))
	if err != nil || len(data) > 4096 || key == "" || strings.ContainsFunc(key, func(r rune) bool { return r < 0x21 || r > 0x7e }) {
		return nil, false
	}
	return info, true
}

func hookConnectionArgs(words []string) bool {
	return len(words) == 4 && words[0] == "--gateway-url" && ValidLoopbackHTTPURL(words[1]) &&
		words[2] == "--key-file" && filepath.IsAbs(words[3])
}

func hookDynamicArgs(words []string) (profileDir string, ok bool) {
	switch len(words) {
	case 0:
		return "", true
	case 1:
		if val, found := strings.CutPrefix(words[0], "--profile="); found && filepath.IsAbs(val) {
			return val, true
		}
		return "", false
	case 2:
		if words[0] == "--profile" && filepath.IsAbs(words[1]) {
			return words[1], true
		}
		return "", false
	default:
		return "", false
	}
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

func nativeHookInvocation(words []string, ctx HookCommandContext) bool {
	return len(words) >= 4 && filepath.IsAbs(words[0]) && words[1] == "hook" &&
		hookHostMatches(words[2], ctx.HostKind) && cliHookEventMatches(words[2], words[3], ctx.Event) &&
		(strings.EqualFold(filepath.Base(words[0]), "memlane") || sameConfiguredHookBinary(words[0], ctx.BinaryPath))
}

func standaloneHookInvocation(words []string, ctx HookCommandContext) bool {
	return len(words) >= 3 && filepath.IsAbs(words[0]) && strings.EqualFold(filepath.Base(words[0]), "memlane-hook") &&
		hookHostMatches(words[1], ctx.HostKind) && hookDisplayEventMatches(words[2], ctx.Event)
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
	if nativeHookInvocation(words, ctx) {
		if _, ok := hookDynamicArgs(words[4:]); ok {
			return HookCommandManagedCurrent
		}
		if hookConnectionArgs(words[4:]) {
			return HookCommandManagedLegacy
		}
	}
	if absolute && strings.EqualFold(base, "memlane-hook") {
		if len(words) == 2 && hookDisplayEventMatches(words[1], ctx.Event) ||
			standaloneHookInvocation(words, ctx) &&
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

// ManagedHookCommandBinding extracts a static binding from a legacy V1 Memlane hook command.
func ManagedHookCommandBinding(entry map[string]any, ctx HookCommandContext) (gatewayURL, keyFile string, ok bool) {
	if entry["type"] != "command" {
		return "", "", false
	}
	command, _ := entry["command"].(string)
	words := literalHookWords(command)
	if !nativeHookInvocation(words, ctx) || !hookConnectionArgs(words[4:]) {
		return "", "", false
	}
	return words[5], words[7], true
}

// HookBindingInspection describes a managed hook and any verifiable literal binding.
type HookBindingInspection struct {
	Managed    bool
	Dynamic    bool
	Static     bool
	BinaryPath string
	ProfileDir string
	GatewayURL string
	KeyFile    string
}

// InspectManagedHookBinding diagnoses bindings without granting installer ownership.
func InspectManagedHookBinding(entry map[string]any, ctx HookCommandContext) HookBindingInspection {
	command, ok := entry["command"].(string)
	if entry["type"] != "command" || !ok {
		return HookBindingInspection{}
	}
	words := literalHookWords(command)
	if words == nil {
		if entry["_memlane_managed"] == "memlane-hook" {
			return HookBindingInspection{Managed: true}
		}
		// Only use the literal invocation prefix for identification. The shell
		// can change what gets executed, so its binding cannot be verified.
		prefix := literalHookInvocation.FindStringSubmatch(strings.TrimLeft(command, " \t"))
		if prefix == nil {
			return HookBindingInspection{}
		}
		words = literalHookWords(prefix[1])
		return HookBindingInspection{Managed: nativeHookInvocation(words, ctx) || standaloneHookInvocation(words, ctx)}
	}
	switch {
	case nativeHookInvocation(words, ctx):
		return inspectHookBindingFlags(words[0], words[4:], true)
	case standaloneHookInvocation(words, ctx):
		return inspectHookBindingFlags(words[0], words[3:], false)
	default:
		return HookBindingInspection{}
	}
}

func inspectHookBindingFlags(binaryPath string, words []string, allowDynamic bool) HookBindingInspection {
	result := HookBindingInspection{Managed: true, BinaryPath: binaryPath}
	var gateway, key, profileDir string
	for len(words) > 0 {
		if words[0] == "--" {
			if len(words) != 1 {
				return result
			}
			break
		}
		arg, ok := strings.CutPrefix(words[0], "-")
		if !ok {
			return result
		}
		name, value, assigned := strings.Cut(strings.TrimPrefix(arg, "-"), "=")
		words = words[1:]
		if name == "verbose" {
			if assigned {
				if _, err := strconv.ParseBool(value); err != nil {
					return result
				}
			}
			continue
		}
		if !assigned {
			if len(words) == 0 {
				return result
			}
			value, words = words[0], words[1:]
		}
		switch {
		case name == "gateway-url" && gateway == "" && ValidLoopbackHTTPURL(value):
			gateway = value
		case name == "key-file" && key == "" && filepath.IsAbs(value):
			key = value
		case name == "profile" && profileDir == "" && filepath.IsAbs(value):
			profileDir = value
		case name == "timeout":
			if _, err := time.ParseDuration(value); err != nil {
				return result
			}
		default:
			return result
		}
	}
	result.ProfileDir = profileDir
	if gateway != "" && key != "" {
		result.Static, result.GatewayURL, result.KeyFile = true, gateway, key
	} else if allowDynamic && gateway == "" && key == "" {
		result.Dynamic = true
	}
	return result
}
