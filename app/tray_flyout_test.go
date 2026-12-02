package app

import (
	"bytes"
	"encoding/json"
	"fmt"
	"image/png"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/zwhu/memlane/app/api"
	"github.com/zwhu/memlane/app/settings"
)

func TestTrayIconPNGVariantsAndCaching(t *testing.T) {
	a := settingsFixture()
	a.monitor.EngineStatus = "已连接"
	a.monitor.State = "ready"

	healthy1, tmpl1, tip1 := a.TrayIconState()
	if !tmpl1 {
		t.Fatal("healthy tray icon must be a template image")
	}
	if tip1 != "Memlane" {
		t.Fatalf("unexpected healthy tooltip: %q", tip1)
	}
	img, err := png.Decode(bytes.NewReader(healthy1))
	if err != nil {
		t.Fatalf("healthy icon is not valid PNG: %v", err)
	}
	if img.Bounds().Dx() != 32 || img.Bounds().Dy() != 32 {
		t.Fatalf("expected 32x32 Retina tray icon, got %dx%d", img.Bounds().Dx(), img.Bounds().Dy())
	}
	healthy2, _, _ := a.TrayIconState()
	if &healthy1[0] != &healthy2[0] {
		t.Fatal("expected cached tray PNG bytes to be reused with zero re-encoding")
	}

	// Warning state (light and dark menu bar variants, non-template).
	a.monitor.State = "warning"
	a.SetTrayDark(false)
	warnLight, tmplWarnLight, _ := a.TrayIconState()
	if tmplWarnLight {
		t.Fatal("warning tray icon must not be a template image")
	}
	a.SetTrayDark(true)
	warnDark, tmplWarnDark, _ := a.TrayIconState()
	if tmplWarnDark {
		t.Fatal("dark warning tray icon must not be a template image")
	}
	if bytes.Equal(warnLight, warnDark) {
		t.Fatal("light and dark warning tray icons should differ in foreground ink")
	}

	// Danger state.
	a.monitor.State = "degraded"
	a.SetTrayDark(false)
	dangerLight, tmplDanger, _ := a.TrayIconState()
	if tmplDanger {
		t.Fatal("danger tray icon must not be a template image")
	}
	if bytes.Equal(dangerLight, warnLight) {
		t.Fatal("danger and warning tray icons should differ")
	}
}

func TestTrayFlyoutViewStructureAlertsSyncAndQuitActions(t *testing.T) {
	dir := t.TempDir()
	a := settingsFixture()
	a.Config.ConfigFile = filepath.Join(dir, "runtime.json")
	a.initDesktopPreferences()
	a.monitor.EngineStatus = "已连接"
	a.monitor.State = "ready"
	a.monitor.HasLatency = true
	a.monitor.LastLatencyMs = 14
	a.monitor.ControlChecked = true
	a.monitor.ControlReachable = true
	a.monitor.CompletionStatus = "端点已连接（登录状态以实际请求为准）"

	nowRFC := time.Now().Format(time.RFC3339)
	a.overviewState.Loaded = true
	a.overviewState.Snapshot = overviewSnapshot{
		Knowledge: []Item{
			{ID: "k1", Dataset: "ds", Kind: "知识", Date: nowRFC, Document: &Document{ID: "k1", Created: nowRFC}},
			{ID: "k2", Dataset: "ds", Kind: "知识", Date: nowRFC, Document: &Document{ID: "k2", Created: nowRFC}},
		},
	}

	// Add a failed inbox item on project 0 ("memlane").
	p := a.access.Directory.Projects[0]
	q := a.projectQueueStateFor(p)
	q.Loaded = true
	q.InboxFailed = 1

	var shownMain, hidFlyout, openedSearch bool
	var quitCalls []bool
	a.ShowMainWindowFn = func() { shownMain = true }
	a.HideTrayFlyoutFn = func() { hidFlyout = true }
	a.OpenGlobalSearchFn = func() { openedSearch = true }
	a.QuitAppFn = func(stopServices bool) { quitCalls = append(quitCalls, stopServices) }

	tt := ui.NewTester(a.TrayFlyoutView, 300, 480)
	if tt.HasText("原生记忆引擎") {
		t.Fatalf("tray flyout must not display redundant 原生记忆引擎 row; got %v", tt.Texts())
	}
	for _, want := range []string{
		"服务 · 已连接",
		"接入网关",
		"Agent 模型代理",
		"今日新增记忆",
		"2 条",
		"项目待处理提醒",
		"memlane",
		"退出界面（后台保活）",
		"彻底停止并退出",
	} {
		if !tt.HasText(want) {
			t.Fatalf("tray flyout missing expected text %q; got %v", want, tt.Texts())
		}
	}

	// Clicking project alert hides flyout, shows main window, and opens project queue status.
	if err := tt.Click("打开项目提醒：memlane"); err != nil {
		t.Fatalf("failed to click project alert quick-jump button: %v", err)
	}
	if !hidFlyout || !shownMain {
		t.Fatalf("expected flyout hide and main window show, got hide=%v show=%v", hidFlyout, shownMain)
	}
	if a.kind != "管理" || a.access.RevealQueueProject != "p" {
		t.Fatalf("expected openProjectQueueStatus for project p, got kind=%q reveal=%q", a.kind, a.access.RevealQueueProject)
	}

	// Toggling keep-alive off switches footer button to 退出并停止服务 and hides 彻底停止并退出.
	if err := tt.Click("退出时保持后台运行开关"); err != nil {
		t.Fatalf("failed to click keep-alive switch in tray flyout: %v", err)
	}
	if a.KeepAliveOnQuit() {
		t.Fatal("expected KeepAliveOnQuit=false after clicking switch")
	}
	if !tt.HasText("退出并停止服务") || tt.HasText("彻底停止并退出") {
		t.Fatalf("footer should update when KeepAliveOnQuit=false; texts=%v", tt.Texts())
	}

	// Clicking primary quit button invokes QuitApp(true) when keep-alive is false.
	if err := tt.Click("退出并停止服务"); err != nil {
		t.Fatalf("failed to click 退出并停止服务 button: %v", err)
	}
	if len(quitCalls) != 1 || !quitCalls[0] {
		t.Fatalf("expected QuitApp(true), got %v", quitCalls)
	}

	// Clicking ⌘K search icon invokes OpenGlobalSearchFn.
	if err := tt.Click("⌘K 搜索"); err != nil {
		t.Fatalf("failed to click ⌘K 搜索 icon button: %v", err)
	}
	if !openedSearch {
		t.Fatal("expected OpenGlobalSearchFn to be called")
	}

	// Clearing alerts shows quiet healthy row.
	q.InboxFailed = 0
	tt.Frame()
	if !tt.HasText("所有项目消息状态正常") {
		t.Fatalf("expected quiet healthy message when no alerts exist; texts=%v", tt.Texts())
	}
}

func TestV4BadgeAndTrayAlertVerticalAlignment(t *testing.T) {
	abs := func(v float32) float32 {
		if v < 0 {
			return -v
		}
		return v
	}

	var badgeBox, kbdBox ui.Rect
	tt := ui.NewTester(func(c *ui.Context) {
		ui.Row(c).Padding(10).Gap(12).AlignItems(ui.Center).Children(func() {
			b := v4Badge(c, "提炼异常", "danger")
			k := ui.Row(c).Children(func() { v4KbdHint(c, "↵", "打开") })
			badgeBox = b.Bounds()
			kbdBox = k.Bounds()
		})
	}, 400, 100)
	// Second frame lets positional nodes read Frame 1's laid-out bounds safely inside build.
	tt.Frame()

	for _, tc := range []struct {
		name  string
		text  string
		outer ui.Rect
	}{
		{"v4Badge", "提炼异常", badgeBox},
		{"v4KbdHint", "↵", kbdBox},
	} {
		tr, ok := tt.Find(tc.text)
		if !ok {
			t.Fatalf("%s text %q not found in %v", tc.name, tc.text, tt.Texts())
		}
		ob := tc.outer
		if ob.H <= 0 || tr.H <= 0 {
			t.Fatalf("%s invalid bounds outer=%+v text=%+v", tc.name, ob, tr)
		}
		if tr.Y <= ob.Y {
			t.Fatalf("%s text %q is pinned to top instead of vertically centered: outer=%+v text=%+v", tc.name, tc.text, ob, tr)
		}
		outerCenter := ob.Y + ob.H/2
		textCenter := tr.Y + tr.H/2
		if diff := abs(textCenter - outerCenter); diff > 1.0 {
			t.Fatalf("%s vertical center mismatch %.2f DIP (outer=%+v text=%+v)", tc.name, diff, ob, tr)
		}
	}

	a := settingsFixture()
	a.Config.ConfigFile = filepath.Join(t.TempDir(), "runtime.json")
	a.initDesktopPreferences()
	p := a.access.Directory.Projects[0]
	q := a.projectQueueStateFor(p)
	q.Loaded = true
	q.InboxFailed = 1
	ttTray := ui.NewTester(a.TrayFlyoutView, 300, 480)
	memRect, ok := ttTray.Find("memlane")
	if !ok {
		t.Fatalf("missing memlane alert text: %v", ttTray.Texts())
	}
	badgeRect, ok := ttTray.Find("1 项待处理")
	if !ok {
		t.Fatalf("missing tray badge text: %v", ttTray.Texts())
	}
	memVisualCenter := memRect.Y + (memRect.H-1)/2
	badgeCenter := badgeRect.Y + badgeRect.H/2
	if diff := abs(badgeCenter - memVisualCenter); diff > 1.5 {
		t.Fatalf("tray alert row text/badge vertical mismatch %.2f DIP (mem=%+v badge=%+v)", diff, memRect, badgeRect)
	}
}

func TestTrayIconAndFlyoutTreatInProgressStateAsHealthyLightAndDark(t *testing.T) {
	for _, tc := range []struct {
		name       string
		appearance string
		trayDark   bool
	}{
		{name: "light", appearance: "light", trayDark: false},
		{name: "dark", appearance: "dark", trayDark: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := settingsFixture()
			a.Config.ConfigFile = filepath.Join(t.TempDir(), "runtime.json")
			a.initDesktopPreferences()
			a.setAppearancePreference(tc.appearance)
			a.SetTrayDark(tc.trayDark)
			a.monitor.EngineStatus = "已连接"
			a.monitor.State = "ready"

			p := a.access.Directory.Projects[0]
			agent := a.access.Directory.Agents[0]
			maintain := "maintain"
			p.Overrides[agent.ID] = ProjectOverride{Access: &maintain}
			a.access.Directory.Projects[0] = p
			q := a.projectQueueStateFor(p)
			q.Loaded = true
			q.Backlog = &BacklogJob{Status: "watching", ProcessingActive: 1}
			q.InboxPending = 2

			// 1. Menu bar tray icon must stay healthy template icon (no warning/danger badge dot).
			_, isTemplate, tip := a.TrayIconState()
			if !isTemplate || tip != "Memlane" {
				t.Fatalf("[%s] expected healthy template tray icon for pure in-progress queue, got isTemplate=%v tip=%q", tc.name, isTemplate, tip)
			}

			var shownMain, hidFlyout bool
			a.ShowMainWindowFn = func() { shownMain = true }
			a.HideTrayFlyoutFn = func() { hidFlyout = true }

			// 2. Flyout must show quiet healthy status + 进行中与待提炼 section, never 项目待处理提醒.
			tt := ui.NewTester(a.TrayFlyoutView, 300, 480)
			for _, want := range []string{"所有项目消息状态正常", "进行中与待提炼", "memlane", "2 项进行中"} {
				if !tt.HasText(want) {
					t.Fatalf("[%s] tray flyout missing %q; texts=%v", tc.name, want, tt.Texts())
				}
			}
			for _, unwanted := range []string{"项目待处理提醒", "2 项待处理", "1 项待处理"} {
				if tt.HasText(unwanted) {
					t.Fatalf("[%s] tray flyout unexpectedly showed alert text %q; texts=%v", tc.name, unwanted, tt.Texts())
				}
			}

			// Clicking the progress item jumps to the project's Manage tab.
			if err := tt.Click("查看项目进度：memlane"); err != nil {
				t.Fatalf("[%s] failed to click progress row: %v", tc.name, err)
			}
			if !hidFlyout || !shownMain || a.kind != "管理" || a.access.RevealQueueProject != p.ID {
				t.Fatalf("[%s] click did not open project queue status: hide=%v show=%v kind=%q reveal=%q", tc.name, hidFlyout, shownMain, a.kind, a.access.RevealQueueProject)
			}

			// 3. Mixed state: adding 1 real anomaly switches tray icon to danger and shows both sections accurately.
			q.InboxFailed = 1
			_, isTemplateMixed, mixedTip := a.TrayIconState()
			if isTemplateMixed || mixedTip != "Memlane · 服务或项目存在异常" {
				t.Fatalf("[%s] expected danger tray icon when real anomaly exists, got isTemplate=%v tip=%q", tc.name, isTemplateMixed, mixedTip)
			}
			tt.Frame()
			for _, want := range []string{"项目待处理提醒", "1 项待处理", "进行中与待提炼", "2 项进行中"} {
				if !tt.HasText(want) {
					t.Fatalf("[%s] mixed tray flyout missing %q; texts=%v", tc.name, want, tt.Texts())
				}
			}
		})
	}
}

func TestTrayFlyoutControlAndChannelLatencies(t *testing.T) {
	a := settingsFixture()
	a.Config.ConfigFile = filepath.Join(t.TempDir(), "runtime.json")
	a.initDesktopPreferences()
	a.Config.CompletionURL = "http://127.0.0.1:18173"
	a.monitor.EngineStatus = "已连接"
	a.monitor.CompletionStatus = "端点已连接（登录状态以实际请求为准）"
	a.monitor.State = "ready"
	a.monitor.HasLatency = true
	a.monitor.LastLatencyMs = 9.0
	a.monitor.ControlChecked = true
	a.monitor.ControlReachable = true
	a.monitor.HasControlLatency = true
	a.monitor.ControlLatencyMs = 18.0
	a.monitor.HasCompletionLatency = true
	a.monitor.CompletionLatencyMs = 3.0

	recentGenMs := 41494.0
	a.monitor.Snapshot = &ServiceMonitorSnapshot{
		State: "ready",
		Summary: &MonitorBusinessSummary{
			ProjectsCount:      9,
			RecentProcessingMs: &recentGenMs,
		},
	}

	ctrlDot, ctrlMetric, _ := a.trayControlStatus()
	if ctrlDot != "ok" || ctrlMetric != "已连接 · 18 ms" {
		t.Fatalf("trayControlStatus() = (%q, %q), want (%q, %q)", ctrlDot, ctrlMetric, "ok", "已连接 · 18 ms")
	}
	chDot, chMetric, _ := a.trayChannelStatus()
	if chDot != "ok" || chMetric != "已连接 · 3 ms" {
		t.Fatalf("trayChannelStatus() = (%q, %q), want (%q, %q)", chDot, chMetric, "ok", "已连接 · 3 ms")
	}

	tt := ui.NewTester(a.TrayFlyoutView, 300, 480)
	if tt.HasText("原生记忆引擎") || tt.HasText("已连接 · 9 ms") {
		t.Fatalf("tray flyout must not render retired engine row; texts=%v", tt.Texts())
	}
	for _, want := range []string{"已连接 · 18 ms", "已连接 · 3 ms"} {
		if !tt.HasText(want) {
			t.Fatalf("tray flyout missing %q; texts=%v", want, tt.Texts())
		}
	}
	if tt.HasText("41494") {
		t.Fatalf("tray flyout must not leak RecentProcessingMs onto gateway row: %v", tt.Texts())
	}
}

func TestTrayFlyoutHeightFitsContentAndCapsScrollableBody(t *testing.T) {
	check := func(t *testing.T, a *App, capped bool) int {
		t.Helper()
		height := a.TrayFlyoutHeight()
		if height < TrayFlyoutMinHeight || height > TrayFlyoutMaxHeight || (height == TrayFlyoutMaxHeight) != capped {
			t.Fatalf("height=%d, capped=%t", height, capped)
		}
		quit := "退出并停止服务"
		if a.KeepAliveOnQuit() {
			quit = "彻底停止并退出"
		}
		// Exercise actual layout in both appearances, including the pinned footer.
		for _, dark := range []bool{false, true} {
			tt := ui.NewTester(a.TrayFlyoutView, TrayFlyoutWidth, 1000)
			tt.SetDark(dark)
			fullFooter, _ := tt.Find(quit)
			fullLast, _ := tt.Find("服务与组件详情")
			tt.SetSize(TrayFlyoutWidth, height)
			footer, ok := tt.Find(quit)
			if !ok || footer.H <= 0 || footer.H != fullFooter.H || footer.Y+footer.H > float32(height) {
				t.Fatalf("footer clipped at %d DIP (dark=%t): %+v", height, dark, footer)
			}
			if capped {
				tt.Scroll(150, 150, 0, 2000)
			}
			last, ok := tt.Find("服务与组件详情")
			if !ok || last.H <= 0 || last.H != fullLast.H || last.Y+last.H > footer.Y || last.Y < 44 {
				t.Fatalf("last setting outside scroll body at %d DIP (dark=%t): last=%+v footer=%+v", height, dark, last, footer)
			}
			if fixed, _ := tt.Find(quit); fixed != footer {
				t.Fatalf("footer moved when scrolling: before=%+v after=%+v", footer, fixed)
			}
		}
		return height
	}

	a := settingsFixture()
	a.desktopPrefs.Loaded, a.desktopPrefs.KeepAliveOnQuit = true, false
	stoppingHeight := check(t, a, false)
	a.desktopPrefs.KeepAliveOnQuit = true
	if keepingHeight := check(t, a, false); keepingHeight <= stoppingHeight || keepingHeight >= TrayFlyoutMaxHeight {
		t.Fatalf("second quit button did not grow the flyout: %d to %d", stoppingHeight, keepingHeight)
	}
	a.desktopPrefs.KeepAliveOnQuit = false
	a.desktopPrefs.LoginError = "当前运行模式不支持系统登录项（仅 macOS .app 安装包支持），已保持关闭。"
	if height := check(t, a, false); height <= stoppingHeight {
		t.Fatal("login error did not reserve extra height")
	}
	a.desktopPrefs.LoginError = ""

	p := a.access.Directory.Projects[0]
	q := a.projectQueueStateFor(p)
	q.Loaded = true
	q.PendingDocumentsCount = 1
	q.LastError = "提炼状态读取失败"
	if alertHeight := check(t, a, false); alertHeight <= stoppingHeight {
		t.Fatalf("alert and progress rows did not grow the flyout: %d to %d", stoppingHeight, alertHeight)
	}
	for i := 0; i < 12; i++ {
		id := fmt.Sprintf("alert-%d", i)
		a.access.Directory.Projects = append(a.access.Directory.Projects, AccessProject{ID: id, Name: id, Status: "unconfirmed"})
	}
	check(t, a, true)
}

func TestSlowSidebarProjectDoesNotBlockOtherProjectBadges(t *testing.T) {
	a := settingsFixture()
	a.access.Directory.Bindings = nil
	a.access.Directory.Projects = append(a.access.Directory.Projects,
		AccessProject{ID: "third", Dataset: "third"}, AccessProject{ID: "fourth", Dataset: "fourth"})
	a.access.Queues = nil
	updates := make(chan func(), 10)
	a.Update = func(fn func()) { updates <- fn }
	slow := a.projectQueueStateFor(a.access.Directory.Projects[0])
	slow.Loading = true
	fast := a.projectQueueStateFor(a.access.Directory.Projects[1])
	a.refreshSidebarQueueIfDue(time.Now())
	if !fast.Loading {
		t.Fatal("a slow project blocked the entire sidebar queue")
	}
	active := 0
	for _, q := range a.access.Queues {
		if q.Loading {
			active++
		}
	}
	if active != 3 || a.projectQueueStateFor(a.access.Directory.Projects[3]).Loading {
		t.Fatal("sidebar project reads exceeded the concurrency limit")
	}
	drainReading(t, updates, func() bool { return !fast.Loading })
	if !fast.Loaded || !slow.Loading {
		t.Fatal("independent project could not finish while the slow project remained pending")
	}
}

func TestProjectInboxFailureShowsTrayAndManagementAlerts(t *testing.T) {
	t.Cleanup(func() { applyAppearance(false) })
	a, q := projectQueueFixture()
	q.Loaded = true
	if _, isTemplate, _ := a.TrayIconState(); isTemplate {
		t.Fatal("project anomaly did not mark the macOS status icon")
	}

	a.page = "总览"
	tt := ui.NewTester(a.View, 1200, 820)
	for _, dark := range []bool{false, true} {
		applyAppearance(dark)
		tt.SetDark(dark)
		tt.Frame()
		if tt.HasText("待处理文档：memlane") {
			t.Fatalf("sidebar showed a project alert in dark=%t", dark)
		}
		name := "project-sidebar-no-alert-dot-light"
		if dark {
			name = "project-sidebar-no-alert-dot-dark"
		}
		fixtureImage(t, tt, name)
	}
	a.openProjectSettings(0)
	tt.Frame()
	if !tt.HasText("采集队列有 1 项失败") {
		t.Fatal("project management lost the anomaly")
	}
}

func TestTrayAlertRevealsInboxFailure(t *testing.T) {
	t.Cleanup(func() { applyAppearance(false) })
	a, q := projectQueueFixture()
	a.page = "总览"
	tt := ui.NewTester(a.View, 1200, 820)
	for _, dark := range []bool{false, true} {
		tt.SetDark(dark)
		a.openProjectQueueStatus(0)
		tt.Frame()
		if a.page != "知识" || a.kind != "管理" || a.access.RevealQueueProject != "" {
			t.Fatal("tray alert did not open the project queue")
		}
		row, ok := tt.Find("采集队列有 1 项失败")
		if !ok || row.Y < 80 || row.Y+row.H > 820 {
			t.Fatalf("failure not visible after reveal: %+v", row)
		}
		q.Scroll.Y = 300
		tt.Frame()
	}
}

func TestTrayFlyoutSyncsTodayCountAndProjectQueuesFromRuntimeMonitor(t *testing.T) {
	t.Cleanup(func() { applyAppearance(false) })
	dir := t.TempDir()
	a := settingsFixture()
	a.Config.ConfigFile = filepath.Join(dir, "runtime.json")
	a.initDesktopPreferences()
	a.overviewState.Loaded = false
	a.overviewState.V2DayBuckets = nil
	a.overviewState.Snapshot = overviewSnapshot{}

	// 1. Before monitor or overview loads, show neutral placeholder instead of false "0 条".
	tt := ui.NewTester(a.TrayFlyoutView, TrayFlyoutWidth, a.TrayFlyoutHeight())
	if tt.HasText("0 条") || !tt.HasText("—") {
		t.Fatalf("unloaded tray must show placeholder instead of false 0 条: texts=%v", tt.Texts())
	}

	// 2. Monitor poll delivers live today_knowledge_count & project_queues even while overview is unloaded
	// and per-project queue q.Next is throttled far in the future.
	today := time.Now().Format("2006-01-02")
	p := a.access.Directory.Projects[0]

	var phase int
	a.Config.ProjectControl = readingControlConfig(t, "http://127.0.0.1:18991")
	a.Client.Config = a.Config
	a.Client.HTTP = &http.Client{Transport: queueTestTransport(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/runtime/monitor":
			if phase == 0 {
				fmt.Fprintf(w, `{"gateway_ok":true,"engine_ok":true,"engine_phase":"ready","state":"ready","summary":{"projects_count":1,"today_day":%q,"today_knowledge_count":19,"project_queues":[{"project_id":%q,"dataset_id":%q,"pending":0,"processing":1,"failed":0,"publish_pending":0,"publish_failed":0}]}}`, today, p.ID, p.Dataset)
				return
			}
			fmt.Fprintf(w, `{"gateway_ok":true,"engine_ok":true,"engine_phase":"ready","state":"ready","summary":{"projects_count":1,"today_day":%q,"today_knowledge_count":20,"project_queues":[{"project_id":%q,"dataset_id":%q,"pending":0,"processing":0,"failed":0,"publish_pending":0,"publish_failed":0}]}}`, today, p.ID, p.Dataset)
		case "/v1/completion/health":
			fmt.Fprint(w, `{"status":"ready"}`)
		default:
			http.NotFound(w, r)
		}
	})}
	a.syncSettingsTransport()
	for _, project := range a.access.Directory.Projects {
		q := a.projectQueueStateFor(project)
		q.Loaded = true
		q.Next = time.Now().Add(time.Hour)
	}
	a.access.Loaded = true
	a.access.Next = time.Now().Add(time.Hour)
	updates := make(chan func(), 16)
	a.Update = func(fn func()) { updates <- fn }

	a.RefreshForTrayClick()
	drainReading(t, updates, func() bool { return !a.monitor.Polling })
	tt.Frame()
	if !tt.HasText("19 条") || !tt.HasText("1 项进行中") {
		t.Fatalf("tray did not reflect live monitor today count and project progress: texts=%v", tt.Texts())
	}

	// 3. Stale overview state (loaded earlier with 5) must NOT downgrade newer monitor count (19),
	// and InvalidateReading("") wiping overviewState must NOT drop tray back to 0 条.
	a.overviewState.Loaded = true
	a.overviewState.V2Mode = true
	a.overviewState.V2DayBuckets = map[string]int{today: 5}
	a.overviewState.V2LoadedAt = a.monitor.LastCheckedAt.Add(-time.Minute)
	if got, known := a.trayTodayMemoryStatus(time.Now()); !known || got != 19 {
		t.Fatalf("stale overview overrode newer monitor count: got=%d known=%v", got, known)
	}
	a.InvalidateReading("")
	if got, known := a.trayTodayMemoryStatus(time.Now()); !known || got != 19 {
		t.Fatalf("InvalidateReading wiped tray today count despite live monitor snapshot: got=%d known=%v", got, known)
	}

	// 4. Subsequent monitor poll immediately advances count to 20 and clears completed progress row.
	phase = 1
	a.RefreshForTrayClick()
	drainReading(t, updates, func() bool { return !a.monitor.Polling })
	tt.Frame()
	if !tt.HasText("20 条") || tt.HasText("1 项进行中") {
		t.Fatalf("tray did not update count to 20 and clear completed progress: texts=%v", tt.Texts())
	}
	if a.monitor.Snapshot == nil || a.monitor.Snapshot.Summary == nil || a.monitor.Snapshot.Summary.TodayKnowledgeCount == nil {
		t.Fatal("expected typed monitor summary today count")
	}
	_ = settings.MonitorProjectQueueSummary{}
}

func TestTrayFlyoutCachesSummaryAndTodayCountAcrossFrames(t *testing.T) {
	dir := t.TempDir()
	a := settingsFixture()
	a.Config.ConfigFile = filepath.Join(dir, "runtime.json")
	a.initDesktopPreferences()
	a.monitor.EngineStatus = "已连接"
	a.monitor.State = "ready"

	now := time.Now()
	nowRFC := now.Format(time.RFC3339)
	a.overviewState.Loaded = true
	a.overviewState.Generation = 1
	a.overviewState.Snapshot = overviewSnapshot{
		Knowledge: []Item{
			{ID: "k1", Dataset: "ds", Kind: "知识", Date: nowRFC, Document: &Document{ID: "k1", Created: nowRFC}},
			{ID: "k2", Dataset: "ds", Kind: "知识", Date: nowRFC, Document: &Document{ID: "k2", Created: nowRFC}},
		},
	}

	p := a.access.Directory.Projects[0]
	q := a.projectQueueStateFor(p)
	q.Loaded = true
	q.InboxFailed = 1

	// Warm both tray status level and full flyout body: must share a single summary computation.
	_ = a.trayStatusLevel()
	tt := ui.NewTester(a.TrayFlyoutView, 300, 480)
	for i := 0; i < 8; i++ {
		_ = a.trayStatusLevel()
		_, _, _ = a.TrayIconState()
		_ = a.settingsController.TrayQueueSummary().Alerts
		_ = a.settingsController.TrayQueueSummary().Progress
		_ = a.trayTodayMemoryCount(now)
		tt.Frame()
	}
	if a.settingsController.TraySummaryComputations() != 1 {
		t.Fatalf("expected single cached summary computation across trayStatusLevel + flyout frames, got %d", a.settingsController.TraySummaryComputations())
	}
	if a.trayCache.todayComputations != 1 {
		t.Fatalf("expected single cached todayCount computation across frames, got %d", a.trayCache.todayComputations)
	}

	// Mutating queue state invalidates the cached summary immediately.
	q.InboxFailed = 0
	if level := a.trayStatusLevel(); level != "ok" {
		t.Fatalf("expected trayStatusLevel=ok after observe cleared anomaly, got %q", level)
	}
	if a.settingsController.TraySummaryComputations() != 2 {
		t.Fatalf("expected summary cache invalidation after observe, got %d computations", a.settingsController.TraySummaryComputations())
	}

	// Advancing overview generation invalidates todayCount cache.
	a.overviewState.Generation++
	a.overviewState.Snapshot.Knowledge = append(a.overviewState.Snapshot.Knowledge,
		Item{ID: "k3", Dataset: "ds", Kind: "知识", Date: nowRFC, Document: &Document{ID: "k3", Created: nowRFC}})
	if got := a.trayTodayMemoryCount(now); got != 3 {
		t.Fatalf("expected updated today count=3, got %d", got)
	}
	if a.trayCache.todayComputations != 2 {
		t.Fatalf("expected today cache invalidation on generation bump, got %d", a.trayCache.todayComputations)
	}
}

func receiveTrayUpdate(t *testing.T, updates <-chan func()) func() {
	t.Helper()
	select {
	case fn := <-updates:
		return fn
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for tray update")
		return nil
	}
}

func TestTrayClickRefreshesMonitorAndRecoversDirectoryDuringHiddenColdStart(t *testing.T) {
	token := filepath.Join(t.TempDir(), "management.token")
	if err := os.WriteFile(token, []byte("synthetic-tray-management-token-for-tests"), 0600); err != nil {
		t.Fatal(err)
	}
	a := New(Config{
		ServiceURL:     "http://tray-service.test",
		ProjectControl: &ProjectControlConfig{URL: "http://127.0.0.1:61257", ManagementTokenFile: token},
	}, nil)
	a.Client.HTTP = &http.Client{Transport: queueTestTransport(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.RequestURI() {
		case "/v1/runtime/monitor":
			fmt.Fprint(w, `{"state":"ready","gateway_ok":true,"engine_ok":true,"engine_phase":"ready"}`)
		case "/v1/completion/health":
			fmt.Fprint(w, `{"status":"ready"}`)
		case "/v1/projects":
			json.NewEncoder(w).Encode(AccessDirectory{})
		default:
			t.Errorf("unexpected request during tray click: %s %s", r.Method, r.URL.RequestURI())
			w.WriteHeader(http.StatusNotFound)
		}
	})}
	a.page = "总览"
	a.windowHidden, a.windowInactive = true, true
	a.startupDeferred.armed = true
	a.monitor.NextPollAt = time.Now().Add(time.Hour)
	a.monitor.Expanded = true
	updates := make(chan func(), 8)
	a.Update = func(fn func()) { updates <- fn }
	if !a.coldStartOverviewPending() {
		t.Fatal("fixture must start before the overview is ready")
	}

	a.RefreshForTrayClick()
	if !a.access.Loading || !a.monitor.Polling {
		t.Fatal("tray click did not bypass the normal refresh guards")
	}
	drainReading(t, updates, func() bool { return !a.access.Loading && !a.monitor.Polling })
	if !a.access.Loaded || a.monitor.State != "ready" || !a.monitor.ControlReachable {
		t.Fatalf("tray click did not recover live status: directory=%t (%s) monitor=%s control=%t (%s)",
			a.access.Loaded, a.access.DirectoryError, a.monitor.State, a.monitor.ControlReachable, a.monitor.ControlError)
	}
	if a.overviewFirstScreenReady || a.overviewState.Loading || a.monitor.PollEnabled || !a.coldStartOverviewPending() {
		t.Fatal("tray click changed cold-start scheduling")
	}
}

func TestTrayBackgroundPollingWaitsForTickAndOnlyRefreshesHiddenMainWindow(t *testing.T) {
	setTrayBackgroundPollInterval(time.Hour)
	t.Cleanup(func() { setTrayBackgroundPollInterval(0) })

	a := New(Config{ServiceURL: "http://tray-service.test"}, nil)
	a.Client.HTTP = &http.Client{Transport: queueTestTransport(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/health" {
			t.Errorf("unexpected background read: %s", r.URL)
		}
		fmt.Fprint(w, `{"ok":true}`)
	})}
	updates := make(chan func(), 16)
	a.Update = func(fn func()) { updates <- fn }
	t.Cleanup(a.StopTrayBackgroundPolling)
	a.windowHidden = true
	a.StartTrayBackgroundPolling()
	select {
	case <-updates:
		t.Fatal("tray polled before the first tick")
	case <-time.After(20 * time.Millisecond):
	}
	a.StopTrayBackgroundPolling()

	setTrayBackgroundPollInterval(10 * time.Millisecond)
	a.StartTrayBackgroundPolling()
	stop := a.trayPoll.stop
	a.StartTrayBackgroundPolling()
	if stop != a.trayPoll.stop {
		t.Fatal("starting twice replaced the active poller")
	}
	a.windowHidden = false
	receiveTrayUpdate(t, updates)()
	a.windowHidden = true
	a.settingsController.SetInitialSetupForHost(true)
	receiveTrayUpdate(t, updates)()
	a.settingsController.SetInitialSetupForHost(false)
	a.Config.GenerationSetupOnly = true
	receiveTrayUpdate(t, updates)()
	if a.monitor.Request != 0 {
		t.Fatal("background poll ran while visible or during setup")
	}
	a.Config.GenerationSetupOnly = false
	receiveTrayUpdate(t, updates)()
	a.StopTrayBackgroundPolling()
	drainReading(t, updates, func() bool { return !a.monitor.Polling })
	if a.monitor.Request != 1 || a.monitor.State != "ready" || a.monitor.PollEnabled || a.overviewState.Loading {
		t.Fatalf("unexpected background poll outcome: requests=%d state=%s", a.monitor.Request, a.monitor.State)
	}
}

func TestTrayBackgroundPollingStopDoesNotWaitForUISynchronousUpdate(t *testing.T) {
	setTrayBackgroundPollInterval(5 * time.Millisecond)
	t.Cleanup(func() { setTrayBackgroundPollInterval(0) })

	a := New(Config{ServiceURL: "http://tray-service.test"}, nil)
	a.windowHidden = true
	updates := make(chan func())
	release := make(chan struct{})
	done := make(chan struct{})
	a.Update = func(fn func()) {
		updates <- fn
		<-release
		close(done)
	}
	t.Cleanup(a.StopTrayBackgroundPolling)
	a.StartTrayBackgroundPolling()
	fn := receiveTrayUpdate(t, updates)
	a.StopTrayBackgroundPolling()
	a.StopTrayBackgroundPolling()
	fn()
	close(release)
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("update did not return after UI was released")
	}
	if a.monitor.Request != 0 {
		t.Fatal("a queued poll refreshed after shutdown")
	}
}

func TestTrayClickRefreshesDueQueuesWithBoundedConcurrency(t *testing.T) {
	a := settingsFixture()
	a.Config.ServiceURL, a.Config.ProjectControl = "", nil
	a.Client.Config = a.Config
	a.Client.HTTP = &http.Client{Transport: queueTestTransport(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
	})}
	a.access.Directory.Bindings = nil
	a.access.Directory.Projects = nil
	for i := 0; i < 5; i++ {
		id := fmt.Sprintf("project-%d", i)
		a.access.Directory.Projects = append(a.access.Directory.Projects, AccessProject{ID: id, Dataset: id})
	}
	updates := make(chan func(), 8)
	a.Update = func(fn func()) { updates <- fn }
	a.windowHidden, a.windowInactive = true, true
	alreadyFresh := a.projectQueueStateForAsync(a.access.Directory.Projects[0])
	alreadyFresh.Loaded, alreadyFresh.Next = true, time.Now().Add(time.Hour)

	a.RefreshForTrayClick()
	a.RefreshForTrayClick()
	loading := func() int {
		count := 0
		for _, q := range a.access.Queues {
			if q.Loading {
				count++
			}
		}
		return count
	}
	if loading() != 3 || alreadyFresh.Loading || a.monitor.Request != 0 {
		t.Fatalf("tray queue fanout=%d, fresh queue loading=%t, monitor requests=%d", loading(), alreadyFresh.Loading, a.monitor.Request)
	}
	drainReading(t, updates, func() bool { return loading() == 0 })
	a.RefreshForTrayClick()
	if loading() != 1 {
		t.Fatalf("tray did not continue from the next due project: fanout=%d", loading())
	}
	drainReading(t, updates, func() bool { return loading() == 0 })
}

func TestForegroundPollingRefreshesActiveInboxAndStopsCleanly(t *testing.T) {
	setForegroundPollInterval(15 * time.Millisecond)
	t.Cleanup(func() { setForegroundPollInterval(0) })

	a := settingsFixture()
	a.page = "设置"
	a.access.OpenProject = "p"
	a.access.Loaded = true
	a.access.Next = time.Now().Add(time.Hour)
	a.monitor.PollEnabled = false

	var projectCalls atomic.Int32
	transport := queueTestTransport(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/capabilities":
			fmt.Fprint(w, `{"reading_contract":"catalog-cursor-v1","features":{"async_capture":true}}`)
		case "/api/projects/p":
			n := projectCalls.Add(1)
			pending := 2
			if n >= 2 {
				pending = 1
			}
			fmt.Fprintf(w, `{"id":"p","dataset_id":"ds","inbox_pending":%d,"inbox_failed":0}`, pending)
		default:
			http.NotFound(w, r)
		}
	})
	a.Config.ProjectControl = readingControlConfig(t, "http://127.0.0.1:16531")
	a.Client.Config = a.Config
	a.Client.HTTP = &http.Client{Transport: transport}
	a.syncSettingsTransport()

	p := a.access.Directory.Projects[0]
	q := a.projectQueueStateFor(p)
	q.Loaded = true
	q.InboxPending = 2
	q.Next = time.Now().Add(-time.Second)

	updates := make(chan func(), 32)
	a.Update = func(fn func()) { updates <- fn }
	t.Cleanup(a.StopForegroundPolling)

	a.StartForegroundPolling()
	stop := a.foregroundPoll.stop
	done := a.foregroundPoll.done
	a.StartForegroundPolling()
	if stop != a.foregroundPoll.stop {
		t.Fatal("starting foreground polling twice replaced the active poller")
	}

	// Visible & active: next tick must refresh the due project queue and keep 5s cadence.
	receiveTrayUpdate(t, updates)()
	drainReading(t, updates, func() bool { return !q.Loading && projectCalls.Load() >= 1 })
	if got := time.Until(q.Next); got <= 0 || got > 6*time.Second {
		t.Fatalf("active inbox queue Next=%v, want <= 5s cadence", got)
	}

	// Hidden window: completely silent, zero UI wakeups and zero queue requests.
	a.SetWindowHidden(true)
	q.Next = time.Now().Add(-time.Second)
	// Wait past one tick boundary and drain any in-flight callback that checked
	// foregroundSilent before Store(true), eliminating TOCTOU timing flakes.
	time.Sleep(25 * time.Millisecond)
	for len(updates) > 0 {
		(<-updates)()
	}
	beforeHidden := projectCalls.Load()
	select {
	case fn := <-updates:
		fn()
		t.Fatalf("hidden window woke UI thread for foreground polling")
	case <-time.After(45 * time.Millisecond):
	}
	if projectCalls.Load() != beforeHidden {
		t.Fatalf("hidden window triggered project queue refresh: %d -> %d", beforeHidden, projectCalls.Load())
	}

	// Visible but inactive (blurred): also completely silent.
	a.SetWindowHidden(false)
	a.SetWindowActive(false)
	// Let the unhide directory revalidation finish and cross one tick boundary
	// before draining any in-flight callback and asserting silence.
	drainReading(t, updates, func() bool { return !a.access.Loading })
	q.Next = time.Now().Add(-time.Second)
	time.Sleep(25 * time.Millisecond)
	for len(updates) > 0 {
		(<-updates)()
	}
	beforeInactive := projectCalls.Load()
	select {
	case fn := <-updates:
		fn()
		t.Fatalf("inactive window woke UI thread for foreground polling")
	case <-time.After(45 * time.Millisecond):
	}
	if projectCalls.Load() != beforeInactive {
		t.Fatalf("inactive window triggered project queue refresh: %d -> %d", beforeInactive, projectCalls.Load())
	}

	// StopForegroundPolling must be idempotent and exit the goroutine cleanly.
	a.StopForegroundPolling()
	a.StopForegroundPolling()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("foreground poller goroutine did not exit after StopForegroundPolling")
	}
}

func TestTrayAndForegroundPollingConcurrentStartStopNoLeak(t *testing.T) {
	setTrayBackgroundPollInterval(10 * time.Millisecond)
	setForegroundPollInterval(10 * time.Millisecond)
	t.Cleanup(func() {
		setTrayBackgroundPollInterval(0)
		setForegroundPollInterval(0)
	})

	a := New(Config{}, nil)
	a.windowHidden = true
	a.Update = func(fn func()) {
		if fn != nil {
			fn()
		}
	}
	for i := 0; i < 8; i++ {
		done := make(chan struct{})
		go func() {
			defer close(done)
			a.StopTrayBackgroundPolling()
		}()
		a.StartTrayBackgroundPolling()
		<-done
		a.StopTrayBackgroundPolling()
		foregroundPollMu.Lock()
		var fgDone chan struct{}
		if a.foregroundPoll != nil {
			fgDone = a.foregroundPoll.done
		}
		foregroundPollMu.Unlock()
		if fgDone != nil {
			select {
			case <-fgDone:
			case <-time.After(time.Second):
				t.Fatalf("iteration %d: foreground poller leaked after concurrent stop", i)
			}
		}
	}
}

func TestTrayClickRefreshesGatewayOnlyConfigFromStartingToReady(t *testing.T) {
	token := filepath.Join(t.TempDir(), "management.token")
	if err := os.WriteFile(token, []byte("synthetic-tray-gateway-only-token-for-tests"), 0600); err != nil {
		t.Fatal(err)
	}
	var ready atomic.Bool
	a := New(Config{
		ServiceURL:     "",
		ProjectControl: &ProjectControlConfig{URL: "http://127.0.0.1:61258", ManagementTokenFile: token},
	}, nil)
	a.Client.HTTP = &http.Client{Transport: queueTestTransport(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/runtime/monitor":
			if !ready.Load() {
				fmt.Fprint(w, `{"gateway_ok":true,"engine_ok":false,"engine_phase":"starting","state":"starting","inbox":{"pending":2,"processing":0,"extraction_paused":true,"pause_reason":"engine_starting"}}`)
				return
			}
			fmt.Fprint(w, `{"gateway_ok":true,"engine_ok":true,"engine_phase":"ready","state":"ready","inbox":{"pending":0,"processing":0,"extraction_paused":false}}`)
		case "/v1/completion/health":
			w.WriteHeader(http.StatusNotFound)
			fmt.Fprint(w, `{"error":{"code":"not_configured"}}`)
		case "/v1/projects":
			json.NewEncoder(w).Encode(AccessDirectory{})
		default:
			t.Errorf("unexpected gateway-only tray request: %s %s", r.Method, r.URL.RequestURI())
			w.WriteHeader(http.StatusNotFound)
		}
	})}
	a.windowHidden, a.windowInactive = true, true
	updates := make(chan func(), 16)
	a.Update = func(fn func()) { updates <- fn }

	a.RefreshForTrayClick()
	if !a.monitor.Polling {
		t.Fatal("RefreshForTrayClick skipped gateway-only config with empty ServiceURL")
	}
	drainReading(t, updates, func() bool { return !a.monitor.Polling && !a.access.Loading })
	if a.monitor.State != "starting" || a.monitor.EngineStatus != "启动中" || a.trayStatusLevel() == "danger" {
		t.Fatalf("unexpected starting tray state: state=%q engine=%q level=%q", a.monitor.State, a.monitor.EngineStatus, a.trayStatusLevel())
	}

	ready.Store(true)
	a.RefreshForTrayClick()
	drainReading(t, updates, func() bool { return !a.monitor.Polling && !a.access.Loading })
	if a.monitor.State != "ready" || a.monitor.EngineStatus != "已连接" || a.trayStatusLevel() != "ok" {
		t.Fatalf("tray did not transition starting->ready on gateway-only config: state=%q engine=%q level=%q",
			a.monitor.State, a.monitor.EngineStatus, a.trayStatusLevel())
	}
}

func TestWave4DDualStateMainWindowAndTrayAcrossAppearances(t *testing.T) {
	for _, appearance := range []struct {
		name string
		dark bool
	}{{"light", false}, {"dark", true}} {
		t.Run(appearance.name, func(t *testing.T) {
			a := settingsFixture()
			a.Config.ConfigFile = "/synthetic/runtime.json"
			a.Config.ServiceURL = ""
			a.Config.ProjectControl = &ProjectControlConfig{URL: "http://127.0.0.1:61290"}
			a.syncSettingsTransport()
			a.monitor.ControlChecked = true
			a.monitor.ControlReachable = true
			t.Cleanup(func() { applyAppearance(false) })

			// 1. Engine starting: main window shows progress without blocking; tray does not report danger.
			a.monitor.State = "starting"
			a.monitor.EngineStatus = "启动中"
			a.monitor.Snapshot = &ServiceMonitorSnapshot{
				GatewayOK:     settings.BoolPtr(true),
				EngineOK:      settings.BoolPtr(false),
				EnginePhase:   "starting",
				State:         "starting",
				StatusSummary: "记忆引擎启动中，已可正常浏览和采集",
				Inbox: &settings.MonitorInboxSummary{
					Pending:          2,
					Processing:       0,
					ExtractionPaused: true,
					PauseReason:      "engine_starting",
				},
			}

			mainTT := ui.NewTester(a.View, 1200, 820)
			mainTT.SetDark(appearance.dark)
			mainTT.Frame()
			if !mainTT.HasText("记忆引擎正在启动，已可正常浏览历史记忆并继续采集对话。") {
				t.Fatalf("missing starting progress banner in %s mode: %v", appearance.name, mainTT.Texts())
			}
			if mainTT.HasText("外部托管记忆库服务尚未运行") {
				t.Fatalf("must not show stopped banner while gateway is reachable and engine starting: %v", mainTT.Texts())
			}
			if level := a.trayStatusLevel(); level == "danger" {
				t.Fatalf("starting engine must not report tray danger level")
			}
			_, _, tip := a.TrayIconState()
			if !strings.Contains(tip, "采集正常，引擎启动中") {
				t.Fatalf("unexpected starting tray tooltip: %q", tip)
			}
			trayTT := ui.NewTester(a.TrayFlyoutView, TrayFlyoutWidth, a.TrayFlyoutHeight())
			trayTT.SetDark(appearance.dark)
			trayTT.Frame()
			if !trayTT.HasText("采集正常，引擎启动中 · 2 项待处理，0 项处理中") || !trayTT.HasText("启动中") {
				t.Fatalf("missing starting dual-state copy in tray flyout (%s): %v", appearance.name, trayTT.Texts())
			}

			// 2. Extraction paused + backlog N=5 + startup/fault reason.
			a.monitor.State = "exited"
			a.monitor.EngineStatus = "服务已退出"
			a.monitor.LastError = "cognee_boot_failed: port 18171 in use"
			a.monitor.Snapshot = &ServiceMonitorSnapshot{
				GatewayOK:     settings.BoolPtr(true),
				EngineOK:      settings.BoolPtr(false),
				EnginePhase:   "exited",
				State:         "exited",
				StartupError:  "cognee_boot_failed: port 18171 in use",
				LastError:     "cognee_boot_failed: port 18171 in use",
				StatusSummary: "Cognee 进程已退出，服务未自动重启",
				Inbox: &settings.MonitorInboxSummary{
					Pending:    1,
					Processing: 464,
					Work: &api.InboxWorkCounts{
						ExtractionBatches: 1, ExtractionRecords: 464, CapturePending: 1,
					},
					Failed:           0,
					ExtractionPaused: true,
					PauseReason:      "cognee_boot_failed",
				},
			}
			pausedHeight := a.TrayFlyoutHeight()
			mainTT.Frame()
			for _, want := range []string{
				"继续接收新消息，暂缓启动新提炼任务。采集与提炼队列中，1 个提炼批次处理中（464 条记录），1 条等待采集。",
				"原因：cognee_boot_failed: port 18171 in use",
				"查看服务与日志",
			} {
				if !mainTT.HasText(want) {
					t.Fatalf("missing paused dual-state text %q in %s main window: %v", want, appearance.name, mainTT.Texts())
				}
			}
			if mainTT.HasText("外部托管记忆库服务尚未运行") {
				t.Fatalf("must not show stopped banner when gateway is healthy and engine exited: %v", mainTT.Texts())
			}

			_, _, pausedTip := a.TrayIconState()
			if !strings.Contains(pausedTip, "新提炼暂缓 · 1 个提炼批次处理中（464 条记录），1 条等待采集") {
				t.Fatalf("unexpected paused tray tooltip: %q", pausedTip)
			}
			trayPausedTT := ui.NewTester(a.TrayFlyoutView, TrayFlyoutWidth, pausedHeight)
			trayPausedTT.SetDark(appearance.dark)
			trayPausedTT.Frame()
			if !trayPausedTT.HasText("新提炼暂缓") || !trayPausedTT.HasText("1 个提炼批次处理中（464 条记录），1 条等待采集") {
				t.Fatalf("missing paused dual-state text in %s tray flyout: %v", appearance.name, trayPausedTT.Texts())
			}

			// Click shortcut to Settings -> 服务.
			clickProjectUI(t, mainTT, "查看服务与日志")
			if a.page != "设置" || a.access.SettingsSection != "服务" {
				t.Fatalf("shortcut did not jump to 设置 › 服务: page=%q section=%q", a.page, a.access.SettingsSection)
			}

			// 3. Engine recovers -> dual-state banner disappears automatically and tray height shrinks back.
			a.monitor.State = "ready"
			a.monitor.EngineStatus = "已连接"
			a.monitor.LastError = ""
			a.monitor.Snapshot = &ServiceMonitorSnapshot{
				GatewayOK:   settings.BoolPtr(true),
				EngineOK:    settings.BoolPtr(true),
				EnginePhase: "ready",
				State:       "ready",
				Inbox: &settings.MonitorInboxSummary{
					Pending:          0,
					Processing:       0,
					ExtractionPaused: false,
				},
			}
			recoveredHeight := a.TrayFlyoutHeight()
			if recoveredHeight >= pausedHeight {
				t.Fatalf("expected TrayFlyoutHeight to account for dual-state strip: paused=%d recovered=%d", pausedHeight, recoveredHeight)
			}
			mainTT.Frame()
			if mainTT.HasText("继续接收新消息，暂缓启动新提炼任务。") || mainTT.HasText("记忆引擎正在启动") {
				t.Fatalf("dual-state banner did not clear after engine recovery: %v", mainTT.Texts())
			}
		})
	}
}

func TestWave4DFirstProbeFailureDoesNotDeadlockPolling(t *testing.T) {
	a := New(Config{
		ConfigFile:     "/synthetic/runtime.json",
		ProjectControl: &ProjectControlConfig{URL: "http://127.0.0.1:61291"},
	}, nil)
	a.Client.HTTP = &http.Client{Transport: queueTestTransport(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "gateway down", http.StatusBadGateway)
	})}
	updates := make(chan func(), 16)
	a.Update = func(fn func()) { updates <- fn }
	a.monitor.PollEnabled = true
	a.monitor.NextPollAt = time.Now().Add(-time.Second)

	// Simulate first probe failing before any prior OK.
	a.settingsController.ApplyServiceMonitorResult(
		time.Now(), http.ErrHandlerTimeout, 0, "未配置", 0, false,
		true, nil, http.ErrHandlerTimeout, 0, false,
	)
	if !a.isExternalManagedStoreStopped() {
		t.Fatal("expected external store stopped state when gateway probe fails")
	}

	tt := ui.NewTester(a.View, 1200, 820)
	tt.Frame()
	if !a.monitor.PollEnabled {
		t.Fatal("first probe failure must never disable PollEnabled")
	}
	if a.monitor.Request == 0 {
		t.Fatal("expected due service monitor poll to fire automatically while gateway is down")
	}
	drainReading(t, updates, func() bool { return !a.monitor.Polling })
	if !a.monitor.PollEnabled {
		t.Fatal("polling became disabled after failed retry")
	}
}

func TestWave4DEngineFaultWithoutExtractionPauseAndStaleStartingPrecedence(t *testing.T) {
	a := settingsFixture()
	a.Config.ConfigFile = "/synthetic/runtime.json"
	a.Config.ProjectControl = &ProjectControlConfig{URL: "http://127.0.0.1:61292"}
	a.syncSettingsTransport()
	a.monitor.ControlChecked = true
	a.monitor.ControlReachable = true

	// 1. engine_phase=degraded with extraction_paused=false must NOT misreport "提炼已暂停".
	a.monitor.State = "degraded"
	a.monitor.EngineStatus = "响应异常"
	a.monitor.LastError = "engine health timeout"
	a.monitor.Snapshot = &ServiceMonitorSnapshot{
		GatewayOK:   settings.BoolPtr(true),
		EngineOK:    settings.BoolPtr(false),
		EnginePhase: "degraded",
		State:       "degraded",
		LastError:   "engine health timeout",
		Inbox: &settings.MonitorInboxSummary{
			Pending:          0,
			Processing:       0,
			ExtractionPaused: false,
		},
	}
	dual := a.settingsController.DualStateSummary()
	if dual.ExtractionPaused || !dual.EngineFault {
		t.Fatalf("expected EngineFault=true and ExtractionPaused=false, got %+v", dual)
	}
	mainTT := ui.NewTester(a.View, 1200, 820)
	if !mainTT.HasText("记忆引擎连接异常，历史浏览与对话采集仍可继续。") || mainTT.HasText("提炼已暂停") {
		t.Fatalf("unexpected main window copy for engine fault without pause: %v", mainTT.Texts())
	}
	trayTT := ui.NewTester(a.TrayFlyoutView, TrayFlyoutWidth, a.TrayFlyoutHeight())
	if !trayTT.HasText("采集正常，引擎异常") || trayTT.HasText("提炼暂停") {
		t.Fatalf("unexpected tray copy for engine fault without pause: %v", trayTT.Texts())
	}

	// 2. Long fault reason increases TrayFlyoutHeight relative to no/short reason and clamps at TrayFlyoutMaxHeight.
	a.SetKeepAliveOnQuit(false)
	a.monitor.LastError = ""
	a.monitor.Snapshot = &ServiceMonitorSnapshot{
		GatewayOK:   settings.BoolPtr(true),
		EngineOK:    settings.BoolPtr(false),
		EnginePhase: "degraded",
		State:       "degraded",
		Inbox:       &settings.MonitorInboxSummary{ExtractionPaused: false},
	}
	noReasonHeight := a.TrayFlyoutHeight()
	a.monitor.Snapshot = &ServiceMonitorSnapshot{
		GatewayOK:   settings.BoolPtr(true),
		EngineOK:    settings.BoolPtr(false),
		EnginePhase: "degraded",
		State:       "degraded",
		LastError:   "engine timeout",
		Inbox:       &settings.MonitorInboxSummary{ExtractionPaused: false},
	}
	shortHeight := a.TrayFlyoutHeight()
	a.monitor.Snapshot = &ServiceMonitorSnapshot{
		GatewayOK:   settings.BoolPtr(true),
		EngineOK:    settings.BoolPtr(false),
		EnginePhase: "degraded",
		State:       "degraded",
		LastError:   strings.Repeat("记忆引擎连接超时且端口不可达，请检查本地后台服务日志。", 3),
		Inbox:       &settings.MonitorInboxSummary{ExtractionPaused: false},
	}
	longHeight := a.TrayFlyoutHeight()
	if !(noReasonHeight < shortHeight && shortHeight < longHeight && longHeight <= TrayFlyoutMaxHeight) {
		t.Fatalf("expected fault reason height progression and clamp: none=%d short=%d long=%d max=%d",
			noReasonHeight, shortHeight, longHeight, TrayFlyoutMaxHeight)
	}

	// 3. Stale starting snapshot must NOT suppress gateway disconnect -> danger.
	a.monitor.State = "starting"
	a.monitor.EngineStatus = "启动中"
	a.monitor.Snapshot = &ServiceMonitorSnapshot{
		GatewayOK:   settings.BoolPtr(true),
		EngineOK:    settings.BoolPtr(false),
		EnginePhase: "starting",
		State:       "starting",
	}
	a.monitor.ControlChecked = true
	a.monitor.ControlReachable = false
	if level := a.trayStatusLevel(); level != "danger" {
		t.Fatalf("gateway disconnect with stale starting snapshot must return danger, got %q", level)
	}

	// 4. Starting engine + project error alert must still return danger.
	a.monitor.ControlReachable = true
	p := a.access.Directory.Projects[0]
	q := a.projectQueueStateFor(p)
	q.Loaded = true
	q.InboxFailed = 2
	if level := a.trayStatusLevel(); level != "danger" {
		t.Fatalf("starting engine with project error alert must return danger, got %q", level)
	}

	// 5. engine_ok=true + model startup_error + extraction_paused=true -> EngineFault=false, tray header & icon both warn (yellow).
	q.InboxFailed = 0
	a.monitor.State = "ready"
	a.monitor.EngineStatus = "已连接"
	a.monitor.ControlReachable = true
	a.monitor.Snapshot = &ServiceMonitorSnapshot{
		GatewayOK:    settings.BoolPtr(true),
		EngineOK:     settings.BoolPtr(true),
		EnginePhase:  "ready",
		State:        "ready",
		StartupError: "no_active_profile",
		Inbox: &settings.MonitorInboxSummary{
			Pending:          3,
			Processing:       0,
			ExtractionPaused: true,
			PauseReason:      "no_active_profile",
		},
	}
	modelPaused := a.settingsController.DualStateSummary()
	if modelPaused.EngineFault || !modelPaused.ExtractionPaused {
		t.Fatalf("model startup_error with engine_ok=true must not set EngineFault: %+v", modelPaused)
	}
	dot, label := a.trayOverallServiceStatus()
	if dot != "warn" || a.trayStatusLevel() != "warn" || label != "继续采集，新提炼暂缓" {
		t.Fatalf("expected consistent warn styling for model-paused extraction: dot=%q level=%q label=%q", dot, a.trayStatusLevel(), label)
	}
}

func TestWave4DDualStateHumanizesRawEngineTimeoutReason(t *testing.T) {
	a := settingsFixture()
	a.Config.ConfigFile = "/synthetic/runtime.json"
	a.Config.ProjectControl = &ProjectControlConfig{URL: "http://127.0.0.1:61293"}
	a.syncSettingsTransport()
	a.monitor.ControlChecked = true
	a.monitor.ControlReachable = true
	a.monitor.State = "degraded"
	a.monitor.EngineStatus = "响应异常"
	a.monitor.LastError = "engine_timeout: engine request timed out"

	// 1. Prefer Chinese StatusSummary over raw English LastError when StartupError is absent.
	a.monitor.Snapshot = &ServiceMonitorSnapshot{
		GatewayOK:     settings.BoolPtr(true),
		EngineOK:      settings.BoolPtr(false),
		EnginePhase:   "degraded",
		State:         "degraded",
		LastError:     "engine_timeout: engine request timed out",
		StatusSummary: "提炼服务连接超时",
		Inbox:         &settings.MonitorInboxSummary{ExtractionPaused: false},
	}
	dual := a.settingsController.DualStateSummary()
	if dual.Reason != "提炼服务连接超时" {
		t.Fatalf("expected Chinese StatusSummary reason, got %q", dual.Reason)
	}
	mainTT := ui.NewTester(a.View, 1200, 820)
	if !mainTT.HasText("原因：提炼服务连接超时") || mainTT.HasText("engine_timeout") {
		t.Fatalf("banner leaked raw engine_timeout instead of Chinese summary: %v", mainTT.Texts())
	}

	// 2. Fallback without StatusSummary still maps raw engine_timeout to readable Chinese.
	a.monitor.Snapshot = &ServiceMonitorSnapshot{
		GatewayOK:   settings.BoolPtr(true),
		EngineOK:    settings.BoolPtr(false),
		EnginePhase: "degraded",
		State:       "degraded",
		LastError:   "engine_timeout: engine request timed out",
		Inbox:       &settings.MonitorInboxSummary{ExtractionPaused: false},
	}
	dualFallback := a.settingsController.DualStateSummary()
	if !strings.Contains(dualFallback.Reason, "响应超时") || strings.Contains(dualFallback.Reason, "engine_timeout") {
		t.Fatalf("expected humanized Chinese fallback reason, got %q", dualFallback.Reason)
	}
}
