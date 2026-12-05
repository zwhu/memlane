package hooks

import (
	"cmp"
	"errors"
	"io"
	"net/http"
	"os"
	"strconv"
	"strings"
	"syscall"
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
	PreCompact         = "PreCompact"
	SessionEnd         = "SessionEnd"
)

var hostLabels = map[string]string{
	HostTraeIDE:     "TRAE CN",
	HostTraeX:       "TRAE CLI",
	HostCodex:       "Codex",
	HostAntigravity: "Gemini App",
	HostPi:          "pi",
}

func CanonicalHost(host string) string {
	host = strings.ReplaceAll(strings.ToLower(strings.TrimSpace(host)), "_", "-")
	if host == "trae-cli" {
		return HostTraeX
	}
	if hostLabels[host] != "" {
		return host
	}
	return ""
}

func filterHost(raw string) (string, string) {
	host := CanonicalHost(raw)
	return host, cmp.Or(hostLabels[host], "Agent")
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
	f, _, err := openVerifiedRegular(path, func(info os.FileInfo) bool {
		return info.Mode() == 0o600 && info.Size() >= 1 && info.Size() <= hookKeyFileLimit
	})
	if err != nil {
		return "", ErrInvalidKey
	}
	defer f.Close()
	data, err := readBounded(f, hookKeyFileLimit, ErrInvalidKey)
	if err != nil {
		return "", err
	}
	return parsePrivateToken(data)
}

func readBounded(reader io.Reader, limit int64, failure error) ([]byte, error) {
	raw, err := io.ReadAll(io.LimitReader(reader, limit+1))
	if err != nil || int64(len(raw)) > limit {
		return nil, failure
	}
	return raw, nil
}

func openVerifiedRegular(path string, valid func(os.FileInfo) bool) (*os.File, os.FileInfo, error) {
	initial, err := os.Lstat(path)
	if err != nil {
		return nil, nil, err
	}
	if !valid(initial) {
		return nil, nil, ErrInput
	}
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, nil, ErrInput
	}
	info, err := f.Stat()
	if err != nil || !valid(info) || !os.SameFile(initial, info) {
		f.Close()
		return nil, nil, ErrInput
	}
	return f, info, nil
}

func ReadPrivateKeyFile(path string) (string, error) {
	data, _, err := agents.SafeReadPrivateFile(path, hookKeyFileLimit)
	if err != nil {
		return "", ErrInvalidKey
	}
	return parsePrivateToken(data)
}

func parsePrivateToken(data []byte) (string, error) {
	key := strings.TrimSpace(string(data))
	if key == "" || strings.ContainsFunc(key, func(r rune) bool { return r < 0x21 || r > 0x7e }) {
		return "", ErrInvalidKey
	}
	return key, nil
}
