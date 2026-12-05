package settings

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/fnv"
	"strings"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/zwhu/memlane/app/api"
	kitui "github.com/zwhu/memlane/kit/ui"
)

type BacklogJob struct {
	ProcessingActive    int    `json:"processing_active"`
	ProcessingPartial   int    `json:"processing_partial"`
	Automatic           bool   `json:"automatic"`
	ProcessingPending   int    `json:"processing_pending"`
	ReviewFailed        int    `json:"review_failed"`
	Operation           string `json:"operation_id"`
	Status              string `json:"status"`
	Reason              string `json:"reason"`
	Saved               int    `json:"saved"`
	Handled             int    `json:"handled"`
	Isolated            int    `json:"isolated"`
	Remaining           int    `json:"remaining"`
	Total               int    `json:"total"`
	ProcessingSubmitted int    `json:"processing_submitted"`
	ProcessingFailed    int    `json:"processing_failed"`
	ProcessingDisabled  int    `json:"processing_disabled"`
}

func (j *BacklogJob) active() bool {
	if j == nil {
		return false
	}
	switch j.Status {
	case "queued", "reviewing", "running", "waiting", "stopping", "processing":
		return true
	}
	return false
}

type ProjectQueueState struct {
	InboxPending, InboxProcessing, InboxFailed int
	ExtractionUnconfirmed                      int
	ExtractionChecked                          int
	ExtractionCheckedArchived                  int
	ExtractionReminder                         *api.ExtractionReminder
	LastError, LastErrorAt                     string
	RecentFailures                             []api.InboxFailure
	CatalogPublishPending                      int
	CatalogPublishFailed                       int
	CatalogPublishError, CatalogPublishErrorAt string
	FilteredCount                              int
	RecentFiltered                             []api.CaptureFilterEvent
	ShowFailureTech, ShowFilteredDetails       bool
	inboxLoaded, InboxRetryBusy                bool
	InboxRetryError                            string
	ExtractionCheckError                       string
	ExtractionDismissError                     string
	inboxRevision                              uint64
	KnowledgeCatalogVersion                    string
	PendingDocumentsCount                      int
	StateVersion                               uint64
	Scroll                                     ui.ScrollState
	Activity                                   []overviewEvent
	ActivityError                              string
	Loading, Loaded                            bool
	Request                                    uint64
	Next                                       time.Time
	Documents                                  []Item
	DocumentError                              string
	Offset                                     int
	Backlog                                    *BacklogJob
	AutoCapture                                *bool
	AutoCaptureVersion                         int64
	AutoCaptureBusy                            bool
	AutoCaptureError                           string
	BacklogLoading, BacklogBusy, BacklogLoaded bool
	BacklogNext                                time.Time
	BacklogError, BacklogOperation             string
	AutoCaptureUpdatedAt, AutoCaptureReason    string
	AutoCaptureActor                           string
}

func (q *ProjectQueueState) hasExtractionReminder() bool {
	if q.ExtractionReminder != nil {
		return q.ExtractionReminder.Count > 0
	}
	return q.ExtractionUnconfirmed > 0
}

func (q *ProjectQueueState) projectAutoCapture(p AccessProject) bool {
	if q.AutoCapture != nil && (p.AutoCapture == nil || q.AutoCaptureVersion >= p.AutoCaptureVersion) {
		return *q.AutoCapture
	}
	return p.AutoCapture == nil || *p.AutoCapture
}

func (q *ProjectQueueState) applyAutoCapture(enabled *bool, version int64) {
	if enabled != nil && version >= q.AutoCaptureVersion {
		if version > q.AutoCaptureVersion {
			q.AutoCaptureUpdatedAt, q.AutoCaptureActor, q.AutoCaptureReason = "", "", ""
		}
		q.AutoCapture, q.AutoCaptureVersion = enabled, version
	}
}

func (q *ProjectQueueState) applyAutoCaptureMeta(enabled *bool, version int64, updatedAt, actor, reason string) {
	if enabled != nil && version >= q.AutoCaptureVersion {
		q.applyAutoCapture(enabled, version)
		q.AutoCaptureUpdatedAt, q.AutoCaptureActor, q.AutoCaptureReason = updatedAt, actor, reason
	}
}

func (q *ProjectQueueState) autoCaptureStatus(p AccessProject) (string, string, string) {
	updatedAt, actor, reason := p.AutoCaptureUpdatedAt, p.AutoCaptureActor, p.AutoCaptureReason
	if q.AutoCapture != nil && (p.AutoCapture == nil || q.AutoCaptureVersion > p.AutoCaptureVersion ||
		(q.AutoCaptureVersion == p.AutoCaptureVersion && q.AutoCaptureUpdatedAt != "")) {
		updatedAt, actor, reason = q.AutoCaptureUpdatedAt, q.AutoCaptureActor, q.AutoCaptureReason
	}
	return formatAutoCaptureStatus(q.projectAutoCapture(p), updatedAt, actor, reason)
}

func (q *ProjectQueueState) clearInboxStatus() {
	q.InboxPending, q.InboxProcessing, q.InboxFailed, q.LastError, q.InboxRetryError = 0, 0, 0, "", ""
	q.LastErrorAt, q.RecentFailures, q.ExtractionUnconfirmed = "", nil, 0
	q.ExtractionChecked, q.ExtractionCheckedArchived, q.ExtractionCheckError, q.ExtractionDismissError = 0, 0, "", ""
	q.ExtractionReminder = nil
	q.CatalogPublishPending, q.CatalogPublishFailed, q.CatalogPublishError, q.CatalogPublishErrorAt = 0, 0, "", ""
	q.FilteredCount, q.RecentFiltered, q.inboxLoaded, q.ShowFailureTech, q.ShowFilteredDetails = 0, nil, false, false, false
}

func resetProjectQueue(q *ProjectQueueState) {
	if q == nil {
		return
	}
	q.Request++
	q.Loading, q.Activity, q.Documents, q.PendingDocumentsCount = false, nil, nil, 0
	q.StateVersion++
}

func (a *Controller) ExistingProjectQueue(p AccessProject) *ProjectQueueState {
	if a.access.Queues == nil {
		return nil
	}
	return a.access.Queues[a.cachedBaseReadingIdentity()+"/"+p.ID+"/"+p.Dataset]
}

func (a *Controller) ProjectQueue(p AccessProject) *ProjectQueueState {
	if a.access.Queues == nil {
		a.access.Queues = map[string]*ProjectQueueState{}
	}
	key := a.cachedBaseReadingIdentity() + "/" + p.ID + "/" + p.Dataset
	if q := a.access.Queues[key]; q != nil {
		return q
	}
	q := &ProjectQueueState{}
	a.access.Queues[key] = q
	return q
}

func (a *Controller) projectQueueStateFor(p AccessProject) *ProjectQueueState { return a.ProjectQueue(p) }

const (
	projectQueueIdleInterval   = 30 * time.Second
	projectQueueActiveInterval = 5 * time.Second
)

func (a *Controller) projectQueue(p AccessProject) *ProjectQueueState {
	q := a.ProjectQueue(p)
	if !q.Loading && !a.access.Busy && (!q.Loaded || !time.Now().Before(q.Next)) && a.canDispatch() {
		a.LoadProjectQueue(q, p)
	}
	return q
}

type projectQueueFetchInput struct {
	project                 AccessProject
	client                  Client
	control                 *ProjectControlConfig
	setupOnly, refreshInbox bool
}

type projectQueueSnapshot struct {
	setupOnly, gateway, authDenied, v2SummaryOK bool
	inbox                                       *api.ProjectView
	v2Summary                                   ProjectMessageSummary
	summaryBacklogErr, knowledgeVersion         string
	pendingDocumentsCount                       int
	documentErr, activityErr                    error
	activity                                    []activityRow
}

type projectQueueApplyMeta struct {
	request, authEpoch, inboxRevision uint64
	baseIdentity                      string
}

type projectQueueReconciled struct {
	AuthDenied, UpdateBacklog                          bool
	AuthDeniedError, BacklogError, ActivityError       string
	DocumentError, KnowledgeCatalogVersion             string
	Backlog                                            *BacklogJob
	Activity                                           []overviewEvent
	PendingDocumentsCount                              int
}

func (a *Controller) LoadProjectQueue(q *ProjectQueueState, p AccessProject) {
	if q.Loading || a.access.Busy || !a.canDispatch() {
		return
	}
	q.Loading = true
	q.Request++
	req, authEpoch := q.Request, a.authEpoch()
	q.Next = time.Now().Add(projectQueueIdleInterval)
	if q.InboxPending > 0 || q.InboxProcessing > 0 || q.CatalogPublishPending > 0 || q.Backlog.active() {
		q.Next = time.Now().Add(projectQueueActiveInterval)
	}
	baseIdentity := a.cachedBaseReadingIdentity()
	var control *ProjectControlConfig
	if ctrl, ok := a.accessClient(); ok {
		cfg := ctrl.Config
		control = &cfg
	}
	in := projectQueueFetchInput{project: p, client: a.client, control: control, setupOnly: a.isSetupOnlyRuntime(), refreshInbox: q.inboxRevision > 0}
	meta := projectQueueApplyMeta{request: req, authEpoch: authEpoch, inboxRevision: q.inboxRevision, baseIdentity: baseIdentity}
	update := a.dispatch
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
		defer cancel()
		snap := a.fetchProjectQueueSnapshot(ctx, in)
		rec := reconcileProjectQueueState(p, snap)
		update(func() { a.applyProjectQueueResult(q, p, meta, snap, rec) })
	}()
}

func (a *Controller) fetchProjectQueueSnapshot(ctx context.Context, in projectQueueFetchInput) projectQueueSnapshot {
	snap := projectQueueSnapshot{setupOnly: in.setupOnly}
	a.fetchProjectQueueSummary(ctx, in, &snap)
	snap.authDenied = readingAuthDenied(snap.documentErr) || readingAuthDenied(snap.activityErr) ||
		IsControlErrorCode(snap.documentErr, 503, "reading_contract_mismatch")
	if !in.setupOnly && in.control != nil && !snap.authDenied && (snap.gateway || !snap.v2SummaryOK || in.refreshInbox) {
		var err error
		snap.inbox, err = fetchProjectInbox(ctx, in)
		if err == nil && isControlNotFound(snap.documentErr) {
			snap.documentErr, snap.activityErr = nil, nil
		}
		if err != nil {
			if snap.gateway {
				snap.documentErr = err
			}
			var apiErr *api.APIError
			if errors.As(err, &apiErr) && (apiErr.IsUnauthorized() || apiErr.IsForbidden()) {
				snap.authDenied, snap.documentErr = true, err
			}
		}
	}
	return snap
}

func fetchProjectInbox(ctx context.Context, in projectQueueFetchInput) (*api.ProjectView, error) {
	if _, err := readingIdentity(in.client); err != nil {
		return nil, err
	}
	client, err := newAppAPIClient(ProjectControlClient{Config: *in.control, HTTP: in.client.HTTP})
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	inbox, err := client.GetProject(ctx, in.project.ID)
	if err != nil {
		return nil, err
	}
	if inbox.ID != in.project.ID || inbox.DatasetID != in.project.Dataset {
		return nil, errors.New("inbox response does not match the requested project and dataset")
	}
	return &inbox, nil
}

func (a *Controller) fetchProjectQueueSummary(ctx context.Context, in projectQueueFetchInput, snap *projectQueueSnapshot) {
	if in.control == nil {
		err := fmt.Errorf("控制面服务不可用，请确认服务已启动")
		snap.documentErr, snap.activityErr = err, err
		return
	}
	summaryCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	manager := ProjectControlClient{Config: *in.control, HTTP: in.client.HTTP}
	if err := manager.RequireReadingContract(summaryCtx); err != nil {
		snap.documentErr, snap.activityErr = err, err
		return
	}
	if !in.setupOnly {
		gateway, err := manager.ProbeFeature(summaryCtx, "async_capture")
		if err != nil {
			snap.documentErr, snap.activityErr = err, err
			return
		}
		if gateway {
			snap.gateway = true
			return
		}
	}
	v2Res, v2Err := manager.projectMessageSummaryV2(summaryCtx, in.project.ID)
	if v2Err != nil {
		snap.documentErr, snap.activityErr = v2Err, v2Err
		return
	}
	snap.v2Summary, snap.v2SummaryOK, snap.summaryBacklogErr = v2Res, true, v2Res.Errors["backlog"]
	if msg := v2Res.Errors["documents"]; msg != "" {
		snap.documentErr = fmt.Errorf("%s", msg)
	} else {
		snap.pendingDocumentsCount, snap.knowledgeVersion = v2Res.PendingDocumentsCount, v2Res.KnowledgeCatalogVersion
	}
	if msg := v2Res.Errors["activity"]; msg != "" {
		snap.activityErr = fmt.Errorf("%s", msg)
	} else {
		snap.activity = v2Res.Activity
	}
}

func reconcileProjectQueueState(p AccessProject, snap projectQueueSnapshot) projectQueueReconciled {
	rec := projectQueueReconciled{AuthDenied: snap.authDenied}
	if rec.AuthDenied {
		rec.AuthDeniedError = ControlUserError(snap.documentErr)
		return rec
	}
	if snap.v2SummaryOK {
		rec.UpdateBacklog = snap.summaryBacklogErr == ""
		if rec.UpdateBacklog {
			rec.Backlog = snap.v2Summary.Backlog
		} else if !snap.setupOnly {
			rec.BacklogError = "后台采集状态暂时无法读取；任务不会因此重复启动"
		}
	}
	if snap.activityErr != nil {
		rec.ActivityError = "近期提炼记录暂时无法读取"
	} else {
		var rows []activityRow
		for _, row := range snap.activity {
			if row.Dataset == p.Dataset {
				rows = append(rows, row)
			}
		}
		for _, ev := range aggregateActivity(rows, []Project{{ID: p.ID, Name: p.Name, Dataset: p.Dataset}}) {
			if ev.Title == "提炼记忆" || ev.Title == "处理记忆" || ev.Title == "整理知识" || ev.Title == "整理记忆" {
				rec.Activity = append(rec.Activity, ev)
			}
		}
	}
	if snap.documentErr != nil {
		rec.DocumentError = "提炼状态暂时无法读取"
		return rec
	}
	rec.PendingDocumentsCount, rec.KnowledgeCatalogVersion = snap.pendingDocumentsCount, snap.knowledgeVersion
	if snap.gateway && snap.inbox != nil {
		rec.KnowledgeCatalogVersion = snap.inbox.CatalogVersion
	}
	return rec
}

func (a *Controller) applyProjectQueueResult(q *ProjectQueueState, p AccessProject, meta projectQueueApplyMeta, snap projectQueueSnapshot, rec projectQueueReconciled) {
	if meta.request != q.Request {
		return
	}
	q.Loading = false
	if rec.AuthDenied {
		q.clearInboxStatus()
		q.DocumentError, q.Activity = rec.AuthDeniedError, nil
		a.invalidateReading(p.Dataset)
		return
	}
	if meta.authEpoch != a.authEpoch() {
		return
	}
	if _, current, _ := readingIdentityPair(Client{Config: a.client.Config}); meta.baseIdentity != current {
		q.clearInboxStatus()
		q.Documents, q.Loaded = nil, false
		return
	}
	if snap.inbox != nil && snap.inbox.AutoCaptureVersion > 0 {
		ac := snap.inbox.AutoCapture
		q.applyAutoCaptureMeta(&ac, int64(snap.inbox.AutoCaptureVersion), snap.inbox.AutoCaptureUpdatedAt, snap.inbox.AutoCaptureActor, snap.inbox.AutoCaptureReason)
	}
	if snap.inbox != nil && meta.inboxRevision == q.inboxRevision {
		in := snap.inbox
		q.InboxPending, q.InboxProcessing, q.InboxFailed = in.InboxPending, max(in.InboxProcessing, in.Inbox.Processing), in.InboxFailed
		q.ExtractionReminder = in.Inbox.ExtractionReminder
		if q.ExtractionReminder == nil || q.ExtractionReminder.Count == 0 {
			q.ExtractionDismissError = ""
		}
		q.ExtractionUnconfirmed, q.ExtractionChecked, q.ExtractionCheckedArchived = in.Inbox.ExtractionUnconfirmed, in.Inbox.ExtractionChecked, in.Inbox.ExtractionCheckedArchived
		if q.ExtractionUnconfirmed == 0 {
			q.ExtractionCheckError = ""
		}
		q.LastError, q.LastErrorAt, q.RecentFailures = in.LastError, in.LastErrorAt, in.Inbox.RecentFailures
		q.CatalogPublishPending, q.CatalogPublishFailed, q.CatalogPublishError, q.CatalogPublishErrorAt = in.Inbox.CatalogPublishPending, in.Inbox.CatalogPublishFailed, in.Inbox.CatalogPublishError, in.Inbox.CatalogPublishErrorAt
		q.FilteredCount, q.RecentFiltered, q.inboxLoaded = max(in.FilteredCount, in.Inbox.FilteredCount), in.RecentFiltered, true
		if len(q.RecentFiltered) == 0 {
			q.RecentFiltered = in.Inbox.RecentFiltered
		}
		if len(q.RecentFiltered) <= 1 {
			q.ShowFilteredDetails = false
		}
		if q.InboxFailed == 0 && q.LastError == "" && q.CatalogPublishFailed == 0 {
			q.InboxRetryError, q.ShowFailureTech = "", false
		}
	}
	if a.isSetupOnlyRuntime() {
		q.BacklogError = ""
	} else if snap.v2SummaryOK {
		q.BacklogError = rec.BacklogError
	}
	if snap.v2SummaryOK {
		q.applyAutoCapture(snap.v2Summary.AutoCapture, snap.v2Summary.AutoCaptureVersion)
		if rec.UpdateBacklog {
			q.Backlog, q.BacklogLoaded = rec.Backlog, true
		}
	}
	q.Loaded, q.ActivityError, q.DocumentError = true, rec.ActivityError, rec.DocumentError
	if rec.ActivityError == "" {
		q.Activity = rec.Activity
	}
	if rec.DocumentError == "" {
		if snap.v2SummaryOK {
			q.PendingDocumentsCount = rec.PendingDocumentsCount
			if q.PendingDocumentsCount == 0 {
				q.Documents, q.Offset = nil, 0
			}
		}
		if rec.KnowledgeCatalogVersion != "" {
			q.KnowledgeCatalogVersion = rec.KnowledgeCatalogVersion
		}
	}
	if q.InboxPending > 0 || q.InboxProcessing > 0 || q.CatalogPublishPending > 0 || q.Backlog.active() {
		if activeNext := time.Now().Add(projectQueueActiveInterval); q.Next.IsZero() || q.Next.After(activeNext) {
			q.Next = activeNext
		}
	}
	q.StateVersion++
	if rec.DocumentError == "" && rec.KnowledgeCatalogVersion != "" {
		a.handleKnowledgeCatalogVersionChanged(p.ID, p.Dataset, q.KnowledgeCatalogVersion)
	}
	if meta.inboxRevision != q.inboxRevision {
		a.LoadProjectQueue(q, p)
	}
}

// --- Inbox & auto-capture mutations ---

type projectInboxAction int

const (
	retryInboxFailures projectInboxAction = iota
	reconcileInboxExtractions
	dismissExtractionReminder
)

func (a *Controller) RetryProjectInbox(q *ProjectQueueState, p AccessProject) {
	a.runProjectInboxAction(q, p, retryInboxFailures, "")
}

func (a *Controller) ReconcileProjectInbox(q *ProjectQueueState, p AccessProject) {
	a.runProjectInboxAction(q, p, reconcileInboxExtractions, "")
}

func (a *Controller) runProjectInboxAction(q *ProjectQueueState, p AccessProject, action projectInboxAction, fingerprint string) {
	control, ok := a.accessClient()
	if !ok || a.isSetupOnlyRuntime() || q.InboxRetryBusy || a.access.Busy || !a.canDispatch() {
		return
	}
	message := &q.InboxRetryError
	switch action {
	case reconcileInboxExtractions:
		message = &q.ExtractionCheckError
	case dismissExtractionReminder:
		if fingerprint == "" {
			return
		}
		message = &q.ExtractionDismissError
	}
	identity, baseIdentity, err := readingIdentityPair(a.client)
	if err != nil {
		*message = "读取身份暂不可用"
		return
	}
	q.InboxRetryBusy, *message = true, ""
	authEpoch, update := a.authEpoch(), a.dispatch
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		client, err := newAppAPIClient(control)
		var resp api.RetryProjectResponse
		if err == nil {
			switch action {
			case reconcileInboxExtractions:
				resp, err = client.ReconcileProjectExtractions(ctx, p.ID)
			case dismissExtractionReminder:
				err = client.DismissProjectExtractionReminder(ctx, p.ID, fingerprint)
			case retryInboxFailures:
				resp, err = client.RetryProjectFailures(ctx, p.ID)
			}
		}
		update(func() {
			q.InboxRetryBusy = false
			cur, ok := a.accessClient()
			curID, curBase, idErr := readingIdentityPair(a.client)
			if !ok || cur.Config != control.Config || idErr != nil || curBase != baseIdentity ||
				curID != identity || a.authEpoch() != authEpoch || a.isSetupOnlyRuntime() {
				return
			}
			if err != nil {
				*message = projectInboxActionError(action, err)
			} else if action == dismissExtractionReminder && q.ExtractionReminder != nil && q.ExtractionReminder.Fingerprint == fingerprint {
				q.ExtractionReminder = &api.ExtractionReminder{}
			} else if resp.Partial && action == retryInboxFailures {
				*message = "部分失败项已重新排队，其余项目请刷新后重试。"
			}
			q.inboxRevision++
			q.Next = time.Time{}
			if !q.Loading && !a.access.Busy {
				a.LoadProjectQueue(q, p)
			}
		})
	}()
}

func projectInboxActionError(action projectInboxAction, err error) string {
	var rejected *api.APIError
	errors.As(err, &rejected)
	switch action {
	case dismissExtractionReminder:
		if rejected != nil && rejected.Code == "extraction_reminder_changed" {
			return "提醒内容已变化，请查看刷新后的提醒。"
		}
		return "暂时无法忽略这次提醒，请稍后再试。"
	case reconcileInboxExtractions:
		if rejected != nil && rejected.Code == "engine_timeout" {
			return "读取引擎回执超时，原结果仍待核对。"
		}
		return "暂时无法核对提炼结果，请稍后再核对。"
	default:
		if rejected != nil && rejected.Code == "engine_timeout" {
			return "请求引擎超时，请稍后重试。"
		}
		if rejected != nil && rejected.Code == "engine_unavailable" {
			return "采集服务暂不可用，请稍后重试。"
		}
		return "重试未确认，请刷新后查看队列。"
	}
}

func (a *Controller) changeProjectAutoCapture(q *ProjectQueueState, p AccessProject, enabled bool) {
	client, ok := a.accessClient()
	if !ok || a.isSetupOnlyRuntime() || !a.canDispatch() || a.access.Busy || q.AutoCaptureBusy {
		return
	}
	q.AutoCaptureBusy, q.AutoCaptureError = true, ""
	identity, update := a.cachedBaseReadingIdentity(), a.dispatch
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		result, err := client.SetProjectAutoCapture(ctx, p.ID, enabled)
		update(func() {
			q.AutoCaptureBusy = false
			if cur, ok := a.accessClient(); !ok || cur.Config != client.Config || a.cachedBaseReadingIdentity() != identity {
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
			q.Next, q.BacklogNext = time.Time{}, time.Time{}
			a.RefreshProjectDirectory()
		})
	}()
}

func (a *Controller) reconcileProjectPolicy(q *ProjectQueueState, p AccessProject) {
	a.mutateAccess(func(ctx context.Context, client ProjectControlClient, revision int64) (AccessDirectory, error) {
		return client.reconcile(ctx, revision, p.ID)
	}, func() { q.BacklogNext, q.Next = time.Time{}, time.Time{} })
}

// --- Sidebar & tray queue summary ---

type ProjectQueueAlert struct {
	ProjectID, ProjectName                 string
	ProjectIndex, ActionCount, ErrorCount  int
}

type ProjectQueueProgress struct {
	ProjectID, ProjectName string
	ProjectIndex, Count    int
}

type ProjectQueueSummary struct {
	Alerts        []ProjectQueueAlert
	Progress      []ProjectQueueProgress
	HasErrorAlert bool
}

type trayFlyoutCache struct {
	summarySig          uint64
	summaryValid        bool
	summary             ProjectQueueSummary
	summaryComputations uint64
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
	var buf [8]byte
	mixU64 := func(v uint64) { binary.LittleEndian.PutUint64(buf[:], v); _, _ = h.Write(buf[:]) }
	mixStr := func(s string) { mixU64(uint64(len(s))); _, _ = h.Write([]byte(s)) }
	mixBool := func(b bool) {
		if b {
			mixU64(1)
		} else {
			mixU64(0)
		}
	}
	for _, p := range a.config.Projects {
		mixStr(p.ID); mixStr(p.Dataset); mixStr(p.Name)
	}
	for _, p := range a.access.Directory.Projects {
		mixStr(p.ID); mixStr(p.Dataset); mixStr(p.Name); mixBool(p.PolicySyncUnconfirmed())
		q := a.ExistingProjectQueue(p)
		mixBool(q != nil)
		if q != nil {
			mixBool(q.Loaded); mixBool(q.inboxLoaded); mixBool(q.LastError != ""); mixBool(q.DocumentError != "")
			mixU64(uint64(q.InboxFailed)); mixU64(uint64(q.InboxPending)); mixU64(uint64(q.InboxProcessing))
			mixU64(uint64(q.CatalogPublishPending)); mixU64(uint64(q.CatalogPublishFailed))
			mixU64(uint64(max(q.PendingDocumentsCount, len(q.Documents))))
		}
	}
	return h.Sum64()
}

func (a *Controller) TrayQueueSummary() ProjectQueueSummary {
	sig := a.traySummaryFingerprint()
	if a.trayCache.summaryValid && a.trayCache.summarySig == sig {
		return a.trayCache.summary
	}
	indexByID, indexByDataset := map[string]int{}, map[string]int{}
	for i, p := range a.config.Projects {
		if _, ok := indexByID[p.ID]; !ok && p.ID != "" {
			indexByID[p.ID] = i
		}
		if _, ok := indexByDataset[p.Dataset]; !ok && p.Dataset != "" {
			indexByDataset[p.Dataset] = i
		}
	}
	var out ProjectQueueSummary
	for _, p := range a.access.Directory.Projects {
		syncUnconfirmed, q, errs, prog := p.PolicySyncUnconfirmed(), a.ExistingProjectQueue(p), 0, 0
		if q != nil {
			if q.InboxFailed > 0 || q.CatalogPublishFailed > 0 || q.LastError != "" || q.DocumentError != "" {
				errs = max(1, q.InboxFailed+q.CatalogPublishFailed)
			}
			if (q.Loaded || q.inboxLoaded) && q.DocumentError == "" {
				prog = max(0, q.InboxPending) + max(0, q.InboxProcessing) + max(0, q.CatalogPublishPending) + max(q.PendingDocumentsCount, len(q.Documents))
			}
		}
		if !syncUnconfirmed && errs == 0 && prog == 0 {
			continue
		}
		index, ok := indexByID[p.ID]
		if byDS, found := indexByDataset[p.Dataset]; found && (!ok || byDS < index) {
			index, ok = byDS, true
		}
		if !ok {
			index = -1
		}
		name := p.Name
		if name == "" && ok {
			name = a.config.Projects[index].Name
		}
		if name == "" {
			name = p.ID
		}
		if syncUnconfirmed || errs > 0 {
			actions := 0
			if syncUnconfirmed {
				actions = 1
			}
			out.Alerts = append(out.Alerts, ProjectQueueAlert{p.ID, name, index, actions, errs})
			out.HasErrorAlert = out.HasErrorAlert || errs > 0
		}
		if prog > 0 {
			out.Progress = append(out.Progress, ProjectQueueProgress{p.ID, name, index, prog})
		}
	}
	a.trayCache.summarySig, a.trayCache.summaryValid, a.trayCache.summary = sig, true, out
	a.trayCache.summaryComputations++
	return out
}

func (a *Controller) reconcileProjectQueuesFromMonitor(rows []MonitorProjectQueueSummary) {
	if len(rows) == 0 || len(a.access.Directory.Projects) == 0 {
		return
	}
	byID, byDataset := make(map[string]MonitorProjectQueueSummary, len(rows)), make(map[string]MonitorProjectQueueSummary, len(rows))
	for _, r := range rows {
		if r.ProjectID != "" {
			byID[r.ProjectID] = r
		}
		if r.DatasetID != "" {
			byDataset[r.DatasetID] = r
		}
	}
	for _, p := range a.access.Directory.Projects {
		row, ok := byID[p.ID]
		if !ok && p.Dataset != "" {
			row, ok = byDataset[p.Dataset]
		}
		if !ok {
			continue
		}
		q := a.ProjectQueue(p)
		changed := !q.inboxLoaded || q.InboxPending != row.Pending || q.InboxProcessing != row.Processing ||
			q.InboxFailed != row.Failed || q.CatalogPublishPending != row.PublishPending || q.CatalogPublishFailed != row.PublishFailed
		q.InboxPending, q.InboxProcessing, q.InboxFailed, q.CatalogPublishPending, q.CatalogPublishFailed, q.inboxLoaded = row.Pending, row.Processing, row.Failed, row.PublishPending, row.PublishFailed, true
		if changed {
			q.StateVersion++
		}
	}
}

func (a *Controller) queueActionDisabled(busy bool) bool {
	return busy || a.access.Busy || a.config.ProjectControl == nil || !a.canDispatch()
}

func (a *Controller) projectPermissionCard(c *ui.Context, p AccessProject, agent AccessAgent) {
	tok, key := a.tokens(), p.ID+"/"+agent.ID
	actual := p.EffectivePolicy(a.access.Directory.Defaults, agent)
	savedRecently := a.access.CheckboxPending[key] == nil && time.Now().Before(a.access.PermissionSaved[key])
	kitui.Row(c, tok, kitui.RowOptions{
		Key: "permission-row-" + key, Title: AgentDisplayName(agent.Name), Desc: accessTierDesc(actual.Access),
		Leading: func() { agentLogo(tok, c, accessAgentIcon(agent), 20) },
		Control: func() {
			if savedRecently {
				kitui.Text(c, tok, "已保存", kitui.RoleMeta).TextColor(tok.OK).SingleLine()
			}
			a.agentPolicyEditor(c, p, agent)
		},
	})
}

func (a *Controller) projectQueueSection(c *ui.Context, p AccessProject) {
	tok, q, setupOnly := a.tokens(), a.projectQueue(p), a.isSetupOnlyRuntime()
	enabled := q.projectAutoCapture(p)
	controls := func() {
		kitui.Switch(c, tok, "proj-autosave-"+p.ID, &enabled, "自动采集", func() {
			a.changeProjectAutoCapture(q, p, enabled)
		}).Label("自动采集").Disabled(a.queueActionDisabled(q.AutoCaptureBusy))
		kitui.SmallButton(c, tok, "刷新", kitui.IconRefresh, func() { a.LoadProjectQueue(q, p) }).Disabled(q.Loading || a.access.Busy)
	}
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
		title, desc, tone := q.autoCaptureStatus(p)
		kitui.Row(c, tok, kitui.RowOptions{Key: "proj-capture-status-" + p.ID, Title: title, Desc: desc, Leading: func() { kitui.StatusDot(c, tok, tone) }, Control: controls})
		if filteredCount > 0 || len(filtered) > 0 {
			kitui.Row(c, tok, kitui.RowOptions{
				Key: "proj-filtered-" + p.ID, Title: "因采集规则未采集", Desc: filteredCaptureDescription(filtered),
				Leading: func() { kitui.StatusDot(c, tok, "warn") },
				Control: func() {
					if len(filtered) > 1 {
						label := "查看近期记录"
						if q.ShowFilteredDetails {
							label = "收起近期记录"
						}
						kitui.SmallButton(c, tok, label, nil, func() { q.ShowFilteredDetails = !q.ShowFilteredDetails })
					}
				},
			})
			if q.ShowFilteredDetails {
				for _, event := range filtered {
					kitui.Row(c, tok, kitui.RowOptions{
						Key: "proj-filter-event-" + event.ID, Title: formatEventTimeLocal(event.OccurredAt), Desc: event.Reason,
						Control: func() { kitui.Badge(c, tok, event.Rule, "warn") },
					})
				}
			}
		}
		if healthy {
			return
		}
		if p.PolicySyncUnconfirmed() {
			kitui.Row(c, tok, kitui.RowOptions{
				Key: "proj-policy-sync-" + p.ID, Title: "项目权限同步待确认", Leading: func() { kitui.StatusDot(c, tok, "warn") },
				Control: func() { kitui.SmallButton(c, tok, "重新同步", nil, func() { a.reconcileProjectPolicy(q, p) }).Disabled(a.access.Busy) },
			})
		}
		if failed {
			title := "最近采集失败"
			if q.InboxFailed > 0 {
				title = fmt.Sprintf("采集队列有 %d 项失败", q.InboxFailed)
			}
			headline, detail, tech := formatInboxFailureUI(q.LastError, q.LastErrorAt, q.RecentFailures)
			ui.Column(c.Key("proj-inbox-failure-item-" + p.ID)).FillWidth().Gap(0).Children(func() {
				kitui.Row(c, tok, kitui.RowOptions{
					Key: "proj-inbox-failure-" + p.ID, Title: title, Error: q.InboxRetryError,
					DescExtra: func() { kitui.Text(c, tok, headline+" · "+detail, kitui.RoleBody).FillWidth().MinWidth(0) },
					Leading:   func() { kitui.StatusDot(c, tok, "fail") },
					Control: func() {
						if len(q.RecentFailures) > 0 && q.RecentFailures[0].ErrorCode == "codex_model_unavailable" {
							kitui.SmallButton(c, tok, "打开提炼设置", nil, a.openSettingsFromDeferredBanner)
						}
						if tech != "" {
							label := "查看技术详情"
							if q.ShowFailureTech {
								label = "收起技术详情"
							}
							kitui.SmallButton(c, tok, label, nil, func() { q.ShowFailureTech = !q.ShowFailureTech })
						}
						kitui.SmallPrimaryButton(c, tok, "一键重试", func() { a.RetryProjectInbox(q, p) }).Disabled(retryDisabled)
					},
				})
				if q.ShowFailureTech && tech != "" {
					ui.Column(c.Key("proj-inbox-tech-"+p.ID)).FillWidth().Padding(0, sp4, sp3, sp4+20).Children(func() {
						ui.Column(c).FillWidth().Padding(sp2, sp3).Gap(sp1).Background(tok.Bg).Border(1, tok.Border).Radius(radius).Children(func() {
							for _, line := range strings.Split(tech, "\n") {
								if line != "" {
									kitui.Text(c, tok, line, kitui.RoleBody)
								}
							}
						})
					})
				}
			})
		}
		if q.InboxProcessing > 0 || q.InboxPending > 0 {
			pendingTitle := fmt.Sprintf("有 %d 条原始记录等待处理", q.InboxPending)
			if q.InboxProcessing > 0 && q.InboxPending > 0 {
				pendingTitle = fmt.Sprintf("正在处理 %d 条，另有 %d 条等待处理", q.InboxProcessing, q.InboxPending)
			} else if q.InboxProcessing > 0 {
				pendingTitle = fmt.Sprintf("有 %d 条原始记录正在处理", q.InboxProcessing)
			}
			kitui.Row(c, tok, kitui.RowOptions{Key: "proj-inbox-pending-" + p.ID, Title: pendingTitle, Leading: func() { kitui.StatusDot(c, tok, "run") }})
		}
		if reminder := q.ExtractionReminder; reminder != nil && reminder.Count > 0 {
			description := "后台没有留下可确认的提炼结果。"
			if reminder.Interrupted == reminder.Count {
				description = "整理记忆时与后台的连接中断了，可能是服务退出或电脑重启所致。"
			} else if reminder.Interrupted > 0 {
				description = fmt.Sprintf("其中 %d 条在整理记忆时与后台服务的连接中断，其余消息的提炼结果也暂未确认。", reminder.Interrupted)
			}
			if reminder.Archived == reminder.Count {
				description += "原文已保存。"
			} else if reminder.Archived > 0 {
				description += fmt.Sprintf("其中 %d 条原文已保存。", reminder.Archived)
			}
			kitui.Row(c, tok, kitui.RowOptions{
				Key: "proj-extract-unconfirmed-" + p.ID, Title: fmt.Sprintf("有 %d 条消息的提炼结果未确认", reminder.Count),
				DescExtra: func() { kitui.Text(c, tok, description, kitui.RoleBody).FillWidth().MinWidth(0) },
				Error:     q.ExtractionDismissError, Leading: func() { kitui.StatusDot(c, tok, "warn") },
				Control: func() {
					kitui.SmallButton(c, tok, "忽略本次提醒", nil, func() { a.runProjectInboxAction(q, p, dismissExtractionReminder, reminder.Fingerprint) }).Disabled(retryDisabled)
				},
			})
		} else if reminder == nil && q.ExtractionUnconfirmed > 0 {
			title := fmt.Sprintf("有 %d 条消息的提炼结果待核对", q.ExtractionUnconfirmed)
			if q.ExtractionChecked == q.ExtractionUnconfirmed {
				title = fmt.Sprintf("有 %d 条消息缺少提炼回执", q.ExtractionUnconfirmed)
			}
			description := ""
			if q.ExtractionChecked > 0 {
				description = fmt.Sprintf("已核对 %d 条，未找到对应的提炼回执。", q.ExtractionChecked)
				if q.ExtractionUnconfirmed == 1 && q.ExtractionChecked == 1 && q.ExtractionCheckedArchived == 1 {
					description = "已核对，原文已保存，未找到这条记录的提炼回执。"
				} else if q.ExtractionCheckedArchived == q.ExtractionChecked {
					description = fmt.Sprintf("已核对 %d 条，原文均已保存，未找到对应的提炼回执。", q.ExtractionChecked)
				}
			}
			kitui.Row(c, tok, kitui.RowOptions{
				Key: "proj-extract-unconfirmed-" + p.ID, Title: title, Desc: description, Error: q.ExtractionCheckError,
				Control: func() {
					if q.ExtractionChecked < q.ExtractionUnconfirmed || q.ExtractionCheckError != "" {
						kitui.SmallPrimaryButton(c, tok, "核对提炼结果", func() { a.ReconcileProjectInbox(q, p) }).Disabled(retryDisabled)
					}
				},
			})
		}
		if publishPending {
			kitui.Row(c, tok, kitui.RowOptions{
				Key: "proj-catalog-publish-pending-" + p.ID, Title: "记忆已生成，目录待更新",
				Desc: fmt.Sprintf("有 %d 项目录更新正在等待同步。", q.CatalogPublishPending), Leading: func() { kitui.StatusDot(c, tok, "run") },
			})
		}
		if publishFailed {
			desc := firstNonEmptyText(q.CatalogPublishError, "记忆已写入引擎，但本地列表索引尚未同步完成。")
			if ts := formatEventTimeLocal(q.CatalogPublishErrorAt); ts != "" {
				desc += " · " + ts
			}
			kitui.Row(c, tok, kitui.RowOptions{
				Key: "proj-catalog-publish-failed-" + p.ID, Title: "记忆已保存，列表更新失败", Desc: desc, Error: q.InboxRetryError,
				Leading: func() { kitui.StatusDot(c, tok, "warn") },
				Control: func() { kitui.SmallPrimaryButton(c, tok, "重试更新列表", func() { a.RetryProjectInbox(q, p) }).Disabled(retryDisabled) },
			})
		}
		if count := max(q.PendingDocumentsCount, len(q.Documents)); q.Loaded && q.DocumentError == "" && count > 0 {
			kitui.Row(c, tok, kitui.RowOptions{Key: "proj-doc-pending-" + p.ID, Title: fmt.Sprintf("有 %d 份文档等待提炼", count), Leading: func() { kitui.StatusDot(c, tok, "run") }})
		}
		for _, message := range []string{q.DocumentError, q.AutoCaptureError} {
			if message != "" {
				kitui.Text(c, tok, message, kitui.RoleMeta).TextColor(tok.Danger)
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
