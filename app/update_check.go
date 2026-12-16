package app

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/zwhu/memlane/internal/bootstrap"
	"github.com/zwhu/memlane/internal/updates"
	kitui "github.com/zwhu/memlane/kit/ui"
)

var (
	inAppCheckTimeout    = 10 * time.Second
	fallbackCheckTimeout = 10 * time.Second
)

const (
	AppVersion            = updates.AppVersion
	defaultReleasesAPIURL = updates.DefaultReleasesAPIURL
	releasesIndexURL      = updates.ReleasesIndexURL

	pendingUpdateTCCGuidance = "自动替换应用失败（可能受 macOS「App 管理」权限限制）：请前往「系统设置 › 隐私与安全性 › App 管理」允许 Memlane，或点击前往下载页面手动覆盖安装。"
)

// InAppUpdate describes an update discovered by an InAppUpdater implementation.
type InAppUpdate struct {
	Version string
	Notes   string
	Raw     any
}

// InAppUpdater abstracts in-app self-update backends (such as mygo.Updater)
// so desktop UI state transitions remain decoupled and unit-testable.
type InAppUpdater interface {
	// ProbeEnabled performs a filesystem write probe next to the app bundle.
	// MUST only be called off the UI/render thread.
	ProbeEnabled() bool
	// Check queries the update feed for a newer version.
	// Returns (nil, nil) when already up to date.
	Check(ctx context.Context) (*InAppUpdate, error)
	// Install downloads, verifies, and stages the update for installation on exit.
	Install(ctx context.Context, update *InAppUpdate, onProgress func(downloaded, total int64)) error
	// Relaunch requests an application relaunch to apply the staged update.
	Relaunch() error
}

type updatePhase string

const (
	updatePhaseIdle            updatePhase = "idle"
	updatePhaseChecking        updatePhase = "checking"
	updatePhaseUpToDate        updatePhase = "up_to_date"
	updatePhaseAvailable       updatePhase = "available"
	updatePhaseAvailableManual updatePhase = "available_manual"
	updatePhaseDownloading     updatePhase = "downloading"
	updatePhaseStagedReady     updatePhase = "staged_ready"
	updatePhaseApplying        updatePhase = "applying"
	updatePhaseError           updatePhase = "error"
)

type updateCheckState struct {
	Phase updatePhase

	Checking, Checked, HasUpdate                          bool
	LatestVersion, ReleaseURL, ReleaseName, Error, apiURL string
	CheckedAt                                             time.Time

	// In-app updater state (populated strictly off the UI/render thread).
	InAppProbed    bool
	InAppSupported bool
	PendingUpdate  *InAppUpdate
	StagedVersion  string

	// Download progress & cancellation.
	DownloadedBytes int64
	TotalBytes      int64
	downloadCancel  context.CancelFunc
	downloadSeq     uint64
	checkSeq        uint64
	probeStarted    bool

	// Relaunch confirmation & deferred notice.
	RelaunchConfirmOpen bool
	RelaunchConfirmMsg  string
	DeferredAfterStage  bool

	// Post-restart pending-update failure notice (e.g. macOS App Management TCC).
	ReceiptChecked         bool
	consumedReceipt        *updates.PendingUpdateReceipt
	PendingFailedVersion   string
	PendingFailedNotice    string
	PendingFailedDismissed bool
}

func (u *updateCheckState) effectivePhase() updatePhase {
	if u.Phase != "" {
		return u.Phase
	}
	switch {
	case u.Checking:
		return updatePhaseChecking
	case u.Error != "":
		return updatePhaseError
	case u.Checked && u.HasUpdate:
		return updatePhaseAvailableManual
	case u.Checked:
		return updatePhaseUpToDate
	default:
		return updatePhaseIdle
	}
}

type githubReleaseRecord = updates.ReleaseRecord

func compareSemver(a, b string) int { return updates.CompareSemver(a, b) }

func fetchLatestRelease(ctx context.Context, client *http.Client, apiURL, currentVersion string) (latestVersion, releaseURL, releaseName string, hasUpdate bool, err error) {
	return updates.FetchLatestRelease(ctx, client, apiURL, currentVersion)
}

func (a *App) currentAppVersion() string {
	return cmp.Or(strings.TrimSpace(a.CurrentVersion), AppVersion)
}

// SetCurrentVersion overrides the running app version (e.g. from mygo.App.Version())
// and re-evaluates any consumed pending-update receipt in both directions.
func (a *App) SetCurrentVersion(version string) {
	a.CurrentVersion = strings.TrimSpace(version)
	if a.updateCheck.consumedReceipt != nil {
		a.applyConsumedPendingUpdateReceipt(*a.updateCheck.consumedReceipt)
		return
	}
	if a.updateCheck.PendingFailedVersion != "" && updates.CompareSemver(a.currentAppVersion(), a.updateCheck.PendingFailedVersion) >= 0 {
		a.updateCheck.PendingFailedVersion = ""
		a.updateCheck.PendingFailedNotice = ""
		a.updateCheck.PendingFailedDismissed = false
	}
}

// HandleInAppRelaunchCanceled restores staged_ready if an OS/window quit event was canceled.
func (a *App) HandleInAppRelaunchCanceled() {
	if a.updateCheck.Phase == updatePhaseApplying {
		a.updateCheck.Phase = updatePhaseStagedReady
	}
}

func (a *App) pendingUpdateReceiptPath() (string, error) {
	return a.clientStateSiblingPath(updates.PendingUpdateReceiptFile, "更新状态存储位置不可用")
}

func (a *App) initPendingUpdateReceipt() {
	if a.updateCheck.ReceiptChecked {
		return
	}
	path, err := a.pendingUpdateReceiptPath()
	if err != nil || path == "" {
		return
	}
	a.updateCheck.ReceiptChecked = true
	receipt, ok, err := updates.ConsumePendingUpdateReceipt(path)
	if err != nil || !ok {
		return
	}
	a.applyConsumedPendingUpdateReceipt(receipt)
}

// ConsumePendingUpdateReceiptAsync consumes pending-update.json off the UI thread
// if it was not already processed during App initialization.
func (a *App) ConsumePendingUpdateReceiptAsync() {
	if a.updateCheck.ReceiptChecked {
		return
	}
	path, err := a.pendingUpdateReceiptPath()
	if err != nil || path == "" {
		return
	}
	a.updateCheck.ReceiptChecked = true
	if a.Update == nil {
		receipt, ok, consumeErr := updates.ConsumePendingUpdateReceipt(path)
		if consumeErr == nil && ok {
			a.applyConsumedPendingUpdateReceipt(receipt)
		}
		return
	}
	go func() {
		receipt, ok, consumeErr := updates.ConsumePendingUpdateReceipt(path)
		if consumeErr != nil || !ok {
			return
		}
		a.Update(func() {
			a.applyConsumedPendingUpdateReceipt(receipt)
		})
	}()
}

func (a *App) applyConsumedPendingUpdateReceipt(receipt updates.PendingUpdateReceipt) {
	r := receipt
	u := &a.updateCheck
	u.consumedReceipt = &r
	if !updates.IsPendingUpdateFailed(a.currentAppVersion(), receipt) {
		u.PendingFailedVersion = ""
		u.PendingFailedNotice = ""
		u.PendingFailedDismissed = false
		return
	}
	u.PendingFailedVersion = strings.TrimSpace(receipt.TargetVersion)
	u.PendingFailedNotice = pendingUpdateTCCGuidance
	u.PendingFailedDismissed = false
	if u.ReleaseURL == "" && u.PendingFailedVersion != "" {
		u.ReleaseURL = updates.ReleasesTagPrefix + updates.FormatDisplayVersion(u.PendingFailedVersion)
	}
}

// DismissPendingUpdateNotice hides the top post-restart failure banner while keeping
// the guidance visible in Settings.
func (a *App) DismissPendingUpdateNotice() {
	a.updateCheck.PendingFailedDismissed = true
}

// ProbeInAppUpdaterAsync runs a one-shot background ProbeEnabled() check and caches
// the result in updateCheckState without ever performing disk I/O on the UI thread.
func (a *App) ProbeInAppUpdaterAsync() {
	updater, update := a.InAppUpdater, a.Update
	if updater == nil || update == nil || a.updateCheck.InAppProbed || a.updateCheck.probeStarted {
		return
	}
	a.updateCheck.probeStarted = true
	go func() {
		supported := updater.ProbeEnabled()
		update(func() {
			a.updateCheck.InAppProbed = true
			a.updateCheck.InAppSupported = supported
		})
	}()
}

// CheckForUpdates queries for newer releases. When an InAppUpdater is configured and
// ProbeEnabled() succeeds off the UI thread, it checks the signed in-app feed first
// and falls back to GitHub Releases / releases.atom on any non-canceled error.
func (a *App) CheckForUpdates() {
	if a.OnCheckForUpdatesFn != nil {
		a.OnCheckForUpdatesFn()
	}
	u := &a.updateCheck
	phase := u.effectivePhase()
	if u.Checking || phase == updatePhaseDownloading || phase == updatePhaseApplying || a.Update == nil {
		return
	}

	apiURL := cmp.Or(u.apiURL, defaultReleasesAPIURL)
	currentVer := a.currentAppVersion()
	updater := a.InAppUpdater
	prevPhase := phase
	u.Checking = true
	u.Phase = updatePhaseChecking
	u.Error = ""
	u.checkSeq++
	seq := u.checkSeq

	go func() {
		probed := false
		supported := false
		if updater != nil {
			probed = true
			supported = updater.ProbeEnabled()
			if supported {
				inAppCtx, inAppCancel := context.WithTimeout(context.Background(), inAppCheckTimeout)
				upd, checkErr := updater.Check(inAppCtx)
				inAppCancel()
				if checkErr == nil {
					a.Update(func() {
						st := &a.updateCheck
						if st.checkSeq != seq {
							return
						}
						st.Checking = false
						st.Checked = true
						st.CheckedAt = time.Now()
						st.InAppProbed = true
						st.InAppSupported = true
						st.Error = ""

						if upd == nil || updates.CompareSemver(upd.Version, currentVer) <= 0 {
							if st.StagedVersion != "" {
								st.Phase = updatePhaseStagedReady
								st.HasUpdate = true
								st.LatestVersion = st.StagedVersion
								return
							}
							st.Phase = updatePhaseUpToDate
							st.HasUpdate = false
							st.PendingUpdate = nil
							st.LatestVersion = currentVer
							return
						}

						// Retain staged_ready if the already-staged version is >= discovered version.
						if st.StagedVersion != "" && updates.CompareSemver(upd.Version, st.StagedVersion) <= 0 {
							st.Phase = updatePhaseStagedReady
							st.HasUpdate = true
							st.LatestVersion = st.StagedVersion
							return
						}

						st.Phase = updatePhaseAvailable
						st.HasUpdate = true
						st.PendingUpdate = upd
						st.LatestVersion = upd.Version
						st.ReleaseName = upd.Version
						st.ReleaseURL = updates.ReleasesTagPrefix + updates.FormatDisplayVersion(upd.Version)
						st.DeferredAfterStage = false
					})
					return
				}
				if errors.Is(checkErr, context.Canceled) {
					a.Update(func() {
						st := &a.updateCheck
						if st.checkSeq != seq {
							return
						}
						st.Checking = false
						if st.StagedVersion != "" {
							st.Phase = updatePhaseStagedReady
						} else if prevPhase != updatePhaseChecking {
							st.Phase = prevPhase
						} else {
							st.Phase = updatePhaseIdle
						}
					})
					return
				}
				// Any non-canceled error from InAppUpdater.Check falls through to FetchLatestRelease.
			}
		}

		fallbackCtx, fallbackCancel := context.WithTimeout(context.Background(), fallbackCheckTimeout)
		defer fallbackCancel()

		transport := http.DefaultTransport.(*http.Transport).Clone()
		transport.Proxy = bootstrap.ProxyFunc(fallbackCtx)
		latest, relURL, relName, hasUpdate, err := fetchLatestRelease(fallbackCtx, &http.Client{Timeout: fallbackCheckTimeout, Transport: transport}, apiURL, currentVer)
		a.Update(func() {
			st := &a.updateCheck
			if st.checkSeq != seq {
				return
			}
			st.Checking = false
			st.Checked = true
			st.CheckedAt = time.Now()
			if probed {
				st.InAppProbed = true
				st.InAppSupported = supported
			}
			if err != nil {
				st.Error = updates.UserErrorMessage(err)
				if st.StagedVersion != "" {
					st.Phase = updatePhaseStagedReady
					st.HasUpdate = true
					return
				}
				st.Phase = updatePhaseError
				st.HasUpdate = false
				return
			}
			st.Error = ""
			st.PendingUpdate = nil
			st.LatestVersion = latest
			st.ReleaseURL = relURL
			st.ReleaseName = relName
			if st.StagedVersion != "" && (!hasUpdate || updates.CompareSemver(latest, st.StagedVersion) <= 0) {
				st.Phase = updatePhaseStagedReady
				st.HasUpdate = true
				st.LatestVersion = st.StagedVersion
				return
			}
			if hasUpdate {
				st.Phase = updatePhaseAvailableManual
				st.HasUpdate = true
			} else {
				st.Phase = updatePhaseUpToDate
				st.HasUpdate = false
			}
		})
	}()
}

// StartInAppUpdate downloads, verifies, and stages the discovered in-app update.
func (a *App) StartInAppUpdate() {
	u := &a.updateCheck
	phase := u.effectivePhase()
	if a.InAppUpdater == nil || a.Update == nil || u.PendingUpdate == nil ||
		phase == updatePhaseDownloading || phase == updatePhaseApplying {
		return
	}

	upd := u.PendingUpdate
	updater := a.InAppUpdater
	currentVer := a.currentAppVersion()
	receiptPath, _ := a.pendingUpdateReceiptPath()

	ctx, cancel := context.WithCancel(context.Background())
	u.downloadSeq++
	seq := u.downloadSeq
	u.downloadCancel = cancel
	u.Phase = updatePhaseDownloading
	u.DownloadedBytes = 0
	u.TotalBytes = 0
	u.Error = ""

	go func() {
		defer cancel()
		var lastPost time.Time
		onProgress := func(downloaded, total int64) {
			now := time.Now()
			if !lastPost.IsZero() && downloaded > 0 && (total <= 0 || downloaded < total) && now.Sub(lastPost) < 40*time.Millisecond {
				return
			}
			lastPost = now
			a.Update(func() {
				st := &a.updateCheck
				if st.downloadSeq != seq || st.Phase != updatePhaseDownloading {
					return
				}
				st.DownloadedBytes = downloaded
				st.TotalBytes = total
			})
		}

		err := updater.Install(ctx, upd, onProgress)
		if err == nil && receiptPath != "" {
			_ = updates.WritePendingUpdateReceipt(receiptPath, updates.PendingUpdateReceipt{
				FromVersion:       currentVer,
				TargetVersion:     upd.Version,
				StagedAt:          time.Now().UTC().Format(time.RFC3339),
				RelaunchRequested: false,
			})
		}

		a.Update(func() {
			st := &a.updateCheck
			if st.downloadSeq != seq {
				return
			}
			st.downloadCancel = nil
			if err != nil {
				if errors.Is(err, context.Canceled) {
					st.Phase = updatePhaseAvailable
					st.DownloadedBytes = 0
					st.TotalBytes = 0
					st.Error = ""
					return
				}
				st.Phase = updatePhaseAvailable
				st.Error = updates.UserInstallErrorMessage(err)
				return
			}
			st.Phase = updatePhaseStagedReady
			st.StagedVersion = upd.Version
			st.LatestVersion = upd.Version
			st.HasUpdate = true
			st.PendingUpdate = nil
			st.DeferredAfterStage = false
			st.Error = ""
			st.PendingFailedVersion = ""
			st.PendingFailedNotice = ""
			st.PendingFailedDismissed = false
			a.diskUpdatePending = false
		})
	}()
}

// CancelInAppUpdate cancels an in-flight in-app update download.
func (a *App) CancelInAppUpdate() {
	if a.updateCheck.downloadCancel != nil {
		a.updateCheck.downloadCancel()
	}
}

// DeferStagedUpdate keeps the staged update ready to apply on the next app exit.
func (a *App) DeferStagedUpdate() {
	if a.updateCheck.effectivePhase() == updatePhaseStagedReady {
		a.updateCheck.DeferredAfterStage = true
	}
}

func (a *App) hasActiveHistoryImport() bool {
	if a == nil || a.access == nil {
		return false
	}
	for _, st := range a.access.HistoryImports {
		if st == nil {
			continue
		}
		if st.Scanning || st.Importing || st.Enriching {
			return true
		}
		if st.ActiveRun != nil {
			status := strings.ToLower(strings.TrimSpace(st.ActiveRun.Status))
			if status == "" || status == "running" || status == "queued" || status == "pending" || status == "in_progress" {
				return true
			}
		}
	}
	return false
}

// RequestInAppRelaunch restarts the app to apply a staged update. If unsaved user work
// or an active historical session import is detected, it opens a confirmation dialog first.
func (a *App) RequestInAppRelaunch() {
	if a.updateCheck.effectivePhase() != updatePhaseStagedReady {
		return
	}
	activeImport := a.hasActiveHistoryImport()
	pendingWork := a.HasPendingUserWork()
	if pendingWork || activeImport {
		a.updateCheck.RelaunchConfirmOpen = true
		if activeImport {
			a.updateCheck.RelaunchConfirmMsg = "当前存在正在进行的历史会话导入或未保存的编辑内容。立即重启可能会中断当前界面操作，建议等待完成或先保存后再重启。"
		} else {
			a.updateCheck.RelaunchConfirmMsg = "当前存在未保存的编辑草稿或进行中的配置操作。立即重启将丢失未保存的界面状态，是否仍要重启并完成更新？"
		}
		return
	}
	a.executeInAppRelaunch()
}

// ConfirmInAppRelaunch proceeds with relaunching after the user confirms the warning dialog.
func (a *App) ConfirmInAppRelaunch() {
	a.updateCheck.RelaunchConfirmOpen = false
	a.executeInAppRelaunch()
}

// CancelInAppRelaunch closes the relaunch confirmation dialog without restarting.
func (a *App) CancelInAppRelaunch() {
	a.updateCheck.RelaunchConfirmOpen = false
}

func (a *App) executeInAppRelaunch() {
	if a.InAppUpdater == nil {
		return
	}
	u := &a.updateCheck
	u.Phase = updatePhaseApplying
	u.Error = ""
	if path, err := a.pendingUpdateReceiptPath(); err == nil && path != "" {
		target := cmp.Or(u.StagedVersion, u.LatestVersion)
		_ = updates.WritePendingUpdateReceipt(path, updates.PendingUpdateReceipt{
			FromVersion:       a.currentAppVersion(),
			TargetVersion:     target,
			StagedAt:          time.Now().UTC().Format(time.RFC3339),
			RelaunchRequested: true,
		})
	}
	if err := a.InAppUpdater.Relaunch(); err != nil {
		u.Phase = updatePhaseStagedReady
		u.Error = updates.UserInstallErrorMessage(err)
	}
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

func formatUpdateProgress(downloaded, total int64) string {
	const mb = 1024.0 * 1024.0
	if total > 0 {
		pct := min(100, max(0, int(downloaded*100/total)))
		return fmt.Sprintf("%.1f MB / %.1f MB (%d%%)", float64(downloaded)/mb, float64(total)/mb, pct)
	}
	if downloaded > 0 {
		return fmt.Sprintf("已下载 %.1f MB", float64(downloaded)/mb)
	}
	return "正在连接下载…"
}

func (a *App) versionUpdateSettings(c *ui.Context) {
	u := &a.updateCheck
	phase := u.effectivePhase()
	currentVer := a.currentAppVersion()
	targetVer := cmp.Or(u.StagedVersion, u.LatestVersion)

	kitui.Group(c, &tok.Tokens, "版本与更新", "", func() {
		switch phase {
		case updatePhaseChecking:
			kitui.Spinner(c, &tok.Tokens)
		case updatePhaseDownloading:
			kitui.Spinner(c, &tok.Tokens)
			kitui.Badge(c, &tok.Tokens, "下载中", "accent")
		case updatePhaseApplying:
			kitui.Spinner(c, &tok.Tokens)
			kitui.Badge(c, &tok.Tokens, "正在重启", "accent")
		case updatePhaseStagedReady:
			kitui.Badge(c, &tok.Tokens, "已就绪", "ok")
		case updatePhaseAvailable, updatePhaseAvailableManual:
			kitui.Badge(c, &tok.Tokens, "发现新版本", "accent")
		case updatePhaseUpToDate:
			if u.Error == "" {
				kitui.Badge(c, &tok.Tokens, "已是最新", "ok")
			}
		}

		switch phase {
		case updatePhaseDownloading:
			kitui.SmallButton(c, &tok.Tokens, "取消下载", nil, a.CancelInAppUpdate)
		case updatePhaseApplying:
			kitui.SmallButton(c, &tok.Tokens, "正在重启…", nil, nil).Disabled(true)
		case updatePhaseStagedReady:
			kitui.SmallButton(c, &tok.Tokens, "检查更新", kitui.IconRefresh, a.CheckForUpdates)
			kitui.SmallPrimaryButton(c, &tok.Tokens, "立即重启生效", a.RequestInAppRelaunch)
			if !u.DeferredAfterStage {
				kitui.SmallButton(c, &tok.Tokens, "稍后", nil, a.DeferStagedUpdate)
			}
		case updatePhaseAvailable:
			kitui.SmallButton(c, &tok.Tokens, "检查更新", kitui.IconRefresh, a.CheckForUpdates)
			kitui.SmallPrimaryButton(c, &tok.Tokens, "下载并更新", a.StartInAppUpdate)
			kitui.SmallButton(c, &tok.Tokens, "查看发布页", nil, a.OpenUpdateDownloadPage)
		case updatePhaseAvailableManual:
			kitui.SmallButton(c, &tok.Tokens, "检查更新", kitui.IconRefresh, a.CheckForUpdates)
			kitui.SmallPrimaryButton(c, &tok.Tokens, "前往下载页面", a.OpenUpdateDownloadPage)
		default:
			kitui.SmallButton(c, &tok.Tokens, "检查更新", kitui.IconRefresh, a.CheckForUpdates).Disabled(phase == updatePhaseChecking)
			kitui.SmallButton(c, &tok.Tokens, "查看发布页", nil, a.OpenUpdateDownloadPage)
		}
	}, func() {
		desc, valCol := "仅在点击「检查更新」时向 GitHub Releases 查询新版信息（含公测预发布版本）", tok.Text2
		switch phase {
		case updatePhaseChecking:
			desc = "正在向 GitHub Releases 查询最新版本…"
		case updatePhaseAvailable:
			desc, valCol = "发现可用新版本 "+updates.FormatDisplayVersion(targetVer)+"，可点击「下载并更新」在应用内校验并更新", tok.Accent
		case updatePhaseAvailableManual:
			desc, valCol = "发现可用新版本 "+updates.FormatDisplayVersion(targetVer)+"，可点击「前往下载页面」下载安装包", tok.Accent
		case updatePhaseDownloading:
			desc, valCol = "正在下载并校验 "+updates.FormatDisplayVersion(targetVer)+" 更新包，完成后可一键重启生效", tok.Accent
		case updatePhaseStagedReady:
			valCol = tok.OK
			if u.DeferredAfterStage {
				desc = "新版本 " + updates.FormatDisplayVersion(targetVer) + " 已暂存，将在下次退出应用时自动完成更新，也可随时点击「立即重启生效」"
			} else {
				desc = "新版本 " + updates.FormatDisplayVersion(targetVer) + " 已下载并校验完成，点击「立即重启生效」切换至新版本"
			}
		case updatePhaseApplying:
			desc, valCol = "正在重启 Memlane 以应用 "+updates.FormatDisplayVersion(targetVer)+"…", tok.Accent
		case updatePhaseUpToDate:
			if u.Error == "" && !u.CheckedAt.IsZero() {
				desc = "当前已是最新版本（" + u.CheckedAt.Format("15:04:05") + " 已检查）"
			} else if u.Error == "" {
				desc = "当前已是最新版本"
			}
		}

		kitui.Row(c, &tok.Tokens, kitui.RowOptions{
			Key: "settings-version-current", Title: "当前版本", Desc: desc,
			Value: updates.FormatDisplayVersion(currentVer), ValueColor: valCol, Error: u.Error,
		})

		if phase == updatePhaseDownloading {
			ui.Column(c.Key("settings-version-progress")).FillWidth().Padding(sp3, sp4).Gap(sp2).Children(func() {
				ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(sp2).Children(func() {
					ui.Text(c, "下载进度").Font(fontUI).FontSize(fsFootnote).FontWeight(400).TextColor(tok.Text2)
					ui.Spacer(c)
					ui.Text(c, formatUpdateProgress(u.DownloadedBytes, u.TotalBytes)).
						Font(fontMono).FontSize(fsCaption).FontWeight(400).TextColor(tok.Text2)
				})
				var ratio float32
				if u.TotalBytes > 0 && u.DownloadedBytes > 0 {
					ratio = min(float32(1), float32(u.DownloadedBytes)/float32(u.TotalBytes))
				}
				ui.Row(c).FillWidth().Height(sp1).Radius(2).Background(tok.Fill2).Clip().Children(func() {
					if ratio > 0 {
						ui.Box(c).FillHeight().Grow(ratio).Background(tok.Accent)
					}
					if ratio < 1 {
						ui.Box(c).FillHeight().Grow(1 - ratio)
					}
				})
			})
		}

		if u.PendingFailedNotice != "" {
			kitui.Row(c, &tok.Tokens, kitui.RowOptions{
				Key:   "settings-version-tcc-notice",
				Title: "上次自动更新未完成",
				Desc:  "目标版本 " + updates.FormatDisplayVersion(u.PendingFailedVersion) + " 未能在退出后完成替换。",
				Error: u.PendingFailedNotice,
				Control: func() {
					kitui.SmallPrimaryButton(c, &tok.Tokens, "前往下载页面", a.OpenUpdateDownloadPage)
				},
			})
		}
	})
}

func (a *App) pendingUpdateFailedBanner(c *ui.Context) {
	u := &a.updateCheck
	if u.PendingFailedNotice == "" || u.PendingFailedDismissed {
		return
	}
	headline := "自动更新未能完成"
	if u.PendingFailedVersion != "" {
		headline += "（目标版本 " + updates.FormatDisplayVersion(u.PendingFailedVersion) + "）"
	}
	renderDualStateBanner(c, "pending-update-failed", "warn", headline, u.PendingFailedNotice, func() {
		kitui.SmallPrimaryButton(c, &tok.Tokens, "前往下载页面", a.OpenUpdateDownloadPage)
		kitui.SmallButton(c, &tok.Tokens, "知道了", nil, a.DismissPendingUpdateNotice)
	})
}

func (a *App) updateRelaunchConfirmDialog(c *ui.Context) {
	kitui.Dialog(c, &tok.Tokens, &a.updateCheck.RelaunchConfirmOpen, kitui.DialogOptions{
		Key: "update-relaunch-confirm", Title: "确认重启并应用更新？", Width: kitui.DialogSmall,
		ConfirmText: "仍然重启生效", CancelText: "取消",
		Body: func() {
			msg := cmp.Or(a.updateCheck.RelaunchConfirmMsg, "当前存在未保存的编辑内容或进行中的任务，立即重启可能会中断当前操作。")
			ui.Text(c, msg).Font(fontUI).FontSize(fsBody).FontWeight(400).TextColor(tok.Text1).LineHeight(1.6)
			ui.Text(c, "新版本已暂存，取消后也可在完成当前操作后点击「立即重启生效」，或在下次退出应用时自动完成更新。").
				Font(fontUI).FontSize(fsFootnote).FontWeight(400).TextColor(tok.Text2).LineHeight(1.5)
		},
		OnCancel:  a.CancelInAppRelaunch,
		OnConfirm: a.ConfirmInAppRelaunch,
	})
}
