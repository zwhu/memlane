package gateway

import (
	"database/sql"
	"errors"
	"testing"

	"github.com/zwhu/memlane/core/domain"
)

func TestRegistryProjectRetryDoesNotReviveWorkFromPreviousDataset(t *testing.T) {
	s, store, _ := testServer(t, nil)
	ctx := t.Context()
	project, err := store.GetProject(ctx, "p")
	must(t, err)
	project.DatasetID = "old-scope"
	must(t, store.UpsertProject(ctx, project))
	item, err := store.EnqueueInboxItem(ctx, domain.CaptureInboxItem{ID: "old-task", ProjectID: "p", DatasetID: "old-scope",
		AgentID: "agent", SessionID: "session", MessageID: "message", Kind: "capture_qa", PayloadJSON: `{}`})
	must(t, err)
	_, err = store.ClaimNextInboxItem(ctx)
	must(t, err)
	must(t, store.WriteTx(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `UPDATE messages SET capture_phase='failed' WHERE task_id=?`, item.ID)
		return err
	}))
	project.DatasetID = "oldscope"
	must(t, store.UpsertProject(ctx, project))
	summary, err := s.Inbox().Summary(ctx, "p")
	must(t, err)
	if summary.Pending != 0 || summary.Failed != 0 {
		t.Errorf("old dataset counted in current queue: %+v", summary)
	}
	result := decodeResponse[map[string]any](t, manage(t, s, "POST", "/api/projects/p/retry", "", 200))
	if result["retried_count"] != float64(0) {
		t.Errorf("project retry reported old-dataset work: %+v", result)
	}
	if _, err := store.RetryInboxItem(ctx, item.ID); !errors.Is(err, domain.ErrConflict) && !errors.Is(err, domain.ErrNotFound) {
		t.Errorf("direct stale retry returned %v", err)
	}
	item, err = store.GetInboxItem(ctx, item.ID)
	must(t, err)
	if item.Status != "failed" {
		t.Fatalf("stale retry changed old task status: %q", item.Status)
	}
}
