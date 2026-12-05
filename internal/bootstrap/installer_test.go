package bootstrap

import (
	"archive/zip"
	"bytes"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestDiagnosticsWithoutRuntimeAndRedaction(t *testing.T) {
	t.Parallel()
	code := 1
	r, prompt, err := Diagnostics(DiagnosticInput{Operation: "op", Stage: "native-engine", ExitCode: &code, Error: "bundled resource verification failed", InstallerLog: "Authorization: Bearer private-token\nAPI_KEY=top-secret\nhttps://user:pw@example.com/file?custom=unknown-secret#fragment\n/Users/private-user/cache\nsk-testsecret123456\neyJtest.abc.def"})
	requireTest(t, err == nil && json.Valid([]byte(r)), r, err)
	for _, secret := range []string{"private-token", "top-secret", "user:pw", "unknown-secret", "private-user", "sk-testsecret", "eyJtest"} {
		requireTestf(t, !strings.Contains(r, secret) && !strings.Contains(prompt, secret), "leaked %s", secret)
	}
	requireTest(t, strings.Contains(prompt, "复查环境和服务") && strings.Contains(r, "bundled resource verification failed"), prompt)
}

func TestRedactInstallerTextCoversProxyURLsAndSocksSchemes(t *testing.T) {
	t.Parallel()
	input := strings.Join([]string{
		"HTTP_PROXY=http://alice:topsecret@corp-proxy.internal:8080",
		"HTTPS_PROXY=https://bob:pw123@10.20.30.40:8443",
		"ALL_PROXY=socks5h://carol:s3cr3t@10.0.0.5:1080",
		"failed via proxy http://192.168.55.9:7890",
		"Get https://github.com/astral-sh/uv/releases/download/0.12.3/uv.tar.gz: proxyconnect tcp: dial tcp 172.16.8.4:3128: i/o timeout",
		"dial socks5://dave:pw456@198.51.100.7:1081 refused",
		"socks5h://127.0.0.1:7891 handshake failed",
		"bare cred url http://eve:secretpass@private-host.corp:9090/internal",
	}, "\n")

	out := RedactInstallerText(input)
	for _, leaked := range []string{
		"alice", "topsecret", "corp-proxy.internal", "8080",
		"bob", "pw123", "10.20.30.40", "8443",
		"carol", "s3cr3t", "10.0.0.5", "1080",
		"192.168.55.9", "7890",
		"172.16.8.4", "3128",
		"dave", "pw456", "198.51.100.7", "1081",
		"127.0.0.1:7891",
		"eve", "secretpass", "private-host.corp", "9090",
	} {
		requireTestf(t, !strings.Contains(out, leaked), "proxy or credential token %q leaked in redacted output:\n%s", leaked, out)
	}
	if !strings.Contains(out, "https://github.com/astral-sh/uv/releases/download/0.12.3/uv.tar.gz") {
		t.Fatalf("public download URL should remain readable:\n%s", out)
	}
	if !strings.Contains(out, "socks5://[代理已脱敏]") || !strings.Contains(out, "socks5h://[代理已脱敏]") {
		t.Fatalf("expected socks proxy placeholders in redacted output:\n%s", out)
	}
}

func TestDiagnosticExportWorksWithoutRuntimeAndContainsOnlyRedactedContext(t *testing.T) {
	code := 7
	input := DiagnosticInput{Operation: "original-operation", Stage: "runtime", ExitCode: &code, Error: "network failed", InstallerLog: "API_KEY=private-value\nhttps://user:pw@example.test/install?secret=query-value", Plan: &Plan{Items: []Item{{Requirement: Requirement{ID: "runtime", Version: "fixed"}, Observation: Observation{Status: Missing}}}}}
	file := filepath.Join(t.TempDir(), "diagnostic.zip")
	requireNoError(t, ExportDiagnostic(file, input))
	info, err := os.Stat(file)
	requireTest(t, err == nil && info.Mode().Perm() == 0600, info, err)
	b := readTestFile(t, file)
	bundle, err := zip.NewReader(bytes.NewReader(b), int64(len(b)))
	requireNoError(t, err)
	requireTest(t, len(bundle.File) == 3, "incomplete diagnostic bundle")
	for _, entry := range bundle.File {
		stream, err := entry.Open()
		requireNoError(t, err)
		body, err := io.ReadAll(stream)
		stream.Close()
		requireNoError(t, err)
		for _, secret := range []string{"private-value", "user:pw", "query-value"} {
			requireTest(t, !strings.Contains(string(body), secret), "secret in export", entry.Name)
		}
		if entry.Name == "diagnostic.json" {
			var report DiagnosticInput
			requireNoError(t, json.Unmarshal(body, &report))
			requireTest(t, report.ExitCode != nil && *report.ExitCode == 7 && report.Operation == input.Operation && report.Plan != nil, "original context lost", report)
		}
	}
}
