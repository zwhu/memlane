package bootstrap

import (
	"net/http"
	"net/http/httptest"
	"reflect"
	"testing"
)

func TestParseScutilProxyAndMatching(t *testing.T) {
	sample := `<dictionary> {
  ExceptionsList : <array> {
    0 : *.local
    1 : 127.0.0.1
    2 : localhost
  }
  HTTPEnable : 1
  HTTPPort : 7890
  HTTPProxy : 127.0.0.1
  HTTPSEnable : 1
  HTTPSPort : 7890
  HTTPSProxy : 127.0.0.1
  SOCKSEnable : 1
  SOCKSPort : 7891
  SOCKSProxy : 127.0.0.1
}`
	cfg := ParseScutilProxy(sample)
	want := SystemProxyConfig{
		HTTPProxy: "http://127.0.0.1:7890", HTTPSProxy: "http://127.0.0.1:7890",
		SOCKSProxy: "socks5://127.0.0.1:7891", Exceptions: []string{"*.local", "127.0.0.1", "localhost"},
	}
	if !reflect.DeepEqual(cfg, want) {
		t.Fatalf("proxy config = %+v, want %+v", cfg, want)
	}
	proxyFor := cfg.proxyFunc("bypass.test")
	for _, tc := range []struct{ target, proxy string }{
		{"https://example.test/simple/", want.HTTPSProxy},
		{"https://127.0.0.1:8080/health", ""},
		{"https://myhost.local/test", ""},
		{"https://bypass.test/test", ""},
	} {
		u, err := proxyFor(httptest.NewRequest(http.MethodGet, tc.target, nil).URL)
		var proxy string
		if u != nil {
			proxy = u.String()
		}
		if err != nil || proxy != tc.proxy {
			t.Errorf("ProxyURLFor(%s) = %q, %v; want %q", tc.target, proxy, err, tc.proxy)
		}
	}
}
