package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"
)

type ServiceState string

const (
	StateStarting ServiceState = "starting"
	StateReady    ServiceState = "ready"
	StateStopped  ServiceState = "stopped"
	StateExited   ServiceState = "exited"
)

// SpawnOptions describes a background command and its private output log.
type SpawnOptions struct {
	Command, Dir, LogPath string
	Args, Env             []string
}

// SpawnDetached starts a new session with private log output. The caller owns Cmd.Wait.
func SpawnDetached(opts SpawnOptions) (*exec.Cmd, error) {
	log, err := OpenPrivateLog(opts.LogPath)
	if err != nil {
		return nil, err
	}
	defer log.Close()
	// A system limit may prevent raising the soft limit; the launch can still proceed.
	_, _ = EnsureFileDescriptorLimit(DefaultTargetNoFileLimit)
	cmd := exec.Command(opts.Command, opts.Args...)
	cmd.Dir, cmd.Env = opts.Dir, slices.Clone(opts.Env)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	cmd.Stdout, cmd.Stderr = log, log
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	return cmd, nil
}

func backgroundIfNil(ctx context.Context) context.Context {
	if ctx == nil {
		return context.Background()
	}
	return ctx
}

func positiveOr[T ~int | ~int64](value, fallback T) T {
	if value <= 0 {
		return fallback
	}
	return value
}

// HTTPStatusError reports a non-200 HTTP response from a loopback probe.
type HTTPStatusError struct {
	StatusCode int
}

func (e *HTTPStatusError) Error() string {
	return fmt.Sprintf("loopback endpoint returned HTTP %d", e.StatusCode)
}

func ValidateLoopbackURL(raw string) (string, error) {
	parsed, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return "", err
	}
	port, err := strconv.Atoi(parsed.Port())
	if err != nil || port < 1 || port > 65535 || parsed.Scheme != "http" || parsed.Hostname() != "127.0.0.1" ||
		parsed.User != nil || parsed.RawQuery != "" || parsed.ForceQuery || parsed.Fragment != "" ||
		(parsed.Path != "" && parsed.Path != "/") {
		return "", errors.New("service URL must be an explicit loopback HTTP origin")
	}
	return "http://127.0.0.1:" + parsed.Port(), nil
}

var loopbackProbeTransport = &http.Transport{DisableCompression: true}

// LoopbackGetJSON sends a GET request to a validated 127.0.0.1 HTTP origin + endpoint
// and decodes a bounded (<= 2 MiB) JSON object response without following redirects.
func LoopbackGetJSON(ctx context.Context, origin, endpoint string, headers map[string]string, timeout time.Duration) (map[string]any, error) {
	validOrigin, err := ValidateLoopbackURL(origin)
	if err != nil {
		return nil, err
	}
	path, err := url.Parse(endpoint)
	if err != nil || !strings.HasPrefix(endpoint, "/") || strings.HasPrefix(endpoint, "//") ||
		path.IsAbs() || path.Host != "" || path.RawQuery != "" || path.ForceQuery || path.Fragment != "" {
		return nil, errors.New("loopback request requires an absolute path")
	}
	req, err := http.NewRequestWithContext(backgroundIfNil(ctx), http.MethodGet, validOrigin+endpoint, nil)
	if err != nil {
		return nil, err
	}
	for key, value := range headers {
		req.Header.Set(key, value)
	}
	client := http.Client{Timeout: positiveOr(timeout, time.Second), Transport: loopbackProbeTransport,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, &HTTPStatusError{StatusCode: resp.StatusCode}
	}
	b, err := readBounded(resp.Body, "loopback JSON response")
	if err != nil {
		return nil, err
	}
	var result map[string]any
	if err := json.Unmarshal(b, &result); err != nil {
		return nil, err
	}
	return result, nil
}

func readBounded(r io.Reader, kind string) ([]byte, error) {
	const limit = 2 << 20
	raw, err := io.ReadAll(io.LimitReader(r, limit+1))
	if len(raw) > limit && err == nil {
		err = fmt.Errorf("%s exceeds size limit", kind)
	}
	return raw, err
}

func ProcessGroupExists(pid int) bool {
	if pid <= 1 {
		return false
	}
	err := syscall.Kill(-pid, 0)
	if errors.Is(err, syscall.EPERM) {
		out, err := exec.Command("/bin/ps", "-axo", "pgid=").Output()
		return err != nil || slices.Contains(strings.Fields(string(out)), strconv.Itoa(pid))
	}
	return err == nil
}
