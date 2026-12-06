package app

import (
	"slices"
	"testing"

	"github.com/egoist/mygo"
)

// macOS 菜单栏中英混排：应用菜单「文件」是中文，而 Role 菜单（编辑/窗口）由 SDK 按应用语言出字。
// 应用必须声明简体中文为唯一语言，否则 SDK 退回英文。
func TestAppDeclaresSimplifiedChineseForMenuBar(t *testing.T) {
	ensureAppLanguage()
	ensureAppLanguage() // idempotent
	langs := mygo.App.Languages()
	require(t, slices.Equal(langs, []string{"zh-Hans"}), "app language must be zh-Hans so role menus are localized, got", langs)
}

func TestNewDeclaresAppLanguage(t *testing.T) {
	_ = New(Config{ServiceURL: "http://127.0.0.1:18999"}, nil)
	require(t, slices.Contains(mygo.App.Languages(), "zh-Hans"), mygo.App.Languages())
}
