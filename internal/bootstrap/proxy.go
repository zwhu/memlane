package bootstrap

import (
	"cmp"
	"context"
	"golang.org/x/net/http/httpproxy"
	"net"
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
		switch {
		case !inExceptions:
			kv[strings.TrimSpace(key)] = value
		case value != "":
			exceptions = append(exceptions, value)
		}
	}

	buildURL := func(scheme, key string) string {
		host, port := kv[key+"Proxy"], kv[key+"Port"]
		if kv[key+"Enable"] != "1" || host == "" {
			return ""
		}
		if port != "" && port != "0" {
			host = net.JoinHostPort(strings.Trim(host, "[]"), port)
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

func (c SystemProxyConfig) proxyFunc(noProxy string) func(*url.URL) (*url.URL, error) {
	return (&httpproxy.Config{
		HTTPProxy:  cmp.Or(c.HTTPProxy, c.SOCKSProxy),
		HTTPSProxy: cmp.Or(c.HTTPSProxy, c.HTTPProxy, c.SOCKSProxy),
		NoProxy:    strings.Join(c.Exceptions, ",") + "," + noProxy,
	}).ProxyFunc()
}

// ProxyFunc returns a proxy selector honoring environment variables and macOS system proxy settings.
func ProxyFunc(ctx context.Context) func(*http.Request) (*url.URL, error) {
	sys := ResolveSystemProxy(ctx)
	systemProxy := sys.proxyFunc(httpproxy.FromEnvironment().NoProxy)
	return func(req *http.Request) (*url.URL, error) {
		if req == nil || req.URL == nil {
			return nil, nil
		}
		if u, err := http.ProxyFromEnvironment(req); err != nil || u != nil {
			return u, err
		}
		return systemProxy(req.URL)
	}
}
