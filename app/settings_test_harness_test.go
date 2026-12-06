package app

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/zwhu/memlane/app/settings"
)

type ServiceMonitorSnapshot = settings.ServiceMonitorSnapshot

type MonitoredProcess = settings.MonitoredProcess

type DiskMonitorState = settings.DiskMonitorState

type MonitorBusinessSummary = settings.MonitorBusinessSummary

type MonitorRecallQueryStats = settings.MonitorRecallQueryStats

type MonitorHookError = settings.MonitorHookError

func (a *App) loadProjectQueue(q *ProjectQueueState, p AccessProject) {
	a.syncSettingsTransport()
	a.settingsController.LoadProjectQueue(q, p)
}

func (a *App) refreshServiceMonitor() {
	a.health()
}

func settingsFixture() *App {
	a := projectUIFixture()
	a.Config.ProjectControl = &ProjectControlConfig{}
	a.Config.ServiceURL = "http://127.0.0.1:60000"
	a.Config.Model = "当前配置的 Codex 模型"
	a.monitor.CompletionStatus = "端点已连接（登录状态以实际请求为准）"
	access := "read"
	p := AccessProject{ID: "p", Name: "memlane", Aliases: []string{"/synthetic/memlane"}, Dataset: "ds", Status: "verified", DesiredRevision: 4, Overrides: map[string]ProjectOverride{"agent": {Access: &access}}, Applied: map[string]AccessApplied{"agent": {Status: "verified", Revision: 4}}}
	a.applyAccessDirectory(AccessDirectory{CodexConnection: &CodexConnection{Status: "configured_pending_new_session", NewSessions: 2, Home: "/synthetic/codex"}, Revision: 4, Defaults: ProjectPolicy{Access: "maintain", Capture: true, AutoProcess: false}, Agents: []AccessAgent{{ID: "agent", Name: "本机 Codex", Installation: &AgentInstallation{Status: "configured"}}}, Projects: []AccessProject{p, {ID: "same", Name: "另一个项目", Dataset: "other"}}, Bindings: []ProjectBinding{{AgentID: "agent", ProjectID: "p", HostSessionKey: "synthetic-session-0001"}, {AgentID: "agent", ProjectID: "same", HostSessionKey: "do-not-show"}}})
	identity, _ := readingIdentity(Client{Config: a.Client.Config})
	a.access.Queues = map[string]*ProjectQueueState{}
	for _, p := range a.access.Directory.Projects {
		a.access.Queues[identity+"/"+p.ID+"/"+p.Dataset] = &ProjectQueueState{Loaded: true, Next: time.Now().Add(time.Hour)}
	}
	return a
}

func syntheticAccessDirectory() AccessDirectory {
	return AccessDirectory{Revision: 1, Defaults: ProjectPolicy{Access: "maintain", Capture: true, AutoProcess: true}, Agents: []AccessAgent{{ID: "codex", Name: "Codex"}}, Projects: []AccessProject{{ID: "p", Name: "Project", Dataset: "dataset", Aliases: []string{"/synthetic/project"}, Status: "verified", DesiredRevision: 1, Applied: map[string]AccessApplied{"codex": {Status: "verified", Revision: 1}}}}}
}

func projectQueueFixture() (*App, *ProjectQueueState) {
	a := settingsFixture()
	a.page = "设置"
	a.access.OpenProject = "p"
	a.settingsOrigin = &readingLocation{Page: "知识", ProjectID: "p"}
	p := a.access.Directory.Projects[0]
	q := a.projectQueueStateFor(p)
	q.Loaded, q.InboxPending, q.InboxFailed = true, 2, 1
	return a, q
}

func p1TestTokenFile(t *testing.T) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "manager.token")
	if err := os.WriteFile(p, []byte("synthetic-p1-management-token-"+p), 0600); err != nil {
		t.Fatal(err)
	}
	return p
}

func p1TestApp(t *testing.T, serviceURL, controlURL, tokenFile string) (*App, chan func()) {
	t.Helper()
	stateFile := filepath.Join(t.TempDir(), "client-state.json")
	cfg := Config{
		ServiceURL:      serviceURL,
		ClientStateFile: stateFile,
		ProjectControl:  &ProjectControlConfig{URL: controlURL, ManagementTokenFile: tokenFile},
		Projects:        []Project{{ID: "p1", Name: "memlane", Path: "/synthetic/memlane", Dataset: "ds-1"}},
		Common:          []Project{{ID: "common-1", Name: "通用记忆", Dataset: "ds-common"}},
	}
	a := New(cfg, nil)
	a.access.Loaded = true
	a.access.Next = time.Now().Add(time.Hour)
	a.access.Directory = AccessDirectory{
		Projects: []AccessProject{{ID: "p1", Name: "memlane", Dataset: "ds-1", Status: "verified"}},
		Common:   &AccessProject{ID: "common-1", Name: "通用记忆", Dataset: "ds-common", Status: "verified"},
	}
	a.monitor.EngineStatus = "已连接"
	updates := make(chan func(), 256)
	a.Update = func(fn func()) { updates <- fn }
	t.Cleanup(func() { a.cancelAndResetPanes() })
	return a, updates
}

func strPtr(s string) *string { return &s }

func boolPtr(b bool) *bool { return &b }

func intPtr(v int) *int { return &v }

func p1TempToken(t *testing.T) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "token")
	requireNoErr(t, os.WriteFile(p, []byte("synthetic-management-test-token-"+p), 0600))
	return p
}

func writeJSON(w http.ResponseWriter, v any) error { return json.NewEncoder(w).Encode(v) }

func assertHasText(t *testing.T, tt *ui.Tester, texts ...string) {
	t.Helper()
	for _, text := range texts {
		if !tt.HasText(text) {
			t.Fatalf("missing expected text %q", text)
		}
	}
}

func require(t *testing.T, cond bool, args ...any) {
	t.Helper()
	if !cond {
		if len(args) == 0 {
			t.Fatal("assertion failed")
		}
		t.Fatal(args...)
	}
}

func requiref(t *testing.T, cond bool, format string, args ...any) {
	t.Helper()
	if !cond {
		t.Fatalf(format, args...)
	}
}

func requireNoErr(t *testing.T, err error, args ...any) {
	t.Helper()
	if err != nil {
		if len(args) == 0 {
			t.Fatal(err)
		}
		t.Fatal(append(args, err)...)
	}
}

func check(t *testing.T, cond bool, args ...any) {
	t.Helper()
	if !cond {
		t.Error(args...)
	}
}

func checkf(t *testing.T, cond bool, format string, args ...any) {
	t.Helper()
	if !cond {
		t.Errorf(format, args...)
	}
}

func (c ProjectControlClient) request(ctx context.Context, method, path string, input, output any) error {
	return settings.ProjectControlClient(c).RequestWithHeaders(ctx, method, path, nil, input, output, 2*1024*1024)
}

func queryPath(base string, pairs ...string) string {
	q := url.Values{}
	for i := 0; i+1 < len(pairs); i += 2 {
		if pairs[i+1] != "" {
			q.Set(pairs[i], pairs[i+1])
		}
	}
	if enc := q.Encode(); enc != "" {
		return base + "?" + enc
	}
	return base
}
