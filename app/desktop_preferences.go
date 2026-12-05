package app

import (
	"encoding/json"
	"fmt"
	kitui "github.com/zwhu/memlane/kit/ui"
	"os"
	"path/filepath"
	"strings"

	"github.com/egoist/mygo/ui"
)

type desktopPreferencesFile struct {
	Version         int  `json:"version"`
	KeepAliveOnQuit bool `json:"keep_alive_on_quit"`
}

type desktopPreferencesState struct {
	loginRefreshSeq               uint64
	KeepAliveOnQuit, OpenAtLogin  bool
	LoginError, Path              string
	LoginSynced, Loaded, TrayDark bool
	ForceQuitOpen                 bool
}

func (a *App) clientStateSiblingPath(filename, errMsg string) (string, error) {
	base := a.Config.ClientStateFile
	if base == "" {
		base = a.Config.ConfigFile
	}
	if base == "" {
		return "", fmt.Errorf("%s", errMsg)
	}
	return filepath.Join(filepath.Dir(base), filename), nil
}

func readPrivateJSONFile[T any](path string) (T, bool) {
	var zero T
	if path == "" {
		return zero, false
	}
	if info, err := os.Lstat(path); err == nil && info.Mode()&os.ModeSymlink != 0 {
		return zero, false
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return zero, false
	}
	var payload T
	if json.Unmarshal(b, &payload) != nil {
		return zero, false
	}
	return payload, true
}

func (a *App) desktopPreferencesPath() (string, error) {
	return a.clientStateSiblingPath("desktop-preferences.json", "桌面端运行设置存储位置不可用")
}

func readDesktopPreferences(path string) bool {
	payload, ok := readPrivateJSONFile[desktopPreferencesFile](path)
	if !ok || payload.Version != 1 {
		return true
	}
	return payload.KeepAliveOnQuit
}

func writeDesktopPreferencesAtomic(path string, b []byte) error {
	if path == "" {
		return fmt.Errorf("桌面端运行设置存储位置不可用")
	}
	return writePrivateJSONFile(path, b)
}

func (a *App) initDesktopPreferences() {
	path, _ := a.desktopPreferencesPath()
	a.desktopPrefs = desktopPreferencesState{KeepAliveOnQuit: readDesktopPreferences(path), Path: path, Loaded: true}
}

func (a *App) KeepAliveOnQuit() bool {
	return !a.desktopPrefs.Loaded || a.desktopPrefs.KeepAliveOnQuit
}

func (a *App) SetKeepAliveOnQuit(keepAlive bool) {
	path, err := a.desktopPreferencesPath()
	a.desktopPrefs.KeepAliveOnQuit, a.desktopPrefs.Path, a.desktopPrefs.Loaded = keepAlive, path, true
	if err == nil && path != "" {
		if b, marshalErr := json.Marshal(desktopPreferencesFile{Version: 1, KeepAliveOnQuit: keepAlive}); marshalErr == nil {
			_ = writeDesktopPreferencesAtomic(path, b)
		}
	}
}

func (a *App) RefreshOpenAtLogin() {
	a.desktopPrefs.loginRefreshSeq++
	if a.ReadOpenAtLoginFn != nil {
		a.desktopPrefs.OpenAtLogin, a.desktopPrefs.LoginSynced = a.ReadOpenAtLoginFn(), true
	}
}

func (a *App) RefreshOpenAtLoginAsync() {
	read, update := a.ReadOpenAtLoginFn, a.Update
	if read == nil {
		return
	}
	if update == nil {
		a.RefreshOpenAtLogin()
		return
	}
	a.desktopPrefs.loginRefreshSeq++
	seq := a.desktopPrefs.loginRefreshSeq
	go func() {
		enabled := read()
		update(func() {
			if a.desktopPrefs.loginRefreshSeq == seq {
				a.desktopPrefs.OpenAtLogin, a.desktopPrefs.LoginSynced = enabled, true
			}
		})
	}()
}

func (a *App) OpenAtLogin() bool {
	if a.Update == nil && !a.desktopPrefs.LoginSynced && a.ReadOpenAtLoginFn != nil {
		a.RefreshOpenAtLogin()
	}
	return a.desktopPrefs.OpenAtLogin
}

func (a *App) ToggleOpenAtLogin(enable bool) {
	prev := a.OpenAtLogin()
	a.desktopPrefs.loginRefreshSeq++
	if a.SetOpenAtLoginFn == nil {
		a.desktopPrefs.OpenAtLogin, a.desktopPrefs.LoginError = prev, ""
		if enable {
			a.desktopPrefs.OpenAtLogin = false
			a.desktopPrefs.LoginError = "当前运行模式不支持系统登录项（仅 macOS .app 安装包支持），已保持关闭。"
		}
		return
	}
	if err := a.SetOpenAtLoginFn(enable); err != nil {
		if a.ReadOpenAtLoginFn != nil {
			a.desktopPrefs.OpenAtLogin, a.desktopPrefs.LoginSynced = a.ReadOpenAtLoginFn(), true
		} else {
			a.desktopPrefs.OpenAtLogin = prev
		}
		if enable && a.desktopPrefs.OpenAtLogin {
			a.desktopPrefs.OpenAtLogin = false
		}
		detail := strings.TrimSpace(err.Error())
		switch {
		case enable && detail != "":
			a.desktopPrefs.LoginError = fmt.Sprintf("未能开启登录时静默启动（%s），当前保持关闭。", detail)
		case enable:
			a.desktopPrefs.LoginError = "未能开启登录时静默启动，当前运行模式可能受 macOS 登录项限制，已保持关闭。"
		case detail != "":
			a.desktopPrefs.LoginError = fmt.Sprintf("未能关闭登录时静默启动（%s）。", detail)
		default:
			a.desktopPrefs.LoginError = "未能更新系统登录项状态。"
		}
		return
	}
	a.desktopPrefs.LoginError = ""
	if a.ReadOpenAtLoginFn != nil {
		a.desktopPrefs.OpenAtLogin = a.ReadOpenAtLoginFn()
	} else {
		a.desktopPrefs.OpenAtLogin = enable
	}
	a.desktopPrefs.LoginSynced = true
}

func (a *App) QuitApp(stopServices bool) {
	if a.QuitAppFn != nil {
		a.QuitAppFn(stopServices)
	}
}

func (a *App) requestQuit(stopServices bool) {
	if a.HideTrayFlyoutFn != nil {
		a.HideTrayFlyoutFn()
	}
	a.QuitApp(stopServices)
}

func (a *App) openForceQuitConfirm() {
	a.showWindowFromTray()
	a.desktopPrefs.ForceQuitOpen = true
}

func (a *App) forceQuitConfirmDialog(c *ui.Context) {
	kitui.Dialog(c, &tok.Tokens, &a.desktopPrefs.ForceQuitOpen, kitui.DialogOptions{
		Key: "force-quit-confirm", Title: "彻底停止并退出 Memlane？", Width: kitui.DialogSmall,
		Danger: true, ConfirmText: "彻底停止并退出", CancelText: "取消",
		Hint: "危险操作不响应回车，请手动点击确认",
		Body: func() {
			homeText(c, "将停止本地原生记忆引擎、接入网关与 Agent 模型代理，正在进行的后台提炼任务会被中断。", homeBody).TextColor(tok.Text1).LineHeight(1.6)
			homeText(c, "已采集的记忆与原始记录保留在本地存储中，下次打开应用时可重新启动服务。", homeMeta).LineHeight(1.5)
		},
		OnConfirm: func() {
			a.desktopPrefs.ForceQuitOpen = false
			a.QuitApp(true)
		},
	})
}
