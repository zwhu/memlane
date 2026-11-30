package domain

import (
	"database/sql"
	"encoding/json"
	"errors"
	"path/filepath"
	"testing"
)

func openV21GlobalFixture(t *testing.T) (string, *sql.DB) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "presence-v21.sqlite3")
	db, err := OpenPrivateSQLite(path)
	must(t, err)
	must(t, execSQL(t.Context(), db, schemaMetaDDL+catalogDocumentsDDL+catalogDocumentIndexes+catalogDocumentViews+registryRowsDDL+registryViews+registryConversationDDL+
		registryConversationIndexes+captureConversationViews+operationsWorkDDL+recallViewsDDL+operationsWorkViews+`
		INSERT INTO schema_meta VALUES(1,21,'original-created','previous-update');
	`))
	return path, db
}

func TestGlobalRegistryPreservesIndependentPresenceAndRevisions(t *testing.T) {
	for _, legacy := range []string{"none", "defaults", "generation_state", "both"} {
		t.Run(legacy, func(t *testing.T) {
			ctx := t.Context()
			path, db := openV21GlobalFixture(t)
			hadDefaults := legacy == "defaults" || legacy == "both"
			hadGeneration := legacy == "generation_state" || legacy == "both"
			if hadDefaults {
				must(t, execSQL(ctx, db, `INSERT INTO registry(record_kind,access,capture,auto_process,revision,service_namespace)
					VALUES('defaults','maintain',0,1,7,'namespace')`))
			}
			if hadGeneration {
				must(t, execSQL(ctx, db, `INSERT INTO registry(record_kind,revision,active_profile_id,active_revision,next_profile_id,next_revision,
					connected_agent_selections_json,updated_at)
					VALUES('generation_state',12,'dangling-active',3,'dangling-next',7,'{"host":"choice"}','generation-time')`))
			}
			must(t, db.Close())
			for i := 0; i < 2; i++ {
				store, err := OpenStore(path)
				must(t, err)
				defaults, err := store.GetRegistryDefaults(ctx)
				if hadDefaults {
					must(t, err)
					if defaults.Revision != 7 || defaults.Capture || defaults.ServiceNamespace != "namespace" {
						t.Fatalf("defaults changed: %+v", defaults)
					}
				} else if !errors.Is(err, ErrNotFound) {
					t.Fatalf("absent defaults unexpectedly read: %v", err)
				}
				state, err := store.GetGenerationState(ctx)
				if hadGeneration {
					must(t, err)
					if state.Revision != 12 || state.ActiveProfileID != "dangling-active" || state.ActiveRevision != 3 ||
						state.NextProfileID != "dangling-next" || state.NextRevision != 7 ||
						state.ConnectedAgentSelectionsJSON != `{"host":"choice"}` || state.UpdatedAt != "generation-time" {
						t.Fatalf("generation settings changed: %+v", state)
					}
				} else if !errors.Is(err, ErrNotFound) {
					t.Fatalf("absent model state unexpectedly read: %v", err)
				}
				var count int
				var created, updated, activeMeta string
				must(t, store.DB().QueryRow(`SELECT COUNT(*),schema_created_at,schema_updated_at,
					(SELECT updated_at FROM schema_meta WHERE singleton=1) FROM registry WHERE record_kind='global'`).
					Scan(&count, &created, &updated, &activeMeta))
				if count != 1 || created != "original-created" || updated == "" || updated != activeMeta {
					t.Fatalf("global config or schema timestamps: count=%d created=%q updated=%q current=%q", count, created, updated, activeMeta)
				}
				must(t, store.Close())
			}

			store, err := OpenStore(path)
			must(t, err)
			defer store.Close()
			must(t, store.UpsertRegistryDefaults(ctx, RegistryDefaults{Access: AccessRead, Revision: 30}))
			if state, err := store.GetGenerationConfiguration(ctx); hadGeneration && (err != nil || state.Revision != 12) {
				t.Fatalf("defaults revision overwrote model revision: %+v %v", state, err)
			}
			if !hadGeneration {
				err := store.WithTx(ctx, func(tx *sql.Tx) error {
					return RecordGenerationOperation(ctx, tx, "uninitialized", map[string]any{"ok": true})
				})
				if !errors.Is(err, ErrConflict) {
					t.Fatalf("uninitialized generation state accepted a receipt: %v", err)
				}
			}
		})
	}
}

func TestGlobalModelReceiptsKeepOldPayloadAndSameIDNamespaces(t *testing.T) {
	ctx := t.Context()
	path, db := openV21GlobalFixture(t)
	const raw = `{ "duplicate":42, "duplicate": { "recorded": true, "result":{"signature":"preserved"} }, "sentinel":null, "shared":{"recorded":true,"result":{"id":"saved"}} }`
	must(t, execSQL(ctx, db, `
		INSERT INTO registry(record_kind,revision,operations_json) VALUES('generation_state',9,?);
		INSERT INTO operations(kind,operation_id,op_status,digest) VALUES('validation','shared','passed','old-digest');
		INSERT INTO operations(kind,operation_id,op_status) VALUES('handoff','shared','applied');
	`, raw))
	must(t, db.Close())
	store, err := OpenStore(path)
	must(t, err)
	defer store.Close()
	state, err := store.GetGenerationState(ctx)
	must(t, err)
	if state.OperationsJSON != raw {
		t.Fatal("unchanged legacy compatibility payload lost original bytes")
	}
	receipt, err := store.GetGenerationOperation(ctx, "duplicate")
	must(t, err)
	var value map[string]any
	must(t, json.Unmarshal(receipt, &value))
	if value["result"].(map[string]any)["signature"] != "preserved" {
		t.Fatal("first readable duplicate value was not retained")
	}
	validation, err := store.GetGenerationValidation(ctx, "shared")
	must(t, err)
	handoff, err := store.GetGenerationHandoff(ctx, "shared")
	must(t, err)
	receipt, err = store.GetGenerationOperation(ctx, "shared")
	must(t, err)
	if validation.Digest != "old-digest" || handoff.Status != "applied" || string(receipt) != `{"recorded":true,"result":{"id":"saved"}}` {
		t.Fatalf("same-ID records mixed: %+v %+v %s", validation, handoff, receipt)
	}
	if _, err := store.GetGenerationOperation(ctx, "sentinel"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("non-object receipt became readable as a receipt: %v", err)
	}
	record := func(key string) error {
		return store.WithTx(ctx, func(tx *sql.Tx) error {
			return RecordGenerationOperation(ctx, tx, key, map[string]any{"kept": 3, "deleted": nil})
		})
	}
	for _, key := range []string{"duplicate", "sentinel", "shared"} {
		if err := record(key); !errors.Is(err, ErrConflict) {
			t.Errorf("known key %q was accepted again: %v", key, err)
		}
	}
	must(t, record("new"))
	if err := record("new"); !errors.Is(err, ErrConflict) {
		t.Fatalf("new receipt could duplicate itself: %v", err)
	}
	receipt, err = store.GetGenerationOperation(ctx, "new")
	must(t, err)
	if string(receipt) != `{"recorded":true,"result":{"kept":3}}` {
		t.Fatalf("receipt no longer uses the original merge semantics: %s", receipt)
	}
	state, err = store.GetGenerationState(ctx)
	must(t, err)
	var mapReceipts map[string]json.RawMessage
	must(t, json.Unmarshal([]byte(state.OperationsJSON), &mapReceipts))
	if len(mapReceipts) != 4 || string(mapReceipts["new"]) != string(receipt) {
		t.Fatalf("compatibility view did not include new indexed receipt: %s", state.OperationsJSON)
	}
	var durableRaw string
	must(t, store.DB().QueryRow(`SELECT payload_json FROM operations WHERE kind='model_receipt' AND namespace='generation_source'`).Scan(&durableRaw))
	if durableRaw != raw {
		t.Fatal("new receipts rewrote the original source bytes")
	}
}

func TestGlobalModelReceiptMalformedSourcesRemainRecoverable(t *testing.T) {
	for _, raw := range []string{`{broken`, `[{"old":"value"}]`, `"old literal"`} {
		t.Run(raw, func(t *testing.T) {
			ctx := t.Context()
			path, db := openV21GlobalFixture(t)
			must(t, execSQL(ctx, db, `INSERT INTO registry(record_kind,operations_json) VALUES('generation_state',?)`, raw))
			must(t, db.Close())
			store, err := OpenStore(path)
			must(t, err)
			defer store.Close()
			state, err := store.GetGenerationState(ctx)
			must(t, err)
			if state.OperationsJSON != raw {
				t.Fatal("legacy malformed source changed")
			}
			var count int
			must(t, store.DB().QueryRow(`SELECT COUNT(*) FROM operations WHERE kind='model_receipt' AND namespace='generation'`).Scan(&count))
			if count != 0 {
				t.Fatalf("non-object source generated %d ordinary receipts", count)
			}
			recordErr := store.WithTx(ctx, func(tx *sql.Tx) error {
				return RecordGenerationOperation(ctx, tx, "new", nil)
			})
			got, readErr := store.GetGenerationOperation(ctx, "new")
			if json.Valid([]byte(raw)) {
				must(t, recordErr)
				must(t, readErr)
				if string(got) != `{"recorded":true}` {
					t.Fatalf("valid new receipt was hidden by legacy data: %s", got)
				}
			} else {
				if recordErr == nil || readErr == nil || errors.Is(readErr, ErrNotFound) {
					t.Fatalf("invalid JSON diverged between indexed receipt and compatibility state: read=%v write=%v", readErr, recordErr)
				}
				must(t, store.DB().QueryRow(`SELECT COUNT(*) FROM operations WHERE kind='model_receipt' AND namespace='generation'`).Scan(&count))
				if count != 0 {
					t.Fatalf("malformed receipt write changed %d persisted rows", count)
				}
			}
			var source string
			must(t, store.DB().QueryRow(`SELECT payload_json FROM operations WHERE kind='model_receipt' AND namespace='generation_source'`).Scan(&source))
			if source != raw {
				t.Fatal("latest write changed archived legacy bytes")
			}
		})
	}
}

func TestGlobalCanonicalReceiptMapDoesNotDuplicateSource(t *testing.T) {
	ctx := t.Context()
	path, db := openV21GlobalFixture(t)
	const raw = `{"z":{"recorded":true,"result":{"value":1}},"a":{"recorded":true},"m":true}`
	must(t, execSQL(ctx, db, `INSERT INTO registry(record_kind,operations_json) VALUES('generation_state',?)`, raw))
	must(t, db.Close())
	store, err := OpenStore(path)
	must(t, err)
	defer store.Close()
	state, err := store.GetGenerationState(ctx)
	must(t, err)
	if state.OperationsJSON != raw {
		t.Fatalf("canonical source was reordered: %s", state.OperationsJSON)
	}
	var sources, receipts int
	must(t, store.DB().QueryRow(`SELECT COUNT(*) FILTER(WHERE namespace='generation_source'),COUNT(*) FILTER(WHERE namespace='generation')
		FROM operations WHERE kind='model_receipt'`).Scan(&sources, &receipts))
	if sources != 0 || receipts != 3 {
		t.Fatalf("canonical source duplicated: archive=%d receipt=%d", sources, receipts)
	}
}

func TestGlobalReceiptMigrationPreservesReadableSQLiteJSON5(t *testing.T) {
	ctx := t.Context()
	path, db := openV21GlobalFixture(t)
	const raw = `{same: {recorded: true, result: "preserved"}}`
	must(t, execSQL(ctx, db, `INSERT INTO registry(record_kind,operations_json) VALUES('generation_state',?)`, raw))
	must(t, db.Close())
	store, err := OpenStore(path)
	must(t, err)
	defer store.Close()
	state, err := store.GetGenerationState(ctx)
	must(t, err)
	receipt, err := store.GetGenerationOperation(ctx, "same")
	must(t, err)
	if state.OperationsJSON != raw || string(receipt) != `{"recorded":true,"result":"preserved"}` {
		t.Fatalf("SQLite-readable legacy source changed: %s / %s", state.OperationsJSON, receipt)
	}
	err = store.WithTx(ctx, func(tx *sql.Tx) error {
		return RecordGenerationOperation(ctx, tx, "same", "changed")
	})
	if !errors.Is(err, ErrConflict) {
		t.Fatalf("a new receipt replaced legacy JSON5 operation: %v", err)
	}
}
