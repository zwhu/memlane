package domain

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
)

func TestMigrateCatalogStatesPreservesIndependentSnapshotAndPublish(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "catalog-v11.sqlite3")
	legacy, err := OpenPrivateSQLite(path)
	must(t, err)
	_, err = legacy.Exec(schemaMetaDDL + legacyCatalogStatesDDL + `
		INSERT INTO schema_meta VALUES(1,11,'created','updated');
		INSERT INTO catalog_sync_state VALUES
			('both','hex',8,7,6,'max-updated',5,'hash',4,3,2,1,'session-sig','8','synced'),
			('snapshot-only','',0,0,0,'',0,'',0,0,0,0,'','','');
		INSERT INTO catalog_publish_state VALUES
			('both','p','failed','publish failure','error-at',3,'publish-at'),
			('pending-only','p','pending','','',0,'queued');
	`)
	must(t, err)
	prepareCaptureV11Fixture(t, legacy)
	must(t, legacy.Close())

	wantSnapshot := CatalogSyncState{
		DatasetID: "both", DatasetHex: "hex", DocCount: 8, MaxRowID: 7, SumRowID: 6, MaxUpdatedAt: "max-updated",
		IDChecksum: 5, DataHash: "hash", KnowledgeCount: 4, RawDocCount: 3, CommonCount: 2,
		SessionCount: 1, SessionSig: "session-sig", CatalogVersion: "8", SyncedAt: "synced",
	}
	wantPublish := CatalogPublishState{
		DatasetID: "both", ProjectID: "p", Status: "failed", LastError: "publish failure",
		LastErrorAt: "error-at", Attempts: 3, UpdatedAt: "publish-at",
	}
	for _, step := range []string{"upgrade", "reopen"} {
		t.Run(step, func(t *testing.T) {
			store, err := OpenStore(path)
			must(t, err)
			defer store.Close()
			var catalogRows, legacyTables int
			must(t, store.DB().QueryRow(`SELECT
				(SELECT count(*) FROM catalog),
				(SELECT count(*) FROM sqlite_schema WHERE type='table' AND name IN ('catalog_sync_state','catalog_publish_state'))`).
				Scan(&catalogRows, &legacyTables))
			if catalogRows != 3 || legacyTables != 0 {
				t.Fatalf("catalog rows = %d, old tables = %d", catalogRows, legacyTables)
			}
			snapshot, err := store.GetCatalogSyncState(ctx, "both")
			if err != nil || snapshot != wantSnapshot {
				t.Fatalf("snapshot = %+v, %v, want %+v", snapshot, err, wantSnapshot)
			}
			publish, err := store.GetCatalogPublishState(ctx, "both")
			if err != nil || publish != wantPublish {
				t.Fatalf("publish = %+v, %v, want %+v", publish, err, wantPublish)
			}
			if _, err := store.GetCatalogSyncState(ctx, "snapshot-only"); err != nil {
				t.Fatalf("zero-valued snapshot lost: %v", err)
			}
			if _, err := store.GetCatalogPublishState(ctx, "snapshot-only"); !errors.Is(err, ErrNotFound) {
				t.Fatalf("expected no publish state: %v", err)
			}
			if _, err := store.GetCatalogSyncState(ctx, "pending-only"); !errors.Is(err, ErrNotFound) {
				t.Fatalf("expected no snapshot: %v", err)
			}
			pending, err := store.GetCatalogPublishState(ctx, "pending-only")
			if err != nil || pending.Status != "pending" {
				t.Fatalf("publish-only request = %+v, %v", pending, err)
			}
			if step == "reopen" {
				must(t, store.ClearCatalogProjection(ctx))
				if _, err := store.GetCatalogSyncState(ctx, "both"); !errors.Is(err, ErrNotFound) {
					t.Fatalf("cleared snapshot still present: %v", err)
				}
				publish, err := store.GetCatalogPublishState(ctx, "both")
				if err != nil || publish != wantPublish {
					t.Fatalf("projection clear altered publish = %+v, %v", publish, err)
				}
			}
		})
	}
}
