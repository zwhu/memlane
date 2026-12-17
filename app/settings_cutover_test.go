package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/zwhu/memlane/app/api"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"
)

func TestSettingsServiceDesktopRuntimeSyncWithTray(t *testing.T) {
	a := settingsFixture()
	a.Config.ConfigFile = t.TempDir() + "/runtime.json"
	a.initDesktopPreferences()
	a.SetOpenAtLoginFn = func(enable bool) error { return fmt.Errorf("non-.app binary") }
	a.access.SettingsSection = "通用"
	a.navigate("设置", 0)

	mainTT := ui.NewTester(a.View, 1200, 820)
	requiref(t, !(!mainTT.HasText("桌面端运行方式") || !mainTT.HasText("退出时保持后台运行") || !mainTT.HasText("登录时静默启动")), "missing 桌面端运行方式 section in 设置 › 通用; texts=%v", mainTT.Texts())

	if err := mainTT.Click("退出时保持后台运行开关"); err != nil {
		t.Fatalf("failed to click 退出时保持后台运行开关 in 设置 › 通用: %v", err)
	}
	require(t, !(a.KeepAliveOnQuit()), "expected KeepAliveOnQuit=false after toggling in settings")

	// Verify TrayFlyoutView reflects the updated KeepAliveOnQuit state.
	trayTT := ui.NewTester(a.TrayFlyoutView, 300, 480)
	requiref(t, trayTT.HasText("退出并停止服务"), "tray flyout did not sync KeepAliveOnQuit=false from settings; texts=%v", trayTT.Texts())

	// Toggling open-at-login in settings records honest error without faking enabled.
	if err := mainTT.Click("登录时静默启动开关"); err != nil {
		t.Fatalf("failed to click 登录时静默启动开关 in 设置 › 通用: %v", err)
	}
	require(t, !(a.OpenAtLogin()), "OpenAtLogin must stay false when OS hook fails")
	requiref(t, mainTT.HasText("non-.app binary"), "expected inline LoginError in settings, got %v", mainTT.Texts())
}

func TestSettingsProjectPermissionsCardsAndNavigation(t *testing.T) {
	for _, wh := range [][2]int{{1200, 820}, {1440, 900}} {
		t.Run(fmt.Sprint(wh), func(t *testing.T) {
			a := settingsFixture()
			original := a.state()
			tt := ui.NewTester(a.View, wh[0], wh[1])
			clickProjectUI(t, tt, "管理")
			require(t, !(a.kind != "管理" || a.access.OpenProject != "p"), "project identity lost")
			assertHasText(t, tt, "Agent 访问权限", "只读")
			require(t, !(tt.HasText("会话 1") || tt.HasText("默认自动采集")), "unrelated settings mixed into current project")
			fixtureImage(t, tt, fmt.Sprintf("settings-%dx%d-project", wh[0], wh[1]))
			clickProjectUI(t, tt, "记忆")
			require(t, !(a.state() != original || a.page != "知识" || a.kind != "知识"), "return lost reading pane")
			clickProjectUI(t, tt, "管理")
			clickProjectUI(t, tt, "设置")
			require(t, !(a.settingsOrigin != nil || a.access.OpenProject != "" || !tt.HasText("Agent 连接") || !tt.HasText("通用")), "sidebar settings still project scoped or missing redesigned tabs")
			fixtureImage(t, tt, fmt.Sprintf("settings-%dx%d-global", wh[0], wh[1]))
			a.access.SettingsSection = "高级"
			tt.Frame()
			require(t, !(a.access.SettingsSection != "Agent 连接" || !tt.HasText("管理本机 Agent 接入，支持自动采集与记忆召回")), "retired tab left the settings page blank after reload")
			clickProjectUI(t, tt, "通用")
			require(t, !(!tt.HasText("记忆语言") || !tt.HasText("桌面端运行方式") || !tt.HasText("版本与更新") || tt.HasText("高级")), "general settings tab lost its content")

		})
	}
}

func TestProjectHeaderSettingsTargetsCurrentProjectAndReturnsToReading(t *testing.T) {
	a := settingsFixture()
	a.navigate("知识", 1)
	original := a.state()
	tt := ui.NewTester(a.View, 1200, 820)
	clickProjectUI(t, tt, "管理")
	require(t, !(a.access.OpenProject != "same" || a.project != 1 || a.kind != "管理"), "management tab lost current project")
	clickProjectUI(t, tt, "记忆")
	require(t, !(a.project != 1 || a.state() != original || a.kind != "知识"), "management tab lost project reading state")
}

func TestDesktopPreferencesDefaultAndAtomicPersistence(t *testing.T) {
	dir := t.TempDir()
	cfg := Config{ConfigFile: filepath.Join(dir, "runtime.json")}

	a := New(cfg, nil)
	require(t, a.KeepAliveOnQuit(), "KeepAliveOnQuit should default to true")

	a.SetKeepAliveOnQuit(false)
	require(t, !(a.KeepAliveOnQuit()), "KeepAliveOnQuit should be false after SetKeepAliveOnQuit(false)")

	prefPath := filepath.Join(dir, "desktop-preferences.json")
	info, err := os.Stat(prefPath)
	requiref(t, err == nil, "expected %s to exist: %v", prefPath, err)
	if perm := info.Mode().Perm(); perm != 0600 {
		t.Fatalf("expected 0600 permissions, got %o", perm)
	}

	// Reload into a fresh App instance eagerly via New().
	reloaded := New(cfg, nil)
	require(t, !(reloaded.KeepAliveOnQuit()), "reloaded App should preserve KeepAliveOnQuit=false")
}

func TestDesktopPreferencesRejectsSymlinkReadAndWrite(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "outside.json")
	requireNoErr(t, os.WriteFile(target, []byte(`{"version":1,"keep_alive_on_quit":false}`), 0600))
	linkPath := filepath.Join(dir, "desktop-preferences.json")
	if err := os.Symlink(target, linkPath); err != nil {
		t.Skipf("symlink unavailable: %v", err)
	}

	cfg := Config{ConfigFile: filepath.Join(dir, "runtime.json")}
	a := New(cfg, nil)
	require(t, a.KeepAliveOnQuit(), "symlink desktop-preferences.json must be ignored and fall back to default true")

	a.SetKeepAliveOnQuit(true)
	got, err := os.ReadFile(target)
	requireNoErr(t, err)
	requiref(t, strings.Contains(string(got), `"keep_alive_on_quit":false`), "symlink target should not have been overwritten, got: %s", string(got))
}

func TestDesktopPreferencesToggleOpenAtLoginRollbackOnError(t *testing.T) {
	a := New(Config{}, nil)
	osEnabled := false
	a.ReadOpenAtLoginFn = func() bool { return osEnabled }
	a.SetOpenAtLoginFn = func(enable bool) error {
		return errors.New("SMAppService requires an .app bundle")
	}

	require(t, !(a.OpenAtLogin()), "expected initial OpenAtLogin=false")
	a.ToggleOpenAtLogin(true)
	require(t, !(a.OpenAtLogin()), "OpenAtLogin must NOT fake enabled state when SetOpenAtLoginFn returns an error")
	requiref(t, !(a.desktopPrefs.LoginError == "" || !strings.Contains(a.desktopPrefs.LoginError, "SMAppService")), "expected honest LoginError message, got %q", a.desktopPrefs.LoginError)

	// Succeeding clears LoginError and updates state.
	a.SetOpenAtLoginFn = func(enable bool) error {
		osEnabled = enable
		return nil
	}
	a.ToggleOpenAtLogin(true)
	require(t, a.OpenAtLogin(), "expected OpenAtLogin=true after successful enable")
	requiref(t, a.desktopPrefs.LoginError == "", "expected LoginError cleared on success, got %q", a.desktopPrefs.LoginError)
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
	require(t, tt.HasText("彻底停止并退出 Memlane？"), "expected force-quit danger dialog to be visible")
	// Danger dialog must NOT confirm on Enter.
	tt.Key(0, ui.KeyEnter)
	require(t, !(quitCalled), "danger force-quit dialog must not trigger on Enter")
	a.desktopPrefs.ForceQuitOpen = true
	tt.Frame()

	// Clicking the explicit danger confirm button stops services and quits.
	if err := tt.Click("彻底停止并退出"); err != nil {
		t.Fatalf("failed to click danger confirm button: %v", err)
	}
	requiref(t, !(!quitCalled || !quitStop), "expected QuitApp(true) on explicit confirm click, got called=%v stop=%v", quitCalled, quitStop)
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
		case "/api/capabilities":
			_ = json.NewEncoder(w).Encode(ControlCapabilities{
				APIVersions: []string{"v1"}, ReadingContract: readingContract,
			})
		case "/api/projects/p1":
			if denySummary.Load() {
				http.Error(w, `{"error":"project_unconfirmed"}`, http.StatusForbidden)
				return
			}
			_ = json.NewEncoder(w).Encode(api.ProjectView{
				ID: "p1", DatasetID: "ds-1", InboxPending: 3,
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
	if q.DocumentError != "" || q.InboxPending != 3 {
		t.Fatalf("unrelated project blocked queue: err=%q count=%d",
			q.DocumentError, q.InboxPending)
	}

	denySummary.Store(true)
	q.Activity = []overviewEvent{{Title: "cached activity"}}
	q.Documents = []Item{{ID: "cached document"}}
	a.loadProjectQueue(q, p)
	a.InvalidateReading("ds-stale")
	drainReading(t, updates, func() bool { return !q.Loading })
	requiref(t, !(len(q.Activity) != 0 || len(q.Documents) != 0 || q.DocumentError == ""), "403 after unrelated invalidation left stale queue state: %+v", q)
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
				TagName:    "v0.1.0-beta.11",
				Name:       "Beta 11",
				HTMLURL:    "https://github.com/zwhu/memlane/releases/tag/v0.1.0-beta.11",
				Draft:      false,
				Prerelease: true,
			},
			{
				TagName:    "v0.1.0-beta.10",
				Name:       "Beta 10",
				HTMLURL:    "https://github.com/zwhu/memlane/releases/tag/v0.1.0-beta.10",
				Draft:      false,
				Prerelease: true,
			},
		})
	}))
	defer srv.Close()

	latest, relURL, _, hasUpdate, err := fetchLatestRelease(context.Background(), srv.Client(), srv.URL, AppVersion)
	requiref(t, err == nil, "fetchLatestRelease failed: %v", err)
	requiref(t, !(!hasUpdate || latest != "v0.1.0-beta.11" || relURL != "https://github.com/zwhu/memlane/releases/tag/v0.1.0-beta.11"), "unexpected release result: latest=%q url=%q hasUpdate=%v", latest, relURL, hasUpdate)

	sameSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode([]githubReleaseRecord{
			{
				TagName:    "v" + AppVersion,
				Name:       "Current Release",
				HTMLURL:    "https://github.com/zwhu/memlane/releases/tag/v" + AppVersion,
				Draft:      false,
				Prerelease: true,
			},
		})
	}))
	defer sameSrv.Close()
	latest, _, _, hasUpdate, err = fetchLatestRelease(context.Background(), sameSrv.Client(), sameSrv.URL, AppVersion)
	requiref(t, err == nil, "fetchLatestRelease current version failed: %v", err)
	requiref(t, !hasUpdate && latest == "v"+AppVersion, "current version should not report update: latest=%q hasUpdate=%v", latest, hasUpdate)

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
		LatestVersion: "v0.1.0-beta.11",
		ReleaseURL:    "https://github.com/zwhu/memlane/releases/tag/v0.1.0-beta.11",
		CheckedAt:     time.Now(),
	}

	tt := ui.NewTester(func(c *ui.Context) {
		ui.Themed(c, homeTheme).Fill().Children(func() {
			ui.Scroll(c).Fill().Children(func() {
				a.versionUpdateSettings(c)
			})
		})
	}, 1200, 820)

	requiref(t, !(!tt.HasText("版本与更新") || !tt.HasText("v0.1.0-beta.10") || !tt.HasText("发现新版本") || !tt.HasText("前往下载页面")), "missing version update settings UI text: %v", tt.Texts())

	clickProjectUI(t, tt, "前往下载页面")
	requiref(t, openedURL == "https://github.com/zwhu/memlane/releases/tag/v0.1.0-beta.11", "expected validated GitHub release URL opened, got %q", openedURL)

	// Spoofed ReleaseURL falls back safely to releasesIndexURL.
	openedURL = ""
	a.updateCheck.ReleaseURL = "https://phishing.example.invalid/download"
	a.OpenUpdateDownloadPage()
	requiref(t, openedURL == releasesIndexURL, "expected unsafe URL fallback to %q, got %q", releasesIndexURL, openedURL)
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
	require(t, tok.Dark, "expected palette to switch to dark immediately")
	requiref(t, !(homeTheme.Inverse != darkPalette.TooltipBg || homeTheme.InverseText != darkPalette.TooltipText), "dark tooltip theme mismatch: inverse=%v text=%v", homeTheme.Inverse, homeTheme.InverseText)

	// Verify persistence on a fresh App instance.
	reloaded := New(Config{ClientStateFile: stateFile}, nil)
	if got := reloaded.AppearancePreference(); got != appearanceDark {
		t.Fatalf("persisted appearance=%q, want dark", got)
	}

	// Settings page Segmented switches back to light and system.
	a.page = "设置"
	a.access.SettingsSection = "通用"
	tt.Frame()
	require(t, !(!tt.HasText("外观与语言") || !tt.HasText("跟随系统") || !tt.HasText("浅色") || !tt.HasText("深色")), "settings page missing appearance segmented control")
	clickProjectUI(t, tt, "浅色")
	if got := a.AppearancePreference(); got != appearanceLight || tok.Dark {
		t.Fatalf("expected light appearance after settings click, got mode=%q dark=%v", got, tok.Dark)
	}
	requiref(t, !(len(applied) < 2 || applied[len(applied)-1] != appearanceLight), "expected ApplyAppearanceSource callback, got %v", applied)
}
