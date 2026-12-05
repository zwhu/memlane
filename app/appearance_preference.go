package app

import (
	"encoding/json"
	kitui "github.com/zwhu/memlane/kit/ui"
	"strings"

	"github.com/egoist/mygo/ui"
)

const (
	appearanceSystem = "system"
	appearanceLight  = "light"
	appearanceDark   = "dark"
)

var (
	appearanceModes = []string{appearanceSystem, appearanceLight, appearanceDark}
	v4IconSun       = kitui.IconSVG(`<circle cx="10" cy="10" r="3.5"/><path d="M10 2.5v2M10 15.5v2M2.5 10h2M15.5 10h2M4.7 4.7l1.4 1.4M13.9 13.9l1.4 1.4M4.7 15.3l1.4-1.4M13.9 6.1l1.4-1.4"/>`)
	v4IconMoon      = kitui.IconSVG(`<path d="M15.75 11.75A6.25 6.25 0 0 1 8.25 4.25a6.25 6.25 0 1 0 7.5 7.5z"/>`)
)

type appearancePreferenceFile struct {
	Version    int    `json:"version"`
	Appearance string `json:"appearance"`
}

type appearanceState struct {
	mode, path string
	loaded     bool
}

func normalizeAppearanceMode(mode string) string {
	switch strings.ToLower(strings.TrimSpace(mode)) {
	case appearanceLight:
		return appearanceLight
	case appearanceDark:
		return appearanceDark
	default:
		return appearanceSystem
	}
}

func appearanceModeIndex(mode string) int {
	switch normalizeAppearanceMode(mode) {
	case appearanceLight:
		return 1
	case appearanceDark:
		return 2
	default:
		return 0
	}
}

func (a *App) appearancePreferencePath() (string, error) {
	return a.clientStateSiblingPath("appearance-preference.json", "外观设置存储位置不可用")
}

func readAppearancePreference(path string) string {
	payload, ok := readPrivateJSONFile[appearancePreferenceFile](path)
	if !ok || payload.Version != 1 {
		return appearanceSystem
	}
	return normalizeAppearanceMode(payload.Appearance)
}

func (a *App) AppearancePreference() string {
	path, _ := a.appearancePreferencePath()
	if !a.appearance.loaded || a.appearance.path != path {
		a.appearance = appearanceState{mode: readAppearancePreference(path), path: path, loaded: true}
	}
	return normalizeAppearanceMode(a.appearance.mode)
}

func (a *App) setAppearancePreference(mode string) {
	mode = normalizeAppearanceMode(mode)
	path, err := a.appearancePreferencePath()
	a.appearance = appearanceState{mode: mode, path: path, loaded: true}
	if err == nil && path != "" {
		if b, marshalErr := json.Marshal(appearancePreferenceFile{Version: 1, Appearance: mode}); marshalErr == nil {
			_ = writePrivateJSONFile(path, b)
		}
	}
	if a.ApplyAppearanceSource != nil {
		a.ApplyAppearanceSource(mode)
	}
}

func (a *App) effectiveDark(windowDark bool) bool {
	switch a.AppearancePreference() {
	case appearanceLight:
		return false
	case appearanceDark:
		return true
	default:
		return windowDark
	}
}

func (a *App) sidebarAppearanceButton(c *ui.Context) {
	mode := a.AppearancePreference()
	icon, nextMode, tip := v4IconMoon, appearanceDark, "切换到深色模式（右键可选跟随系统）"
	if tok.Dark {
		icon, nextMode, tip = v4IconSun, appearanceLight, "切换到浅色模式（右键可选跟随系统）"
	}
	btn := ui.ButtonBase(c.Key("sidebar-appearance-toggle")).Role(ui.RoleButton).Label("外观模式").
		Cursor(ui.CursorPointer).Size(26, 26).Radius(radiusSmall).BorderWidth(0).
		AlignItems(ui.Center).Justify(ui.Center).Shrink(0).Tooltip(tip)
	btn.Background(kitui.HoverColor(btn, "app-toggle-bg", ui.Transparent, tok.Hover))
	kitui.ButtonPress(btn, 0.92)
	icoColor := tok.Text3
	if btn.Hovered() {
		icoColor = tok.Text1
	}
	btn.Children(func() { ui.Icon(c, icon).FontSize(15).TextColor(icoColor) }).OnClick(func() {
		a.setAppearancePreference(nextMode)
	}).ContextMenu(func(m *ui.Menu) {
		for _, opt := range []struct{ label, mode string }{{"跟随系统", appearanceSystem}, {"浅色", appearanceLight}, {"深色", appearanceDark}} {
			if m.Item(opt.label).Checked(mode == opt.mode).Chosen() {
				a.setAppearancePreference(opt.mode)
			}
		}
	})
}
