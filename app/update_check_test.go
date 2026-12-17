package app

import (
	"context"
	"encoding/json"
	"errors"
	"image/png"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/zwhu/memlane/app/settings"
	"github.com/zwhu/memlane/core/wire"
	"github.com/zwhu/memlane/internal/updates"
)

type mockInAppUpdater struct {
	probeCalls    atomic.Int32
	checkCalls    atomic.Int32
	installCalls  atomic.Int32
	relaunchCalls atomic.Int32

	probeFn    func() bool
	checkFn    func(ctx context.Context) (*InAppUpdate, error)
	installFn  func(ctx context.Context, update *InAppUpdate, onProgress func(downloaded, total int64)) error
	relaunchFn func() error
}

func (m *mockInAppUpdater) ProbeEnabled() bool {
	m.probeCalls.Add(1)
	if m.probeFn != nil {
		return m.probeFn()
	}
	return true
}

func (m *mockInAppUpdater) Check(ctx context.Context) (*InAppUpdate, error) {
	m.checkCalls.Add(1)
	if m.checkFn != nil {
		return m.checkFn(ctx)
	}
	return nil, nil
}

func (m *mockInAppUpdater) Install(ctx context.Context, update *InAppUpdate, onProgress func(downloaded, total int64)) error {
	m.installCalls.Add(1)
	if m.installFn != nil {
		return m.installFn(ctx, update, onProgress)
	}
	return nil
}

func (m *mockInAppUpdater) Relaunch() error {
	m.relaunchCalls.Add(1)
	if m.relaunchFn != nil {
		return m.relaunchFn()
	}
	return nil
}

func newUpdateTestApp(t *testing.T, stateFile string) (*App, func(func()), func(cond func() bool)) {
	t.Helper()
	var mu sync.Mutex
	a := New(Config{ClientStateFile: stateFile}, nil)
	a.settingsController.SetInitialSetupForHost(false)
	a.Update = func(fn func()) {
		mu.Lock()
		defer mu.Unlock()
		fn()
	}
	withLock := func(fn func()) {
		mu.Lock()
		defer mu.Unlock()
		fn()
	}
	waitFor := func(cond func() bool) {
		t.Helper()
		deadline := time.Now().Add(3 * time.Second)
		for time.Now().Before(deadline) {
			mu.Lock()
			ok := cond()
			mu.Unlock()
			if ok {
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
		t.Fatal("timed out waiting for update state condition")
	}
	return a, withLock, waitFor
}

func TestUpdateRenderNeverCallsProbeEnabled(t *testing.T) {
	stateFile := filepath.Join(t.TempDir(), "client-state.json")
	a, withLock, waitFor := newUpdateTestApp(t, stateFile)
	mock := &mockInAppUpdater{
		probeFn: func() bool { return true },
	}
	a.InAppUpdater = mock
	a.page = "设置"
	a.access.SettingsSection = "通用"

	tt := ui.NewTester(a.View, 1200, 820)
	tt.Frame()
	tt.Frame()
	if got := mock.probeCalls.Load(); got != 0 {
		t.Fatalf("App.View must never call ProbeEnabled() synchronously, got %d calls", got)
	}

	st := ui.NewTester(func(c *ui.Context) {
		ui.Themed(c, homeTheme).Fill().Children(func() {
			a.versionUpdateSettings(c)
		})
	}, 1200, 300)
	st.Frame()
	st.Frame()
	if got := mock.probeCalls.Load(); got != 0 {
		t.Fatalf("versionUpdateSettings must never call ProbeEnabled() synchronously, got %d calls", got)
	}

	// Async probe runs off the UI thread and caches result.
	withLock(func() { a.ProbeInAppUpdaterAsync() })
	waitFor(func() bool { return a.updateCheck.InAppProbed })
	if got := mock.probeCalls.Load(); got != 1 {
		t.Fatalf("expected exactly 1 async ProbeEnabled call, got %d", got)
	}
	if !a.updateCheck.InAppSupported {
		t.Fatal("expected InAppSupported=true after async probe")
	}
}

func TestInAppUpdateStateMachineAndPendingReceipt(t *testing.T) {
	dir := t.TempDir()
	stateFile := filepath.Join(dir, "client-state.json")
	receiptPath := filepath.Join(dir, updates.PendingUpdateReceiptFile)
	a, withLock, waitFor := newUpdateTestApp(t, stateFile)

	installUnblock := make(chan struct{})
	mock := &mockInAppUpdater{
		probeFn: func() bool { return true },
		checkFn: func(ctx context.Context) (*InAppUpdate, error) {
			return &InAppUpdate{Version: "0.1.0-beta.99", Notes: "Beta 99"}, nil
		},
		installFn: func(ctx context.Context, update *InAppUpdate, onProgress func(downloaded, total int64)) error {
			onProgress(5*1024*1024, 20*1024*1024)
			<-installUnblock
			onProgress(20*1024*1024, 20*1024*1024)
			return nil
		},
	}
	a.InAppUpdater = mock

	// 1. Check -> available
	withLock(func() { a.CheckForUpdates() })
	waitFor(func() bool { return a.updateCheck.effectivePhase() == updatePhaseAvailable })
	if a.updateCheck.LatestVersion != "0.1.0-beta.99" || !a.updateCheck.HasUpdate {
		t.Fatalf("unexpected available state: %+v", a.updateCheck)
	}

	// 2. Download -> downloading (progress) -> staged_ready
	withLock(func() { a.StartInAppUpdate() })
	waitFor(func() bool {
		return a.updateCheck.effectivePhase() == updatePhaseDownloading && a.updateCheck.DownloadedBytes == 5*1024*1024
	})

	// Render downloading UI and verify progress text.
	var texts []string
	withLock(func() {
		tt := ui.NewTester(func(c *ui.Context) {
			ui.Themed(c, homeTheme).Fill().Children(func() { a.versionUpdateSettings(c) })
		}, 1200, 320)
		tt.Frame()
		texts = tt.Texts()
	})
	joined := strings.Join(texts, " ")
	if !strings.Contains(joined, "下载中") || !strings.Contains(joined, "5.0 MB / 20.0 MB (25%)") || !strings.Contains(joined, "取消下载") {
		t.Fatalf("unexpected downloading UI texts: %v", texts)
	}

	close(installUnblock)
	waitFor(func() bool { return a.updateCheck.effectivePhase() == updatePhaseStagedReady })
	if a.updateCheck.StagedVersion != "0.1.0-beta.99" {
		t.Fatalf("expected StagedVersion=0.1.0-beta.99, got %q", a.updateCheck.StagedVersion)
	}

	// Verify pending-update.json was written with relaunch_requested=false.
	receipt, ok, err := updates.ReadPendingUpdateReceipt(receiptPath)
	if err != nil || !ok {
		t.Fatalf("expected pending-update.json after staging, ok=%v err=%v", ok, err)
	}
	if receipt.FromVersion != AppVersion || receipt.TargetVersion != "0.1.0-beta.99" || receipt.RelaunchRequested {
		t.Fatalf("unexpected staged receipt: %+v", receipt)
	}

	// 3. Defer ("稍后") keeps staged_ready and updates copy.
	withLock(func() { a.DeferStagedUpdate() })
	if a.updateCheck.effectivePhase() != updatePhaseStagedReady || !a.updateCheck.DeferredAfterStage {
		t.Fatalf("expected DeferredAfterStage=true in staged_ready, got %+v", a.updateCheck)
	}

	// 4. RequestInAppRelaunch with no pending work -> applying + relaunch_requested=true.
	withLock(func() { a.RequestInAppRelaunch() })
	if a.updateCheck.effectivePhase() != updatePhaseApplying {
		t.Fatalf("expected phase=applying, got %q", a.updateCheck.effectivePhase())
	}
	if mock.relaunchCalls.Load() != 1 {
		t.Fatalf("expected Relaunch() called once, got %d", mock.relaunchCalls.Load())
	}
	receipt, ok, err = updates.ReadPendingUpdateReceipt(receiptPath)
	if err != nil || !ok || !receipt.RelaunchRequested {
		t.Fatalf("expected relaunch_requested=true in receipt, got %+v ok=%v err=%v", receipt, ok, err)
	}
}

func TestStagedVersionRetentionAcrossRechecks(t *testing.T) {
	stateFile := filepath.Join(t.TempDir(), "client-state.json")
	a, withLock, waitFor := newUpdateTestApp(t, stateFile)

	var feedVersion atomic.Value
	feedVersion.Store("0.1.0-beta.99")

	mock := &mockInAppUpdater{
		probeFn: func() bool { return true },
		checkFn: func(ctx context.Context) (*InAppUpdate, error) {
			v := feedVersion.Load().(string)
			if v == "" {
				return nil, nil
			}
			return &InAppUpdate{Version: v}, nil
		},
	}
	a.InAppUpdater = mock

	// Seed staged_ready at beta.99.
	withLock(func() {
		a.updateCheck.Phase = updatePhaseStagedReady
		a.updateCheck.StagedVersion = "0.1.0-beta.99"
		a.updateCheck.LatestVersion = "0.1.0-beta.99"
		a.updateCheck.HasUpdate = true
	})

	// Re-check returning same version beta.99 must retain staged_ready.
	withLock(func() { a.CheckForUpdates() })
	waitFor(func() bool { return !a.updateCheck.Checking && a.updateCheck.Checked })
	if a.updateCheck.effectivePhase() != updatePhaseStagedReady {
		t.Fatalf("expected staged_ready retained for same version, got %q", a.updateCheck.effectivePhase())
	}

	// Re-check returning nil (up-to-date) must also retain staged_ready.
	feedVersion.Store("")
	withLock(func() {
		a.updateCheck.Checked = false
		a.CheckForUpdates()
	})
	waitFor(func() bool { return !a.updateCheck.Checking && a.updateCheck.Checked })
	if a.updateCheck.effectivePhase() != updatePhaseStagedReady {
		t.Fatalf("expected staged_ready retained when feed returns nil, got %q", a.updateCheck.effectivePhase())
	}

	// Re-check returning newer beta.100 must transition to available for beta.100.
	feedVersion.Store("0.1.0-beta.100")
	withLock(func() {
		a.updateCheck.Checked = false
		a.CheckForUpdates()
	})
	waitFor(func() bool { return !a.updateCheck.Checking && a.updateCheck.Checked })
	if a.updateCheck.effectivePhase() != updatePhaseAvailable || a.updateCheck.LatestVersion != "0.1.0-beta.100" {
		t.Fatalf("expected transition to available(beta.100), got phase=%q latest=%q", a.updateCheck.effectivePhase(), a.updateCheck.LatestVersion)
	}
}

func TestInAppUpdaterAnyErrorAndDisabledFallbackToManualRelease(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode([]githubReleaseRecord{
			{
				TagName:    "v0.1.0-beta.12",
				Name:       "Memlane v0.1.0-beta.12",
				HTMLURL:    "https://github.com/zwhu/memlane/releases/tag/v0.1.0-beta.12",
				Draft:      false,
				Prerelease: true,
			},
		})
	}))
	defer srv.Close()

	// Case 1: InAppUpdater.Check returns an arbitrary non-canceled error -> fallback to available_manual.
	t.Run("any check error falls back", func(t *testing.T) {
		a, withLock, waitFor := newUpdateTestApp(t, filepath.Join(t.TempDir(), "client-state.json"))
		a.updateCheck.apiURL = srv.URL
		a.InAppUpdater = &mockInAppUpdater{
			probeFn: func() bool { return true },
			checkFn: func(ctx context.Context) (*InAppUpdate, error) {
				return nil, errors.New("404 manifest not found at https://github.com/zwhu/memlane/releases/download/v0.1.0-beta.12/update-darwin-arm64.json")
			},
		}
		withLock(func() { a.CheckForUpdates() })
		waitFor(func() bool { return !a.updateCheck.Checking && a.updateCheck.Checked })
		if a.updateCheck.effectivePhase() != updatePhaseAvailableManual {
			t.Fatalf("expected available_manual fallback, got phase=%q err=%q", a.updateCheck.effectivePhase(), a.updateCheck.Error)
		}
		if a.updateCheck.LatestVersion != "v0.1.0-beta.12" || a.updateCheck.Error != "" {
			t.Fatalf("unexpected fallback state: %+v", a.updateCheck)
		}
	})

	// Case 2: ProbeEnabled() returns false -> skip Check and fallback to available_manual.
	t.Run("probe disabled falls back", func(t *testing.T) {
		a, withLock, waitFor := newUpdateTestApp(t, filepath.Join(t.TempDir(), "client-state.json"))
		a.updateCheck.apiURL = srv.URL
		mock := &mockInAppUpdater{
			probeFn: func() bool { return false },
			checkFn: func(ctx context.Context) (*InAppUpdate, error) {
				t.Error("Check should not be called when ProbeEnabled returns false")
				return nil, nil
			},
		}
		a.InAppUpdater = mock
		withLock(func() { a.CheckForUpdates() })
		waitFor(func() bool { return !a.updateCheck.Checking && a.updateCheck.Checked })
		if a.updateCheck.effectivePhase() != updatePhaseAvailableManual || a.updateCheck.InAppSupported {
			t.Fatalf("expected available_manual with InAppSupported=false, got %+v", a.updateCheck)
		}
		if mock.checkCalls.Load() != 0 {
			t.Fatalf("expected 0 Check calls when probe disabled, got %d", mock.checkCalls.Load())
		}
	})

	// Case 3: context.Canceled does NOT fall back to HTTP.
	t.Run("context.Canceled does not fall back", func(t *testing.T) {
		a, withLock, waitFor := newUpdateTestApp(t, filepath.Join(t.TempDir(), "client-state.json"))
		a.updateCheck.apiURL = srv.URL
		a.InAppUpdater = &mockInAppUpdater{
			probeFn: func() bool { return true },
			checkFn: func(ctx context.Context) (*InAppUpdate, error) {
				return nil, context.Canceled
			},
		}
		withLock(func() { a.CheckForUpdates() })
		waitFor(func() bool { return !a.updateCheck.Checking })
		if a.updateCheck.effectivePhase() != updatePhaseIdle {
			t.Fatalf("expected idle after canceled check, got %q", a.updateCheck.effectivePhase())
		}
	})
}

func TestInAppDownloadCancelAndErrorSanitization(t *testing.T) {
	a, withLock, waitFor := newUpdateTestApp(t, filepath.Join(t.TempDir(), "client-state.json"))

	// Cancelable download
	started := make(chan struct{})
	mock := &mockInAppUpdater{
		installFn: func(ctx context.Context, update *InAppUpdate, onProgress func(downloaded, total int64)) error {
			close(started)
			<-ctx.Done()
			return ctx.Err()
		},
	}
	a.InAppUpdater = mock
	withLock(func() {
		a.updateCheck.Phase = updatePhaseAvailable
		a.updateCheck.PendingUpdate = &InAppUpdate{Version: "0.1.0-beta.10"}
		a.updateCheck.LatestVersion = "0.1.0-beta.10"
		a.StartInAppUpdate()
	})
	<-started
	withLock(func() { a.CancelInAppUpdate() })
	waitFor(func() bool { return a.updateCheck.effectivePhase() == updatePhaseAvailable })
	if a.updateCheck.Error != "" {
		t.Fatalf("expected empty error after user cancel, got %q", a.updateCheck.Error)
	}

	// Sanitized install error (must not leak URL or local path)
	mock.installFn = func(ctx context.Context, update *InAppUpdate, onProgress func(downloaded, total int64)) error {
		return errors.New("ed25519 signature verification failed for /Applications/.Memlane.app.update-xyz from https://github.com/zwhu/memlane/releases/download/v0.1.0-beta.10/archive.tar.gz")
	}
	withLock(func() { a.StartInAppUpdate() })
	waitFor(func() bool { return a.updateCheck.effectivePhase() == updatePhaseAvailable && a.updateCheck.Error != "" })
	if !strings.Contains(a.updateCheck.Error, "签名或完整性校验未通过") {
		t.Fatalf("expected sanitized signature error, got %q", a.updateCheck.Error)
	}
	if strings.Contains(a.updateCheck.Error, "/Applications") || strings.Contains(a.updateCheck.Error, "https://") {
		t.Fatalf("install error leaked path or URL: %q", a.updateCheck.Error)
	}
}

func TestPendingUpdateReceiptTCCNoticeAndConsumeDelete(t *testing.T) {
	dir := t.TempDir()
	stateFile := filepath.Join(dir, "client-state.json")
	receiptPath := filepath.Join(dir, updates.PendingUpdateReceiptFile)

	// 1. Failed update (running AppVersion, target beta.99) -> consumes receipt and surfaces TCC banner.
	if err := updates.WritePendingUpdateReceipt(receiptPath, updates.PendingUpdateReceipt{
		FromVersion:       AppVersion,
		TargetVersion:     "0.1.0-beta.99",
		RelaunchRequested: true,
	}); err != nil {
		t.Fatalf("write receipt: %v", err)
	}

	a := New(Config{ClientStateFile: stateFile}, nil)
	a.settingsController.SetInitialSetupForHost(false)
	var openedURL string
	a.OpenExternalURL = func(raw string) error {
		openedURL = raw
		return nil
	}

	if _, err := os.Stat(receiptPath); !os.IsNotExist(err) {
		t.Fatalf("expected pending-update.json to be deleted on startup, stat err=%v", err)
	}
	if !strings.Contains(a.updateCheck.PendingFailedNotice, "系统设置 › 隐私与安全性 › App 管理") {
		t.Fatalf("expected macOS App Management TCC guidance, got %q", a.updateCheck.PendingFailedNotice)
	}

	tt := ui.NewTester(a.View, 1200, 820)
	tt.Frame()
	if !tt.HasText("自动更新未能完成（目标版本 v0.1.0-beta.99）") {
		t.Fatalf("expected TCC failure banner in App.View, texts=%v", tt.Texts())
	}
	clickProjectUI(t, tt, "前往下载页面")
	if openedURL != "https://github.com/zwhu/memlane/releases/tag/v0.1.0-beta.99" {
		t.Fatalf("expected download URL for failed target version, got %q", openedURL)
	}
	clickProjectUI(t, tt, "知道了")
	tt.Frame()
	if tt.HasText("自动更新未能完成（目标版本 v0.1.0-beta.99）") {
		t.Fatal("expected top TCC banner to hide after clicking 知道了")
	}

	// 2. Successful update (running beta.9, target beta.9) -> consumes receipt with no failure notice.
	if err := updates.WritePendingUpdateReceipt(receiptPath, updates.PendingUpdateReceipt{
		FromVersion:       "0.1.0-beta.8",
		TargetVersion:     AppVersion,
		RelaunchRequested: true,
	}); err != nil {
		t.Fatalf("write success receipt: %v", err)
	}
	aOK := New(Config{ClientStateFile: stateFile}, nil)
	if aOK.updateCheck.PendingFailedNotice != "" {
		t.Fatalf("expected no failure notice when upgraded to target version, got %q", aOK.updateCheck.PendingFailedNotice)
	}
	if _, err := os.Stat(receiptPath); !os.IsNotExist(err) {
		t.Fatalf("expected success receipt to be deleted on startup, stat err=%v", err)
	}
}

func TestRequestInAppRelaunchGuardsPendingWorkAndHistoryImport(t *testing.T) {
	a, _, _ := newUpdateTestApp(t, filepath.Join(t.TempDir(), "client-state.json"))
	mock := &mockInAppUpdater{}
	a.InAppUpdater = mock
	a.updateCheck.Phase = updatePhaseStagedReady
	a.updateCheck.StagedVersion = "0.1.0-beta.10"

	// Guard 1: HasPendingUserWork() blocks immediate relaunch and opens confirmation dialog.
	a.userProfiles.Draft = "unsaved draft"
	a.RequestInAppRelaunch()
	if !a.updateCheck.RelaunchConfirmOpen || mock.relaunchCalls.Load() != 0 {
		t.Fatalf("expected confirmation dialog for pending user work, open=%v relaunches=%d", a.updateCheck.RelaunchConfirmOpen, mock.relaunchCalls.Load())
	}
	a.CancelInAppRelaunch()
	if a.updateCheck.RelaunchConfirmOpen || mock.relaunchCalls.Load() != 0 {
		t.Fatal("expected cancel to close dialog without relaunching")
	}
	a.userProfiles.Draft = ""

	// Guard 2: Active history_import run blocks immediate relaunch and opens confirmation dialog.
	if a.access.HistoryImports == nil {
		a.access.HistoryImports = make(map[string]*settings.ProjectHistoryImportState)
	}
	a.access.HistoryImports["proj-1"] = &settings.ProjectHistoryImportState{
		ProjectID: "proj-1",
		ActiveRun: &wire.HistoryImportRunSummary{RunID: "run-1", Status: "running"},
	}
	a.RequestInAppRelaunch()
	if !a.updateCheck.RelaunchConfirmOpen || mock.relaunchCalls.Load() != 0 {
		t.Fatalf("expected confirmation dialog for active history_import, open=%v relaunches=%d", a.updateCheck.RelaunchConfirmOpen, mock.relaunchCalls.Load())
	}
	if !strings.Contains(a.updateCheck.RelaunchConfirmMsg, "历史会话导入") {
		t.Fatalf("expected history import warning message, got %q", a.updateCheck.RelaunchConfirmMsg)
	}

	// Confirming dialog proceeds to Relaunch().
	tt := ui.NewTester(a.View, 1200, 820)
	tt.Frame()
	if !tt.HasText("确认重启并应用更新？") {
		t.Fatalf("expected relaunch confirm dialog in App.View, texts=%v", tt.Texts())
	}
	clickProjectUI(t, tt, "仍然重启生效")
	if mock.relaunchCalls.Load() != 1 || a.updateCheck.effectivePhase() != updatePhaseApplying {
		t.Fatalf("expected Relaunch() after confirm, calls=%d phase=%q", mock.relaunchCalls.Load(), a.updateCheck.effectivePhase())
	}
}

func TestCaptureInAppUpdaterScreenshots(t *testing.T) {
	outDir := os.Getenv("MEMLANE_CAPTURE_UI_DIR")
	if outDir == "" {
		t.Skip("set MEMLANE_CAPTURE_UI_DIR to capture in-app updater screenshots")
	}
	if err := os.MkdirAll(outDir, 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", outDir, err)
	}

	save := func(name string, dark bool, render func(c *ui.Context), w, h int) {
		tt := ui.NewTester(render, w, h)
		tt.SetScale(2)
		tt.SetDark(dark)
		tt.SetPreferences(ui.Preferences{ReduceMotion: true})
		tt.Frame()
		tt.Frame()
		path := filepath.Join(outDir, name)
		f, err := os.Create(path)
		if err != nil {
			t.Fatalf("create %s: %v", path, err)
		}
		if err := png.Encode(f, tt.Image()); err != nil {
			_ = f.Close()
			t.Fatalf("encode %s: %v", path, err)
		}
		if err := f.Close(); err != nil {
			t.Fatalf("close %s: %v", path, err)
		}
	}

	states := []struct {
		name  string
		setup func(a *App)
	}{
		{
			name: "updater-available",
			setup: func(a *App) {
				a.updateCheck.Phase = updatePhaseAvailable
				a.updateCheck.HasUpdate = true
				a.updateCheck.LatestVersion = "0.1.0-beta.10"
			},
		},
		{
			name: "updater-downloading",
			setup: func(a *App) {
				a.updateCheck.Phase = updatePhaseDownloading
				a.updateCheck.HasUpdate = true
				a.updateCheck.LatestVersion = "0.1.0-beta.10"
				a.updateCheck.DownloadedBytes = 12 * 1024 * 1024
				a.updateCheck.TotalBytes = 24 * 1024 * 1024
			},
		},
		{
			name: "updater-staged-ready",
			setup: func(a *App) {
				a.updateCheck.Phase = updatePhaseStagedReady
				a.updateCheck.HasUpdate = true
				a.updateCheck.StagedVersion = "0.1.0-beta.10"
				a.updateCheck.LatestVersion = "0.1.0-beta.10"
			},
		},
		{
			name: "updater-tcc-banner",
			setup: func(a *App) {
				a.updateCheck.PendingFailedVersion = "0.1.0-beta.10"
				a.updateCheck.PendingFailedNotice = pendingUpdateTCCGuidance
			},
		},
	}

	for _, st := range states {
		for _, mode := range []struct {
			suffix string
			dark   bool
		}{{"light", false}, {"dark", true}} {
			a := New(Config{}, nil)
			a.settingsController.SetInitialSetupForHost(false)
			a.page = "设置"
			a.access.SettingsSection = "通用"
			st.setup(a)
			save(st.name+"-"+mode.suffix+".png", mode.dark, a.View, 1200, 820)
		}
	}
}

func TestSetCurrentVersionReevaluatesConsumedReceiptBidirectionally(t *testing.T) {
	dir := t.TempDir()
	stateFile := filepath.Join(dir, "client-state.json")
	receiptPath := filepath.Join(dir, updates.PendingUpdateReceiptFile)

	// Receipt targets compile-time AppVersion, so New() initially treats it as satisfied.
	if err := updates.WritePendingUpdateReceipt(receiptPath, updates.PendingUpdateReceipt{
		FromVersion:       "0.1.0-beta.8",
		TargetVersion:     AppVersion,
		RelaunchRequested: true,
	}); err != nil {
		t.Fatalf("write receipt: %v", err)
	}

	a := New(Config{ClientStateFile: stateFile}, nil)
	if a.updateCheck.PendingFailedNotice != "" {
		t.Fatalf("expected no notice before SetCurrentVersion, got %q", a.updateCheck.PendingFailedNotice)
	}

	// Real runtime version (e.g. mygo.App.Version()) is older than TargetVersion -> must surface TCC notice.
	a.SetCurrentVersion("0.1.0-beta.8")
	if a.updateCheck.PendingFailedVersion != AppVersion || !strings.Contains(a.updateCheck.PendingFailedNotice, "App 管理") {
		t.Fatalf("expected TCC notice after SetCurrentVersion(0.1.0-beta.8), version=%q notice=%q",
			a.updateCheck.PendingFailedVersion, a.updateCheck.PendingFailedNotice)
	}

	// Setting version >= TargetVersion clears the notice again.
	a.SetCurrentVersion(AppVersion)
	if a.updateCheck.PendingFailedVersion != "" || a.updateCheck.PendingFailedNotice != "" {
		t.Fatalf("expected notice cleared after SetCurrentVersion(%s), version=%q notice=%q",
			AppVersion, a.updateCheck.PendingFailedVersion, a.updateCheck.PendingFailedNotice)
	}
}

func TestCheckForUpdatesUsesFreshFallbackContextAfterInAppTimeout(t *testing.T) {
	prevTimeout := inAppCheckTimeout
	inAppCheckTimeout = 40 * time.Millisecond
	t.Cleanup(func() { inAppCheckTimeout = prevTimeout })

	var apiHits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		apiHits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode([]githubReleaseRecord{
			{
				TagName:    "v0.1.0-beta.11",
				Name:       "v0.1.0-beta.11",
				HTMLURL:    "https://github.com/zwhu/memlane/releases/tag/v0.1.0-beta.11",
				Prerelease: true,
			},
		})
	}))
	defer srv.Close()

	a, withLock, wait := newUpdateTestApp(t, filepath.Join(t.TempDir(), "client-state.json"))
	a.updateCheck.apiURL = srv.URL + "/repos/zwhu/memlane/releases"
	a.InAppUpdater = &mockInAppUpdater{
		checkFn: func(ctx context.Context) (*InAppUpdate, error) {
			<-ctx.Done()
			return nil, ctx.Err()
		},
	}

	withLock(func() { a.CheckForUpdates() })
	wait(func() bool { return !a.updateCheck.Checking })

	withLock(func() {
		if a.updateCheck.Phase != updatePhaseAvailableManual {
			t.Fatalf("expected fallback to available_manual after in-app timeout, got phase=%q err=%q", a.updateCheck.Phase, a.updateCheck.Error)
		}
		if a.updateCheck.LatestVersion != "v0.1.0-beta.11" {
			t.Fatalf("expected fallback version v0.1.0-beta.11, got %q", a.updateCheck.LatestVersion)
		}
	})
	if apiHits.Load() < 1 {
		t.Fatalf("expected fallback to hit API with a fresh live context, hits=%d", apiHits.Load())
	}
}
