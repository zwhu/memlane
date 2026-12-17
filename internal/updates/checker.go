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
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

const (
	AppVersion               = "0.1.0-beta.10"
	DefaultReleasesAPIURL    = "https://api.github.com/repos/zwhu/memlane/releases?per_page=10"
	DefaultReleasesAtomURL   = "https://github.com/zwhu/memlane/releases.atom"
	ReleasesPagePrefix       = "https://github.com/zwhu/memlane/releases/"
	ReleasesTagPrefix        = "https://github.com/zwhu/memlane/releases/tag/"
	ReleasesIndexURL         = "https://github.com/zwhu/memlane/releases"
	PendingUpdateReceiptFile = "pending-update.json"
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

// UserInstallErrorMessage maps in-app updater download, verification, and staging errors
// to clean Chinese user-facing messages without leaking raw URLs or local filesystem paths.
func UserInstallErrorMessage(err error) string {
	if err == nil {
		return ""
	}
	if errors.Is(err, context.Canceled) {
		return "已取消下载更新"
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return "下载更新超时，请检查网络连接后重试或前往发布页手动下载"
	}
	if errors.Is(err, ErrRateLimited) {
		return "GitHub 下载请求受限，请稍后重试或前往发布页下载"
	}
	if os.IsPermission(err) {
		return "当前应用目录无写入权限（或受系统权限限制），无法直接更新，请前往发布页下载安装包手动覆盖"
	}
	lower := strings.ToLower(err.Error())
	switch {
	case containsAny(lower, "signature", "ed25519", "verify", "checksum", "sha256", "hash mismatch", "size mismatch", "digest", "corrupt", "tamper"):
		return "更新包签名或完整性校验未通过，为保障安全已中止安装，请稍后重试或前往发布页下载"
	case containsAny(lower, "permission denied", "operation not permitted", "read-only", "readonly", "not writable", "translocation", "eacces", "eperm", "erofs"):
		return "当前应用目录无写入权限（或受系统权限限制），无法直接更新，请前往发布页下载安装包手动覆盖"
	case containsAny(lower, "no space left", "disk full", "enospc"):
		return "磁盘可用空间不足，无法下载或解压更新包，请清理空间后重试"
	case containsAny(lower, "429", "rate limit", "too many requests"):
		return "GitHub 下载请求受限，请稍后重试或前往发布页下载"
	case containsAny(lower, "timeout", "timed out", "deadline exceeded"):
		return "下载更新超时，请检查网络连接后重试或前往发布页手动下载"
	case containsAny(lower, "connection", "eof", "tls", "x509", "no such host", "network", "status ", "http ", "reset by peer", "broken pipe", "dns", "proxy"):
		return "下载更新失败（网络连接异常），请检查网络或代理设置后重试，或前往发布页手动下载"
	default:
		return "应用内更新失败，请稍后重试或前往发布页手动下载"
	}
}

func containsAny(s string, subs ...string) bool {
	for _, sub := range subs {
		if strings.Contains(s, sub) {
			return true
		}
	}
	return false
}

// PendingUpdateReceipt records a staged in-app update so the next startup can detect
// silent post-exit replacement failures (such as macOS App Management TCC blocks).
type PendingUpdateReceipt struct {
	FromVersion       string `json:"from_version"`
	TargetVersion     string `json:"target_version"`
	StagedAt          string `json:"staged_at,omitempty"`
	RelaunchRequested bool   `json:"relaunch_requested"`
}

// WritePendingUpdateReceipt atomically writes a pending-update receipt file with 0600 permissions.
func WritePendingUpdateReceipt(path string, receipt PendingUpdateReceipt) error {
	if strings.TrimSpace(path) == "" {
		return errors.New("pending update receipt path is empty")
	}
	if info, err := os.Lstat(path); err == nil && info.Mode()&os.ModeSymlink != 0 {
		return errors.New("refusing to write pending update receipt through symlink")
	}
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	data, err := json.Marshal(receipt)
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".pending-update-*.tmp")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpPath, path); err != nil {
		return err
	}
	cleanup = false
	return nil
}

// ReadPendingUpdateReceipt reads a pending-update receipt if present and valid.
func ReadPendingUpdateReceipt(path string) (PendingUpdateReceipt, bool, error) {
	var zero PendingUpdateReceipt
	if strings.TrimSpace(path) == "" {
		return zero, false, nil
	}
	info, err := os.Lstat(path)
	if err != nil {
		if os.IsNotExist(err) {
			return zero, false, nil
		}
		return zero, false, err
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return zero, false, errors.New("refusing to read pending update receipt symlink")
	}
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return zero, false, nil
		}
		return zero, false, err
	}
	var receipt PendingUpdateReceipt
	if err := json.Unmarshal(data, &receipt); err != nil {
		return zero, false, err
	}
	return receipt, true, nil
}

// ConsumePendingUpdateReceipt reads and deletes a pending-update receipt so it is processed at most once.
func ConsumePendingUpdateReceipt(path string) (PendingUpdateReceipt, bool, error) {
	receipt, ok, err := ReadPendingUpdateReceipt(path)
	if strings.TrimSpace(path) != "" {
		if info, lstatErr := os.Lstat(path); lstatErr == nil && info.Mode()&os.ModeSymlink == 0 {
			_ = os.Remove(path)
		}
	}
	return receipt, ok, err
}

// IsPendingUpdateFailed reports whether the running version is still older than the staged target version.
func IsPendingUpdateFailed(currentVersion string, receipt PendingUpdateReceipt) bool {
	if strings.TrimSpace(receipt.TargetVersion) == "" {
		return false
	}
	return CompareSemver(currentVersion, receipt.TargetVersion) < 0
}
