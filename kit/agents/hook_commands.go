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
	"syscall"
	"time"
)

type HookCommandContext struct {
	HostKind, Event, BinaryPath string
}

// The installer uses literal shell words, including adjacent quoted parts
// such as '/path'"'"'s directory/Memlane'. Unquoted shell operators and
// expansions are outside this grammar.
const hookWord = `(?:[-a-zA-Z0-9_./:@%+=,]+|'[^']*'|"[^"$` + "`" + `\\]*")+`

var literalHookCommand = regexp.MustCompile(`^` + hookWord + `(?:[ \t]+` + hookWord + `)*$`)
var literalHookPart = regexp.MustCompile(`[-a-zA-Z0-9_./:@%+=,]+|'[^']*'|"[^"$` + "`" + `\\]*"|[ \t]+`)
var literalHookInvocation = regexp.MustCompile(`^(` + hookWord + `(?:[ \t]+` + hookWord + `){2,3})(?:[ \t;&|<>()\r\n]|$)`)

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
func ValidLoopbackHTTPURL(raw string) bool { return loopbackHTTPPort(raw) != "" }

func loopbackHTTPPort(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "http" || u.User != nil || u.RawQuery != "" || u.ForceQuery ||
		strings.Contains(raw, "#") || (u.Path != "" && u.Path != "/") || u.RawPath != "" {
		return ""
	}
	host, port := u.Hostname(), u.Port()
	if (host != "localhost" && host != "127.0.0.1") || u.Host != host+":"+port {
		return ""
	}
	n, err := strconv.ParseUint(port, 10, 16)
	if err != nil || n == 0 || strconv.FormatUint(n, 10) != port {
		return ""
	}
	return port
}

// SameLoopbackGatewayURL reports whether both URLs address the same local gateway port.
func SameLoopbackGatewayURL(actual, expected string) bool {
	port := loopbackHTTPPort(actual)
	return port != "" && port == loopbackHTTPPort(expected)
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

var errHookKeyTooLarge = errors.New("hook key exceeds size limit")

func ParsePrintableToken(data []byte) (string, bool) {
	token := strings.TrimSpace(string(data))
	if token == "" || strings.ContainsFunc(token, func(r rune) bool { return r < 0x21 || r > 0x7e }) {
		return "", false
	}
	return token, true
}

func OpenVerifiedRegularFile(path string, valid func(os.FileInfo) bool) (*os.File, os.FileInfo, error) {
	initial, err := os.Lstat(path)
	if err != nil {
		return nil, nil, err
	}
	if valid != nil && !valid(initial) {
		return nil, nil, errRegularFile
	}
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, nil, err
	}
	info, err := f.Stat()
	if err != nil || (valid != nil && !valid(info)) || !os.SameFile(initial, info) {
		_ = f.Close()
		if err != nil {
			return nil, nil, err
		}
		return nil, nil, errRegularFile
	}
	return f, info, nil
}

func ReadVerifiedKeyFile(path string, requireAbs bool) (string, os.FileInfo, bool) {
	if requireAbs && !filepath.IsAbs(path) {
		return "", nil, false
	}
	valid := func(info os.FileInfo) bool {
		return info.Mode() == 0o600 && info.Size() >= 1 && info.Size() <= 4096
	}
	f, info, err := OpenVerifiedRegularFile(path, valid)
	if err != nil {
		return "", nil, false
	}
	defer f.Close()
	data, err := readBounded(f, 4096, info.Size(), errHookKeyTooLarge)
	if err != nil {
		return "", nil, false
	}
	key, ok := ParsePrintableToken(data)
	if !ok {
		return "", nil, false
	}
	return key, info, true
}

// ValidPrivateKeyFile checks an absolute hook key path and returns the validated file's identity.
func ValidPrivateKeyFile(path string) (os.FileInfo, bool) {
	_, info, ok := ReadVerifiedKeyFile(path, true)
	return info, ok
}

const (
	hookGatewayFlag = "gateway-url"
	hookKeyFlag     = "key-file"
	hookProfileFlag = "profile"
)

func hookConnectionArgs(words []string) bool {
	return len(words) == 4 && words[0] == "--"+hookGatewayFlag && ValidLoopbackHTTPURL(words[1]) &&
		words[2] == "--"+hookKeyFlag && filepath.IsAbs(words[3])
}

func hookDynamicArgs(words []string) bool {
	switch len(words) {
	case 0:
		return true
	case 1:
		value, ok := strings.CutPrefix(words[0], "--"+hookProfileFlag+"=")
		return ok && filepath.IsAbs(value)
	case 2:
		return words[0] == "--"+hookProfileFlag && filepath.IsAbs(words[1])
	}
	return false
}

func hookHostMatches(host, want string) bool {
	host = strings.ReplaceAll(strings.ToLower(host), "_", "-")
	if want != "" && host != strings.ReplaceAll(strings.ToLower(want), "_", "-") {
		return false
	}
	return host == HostCodex || host == HostTraeX || host == "trae-ide" || host == HostAntigravity
}

var supportedHookEvents = []string{
	"SessionStart", "UserPromptSubmit", "PreInvocation", "PostToolUse",
	"PostToolUseFailure", "Stop", "SubagentStop", "PreCompact", "SessionEnd",
}

func validHookEvent(event, want string) bool {
	if want != "" && event != DisplayHookEventName(want) {
		return false
	}
	return slices.Contains(supportedHookEvents, event)
}

func nativeHookInvocation(words []string, ctx HookCommandContext) bool {
	return len(words) >= 4 && filepath.IsAbs(words[0]) && words[1] == "hook" &&
		hookHostMatches(words[2], ctx.HostKind) &&
		(words[3] != "PreInvocation" || hookHostMatches(words[2], HostAntigravity)) &&
		(words[3] != "SubagentStop" || hookHostMatches(words[2], HostCodex)) &&
		validHookEvent(words[3], ctx.Event) &&
		(strings.EqualFold(filepath.Base(words[0]), "memlane") || sameConfiguredHookBinary(words[0], ctx.BinaryPath))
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
	_, canon := ResolveExistingAncestorSymlinks(path)
	return canon, canon != ""
}

// IsCurrentHookEntry identifies a literal dynamic command the installer can edit.
func IsCurrentHookEntry(entry map[string]any, ctx HookCommandContext) bool {
	command, _ := entry["command"].(string)
	words := literalHookWords(command)
	return entry["type"] == "command" && nativeHookInvocation(words, ctx) && hookDynamicArgs(words[4:])
}

// isTrustHookCommand identifies commands eligible for host trust reporting.
func isTrustHookCommand(command string, ctx HookCommandContext) bool {
	words := literalHookWords(command)
	return nativeHookInvocation(words, ctx) && (hookDynamicArgs(words[4:]) || hookConnectionArgs(words[4:]))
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
		return HookBindingInspection{Managed: nativeHookInvocation(words, ctx)}
	}
	if !nativeHookInvocation(words, ctx) {
		return HookBindingInspection{}
	}
	return inspectHookBindingFlags(words[0], words[4:])
}

func inspectHookBindingFlags(binaryPath string, words []string) HookBindingInspection {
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
			if _, err := strconv.ParseBool(value); assigned && err != nil {
				return result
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
		case name == hookGatewayFlag && gateway == "" && ValidLoopbackHTTPURL(value):
			gateway = value
		case name == hookKeyFlag && key == "" && filepath.IsAbs(value):
			key = value
		case name == hookProfileFlag && profileDir == "" && filepath.IsAbs(value):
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
	} else if gateway == "" && key == "" {
		result.Dynamic = true
	}
	return result
}
