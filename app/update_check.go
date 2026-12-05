package app

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	kitui "github.com/zwhu/memlane/kit/ui"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/zwhu/memlane/internal/bootstrap"
)

const (
	AppVersion            = "0.1.0-beta.2"
	defaultReleasesAPIURL = "https://api.github.com/repos/zwhu/memlane/releases?per_page=10"
	releasesPagePrefix    = "https://github.com/zwhu/memlane/releases/"
	releasesIndexURL      = "https://github.com/zwhu/memlane/releases"
)

type updateCheckState struct {
	Checking, Checked, HasUpdate                          bool
	LatestVersion, ReleaseURL, ReleaseName, Error, apiURL string
	CheckedAt                                             time.Time
}

type githubReleaseRecord struct {
	TagName    string `json:"tag_name"`
	Name       string `json:"name"`
	HTMLURL    string `json:"html_url"`
	Draft      bool   `json:"draft"`
	Prerelease bool   `json:"prerelease"`
}

type semverParts struct {
	major, minor, patch int
	pre                 []string
}

func parseSemver(raw string) (semverParts, bool) {
	s := strings.TrimPrefix(strings.TrimPrefix(strings.TrimSpace(raw), "v"), "V")
	if core, _, ok := strings.Cut(s, "+"); ok {
		s = core
	}
	if s == "" {
		return semverParts{}, false
	}
	core, prePart, hasDash := strings.Cut(s, "-")
	if hasDash && prePart == "" {
		return semverParts{}, false
	}
	nums := strings.Split(core, ".")
	if len(nums) != 3 {
		return semverParts{}, false
	}
	major, err1 := strconv.Atoi(nums[0])
	minor, err2 := strconv.Atoi(nums[1])
	patch, err3 := strconv.Atoi(nums[2])
	if err1 != nil || err2 != nil || err3 != nil || major < 0 || minor < 0 || patch < 0 {
		return semverParts{}, false
	}
	var pre []string
	if prePart != "" {
		pre = strings.Split(prePart, ".")
		for _, id := range pre {
			if id == "" {
				return semverParts{}, false
			}
		}
	}
	return semverParts{major: major, minor: minor, patch: patch, pre: pre}, true
}

func isDigitsOnly(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

// compareSemver compares two semantic versions (positive if a > b, negative if a < b, 0 if equal).
func compareSemver(a, b string) int {
	pa, okA := parseSemver(a)
	pb, okB := parseSemver(b)
	if !okA || !okB {
		if okA == okB {
			return 0
		}
		if okA {
			return 1
		}
		return -1
	}
	if c := cmp.Or(cmp.Compare(pa.major, pb.major), cmp.Compare(pa.minor, pb.minor), cmp.Compare(pa.patch, pb.patch)); c != 0 {
		return c
	}
	if len(pa.pre) == 0 || len(pb.pre) == 0 {
		return cmp.Compare(len(pb.pre), len(pa.pre))
	}
	for i := 0; i < min(len(pa.pre), len(pb.pre)); i++ {
		ia, ib := pa.pre[i], pb.pre[i]
		if ia == ib {
			continue
		}
		numA, numB := isDigitsOnly(ia), isDigitsOnly(ib)
		switch {
		case numA && numB:
			va, _ := strconv.Atoi(ia)
			vb, _ := strconv.Atoi(ib)
			if c := cmp.Compare(va, vb); c != 0 {
				return c
			}
		case numA != numB:
			if numA {
				return -1
			}
			return 1
		default:
			return cmp.Compare(ia, ib)
		}
	}
	return cmp.Compare(len(pa.pre), len(pb.pre))
}

func isSafeReleaseURL(raw string) bool {
	u, err := url.Parse(strings.TrimSpace(raw))
	return err == nil && u.Scheme == "https" && u.Host == "github.com" && u.User == nil && strings.HasPrefix(u.String(), releasesPagePrefix)
}

func fetchLatestRelease(ctx context.Context, client *http.Client, apiURL, currentVersion string) (latestVersion, releaseURL, releaseName string, hasUpdate bool, err error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, apiURL, nil)
	if err != nil {
		return "", "", "", false, err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("User-Agent", "Memlane/"+AppVersion)
	resp, err := client.Do(req)
	if err != nil {
		return "", "", "", false, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", "", "", false, fmt.Errorf("检查更新失败（HTTP %d）", resp.StatusCode)
	}
	var records []githubReleaseRecord
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&records); err != nil {
		return "", "", "", false, err
	}
	var best *githubReleaseRecord
	for i := range records {
		rec := &records[i]
		if rec.Draft || !isSafeReleaseURL(rec.HTMLURL) {
			continue
		}
		if _, ok := parseSemver(rec.TagName); !ok {
			continue
		}
		if best == nil || compareSemver(rec.TagName, best.TagName) > 0 {
			best = rec
		}
	}
	if best == nil {
		return currentVersion, releasesIndexURL, "", false, nil
	}
	return best.TagName, best.HTMLURL, best.Name, compareSemver(best.TagName, currentVersion) > 0, nil
}

func formatDisplayVersion(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "v" + AppVersion
	}
	if strings.HasPrefix(s, "v") || strings.HasPrefix(s, "V") {
		return "v" + s[1:]
	}
	return "v" + s
}

// CheckForUpdates manually queries GitHub Releases (including beta prereleases) without modifying installed binaries.
func (a *App) CheckForUpdates() {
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
				u.Error, u.HasUpdate = "检查更新失败，请稍后重试或前往发布页查看", false
				return
			}
			u.Error, u.HasUpdate, u.LatestVersion, u.ReleaseURL, u.ReleaseName = "", hasUpdate, latest, relURL, relName
		})
	}()
}

// OpenUpdateDownloadPage opens the validated GitHub Releases page in the system browser.
func (a *App) OpenUpdateDownloadPage() {
	target := a.updateCheck.ReleaseURL
	if !isSafeReleaseURL(target) {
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
			desc, valCol = "发现可用新版本 "+formatDisplayVersion(u.LatestVersion)+"，可点击「前往下载页面」下载安装包", tok.Accent
		} else if u.Checked && u.Error == "" {
			desc = "当前已是最新版本（" + u.CheckedAt.Format("15:04:05") + " 已检查）"
		}
		kitui.Row(c, &tok.Tokens, kitui.RowOptions{
			Key: "settings-version-current", Title: "当前版本", Desc: desc,
			Value: formatDisplayVersion(AppVersion), ValueColor: valCol, Error: u.Error,
		})
	})
}
