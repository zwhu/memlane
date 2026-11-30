package domain

import (
	"errors"
	"path/filepath"
	"testing"
)

func TestMigrateOperationsWorkPreservesNamespacesAndHistoricalKeys(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "operations-v19.sqlite3")
	legacy, err := OpenPrivateSQLite(path)
	must(t, err)
	must(t, execSQL(ctx, legacy, storeBaseDDL+catalogDocumentsDDL+catalogDocumentIndexes+catalogDocumentViews+
		conversationUnifiedDDL+conversationUnifiedIndexes+captureConversationViews+operationsRecallDDL+recallViewsDDL+operationsWorkSourcesDDL+`
		INSERT INTO schema_meta VALUES(1,19,'created','updated');
		INSERT INTO generation_validations(operation_id,digest,status,updated_at) VALUES
			('shared','digest','passed','validation-time'),(NULL,'null-1','first',''),(NULL,'null-2','second',''),('','blank','blank','');
		INSERT INTO generation_handoffs(operation_id,digest,status,started_at,ended_at,runtime_payload_json) VALUES
			('shared','digest','applying',12.25,0,'{"previous":"model"}'),
			(NULL,'null-1','first',0,0,'{}'),(NULL,'null-2','second',0,0,'{}'),('','blank','blank',0,0,'{}');
		INSERT INTO user_profiles(instance_id,kind,operation_id,status,document_data_id,started_at,updated_at) VALUES
			('source','codex','current-only','ready','current-artifact',32.5,34.75),
			(NULL,'','profile-1','first','',0,0),(NULL,'','profile-2','second','',0,0),('','','profile-blank','blank','',0,0);
		INSERT INTO user_profile_attempts(operation_id,instance_id,kind,status,document_data_id,exit_code) VALUES
			('shared','source','codex','failed','attempt-artifact',NULL),
			(NULL,'source','','first','',NULL),(NULL,'source','','second','',0),('','source','','blank','',NULL);
		INSERT INTO tool_graph_jobs(scope,operation_id,dataset_id,status,started_at,payload_json) VALUES
			('control','shared','dataset','running','control-start','{"current_batch":{"batch":"one"}}'),
			('service','shared','dataset','stopped','service-start','{}'),
			('service','','dataset','legacy-blank','service-start','{}');
		INSERT INTO operations(kind,agent_id,event_id,channel,event_at,request_hash,query_hit_count)
			VALUES('recall','agent','event','automatic','recall-time','hash',3);
		INSERT INTO operations(kind,agent_id,event_id,dataset_id,document_id)
			VALUES('hit','agent','event','dataset','doc');
	`))
	must(t, legacy.Close())

	store, err := OpenStore(path)
	must(t, err)
	t.Cleanup(func() { must(t, store.Close()) })
	for _, row := range []struct{ table, key string }{
		{"generation_validations", "operation_id"}, {"generation_handoffs", "operation_id"},
		{"user_profiles", "instance_id"}, {"user_profile_attempts", "operation_id"},
	} {
		var nulls, blanks int
		must(t, store.DB().QueryRow("SELECT SUM("+row.key+" IS NULL), SUM(CASE WHEN "+row.key+"='' THEN 1 ELSE 0 END) FROM "+row.table).Scan(&nulls, &blanks))
		if nulls != 2 || blanks != 1 {
			t.Fatalf("%s has %d NULL and %d blank legacy keys", row.table, nulls, blanks)
		}
	}
	profiles, err := store.ListUserProfiles(ctx)
	must(t, err)
	attempts, err := store.ListUserProfileAttempts(ctx, "source")
	must(t, err)
	validations, err := store.ListGenerationValidations(ctx)
	must(t, err)
	handoffs, err := store.ListGenerationHandoffs(ctx)
	must(t, err)
	if len(profiles) != 2 || len(attempts) != 2 || len(validations) != 2 || len(handoffs) != 2 ||
		profiles[0].InstanceID != "" || attempts[0].OperationID != "" {
		t.Fatalf("lists should keep valid and blank-but-readable identities: profiles=%+v attempts=%+v validations=%+v handoffs=%+v",
			profiles, attempts, validations, handoffs)
	}
	current, err := store.GetUserProfile(ctx, "source")
	must(t, err)
	if current.OperationID != "current-only" || current.Document.DataID != "current-artifact" || current.UpdatedAt != 34.75 {
		t.Fatalf("current profile was derived from attempt instead of current state: %+v", current)
	}
	attempt, err := store.GetUserProfileAttempt(ctx, "shared")
	must(t, err)
	if attempt.Document.DataID != "attempt-artifact" || attempt.ExitCode != nil {
		t.Fatalf("historical profile attempt: %+v", attempt)
	}
	job, err := store.GetToolGraphJob(ctx, "control", "shared")
	must(t, err)
	pending, err := store.ToolGraphCleanupPending(ctx, "dataset")
	must(t, err)
	if job.StartedAt != "control-start" || !pending {
		t.Fatalf("unfinished graph batch wasn't retained: pending=%v %+v", pending, job)
	}
	job.Status, job.EndedAt = "stopped", "control-ended"
	must(t, store.UpsertToolGraphJob(ctx, job))
	pending, err = store.ToolGraphCleanupPending(ctx, "dataset")
	must(t, err)
	if pending {
		t.Fatal("completed control job still blocks capture")
	}
	service, err := store.GetToolGraphJob(ctx, "service", "shared")
	must(t, err)
	if service.StartedAt != "service-start" || service.EndedAt != "" {
		t.Fatalf("control update changed the service operation: %+v", service)
	}
	must(t, store.DeleteToolGraphJob(ctx, "control", "shared"))
	must(t, store.DeleteUserProfileAttempt(ctx, "shared"))
	if _, err := store.GetUserProfileAttempt(ctx, "shared"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("deleted attempt returned %v", err)
	}
	validation, err := store.GetGenerationValidation(ctx, "shared")
	must(t, err)
	handoff, err := store.GetGenerationHandoff(ctx, "shared")
	must(t, err)
	if validation.Status != "passed" || handoff.Status != "applying" || handoff.StartedAt != 12.25 ||
		handoff.RuntimePayloadJSON != `{"previous":"model"}` {
		t.Fatalf("deleting other scopes changed model records: %+v %+v", validation, handoff)
	}
	var rawCount, storedHits int
	must(t, store.DB().QueryRow(`SELECT query_hit_count,(SELECT COUNT(*) FROM recall_hits) FROM operations WHERE kind='recall'`).Scan(&rawCount, &storedHits))
	if rawCount != 3 || storedHits != 1 {
		t.Fatalf("v19 query count or linked hit changed: %d %d", rawCount, storedHits)
	}
}
