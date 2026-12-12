package updates

import (
	"cmp"
	"context"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
)

const (
	AppVersion             = "0.1.0-beta.6"
	DefaultReleasesAPIURL  = "https://api.github.com/repos/zwhu/memlane/releases?per_page=10"
	DefaultReleasesAtomURL = "https://github.com/zwhu/memlane/releases.atom"
	ReleasesPagePrefix     = "https://github.com/zwhu/memlane/releases/"
	ReleasesTagPrefix      = "https://github.com/zwhu/memlane/releases/tag/"
	ReleasesIndexURL       = "https://github.com/zwhu/memlane/releases"
)

var (
	ErrRateLimited = errors.New("rate_limited")
	ErrInvalidFeed = errors.New("invalid_feed")
)

type ReleaseRecord struct {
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

// CompareSemver compares two semantic versions (positive if a > b, negative if a < b, 0 if equal).
func CompareSemver(a, b string) int {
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

func IsSafeReleaseURL(raw string) bool {
	u, err := url.Parse(strings.TrimSpace(raw))
	return err == nil && u.Scheme == "https" && u.Host == "github.com" && u.User == nil && strings.HasPrefix(u.String(), ReleasesPagePrefix)
}

func FetchLatestRelease(ctx context.Context, client *http.Client, apiURL, currentVersion string) (latestVersion, releaseURL, releaseName string, hasUpdate bool, err error) {
	atomURL := ""
	if apiURL == DefaultReleasesAPIURL {
		atomURL = DefaultReleasesAtomURL
	}
	return fetchLatestReleaseWithFallback(ctx, client, apiURL, atomURL, currentVersion)
}

func fetchLatestReleaseWithFallback(ctx context.Context, client *http.Client, apiURL, atomURL, currentVersion string) (latestVersion, releaseURL, releaseName string, hasUpdate bool, err error) {
	latest, relURL, relName, hasUpdate, apiErr := fetchLatestReleaseFromJSON(ctx, client, apiURL, currentVersion)
	if apiErr == nil {
		return latest, relURL, relName, hasUpdate, nil
	}
	if atomURL == "" || ctx.Err() != nil {
		return "", "", "", false, apiErr
	}
	latest, relURL, relName, hasUpdate, atomErr := fetchLatestReleaseFromAtom(ctx, client, atomURL, currentVersion)
	if atomErr == nil {
		return latest, relURL, relName, hasUpdate, nil
	}
	return "", "", "", false, apiErr
}

func fetchLatestReleaseFromJSON(ctx context.Context, client *http.Client, apiURL, currentVersion string) (latestVersion, releaseURL, releaseName string, hasUpdate bool, err error) {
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
	if resp.StatusCode == http.StatusForbidden || resp.StatusCode == http.StatusTooManyRequests {
		return "", "", "", false, fmt.Errorf("%w: HTTP %d", ErrRateLimited, resp.StatusCode)
	}
	if resp.StatusCode != http.StatusOK {
		return "", "", "", false, fmt.Errorf("检查更新失败（HTTP %d）", resp.StatusCode)
	}
	var records []ReleaseRecord
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&records); err != nil {
		return "", "", "", false, fmt.Errorf("%w: %v", ErrInvalidFeed, err)
	}
	return selectBestRelease(records, currentVersion)
}

type atomFeed struct {
	Entries []atomEntry `xml:"entry"`
}

type atomEntry struct {
	Title string     `xml:"title"`
	Links []atomLink `xml:"link"`
}

type atomLink struct {
	Rel  string `xml:"rel,attr"`
	Href string `xml:"href,attr"`
}

func fetchLatestReleaseFromAtom(ctx context.Context, client *http.Client, atomURL, currentVersion string) (latestVersion, releaseURL, releaseName string, hasUpdate bool, err error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, atomURL, nil)
	if err != nil {
		return "", "", "", false, err
	}
	req.Header.Set("Accept", "application/atom+xml, application/xml;q=0.9, */*;q=0.8")
	req.Header.Set("User-Agent", "Memlane/"+AppVersion)
	resp, err := client.Do(req)
	if err != nil {
		return "", "", "", false, err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusForbidden || resp.StatusCode == http.StatusTooManyRequests {
		return "", "", "", false, fmt.Errorf("%w: HTTP %d", ErrRateLimited, resp.StatusCode)
	}
	if resp.StatusCode != http.StatusOK {
		return "", "", "", false, fmt.Errorf("检查更新失败（HTTP %d）", resp.StatusCode)
	}
	var feed atomFeed
	if err := xml.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&feed); err != nil {
		return "", "", "", false, fmt.Errorf("%w: %v", ErrInvalidFeed, err)
	}
	var records []ReleaseRecord
	for _, entry := range feed.Entries {
		href := ""
		for _, link := range entry.Links {
			if link.Rel == "" || link.Rel == "alternate" {
				if candidate := strings.TrimSpace(link.Href); candidate != "" {
					href = candidate
					break
				}
			}
		}
		if !IsSafeReleaseURL(href) || !strings.HasPrefix(href, ReleasesTagPrefix) {
			continue
		}
		rawTag := strings.TrimPrefix(href, ReleasesTagPrefix)
		if idx := strings.IndexAny(rawTag, "?#/"); idx >= 0 {
			rawTag = rawTag[:idx]
		}
		tag, unescapeErr := url.PathUnescape(rawTag)
		if unescapeErr != nil || strings.TrimSpace(tag) == "" {
			continue
		}
		records = append(records, ReleaseRecord{
			TagName: strings.TrimSpace(tag),
			Name:    strings.TrimSpace(entry.Title),
			HTMLURL: href,
		})
	}
	return selectBestRelease(records, currentVersion)
}

func selectBestRelease(records []ReleaseRecord, currentVersion string) (latestVersion, releaseURL, releaseName string, hasUpdate bool, err error) {
	var best *ReleaseRecord
	for i := range records {
		rec := &records[i]
		if rec.Draft || !IsSafeReleaseURL(rec.HTMLURL) {
			continue
		}
		if _, ok := parseSemver(rec.TagName); !ok {
			continue
		}
		if best == nil || CompareSemver(rec.TagName, best.TagName) > 0 {
			best = rec
		}
	}
	if best == nil {
		return currentVersion, ReleasesIndexURL, "", false, nil
	}
	return best.TagName, best.HTMLURL, best.Name, CompareSemver(best.TagName, currentVersion) > 0, nil
}

// UserErrorMessage returns a sanitized, user-facing Chinese error message without leaking URLs or raw errors.
func UserErrorMessage(err error) string {
	switch {
	case err == nil:
		return ""
	case errors.Is(err, ErrRateLimited):
		return "GitHub 接口请求受限，请稍后重试或前往发布页查看"
	case errors.Is(err, ErrInvalidFeed):
		return "发布信息解析失败，请稍后重试或前往发布页查看"
	case errors.Is(err, context.DeadlineExceeded):
		return "检查更新超时，请检查网络连接或前往发布页查看"
	default:
		return "检查更新失败（网络或服务暂不可用），请稍后重试或前往发布页查看"
	}
}

func FormatDisplayVersion(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "v" + AppVersion
	}
	if strings.HasPrefix(s, "v") || strings.HasPrefix(s, "V") {
		return "v" + s[1:]
	}
	return "v" + s
}
