package aiinstaller

import (
	"context"
	"net/http"
	"net/url"
	"os/exec"
	"runtime"
	"strings"
	"time"
)

type SystemProxyConfig struct {
	HTTPProxy  string
	HTTPSProxy string
	SOCKSProxy string
	Exceptions []string
}

func ParseScutilProxy(output string) SystemProxyConfig {
	kv := map[string]string{}
	var exceptions []string
	inExceptions := false
	for _, raw := range strings.Split(output, "\n") {
		line := strings.TrimSpace(raw)
		if line == "" {
			continue
		}
		if strings.HasPrefix(line, "ExceptionsList") && strings.Contains(line, "{") {
			inExceptions = true
			continue
		}
		if inExceptions {
			if line == "}" {
				inExceptions = false
				continue
			}
			if idx := strings.Index(line, ":"); idx >= 0 {
				val := strings.TrimSpace(line[idx+1:])
				if val != "" {
					exceptions = append(exceptions, val)
				}
			}
			continue
		}
		if idx := strings.Index(line, ":"); idx >= 0 {
			k := strings.TrimSpace(line[:idx])
			v := strings.TrimSpace(line[idx+1:])
			kv[k] = v
		}
	}

	buildURL := func(scheme, enableKey, hostKey, portKey string) string {
		if kv[enableKey] != "1" || kv[hostKey] == "" {
			return ""
		}
		host := kv[hostKey]
		port := kv[portKey]
		if port != "" && port != "0" {
			host = host + ":" + port
		}
		return scheme + "://" + host
	}
	return SystemProxyConfig{
		HTTPProxy:  buildURL("http", "HTTPEnable", "HTTPProxy", "HTTPPort"),
		HTTPSProxy: buildURL("http", "HTTPSEnable", "HTTPSProxy", "HTTPSPort"),
		SOCKSProxy: buildURL("socks5", "SOCKSEnable", "SOCKSProxy", "SOCKSPort"),
		Exceptions: exceptions,
	}
}

func ResolveSystemProxy(ctx context.Context) SystemProxyConfig {
	if runtime.GOOS != "darwin" {
		return SystemProxyConfig{}
	}
	probeCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	out, err := exec.CommandContext(probeCtx, "/usr/sbin/scutil", "--proxy").Output()
	if err != nil {
		return SystemProxyConfig{}
	}
	return ParseScutilProxy(string(out))
}

func (c SystemProxyConfig) MatchException(host string) bool {
	h := strings.ToLower(strings.TrimSpace(host))
	if h == "" {
		return false
	}
	for _, pattern := range c.Exceptions {
		p := strings.ToLower(strings.TrimSpace(pattern))
		if p == "" {
			continue
		}
		if p == h {
			return true
		}
		if strings.HasPrefix(p, "*.") && strings.HasSuffix(h, p[1:]) {
			return true
		}
		if strings.HasPrefix(p, ".") && strings.HasSuffix(h, p) {
			return true
		}
	}
	return false
}

func (c SystemProxyConfig) ProxyURLFor(req *http.Request) (*url.URL, error) {
	if req == nil || req.URL == nil {
		return nil, nil
	}
	if c.MatchException(req.URL.Hostname()) {
		return nil, nil
	}
	var raw string
	switch req.URL.Scheme {
	case "https":
		raw = c.HTTPSProxy
		if raw == "" {
			raw = c.HTTPProxy
		}
		if raw == "" {
			raw = c.SOCKSProxy
		}
	case "http":
		raw = c.HTTPProxy
		if raw == "" {
			raw = c.SOCKSProxy
		}
	default:
		raw = c.SOCKSProxy
	}
	if raw == "" {
		return nil, nil
	}
	return url.Parse(raw)
}

// ProxyFunc returns a proxy selector honoring environment variables and macOS system proxy settings.
func ProxyFunc(ctx context.Context) func(*http.Request) (*url.URL, error) {
	sys := ResolveSystemProxy(ctx)
	return func(req *http.Request) (*url.URL, error) {
		if u, err := http.ProxyFromEnvironment(req); err != nil || u != nil {
			return u, err
		}
		return sys.ProxyURLFor(req)
	}
}
