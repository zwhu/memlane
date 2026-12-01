package domain

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestSchemaV4CaptureMigrationAndSessionEnd(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "v4.sqlite3")
	db, err := OpenPrivateSQLite(path)
	must(t, err)
	v4Capture := strings.ReplaceAll(captureDDL, captureInboxV5IndexesDDL+sessionFlushDDL, "")
	v4Schema := strings.ReplaceAll(schemaDDL, captureMessagesDDL, v4Capture)
	must(t, execSQL(ctx, db, v4Schema+`
		INSERT INTO schema_meta VALUES(1,4,'created','updated');
		INSERT INTO projects(id,name,dataset_id) VALUES('p1','Project 1','ds-1');
	`))
	must(t, db.Close())
	for range 2 {
		store, err := OpenStore(path)
		must(t, err)
		version, err := store.SchemaVersion()
		must(t, err)
		if version != SchemaVersion {
			t.Fatalf("migrated version = %d", version)
		}
		must(t, store.Close())
	}
	s, err := OpenStore(path)
	must(t, err)
	defer func() { must(t, s.Close()) }()
	_, queued, err := s.EnqueueSessionFlushJob(ctx, "p1", "ds-1", "sess-1")
	must(t, err)
	if queued {
		t.Fatal("empty session queued")
	}
	item, err := s.EnqueueInboxItem(ctx, CaptureInboxItem{ID: "i1", ProjectID: "p1", DatasetID: "ds-1", AgentID: "agent", SessionID: "sess-1", MessageID: "m1", Kind: "capture_trace", PayloadJSON: `{}`})
	must(t, err)
	job, queued, err := s.EnqueueSessionFlushJob(ctx, "p1", "ds-1", "sess-1")
	must(t, err)
	if !queued {
		t.Fatal("unflushed session not queued")
	}
	_, err = s.ClaimNextSessionFlushExcludingDatasets(ctx, nil)
	wantError(t, err, ErrNotFound)
	_, err = s.ClaimNextInboxItem(ctx)
	must(t, err)
	must(t, s.MarkInboxFailed(ctx, item.ID, "trace failed"))
	_, err = s.ClaimNextSessionFlushExcludingDatasets(ctx, nil)
	wantError(t, err, ErrNotFound)
	_, err = s.RetryInboxItem(ctx, item.ID)
	must(t, err)
	_, err = s.ClaimNextInboxItem(ctx)
	must(t, err)
	must(t, s.MarkInboxSucceeded(ctx, item.ID))
	_, err = s.ClaimNextSessionFlushExcludingDatasets(ctx, []string{"ds-1"})
	wantError(t, err, ErrNotFound)
	claimed, err := s.ClaimNextSessionFlushExcludingDatasets(ctx, nil)
	must(t, err)
	if claimed.ID != job.ID || claimed.Status != "processing" || claimed.Attempts != 1 {
		t.Fatalf("claimed: %+v", claimed)
	}
	_, recovered, err := s.RecoverStaleProcessing(ctx)
	must(t, err)
	if recovered != 1 {
		t.Fatalf("recovered %d", recovered)
	}
	next, err := s.ClaimNextSessionFlushExcludingDatasets(ctx, nil)
	must(t, err)
	wantError(t, s.CompleteSessionExtraction(ctx, claimed, "succeeded", "", "late", nil), ErrNotFound)
	must(t, s.CompleteSessionExtraction(ctx, next, "failed", "summary failed", "", nil))
	failed, err := s.GetSessionFlushJob(ctx, "ds-1", "sess-1")
	must(t, err)
	if failed.Status != "failed" || failed.LastError != "summary failed" || failed.LastErrorAt == "" {
		t.Fatalf("failed: %+v", failed)
	}
	_, err = s.RetrySessionFlushJob(ctx, next.ID)
	must(t, err)
	next, err = s.ClaimNextSessionFlushExcludingDatasets(ctx, nil)
	must(t, err)
	must(t, s.CompleteSessionExtraction(ctx, next, "succeeded", "", "run", nil))
	_, queued, err = s.EnqueueSessionFlushJob(ctx, "p1", "ds-1", "sess-1")
	must(t, err)
	if queued {
		t.Fatal("duplicate SessionEnd repeated completed work")
	}
}

func TestReserveAndEnqueueCaptureAtomicAndNoFakeInboxID(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	must(t, s.UpsertProject(ctx, Project{ID: "p1", Name: "Project 1", DatasetID: "ds-1"}))

	baseReceipt := CaptureReceipt{
		CaptureKey: "ck-1", UserID: "u1", DatasetID: "ds-1", SessionID: "s-1",
		MessageID: "m-1", PayloadSHA256: "sha-1", EntryType: "capture_qa",
	}
	baseInbox := CaptureInboxItem{
		ID: "inbox-1", ProjectID: "p1", DatasetID: "ds-1", AgentID: "agent",
		SessionID: "s-1", MessageID: "m-1", CaptureKey: "ck-1", Kind: "capture_qa",
		PayloadJSON: `{"content":{"question":"q","answer":"a"}}`,
	}

	// Self-parent relation failure must roll back receipt, binding, relation, and inbox atomically.
	_, err := s.ReserveAndEnqueueCapture(ctx, EnqueueCaptureInput{
		Receipt: baseReceipt,
		Inbox:   baseInbox,
		SessionBinding: &SessionBinding{
			SessionKey: `["agent", "s-1"]`, ProjectID: "p1", UpdatedAt: 100,
		},
		SessionRelation: &SessionRelation{
			DatasetID: "ds-1", SessionID: "s-1", ParentSessionID: "s-1",
		},
	})
	wantError(t, err, ErrInvalidArgument)
	_, err = s.GetCaptureReceipt(ctx, "ck-1")
	wantError(t, err, ErrNotFound)
	_, err = s.GetSessionBinding(ctx, `["agent", "s-1"]`)
	wantError(t, err, ErrNotFound)
	_, err = s.GetInboxItem(ctx, "inbox-1")
	wantError(t, err, ErrNotFound)

	// Valid single-transaction enqueue persists all four tables atomically.
	res, err := s.ReserveAndEnqueueCapture(ctx, EnqueueCaptureInput{
		Receipt: baseReceipt,
		Inbox:   baseInbox,
		SessionBinding: &SessionBinding{
			SessionKey: `["agent", "s-1"]`, ProjectID: "p1", UpdatedAt: 100,
		},
		SessionRelation: &SessionRelation{
			DatasetID: "ds-1", SessionID: "s-1", ParentSessionID: "parent-1", SubagentRole: "worker",
		},
	})
	must(t, err)
	if res.Deduplicated || !res.HasInboxItem || res.InboxItem.ID != "inbox-1" || res.InboxItem.Status != "pending" {
		t.Fatalf("unexpected enqueue result: %+v", res)
	}

	// Duplicate with matching scope/payload returns the REAL inbox item ID & status.
	dup, err := s.ReserveAndEnqueueCapture(ctx, EnqueueCaptureInput{
		Receipt: baseReceipt,
		Inbox: CaptureInboxItem{
			ID: "different-proposed-id", ProjectID: "p1", DatasetID: "ds-1", AgentID: "agent",
			SessionID: "s-1", MessageID: "m-1", CaptureKey: "ck-1", Kind: "capture_qa",
			PayloadJSON: `{"content":{"question":"q","answer":"a"}}`,
		},
	})
	must(t, err)
	if !dup.Deduplicated || !dup.HasInboxItem || dup.InboxItem.ID != "inbox-1" {
		t.Fatalf("duplicate must return real DB inbox_id, got: %+v", dup)
	}

	// Duplicate with changed payload returns ErrConflict.
	changed := baseReceipt
	changed.PayloadSHA256 = "sha-changed"
	_, err = s.ReserveAndEnqueueCapture(ctx, EnqueueCaptureInput{Receipt: changed, Inbox: baseInbox})
	wantError(t, err, ErrConflict)

	// Legacy v4 pending receipt without a capture_inbox row must be repaired atomically.
	legacyPending := CaptureReceipt{
		CaptureKey: "ck-legacy-pending", UserID: "u1", DatasetID: "ds-1", SessionID: "s-legacy-p",
		MessageID: "m-legacy-p", PayloadSHA256: "sha-legacy-p", EntryType: "capture_qa",
	}
	_, _, err = s.ReserveCaptureReceipt(ctx, legacyPending)
	must(t, err)
	repaired, err := s.ReserveAndEnqueueCapture(ctx, EnqueueCaptureInput{
		Receipt: legacyPending,
		Inbox: CaptureInboxItem{
			ID: "repaired-inbox-id", ProjectID: "p1", DatasetID: "ds-1", AgentID: "agent",
			SessionID: "s-legacy-p", MessageID: "m-legacy-p", CaptureKey: "ck-legacy-pending", Kind: "capture_qa",
			PayloadJSON: `{"content":{"question":"q","answer":"a"}}`,
		},
	})
	must(t, err)
	if repaired.Deduplicated || !repaired.HasInboxItem || repaired.InboxItem.ID != "repaired-inbox-id" {
		t.Fatalf("legacy pending receipt was not repaired: %+v", repaired)
	}

	// Legacy saved receipt without a corresponding capture_inbox row must NOT return a fake inbox_id.
	legacySaved := CaptureReceipt{
		CaptureKey: "ck-legacy-saved", UserID: "u1", DatasetID: "ds-1", SessionID: "s-legacy-s",
		MessageID: "m-legacy-s", PayloadSHA256: "sha-legacy-s", EntryType: "capture_qa",
	}
	_, _, err = s.ReserveCaptureReceipt(ctx, legacySaved)
	must(t, err)
	must(t, s.MarkCaptureReceiptSaved(ctx, legacySaved.CaptureKey, "saved-entry-1"))
	legacyDup, err := s.ReserveAndEnqueueCapture(ctx, EnqueueCaptureInput{
		Receipt: legacySaved,
		Inbox: CaptureInboxItem{
			ID: "fake-inbox-id", ProjectID: "p1", DatasetID: "ds-1", AgentID: "agent",
			SessionID: "s-legacy-s", MessageID: "m-legacy-s", CaptureKey: "ck-legacy-saved", Kind: "capture_qa",
			PayloadJSON: `{"content":{"question":"q","answer":"a"}}`,
		},
	})
	must(t, err)
	if !legacyDup.Deduplicated || legacyDup.HasInboxItem || legacyDup.InboxItem.ID != "" {
		t.Fatalf("legacy saved duplicate fabricated inbox_id: %+v", legacyDup)
	}

	// Failure at the final step inside the transaction (capture_inbox ID conflict with different payload)
	// must roll back earlier capture_receipts, session_bindings, and session_relations writes.
	_, err = s.ReserveAndEnqueueCapture(ctx, EnqueueCaptureInput{
		Receipt: CaptureReceipt{
			CaptureKey: "ck-rollback-end", UserID: "u1", DatasetID: "ds-1", SessionID: "s-rollback",
			MessageID: "m-rollback", PayloadSHA256: "sha-rollback", EntryType: "capture_qa",
		},
		Inbox: CaptureInboxItem{
			ID: "inbox-1", ProjectID: "p1", DatasetID: "ds-1", AgentID: "agent",
			SessionID: "s-rollback", MessageID: "m-rollback", CaptureKey: "ck-rollback-end", Kind: "capture_qa",
			PayloadJSON: `{"content":{"question":"different","answer":"payload"}}`,
		},
		SessionBinding: &SessionBinding{
			SessionKey: `["agent", "s-rollback"]`, ProjectID: "p1", UpdatedAt: 200,
		},
		SessionRelation: &SessionRelation{
			DatasetID: "ds-1", SessionID: "s-rollback", ParentSessionID: "parent-rb", SubagentRole: "worker",
		},
	})
	wantError(t, err, ErrConflict)
	_, err = s.GetCaptureReceipt(ctx, "ck-rollback-end")
	wantError(t, err, ErrNotFound)
	_, err = s.GetSessionBinding(ctx, `["agent", "s-rollback"]`)
	wantError(t, err, ErrNotFound)
	rels, err := s.ListSessionRelations(ctx, "ds-1")
	must(t, err)
	for _, rel := range rels {
		if rel.SessionID == "s-rollback" {
			t.Fatalf("session relation leaked despite capture_inbox rollback: %+v", rel)
		}
	}
}

func TestSubmitRememberCaptureCapacityOnReplay(t *testing.T) {
	ctx := t.Context()
	s := newTestStore(t)
	must(t, s.UpsertProject(ctx, Project{ID: "p", Name: "Project", DatasetID: "ds"}))
	submission := func(key string) EnqueueCaptureInput {
		return EnqueueCaptureInput{
			Receipt: CaptureReceipt{
				CaptureKey: key, UserID: "user", DatasetID: "ds", SessionID: key, MessageID: key,
				PayloadSHA256: "digest", EntryType: "document",
			},
			Inbox: CaptureInboxItem{
				ID: key, ProjectID: "p", DatasetID: "ds", AgentID: "agent", CaptureKey: key,
				SessionID: key, MessageID: key, Kind: "document", PayloadJSON: `{"content":"document"}`,
			},
			Limits: CaptureLimits{MaxPendingItems: 1},
		}
	}
	filler := submission("filler")
	res, err := s.SubmitRememberCapture(ctx, filler, nil, true)
	must(t, err)
	if !res.ClaimedInline || res.InboxItem.Status != "processing" || res.InboxItem.Attempts != 1 {
		t.Fatalf("expected newly claimed inline task: %+v", res)
	}

	legacyPending := submission("legacy-pending")
	_, _, err = s.ReserveCaptureReceipt(ctx, legacyPending.Receipt)
	must(t, err)
	_, err = s.SubmitRememberCapture(ctx, legacyPending, nil, true)
	wantError(t, err, ErrInboxCapacityExceeded)
	_, err = s.GetInboxItem(ctx, legacyPending.Inbox.ID)
	wantError(t, err, ErrNotFound)

	legacySaved := submission("legacy-saved")
	_, _, err = s.ReserveCaptureReceipt(ctx, legacySaved.Receipt)
	must(t, err)
	must(t, s.MarkCaptureReceiptSaved(ctx, legacySaved.Receipt.CaptureKey, "saved-entry"))
	res, err = s.SubmitRememberCapture(ctx, legacySaved, nil, true)
	must(t, err)
	if !res.Deduplicated || res.ClaimedInline || res.NeedsInboxWake || res.InboxItem.Status != "succeeded" {
		t.Fatalf("legacy saved receipt must remain queryable at capacity: %+v", res)
	}

	must(t, s.MarkInboxFailed(ctx, filler.Inbox.ID, "test failure"))
	res, err = s.SubmitRememberCapture(ctx, filler, nil, true)
	must(t, err)
	if !res.Deduplicated || res.ClaimedInline || !res.NeedsInboxWake || res.InboxItem.Status != "pending" {
		t.Fatalf("already-counted failed task must requeue at capacity: %+v", res)
	}
	res, err = s.SubmitRememberCapture(ctx, filler, nil, true)
	must(t, err)
	if !res.Deduplicated || res.ClaimedInline || res.NeedsInboxWake || res.InboxItem.Status != "pending" {
		t.Fatalf("queued duplicate must not reserve a second slot: %+v", res)
	}

	// A cancelled row is outside current backlog, so restoring it needs room.
	cancelled := submission("cancelled")
	_, _, err = s.ReserveCaptureReceipt(ctx, cancelled.Receipt)
	must(t, err)
	_, err = s.EnqueueInboxItem(ctx, cancelled.Inbox)
	must(t, err)
	must(t, s.WithTx(ctx, func(tx *sql.Tx) error {
		return execSQL(ctx, tx, `UPDATE conversation SET status='cancelled_project_removed' WHERE id=?`, cancelled.Inbox.ID)
	}))
	_, err = s.SubmitRememberCapture(ctx, cancelled, nil, true)
	wantError(t, err, ErrInboxCapacityExceeded)
	item, err := s.GetInboxItem(ctx, cancelled.Inbox.ID)
	must(t, err)
	if item.Status != "cancelled_project_removed" {
		t.Fatalf("capacity rejection changed cancelled task: %+v", item)
	}
}

func TestPruneSucceededInboxPayloads(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	must(t, s.UpsertProject(ctx, Project{ID: "p", Name: "Project", DatasetID: "ds"}))

	for _, id := range []string{"done-1", "pending-1"} {
		_, err := s.ReserveAndEnqueueCapture(ctx, EnqueueCaptureInput{
			Receipt: CaptureReceipt{
				CaptureKey: "ck-" + id, UserID: "u", DatasetID: "ds", SessionID: "s",
				MessageID: id, PayloadSHA256: "sha-" + id, EntryType: "capture_qa",
			},
			Inbox: CaptureInboxItem{
				ID: id, ProjectID: "p", DatasetID: "ds", AgentID: "agent",
				SessionID: "s", MessageID: id, CaptureKey: "ck-" + id, Kind: "capture_qa",
				PayloadJSON: `{"content":{"question":"large","answer":"payload"}}`,
			},
		})
		must(t, err)
	}
	claimed, err := s.ClaimNextInboxItem(ctx)
	must(t, err)
	must(t, s.MarkCaptureReceiptSaved(ctx, claimed.CaptureKey, "entry-done-1"))
	must(t, s.MarkInboxSucceeded(ctx, claimed.ID))

	pruned, err := s.PruneSucceededInboxPayloads(ctx, "")
	must(t, err)
	if pruned != 1 {
		t.Fatalf("pruned = %d, want 1", pruned)
	}
	doneItem, err := s.GetInboxItem(ctx, claimed.ID)
	must(t, err)
	if doneItem.PayloadJSON != "{}" || doneItem.Status != "succeeded" {
		t.Fatalf("pruned item = %+v", doneItem)
	}
	receipt, err := s.GetCaptureReceipt(ctx, claimed.CaptureKey)
	must(t, err)
	if receipt.Status != "saved" || receipt.EntryID != "entry-done-1" {
		t.Fatalf("receipt altered by prune: %+v", receipt)
	}
	pendingItem, err := s.GetInboxItem(ctx, "pending-1")
	must(t, err)
	if pendingItem.PayloadJSON == "{}" {
		t.Fatalf("pending item payload was pruned: %+v", pendingItem)
	}
}

func TestConcurrentSQLiteWritesNoBusy(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	for worker := range 6 {
		must(t, s.UpsertProject(ctx, Project{
			ID:        fmt.Sprintf("p-%d", worker),
			Name:      fmt.Sprintf("Project %d", worker),
			DatasetID: fmt.Sprintf("ds-%d", worker),
		}))
	}

	var wg sync.WaitGroup
	errs := make(chan error, 64)
	for worker := range 6 {
		wg.Go(func() {
			pid := fmt.Sprintf("p-%d", worker)
			ds := fmt.Sprintf("ds-%d", worker)
			for i := range 15 {
				tag := fmt.Sprintf("w%d-%d", worker, i)
				if _, err := s.ReserveAndEnqueueCapture(ctx, EnqueueCaptureInput{
					Receipt: CaptureReceipt{
						CaptureKey: "ck-" + tag, UserID: "u", DatasetID: ds,
						SessionID: "s-" + tag, MessageID: "m-" + tag, PayloadSHA256: "sha-" + tag, EntryType: "capture_trace",
					},
					Inbox: CaptureInboxItem{
						ID: "in-" + tag, ProjectID: pid, DatasetID: ds, AgentID: "agent",
						SessionID: "s-" + tag, MessageID: "m-" + tag, CaptureKey: "ck-" + tag, Kind: "capture_trace",
						PayloadJSON: `{"content":{"origin_function":"Read"}}`,
					},
					SessionBinding: &SessionBinding{SessionKey: "bind-" + tag, ProjectID: pid, UpdatedAt: float64(i)},
				}); err != nil {
					errs <- err
					return
				}
				if err := s.RecordRecallQueryStat(ctx, "automatic", 1, ""); err != nil {
					errs <- err
					return
				}
				if err := s.UpsertUserProfile(ctx, UserProfile{InstanceID: "prof-" + tag, Status: "ready"}); err != nil {
					errs <- err
					return
				}
				if err := s.UpsertCatalogDoc(ctx, CatalogDoc{DatasetID: ds, DocID: "doc-" + tag, Kind: "knowledge"}); err != nil {
					errs <- err
					return
				}
				if err := s.DeleteCatalogDoc(ctx, ds, "doc-"+tag); err != nil {
					errs <- err
					return
				}
				if _, _, err := s.EnqueueSessionFlushJob(ctx, pid, ds, "s-"+tag); err != nil {
					errs <- err
					return
				}
			}
		})
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("concurrent SQLite write failed: %v", err)
	}
}

func TestRecoverStaleProcessingBeforeAndFlushFailedRerunAndQueueOrder(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	must(t, s.UpsertProject(ctx, Project{ID: "p1", Name: "Project 1", DatasetID: "ds-1"}))

	// 1. RecoverStaleProcessingBefore must reset rows updated at/before cutoff and leave newer processing rows intact.
	_, err := s.EnqueueInboxItem(ctx, CaptureInboxItem{
		ID: "stale-in", ProjectID: "p1", DatasetID: "ds-1", AgentID: "agent",
		SessionID: "s1", MessageID: "m1", Kind: "capture_qa", PayloadJSON: `{"content":{}}`,
	})
	must(t, err)
	_, err = s.ClaimNextInboxItem(ctx)
	must(t, err)
	cutoff := NowUTCMicro()
	// Simulate a newer processing row created AFTER Start (e.g. MCP fast-path) with a future updated_at.
	_, err = s.EnqueueInboxItem(ctx, CaptureInboxItem{
		ID: "fresh-in", ProjectID: "p1", DatasetID: "ds-1", AgentID: "agent",
		SessionID: "s2", MessageID: "m2", Kind: "capture_qa", PayloadJSON: `{"content":{}}`,
	})
	must(t, err)
	_, err = s.ClaimNextInboxItem(ctx)
	must(t, err)
	must(t, s.WithTx(ctx, func(tx *sql.Tx) error {
		return execSQL(ctx, tx, `UPDATE conversation SET updated_at='9999-12-31T23:59:59.000000+00:00' WHERE id='fresh-in'`)
	}))

	recInbox, recFlush, err := s.RecoverStaleProcessingBefore(ctx, cutoff)
	must(t, err)
	if recInbox != 1 || recFlush != 0 {
		t.Fatalf("RecoverStaleProcessingBefore = (%d, %d), want (1, 0)", recInbox, recFlush)
	}
	staleItem, err := s.GetInboxItem(ctx, "stale-in")
	must(t, err)
	freshItem, err := s.GetInboxItem(ctx, "fresh-in")
	must(t, err)
	if staleItem.Status != "pending" || freshItem.Status != "processing" {
		t.Fatalf("unexpected statuses: stale=%s fresh=%s", staleItem.Status, freshItem.Status)
	}

}

func TestSchemaV5ToV6MigrationPreservesRowsAndAcceptsCancelledStatus(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "v5.sqlite3")
	db, err := OpenPrivateSQLite(path)
	must(t, err)
	v5Schema := strings.ReplaceAll(strings.ReplaceAll(schemaDDL, captureMessagesDDL, captureDDL),
		"CHECK(status IN ('pending','processing','succeeded','failed','cancelled_project_removed'))",
		"CHECK(status IN ('pending','processing','succeeded','failed'))")
	must(t, execSQL(ctx, db, v5Schema+`
		INSERT INTO schema_meta VALUES(1,5,'created','updated');
		INSERT INTO projects(id,name,dataset_id) VALUES('p1','Project 1','ds-1');
		INSERT INTO capture_inbox(id,project_id,dataset_id,agent_id,session_id,message_id,capture_key,kind,payload_json,status,last_error,last_error_at,attempts,created_at,updated_at)
			VALUES('in-keep','p1','ds-1','agent','s1','m1','ck1','capture_qa','{"k":"v"}','pending','','',0,'c1','u1');
		INSERT INTO session_flush_jobs(id,project_id,dataset_id,session_id,status,last_error,last_error_at,attempts,rerun_requested,created_at,updated_at)
			VALUES('fl-keep','p1','ds-1','s1','failed','boom','err-at',2,0,'c2','u2');
	`))
	must(t, db.Close())

	for range 2 {
		store, err := OpenStore(path)
		must(t, err)
		version, err := store.SchemaVersion()
		must(t, err)
		if version != SchemaVersion {
			t.Fatalf("migrated version = %d, want %d", version, SchemaVersion)
		}
		item, err := store.GetInboxItem(ctx, "in-keep")
		must(t, err)
		if item.PayloadJSON != `{"k":"v"}` || item.Status != "pending" {
			t.Fatalf("preserved inbox item altered: %+v", item)
		}
		flush, err := store.GetSessionFlushJob(ctx, "ds-1", "s1")
		must(t, err)
		if flush.ID != "fl-keep" || flush.Status != "failed" || flush.LastError != "boom" || flush.LastErrorAt != "err-at" || flush.Attempts != 2 {
			t.Fatalf("preserved flush job altered: %+v", flush)
		}
		must(t, store.Close())
	}

	s, err := OpenStore(path)
	must(t, err)
	defer func() { must(t, s.Close()) }()
	must(t, s.DeleteProject(ctx, "p1"))

	item, err := s.GetInboxItem(ctx, "in-keep")
	must(t, err)
	if item.Status != "cancelled_project_removed" {
		t.Fatalf("inbox status after delete = %q, want cancelled_project_removed", item.Status)
	}
	flush, err := s.GetSessionFlushJob(ctx, "ds-1", "s1")
	must(t, err)
	if flush.Status != "cancelled_project_removed" {
		t.Fatalf("flush status after delete = %q, want cancelled_project_removed", flush.Status)
	}
}

func TestDeleteProjectAtomicCleanupAndProtectedGuard(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()

	// 1. Protected project cannot be deleted.
	must(t, s.UpsertProject(ctx, Project{ID: "ml-user-profiles", Name: "ml-user-profiles", DatasetID: "prof-ds", DatasetName: "ml-user-profiles"}))
	wantError(t, s.DeleteProject(ctx, "ml-user-profiles"), ErrForbidden)

	// 2. Normal project with catalog, session relations, ACL, bindings, aliases, and mixed inbox/flush statuses.
	aliasDir := t.TempDir()
	must(t, s.UpsertProject(ctx, Project{
		ID: "p-del", Name: "Delete Me", DatasetID: "ds-del", CodeDatasetID: "ds-code",
		Aliases: []string{aliasDir},
	}))
	must(t, s.UpsertAgent(ctx, Agent{ID: "agent-1", Name: "Agent 1"}))
	maintain := AccessMaintain
	must(t, s.SetACLOverride(ctx, ACLOverride{TargetKind: "project", TargetID: "p-del", AgentID: "agent-1", Access: &maintain}))
	must(t, s.UpsertSessionBinding(ctx, `["agent-1", "s1"]`, "p-del", 100))
	must(t, s.UpsertCatalogDoc(ctx, CatalogDoc{DatasetID: "ds-del", DocID: "d1", Kind: "knowledge", IsKnowledge: true}))
	must(t, s.UpsertCatalogDoc(ctx, CatalogDoc{DatasetID: "ds-code", DocID: "c1", Kind: "raw_doc"}))
	must(t, s.UpsertCatalogSession(ctx, CatalogSession{DatasetID: "ds-del", UserID: "u1", SessionID: "s1"}))
	must(t, s.UpsertCatalogSyncState(ctx, CatalogSyncState{DatasetID: "ds-del", CatalogVersion: "v1"}))
	must(t, s.UpsertSessionRelation(ctx, SessionRelation{DatasetID: "ds-del", SessionID: "s1", ParentSessionID: "root"}))

	// Enqueue 3 inbox items: pending, processing, failed; plus 2 flush jobs: pending and processing.
	for _, id := range []string{"in-pend", "in-proc", "in-fail"} {
		_, err := s.ReserveAndEnqueueCapture(ctx, EnqueueCaptureInput{
			Receipt: CaptureReceipt{CaptureKey: "ck-" + id, UserID: "u1", DatasetID: "ds-del", SessionID: "s-" + id, MessageID: id, PayloadSHA256: "sha-" + id, EntryType: "capture_qa"},
			Inbox:   CaptureInboxItem{ID: id, ProjectID: "p-del", DatasetID: "ds-del", AgentID: "agent-1", SessionID: "s-" + id, MessageID: id, CaptureKey: "ck-" + id, Kind: "capture_qa", PayloadJSON: `{}`},
		})
		must(t, err)
	}
	// Claim in-pend (make it failed), claim in-proc (leave processing), leave in-fail pending? Let's set statuses precisely.
	c1, err := s.ClaimNextInboxItem(ctx)
	must(t, err)
	must(t, s.MarkInboxFailed(ctx, c1.ID, "err"))
	c2, err := s.ClaimNextInboxItem(ctx)
	must(t, err)
	// c2 stays processing, 3rd item stays pending.

	seedCaptureTrace(t, s, "p-del", "ds-del", "sf-proc")
	fl1, _, err := s.EnqueueSessionFlushJob(ctx, "p-del", "ds-del", "sf-proc")
	must(t, err)
	_, err = s.ClaimNextSessionFlushInDatasets(ctx, []string{"ds-del"})
	must(t, err)
	seedCaptureTrace(t, s, "p-del", "ds-del", "sf-pend")
	fl2, _, err := s.EnqueueSessionFlushJob(ctx, "p-del", "ds-del", "sf-pend")
	must(t, err)

	// DeleteProject atomically cleans everything except processing jobs.
	must(t, s.DeleteProject(ctx, "p-del"))

	_, err = s.GetProject(ctx, "p-del")
	wantError(t, err, ErrNotFound)
	_, err = s.GetSessionBinding(ctx, `["agent-1", "s1"]`)
	wantError(t, err, ErrNotFound)
	overrides, err := s.ListACLOverrides(ctx, "project", "p-del")
	must(t, err)
	if len(overrides) != 0 {
		t.Fatalf("ACL overrides leaked: %+v", overrides)
	}
	rels, err := s.ListSessionRelations(ctx, "ds-del")
	must(t, err)
	if len(rels) != 0 {
		t.Fatalf("session_relations leaked: %+v", rels)
	}
	var docsCount, sessCount, syncCount int
	must(t, s.DB().QueryRowContext(ctx, `SELECT
		(SELECT count(*) FROM catalog_docs WHERE dataset_id IN ('ds-del','ds-code')),
		(SELECT count(*) FROM conversation WHERE record_kind='session' AND dataset_id='ds-del'),
		(SELECT count(*) FROM catalog WHERE has_snapshot=1 AND dataset_id='ds-del')`).Scan(&docsCount, &sessCount, &syncCount))
	if docsCount != 0 || sessCount != 0 || syncCount != 0 {
		t.Fatalf("catalog residue after delete: docs=%d sess=%d sync=%d", docsCount, sessCount, syncCount)
	}

	gotFailed, err := s.GetInboxItem(ctx, c1.ID)
	must(t, err)
	gotProc, err := s.GetInboxItem(ctx, c2.ID)
	must(t, err)
	gotPend, err := s.GetInboxItem(ctx, "in-fail")
	must(t, err)
	if gotFailed.Status != "cancelled_project_removed" || gotPend.Status != "cancelled_project_removed" || gotProc.Status != "processing" {
		t.Fatalf("unexpected inbox statuses after delete: failed=%s pend=%s proc=%s", gotFailed.Status, gotPend.Status, gotProc.Status)
	}
	gotFl1, err := s.GetSessionFlushJob(ctx, "ds-del", "sf-proc")
	must(t, err)
	gotFl2, err := s.GetSessionFlushJob(ctx, "ds-del", "sf-pend")
	must(t, err)
	if gotFl1.ID != fl1.ID || gotFl1.Status != "cancelled_project_removed" || gotFl2.ID != fl2.ID || gotFl2.Status != "cancelled_project_removed" {
		t.Fatalf("unexpected flush statuses after delete: fl1=%+v fl2=%+v", gotFl1, gotFl2)
	}

	// 3. Enqueueing for a removed project is rejected inside WithTx.
	_, err = s.ReserveAndEnqueueCapture(ctx, EnqueueCaptureInput{
		Receipt: CaptureReceipt{CaptureKey: "ck-after", UserID: "u1", DatasetID: "ds-del", SessionID: "s-after", MessageID: "m-after", PayloadSHA256: "sha-after", EntryType: "capture_qa"},
		Inbox:   CaptureInboxItem{ID: "in-after", ProjectID: "p-del", DatasetID: "ds-del", AgentID: "agent-1", SessionID: "s-after", MessageID: "m-after", CaptureKey: "ck-after", Kind: "capture_qa", PayloadJSON: `{}`},
	})
	wantError(t, err, ErrNotFound)
	_, _, err = s.EnqueueSessionFlushJob(ctx, "p-del", "ds-del", "sf-after")
	wantError(t, err, ErrNotFound)
}

func TestDeletedProjectProcessingTasksNeverRequeueOrClaim(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()

	must(t, s.UpsertProject(ctx, Project{ID: "p-gone", Name: "Gone", DatasetID: "ds-gone"}))

	// Seed 2 processing inbox items (one for RequeueInboxItem, one for RecoverStaleProcessingBefore).
	for _, id := range []string{"in-requeue", "in-stale"} {
		_, err := s.ReserveAndEnqueueCapture(ctx, EnqueueCaptureInput{
			Receipt: CaptureReceipt{CaptureKey: "ck-" + id, UserID: "u", DatasetID: "ds-gone", SessionID: "s-" + id, MessageID: id, PayloadSHA256: "sha-" + id, EntryType: "capture_qa"},
			Inbox:   CaptureInboxItem{ID: id, ProjectID: "p-gone", DatasetID: "ds-gone", AgentID: "agent", SessionID: "s-" + id, MessageID: id, CaptureKey: "ck-" + id, Kind: "capture_qa", PayloadJSON: `{}`},
		})
		must(t, err)
		_, err = s.ClaimNextInboxItem(ctx)
		must(t, err)
	}

	seedCaptureTrace(t, s, "p-gone", "ds-gone", "sf-succ")
	_, _, err := s.EnqueueSessionFlushJob(ctx, "p-gone", "ds-gone", "sf-succ")
	must(t, err)
	claim, err := s.ClaimNextSessionFlushInDatasets(ctx, []string{"ds-gone"})
	must(t, err)
	must(t, s.DeleteProject(ctx, "p-gone"))
	must(t, s.RequeueInboxItem(ctx, "in-requeue"))
	_, _, err = s.RecoverStaleProcessing(ctx)
	must(t, err)
	for _, id := range []string{"in-requeue", "in-stale"} {
		item, err := s.GetInboxItem(ctx, id)
		must(t, err)
		if item.Status != "cancelled_project_removed" {
			t.Fatalf("orphan became claimable: %+v", item)
		}
	}
	wantError(t, s.CompleteSessionExtraction(ctx, claim, "succeeded", "", "late", nil), ErrNotFound)
	job, err := s.GetSessionFlushJob(ctx, "ds-gone", "sf-succ")
	must(t, err)
	if job.Status != "cancelled_project_removed" {
		t.Fatalf("orphan extract: %+v", job)
	}
	must(t, execSQL(ctx, s.DB(), `UPDATE conversation SET status='pending' WHERE id='in-requeue'`))
	_, err = s.ClaimNextInboxItem(ctx)
	wantError(t, err, ErrNotFound)
	must(t, execSQL(ctx, s.DB(), `UPDATE conversation SET extract_work_phase='queued' WHERE extract_batch_id=?`, claim.ID))
	_, err = s.ClaimNextSessionFlushExcludingDatasets(ctx, nil)
	wantError(t, err, ErrNotFound)
}

func TestDeleteProjectNormalizedUUIDCatalogCleanupAndSharedProtection(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()

	const (
		unformattedDS   = "11111111222233334444555566667777"
		canonicalDS     = "11111111-2222-3333-4444-555566667777"
		sharedUpperDS   = "AAAAAAAA-BBBB-CCCC-DDDD-EEEEEEEEEEEE"
		sharedCompactDS = "aaaaaaaabbbbccccddddeeeeeeeeeeee"
	)
	must(t, s.UpsertProject(ctx, Project{ID: "p-mix", Name: "Mix", DatasetID: unformattedDS, CodeDatasetID: sharedUpperDS}))
	must(t, s.UpsertProject(ctx, Project{ID: "p-keep", Name: "Keep", DatasetID: sharedCompactDS}))

	must(t, s.UpsertCatalogDoc(ctx, CatalogDoc{DatasetID: canonicalDS, DocID: "d-del", Kind: "knowledge", IsKnowledge: true}))
	must(t, s.UpsertCatalogSession(ctx, CatalogSession{DatasetID: canonicalDS, UserID: "u1", SessionID: "s-del"}))
	must(t, s.UpsertCatalogSyncState(ctx, CatalogSyncState{DatasetID: canonicalDS, CatalogVersion: "v1"}))
	must(t, s.UpsertSessionRelation(ctx, SessionRelation{DatasetID: canonicalDS, SessionID: "s-del", ParentSessionID: "root"}))

	must(t, s.UpsertCatalogDoc(ctx, CatalogDoc{DatasetID: sharedCompactDS, DocID: "d-shared", Kind: "knowledge", IsKnowledge: true}))

	must(t, s.DeleteProject(ctx, "p-mix"))

	var delDocs, delSess, delSync, delRel, sharedDocs int
	must(t, s.DB().QueryRowContext(ctx, `SELECT
		(SELECT count(*) FROM catalog_docs WHERE LOWER(REPLACE(dataset_id,'-',''))=?1),
		(SELECT count(*) FROM conversation WHERE record_kind='session' AND LOWER(REPLACE(dataset_id,'-',''))=?1),
		(SELECT count(*) FROM catalog WHERE has_snapshot=1 AND LOWER(REPLACE(dataset_id,'-',''))=?1),
		(SELECT count(*) FROM conversation WHERE record_kind='relation' AND LOWER(REPLACE(dataset_id,'-',''))=?1),
		(SELECT count(*) FROM catalog_docs WHERE LOWER(REPLACE(dataset_id,'-',''))=?2)`,
		unformattedDS, sharedCompactDS).Scan(&delDocs, &delSess, &delSync, &delRel, &sharedDocs))
	if delDocs != 0 || delSess != 0 || delSync != 0 || delRel != 0 {
		t.Fatalf("unformatted UUID project left catalog residue: docs=%d sess=%d sync=%d rel=%d", delDocs, delSess, delSync, delRel)
	}
	if sharedDocs != 1 {
		t.Fatalf("shared dataset catalog doc was wrongly deleted across UUID formats: sharedDocs=%d", sharedDocs)
	}
}

func TestReconnectedProjectFlushOwnershipHandoverAndOrphanInboxNonBlocking(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()

	must(t, s.UpsertProject(ctx, Project{ID: "p-a", Name: "A", DatasetID: "ds-reconn"}))
	seedCaptureTrace(t, s, "p-a", "ds-reconn", "sess-handover")
	_, _, err := s.EnqueueSessionFlushJob(ctx, "p-a", "ds-reconn", "sess-handover")
	must(t, err)
	old, err := s.ClaimNextSessionFlushInDatasets(ctx, []string{"ds-reconn"})
	must(t, err)
	must(t, s.DeleteProject(ctx, "p-a"))
	must(t, s.UpsertProject(ctx, Project{ID: "p-b", Name: "B", DatasetID: "ds-reconn"}))
	seedCaptureTrace(t, s, "p-b", "ds-reconn", "sess-handover")
	_, _, err = s.EnqueueSessionFlushJob(ctx, "p-b", "ds-reconn", "sess-handover")
	must(t, err)
	wantError(t, s.CompleteSessionExtraction(ctx, old, "succeeded", "", "late", nil), ErrNotFound)
	current, err := s.ClaimNextSessionFlushInDatasets(ctx, []string{"ds-reconn"})
	must(t, err)
	if current.ProjectID != "p-b" || old.ID == current.ID {
		t.Fatalf("ownership handover attached stale attempt: %+v", current)
	}

	// 2. 3B-R2-02: Removed project's in-flight inbox failure marks cancelled_project_removed (not failed)
	// and never blocks reconnected project B's flush job.
	must(t, s.UpsertProject(ctx, Project{ID: "p-old", Name: "Old", DatasetID: "ds-unblock"}))
	_, err = s.ReserveAndEnqueueCapture(ctx, EnqueueCaptureInput{
		Receipt: CaptureReceipt{CaptureKey: "ck-old", UserID: "u", DatasetID: "ds-unblock", SessionID: "sess-unblock", MessageID: "m1", PayloadSHA256: "sha1", EntryType: "capture_qa"},
		Inbox:   CaptureInboxItem{ID: "in-old", ProjectID: "p-old", DatasetID: "ds-unblock", AgentID: "agent", SessionID: "sess-unblock", MessageID: "m1", CaptureKey: "ck-old", Kind: "capture_qa", PayloadJSON: `{}`},
	})
	must(t, err)
	_, err = s.ClaimNextInboxItem(ctx)
	must(t, err)
	must(t, s.DeleteProject(ctx, "p-old"))
	must(t, s.MarkInboxFailed(ctx, "in-old", "engine error"))
	gotOld, err := s.GetInboxItem(ctx, "in-old")
	must(t, err)
	if gotOld.Status != "cancelled_project_removed" {
		t.Fatalf("removed project MarkInboxFailed status = %q, want cancelled_project_removed", gotOld.Status)
	}

	// Even if a legacy failed row from p-old existed, B's flush must not be blocked.
	must(t, s.WithTx(ctx, func(tx *sql.Tx) error {
		return execSQL(ctx, tx, `UPDATE conversation SET status='failed' WHERE id='in-old'`)
	}))
	must(t, s.UpsertProject(ctx, Project{ID: "p-new", Name: "New", DatasetID: "ds-unblock"}))
	seedCaptureTrace(t, s, "p-new", "ds-unblock", "sess-unblock")
	flNew, _, err := s.EnqueueSessionFlushJob(ctx, "p-new", "ds-unblock", "sess-unblock")
	must(t, err)
	claimedNew, err := s.ClaimNextSessionFlushInDatasets(ctx, []string{"ds-unblock"})
	must(t, err)
	if claimedNew.ID != flNew.ID {
		t.Fatalf("orphan removed-project inbox row blocked new project flush: got %+v", claimedNew)
	}
}

func TestSchemaV5ToV6NormalizesBraceAndUrnUUIDs(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "v5-uuid.sqlite3")
	db, err := OpenPrivateSQLite(path)
	must(t, err)
	v5Schema := strings.ReplaceAll(strings.ReplaceAll(schemaDDL, captureMessagesDDL, captureDDL),
		"CHECK(status IN ('pending','processing','succeeded','failed','cancelled_project_removed'))",
		"CHECK(status IN ('pending','processing','succeeded','failed'))")
	must(t, execSQL(ctx, db, v5Schema+`
		INSERT INTO schema_meta VALUES(1,5,'created','updated');
		INSERT INTO projects(id,name,dataset_id,code_dataset_id) VALUES('p1','P1','{11111111-2222-3333-4444-555566667777}','urn:uuid:AAAAAAAA-BBBB-CCCC-DDDD-EEEEEEEEEEEE');
		INSERT INTO common_config(singleton,id,name,dataset_id) VALUES(1,'common','Common','{99999999-8888-7777-6666-555544443333}');
	`))
	must(t, db.Close())

	s, err := OpenStore(path)
	must(t, err)
	defer func() { must(t, s.Close()) }()
	p, err := s.GetProject(ctx, "p1")
	must(t, err)
	if p.DatasetID != "11111111-2222-3333-4444-555566667777" || p.CodeDatasetID != "aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee" {
		t.Fatalf("v5->v6 did not normalize project UUIDs: %+v", p)
	}
	c, err := s.GetCommonConfig(ctx)
	must(t, err)
	if c.DatasetID != "99999999-8888-7777-6666-555544443333" {
		t.Fatalf("v5->v6 did not normalize common_config UUID: %+v", c)
	}
}

func TestSchemaV6ToV7AndDebouncedSessionFlush(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "v6-flush.sqlite3")
	db, err := OpenPrivateSQLite(path)
	must(t, err)
	v6Flush := strings.Replace(sessionFlushDDL,
		" ready_at TEXT NOT NULL DEFAULT '', first_queued_at TEXT NOT NULL DEFAULT '', pending_qa_count INTEGER NOT NULL DEFAULT 0,\n", "", 1)
	v6DDL := strings.Replace(strings.ReplaceAll(schemaDDL, captureMessagesDDL, captureDDL), sessionFlushDDL, v6Flush, 1)
	must(t, execSQL(ctx, db, v6DDL+`
		INSERT INTO schema_meta VALUES(1,6,'created','updated');
		INSERT INTO projects(id,name,dataset_id) VALUES('p1','P1','ds-1');
		INSERT INTO capture_receipts VALUES('legacy-key','u','ds-1','sess-legacy','legacy','digest','capture_qa','entry',NULL,'saved','2026-01-01T00:00:00.000000+00:00');
		INSERT INTO session_flush_jobs(id,project_id,dataset_id,session_id,status,last_error,last_error_at,attempts,rerun_requested,created_at,updated_at)
			VALUES('flush:legacy','p1','ds-1','sess-legacy','pending','','',0,0,'2026-01-01T00:00:00.000000+00:00','2026-01-01T00:00:00.000000+00:00');
	`))
	must(t, db.Close())

	s, err := OpenStore(path)
	must(t, err)
	defer func() { must(t, s.Close()) }()

	ver, err := s.SchemaVersion()
	must(t, err)
	if ver != SchemaVersion {
		t.Fatalf("schema version = %d, want %d", ver, SchemaVersion)
	}
	// Legacy row with ready_at='' stays immediately claimable.
	legacy, err := s.ClaimNextSessionFlushExcludingDatasetsAt(ctx, nil, time.Date(2026, 1, 2, 0, 0, 0, 0, time.UTC))
	must(t, err)
	if legacy.ID != "flush:legacy" {
		t.Fatalf("claimed legacy job = %+v", legacy)
	}
	must(t, s.CompleteSessionExtraction(ctx, legacy, "succeeded", "", "", nil))

	base := time.Date(2026, 11, 28, 4, 0, 0, 0, time.UTC)
	add := func(id string, offset time.Duration) (SessionFlushJob, bool) {
		item := seedCaptureQA(t, s, "p1", "ds-1", "sess-deb", id)
		ready, err := s.ScheduleSessionMaterial(ctx, item, base.Add(offset), 2*time.Minute, 3)
		must(t, err)
		must(t, s.MarkInboxSucceeded(ctx, item.ID))
		job, err := scanSessionFlushJob(s.DB().QueryRowContext(ctx, `SELECT * FROM (`+batchRows+`) WHERE
		 dataset_id='ds-1' AND session_id='sess-deb' AND status='pending'`))
		must(t, err)
		return job, ready
	}
	j1, ready := add("one", 0)
	if ready || j1.ReadyAt != FormatUTCMicro(base.Add(2*time.Minute)) {
		t.Fatalf("first: %+v", j1)
	}
	_, err = s.ClaimNextSessionFlushExcludingDatasetsAt(ctx, nil, base.Add(30*time.Second))
	wantError(t, err, ErrNotFound)
	j2, ready := add("two", 90*time.Second)
	if ready || j2.ReadyAt != FormatUTCMicro(base.Add(2*time.Minute)) {
		t.Fatalf("maxWait: %+v", j2)
	}
	j3, ready := add("three", 95*time.Second)
	if !ready || j3.PendingQACount != 3 {
		t.Fatalf("threshold: %+v", j3)
	}
	first, err := s.ClaimNextSessionFlushExcludingDatasetsAt(ctx, nil, base.Add(95*time.Second))
	must(t, err)
	late, _ := add("four", 100*time.Second)
	must(t, s.CompleteSessionExtraction(ctx, first, "succeeded", "", "run", first.EntryIDs))
	if late.ID == first.ID || late.ReadyAt != FormatUTCMicro(base.Add(220*time.Second)) {
		t.Fatalf("late member: %+v", late)
	}
	promoted, queued, err := s.EnqueueSessionFlushJob(ctx, "p1", "ds-1", "sess-deb")
	must(t, err)
	if !queued || promoted.ID != late.ID || promoted.ReadyAt != "" {
		t.Fatalf("SessionEnd: %+v", promoted)
	}
}

func seedCaptureTrace(t *testing.T, s *Store, project, dataset, session string) {
	t.Helper()
	now := NowUTCMicro()
	must(t, execSQL(context.Background(), s.DB(), `INSERT INTO conversation
	 (id,project_id,dataset_id,agent_id,session_id,message_id,kind,status,capture_phase,extract_work_phase,created_at,updated_at)
	 VALUES(?,?,?,?,?,?,'capture_trace','succeeded','saved','not_required',?,?)`,
		project+":"+session, project, dataset, "agent", session, session, now, now))
}

func seedCaptureQA(t *testing.T, s *Store, project, dataset, session, id string) CaptureInboxItem {
	t.Helper()
	ctx := context.Background()
	_, err := s.ReserveAndEnqueueCapture(ctx, EnqueueCaptureInput{
		Receipt: CaptureReceipt{CaptureKey: id, UserID: "u", DatasetID: dataset, SessionID: session, MessageID: id, PayloadSHA256: "digest-" + id, EntryType: "capture_qa"},
		Inbox:   CaptureInboxItem{ID: id, ProjectID: project, DatasetID: dataset, AgentID: "agent", SessionID: session, MessageID: id, CaptureKey: id, Kind: "capture_qa", PayloadJSON: `{}`},
	})
	must(t, err)
	item, err := s.ClaimNextInboxItem(ctx)
	must(t, err)
	must(t, s.ConfirmCaptureStored(ctx, item, "entry-"+id, ""))
	return item
}

func TestClaimNextFastInboxItemInDatasets(t *testing.T) {
	ctx := context.Background()
	s, err := OpenStore(filepath.Join(t.TempDir(), "fast-inbox.sqlite3"))
	must(t, err)
	defer func() { must(t, s.Close()) }()
	must(t, s.UpsertProject(ctx, Project{ID: "p1", Name: "P1", DatasetID: "ds-1", AutoCapture: true}))

	enqueue := func(id, kind, sess, payload string) {
		_, err := s.EnqueueInboxItem(ctx, CaptureInboxItem{
			ID: id, ProjectID: "p1", DatasetID: "ds-1", AgentID: "agent",
			SessionID: sess, MessageID: id, Kind: kind, PayloadJSON: payload,
		})
		must(t, err)
	}
	enqueue("doc-1", "document", "s1", `{"content":"doc","extract_mode":"default"}`)
	enqueue("tg-1", "capture_trace", "s1", `{"content":{"origin_function":"Read"},"extract_mode":"tool_graph"}`)
	enqueue("tg-case", "capture_trace", "s1", `{"content":{"origin_function":"Read"},"Extract_Mode":"tool_graph"}`)
	enqueue("tg-dup", "capture_trace", "s1", `{"content":{"origin_function":"Read"},"extract_mode":"default","extract_mode":"tool_graph"}`)
	enqueue("tg-dup-rev", "capture_trace", "s1", `{"content":{"origin_function":"Read"},"extract_mode":"tool_graph","Extract_Mode":"default"}`)
	enqueue("qa-non-owner", "capture_qa", "s1", `{"content":{"question":"q","answer":"a"},"engine_user_id":"user-2"}`)
	enqueue("qa-non-owner-case", "capture_qa", "s1", `{"content":{"question":"q","answer":"a"},"ENGINE_USER_ID":"user-2"}`)
	_, err = s.DB().ExecContext(ctx, `INSERT INTO conversation(id,project_id,dataset_id,agent_id,session_id,message_id,kind,payload_json,status,attempts,created_at,updated_at)
		VALUES
		('qa-no-sess','p1','ds-1','agent','','qa-no-sess','capture_qa','{"content":{"question":"q","answer":"a"}}','pending',0,'2026-01-01T00:00:00.000000+00:00','2026-01-01T00:00:00.000000+00:00'),
		('trace-bad-json','p1','ds-1','agent','s1','trace-bad-json','capture_trace','{bad-json','pending',0,'2026-01-01T00:00:00.000000+00:00','2026-01-01T00:00:00.000000+00:00')`)
	must(t, err)
	enqueue("qa-owner", "capture_qa", "s1", `{"content":{"question":"q","answer":"a"}}`)
	enqueue("trace-1", "capture_trace", "s1", `{"content":{"origin_function":"Read"}}`)

	// With allowDeferredQA=false: only default-mode valid-JSON capture_trace is eligible.
	got, err := s.ClaimNextFastInboxItemInDatasets(ctx, []string{"ds-1"}, false)
	must(t, err)
	if got.ID != "trace-1" {
		t.Fatalf("allowDeferredQA=false claimed %q, want trace-1", got.ID)
	}
	if _, err := s.ClaimNextFastInboxItemInDatasets(ctx, []string{"ds-1"}, false); !errors.Is(err, ErrNotFound) {
		t.Fatalf("allowDeferredQA=false second claim = %v, want ErrNotFound", err)
	}

	// With allowDeferredQA=true: owner-scoped default-mode capture_qa with session_id is eligible,
	// while document, tool_graph (including case/duplicate keys), non-owner QA, sessionless QA,
	// and malformed JSON remain untouched.
	got, err = s.ClaimNextFastInboxItemExcludingDatasets(ctx, []string{"ds-other"}, true)
	must(t, err)
	if got.ID != "qa-owner" {
		t.Fatalf("allowDeferredQA=true claimed %q, want qa-owner", got.ID)
	}
	if _, err := s.ClaimNextFastInboxItemExcludingDatasets(ctx, nil, true); !errors.Is(err, ErrNotFound) {
		t.Fatalf("allowDeferredQA=true second claim = %v, want ErrNotFound", err)
	}
}

func TestSessionFlushFairSchedulingAgingAndRestartPreservation(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	must(t, s.UpsertProject(ctx, Project{ID: "p-fair", Name: "Fair", DatasetID: "ds-fair"}))

	now := time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC)
	seedJob := func(sess string, queuedAt, updatedAt time.Time, pendingQA int) SessionFlushJob {
		for i := range pendingQA {
			item := seedCaptureQA(t, s, "p-fair", "ds-fair", sess, fmt.Sprintf("%s-%d", sess, i))
			_, err := s.ScheduleSessionMaterial(ctx, item, queuedAt, 0, 0)
			must(t, err)
			must(t, s.MarkInboxSucceeded(ctx, item.ID))
		}
		job, err := s.GetSessionFlushJob(ctx, "ds-fair", sess)
		must(t, err)
		must(t, execSQL(ctx, s.DB(), `UPDATE conversation SET extract_work_phase_at=? WHERE extract_batch_id=?`, FormatUTCMicro(updatedAt), job.ID))
		return job
	}

	// 1. Short-session-first for young (<15m) jobs, while aged (>=15m) jobs preempt and order by oldest first_queued_at.
	agedOldest := seedJob("sess-aged-1", now.Add(-25*time.Minute), now.Add(-1*time.Second), 12) // newest updated_at, oldest first_queued_at!
	agedSecond := seedJob("sess-aged-2", now.Add(-16*time.Minute), now.Add(-10*time.Minute), 2)
	youngLong := seedJob("sess-young-long", now.Add(-10*time.Minute), now.Add(-10*time.Minute), 8)
	youngShort := seedJob("sess-young-short", now.Add(-2*time.Minute), now.Add(-1*time.Second), 1)

	wantOrder := []string{agedOldest.ID, agedSecond.ID, youngShort.ID, youngLong.ID}
	for i, wantID := range wantOrder {
		claimed, err := s.ClaimNextSessionFlushExcludingDatasetsAt(ctx, nil, now)
		must(t, err)
		if claimed.ID != wantID {
			t.Fatalf("claim #%d = %s, want %s (order=%v)", i+1, claimed.ID, wantID, wantOrder)
		}
		if i == 0 {
			// Verify restart recovery & requeue preserve immutable first_queued_at (never kick to tail via updated_at).
			must(t, s.CompleteSessionExtraction(ctx, claimed, "queued", "", "", nil))
			requeued, err := s.GetSessionFlushJob(ctx, "ds-fair", "sess-aged-1")
			must(t, err)
			if requeued.FirstQueuedAt != FormatUTCMicro(now.Add(-25*time.Minute)) {
				t.Fatalf("RequeueSessionFlush overwrote first_queued_at: got %q", requeued.FirstQueuedAt)
			}
			// Re-claim must STILL pick agedOldest first despite fresh updated_at!
			reclaimed, err := s.ClaimNextSessionFlushExcludingDatasetsAt(ctx, nil, now)
			must(t, err)
			if reclaimed.ID != agedOldest.ID {
				t.Fatalf("requeued old job kicked to tail: claimed %s, want %s", reclaimed.ID, agedOldest.ID)
			}
			// RecoverStaleProcessingBefore must ALSO preserve first_queued_at.
			_, recFlush, err := s.RecoverStaleProcessingBefore(ctx, "")
			must(t, err)
			if recFlush != 12 {
				t.Fatalf("expected 12 recovered batch members, got %d", recFlush)
			}
			recovered, err := s.GetSessionFlushJob(ctx, "ds-fair", "sess-aged-1")
			must(t, err)
			if recovered.FirstQueuedAt != FormatUTCMicro(now.Add(-25*time.Minute)) {
				t.Fatalf("RecoverStaleProcessingBefore overwrote first_queued_at: got %q", recovered.FirstQueuedAt)
			}
			claimed, err = s.ClaimNextSessionFlushExcludingDatasetsAt(ctx, nil, now)
			must(t, err)
			if claimed.ID != agedOldest.ID {
				t.Fatalf("recovered old job kicked to tail: claimed %s, want %s", claimed.ID, agedOldest.ID)
			}
		}
		err = s.CompleteSessionExtraction(ctx, claimed, "succeeded", "", "", claimed.EntryIDs)
		must(t, err)
	}
}

func TestCaptureUsesExactNonUUIDProjectOwnership(t *testing.T) {
	ctx := t.Context()
	s := newTestStore(t)
	must(t, s.UpsertProject(ctx, Project{ID: "a", Name: "A", DatasetID: "scope-a"}))
	must(t, s.UpsertProject(ctx, Project{ID: "b", Name: "B", DatasetID: "scopea"}))
	t.Run("implicit owner", func(t *testing.T) {
		err := s.WithTx(ctx, func(tx *sql.Tx) error {
			owner, err := resolveSessionFlushProjectTx(ctx, tx, "", "scopea")
			if err == nil && owner != "b" {
				t.Errorf("resolved unrelated owner %q for scopea", owner)
			}
			return err
		})
		must(t, err)
	})
	t.Run("explicit enqueue", func(t *testing.T) {
		receipt := CaptureReceipt{CaptureKey: "scope-check", UserID: "user", DatasetID: "scopea",
			SessionID: "session", MessageID: "message", PayloadSHA256: "digest", EntryType: "capture_qa"}
		in := EnqueueCaptureInput{Receipt: receipt, Inbox: CaptureInboxItem{ID: "task-scope-check",
			ProjectID: "a", DatasetID: "scopea", AgentID: "agent", CaptureKey: receipt.CaptureKey,
			SessionID: receipt.SessionID, MessageID: receipt.MessageID, Kind: "capture_qa", PayloadJSON: `{}`}}
		_, err := s.ReserveAndEnqueueCapture(ctx, in)
		wantError(t, err, ErrNotFound)
	})
	t.Run("rebind cannot revive old inbox", func(t *testing.T) {
		s := newTestStore(t)
		must(t, s.UpsertProject(ctx, Project{ID: "rebound", Name: "Rebound", DatasetID: "old-scope"}))
		item, err := s.EnqueueInboxItem(ctx, CaptureInboxItem{ID: "old-ready", ProjectID: "rebound", DatasetID: "old-scope",
			AgentID: "agent", SessionID: "s", MessageID: "m", Kind: "capture_qa", PayloadJSON: `{}`})
		must(t, err)
		claimed, err := s.ClaimNextInboxItem(ctx)
		must(t, err)
		if claimed.ID != item.ID {
			t.Fatalf("initial claim picked %s", claimed.ID)
		}
		_, err = s.EnqueueInboxItem(ctx, CaptureInboxItem{ID: "old-second", ProjectID: "rebound", DatasetID: "old-scope",
			AgentID: "agent", SessionID: "s", MessageID: "n", Kind: "capture_qa", PayloadJSON: `{}`})
		must(t, err)
		must(t, s.UpsertProject(ctx, Project{ID: "rebound", Name: "Rebound", DatasetID: "oldscope"}))
		_, err = s.ClaimNextInboxItem(ctx)
		if !errors.Is(err, ErrNotFound) {
			t.Errorf("ordinary claim treated old-dataset tasks as active after rebind: %v", err)
		}
		_, _, err = s.RecoverStaleProcessing(ctx)
		must(t, err)
		item, err = s.GetInboxItem(ctx, item.ID)
		must(t, err)
		if item.Status != "cancelled_project_removed" {
			t.Errorf("stale processing recovered as %q after dataset rebind", item.Status)
		}
	})
	t.Run("rebind cannot revive queued extraction", func(t *testing.T) {
		s := newTestStore(t)
		must(t, s.UpsertProject(ctx, Project{ID: "rebound", Name: "Rebound", DatasetID: "old-scope"}))
		_, err := s.EnqueueInboxItem(ctx, CaptureInboxItem{ID: "will-flush", ProjectID: "rebound", DatasetID: "old-scope",
			AgentID: "agent", SessionID: "flush", MessageID: "message", Kind: "capture_qa", PayloadJSON: `{}`})
		must(t, err)
		_, queued, err := s.EnqueueSessionFlushJob(ctx, "rebound", "old-scope", "flush")
		must(t, err)
		if !queued {
			t.Fatal("capture did not queue its extraction before rebind")
		}
		must(t, s.UpsertProject(ctx, Project{ID: "rebound", Name: "Rebound", DatasetID: "oldscope"}))
		ready, err := s.HasReadySessionFlushJobs(ctx, time.Now())
		must(t, err)
		pending, err := s.HasPendingSessionFlushJobs(ctx)
		must(t, err)
		if ready || pending {
			t.Fatalf("old extraction remains active after rebind: ready=%v pending=%v", ready, pending)
		}
		_, err = s.ClaimNextSessionFlushExcludingDatasets(ctx, nil)
		wantError(t, err, ErrNotFound)
	})
	t.Run("legacy UUID spellings still match", func(t *testing.T) {
		must(t, s.UpsertProject(ctx, Project{ID: "uuid", Name: "UUID", DatasetID: "{12345678-1234-1234-ABCD-123456789ABC}"}))
		err := s.WithTx(ctx, func(tx *sql.Tx) error {
			owner, err := resolveSessionFlushProjectTx(ctx, tx, "", "1234567812341234abcd123456789abc")
			if err == nil && owner != "uuid" {
				t.Errorf("UUID owner=%q", owner)
			}
			return err
		})
		must(t, err)
	})
}

func TestSessionImproveCooldownSurvivesRestartAndInFlightArrivals(t *testing.T) {
	for _, outcome := range []string{"succeeded", "reconciled", "forced"} {
		t.Run(outcome, func(t *testing.T) {
			ctx := t.Context()
			path := filepath.Join(t.TempDir(), "timing.sqlite3")
			s, err := OpenStore(path)
			must(t, err)
			base := time.Now().UTC().Add(-time.Minute)
			must(t, s.UpsertProject(ctx, Project{ID: "p", Name: "P", DatasetID: "d"}))
			add := func(id string) {
				item := seedCaptureQA(t, s, "p", "d", "sess", id)
				ready, err := s.ScheduleSessionMaterial(ctx, item, base, SessionImproveCooldown, 1)
				must(t, err)
				if !ready {
					t.Fatal("new batch should reach the threshold before previous success")
				}
				must(t, s.MarkInboxSucceeded(ctx, item.ID))
			}
			add("first")
			first, err := s.ClaimNextSessionFlushExcludingDatasetsAt(ctx, nil, base)
			must(t, err)
			add("next")
			if outcome == "forced" {
				_, _, err := s.EnqueueSessionFlushJob(ctx, "p", "d", "sess")
				must(t, err)
			}
			if outcome == "reconciled" {
				must(t, s.CompleteSessionExtraction(ctx, first, "unknown", "timeout", "", nil))
				unknown, err := s.ListUnknownSessionExtractions(ctx, "p")
				must(t, err)
				if len(unknown) != 1 {
					t.Fatalf("expected one unresolved QA, got %v", unknown)
				}
				must(t, s.ReconcileUnknownSessionExtraction(ctx, unknown[0], true, false))
			} else {
				must(t, s.CompleteSessionExtraction(ctx, first, "succeeded", "", "", first.EntryIDs))
			}
			must(t, s.Close())
			s, err = OpenStore(path)
			must(t, err)
			defer s.Close()
			var resultAt string
			must(t, s.DB().QueryRowContext(ctx, "SELECT extract_engine_result_at FROM capture_messages WHERE id='first'").Scan(&resultAt))
			result, ok := ParseUTCMicro(resultAt)
			if !ok {
				t.Fatal(resultAt)
			}
			if outcome != "forced" {
				_, err := s.ClaimNextSessionFlushExcludingDatasetsAt(ctx, nil, result.Add(24*time.Hour-time.Microsecond))
				wantError(t, err, ErrNotFound)
				result = result.Add(24 * time.Hour)
			}
			job, err := s.ClaimNextSessionFlushExcludingDatasetsAt(ctx, nil, result)
			must(t, err)
			if job.ID == first.ID || len(job.EntryIDs) != 1 || job.EntryIDs[0] != "entry-next" {
				t.Fatalf("incorrect second batch: %+v", job)
			}
		})
	}
}

func TestSessionImproveFallbackAndCooldownForNewBatches(t *testing.T) {
	ctx := t.Context()
	s := newTestStore(t)
	must(t, s.UpsertProject(ctx, Project{ID: "p", Name: "P", DatasetID: "d"}))
	base := time.Now().UTC().Add(-24 * time.Hour).Truncate(time.Microsecond)
	add := func(session, id string, at time.Time, threshold int) bool {
		item := seedCaptureQA(t, s, "p", "d", session, id)
		ready, err := s.ScheduleSessionMaterial(ctx, item, at, 24*time.Hour, threshold)
		must(t, err)
		must(t, s.MarkInboxSucceeded(ctx, item.ID))
		return ready
	}
	if add("short", "qa1", base, 150) || add("short", "qa2", base.Add(23*time.Hour), 150) {
		t.Fatal("short session ran early")
	}
	_, err := s.ClaimNextSessionFlushExcludingDatasetsAt(ctx, nil, base.Add(24*time.Hour-time.Microsecond))
	wantError(t, err, ErrNotFound)
	job, err := s.ClaimNextSessionFlushExcludingDatasetsAt(ctx, nil, base.Add(24*time.Hour))
	must(t, err)
	if len(job.EntryIDs) != 2 {
		t.Fatalf("fallback batch: %+v", job)
	}
	must(t, s.CompleteSessionExtraction(ctx, job, "succeeded", "", "", job.EntryIDs))
	now := time.Now().UTC()
	if add("short", "qa3", now, 1) || !add("another", "qa4", now, 1) {
		t.Fatal("cooldown should apply only to the previously successful session")
	}
	job, err = s.ClaimNextSessionFlushExcludingDatasetsAt(ctx, nil, now)
	must(t, err)
	if job.SessionID != "another" {
		t.Fatal(job)
	}
}
