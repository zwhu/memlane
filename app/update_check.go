package app

import (
	"cmp"
	"context"
	"net/http"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/zwhu/memlane/internal/bootstrap"
	"github.com/zwhu/memlane/internal/updates"
	kitui "github.com/zwhu/memlane/kit/ui"
)

const (
	AppVersion            = updates.AppVersion
	defaultReleasesAPIURL = updates.DefaultReleasesAPIURL
	releasesIndexURL      = updates.ReleasesIndexURL
)

type updateCheckState struct {
	Checking, Checked, HasUpdate                          bool
	LatestVersion, ReleaseURL, ReleaseName, Error, apiURL string
	CheckedAt                                             time.Time
}

type githubReleaseRecord = updates.ReleaseRecord

func compareSemver(a, b string) int { return updates.CompareSemver(a, b) }

func fetchLatestRelease(ctx context.Context, client *http.Client, apiURL, currentVersion string) (latestVersion, releaseURL, releaseName string, hasUpdate bool, err error) {
	return updates.FetchLatestRelease(ctx, client, apiURL, currentVersion)
}

// CheckForUpdates manually queries GitHub Releases (including beta prereleases) without modifying installed binaries.
func (a *App) CheckForUpdates() {
	if a.OnCheckForUpdatesFn != nil {
		a.OnCheckForUpdatesFn()
	}
	if a.updateCheck.Checking || a.Update == nil {
		return
	}
	apiURL := cmp.Or(a.updateCheck.apiURL, defaultReleasesAPIURL)
	a.updateCheck.Checking, a.updateCheck.Error = true, ""
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		transport := http.DefaultTransport.(*http.Transport).Clone()
		transport.Proxy = bootstrap.ProxyFunc(ctx)
		latest, relURL, relName, hasUpdate, err := fetchLatestRelease(ctx, &http.Client{Timeout: 10 * time.Second, Transport: transport}, apiURL, AppVersion)
		a.Update(func() {
			u := &a.updateCheck
			u.Checking, u.Checked, u.CheckedAt = false, true, time.Now()
			if err != nil {
				u.Error, u.HasUpdate = updates.UserErrorMessage(err), false
				return
			}
			u.Error, u.HasUpdate, u.LatestVersion, u.ReleaseURL, u.ReleaseName = "", hasUpdate, latest, relURL, relName
		})
	}()
}

// OpenUpdateDownloadPage opens the validated GitHub Releases page in the system browser.
func (a *App) OpenUpdateDownloadPage() {
	target := a.updateCheck.ReleaseURL
	if !updates.IsSafeReleaseURL(target) {
		target = releasesIndexURL
	}
	if a.OpenExternalURL != nil {
		if err := a.OpenExternalURL(target); err != nil {
			a.updateCheck.Error = "无法打开系统浏览器，请手动访问 GitHub Releases 页面"
		}
	}
}

func (a *App) versionUpdateSettings(c *ui.Context) {
	u := &a.updateCheck
	kitui.Group(c, &tok.Tokens, "版本与更新", "", func() {
		if u.Checking {
			kitui.Spinner(c, &tok.Tokens)
		} else if u.Checked && u.Error == "" {
			if u.HasUpdate {
				kitui.Badge(c, &tok.Tokens, "发现新版本", "accent")
			} else {
				kitui.Badge(c, &tok.Tokens, "已是最新", "ok")
			}
		}
		kitui.SmallButton(c, &tok.Tokens, "检查更新", kitui.IconRefresh, a.CheckForUpdates).Disabled(u.Checking)
		if u.HasUpdate {
			kitui.SmallPrimaryButton(c, &tok.Tokens, "前往下载页面", a.OpenUpdateDownloadPage)
		} else {
			kitui.SmallButton(c, &tok.Tokens, "查看发布页", nil, a.OpenUpdateDownloadPage)
		}
	}, func() {
		desc, valCol := "仅在点击「检查更新」时向 GitHub Releases 查询新版信息（含公测预发布版本）", tok.Text2
		if u.Checking {
			desc = "正在向 GitHub Releases 查询最新版本…"
		} else if u.HasUpdate {
			desc, valCol = "发现可用新版本 "+updates.FormatDisplayVersion(u.LatestVersion)+"，可点击「前往下载页面」下载安装包", tok.Accent
		} else if u.Checked && u.Error == "" {
			desc = "当前已是最新版本（" + u.CheckedAt.Format("15:04:05") + " 已检查）"
		}
		kitui.Row(c, &tok.Tokens, kitui.RowOptions{
			Key: "settings-version-current", Title: "当前版本", Desc: desc,
			Value: updates.FormatDisplayVersion(AppVersion), ValueColor: valCol, Error: u.Error,
		})
	})
}
