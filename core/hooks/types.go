package hooks

import (
	"cmp"
	"errors"
	"io"
	"net/http"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/zwhu/memlane/kit/agents"
)

const (
	HostTraeIDE     = "trae-ide"
	HostTraeX       = agents.HostTraeX
	HostCodex       = agents.HostCodex
	HostAntigravity = agents.HostAntigravity
	HostPi          = agents.HostPi

	SessionStart       = "SessionStart"
	UserPromptSubmit   = "UserPromptSubmit"
	PreInvocation      = "PreInvocation"
	PostToolUse        = "PostToolUse"
	PostToolUseFailure = "PostToolUseFailure"
	Stop               = "Stop"
	SubagentStop       = "SubagentStop"
	PreCompact         = "PreCompact"
	SessionEnd         = "SessionEnd"
)

type hostSpec struct {
	label, hooksFile, mcpFile             string
	events                                []string
	statusMessages                        bool
	groupedHooks, versioned, receiptStale bool
	discoveryKind                         string
}

var hostSpecs = map[string]hostSpec{
	HostTraeIDE:     {label: "TRAE CN", discoveryKind: agents.HostTraeIDE, hooksFile: "hooks.json", events: ideEvents, versioned: true, receiptStale: true},
	HostTraeX:       {label: "TRAE CLI", hooksFile: "cli/hooks.json", mcpFile: "traecli.toml", events: groupedEvents, statusMessages: true, receiptStale: true},
	HostCodex:       {label: "Codex", hooksFile: "hooks.json", mcpFile: "config.toml", events: codexEvents, statusMessages: true, receiptStale: true},
	HostAntigravity: {label: "Gemini App", hooksFile: "hooks.json", mcpFile: "mcp_config.json", events: antigravityEvents, groupedHooks: true},
	HostPi:          {label: "pi"},
}

func IsCaptureManagedHost(kind string) bool {
	return CanonicalHost(kind) != ""
}

func HostReceiptCanStale(kind string) bool {
	return hostSpecs[CanonicalHost(kind)].receiptStale
}

func ManagedHooksPath(kind, profileDir string) string {
	spec := hostSpecs[CanonicalHost(kind)]
	if spec.hooksFile == "" {
		return ""
	}
	return filepath.Join(profileDir, spec.hooksFile)
}

func CanonicalHost(host string) string {
	host = strings.ReplaceAll(strings.ToLower(strings.TrimSpace(host)), "_", "-")
	if host == "trae-cli" {
		return HostTraeX
	}
	if hostSpecs[host].label != "" {
		return host
	}
	return ""
}

func filterHost(raw string) (string, string) {
	host := CanonicalHost(raw)
	return host, cmp.Or(hostSpecs[host].label, "Agent")
}

type Config struct {
	GatewayURL, KeyFile string
	KeyToken            string
	Timeout             time.Duration
	HTTPClient          *http.Client
	MaxInputBytes       int64
	Verbose             bool
	ErrOut              io.Writer
}

var (
	ErrInvalidGateway = errors.New("invalid loopback gateway")
	ErrInvalidKey     = errors.New("invalid private key file")
	ErrInput          = errors.New("invalid hook input")
	ErrEvent          = errors.New("unsupported hook host or event")
	ErrTransport      = errors.New("gateway request failed")
	ErrResponse       = errors.New("invalid gateway response")
)

type HTTPError int

func (e HTTPError) Error() string { return "gateway returned HTTP " + strconv.Itoa(int(e)) }

func ValidateGatewayURL(raw string) error {
	if !agents.ValidLoopbackHTTPURL(raw) {
		return ErrInvalidGateway
	}
	return nil
}

func ReadPrivateKey(path string) (string, error) {
	key, _, ok := agents.ReadVerifiedKeyFile(path, false)
	if !ok {
		return "", ErrInvalidKey
	}
	return key, nil
}

func readBounded(reader io.Reader, limit int64, failure error) ([]byte, error) {
	raw, err := io.ReadAll(io.LimitReader(reader, limit+1))
	if err != nil || int64(len(raw)) > limit {
		return nil, failure
	}
	return raw, nil
}

func ReadPrivateKeyFile(path string) (string, error) {
	data, _, err := agents.SafeReadPrivateFile(path, hookKeyFileLimit)
	if err != nil {
		return "", ErrInvalidKey
	}
	return parsePrivateToken(data)
}

func parsePrivateToken(data []byte) (string, error) {
	key, ok := agents.ParsePrintableToken(data)
	if !ok {
		return "", ErrInvalidKey
	}
	return key, nil
}
