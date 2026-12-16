package main

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"log"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/egoist/mygo"
	"github.com/egoist/mygo/ui"
	"github.com/zwhu/memlane/app"
	"github.com/zwhu/memlane/core/domain"
	"github.com/zwhu/memlane/internal/bootstrap"
	"github.com/zwhu/memlane/kit/daemon"
)

const appInstanceLockFilename = ".app-instance.lock"

type appInstanceLock struct {
	mu    sync.Mutex
	files []*os.File
}

func lockSingleInstanceFile(lockPath string) (_ *os.File, acquired bool, err error) {
	info, err := os.Lstat(lockPath)
	switch {
	case err == nil && !info.Mode().IsRegular():
		return nil, false, errors.New("app instance lock must be a regular file")
	case err != nil && !errors.Is(err, os.ErrNotExist):
		return nil, false, err
	}
	file, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR|syscall.O_NOFOLLOW, 0o600)
	if err != nil {
		return nil, false, err
	}
	defer func() {
		if !acquired {
			_ = file.Close()
		}
	}()
	info, err = file.Stat()
	if err != nil {
		return nil, false, err
	}
	if !info.Mode().IsRegular() || multipleLinks(info) {
		return nil, false, errors.New("app instance lock must be a regular file with a single link")
	}
	if err := file.Chmod(0o600); err != nil {
		return nil, false, err
	}
	switch err := daemon.Flock(file, syscall.LOCK_EX|syscall.LOCK_NB); {
	case err == nil:
		return file, true, nil
	case errors.Is(err, syscall.EWOULDBLOCK), errors.Is(err, syscall.EAGAIN):
		return nil, false, nil
	default:
		return nil, false, err
	}
}

func canonicalPathForLockKey(path string) string {
	if canonical, err := domain.CanonicalStorePath(path); err == nil {
		return canonical
	}
	if abs, err := filepath.Abs(path); err == nil {
		return abs
	}
	return filepath.Clean(path)
}

// The config-scoped lock and default store parent lock cover first install.
// Once the store exists, the store lock also covers entrypoints with different configs.
func acquireAppInstanceLock(configuration, storeRoot string) (_ *appInstanceLock, acquired bool, err error) {
	storeRoot = strings.TrimSpace(storeRoot)
	if storeRoot == "" {
		return nil, true, nil
	}
	key := canonicalPathForLockKey(storeRoot)
	lock := &appInstanceLock{}
	defer func() {
		if !acquired {
			_ = lock.Release()
		}
	}()
	take := func(path string) (bool, error) {
		file, ok, err := lockSingleInstanceFile(path)
		if ok {
			lock.files = append(lock.files, file)
		}
		return ok, err
	}
	if configuration = strings.TrimSpace(configuration); configuration != "" {
		dir := filepath.Dir(configuration)
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return nil, false, err
		}
		dir, err := filepath.EvalSymlinks(dir)
		if err != nil {
			return nil, false, err
		}
		sum := sha256.Sum256([]byte(key))
		if ok, err := take(filepath.Join(dir, ".app-instance-"+hex.EncodeToString(sum[:8])+".lock")); !ok {
			return nil, false, err
		}
	}
	parent, err := bootstrap.PrepareDefaultStoreParent(key)
	if err != nil {
		return nil, false, err
	}
	if parent != "" {
		if ok, err := take(filepath.Join(parent, appInstanceLockFilename)); !ok {
			return nil, false, err
		}
	}
	resolved, err := filepath.EvalSymlinks(storeRoot)
	if err == nil {
		var info os.FileInfo
		info, err = os.Stat(resolved)
		if err == nil {
			if !info.IsDir() {
				return nil, false, errors.New("app instance lock store root must be a directory")
			}
			if ok, err := take(filepath.Join(resolved, appInstanceLockFilename)); !ok {
				return nil, false, err
			}
		}
	}
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, false, err
	}
	if len(lock.files) == 0 {
		return nil, true, nil
	}
	return lock, true, nil
}

func (l *appInstanceLock) Release() error {
	if l == nil {
		return nil
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	var errs []error
	for _, f := range slices.Backward(l.files) {
		errs = append(errs, daemon.Flock(f, syscall.LOCK_UN), f.Close())
	}
	l.files = nil
	return errors.Join(errs...)
}

func resolveAppStoreRoot(configuration, runtimeStoreRoot, officialData string, firstDefault bool) (string, error) {
	if strings.TrimSpace(runtimeStoreRoot) != "" {
		return runtimeStoreRoot, nil
	}
	if configuration != "" {
		if rt, err := readRuntime(configuration); err == nil && strings.TrimSpace(rt.StoreRoot) != "" {
			return rt.StoreRoot, nil
		}
	}
	if configuration == "" || strings.TrimSpace(officialData) != "" {
		return officialData, nil
	}
	if firstDefault {
		if _, err := os.Lstat(configuration); errors.Is(err, os.ErrNotExist) {
			return bootstrap.ProspectiveStoreRoot(configuration)
		}
	}
	return filepath.Dir(configuration), nil
}

func shutdownAppRuntimeOnQuit(
	ctx context.Context,
	ownsInstance bool,
	explicitConfig bool,
	configuration string,
	shutdownFirstRuntimes func(context.Context) error,
	stopExplicitOwner func(context.Context, string) error,
	shutdownExternal func(context.Context, string) error,
) error {
	if !ownsInstance {
		return nil
	}
	err := shutdownFirstRuntimes(ctx)
	if explicitConfig {
		err = errors.Join(err, stopExplicitOwner(ctx, configuration))
	} else if configuration != "" {
		err = errors.Join(err, shutdownExternal(ctx, configuration))
	}
	return err
}

// Runtime resolution errors prevent an app from acquiring locks for an invalid store.
// The desktop can render its existing configuration error UI for app config errors.
func loadAppRuntimeConfig(configuration string, firstDefault bool) (app.Config, resolvedRuntime, error, error) {
	cfg, configErr := app.LoadConfig(configuration)
	if firstDefault || configuration == "" {
		return cfg, resolvedRuntime{}, configErr, nil
	}
	rt, err := readRuntime(configuration)
	if err != nil {
		return cfg, resolvedRuntime{}, configErr, err
	}
	resolved, err := resolveRuntime(rt)
	if err != nil {
		return cfg, resolvedRuntime{}, configErr, err
	}
	cfg.ProjectControl = &app.ProjectControlConfig{URL: resolved.GatewayURL, ManagementTokenFile: rt.ManagementTokenFile}
	cfg.ServiceURL = ""
	cfg.OfficialData = resolved.CanonicalStoreRoot
	if configErr != nil && configErr.Error() == "project_control.url or service_url required" {
		configErr = nil
	}
	return cfg, resolved, configErr, nil
}

func runApp(args []string, stderr io.Writer) int {
	flags := commandFlags("app", stderr)
	config := flags.String("config", "", "runtime configuration")
	if ok, code := parseFlags(flags, args, false); !ok {
		return code
	}
	configuration := runtimeConfigPath(*config)
	firstDefault := configuration == ""
	var pathError error
	if firstDefault {
		configuration, pathError = bootstrap.DefaultRuntimeConfig()
	}
	cfg, resolved, err, resolutionErr := loadAppRuntimeConfig(configuration, firstDefault)
	if resolutionErr != nil {
		return reportError(stderr, resolutionErr)
	}
	// The default launch also uses MyGo's native second-instance activation.
	if firstDefault && !mygo.App.RequestSingleInstanceLock() {
		return 0
	}
	storeRoot, lockErr := resolveAppStoreRoot(configuration, resolved.CanonicalStoreRoot, cfg.OfficialData, firstDefault)
	if lockErr != nil {
		return reportError(stderr, lockErr)
	}
	instanceLock, acquired, lockErr := acquireAppInstanceLock(configuration, storeRoot)
	if lockErr != nil {
		return reportError(stderr, lockErr)
	}
	if !acquired {
		return 0
	}
	defer instanceLock.Release()
	defer attachAppRuntimeLog(configuration, stderr)()
	cfg.FirstInstallDefault = firstDefault
	exePath, _ := os.Executable()
	log.Printf("桌面应用启动：pid=%d exe=%s config=%s", os.Getpid(), exePath, configuration)
	diskWatcher := newDiskBinaryWatcher(exePath, configuration)
	var relaunchAfterQuit atomic.Bool
	var inAppUpdateStaged atomic.Bool
	mygo.Updater.SetPrereleases(true)
	desktop := app.New(cfg, cmp.Or(pathError, err))
	desktop.SetCurrentVersion(cmp.Or(strings.TrimSpace(mygo.App.Version()), app.AppVersion))
	mygo.Theme.SetSource(appearanceSource(configuration, desktop.AppearancePreference()))
	desktop.ApplyAppearanceSource = func(mode string) {
		mygo.Theme.SetSource(themeSourceForMode(mode))
	}
	relaunchArgs := inAppRelaunchArgs(*config, configuration)
	mygo.App.OnReady(func() {
		openDesktop(desktop, configuration, firstDefault, instanceLock != nil, *config != "" || resolved.Engine == "native", diskWatcher, &relaunchAfterQuit, &inAppUpdateStaged, relaunchArgs)
	})
	runErr := mygo.App.Run()
	_ = instanceLock.Release()
	if shouldSpawnDiskRelaunch(runErr, &relaunchAfterQuit, &inAppUpdateStaged, diskWatcher) {
		log.Printf("旧版应用已退出，正在拉起磁盘新版应用：path=%s", diskWatcher.Path())
		if err := spawnRelaunchedApp(diskWatcher.Path(), configuration, args); err != nil {
			log.Printf("自重启新版应用失败：%v", err)
		}
	}
	return reportError(stderr, runErr)
}

func openDesktop(desktop *app.App, configuration string, firstDefault, ownsInstance, explicitConfig bool, diskWatcher *diskBinaryWatcher, relaunchAfterQuit, inAppUpdateStaged *atomic.Bool, relaunchArgs []string) {
	win := mygo.NewWindow(mygo.WindowOptions{
		Title:         "Memlane",
		Width:         1200,
		Height:        820,
		MinWidth:      1200,
		MinHeight:     820,
		Hidden:        true,
		TitleBarStyle: mygo.TitleBarHidden,
		Vibrancy:      mygo.VibrancySidebar,
		Content:       ui.View(desktop.View),
	})

	stopPolling := func() {
		desktop.StopTrayBackgroundPolling()
		desktop.StopForegroundPolling()
	}
	quitCoord := newQuitCoordinator(
		desktop.KeepAliveOnQuit,
		func(ctx context.Context) error {
			stopPolling()
			return shutdownAppRuntimeOnQuit(
				ctx,
				ownsInstance,
				explicitConfig,
				configuration,
				bootstrap.ShutdownAllFirstRuntimes,
				func(stopCtx context.Context, cfgPath string) error {
					rt, loadErr := readRuntime(cfgPath)
					if loadErr != nil {
						return loadErr
					}
					return stopOwner(stopCtx, rt)
				},
				bootstrap.ShutdownExternalRuntime,
			)
		},
		mygo.App.Quit,
		defaultShutdownTimeout,
		log.Printf,
	)
	mygo.App.OnBeforeQuit(func(e *mygo.QuitEvent) {
		quitCoord.HandleBeforeQuit(e.PreventDefault)
	})
	mygo.App.OnQuitCanceled(func() {
		handleAppQuitCanceled(quitCoord, desktop)
	})
	hideOnClose := func(window *mygo.Window) {
		window.OnClose(func(event *mygo.CloseEvent) {
			if !quitCoord.IsQuitting() {
				event.PreventDefault()
				window.Hide()
			}
		})
	}

	initialIcon, initialTemplate, initialTip := desktop.TrayIconState()
	tray, trayErr := mygo.NewTray(mygo.TrayOptions{
		ID:             "memlane-tray",
		Icon:           initialIcon,
		IconIsTemplate: initialTemplate,
		ToolTip:        initialTip,
	})
	if trayErr != nil {
		log.Printf("菜单栏状态图标不可用：%v", trayErr)
	}
	mygo.App.OnWillQuit(func(*mygo.QuitEvent) {
		stopPolling()
		if tray != nil {
			tray.Destroy()
		}
	})

	var flyout *mygo.Window
	var flyoutHeight int
	lastIcon, lastTemplate, lastTip := initialIcon, initialTemplate, initialTip
	if tray != nil {
		desktop.SetTrayDark(tray.Dark())
	}
	ensureFlyout := func() *mygo.Window {
		if flyout != nil && !flyout.IsDestroyed() {
			return flyout
		}
		flyoutHeight = desktop.TrayFlyoutHeight()
		flyout = mygo.NewFlyout(mygo.FlyoutOptions{
			Tray:         tray,
			Placement:    mygo.PlacementBottom,
			Gap:          4,
			Width:        app.TrayFlyoutWidth,
			Height:       flyoutHeight,
			Focusable:    true,
			Shadow:       true,
			CornerRadius: 10,
			Hidden:       true,
			Content:      ui.View(desktop.TrayFlyoutView),
		})
		hideOnClose(flyout)
		return flyout
	}

	syncTrayIcon := func() {
		if tray == nil {
			return
		}
		pngBytes, isTemplate, tip := desktop.TrayIconState()
		if !bytes.Equal(pngBytes, lastIcon) || isTemplate != lastTemplate {
			if err := tray.SetIcon(pngBytes, isTemplate); err == nil {
				lastIcon = pngBytes
				lastTemplate = isTemplate
			} else {
				log.Printf("更新菜单栏图标失败：%v", err)
			}
		}
		if tip != lastTip {
			tray.SetToolTip(tip)
			lastTip = tip
		}
	}

	inAppUpdater := newMyGoInAppUpdater(mygoInAppUpdaterConfig{
		inAppUpdateStaged:         inAppUpdateStaged,
		relaunchAfterQuit:         relaunchAfterQuit,
		prepareRelaunchKeepDaemon: quitCoord.PrepareRelaunchKeepDaemon,
		relaunchArgs:              relaunchArgs,
		logf:                      log.Printf,
	})
	desktop.InAppUpdater = inAppUpdater

	diskUpdate := &diskUpdateCoordinator{
		watcher:           diskWatcher,
		relaunchAfterQuit: relaunchAfterQuit,
		inAppUpdateStaged: inAppUpdateStaged,
		inAppRelaunch:     desktop.RequestInAppRelaunch,
		updateUI:          func(fn func()) { desktop.Update(fn) },
		setPending:        desktop.SetDiskUpdatePending,
		requestQuit:       quitCoord.RequestQuit,
		logf:              log.Printf,
	}
	triggerRelaunch := diskUpdate.TriggerRelaunch
	checkDiskBinaryUpdate := diskUpdate.CheckAsync

	// Revalidate reading credentials and flush withdrawn UI state before revealing a retained window.
	showMainWindow := func(action func()) {
		win.Update(func() {
			desktop.SetWindowHidden(false)
			if action != nil {
				action()
			}
		})
		win.Update(func() {
			win.Show()
			win.Focus()
		})
		checkDiskBinaryUpdate()
	}

	if tray != nil {
		syncTrayIcon()
		tray.OnClick(func() {
			desktop.SetTrayDark(tray.Dark())
			syncTrayIcon()
			f := ensureFlyout()
			if f.IsVisible() {
				f.Hide()
				return
			}
			desktop.RefreshOpenAtLoginAsync()
			desktop.RefreshForTrayClick()
			// Re-anchor against the live clicked tray icon bounds (handles
			// initial layout, icon shifts, and multi-monitor menu bars).
			flyoutHeight = desktop.TrayFlyoutHeight()
			f.SetSize(app.TrayFlyoutWidth, flyoutHeight)
			f.Update(func() {})
			f.Show()
		})
		tray.OnAppearanceChange(func() {
			desktop.SetTrayDark(tray.Dark())
			syncTrayIcon()
			if flyout != nil && !flyout.IsDestroyed() && flyout.IsVisible() {
				flyout.Update(func() {})
			}
		})
	}

	desktop.Update = func(fn func()) {
		win.Update(func() {
			if fn != nil {
				fn()
			}
			syncTrayIcon()
			if flyout != nil && !flyout.IsDestroyed() && flyout.IsVisible() {
				if h := desktop.TrayFlyoutHeight(); h != flyoutHeight {
					flyoutHeight = h
					flyout.SetSize(app.TrayFlyoutWidth, h)
				}
				flyout.Update(func() {})
			}
		})
	}
	desktop.ShowMainWindowFn = func() { showMainWindow(nil) }
	desktop.OpenGlobalSearchFn = func() { showMainWindow(desktop.OpenSearch) }
	desktop.HideTrayFlyoutFn = func() {
		if flyout != nil && !flyout.IsDestroyed() {
			flyout.Hide()
		}
	}
	desktop.SyncTrayIconFn = syncTrayIcon
	desktop.ReadOpenAtLoginFn = mygo.App.OpenAtLogin
	desktop.SetOpenAtLoginFn = mygo.App.SetOpenAtLogin
	desktop.QuitAppFn = quitCoord.RequestQuit
	desktop.RelaunchAppFn = triggerRelaunch
	desktop.OnCheckForUpdatesFn = checkDiskBinaryUpdate

	desktop.ChooseDiagnosticPath = func() (string, error) {
		return mygo.Dialog.Save(mygo.SaveDialogOptions{Parent: win, Title: "导出安装诊断", DefaultPath: "Memlane-diagnostic.zip", ButtonLabel: "导出", Filters: []mygo.FileFilter{{Name: "ZIP", Extensions: []string{"zip"}}}})
	}
	desktop.OpenExistingAgent = mygo.Shell.OpenPath
	desktop.OpenExternalURL = mygo.Shell.OpenExternal
	desktop.ChooseProjectFolder = func() (string, error) {
		paths, err := mygo.Dialog.Open(mygo.OpenDialogOptions{Parent: win, Title: "选择源文件夹", ButtonLabel: "添加", Directory: true})
		if err != nil || len(paths) == 0 {
			return "", err
		}
		return paths[0], nil
	}
	hideOnClose(win)
	win.OnFocus(func() {
		win.Update(func() {
			desktop.SetWindowActive(true)
			desktop.OnWindowFocus()
		})
		checkDiskBinaryUpdate()
	})
	win.OnBlur(func() { win.Update(func() { desktop.SetWindowActive(false) }) })
	win.OnHide(func() { win.Update(func() { desktop.SetWindowHidden(true) }) })
	mygo.App.SetMenu(mygo.NewMenu([]*mygo.MenuItem{
		{Role: mygo.RoleAppMenu},
		{Label: "文件", Submenu: []*mygo.MenuItem{
			{Label: "搜索记忆", Accelerator: "CmdOrCtrl+K", Click: func(*mygo.MenuItem, *mygo.Window) { desktop.OpenGlobalSearchFn() }},
			{Label: "打开 Memlane", Click: func(*mygo.MenuItem, *mygo.Window) { desktop.ShowMainWindowFn() }},
			{Label: "关闭窗口", Accelerator: "CmdOrCtrl+W", Click: func(*mygo.MenuItem, *mygo.Window) { win.Close() }},
		}},
		{Role: mygo.RoleEditMenu},
		{Role: mygo.RoleWindowMenu},
	}))
	mygo.App.OnActivate(func(visible bool) {
		if !visible || !win.IsVisible() {
			desktop.ShowMainWindowFn()
		} else {
			checkDiskBinaryUpdate()
		}
	})
	if firstDefault {
		mygo.App.OnSecondInstance(func(_ []string, _ string) {
			desktop.ShowMainWindowFn()
		})
	}

	if shouldStartHiddenAtLogin(mygo.App.WasOpenedAtLogin(), wasOpenedAtLoginAtReady()) {
		desktop.SetWindowHidden(true)
	} else {
		win.Show()
	}
	desktop.Start()
	desktop.StartForegroundPolling()
	if tray != nil {
		desktop.StartTrayBackgroundPolling()
	}
}

const defaultShutdownTimeout = daemon.DefaultShutdownTimeout

func newQuitCoordinator(
	keepAlive func() bool, shutdown func(context.Context) error, requestQuit func(),
	timeout time.Duration, logf func(string, ...any),
) *daemon.QuitCoordinator {
	return daemon.NewQuitCoordinator(daemon.QuitCoordinatorConfig{
		KeepAlive: keepAlive, Shutdown: shutdown, RequestQuit: requestQuit,
		ShutdownTimeout: timeout, Logf: logf,
		ShutdownErrorFormat: "停止本地后台服务失败，本地服务可能仍在运行，所有权锁可能仍被持有：%v",
		PanicErrorFormat:    "本地后台服务停服发生 panic: %v",
	})
}

func appearanceSource(configuration, saved string) mygo.ThemeSource {
	value := os.Getenv("MEMLANE_APPEARANCE")
	if value == "" && configuration != "" {
		if data, err := os.ReadFile(filepath.Join(filepath.Dir(configuration), "appearance")); err == nil {
			value = string(data)
		}
	}
	return themeSourceForMode(firstNonempty(strings.TrimSpace(value), saved))
}

func themeSourceForMode(value string) mygo.ThemeSource {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "light":
		return mygo.ThemeLight
	case "dark":
		return mygo.ThemeDark
	}
	return mygo.ThemeSystem
}

func multipleLinks(info os.FileInfo) bool {
	stat, ok := info.Sys().(*syscall.Stat_t)
	return ok && stat.Nlink > 1
}
