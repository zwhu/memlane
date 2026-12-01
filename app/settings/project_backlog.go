package settings

import (
	"context"
	"crypto/rand"
	"fmt"
	"time"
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

func backlogOperation() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return ""
	}
	b[6] = (b[6] & 15) | 64
	b[8] = (b[8] & 63) | 128
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}

func (a *Controller) changeProjectAutoCapture(q *ProjectQueueState, p AccessProject, enabled bool) {
	client, ok := a.accessClient()
	if !ok || a.isSetupOnlyRuntime() || !a.canDispatch() || a.access.Busy || q.AutoCaptureBusy {
		return
	}
	q.AutoCaptureBusy = true
	q.AutoCaptureError = ""
	identity := a.cachedBaseReadingIdentity()
	update := a.dispatch
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		result, err := client.SetProjectAutoCapture(ctx, p.ID, enabled)
		update(func() {
			q.AutoCaptureBusy = false
			current, ok := a.accessClient()
			if !ok || current.Config != client.Config || a.cachedBaseReadingIdentity() != identity {
				return
			}
			if err == nil {
				q.applyAutoCaptureMeta(result.AutoCapture, result.AutoCaptureVersion, result.AutoCaptureUpdatedAt,
					result.AutoCaptureActor, result.AutoCaptureReason)
				q.FilteredCount, q.RecentFiltered, q.inboxLoaded = result.FilteredCount, result.RecentFiltered, true
				if q.InboxFailed > 0 {
					q.LastErrorAt = result.LastErrorAt
				}
			} else {
				q.AutoCaptureError = "自动采集设置暂未确认，将重新读取当前设置。"
			}
			q.Next = time.Time{}
			q.BacklogNext = time.Time{}
			a.RefreshProjectDirectory()
		})
	}()
}

func (a *Controller) reconcileProjectPolicy(q *ProjectQueueState, p AccessProject) {
	a.mutateAccess(func(ctx context.Context, client ProjectControlClient, revision int64) (AccessDirectory, error) {
		return client.reconcile(ctx, revision, p.ID)
	}, func() {
		q.BacklogNext = time.Time{}
		q.Next = time.Time{}
	})
}
