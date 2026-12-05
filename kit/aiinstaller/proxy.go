package aiinstaller

import (
	"cmp"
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
	for raw := range strings.SplitSeq(output, "\n") {
		line := strings.TrimSpace(raw)
		if strings.HasPrefix(line, "ExceptionsList") && strings.Contains(line, "{") {
			inExceptions = true
			continue
		}
		if inExceptions && line == "}" {
			inExceptions = false
			continue
		}
		key, value, ok := strings.Cut(line, ":")
		if !ok {
			continue
		}
		value = strings.TrimSpace(value)
		if !inExceptions {
			kv[strings.TrimSpace(key)] = value
		} else if value != "" {
			exceptions = append(exceptions, value)
		}
	}

	buildURL := func(scheme, key string) string {
		host, port := kv[key+"Proxy"], kv[key+"Port"]
		if kv[key+"Enable"] != "1" || host == "" {
			return ""
		}
		if port != "" && port != "0" {
			host += ":" + port
		}
		return scheme + "://" + host
	}
	return SystemProxyConfig{
		HTTPProxy:  buildURL("http", "HTTP"),
		HTTPSProxy: buildURL("http", "HTTPS"),
		SOCKSProxy: buildURL("socks5", "SOCKS"),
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
		suffix := strings.TrimPrefix(p, "*")
		if p == h || (strings.HasPrefix(suffix, ".") && strings.HasSuffix(h, suffix)) {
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
	raw := c.SOCKSProxy
	switch req.URL.Scheme {
	case "https":
		raw = cmp.Or(c.HTTPSProxy, c.HTTPProxy, raw)
	case "http":
		raw = cmp.Or(c.HTTPProxy, raw)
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
