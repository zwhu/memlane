package settings

import (
	"context"
	"errors"
	"fmt"
	"hash/fnv"
	"strings"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/zwhu/memlane/app/api"
	"github.com/zwhu/memlane/internal/controlplane"
	"github.com/zwhu/memlane/kit/agents"
	kitui "github.com/zwhu/memlane/kit/ui"
)

const (
	projectQueueIdleInterval   = 30 * time.Second
	projectQueueActiveInterval = 5 * time.Second
)

type inboxSnapshot struct {
	InboxPending, InboxProcessing, InboxFailed  int
	FilteredCount                               int
	CatalogPublishPending, CatalogPublishFailed int
	ExtractionReminder                          *api.ExtractionReminder
	LastError, LastErrorAt, InboxRetryError     string
	ExtractionDismissError                      string
	CatalogPublishError, CatalogPublishErrorAt  string
	RecentFailures                              []api.InboxFailure
	RecentFiltered                              []api.CaptureFilterEvent
	ShowFailureTech, ShowFilteredDetails        bool
	inboxLoaded                                 bool
}

type ProjectQueueState struct {
	inboxSnapshot
	PendingDocumentsCount                  int
	KnowledgeCatalogVersion, DocumentError string
	AutoCaptureError, AutoCaptureUpdatedAt string
	AutoCaptureReason, AutoCaptureActor    string
	Activity                               []api.ActivityEvent
	Documents                              []Item
	InboxRetryBusy, Loading, Loaded        bool
	AutoCapture                            *bool
	AutoCaptureVersion                     int64
	AutoCaptureBusy                        bool
	inboxRevision, StateVersion, Request   uint64
	Next                                   time.Time
	Scroll                                 ui.ScrollState
}

func (q *ProjectQueueState) hasExtractionReminder() bool {
	return q.ExtractionReminder != nil && q.ExtractionReminder.Count > 0
}
func (q *ProjectQueueState) projectAutoCapture(p AccessProject) bool {
	if q.AutoCapture != nil && (p.AutoCapture == nil || q.AutoCaptureVersion >= p.AutoCaptureVersion) {
		return *q.AutoCapture
	}
	return p.AutoCapture == nil || *p.AutoCapture
}
func (q *ProjectQueueState) applyAutoCaptureMeta(enabled *bool, version int64, updatedAt, actor, reason string) {
	if enabled != nil && version >= q.AutoCaptureVersion {
		q.AutoCapture, q.AutoCaptureVersion = enabled, version
		q.AutoCaptureUpdatedAt, q.AutoCaptureActor, q.AutoCaptureReason = updatedAt, actor, reason
	}
}
func (q *ProjectQueueState) autoCaptureStatus(p AccessProject, hasError, hasWarning bool) (string, string, string) {
	updatedAt, actor, reason := p.AutoCaptureUpdatedAt, p.AutoCaptureActor, p.AutoCaptureReason
	if q.AutoCapture != nil && (p.AutoCapture == nil || q.AutoCaptureVersion > p.AutoCaptureVersion || (q.AutoCaptureVersion == p.AutoCaptureVersion && q.AutoCaptureUpdatedAt != "")) {
		updatedAt, actor, reason = q.AutoCaptureUpdatedAt, q.AutoCaptureActor, q.AutoCaptureReason
	}
	return formatAutoCaptureStatusForState(q.projectAutoCapture(p), hasError, hasWarning, updatedAt, actor, reason)
}
func formatAutoCaptureStatus(enabled bool, updatedAt, actor, reason string) (string, string, string) {
	return formatAutoCaptureStatusForState(enabled, false, false, updatedAt, actor, reason)
}
func formatAutoCaptureStatusForState(enabled, hasError, hasWarning bool, updatedAt, actor, reason string) (string, string, string) {
	ts := formatEventTimeLocal(updatedAt)
	if enabled {
		desc := ternary(ts != unknownEventTime, "开启于 "+ts+" · ", "") + "新会话将自动采集并异步提炼记忆。"
		switch {
		case hasError:
			return "自动采集已开启 · 存在异常", desc, "fail"
		case hasWarning:
			return "自动采集已开启 · 待确认", desc, "warn"
		default:
			return "自动采集已开启 · 正常", desc, "ok"
		}
	}
	why := ternary(actor == "system", "由系统暂停", ternary(reason == "user_disabled" || actor == "user", "由用户关闭", "原因未记录"))
	return "自动采集已关闭", fmt.Sprintf("自动采集已暂停 · %s · %s；关闭期间的新会话不会自动采集，开启右侧开关可恢复。", ts, why), "neutral"
}

func isExtractionTimeoutCode(code string) bool {
	switch code {
	case "pi_timeout", "codex_timeout", "antigravity_timeout", "engine_timeout":
		return true
	default:
		return false
	}
}

func sanitizeInboxFailureDetail(code, lastErr string) string {
	t := strings.TrimSpace(controlplane.RedactSecretText(lastErr))
	if t == "codex_model_failed" {
		if code == "" || code == "processing_failed" || code == "cli_model_failed" {
			return "cli_model_failed · 本机 CLI 模型提炼请求失败"
		}
		return code + " · 本机 CLI 模型提炼请求失败"
	}
	if strings.Contains(t, "codex_model_failed") {
		t = strings.ReplaceAll(t, "codex_model_failed", "cli_model_failed")
	}
	if code == "processing_failed" && t != "" {
		return t
	}
	if code != "" && !strings.Contains(t, code) {
		if t == "" {
			return code
		}
		return code + " · " + t
	}
	return t
}

func formatQueueExtractionMethod(bridgeKind, provider, model string) string {
	host := ""
	switch strings.ToLower(strings.TrimSpace(bridgeKind)) {
	case "traex":
		host = "TRAE CLI"
	case "codex":
		host = "Codex CLI"
	case "pi":
		host = "pi"
	case "antigravity":
		host = "Antigravity CLI"
	}
	if host == "" {
		switch strings.ToLower(strings.TrimSpace(provider)) {
		case "ollama":
			host = "Ollama"
		case "openai":
			host = "OpenAI"
		case "anthropic":
			host = "Anthropic"
		case "openai_compatible":
			host = "OpenAI 兼容 API"
		case "deepseek":
			host = "DeepSeek"
		case "openrouter":
			host = "OpenRouter"
		default:
			host = strings.TrimSpace(firstNonEmptyText(bridgeKind, provider))
		}
	}
	model = strings.TrimSpace(model)
	switch {
	case host != "" && model != "":
		return host + " · " + model
	case host != "":
		return host
	default:
		return model
	}
}

func formatInboxFailureUI(rawErr, lastErrorAt string, recent []api.InboxFailure) (headline, detail, tech string) {
	headline, detail = readableFailure(rawErr, "采集记录暂未处理完成"), "点击右侧「一键重试」重新处理，或展开技术详情排查。"
	var diag []string
	if len(recent) > 0 {
		f0 := recent[0]
		headline, lastErrorAt, detail = firstNonEmptyText(f0.Summary, headline), firstNonEmptyText(lastErrorAt, f0.LastErrorAt), firstNonEmptyText(f0.NextAction, detail)
		if method0 := formatQueueExtractionMethod(f0.ExtractBridgeKind, f0.ExtractProvider, f0.ExtractModel); method0 != "" {
			detail = "提炼方式：" + method0 + " · " + detail
		}
		for _, f := range recent {
			attempt := ternary(f.ExtractAttemptID != "", "\n提炼尝试 "+f.ExtractAttemptID+ternary(f.ExtractFailedPhase != "", " · "+f.ExtractFailedPhase, ""), "")
			method := formatQueueExtractionMethod(f.ExtractBridgeKind, f.ExtractProvider, f.ExtractModel)
			methodLine := ternary(method != "", "\n提炼方式："+method, "")
			t := sanitizeInboxFailureDetail(f.ErrorCode, f.LastError)
			diag = append(diag, fmt.Sprintf("%s · 尝试 %d 次 · %s%s%s\n%s", f.ID, f.Attempts, formatEventTimeLocal(f.LastErrorAt), attempt, methodLine, t))
		}
	} else if rawErr != "" {
		if strings.Contains(rawErr, "official_extract_failed") {
			headline = "记忆提炼失败，原因未记录"
		} else if strings.Contains(rawErr, "codex_model_failed") {
			headline = "本机 CLI 模型提炼请求失败"
		}
		diag = append(diag, sanitizeInboxFailureDetail("", rawErr))
	}
	return headline, formatEventTimeLocal(lastErrorAt) + " · " + detail, strings.Join(diag, "\n\n")
}

func resetProjectQueue(q *ProjectQueueState) {
	if q != nil {
		q.Request++
		q.Loading, q.Activity, q.Documents, q.PendingDocumentsCount = false, nil, nil, 0
		q.StateVersion++
	}
}

func (a *Controller) queueKey(p AccessProject) string {
	return a.cachedBaseReadingIdentity() + "/" + p.ID + "/" + p.Dataset
}
func (a *Controller) ExistingProjectQueue(p AccessProject) *ProjectQueueState {
	return a.access.Queues[a.queueKey(p)]
}
func (a *Controller) ProjectQueue(p AccessProject) *ProjectQueueState {
	key := a.queueKey(p)
	if q := a.access.Queues[key]; q != nil {
		return q
	}
	q := &ProjectQueueState{}
	setMap(&a.access.Queues, key, q)
	return q
}

func (a *Controller) projectQueue(p AccessProject) *ProjectQueueState {
	q := a.ProjectQueue(p)
	if !q.Loading && !a.access.Busy && (!q.Loaded || !time.Now().Before(q.Next)) && a.canDispatch() {
		a.LoadProjectQueue(q, p)
	}
	return q
}

type projectQueueFetchResult struct {
	inbox      *api.ProjectView
	err        error
	authDenied bool
}

func (a *Controller) LoadProjectQueue(q *ProjectQueueState, p AccessProject) {
	if q.Loading || a.access.Busy || !a.canDispatch() {
		return
	}
	q.Loading = true
	q.Request++
	req, authEpoch, inboxRev, baseID := q.Request, a.authEpoch(), q.inboxRevision, a.cachedBaseReadingIdentity()
	q.Next = time.Now().Add(ternary(q.InboxPending > 0 || q.InboxProcessing > 0 || q.CatalogPublishPending > 0, projectQueueActiveInterval, projectQueueIdleInterval))
	ctrl, hasCtrl := a.accessClient()
	client, setupOnly := a.client, a.config.GenerationSetupOnly
	a.goTimeout(45*time.Second, func(ctx context.Context) func() {
		res := fetchProjectQueue(ctx, p, client, ctrl, hasCtrl, setupOnly)
		return func() { a.applyProjectQueueResult(q, p, req, authEpoch, inboxRev, baseID, res) }
	})
}

func fetchProjectQueue(ctx context.Context, p AccessProject, client Client, ctrl ProjectControlClient, hasCtrl, setupOnly bool) projectQueueFetchResult {
	if !hasCtrl {
		return projectQueueFetchResult{err: fmt.Errorf("控制面服务不可用，请确认服务已启动")}
	}
	if setupOnly {
		return projectQueueFetchResult{}
	}
	if _, _, err := readingIdentityPair(client); err != nil {
		return projectQueueFetchResult{err: err, authDenied: readingAuthDenied(err)}
	}
	apiCl, err := ctrl.apiClient()
	if err != nil {
		return projectQueueFetchResult{err: err}
	}
	callCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	view, err := apiCl.GetProject(callCtx, p.ID)
	if err != nil {
		var apiErr *api.APIError
		return projectQueueFetchResult{err: err, authDenied: readingAuthDenied(err) || IsControlErrorCode(err, 503, "reading_contract_mismatch") || (errors.As(err, &apiErr) && (apiErr.IsUnauthorized() || apiErr.IsForbidden()))}
	}
	if view.ID != p.ID || view.DatasetID != p.Dataset {
		return projectQueueFetchResult{err: errors.New("inbox response does not match the requested project and dataset")}
	}
	return projectQueueFetchResult{inbox: &view}
}

func (a *Controller) applyProjectQueueResult(q *ProjectQueueState, p AccessProject, req, authEpoch, inboxRev uint64, baseID string, res projectQueueFetchResult) {
	if req != q.Request {
		return
	}
	q.Loading = false
	if res.authDenied {
		q.inboxSnapshot, q.DocumentError, q.Activity = inboxSnapshot{}, ControlUserError(res.err), nil
		a.invalidateReading(p.Dataset)
		return
	}
	if authEpoch != a.authEpoch() {
		return
	}
	if _, current, _ := readingIdentityPair(Client{Config: a.client.Config}); baseID != current {
		q.inboxSnapshot, q.Documents, q.Loaded = inboxSnapshot{}, nil, false
		return
	}
	if inbox := res.inbox; inbox != nil {
		if inbox.AutoCaptureVersion > 0 {
			ac := inbox.AutoCapture
			q.applyAutoCaptureMeta(&ac, int64(inbox.AutoCaptureVersion), inbox.AutoCaptureUpdatedAt, inbox.AutoCaptureActor, inbox.AutoCaptureReason)
		}
		if inboxRev == q.inboxRevision {
			q.InboxPending, q.InboxProcessing, q.InboxFailed = inbox.InboxPending, max(inbox.InboxProcessing, inbox.Inbox.Processing), inbox.InboxFailed
			q.ExtractionReminder, q.LastError, q.LastErrorAt, q.RecentFailures = inbox.Inbox.ExtractionReminder, inbox.LastError, inbox.LastErrorAt, inbox.Inbox.RecentFailures
			q.CatalogPublishPending, q.CatalogPublishFailed, q.CatalogPublishError, q.CatalogPublishErrorAt = inbox.Inbox.CatalogPublishPending, inbox.Inbox.CatalogPublishFailed, inbox.Inbox.CatalogPublishError, inbox.Inbox.CatalogPublishErrorAt
			q.FilteredCount, q.RecentFiltered, q.inboxLoaded = max(inbox.FilteredCount, inbox.Inbox.FilteredCount), inbox.RecentFiltered, true
			if len(q.RecentFiltered) == 0 {
				q.RecentFiltered = inbox.Inbox.RecentFiltered
			}
			if !q.hasExtractionReminder() {
				q.ExtractionDismissError = ""
			}
			q.ShowFilteredDetails = q.ShowFilteredDetails && len(q.RecentFiltered) > 1
			if q.InboxFailed == 0 && q.LastError == "" && q.CatalogPublishFailed == 0 {
				q.InboxRetryError, q.ShowFailureTech = "", false
			}
		}
	}
	q.Loaded, q.Activity, q.DocumentError = true, nil, ternary(res.err != nil, "提炼状态暂时无法读取", "")
	if q.InboxPending > 0 || q.InboxProcessing > 0 || q.CatalogPublishPending > 0 {
		if next := time.Now().Add(projectQueueActiveInterval); q.Next.IsZero() || q.Next.After(next) {
			q.Next = next
		}
	}
	q.StateVersion++
	if res.err == nil && res.inbox != nil && res.inbox.CatalogVersion != "" {
		q.KnowledgeCatalogVersion = res.inbox.CatalogVersion
		if a.host.KnowledgeCatalogChanged != nil {
			a.host.KnowledgeCatalogChanged(p.ID, p.Dataset, q.KnowledgeCatalogVersion)
		}
	}
	if inboxRev != q.inboxRevision {
		a.LoadProjectQueue(q, p)
	}
}

func (a *Controller) RetryProjectInbox(q *ProjectQueueState, p AccessProject) {
	a.runProjectInboxAction(q, p, false, "")
}

func (a *Controller) runProjectInboxAction(q *ProjectQueueState, p AccessProject, dismiss bool, fingerprint string) {
	control, ok := a.accessClient()
	if !ok || a.config.GenerationSetupOnly || q.InboxRetryBusy || a.access.Busy || !a.canDispatch() || (dismiss && fingerprint == "") {
		return
	}
	msg := ternary(dismiss, &q.ExtractionDismissError, &q.InboxRetryError)
	identity, baseIdentity, err := readingIdentityPair(a.client)
	if err != nil {
		*msg = "读取身份暂不可用"
		return
	}
	q.InboxRetryBusy, *msg = true, ""
	authEpoch, resp := a.authEpoch(), api.RetryProjectResponse{}
	a.runControl(15*time.Second, control, func(ctx context.Context, client *api.Client) error {
		if dismiss {
			return client.DismissProjectExtractionReminder(ctx, p.ID, fingerprint)
		}
		var err error
		resp, err = client.RetryProjectFailures(ctx, p.ID)
		return err
	}, func(err error) {
		q.InboxRetryBusy = false
		cur, ok := a.accessClient()
		curID, curBase, idErr := readingIdentityPair(a.client)
		if !ok || cur.Config != control.Config || idErr != nil || curBase != baseIdentity || curID != identity || a.authEpoch() != authEpoch || a.config.GenerationSetupOnly {
			return
		}
		if err != nil {
			var rejected *api.APIError
			code := ""
			if errors.As(err, &rejected) && rejected != nil {
				code = rejected.Code
			}
			*msg = ternary(dismiss,
				ternary(code == "extraction_reminder_changed", "提醒内容已变化，请查看刷新后的提醒。", "暂时无法忽略这次提醒，请稍后再试。"),
				firstNonEmptyText(map[string]string{"engine_timeout": "请求引擎超时，请稍后重试。", "engine_unavailable": "采集服务暂不可用，请稍后重试。"}[code], "重试未确认，请刷新后查看队列。"))
		} else if dismiss && q.ExtractionReminder != nil && q.ExtractionReminder.Fingerprint == fingerprint {
			q.ExtractionReminder = &api.ExtractionReminder{}
		} else if !dismiss && resp.Partial {
			*msg = "部分失败项已重新排队，其余项目请刷新后重试。"
		}
		q.inboxRevision++
		q.Next = time.Time{}
		if !q.Loading && !a.access.Busy {
			a.LoadProjectQueue(q, p)
		}
	})
}

func (a *Controller) changeProjectAutoCapture(q *ProjectQueueState, p AccessProject, enabled bool) {
	control, ok := a.accessClient()
	if !ok || a.config.GenerationSetupOnly || !a.canDispatch() || a.access.Busy || q.AutoCaptureBusy {
		return
	}
	q.AutoCaptureBusy, q.AutoCaptureError = true, ""
	identity, result := a.cachedBaseReadingIdentity(), AccessProject{}
	a.runControl(15*time.Second, control, func(ctx context.Context, client *api.Client) error {
		if err := client.ControlSetProjectAutoCapture(ctx, p.ID, enabled, &result); err != nil {
			return err
		}
		if result.ID != p.ID || result.AutoCapture == nil || *result.AutoCapture != enabled || result.AutoCaptureVersion < 1 {
			return fmt.Errorf("自动采集设置回执不完整")
		}
		return nil
	}, func(err error) {
		q.AutoCaptureBusy = false
		if cur, ok := a.accessClient(); !ok || cur.Config != control.Config || a.cachedBaseReadingIdentity() != identity {
			return
		}
		if err == nil {
			q.applyAutoCaptureMeta(result.AutoCapture, result.AutoCaptureVersion, result.AutoCaptureUpdatedAt, result.AutoCaptureActor, result.AutoCaptureReason)
			q.FilteredCount, q.RecentFiltered, q.inboxLoaded = result.FilteredCount, result.RecentFiltered, true
			if q.InboxFailed > 0 {
				q.LastErrorAt = result.LastErrorAt
			}
		} else {
			q.AutoCaptureError = "自动采集设置暂未确认，将重新读取当前设置。"
		}
		q.Next = time.Time{}
		a.RefreshProjectDirectory()
	})
}

// queueWaitingVsActiveNote 说明「等待」与「处理中」的区别，避免把排队中的任务误读为正在运行。
const queueWaitingVsActiveNote = "「等待处理」表示已采集并排队，尚未开始提炼；「正在处理」表示后台引擎已领取并在提炼。"

type ProjectQueueAlert struct {
	ProjectID, ProjectName                string
	ProjectIndex, ActionCount, ErrorCount int
}
// ProjectQueueProgress 区分「处理中」与「等待提炼」：Active 为已被引擎领走或正在同步目录的条目，
// Waiting 为已入队、尚未开始提炼的原始记录与文档；Count = Active + Waiting。
type ProjectQueueProgress struct {
	ProjectID, ProjectName string
	ProjectIndex, Count    int
	Active, Waiting        int
}

// BadgeText 托盘/列表用的单行徽标文案：有处理中条目才说「处理中」，其余明确写「等待提炼」，
// 避免把排队中的任务误报为进行中。
func (p ProjectQueueProgress) BadgeText() string {
	switch {
	case p.Active > 0 && p.Waiting > 0:
		return fmt.Sprintf("%d 项处理中 · %d 项等待", p.Active, p.Waiting)
	case p.Active > 0:
		return fmt.Sprintf("%d 项处理中", p.Active)
	default:
		return fmt.Sprintf("%d 项等待提炼", max(p.Waiting, p.Count))
	}
}

// DotState 有处理中条目时为强调色进行态，仅等待时为中性灰点。
func (p ProjectQueueProgress) DotState() string { return ternary(p.Active > 0, "run", "") }

// BadgeTone 与 DotState 对应：处理中用强调色，等待用中性标签。
func (p ProjectQueueProgress) BadgeTone() string { return ternary(p.Active > 0, "accent", "") }
type ProjectQueueSummary struct {
	Alerts        []ProjectQueueAlert
	Progress      []ProjectQueueProgress
	HasErrorAlert bool
}
type trayFlyoutCache struct {
	summarySig, summaryComputations uint64
	summaryValid                    bool
	summary                         ProjectQueueSummary
}

func (a *Controller) RefreshSidebarQueueIfDue(now time.Time) {
	if !a.windowIsInactive() && !a.windowIsHidden() && !a.coldStartOverviewPending() {
		a.RefreshSidebarQueueForTray(now)
	}
}

func (a *Controller) RefreshSidebarQueueForTray(now time.Time) {
	projects := a.access.Directory.Projects
	if !a.canDispatch() || !a.access.Loaded || a.access.Busy || len(projects) == 0 {
		return
	}
	active := 0
	for _, p := range projects {
		if q := a.ExistingProjectQueue(p); q != nil && q.Loading {
			active++
		}
	}
	start := a.access.SidebarQueueIndex % len(projects)
	for offset := 0; offset < len(projects) && active < 3; offset++ {
		idx := (start + offset) % len(projects)
		p := projects[idx]
		if q := a.ProjectQueue(p); !q.Loading && (!q.Loaded || !now.Before(q.Next)) {
			a.LoadProjectQueue(q, p)
			if q.Loading {
				active++
			}
			a.access.SidebarQueueIndex = (idx + 1) % len(projects)
		}
	}
}

func (a *Controller) traySummaryFingerprint() uint64 {
	h := fnv.New64a()
	for _, p := range a.config.Projects {
		_, _ = fmt.Fprintf(h, "c:%s\x00%s\x00%s\n", p.ID, p.Dataset, p.Name)
	}
	for _, p := range a.access.Directory.Projects {
		_, _ = fmt.Fprintf(h, "p:%s\x00%s\x00%s\x00%t\n", p.ID, p.Dataset, p.Name, p.PolicySyncUnconfirmed())
		if q := a.ExistingProjectQueue(p); q != nil {
			_, _ = fmt.Fprintf(h, "q:%t,%t,%t,%t,%d,%d,%d,%d,%d,%d\n",
				q.Loaded, q.inboxLoaded, q.LastError != "", q.DocumentError != "",
				q.InboxFailed, q.InboxPending, q.InboxProcessing, q.CatalogPublishPending, q.CatalogPublishFailed, max(q.PendingDocumentsCount, len(q.Documents)))
		}
	}
	return h.Sum64()
}

func (a *Controller) TrayQueueSummary() ProjectQueueSummary {
	sig := a.traySummaryFingerprint()
	if a.trayCache.summaryValid && a.trayCache.summarySig == sig {
		return a.trayCache.summary
	}
	var out ProjectQueueSummary
	for _, p := range a.access.Directory.Projects {
		syncUnconfirmed, q, errs, active, waiting := p.PolicySyncUnconfirmed(), a.ExistingProjectQueue(p), 0, 0, 0
		if q != nil {
			if q.InboxFailed > 0 || q.CatalogPublishFailed > 0 || q.LastError != "" || q.DocumentError != "" {
				errs = max(1, q.InboxFailed+q.CatalogPublishFailed)
			}
			if (q.Loaded || q.inboxLoaded) && q.DocumentError == "" {
				active = max(0, q.InboxProcessing) + max(0, q.CatalogPublishPending)
				waiting = max(0, q.InboxPending) + max(q.PendingDocumentsCount, len(q.Documents))
			}
		}
		prog := active + waiting
		if !syncUnconfirmed && errs == 0 && prog == 0 {
			continue
		}
		index, cfgName := -1, ""
		for i, cp := range a.config.Projects {
			if (cp.ID != "" && cp.ID == p.ID) || (cp.Dataset != "" && cp.Dataset == p.Dataset) {
				index, cfgName = i, cp.Name
				break
			}
		}
		name := firstNonEmptyText(p.Name, cfgName, p.ID)
		if syncUnconfirmed || errs > 0 {
			out.Alerts = append(out.Alerts, ProjectQueueAlert{p.ID, name, index, ternary(syncUnconfirmed, 1, 0), errs})
			out.HasErrorAlert = out.HasErrorAlert || errs > 0
		}
		if prog > 0 {
			out.Progress = append(out.Progress, ProjectQueueProgress{p.ID, name, index, prog, active, waiting})
		}
	}
	a.trayCache.summarySig, a.trayCache.summaryValid, a.trayCache.summary = sig, true, out
	a.trayCache.summaryComputations++
	return out
}

func (a *Controller) reconcileProjectQueuesFromMonitor(rows []MonitorProjectQueueSummary) {
	for _, p := range a.access.Directory.Projects {
		for _, row := range rows {
			if (row.ProjectID != "" && row.ProjectID == p.ID) || (row.DatasetID != "" && row.DatasetID == p.Dataset) {
				q := a.ProjectQueue(p)
				if !q.inboxLoaded || q.InboxPending != row.Pending || q.InboxProcessing != row.Processing ||
					q.InboxFailed != row.Failed || q.CatalogPublishPending != row.PublishPending || q.CatalogPublishFailed != row.PublishFailed {
					q.InboxPending, q.InboxProcessing, q.InboxFailed, q.CatalogPublishPending, q.CatalogPublishFailed, q.inboxLoaded = row.Pending, row.Processing, row.Failed, row.PublishPending, row.PublishFailed, true
					q.StateVersion++
				}
				break
			}
		}
	}
}

func (a *Controller) queueActionDisabled(busy bool) bool {
	return busy || a.access.Busy || a.config.ProjectControl == nil || !a.canDispatch()
}

func (a *Controller) projectPermissionCard(c *ui.Context, p AccessProject, agent AccessAgent) {
	tok, key := a.tokens(), p.ID+"/"+agent.ID
	actual := p.EffectivePolicy(a.access.Directory.Defaults, agent)
	kitui.Row(c, tok, kitui.RowOptions{
		Key: "permission-row-" + key, Title: AccessAgentLabel(agent), Desc: accessTierDesc(actual.Access),
		Leading: func() { agentLogo(tok, c, accessAgentIcon(agent), 20) },
		Control: func() {
			if a.access.AccessErrors[key] == "" && time.Now().Before(a.access.PermissionSaved[key]) {
				kitui.Text(c, tok, "已保存", kitui.RoleMeta).TextColor(tok.OK).SingleLine()
			}
			a.agentPolicyEditor(c, p, agent)
		},
	})
}

func (a *Controller) projectQueueSection(c *ui.Context, p AccessProject) {
	tok, q, setupOnly := a.tokens(), a.projectQueue(p), a.config.GenerationSetupOnly
	enabled := q.projectAutoCapture(p)
	failed, publishPending, publishFailed := q.InboxFailed > 0 || q.LastError != "", q.CatalogPublishPending > 0, q.CatalogPublishFailed > 0
	healthy := !setupOnly && q.Loaded && !failed && !publishPending && !publishFailed &&
		q.InboxPending == 0 && q.InboxProcessing == 0 && !q.hasExtractionReminder() && max(q.PendingDocumentsCount, len(q.Documents)) == 0 &&
		q.DocumentError == "" && q.AutoCaptureError == "" && !p.PolicySyncUnconfirmed()
	filteredCount, filtered := q.FilteredCount, q.RecentFiltered
	if !q.inboxLoaded && filteredCount == 0 && len(filtered) == 0 && q.DocumentError == "" {
		filteredCount, filtered = p.FilteredCount, p.RecentFiltered
	}
	retryDisabled := a.queueActionDisabled(q.InboxRetryBusy)
	section := kitui.Group(c.Key("project-queue-section-"+p.ID), tok, "消息与采集状态", "", nil, func() {
		if setupOnly {
			kitui.Row(c, tok, kitui.RowOptions{
				Key: "proj-queue-setup-" + p.ID, Title: "待配置记忆提炼", Desc: "完成记忆提炼配置后，将自动整理该项目的会话记忆。",
				Control: func() { kitui.SmallButton(c, tok, "立即配置", nil, a.openSettingsFromDeferredBanner) },
			})
			return
		}
		hasError := failed || publishFailed || q.DocumentError != "" || q.AutoCaptureError != ""
		hasWarning := q.hasExtractionReminder() || p.PolicySyncUnconfirmed()
		title, desc, tone := q.autoCaptureStatus(p, hasError, hasWarning)
		statusDotRow(c, tok, "proj-capture-status-"+p.ID, title, desc, tone, func() {
			kitui.Switch(c, tok, "proj-autosave-"+p.ID, &enabled, "", func() { a.changeProjectAutoCapture(q, p, enabled) }).Label("自动采集").Disabled(a.queueActionDisabled(q.AutoCaptureBusy))
			kitui.SmallButton(c, tok, "刷新", kitui.IconRefresh, func() { a.LoadProjectQueue(q, p) }).Disabled(q.Loading || a.access.Busy)
		})
		if filteredCount > 0 || len(filtered) > 0 {
			statusDotRow(c, tok, "proj-filtered-"+p.ID, "因采集规则未采集", filteredCaptureDescription(filtered), "warn", func() {
				if len(filtered) > 1 {
					kitui.SmallButton(c, tok, ternary(q.ShowFilteredDetails, "收起近期记录", "查看近期记录"), nil, func() { q.ShowFilteredDetails = !q.ShowFilteredDetails })
				}
			})
			if q.ShowFilteredDetails {
				for _, ev := range filtered {
					kitui.Row(c, tok, kitui.RowOptions{Key: "proj-filter-event-" + ev.ID, Title: formatEventTimeLocal(ev.OccurredAt), Desc: normalizeFilteredDisplayText(ev.Reason), Control: func() { kitui.Badge(c, tok, ev.Rule, "warn") }})
				}
			}
		}
		if healthy {
			return
		}
		if p.PolicySyncUnconfirmed() {
			statusDotRow(c, tok, "proj-policy-sync-"+p.ID, "项目权限同步待确认", "", "warn", func() {
				kitui.SmallButton(c, tok, "重新同步", nil, func() {
					a.mutateAccess(func(ctx context.Context, client *api.Client, rev int64) (AccessDirectory, error) {
						var dir AccessDirectory
						return dir, client.ControlReconcileProject(ctx, rev, p.ID, &dir)
					}, func() { q.Next = time.Time{} })
				}).Disabled(a.access.Busy)
			})
		}
		if failed {
			headline, detail, tech := formatInboxFailureUI(q.LastError, q.LastErrorAt, q.RecentFailures)
			highEffortTimeout := false
			timeoutEffort := ""
			if len(q.RecentFailures) > 0 && isExtractionTimeoutCode(q.RecentFailures[0].ErrorCode) {
				if _, _, eff, controllable := activeAgentEffectiveEffort(a.integrations.Generation); controllable && agents.IsHighReasoningEffort(eff) {
					highEffortTimeout = true
					timeoutEffort = eff
				}
			}
			desc := headline + " · " + detail
			if highEffortTimeout {
				desc += fmt.Sprintf(" 当前开启了高思考（%s），容易导致等待超时，建议先调低思考强度再重试。", timeoutEffort)
			}
			ui.Column(c.Key("proj-inbox-failure-item-" + p.ID)).FillWidth().Gap(0).Children(func() {
				kitui.Row(c, tok, kitui.RowOptions{
					Key: "proj-inbox-failure-" + p.ID, Title: ternary(q.InboxFailed > 0, fmt.Sprintf("记忆提炼有 %d 项失败", q.InboxFailed), "最近记忆提炼失败"),
					Error: q.InboxRetryError, LeadingAlignTop: true, Leading: func() { kitui.StatusDot(c, tok, "fail") },
					DescExtra: func() { kitui.Text(c, tok, desc, kitui.RoleBody).FillWidth().MinWidth(0) },
					Control: func() {
						if len(q.RecentFailures) > 0 && q.RecentFailures[0].ErrorCode == "codex_model_unavailable" {
							kitui.SmallButton(c, tok, "打开提炼设置", nil, a.openSettingsFromDeferredBanner)
						} else if highEffortTimeout {
							kitui.SmallButton(c, tok, "调低思考强度", nil, a.openActiveAgentEffortSettings)
						}
						if tech != "" {
							kitui.SmallButton(c, tok, ternary(q.ShowFailureTech, "收起技术详情", "查看技术详情"), nil, func() { q.ShowFailureTech = !q.ShowFailureTech })
						}
						kitui.SmallPrimaryButton(c, tok, "一键重试", func() { a.RetryProjectInbox(q, p) }).Disabled(retryDisabled)
					},
				})
				if q.ShowFailureTech && tech != "" {
					ui.Column(c.Key("proj-inbox-tech-"+p.ID)).FillWidth().Padding(0, kitui.Sp4, kitui.Sp3, kitui.Sp4+kitui.Sp5).Children(func() {
						kitui.Text(c, tok, tech, kitui.RoleBody).FillWidth().MinWidth(0).Padding(kitui.Sp2, kitui.Sp3).Background(tok.Bg).Border(1, tok.Border).Radius(kitui.Radius)
					})
				}
			})
		}
		if q.InboxProcessing > 0 || q.InboxPending > 0 {
			pt := ternary(q.InboxProcessing > 0 && q.InboxPending > 0, fmt.Sprintf("正在处理 %d 条，另有 %d 条等待处理", q.InboxProcessing, q.InboxPending),
				ternary(q.InboxProcessing > 0, fmt.Sprintf("有 %d 条原始记录正在处理", q.InboxProcessing), fmt.Sprintf("有 %d 条原始记录等待处理", q.InboxPending)))
			statusDotRow(c, tok, "proj-inbox-pending-"+p.ID, pt, queueWaitingVsActiveNote, ternary(q.InboxProcessing > 0, "run", ""), nil)
		}
		if r := q.ExtractionReminder; r != nil && r.Count > 0 {
			desc := ternary(r.Interrupted == r.Count, "整理记忆时与后台的连接中断了，可能是服务退出或电脑重启所致。",
				ternary(r.Interrupted > 0, fmt.Sprintf("其中 %d 条在整理记忆时与后台服务的连接中断，其余消息的提炼结果也暂未确认。", r.Interrupted), "后台没有留下可确认的提炼结果。"))
			desc += ternary(r.Archived == r.Count, "原文已保存。", ternary(r.Archived > 0, fmt.Sprintf("其中 %d 条原文已保存。", r.Archived), ""))
			kitui.Row(c, tok, kitui.RowOptions{
				Key: "proj-extract-unconfirmed-" + p.ID, Title: fmt.Sprintf("有 %d 条消息的提炼结果未确认", r.Count),
				DescExtra: func() { kitui.Text(c, tok, desc, kitui.RoleBody).FillWidth().MinWidth(0) }, Error: q.ExtractionDismissError,
				LeadingAlignTop: true, Leading: func() { kitui.StatusDot(c, tok, "warn") },
				Control: func() {
					kitui.SmallButton(c, tok, "忽略本次提醒", nil, func() { a.runProjectInboxAction(q, p, true, r.Fingerprint) }).Disabled(retryDisabled)
				},
			})
		}
		if publishPending {
			statusDotRow(c, tok, "proj-catalog-publish-pending-"+p.ID, "记忆已生成，目录待更新", fmt.Sprintf("有 %d 项目录更新正在等待同步。", q.CatalogPublishPending), "run", nil)
		}
		if publishFailed {
			desc := firstNonEmptyText(q.CatalogPublishError, "记忆已写入引擎，但本地列表索引尚未同步完成。")
			if ts := formatEventTimeLocal(q.CatalogPublishErrorAt); ts != "" {
				desc += " · " + ts
			}
			kitui.Row(c, tok, kitui.RowOptions{
				Key: "proj-catalog-publish-failed-" + p.ID, Title: "记忆已保存，列表更新失败", Desc: desc, Error: q.InboxRetryError,
				LeadingAlignTop: true, Leading: func() { kitui.StatusDot(c, tok, "warn") },
				Control: func() {
					kitui.SmallPrimaryButton(c, tok, "重试更新列表", func() { a.RetryProjectInbox(q, p) }).Disabled(retryDisabled)
				},
			})
		}
		if count := max(q.PendingDocumentsCount, len(q.Documents)); q.Loaded && q.DocumentError == "" && count > 0 {
			statusDotRow(c, tok, "proj-doc-pending-"+p.ID, fmt.Sprintf("有 %d 份文档等待提炼", count), ternary(q.InboxProcessing == 0 && q.InboxPending == 0, queueWaitingVsActiveNote, ""), "", nil)
		}
		for _, message := range []string{q.DocumentError, q.AutoCaptureError} {
			if message != "" {
				paddedMetaRow(c, tok, message, tok.Danger)
			}
		}
		if !q.Loaded && !failed && !publishPending && !publishFailed && q.InboxPending == 0 && q.InboxProcessing == 0 {
			kitui.SkeletonRow(c, tok, 1, false, false)
		}
	})
	if a.access.RevealQueueProject == p.ID {
		section.ScrollIntoView()
		a.access.RevealQueueProject = ""
	}
}
