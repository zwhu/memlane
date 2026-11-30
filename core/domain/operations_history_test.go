package domain

import (
	"path/filepath"
	"testing"
)

func TestUpgradeArchivesRetiredHistoryByOriginalIdentity(t *testing.T) {
	path := filepath.Join(t.TempDir(), "v11-history.sqlite3")
	legacy, err := OpenPrivateSQLite(path)
	must(t, err)
	_, err = legacy.Exec(schemaMetaDDL + retiredHistorySourceDDL + `
		INSERT INTO schema_meta VALUES(1,11,'created','old');
		INSERT INTO registry_connection_operations VALUES('same','{ "which": "operation" }',1.125);
		INSERT INTO registry_connection_receipts VALUES('same','{ "which": "receipt" }',2.125);
		INSERT INTO session_project_hits VALUES('d','s','target',3,4,5,'counted');
		INSERT INTO session_drift_seen VALUES('d','s','message','recorded');
		INSERT INTO session_drift_disposition VALUES('d','s','dismissed','target','marked');
		INSERT INTO tool_graph_watermarks VALUES('u','s',6,7,8,9,'watermark');
	`)
	must(t, err)
	prepareCaptureV11Fixture(t, legacy)
	must(t, legacy.Close())

	for _, step := range []string{"upgrade", "reopen"} {
		t.Run(step, func(t *testing.T) {
			store, err := OpenStore(path)
			must(t, err)
			defer store.Close()
			for _, source := range retiredHistorySources {
				var oldTables, archived int
				must(t, store.DB().QueryRow("SELECT count(*) FROM sqlite_schema WHERE type='table' AND name=?", source).Scan(&oldTables))
				must(t, store.DB().QueryRow(retiredHistoryCountSQL(source)).Scan(&archived))
				if oldTables != 0 || archived != 1 {
					t.Errorf("%s has %d old tables and %d archived rows", source, oldTables, archived)
				}
			}
			var operationPayload, receiptPayload, disposition string
			var operationAt, receiptAt float64
			must(t, store.DB().QueryRow(`SELECT op_details_json->>'$.payload_json',legacy_updated_at FROM operations
				WHERE kind='legacy_history' AND namespace='registry_connection_operations' AND operation_id=json_array('same')`).
				Scan(&operationPayload, &operationAt))
			must(t, store.DB().QueryRow(`SELECT op_details_json->>'$.payload_json',legacy_updated_at FROM operations
				WHERE kind='legacy_history' AND namespace='registry_connection_receipts' AND operation_id=json_array('same')`).
				Scan(&receiptPayload, &receiptAt))
			must(t, store.DB().QueryRow(`SELECT op_status FROM operations
				WHERE kind='legacy_history' AND namespace='session_drift_disposition' AND operation_id=json_array('d','s')`).
				Scan(&disposition))
			if operationPayload != `{ "which": "operation" }` || receiptPayload != `{ "which": "receipt" }` ||
				operationAt != 1.125 || receiptAt != 2.125 || disposition != "dismissed" {
				t.Fatalf("history payloads or states changed: %q (%g), %q (%g), %q",
					operationPayload, operationAt, receiptPayload, receiptAt, disposition)
			}
		})
	}
}
