package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestUninstallReportsRetainedHooks(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("CODEX_HOME", dir)
	if err := os.Mkdir(filepath.Join(dir, "store"), 0o700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "hooks.json")
	configPath := filepath.Join(dir, "runtime.json")
	for path, contents := range map[string]string{
		configPath: `{"store_root":"store"}`,
		path: `{"hooks":{"Stop":[{"hooks":[
			{"type":"command","command":"/opt/memlane hook codex Stop --gateway-url http://localhost:18790 --key-file /tmp/key"},
			{"type":"command","command":"/opt/user-lint hook codex Stop --gateway-url http://localhost:18790 --key-file /tmp/key","_memlane_managed":"memlane-hook"}
		]}]}}`,
	} {
		if err := os.WriteFile(path, []byte(contents), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	var stdout, stderr bytes.Buffer
	base := []string{"--host", "codex", "--config", configPath}
	if code := runUninstall(t.Context(), append(base, "--dry-run"), &stdout, &stderr); code != 0 {
		t.Fatalf("dry-run exited %d: %s", code, stderr.String())
	}
	for _, part := range []string{"Retained Hook", path, "codex Stop"} {
		if !strings.Contains(stderr.String(), part) {
			t.Fatalf("missing %q in warning: %s", part, stderr.String())
		}
	}

	stdout.Reset()
	stderr.Reset()
	if code := runUninstall(t.Context(), append(base, "--apply", "--json"), &stdout, &stderr); code != 0 {
		t.Fatalf("uninstall exited %d: %s", code, stderr.String())
	}
	var result struct {
		Hosts []uninstalledHost `json:"hosts"`
	}
	if err := json.Unmarshal(stdout.Bytes(), &result); err != nil || len(result.Hosts) != 1 {
		t.Fatalf("uninstall result %s: %v", stdout.String(), err)
	}
	host := result.Hosts[0]
	if host.Host != "codex" || !host.Applied || len(host.RetainedHooks) != 1 ||
		host.RetainedHooks[0].Path != path || host.RetainedHooks[0].Event != "Stop" {
		t.Fatalf("unexpected uninstall result: %+v", host)
	}
	data, err := os.ReadFile(path)
	if err != nil || strings.Contains(string(data), "/opt/memlane") || !strings.Contains(string(data), "/opt/user-lint") {
		t.Fatalf("unexpected hooks after uninstall: %s, %v", data, err)
	}
}
