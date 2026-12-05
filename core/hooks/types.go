package hooks

import (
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

func CanonicalHost(host string) string {
	switch host = strings.ReplaceAll(strings.ToLower(strings.TrimSpace(host)), "_", "-"); host {
	case "trae-cli":
		return HostTraeX
	case HostTraeIDE, HostTraeX, HostCodex, HostAntigravity, HostPi:
		return host
	}
	return ""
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
	valid := func(info os.FileInfo) bool {
		return info.Mode() == 0o600 && info.Size() >= 1 && info.Size() <= hookKeyFileLimit
	}
	initial, err := os.Lstat(path)
	if err != nil || !valid(initial) {
		return "", ErrInvalidKey
	}
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return "", ErrInvalidKey
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || !valid(info) || !os.SameFile(initial, info) {
		return "", ErrInvalidKey
	}
	data, err := io.ReadAll(io.LimitReader(f, hookKeyFileLimit+1))
	if err != nil || len(data) > hookKeyFileLimit {
		return "", ErrInvalidKey
	}
	return parsePrivateToken(data)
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
