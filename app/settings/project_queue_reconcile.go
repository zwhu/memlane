package settings

import (
	"context"
	"errors"
	"time"

	"github.com/zwhu/memlane/app/api"
)

type projectQueueReconciled struct {
	AuthDenied              bool
	AuthDeniedError         string
	BacklogError            string
	UpdateBacklog           bool
	Backlog                 *BacklogJob
	ActivityError           string
	Activity                []overviewEvent
	DocumentError           string
	PendingDocumentsCount   int
	KnowledgeCatalogVersion string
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
			summary := snap.v2Summary
			rec.Backlog = summary.Backlog
		} else if !snap.setupOnly {
			rec.BacklogError = "后台采集状态暂时无法读取；任务不会因此重复启动"
		}
	}
	if snap.activityErr != nil {
		rec.ActivityError = "近期提炼记录暂时无法读取"
	} else {
		projectActivity := make([]activityRow, 0, len(snap.activity))
		for _, row := range snap.activity {
			if row.Dataset == p.Dataset {
				projectActivity = append(projectActivity, row)
			}
		}
		for _, event := range aggregateActivity(projectActivity, []Project{{ID: p.ID, Name: p.Name, Dataset: p.Dataset}}) {
			switch event.Title {
			case "提炼记忆", "处理记忆", "整理知识", "整理记忆":
				rec.Activity = append(rec.Activity, event)
			}
		}
	}
	if snap.documentErr != nil {
		rec.DocumentError = "提炼状态暂时无法读取"
		return rec
	}
	rec.PendingDocumentsCount = snap.pendingDocumentsCount
	rec.KnowledgeCatalogVersion = snap.knowledgeVersion
	if snap.gateway && snap.inbox != nil {
		rec.KnowledgeCatalogVersion = snap.inbox.CatalogVersion
	}
	return rec
}

func (q *ProjectQueueState) clearInboxStatus() {
	q.InboxPending, q.InboxProcessing, q.InboxFailed, q.LastError, q.InboxRetryError = 0, 0, 0, "", ""
	q.LastErrorAt, q.RecentFailures = "", nil
	q.ExtractionUnconfirmed = 0
	q.ExtractionChecked, q.ExtractionCheckedArchived = 0, 0
	q.ExtractionCheckError, q.ExtractionDismissError = "", ""
	q.ExtractionReminder = nil
	q.CatalogPublishPending, q.CatalogPublishFailed, q.CatalogPublishError, q.CatalogPublishErrorAt = 0, 0, "", ""
	q.FilteredCount, q.RecentFiltered, q.inboxLoaded = 0, nil, false
	q.ShowFailureTech, q.ShowFilteredDetails = false, false
}

func (a *Controller) applyProjectQueueResult(q *ProjectQueueState, p AccessProject, meta projectQueueApplyMeta, snap projectQueueSnapshot, rec projectQueueReconciled) {
	if meta.request != q.Request {
		return
	}
	q.Loading = false
	if rec.AuthDenied {
		q.clearInboxStatus()
		q.DocumentError = rec.AuthDeniedError
		q.Activity = nil
		a.invalidateReading(p.Dataset)
		return
	}
	if meta.authEpoch != a.authEpoch() {
		return
	}
	_, current, _ := readingIdentityPair(Client{Config: a.client.Config})
	if meta.baseIdentity != current {
		q.clearInboxStatus()
		q.Documents = nil
		q.Loaded = false
		return
	}
	if snap.inbox != nil && snap.inbox.AutoCaptureVersion > 0 {
		autoCapture := snap.inbox.AutoCapture
		q.applyAutoCaptureMeta(&autoCapture, int64(snap.inbox.AutoCaptureVersion), snap.inbox.AutoCaptureUpdatedAt,
			snap.inbox.AutoCaptureActor, snap.inbox.AutoCaptureReason)
	}
	if snap.inbox != nil && meta.inboxRevision == q.inboxRevision {
		q.InboxPending = snap.inbox.InboxPending
		q.InboxProcessing = max(snap.inbox.InboxProcessing, snap.inbox.Inbox.Processing)
		q.InboxFailed = snap.inbox.InboxFailed
		q.ExtractionReminder = snap.inbox.Inbox.ExtractionReminder
		if q.ExtractionReminder == nil || q.ExtractionReminder.Count == 0 {
			q.ExtractionDismissError = ""
		}
		q.ExtractionUnconfirmed = snap.inbox.Inbox.ExtractionUnconfirmed
		q.ExtractionChecked, q.ExtractionCheckedArchived = snap.inbox.Inbox.ExtractionChecked, snap.inbox.Inbox.ExtractionCheckedArchived
		if q.ExtractionUnconfirmed == 0 {
			q.ExtractionCheckError = ""
		}
		q.LastError = snap.inbox.LastError
		q.LastErrorAt, q.RecentFailures = snap.inbox.LastErrorAt, snap.inbox.Inbox.RecentFailures
		q.CatalogPublishPending = snap.inbox.Inbox.CatalogPublishPending
		q.CatalogPublishFailed = snap.inbox.Inbox.CatalogPublishFailed
		q.CatalogPublishError = snap.inbox.Inbox.CatalogPublishError
		q.CatalogPublishErrorAt = snap.inbox.Inbox.CatalogPublishErrorAt
		q.FilteredCount, q.RecentFiltered, q.inboxLoaded = snap.inbox.FilteredCount, snap.inbox.RecentFiltered, true
		if len(q.RecentFiltered) == 0 {
			q.RecentFiltered = snap.inbox.Inbox.RecentFiltered
		}
		q.FilteredCount = max(q.FilteredCount, snap.inbox.Inbox.FilteredCount)
		if len(q.RecentFiltered) <= 1 {
			q.ShowFilteredDetails = false
		}
		if q.InboxFailed == 0 && q.LastError == "" && q.CatalogPublishFailed == 0 {
			q.InboxRetryError = ""
			q.ShowFailureTech = false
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
			q.Backlog = rec.Backlog
			q.BacklogLoaded = true
		}
	}
	q.Loaded = true
	q.ActivityError = rec.ActivityError
	if rec.ActivityError == "" {
		q.Activity = rec.Activity
	}
	q.DocumentError = rec.DocumentError
	prevCatalogVersion := q.KnowledgeCatalogVersion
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
		activeNext := time.Now().Add(projectQueueActiveInterval)
		if q.Next.IsZero() || q.Next.After(activeNext) {
			q.Next = activeNext
		}
	}
	q.StateVersion++
	if prevCatalogVersion != "" && q.KnowledgeCatalogVersion != "" && prevCatalogVersion != q.KnowledgeCatalogVersion {
		a.handleKnowledgeCatalogVersionChanged(p.ID, p.Dataset, q.KnowledgeCatalogVersion)
	}
	if meta.inboxRevision != q.inboxRevision {
		a.LoadProjectQueue(q, p)
	}
}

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
	if a.isSetupOnlyRuntime() || q.InboxRetryBusy || a.access.Busy || !a.canDispatch() {
		return
	}
	control, ok := a.accessClient()
	if !ok {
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
	q.InboxRetryBusy = true
	*message = ""
	authEpoch, update := a.authEpoch(), a.dispatch
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		client, err := newAppAPIClient(control)
		var response api.RetryProjectResponse
		if err == nil {
			switch action {
			case reconcileInboxExtractions:
				response, err = client.ReconcileProjectExtractions(ctx, p.ID)
			case dismissExtractionReminder:
				err = client.DismissProjectExtractionReminder(ctx, p.ID, fingerprint)
			case retryInboxFailures:
				response, err = client.RetryProjectFailures(ctx, p.ID)
			}
		}
		update(func() {
			q.InboxRetryBusy = false
			current, ok := a.accessClient()
			currentIdentity, currentBase, identityErr := readingIdentityPair(a.client)
			if !ok || current.Config != control.Config || identityErr != nil || currentBase != baseIdentity ||
				currentIdentity != identity || a.authEpoch() != authEpoch || a.isSetupOnlyRuntime() {
				return
			}
			if err != nil {
				*message = projectInboxActionError(action, err)
			} else if action == dismissExtractionReminder && q.ExtractionReminder != nil && q.ExtractionReminder.Fingerprint == fingerprint {
				q.ExtractionReminder = &api.ExtractionReminder{}
			} else if response.Partial && action == retryInboxFailures {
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
		if rejected != nil {
			switch rejected.Code {
			case "engine_timeout":
				return "请求引擎超时，请稍后重试。"
			case "engine_unavailable":
				return "采集服务暂不可用，请稍后重试。"
			}
		}
		return "重试未确认，请刷新后查看队列。"
	}
}
