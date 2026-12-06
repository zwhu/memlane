package app

import (
	"sync"

	"github.com/egoist/mygo"
	// MyGo 自带菜单/对话框文案的简体中文翻译；不链接则「编辑」「窗口」等角色菜单仍退回英文。
	_ "github.com/egoist/mygo/locales/zh-Hans"
)

// appLanguage 是 Memlane 唯一的界面语言。macOS 菜单栏里 Role 菜单（编辑 / 窗口 / 应用菜单）与
// 系统对话框按钮的文案来自 MyGo SDK 的 locale，自定义菜单（文件）则是应用自带中文；
// 若不声明应用语言，SDK 会退回英文，造成「文件」与 Edit/Window 中英混排。
const appLanguage = "zh-Hans"

var appLanguageOnce sync.Once

// ensureAppLanguage 声明应用语言为简体中文，让 SDK 角色菜单与应用自带菜单保持同一语言。幂等。
func ensureAppLanguage() {
	appLanguageOnce.Do(func() { mygo.App.SetLanguages(appLanguage) })
}
