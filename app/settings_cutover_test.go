package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/zwhu/memlane"
)

func TestBeta3SetupOnlyGraphTabDoesNotRequestGraph(t *testing.T) {
	token := p1TestTokenFile(t)
	a := New(Config{GenerationSetupOnly: true, GenerationMode: "unconfigured", ProjectControl: &ProjectControlConfig{URL: coldStartTestURL, ManagementTokenFile: token},
		Projects: []Project{{ID: "demo", Dataset: "demo"}}}, nil)
	a.page, a.kind, a.project = "知识", "知识", 0
	var requests atomic.Int32
	a.Client.HTTP = &http.Client{Transport: queueTestTransport(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		t.Errorf("unexpected graph request %s %s", r.Method, r.URL.Path)
		w.WriteHeader(http.StatusServiceUnavailable)
	})}
	a.Update = func(func()) {}
	a.graphController.AttachHost = func(*GraphHost) error {
		t.Error("graph surface was attached in setup-only mode")
		return nil
	}
	a.graphController.Error, a.graphController.Loading = "HTTP 503", true
	a.loadGraph()
	if a.graphController.Loading || a.graphController.Error != "" || a.graphController.AttachRequested {
		t.Fatal("setup-only graph did not clear a pending load and stale error")
	}
	tt := ui.NewTester(func(c *ui.Context) {
		ui.Column(c).Fill().Children(func() {
			a.projectTabs(c)
			if a.page == "图谱" {
				a.graphView(c)
			}
		})
	}, 1200, 820)
	clickProjectUI(t, tt, "图谱")
	if a.page != "图谱" || a.graphController.Loading || a.graphController.AttachRequested || requests.Load() != 0 ||
		!tt.HasText("配置记忆提炼后可查看图谱") || tt.HasText("HTTP 503") {
		t.Fatalf("unexpected setup-only graph: %v", tt.Texts())
	}
	a.Update = nil
	clickProjectUI(t, tt, "前往配置")
	if a.page != "设置" || a.access.SettingsSection != "记忆提炼" {
		t.Fatal("graph CTA did not navigate to generation settings")
	}
}

func TestBeta3OwnerSwitchHostReverifiesReloadedGraphAssets(t *testing.T) {
	config := Config{ServiceURL: coldStartTestURL,
		Projects:  []Project{{ID: "project", CodeDataset: "code-dataset"}},
		TokenFile: p1TestTokenFile(t)}
	assetsDir := t.TempDir()
	entries, err := fs.ReadDir(memlane.RuntimeAssets, "web/official-graph/dist")
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		name := entry.Name()
		data, err := fs.ReadFile(memlane.RuntimeAssets, "web/official-graph/dist/"+name)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(assetsDir, name), data, 0600); err != nil {
			t.Fatal(err)
		}
	}
	config.GraphAssets = assetsDir
	config.ProjectControl = readingControlConfig(t, "http://127.0.0.1:61255")
	for _, scenario := range []string{"asset_error", "attach_error_same_dir", "attached_host_changed_dir"} {
		t.Run(scenario, func(t *testing.T) {
			previous := config
			if scenario != "attach_error_same_dir" {
				previous.GraphAssets = filepath.Join(t.TempDir(), "old-assets")
			}
			a := New(previous, nil)
			var oldHost *GraphHost
			a.graphController.Assets = map[string][]byte{"old": []byte("old")}
			a.graphController.AssetsChecked = true
			switch scenario {
			case "asset_error":
				a.graphController.AssetsErr = errors.New("old asset error")
				a.graphController.Error = a.graphController.AssetsErr.Error()
			case "attach_error_same_dir":
				a.graphController.AttachErr = errors.New("old attach error")
				a.graphController.Error = a.graphController.AttachErr.Error()
				a.graphController.AttachRequested = true
			case "attached_host_changed_dir":
				a.syncReadingIdentity()
				oldHost = &GraphHost{}
				a.graphController.Host = oldHost
				a.graphController.Error = "old host render error"
				a.graphController.Selection = "old node"
				a.page, a.project, a.graphController.Mode = "图谱", 0, "代码结构"
			}
			attachRequested := scenario != "asset_error"
			updates := make(chan func(), 16)
			a.Update = func(fn func()) { updates <- fn }
			a.Client.HTTP = &http.Client{Transport: queueTestTransport(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/api/graph" && r.URL.Query().Get("dataset_id") == "code-dataset" {
					w.Write([]byte(`{"ok":true,"dataset_id":"code-dataset","nodes":[{"id":"reloaded"}],"edges":[]}`))
					return
				}
				w.Write([]byte("{}"))
			})}
			a.graphController.AttachHost = func(host *GraphHost) error {
				if !attachRequested {
					t.Error("graph attached before it was requested")
				}
				t.Cleanup(host.Close)
				return nil
			}
			host := a.settingsHost()
			host.ConfigChanged(config)
			host.RuntimeConfigLoaded(config)
			host.ReloadGraphAssets(config.GraphAssets)
			if a.graphController.AssetsDir != assetsDir || a.graphController.AssetsChecked ||
				a.graphController.Assets != nil || a.graphController.AssetsErr != nil || a.graphController.AttachErr != nil ||
				a.graphController.Error != "" || a.graphController.Selection != "" || a.graphController.AssetsCheck == nil || a.graphController.Host != nil ||
				(oldHost != nil && (!oldHost.IsClosed() || !a.graphController.Loading)) {
				t.Fatalf("restart did not reset graph host and schedule verification for %q: %q", assetsDir, a.graphController.Error)
			}
			drainReading(t, updates, func() bool {
				return a.graphController.AssetsChecked && !a.graphController.Loading
			})
			if a.graphController.AssetsErr != nil || len(a.graphController.Assets["app.js"]) == 0 || a.graphController.AssetsCheck != nil ||
				(a.graphController.Host != nil) != attachRequested {
				t.Fatalf("reloaded graph assets were not verified and attached as requested: %v", a.graphController.AssetsErr)
			}
			if oldHost != nil && (a.graphController.Host == oldHost || a.graphController.Host.Node("reloaded") == nil || a.graphController.Error != "") {
				t.Fatalf("active graph did not load data on the replacement host: %q", a.graphController.Error)
			}
		})
	}
}

func TestProjectEmptyBackgroundAndDistinctRecordFilter(t *testing.T) {
	a := projectUIFixture()
	a.state().Selected = nil
	tt := ui.NewTester(a.View, 1200, 820)
	if tt.HasText("项目内容") || tt.HasText("选择一项内容开始阅读") || tt.HasText("返回总览") {
		t.Fatal("redundant project labels remain")
	}
	clickProjectUI(t, tt, "原始记录")
	clickProjectUI(t, tt, "会话")
	if a.kind != "会话" {
		t.Fatal("record filter not wired")
	}
	fixtureImage(t, tt, "project-1200x820-empty-background")
}

func TestSettingsServiceDesktopRuntimeSyncWithTray(t *testing.T) {
	a := settingsFixture()
	a.Config.ConfigFile = t.TempDir() + "/runtime.json"
	a.initDesktopPreferences()
	a.SetOpenAtLoginFn = func(enable bool) error { return fmt.Errorf("non-.app binary") }
	a.access.SettingsSection = "通用"
	a.navigate("设置", 0)

	mainTT := ui.NewTester(a.View, 1200, 820)
	if !mainTT.HasText("桌面端运行方式") || !mainTT.HasText("退出时保持后台运行") || !mainTT.HasText("登录时静默启动") {
		t.Fatalf("missing 桌面端运行方式 section in 设置 › 通用; texts=%v", mainTT.Texts())
	}

	if err := mainTT.Click("退出时保持后台运行开关"); err != nil {
		t.Fatalf("failed to click 退出时保持后台运行开关 in 设置 › 通用: %v", err)
	}
	if a.KeepAliveOnQuit() {
		t.Fatal("expected KeepAliveOnQuit=false after toggling in settings")
	}

	// Verify TrayFlyoutView reflects the updated KeepAliveOnQuit state.
	trayTT := ui.NewTester(a.TrayFlyoutView, 300, 480)
	if !trayTT.HasText("退出并停止服务") {
		t.Fatalf("tray flyout did not sync KeepAliveOnQuit=false from settings; texts=%v", trayTT.Texts())
	}

	// Toggling open-at-login in settings records honest error without faking enabled.
	if err := mainTT.Click("登录时静默启动开关"); err != nil {
		t.Fatalf("failed to click 登录时静默启动开关 in 设置 › 通用: %v", err)
	}
	if a.OpenAtLogin() {
		t.Fatal("OpenAtLogin must stay false when OS hook fails")
	}
	if !mainTT.HasText("non-.app binary") {
		t.Fatalf("expected inline LoginError in settings, got %v", mainTT.Texts())
	}
}

func TestSettingsProjectPermissionsCardsAndNavigation(t *testing.T) {
	for _, wh := range [][2]int{{1200, 820}, {1440, 900}} {
		t.Run(fmt.Sprint(wh), func(t *testing.T) {
			a := settingsFixture()
			original := a.state()
			tt := ui.NewTester(a.View, wh[0], wh[1])
			if tt.HasText("项目设置") {
				t.Fatal("duplicate titlebar 项目设置 button should be removed in favor of 管理 tab")
			}
			clickProjectUI(t, tt, "管理")
			if a.kind != "管理" || a.access.OpenProject != "p" {
				t.Fatal("project identity lost")
			}
			for _, label := range []string{"Agent 访问权限", "只读"} {
				if !tt.HasText(label) {
					t.Fatal("missing", label)
				}
			}
			if tt.HasText("会话 1") || tt.HasText("默认自动采集") {
				t.Fatal("unrelated settings mixed into current project")
			}
			fixtureImage(t, tt, fmt.Sprintf("settings-%dx%d-project", wh[0], wh[1]))
			for _, label := range []string{"保存后续会话记录", "自动整理记忆", "自动处理", "已生效", "继承全局默认", "继承默认", "保存此 Agent 的设置", "撤销未保存修改", "仅影响此 Agent"} {
				if tt.HasText(label) {
					t.Fatal("removed settings text remains", label)
				}
			}
			if tt.HasText("待发材料") || tt.HasText("Agent 权限") {
				t.Fatal("removed tab remains")
			}
			clickProjectUI(t, tt, "记忆")
			if a.state() != original || a.page != "知识" || a.kind != "知识" {
				t.Fatal("return lost reading pane")
			}
			clickProjectUI(t, tt, "管理")
			clickProjectUI(t, tt, "设置")
			if a.settingsOrigin != nil || a.access.OpenProject != "" || !tt.HasText("Agent 连接") || !tt.HasText("通用") {
				t.Fatal("sidebar settings still project scoped or missing redesigned tabs")
			}
			fixtureImage(t, tt, fmt.Sprintf("settings-%dx%d-global", wh[0], wh[1]))
			for _, text := range tt.Texts() {
				if text == "默认规则" || text == "高级" || text == "后台运行" || text == "配置生效" || text == "Agent 与模型" {
					t.Fatal("removed global policy tab remains")
				}
			}
			a.access.SettingsSection = "高级"
			tt.Frame()
			if a.access.SettingsSection != "记忆提炼" || !tt.HasText("提炼策略") {
				t.Fatal("retired tab left the settings page blank after reload")
			}
			clickProjectUI(t, tt, "通用")
			if !tt.HasText("记忆语言") || !tt.HasText("桌面端运行方式") || !tt.HasText("版本与更新") || tt.HasText("高级") {
				t.Fatal("general settings tab lost its content")
			}

		})
	}
}

func TestProjectHeaderSettingsTargetsCurrentProjectAndReturnsToReading(t *testing.T) {
	a := settingsFixture()
	a.navigate("知识", 1)
	original := a.state()
	tt := ui.NewTester(a.View, 1200, 820)
	clickProjectUI(t, tt, "管理")
	if a.access.OpenProject != "same" || a.project != 1 || a.kind != "管理" {
		t.Fatal("management tab lost current project")
	}
	clickProjectUI(t, tt, "记忆")
	if a.project != 1 || a.state() != original || a.kind != "知识" {
		t.Fatal("management tab lost project reading state")
	}
}

func TestDesktopPreferencesDefaultAndAtomicPersistence(t *testing.T) {
	dir := t.TempDir()
	cfg := Config{ConfigFile: filepath.Join(dir, "runtime.json")}

	a := New(cfg, nil)
	if !a.KeepAliveOnQuit() {
		t.Fatal("KeepAliveOnQuit should default to true")
	}

	a.SetKeepAliveOnQuit(false)
	if a.KeepAliveOnQuit() {
		t.Fatal("KeepAliveOnQuit should be false after SetKeepAliveOnQuit(false)")
	}

	prefPath := filepath.Join(dir, "desktop-preferences.json")
	info, err := os.Stat(prefPath)
	if err != nil {
		t.Fatalf("expected %s to exist: %v", prefPath, err)
	}
	if perm := info.Mode().Perm(); perm != 0600 {
		t.Fatalf("expected 0600 permissions, got %o", perm)
	}

	// Reload into a fresh App instance eagerly via New().
	reloaded := New(cfg, nil)
	if reloaded.KeepAliveOnQuit() {
		t.Fatal("reloaded App should preserve KeepAliveOnQuit=false")
	}
}

func TestDesktopPreferencesRejectsSymlinkReadAndWrite(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "outside.json")
	if err := os.WriteFile(target, []byte(`{"version":1,"keep_alive_on_quit":false}`), 0600); err != nil {
		t.Fatal(err)
	}
	linkPath := filepath.Join(dir, "desktop-preferences.json")
	if err := os.Symlink(target, linkPath); err != nil {
		t.Skipf("symlink unavailable: %v", err)
	}

	cfg := Config{ConfigFile: filepath.Join(dir, "runtime.json")}
	a := New(cfg, nil)
	if !a.KeepAliveOnQuit() {
		t.Fatal("symlink desktop-preferences.json must be ignored and fall back to default true")
	}

	a.SetKeepAliveOnQuit(true)
	got, err := os.ReadFile(target)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(got), `"keep_alive_on_quit":false`) {
		t.Fatalf("symlink target should not have been overwritten, got: %s", string(got))
	}
}

func TestDesktopPreferencesToggleOpenAtLoginRollbackOnError(t *testing.T) {
	a := New(Config{}, nil)
	osEnabled := false
	a.ReadOpenAtLoginFn = func() bool { return osEnabled }
	a.SetOpenAtLoginFn = func(enable bool) error {
		return errors.New("SMAppService requires an .app bundle")
	}

	if a.OpenAtLogin() {
		t.Fatal("expected initial OpenAtLogin=false")
	}
	a.ToggleOpenAtLogin(true)
	if a.OpenAtLogin() {
		t.Fatal("OpenAtLogin must NOT fake enabled state when SetOpenAtLoginFn returns an error")
	}
	if a.desktopPrefs.LoginError == "" || !strings.Contains(a.desktopPrefs.LoginError, "SMAppService") {
		t.Fatalf("expected honest LoginError message, got %q", a.desktopPrefs.LoginError)
	}

	// Succeeding clears LoginError and updates state.
	a.SetOpenAtLoginFn = func(enable bool) error {
		osEnabled = enable
		return nil
	}
	a.ToggleOpenAtLogin(true)
	if !a.OpenAtLogin() {
		t.Fatal("expected OpenAtLogin=true after successful enable")
	}
	if a.desktopPrefs.LoginError != "" {
		t.Fatalf("expected LoginError cleared on success, got %q", a.desktopPrefs.LoginError)
	}
}

func TestForceQuitConfirmDialogRejectsEnterAndConfirmsOnClick(t *testing.T) {
	a := settingsFixture()
	var quitCalled bool
	var quitStop bool
	a.QuitAppFn = func(stopServices bool) {
		quitCalled = true
		quitStop = stopServices
	}
	a.openForceQuitConfirm()

	tt := ui.NewTester(a.View, 1200, 820)
	if !tt.HasText("彻底停止并退出 Memlane？") {
		t.Fatal("expected force-quit danger dialog to be visible")
	}
	// Danger dialog must NOT confirm on Enter.
	tt.Key(0, ui.KeyEnter)
	if quitCalled {
		t.Fatal("danger force-quit dialog must not trigger on Enter")
	}
	a.desktopPrefs.ForceQuitOpen = true
	tt.Frame()

	// Clicking the explicit danger confirm button stops services and quits.
	if err := tt.Click("彻底停止并退出"); err != nil {
		t.Fatalf("failed to click danger confirm button: %v", err)
	}
	if !quitCalled || !quitStop {
		t.Fatalf("expected QuitApp(true) on explicit confirm click, got called=%v stop=%v", quitCalled, quitStop)
	}
}

type queueTestTransport http.HandlerFunc

func (handler queueTestTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.Body != nil {
		defer r.Body.Close()
	}
	w := httptest.NewRecorder()
	handler(w, r)
	return w.Result(), nil
}

func TestReviewFixQueueReadingAuthorizationIsolation(t *testing.T) {
	var denySummary atomic.Bool
	transport := queueTestTransport(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/capabilities":
			_ = json.NewEncoder(w).Encode(ControlCapabilities{
				APIVersions: []string{"v1"}, ReadingContract: readingContract,
				Features: []string{v2FeatureReadingState, v2FeatureMessageSummary},
			})
		case "/v1/projects/p1/message-summary":
			if denySummary.Load() {
				http.Error(w, `{"error":"project_unconfirmed"}`, http.StatusForbidden)
				return
			}
			_ = json.NewEncoder(w).Encode(v2MessageSummaryResponse{
				ProjectID: "p1", DatasetID: "ds-1", UnreadCount: 3, UnreadStateRev: 1,
			})
		default:
			http.NotFound(w, r)
		}
	})

	const endpoint = "http://127.0.0.1:16129"
	a, updates := p1TestApp(t, endpoint, endpoint, p1TempToken(t))
	a.Client.HTTP = &http.Client{Transport: transport}
	a.access.Directory.Projects = append(a.access.Directory.Projects, AccessProject{
		ID: "stale", Dataset: "ds-stale", Status: "verified",
	})
	p := a.access.Directory.Projects[0]
	q := a.projectQueueStateFor(p)
	a.loadProjectQueue(q, p)
	drainReading(t, updates, func() bool { return !q.Loading })
	if q.DocumentError != "" || !q.ServerUnreadKnown || q.ServerUnreadCount != 3 {
		t.Fatalf("unrelated project blocked queue: err=%q known=%t count=%d",
			q.DocumentError, q.ServerUnreadKnown, q.ServerUnreadCount)
	}

	denySummary.Store(true)
	q.Activity = []overviewEvent{{Title: "cached activity"}}
	q.Documents = []Item{{ID: "cached document"}}
	q.UnreadPreview = []Item{{ID: "cached unread"}}
	a.loadProjectQueue(q, p)
	a.InvalidateReading("ds-stale")
	drainReading(t, updates, func() bool { return !q.Loading })
	if len(q.Activity) != 0 || len(q.Documents) != 0 || len(q.UnreadPreview) != 0 ||
		q.ServerUnreadKnown || q.ServerUnreadCount != 0 || q.DocumentError == "" {
		t.Fatalf("403 after unrelated invalidation left stale queue state: %+v", q)
	}
}

func TestCompareSemverHandlesBetaPrereleasesAndMultiDigitParts(t *testing.T) {
	cases := []struct {
		a, b string
		want int
	}{
		{"v0.1.0-beta.3", "v0.1.0-beta.2", 1},
		{"v0.1.0-beta.2", "0.1.0-beta.1", 1},
		{"v0.1.0-beta.10", "v0.1.0-beta.2", 1},
		{"0.1.0", "0.1.0-beta.9", 1},
		{"0.1.0-beta.2", "0.1.0", -1},
		{"v0.1.0-beta.2", "0.1.0-beta.2", 0},
		{"v0.2.0-beta.1", "v0.1.9", 1},
	}
	for _, tc := range cases {
		if got := compareSemver(tc.a, tc.b); got != tc.want {
			t.Fatalf("compareSemver(%q, %q) = %d, want %d", tc.a, tc.b, got, tc.want)
		}
	}
}

func TestFetchLatestReleaseFiltersDraftsAndUnsafeURLs(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode([]githubReleaseRecord{
			{
				TagName:    "v0.9.0",
				Name:       "Draft higher version",
				HTMLURL:    "https://github.com/zwhu/memlane/releases/tag/v0.9.0",
				Draft:      true,
				Prerelease: false,
			},
			{
				TagName:    "v0.5.0",
				Name:       "Spoofed external URL",
				HTMLURL:    "https://evil.example.com/memlane/releases/tag/v0.5.0",
				Draft:      false,
				Prerelease: false,
			},
			{
				TagName:    "v0.1.0-beta.3",
				Name:       "Beta 3",
				HTMLURL:    "https://github.com/zwhu/memlane/releases/tag/v0.1.0-beta.3",
				Draft:      false,
				Prerelease: true,
			},
			{
				TagName:    "v0.1.0-beta.2",
				Name:       "Beta 2",
				HTMLURL:    "https://github.com/zwhu/memlane/releases/tag/v0.1.0-beta.2",
				Draft:      false,
				Prerelease: true,
			},
		})
	}))
	defer srv.Close()

	latest, relURL, _, hasUpdate, err := fetchLatestRelease(context.Background(), srv.Client(), srv.URL, AppVersion)
	if err != nil {
		t.Fatalf("fetchLatestRelease failed: %v", err)
	}
	if !hasUpdate || latest != "v0.1.0-beta.3" || relURL != "https://github.com/zwhu/memlane/releases/tag/v0.1.0-beta.3" {
		t.Fatalf("unexpected release result: latest=%q url=%q hasUpdate=%v", latest, relURL, hasUpdate)
	}

	errSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "upstream down", http.StatusInternalServerError)
	}))
	defer errSrv.Close()
	if _, _, _, _, err := fetchLatestRelease(context.Background(), errSrv.Client(), errSrv.URL, AppVersion); err == nil {
		t.Fatal("expected error for HTTP 500 response")
	}
}

func TestVersionUpdateSettingsUIAndOpenDownloadPage(t *testing.T) {
	a := New(Config{}, nil)
	var openedURL string
	a.OpenExternalURL = func(raw string) error {
		openedURL = raw
		return nil
	}
	a.updateCheck = updateCheckState{
		Checked:       true,
		HasUpdate:     true,
		LatestVersion: "v0.1.0-beta.3",
		ReleaseURL:    "https://github.com/zwhu/memlane/releases/tag/v0.1.0-beta.3",
		CheckedAt:     time.Now(),
	}

	tt := ui.NewTester(func(c *ui.Context) {
		ui.Themed(c, homeTheme).Fill().Children(func() {
			ui.Scroll(c).Fill().Children(func() {
				a.versionUpdateSettings(c)
			})
		})
	}, 1200, 820)

	if !tt.HasText("版本与更新") || !tt.HasText("v0.1.0-beta.2") || !tt.HasText("发现新版本") || !tt.HasText("前往下载页面") {
		t.Fatalf("missing version update settings UI text: %v", tt.Texts())
	}

	clickProjectUI(t, tt, "前往下载页面")
	if openedURL != "https://github.com/zwhu/memlane/releases/tag/v0.1.0-beta.3" {
		t.Fatalf("expected validated GitHub release URL opened, got %q", openedURL)
	}

	// Spoofed ReleaseURL falls back safely to releasesIndexURL.
	openedURL = ""
	a.updateCheck.ReleaseURL = "https://phishing.example.invalid/download"
	a.OpenUpdateDownloadPage()
	if openedURL != releasesIndexURL {
		t.Fatalf("expected unsafe URL fallback to %q, got %q", releasesIndexURL, openedURL)
	}
}

func TestParseInlineMarkdownSupportsCodeBoldItalicStrikeAndLinks(t *testing.T) {
	applyAppearance(true)
	src := previewMarkdownSource("## `engine/foo.py` 修复 **重要** *提示* ~~旧方案~~ [文档](https://example.com) 与 __init__")
	if src != "`engine/foo.py` 修复 **重要** *提示* ~~旧方案~~ [文档](https://example.com) 与 __init__" {
		t.Fatalf("unexpected normalized preview: %q", src)
	}
	spans := parseInlineMarkdown(src, fsBody, tok.Text1)
	var hasCode, hasBold, hasItalic, hasStrike, hasLink, hasDunder bool
	for _, sp := range spans {
		switch {
		case sp.Text == "engine/foo.py" && sp.Font == "SF Mono" && sp.Background == tok.Fill2 && sp.Radius == 3:
			hasCode = true
		case sp.Text == "重要" && sp.Weight == 600:
			hasBold = true
		case sp.Text == "提示" && sp.Italic:
			hasItalic = true
		case sp.Text == "旧方案" && sp.Strikethrough:
			hasStrike = true
		case sp.Text == "文档" && sp.Color == tok.Accent:
			hasLink = true
		case sp.Text == " 与 __init__":
			hasDunder = true
		}
	}
	if !hasCode || !hasBold || !hasItalic || !hasStrike || !hasLink || !hasDunder {
		t.Fatalf("missing expected inline markdown spans: code=%v bold=%v italic=%v strike=%v link=%v dunder=%v spans=%+v",
			hasCode, hasBold, hasItalic, hasStrike, hasLink, hasDunder, spans)
	}
}

func TestAppearanceTogglePersistsAndUpdatesPaletteLive(t *testing.T) {
	stateFile := filepath.Join(t.TempDir(), "client-state.json")
	a := New(Config{ClientStateFile: stateFile}, nil)
	var applied []string
	a.ApplyAppearanceSource = func(mode string) { applied = append(applied, mode) }

	// Default preference is system.
	if got := a.AppearancePreference(); got != appearanceSystem {
		t.Fatalf("default appearance=%q, want system", got)
	}

	// Render in light mode, click sidebar toggle -> switches to dark immediately.
	tt := ui.NewTester(a.View, 1200, 820)
	clickProjectUI(t, tt, "外观模式")
	if got := a.AppearancePreference(); got != appearanceDark {
		t.Fatalf("after sidebar click appearance=%q, want dark", got)
	}
	if !tok.Dark {
		t.Fatal("expected palette to switch to dark immediately")
	}
	if homeTheme.Inverse != darkPalette.TooltipBg || homeTheme.InverseText != darkPalette.TooltipText {
		t.Fatalf("dark tooltip theme mismatch: inverse=%v text=%v", homeTheme.Inverse, homeTheme.InverseText)
	}

	// Verify persistence on a fresh App instance.
	reloaded := New(Config{ClientStateFile: stateFile}, nil)
	if got := reloaded.AppearancePreference(); got != appearanceDark {
		t.Fatalf("persisted appearance=%q, want dark", got)
	}

	// Settings page Segmented switches back to light and system.
	a.page = "设置"
	a.access.SettingsSection = "通用"
	tt.Frame()
	if !tt.HasText("外观与语言") || !tt.HasText("跟随系统") || !tt.HasText("浅色") || !tt.HasText("深色") {
		t.Fatal("settings page missing appearance segmented control")
	}
	clickProjectUI(t, tt, "浅色")
	if got := a.AppearancePreference(); got != appearanceLight || tok.Dark {
		t.Fatalf("expected light appearance after settings click, got mode=%q dark=%v", got, tok.Dark)
	}
	if len(applied) < 2 || applied[len(applied)-1] != appearanceLight {
		t.Fatalf("expected ApplyAppearanceSource callback, got %v", applied)
	}
}
