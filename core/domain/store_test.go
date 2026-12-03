package domain

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"
)

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func wantError(t *testing.T, err, want error) {
	t.Helper()
	if !errors.Is(err, want) {
		t.Fatalf("error = %v, want %v", err, want)
	}
}

func assertAbsent(t *testing.T, path string) {
	t.Helper()
	_, err := os.Lstat(path)
	wantError(t, err, os.ErrNotExist)
}

func newTestStore(t *testing.T) *Store {
	t.Helper()
	store, err := OpenStore(filepath.Join(t.TempDir(), "store.sqlite3"))
	must(t, err)
	t.Cleanup(func() { must(t, store.Close()) })
	return store
}

func openReadOnlyTestDB(t *testing.T, path string) *sql.DB {
	t.Helper()
	db, err := openMigrationSQLite(path, "ro")
	must(t, err)
	t.Cleanup(func() { must(t, db.Close()) })
	return db
}

func assertMigratedTemperature(t *testing.T, db *sql.DB, id string, revision int, want *float64) {
	t.Helper()
	var got *float64
	must(t, db.QueryRow("SELECT temperature FROM generation_profiles WHERE profile_id=? AND revision=?", id, revision).Scan(&got))
	if (got == nil) != (want == nil) || (got != nil && *got != *want) {
		t.Fatalf("%s revision %d temperature %v, want %v", id, revision, got, want)
	}
}

func TestStoreSchema(t *testing.T) {
	path := filepath.Join(t.TempDir(), "store.sqlite3")
	store, err := OpenStore(path)
	must(t, err)
	checkFileMode(t, path, 0o600)
	version, err := store.SchemaVersion()
	must(t, err)
	if version != SchemaVersion {
		t.Fatalf("schema version = %d, want %d", version, SchemaVersion)
	}
	ctx := context.Background()
	defaults, err := store.GetRegistryDefaults(ctx)
	must(t, err)
	if defaults.ToolGraphJSON != `{"enabled":true}` {
		t.Fatalf("new store tool participation = %s", defaults.ToolGraphJSON)
	}
	defaults.ToolGraphJSON = `{"enabled":false}`
	must(t, store.UpsertRegistryDefaults(ctx, defaults))
	must(t, store.UpsertProject(ctx, Project{ID: "project", Name: "project"}))
	must(t, store.Close())
	store, err = OpenStore(path)
	must(t, err)
	_, err = store.GetProject(ctx, "project")
	must(t, err)
	defaults, err = store.GetRegistryDefaults(ctx)
	must(t, err)
	if defaults.ToolGraphJSON != `{"enabled":false}` {
		t.Fatalf("reopening changed the saved tool policy: %s", defaults.ToolGraphJSON)
	}
	futureVersion := SchemaVersion + 1
	must(t, store.WithTx(ctx, func(tx *sql.Tx) error {
		return publishStoreVersion(ctx, tx, futureVersion, "future")
	}))
	must(t, store.Close())
	_, err = OpenStore(path)
	wantError(t, err, ErrConflict)
	var future int
	must(t, openReadOnlyTestDB(t, path).QueryRow("SELECT schema_version FROM schema_meta").Scan(&future))
	if future != futureVersion {
		t.Fatalf("future database changed to version %d, want %d", future, futureVersion)
	}
}

func TestStoreSchemaV8RemovesPersonalReadingHistory(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "v7.sqlite3")
	db, err := OpenPrivateSQLite(path)
	must(t, err)
	store := &Store{path: path, db: db}
	must(t, execSQL(ctx, db, schemaDDL))
	want := CatalogDoc{
		DatasetID: "ds", DocID: "memory", Kind: "knowledge", IsKnowledge: true, DocLabel: "Keep this memory",
		CreatedAtNS: "2026-11-29T10:00:00.000000000Z", EffectiveDate: "2026-11-29", SortTSDescKey: -42, RecallCount: 3,
	}
	must(t, execSQL(ctx, db, `INSERT INTO catalog_docs(dataset_id,doc_id,kind,is_knowledge,doc_label,created_at_ns,effective_date,sort_ts_desc_key,recall_count)
		VALUES(?,?,?,?,?,?,?,?,?)`, want.DatasetID, want.DocID, want.Kind, want.IsKnowledge, want.DocLabel, want.CreatedAtNS,
		want.EffectiveDate, want.SortTSDescKey, want.RecallCount))
	must(t, execSQL(ctx, store.DB(), `
		ALTER TABLE catalog_docs ADD COLUMN created_at_invalid INTEGER NOT NULL DEFAULT 0 CHECK(created_at_invalid IN (0,1));
		ALTER TABLE catalog_docs ADD COLUMN doc_seq INTEGER NOT NULL DEFAULT 0;
		CREATE INDEX idx_catalog_docs_unread ON catalog_docs(dataset_id,is_knowledge,created_at_invalid,created_at_ns,doc_id);
		CREATE TABLE ui_read_scopes(scope_hash TEXT PRIMARY KEY);
		CREATE TABLE ui_read_items(scope_hash TEXT REFERENCES ui_read_scopes(scope_hash),doc_id TEXT);
		INSERT INTO ui_read_scopes VALUES('scope');
		INSERT INTO ui_read_items VALUES('scope','memory');
		INSERT INTO schema_meta VALUES(1,7,'created','updated');
	`))
	must(t, store.Close())

	for range 2 {
		reopened, err := OpenStore(path)
		must(t, err)
		func() {
			defer func() { must(t, reopened.Close()) }()
			version, err := reopened.SchemaVersion()
			must(t, err)
			if version != SchemaVersion {
				t.Fatalf("migrated version = %d, want %d", version, SchemaVersion)
			}
			var legacyObjects int
			must(t, reopened.DB().QueryRowContext(ctx, `SELECT
				(SELECT COUNT(*) FROM sqlite_schema WHERE name IN ('ui_read_scopes','ui_read_items','idx_catalog_docs_unread')) +
				(SELECT COUNT(*) FROM pragma_table_info('catalog_docs') WHERE name IN ('created_at_invalid','doc_seq'))`).Scan(&legacyObjects))
			if legacyObjects != 0 {
				t.Fatalf("v8 migration retained %d retired schema objects", legacyObjects)
			}
			docs, err := reopened.ListCatalogDocs(ctx, want.DatasetID, "knowledge", 10)
			must(t, err)
			if len(docs) != 1 || docs[0] != want {
				t.Fatalf("v8 migration changed catalog data: %+v, want %+v", docs, want)
			}
		}()
	}
}

// Migration fixtures starting at v11 need the original capture table with its
// archive and auxiliary columns, before reminder fields and the conversation merge.
func prepareCaptureV11Fixture(t *testing.T, db *sql.DB) {
	t.Helper()
	ctx := t.Context()
	store := Store{db: db}
	must(t, store.WithTx(ctx, func(tx *sql.Tx) error {
		if err := execSQL(ctx, tx, registryDDL+captureMessagesDDL+conversationSessionsDDL); err != nil {
			return err
		}
		if err := migrateCaptureArchive(ctx, tx); err != nil {
			return err
		}
		return migrateAuxiliaryArchiveSchema(ctx, tx)
	}))
}

func TestConcurrentStoreReadWrites(t *testing.T) {
	s := newTestStore(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	const workers, writes = 8, 25
	start := make(chan struct{})
	var group sync.WaitGroup
	for worker := range workers {
		group.Go(func() {
			<-start
			for n := range writes {
				key := fmt.Sprintf("%d-%d", worker, n)
				if err := s.UpsertSessionBinding(ctx, key, "project", float64(n)); err != nil {
					t.Error(err)
					return
				}
				event := RecallEventInput{AgentID: "agent", EventID: key, Channel: "automatic", Hits: []RecallHit{{"dataset", "doc"}}}
				if recorded, err := s.RecordRecallEvent(ctx, event); err != nil || !recorded {
					t.Errorf("recall event %s = %v, %v", key, recorded, err)
					return
				}
				if binding, err := s.GetSessionBinding(ctx, key); err != nil || binding.UpdatedAt != float64(n) {
					t.Errorf("binding %s = %+v, %v", key, binding, err)
					return
				}
				if count, err := s.GetRecallDocCount(ctx, "dataset", "doc"); err != nil || count.TotalHits < 1 {
					t.Errorf("recall count = %+v, %v", count, err)
					return
				}
			}
		})
	}
	close(start)
	group.Wait()
	bindings, err := s.ListProjectSessions(ctx, "project")
	must(t, err)
	count, err := s.GetRecallDocCount(ctx, "dataset", "doc")
	must(t, err)
	if len(bindings) != workers*writes || count.TotalHits != workers*writes {
		t.Fatalf("bindings=%d hits=%d, want %d each", len(bindings), count.TotalHits, workers*writes)
	}
}

func TestClearCatalogProjection(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	_, err := s.DB().Exec(`
		INSERT INTO registry(record_kind,id,name) VALUES('project','p','p');
		INSERT INTO registry(record_kind,project_id,alias_path) VALUES('alias','p','/p');
		INSERT INTO registry(record_kind,id,name) VALUES('agent','a','a');
		INSERT INTO registry(record_kind,target_kind,target_id,agent_id) VALUES('acl','project','p','a');
		INSERT INTO registry(record_kind,id,name,kind) VALUES('common','c','common','common');
		INSERT INTO conversation(record_kind,session_key,project_id,binding_updated_at) VALUES('binding','s','p',1);
		INSERT INTO catalog(record_kind,dataset_id,provenance_type,provenance_key,first_source_date,source_date_status)
		 VALUES('key_evidence','d','lesson','key','2026-01-01','session_date');
		INSERT INTO catalog(record_kind,has_provenance,has_recall,dataset_id,doc_id,provenance_type,provenance_key,first_source_date,source_date_status,sync_seq)
		 VALUES('document',1,1,'d','doc','lesson','key','2026-01-01','session_date',1);
		INSERT INTO operations(kind,agent_id,event_id,channel,event_at,request_hash) VALUES('recall','a','e','explicit','','hash');
		INSERT INTO operations(kind,agent_id,event_id,dataset_id,document_id) VALUES('hit','a','e','d','doc');
		INSERT INTO operations(kind,channel) VALUES('recall_stats','explicit');
		INSERT INTO conversation(id,project_id,dataset_id,agent_id,session_id,message_id,kind,status,
			capture_key,user_id,payload_sha256,receipt_status,created_at,updated_at)
			VALUES('in','p','d','a','s','m','qa','pending','key','u','sha','pending','','');
		INSERT INTO conversation(record_kind,dataset_id,session_id,removed_at) VALUES('removed_owner','d-removed','s-removed','');
		INSERT INTO registry(record_kind,profile_id,revision,digest,mode,model,created_at) VALUES('model','gp',1,'digest','provider','model','');
		INSERT INTO operations(kind,operation_id,digest,op_status,updated_at) VALUES('validation','v','digest','passed','');
		INSERT INTO operations(kind,operation_id,op_status) VALUES('handoff','h','');
		INSERT INTO operations(kind,instance_id,operation_id,op_status,dataset_id) VALUES('profile_current','source','','','');
		INSERT INTO operations(kind,operation_id,instance_id,op_status,dataset_id) VALUES('profile_attempt','attempt','','','');
		INSERT INTO operations(kind,namespace,operation_id,op_status,dataset_id) VALUES('tool_graph','control','op','','');
		INSERT INTO operations(kind,namespace,operation_id,op_details_json)
			VALUES('legacy_history','registry_connection_operations','["op"]','{}');`)
	must(t, err)
	must(t, s.UpsertSessionRelation(ctx, SessionRelation{DatasetID: "d", SessionID: "child", ParentSessionID: "parent", SubagentRole: "worker"}))
	_, err = s.RecordCaptureFilterEvent(ctx, CaptureFilterEvent{ProjectID: "p", Rule: "*.key"})
	must(t, err)
	must(t, s.UpsertCatalogDoc(ctx, CatalogDoc{DatasetID: "d", DocID: "doc", Kind: "knowledge", IsKnowledge: true}))
	must(t, s.UpsertCatalogSession(ctx, CatalogSession{DatasetID: "d", SessionID: "s"}))
	must(t, s.UpsertCatalogSyncState(ctx, CatalogSyncState{DatasetID: "d"}))
	must(t, s.ClearCatalogProjection(ctx))
	must(t, s.ClearCatalogProjection(ctx))
	rows, err := s.DB().Query("SELECT name FROM sqlite_schema WHERE type='table' AND name NOT LIKE 'sqlite_%'")
	must(t, err)
	var tables []string
	for rows.Next() {
		var name string
		must(t, rows.Scan(&name))
		tables = append(tables, name)
	}
	must(t, rows.Err())
	must(t, rows.Close())
	for _, name := range tables {
		want := 1
		if name == "catalog" {
			want = 2 // Key evidence and the document's independent source and recall records.
		}
		if name == "conversation" {
			want = 5 // Binding, relation, removed owner, filter, and capture message survive projection clearing.
		}
		if name == "registry" {
			want = 7 // Project, alias, agent, ACL, common, model, and global.
		}
		if name == "operations" {
			want = 9 // Retired history, recall records, and five model, profile, and tool graph records.
		}
		var got int
		must(t, s.DB().QueryRow("SELECT COUNT(*) FROM "+name).Scan(&got))
		if got != want {
			t.Errorf("%s count = %d, want %d", name, got, want)
		}
	}
}

func TestRecallMaterialization(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	a, b := RecallHit{"dataset", "a"}, RecallHit{"dataset", "b"}
	in := RecallEventInput{AgentID: "agent", EventID: "one", Channel: "automatic", ReceivedAt: "2026-01-01", Hits: []RecallHit{b, a, a}}
	added, err := s.RecordRecallEvent(ctx, in)
	must(t, err)
	if !added {
		t.Fatal("first event was not recorded")
	}
	in.Hits = []RecallHit{a, b}
	added, err = s.RecordRecallEvent(ctx, in)
	must(t, err)
	if added {
		t.Fatal("reordered duplicate was recorded")
	}
	in.Hits = []RecallHit{a}
	_, err = s.RecordRecallEvent(ctx, in)
	wantError(t, err, ErrConflict)
	in.EventID, in.Channel, in.ReceivedAt = "two", "explicit", "2026-02-01"
	_, err = s.RecordRecallEvent(ctx, in)
	must(t, err)
	count, err := s.GetRecallDocCount(ctx, a.DatasetID, a.DocumentID)
	must(t, err)
	if count.TotalHits != 2 || count.AutoHits != 1 || count.ExplicitHits != 1 || count.LastRecalledAt != in.ReceivedAt || count.Rev != 2 {
		t.Fatalf("recall counts: %+v", count)
	}
	must(t, s.RecordRecallQueryStat(ctx, "explicit", 0, "first"))
	must(t, s.RecordRecallQueryStat(ctx, "explicit", 2, "last"))
	stats, err := s.GetRecallQueryStats(ctx)
	must(t, err)
	if len(stats) != 1 || stats[0] != (RecallQueryStat{"explicit", 2, 1, 1, 2, "last"}) {
		t.Fatalf("recall query stats: %+v", stats)
	}
}

func TestUserProfilesAndToolGraph(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	profile := UserProfile{InstanceID: "codex", Kind: "codex", Document: DocumentRef{"profile-dataset", "codex-doc"},
		Previous: DocumentRef{"old-dataset", "old-doc"}}
	must(t, s.UpsertUserProfile(ctx, profile))
	other := profile
	other.InstanceID, other.Kind, other.Document.DataID = "pi", "pi", "pi-doc"
	must(t, s.UpsertUserProfile(ctx, other))
	attempt := UserProfileAttempt{OperationID: "attempt", InstanceID: "pi", Document: other.Document, Previous: other.Previous, ExitCode: new(int)}
	must(t, s.UpsertUserProfileAttempt(ctx, attempt))
	got, err := s.GetUserProfile(ctx, profile.InstanceID)
	must(t, err)
	if got.Document != profile.Document || got.Previous != profile.Previous {
		t.Fatalf("profile refs changed across sources: %+v", got)
	}
	profiles, err := s.ListUserProfiles(ctx)
	must(t, err)
	unrelated, err := s.ListUserProfileAttempts(ctx, profile.InstanceID)
	must(t, err)
	savedAttempt, err := s.GetUserProfileAttempt(ctx, attempt.OperationID)
	must(t, err)
	if len(profiles) != 2 || len(unrelated) != 0 || savedAttempt.Document != attempt.Document ||
		savedAttempt.Previous != attempt.Previous || savedAttempt.ExitCode == nil || *savedAttempt.ExitCode != 0 {
		t.Fatalf("profiles=%+v unrelated=%+v attempt=%+v", profiles, unrelated, savedAttempt)
	}
	must(t, s.DeleteUserProfileAttempt(ctx, "attempt"))
	must(t, s.DeleteUserProfile(ctx, "pi"))
	_, err = s.GetUserProfileAttempt(ctx, "attempt")
	wantError(t, err, ErrNotFound)
	_, err = s.GetUserProfile(ctx, "pi")
	wantError(t, err, ErrNotFound)
	_, err = s.GetUserProfile(ctx, "codex")
	must(t, err)

	for _, scope := range []string{"control", "service"} {
		must(t, s.UpsertToolGraphJob(ctx, ToolGraphJob{Scope: scope, OperationID: "op", Status: scope}))
	}
	must(t, s.UpsertToolGraphJob(ctx, ToolGraphJob{Scope: "control", OperationID: "op", Status: "updated"}))
	job, err := s.GetToolGraphJob(ctx, "control", "op")
	must(t, err)
	jobs, err := s.ListToolGraphJobs(ctx, "")
	must(t, err)
	if job.Status != "updated" || len(jobs) != 2 || jobs[1].Status != "service" {
		t.Fatalf("jobs=%+v updated=%+v", jobs, job)
	}
	must(t, s.DeleteToolGraphJob(ctx, "control", "op"))
	_, err = s.GetToolGraphJob(ctx, "control", "op")
	wantError(t, err, ErrNotFound)
	_, err = s.GetToolGraphJob(ctx, "service", "op")
	must(t, err)

}

func TestSessionRelationsCRUDMigrationAndProjectDelete(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "v3.sqlite3")
	db, err := OpenPrivateSQLite(path)
	must(t, err)
	v3Catalog := strings.ReplaceAll(catalogDDL, sessionRelationsDDL, "")
	v3Schema := strings.ReplaceAll(schemaDDL, catalogDDL, v3Catalog)
	must(t, execSQL(ctx, db, v3Schema+`
		INSERT INTO schema_meta VALUES(1,3,'created','updated');
		INSERT INTO projects(id,name,dataset_id) VALUES('p1','Project 1','ds-1');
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
		must(t, store.Close())
	}

	s, err := OpenStore(path)
	must(t, err)
	defer func() { must(t, s.Close()) }()

	wantError(t, s.UpsertSessionRelation(ctx, SessionRelation{DatasetID: "", SessionID: "c1", ParentSessionID: "p1"}), ErrInvalidArgument)
	wantError(t, s.UpsertSessionRelation(ctx, SessionRelation{DatasetID: "ds-1", SessionID: "", ParentSessionID: "p1"}), ErrInvalidArgument)
	wantError(t, s.UpsertSessionRelation(ctx, SessionRelation{DatasetID: "ds-1", SessionID: "same", ParentSessionID: "same"}), ErrInvalidArgument)

	must(t, s.UpsertSessionRelation(ctx, SessionRelation{
		DatasetID: "ds-1", SessionID: "child-1", ParentSessionID: "root-1", RootSessionID: "root-1", SubagentRole: "research",
	}))
	// Updating without subagent_role must preserve the existing non-empty subagent_role.
	must(t, s.UpsertSessionRelation(ctx, SessionRelation{
		DatasetID: "ds-1", SessionID: "child-1", ParentSessionID: "root-1", SubagentRole: "",
	}))
	must(t, s.UpsertSessionRelation(ctx, SessionRelation{
		DatasetID: "ds-2", SessionID: "child-2", ParentSessionID: "root-2", SubagentRole: "worker",
	}))

	ds1Rels, err := s.ListSessionRelations(ctx, "ds-1")
	must(t, err)
	if len(ds1Rels) != 1 || ds1Rels[0].SessionID != "child-1" || ds1Rels[0].ParentSessionID != "root-1" ||
		ds1Rels[0].RootSessionID != "root-1" || ds1Rels[0].SubagentRole != "research" || ds1Rels[0].UpdatedAt == "" {
		t.Fatalf("ds-1 relations = %+v", ds1Rels)
	}
	allRels, err := s.ListSessionRelations(ctx, "")
	must(t, err)
	if len(allRels) != 2 {
		t.Fatalf("all relations = %+v", allRels)
	}

	// Updating with a new non-empty subagent_role overwrites it.
	must(t, s.UpsertSessionRelation(ctx, SessionRelation{
		DatasetID: "ds-1", SessionID: "child-1", ParentSessionID: "root-1", SubagentRole: "reviewer",
	}))
	ds1Rels, err = s.ListSessionRelations(ctx, "ds-1")
	must(t, err)
	if len(ds1Rels) != 1 || ds1Rels[0].SubagentRole != "reviewer" {
		t.Fatalf("updated relation = %+v", ds1Rels)
	}

	// Deleting p1 removes ds-1 relations while preserving ds-2.
	must(t, s.DeleteProject(ctx, "p1"))
	ds1Rels, err = s.ListSessionRelations(ctx, "ds-1")
	must(t, err)
	ds2Rels, err := s.ListSessionRelations(ctx, "ds-2")
	must(t, err)
	if len(ds1Rels) != 0 || len(ds2Rels) != 1 {
		t.Fatalf("after delete: ds1=%+v ds2=%+v", ds1Rels, ds2Rels)
	}
}

func TestRegistryAgentGrantsAndCaptureScope(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	must(t, s.UpsertProject(ctx, Project{ID: "existing", Name: "existing", AutoCapture: true}))
	must(t, s.UpsertCommonConfig(ctx, CommonConfig{ID: "common", Name: "common"}))
	must(t, s.ConnectAgent(ctx, Agent{ID: "agent", Name: "agent", DefaultAccess: AccessMaintain}))
	must(t, s.UpsertProject(ctx, Project{ID: "new", Name: "new", AutoCapture: true}))
	for _, id := range []string{"existing", "new"} {
		acl, err := s.EvaluateProjectACL(ctx, id, "agent")
		must(t, err)
		if acl.Access != AccessNone || acl.CanCapture || acl.CanAutoProcess || len(acl.Permissions) != 0 {
			t.Fatalf("agent received a default project grant for %s: %+v", id, acl)
		}
	}
	common, err := s.EvaluateCommonACL(ctx, "agent")
	must(t, err)
	if common.Access != AccessNone || common.CanCapture || common.CanAutoProcess || len(common.Permissions) != 0 {
		t.Fatalf("agent received a default common grant: %+v", common)
	}
	must(t, s.UpsertAgent(ctx, Agent{ID: "known", Name: "known", DefaultAccess: AccessMaintain}))
	must(t, s.UpsertProject(ctx, Project{ID: "protected", Name: "profile", DatasetName: "ml-user-profiles", AutoCapture: true}))
	protected, err := s.EvaluateProjectACL(ctx, "protected", "known")
	must(t, err)
	if protected.Access != AccessNone || protected.Capture || protected.AutoProcess || protected.CaptureScope != "default" {
		t.Fatalf("protected project default: %+v", protected)
	}

	must(t, s.UpsertRegistryDefaults(ctx, RegistryDefaults{Access: AccessMaintain, Capture: false, AutoProcess: true}))
	falseValue, trueValue := false, true
	for _, tc := range []struct {
		access      AccessLevel
		capture     *bool
		scope       string
		canCapture  bool
		permissions []string
	}{
		{AccessNone, nil, "default", false, []string{}},
		{AccessRead, &trueValue, "ok", false, []string{"read"}},
		{AccessMaintain, &falseValue, "agent", false, []string{"read", "write"}},
		{AccessMaintain, &trueValue, "ok", true, []string{"read", "write"}},
	} {
		must(t, s.SetACLOverride(ctx, ACLOverride{TargetKind: "project", TargetID: "existing", AgentID: "agent", Access: &tc.access, Capture: tc.capture}))
		acl, err := s.EvaluateProjectACL(ctx, "existing", "agent")
		must(t, err)
		if acl.Access != tc.access || acl.CaptureScope != tc.scope || acl.CanCapture != tc.canCapture ||
			!reflect.DeepEqual(acl.Permissions, tc.permissions) {
			t.Errorf("%s: %+v", tc.access, acl)
		}
	}
	updated, err := s.SetProjectAutoCapture(ctx, "existing", false)
	must(t, err)
	acl, err := s.EvaluateProjectACL(ctx, "existing", "agent")
	must(t, err)
	if updated.AutoCapture || updated.AutoCaptureVersion != 2 || updated.AutoCaptureUpdatedAt == "" ||
		acl.CaptureScope != "project" || acl.CanCapture || acl.AutoCaptureVersion != 2 {
		t.Fatalf("project capture disabled: project=%+v acl=%+v", updated, acl)
	}
	enabled, err := s.SetProjectAutoCapture(ctx, "existing", true)
	must(t, err)
	if !enabled.AutoCapture || enabled.AutoCaptureVersion != 3 {
		t.Fatalf("project capture re-enabled: %+v", enabled)
	}
}

func TestCreateProjectWithACL(t *testing.T) {
	s := newTestStore(t)
	ctx := t.Context()
	must(t, s.UpsertRegistryDefaults(ctx, RegistryDefaults{Access: AccessMaintain, Capture: true, AutoProcess: true}))
	must(t, s.UpsertCommonConfig(ctx, CommonConfig{ID: "common", Name: "Common"}))
	for _, agent := range []Agent{
		{ID: "connected", Name: "Connected", DefaultAccess: AccessNone},
		{ID: "legacy", Name: "Legacy", DefaultAccess: AccessMaintain},
		{ID: "archived", Name: "Archived", Archived: true},
		{ID: "retired", Name: "Retired", RetiredAt: "2026-11-25T00:00:00Z"},
	} {
		must(t, s.UpsertAgent(ctx, agent))
	}

	for _, tc := range []struct {
		name                string
		project             Project
		initial             map[string]AccessLevel
		grantActiveMaintain bool
		wantOverrides       map[string]AccessLevel
		wantLegacy          AccessLevel
	}{
		{
			name: "default", project: Project{ID: "default", Name: "Default"},
			grantActiveMaintain: true,
			wantOverrides:       map[string]AccessLevel{"connected": AccessMaintain, "legacy": AccessMaintain},
			wantLegacy:          AccessMaintain,
		},
		{
			name: "explicit subset", project: Project{ID: "subset", Name: "Subset"},
			initial: map[string]AccessLevel{"connected": AccessRead}, grantActiveMaintain: true,
			wantOverrides: map[string]AccessLevel{"connected": AccessRead, "legacy": AccessNone},
			wantLegacy:    AccessNone,
		},
		{
			name: "explicit empty", project: Project{ID: "empty", Name: "Empty"},
			initial: map[string]AccessLevel{}, grantActiveMaintain: true,
			wantOverrides: map[string]AccessLevel{"connected": AccessNone, "legacy": AccessNone},
			wantLegacy:    AccessNone,
		},
		{
			name: "reconnect preserves inherited access", project: Project{ID: "reconnect", Name: "Reconnect", DatasetID: "existing-dataset"},
			wantOverrides: map[string]AccessLevel{"connected": AccessNone},
			wantLegacy:    AccessMaintain,
		},
		{
			name: "reconnect with explicit access", project: Project{ID: "reconnect-explicit", Name: "Reconnect", DatasetID: "another-dataset"},
			initial:       map[string]AccessLevel{"connected": AccessMaintain, "legacy": AccessNone},
			wantOverrides: map[string]AccessLevel{"connected": AccessMaintain, "legacy": AccessNone},
			wantLegacy:    AccessNone,
		},
		{
			name: "protected name", project: Project{ID: "protected-name", Name: "ml-user-profiles"},
			grantActiveMaintain: true,
			wantOverrides:       map[string]AccessLevel{"connected": AccessNone, "legacy": AccessNone},
			wantLegacy:          AccessNone,
		},
		{
			name: "protected dataset name allows explicit none", project: Project{ID: "protected-dataset-name", Name: "Profiles", DatasetName: "ml-user-profiles"},
			initial: map[string]AccessLevel{"connected": AccessNone}, grantActiveMaintain: true,
			wantOverrides: map[string]AccessLevel{"connected": AccessNone, "legacy": AccessNone},
			wantLegacy:    AccessNone,
		},
		{
			name: "protected project ID", project: Project{ID: "ml-user-profiles", Name: "Profiles"},
			grantActiveMaintain: true,
			wantOverrides:       map[string]AccessLevel{"connected": AccessNone, "legacy": AccessNone},
			wantLegacy:          AccessNone,
		},
		{
			name: "protected dataset ID", project: Project{ID: "protected-dataset-id", Name: "Profiles", DatasetID: "ml-user-profiles"},
			grantActiveMaintain: true,
			wantOverrides:       map[string]AccessLevel{"connected": AccessNone, "legacy": AccessNone},
			wantLegacy:          AccessNone,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := tc.project
			p.Aliases = []string{"/work/" + p.ID}
			p.AutoCapture = true
			must(t, s.CreateProjectWithACL(ctx, p, tc.initial, tc.grantActiveMaintain))
			record, err := s.GetProject(ctx, p.ID)
			must(t, err)
			if record.Name != p.Name || record.DatasetID != p.DatasetID || record.DatasetName != p.DatasetName ||
				!record.AutoCapture || !reflect.DeepEqual(record.Aliases, p.Aliases) {
				t.Fatalf("stored project = %+v, want %+v", record, p)
			}

			overrides, err := s.ListACLOverrides(ctx, "project", p.ID)
			must(t, err)
			gotOverrides := make(map[string]AccessLevel)
			for _, override := range overrides {
				if override.Access == nil || override.Capture != nil || override.AutoProcess != nil {
					t.Fatalf("unexpected initial override: %+v", override)
				}
				gotOverrides[override.AgentID] = *override.Access
			}
			if !reflect.DeepEqual(gotOverrides, tc.wantOverrides) {
				t.Fatalf("overrides = %v, want %v", gotOverrides, tc.wantOverrides)
			}
			for agentID, want := range map[string]AccessLevel{"connected": tc.wantOverrides["connected"], "legacy": tc.wantLegacy} {
				acl, err := s.EvaluateProjectACL(ctx, p.ID, agentID)
				must(t, err)
				if acl.Access != want || acl.CanCapture != (want == AccessMaintain) || acl.CanAutoProcess != (want == AccessMaintain) {
					t.Errorf("%s effective ACL = %+v, want %s", agentID, acl, want)
				}
			}
		})
	}

	must(t, s.ConnectAgent(ctx, Agent{ID: "later", Name: "Later", DefaultAccess: AccessMaintain}))
	agent, err := s.GetAgent(ctx, "later")
	must(t, err)
	if agent.DefaultAccess != AccessNone {
		t.Fatalf("connected agent default access = %s, want none", agent.DefaultAccess)
	}
	projects, err := s.ListProjects(ctx)
	must(t, err)
	for _, p := range projects {
		acl, err := s.EvaluateProjectACL(ctx, p.ID, "later")
		must(t, err)
		if acl.Access != AccessNone || acl.CanCapture || acl.CanAutoProcess {
			t.Errorf("later agent on project %s = %+v, want none", p.ID, acl)
		}
	}
	common, err := s.EvaluateCommonACL(ctx, "later")
	must(t, err)
	if common.Access != AccessNone {
		t.Fatalf("later agent common ACL = %+v, want none", common)
	}
}

func TestCreateProjectWithACLReplacesDormantGrants(t *testing.T) {
	for _, tc := range []struct {
		name, projectName string
		initial           map[string]AccessLevel
		grantMaintain     bool
		dormant, want     AccessLevel
	}{
		{name: "explicit denial", initial: map[string]AccessLevel{"returning": AccessNone}, dormant: AccessMaintain, want: AccessNone},
		{name: "explicit empty", initial: map[string]AccessLevel{}, dormant: AccessMaintain, want: AccessNone},
		{name: "protected", projectName: "ml-user-profiles", dormant: AccessMaintain, want: AccessNone},
		{name: "new project default", grantMaintain: true, dormant: AccessNone, want: AccessMaintain},
		{name: "reconnect", dormant: AccessMaintain, want: AccessMaintain},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			s := newTestStore(t)
			p := Project{ID: "project", Name: defaultText(tc.projectName, "Project")}
			must(t, s.UpsertAgent(ctx, Agent{ID: "returning", Name: "Returning", DefaultAccess: AccessNone}))
			for _, agentID := range []string{"returning", "unregistered"} {
				_, err := s.DB().ExecContext(ctx, `INSERT INTO registry(record_kind,target_kind,target_id,agent_id,access,capture,auto_process)
					VALUES('acl','project',?,?,?,1,1)`, p.ID, agentID, tc.dormant)
				must(t, err)
			}
			must(t, s.CreateProjectWithACL(ctx, p, tc.initial, tc.grantMaintain))
			if tc.projectName == "ml-user-profiles" {
				for _, agentID := range []string{"returning", "unregistered"} {
					override, err := s.GetACLOverride(ctx, "project", p.ID, agentID)
					must(t, err)
					if override.Access == nil || *override.Access != AccessNone || override.Capture != nil || override.AutoProcess != nil {
						t.Fatalf("protected dormant override for %s = %+v", agentID, override)
					}
				}
				must(t, s.ConnectAgent(ctx, Agent{ID: "unregistered", Name: "Newly returned"}))
				acl, err := s.EvaluateProjectACL(ctx, p.ID, "unregistered")
				must(t, err)
				if acl.Access != AccessNone {
					t.Fatalf("returning unregistered agent got %+v", acl)
				}
			}
			acl, err := s.EvaluateProjectACL(ctx, p.ID, "returning")
			must(t, err)
			if acl.Access != tc.want {
				t.Fatalf("access = %s, want %s", acl.Access, tc.want)
			}
			if tc.name == "reconnect" && (!acl.Capture || !acl.AutoProcess) {
				t.Fatalf("reconnect discarded dormant policy: %+v", acl)
			}
		})
	}
}

func TestCreateProjectWithACLIncludesWhitespaceRetirement(t *testing.T) {
	ctx := t.Context()
	s := newTestStore(t)
	must(t, s.UpsertRegistryDefaults(ctx, RegistryDefaults{Access: AccessMaintain}))
	must(t, s.UpsertAgent(ctx, Agent{ID: "ws-agent", Name: "Whitespace retirement", RetiredAt: " ", DefaultAccess: AccessMaintain}))
	for id, initial := range map[string]map[string]AccessLevel{
		"empty": {}, "denied": {"ws-agent": AccessNone},
	} {
		must(t, s.CreateProjectWithACL(ctx, Project{ID: id, Name: id}, initial, true))
		acl, err := s.EvaluateProjectACL(ctx, id, "ws-agent")
		must(t, err)
		if acl.Access != AccessNone {
			t.Errorf("%s access = %s, want none", id, acl.Access)
		}
	}
}

func TestValidateProjectInitialACLUsesSortedExactAgentIDs(t *testing.T) {
	ctx := t.Context()
	s := newTestStore(t)
	p := Project{ID: "project", Name: "Project"}
	must(t, s.UpsertAgent(ctx, Agent{ID: " legacy ", Name: "Legacy"}))
	must(t, s.UpsertAgent(ctx, Agent{ID: "z-retired", Name: "Retired", RetiredAt: "2026-11-25T00:00:00Z"}))
	for range 32 {
		wantError(t, s.ValidateProjectInitialACL(ctx, p, map[string]AccessLevel{
			"a-unknown": AccessNone, "z-retired": AccessNone,
		}), ErrNotFound)
	}
	wantError(t, s.ValidateProjectInitialACL(ctx, p, map[string]AccessLevel{" ": AccessNone}), ErrInvalidArgument)
	wantError(t, s.ValidateProjectInitialACL(ctx, p, map[string]AccessLevel{"legacy": AccessRead}), ErrNotFound)
	must(t, s.CreateProjectWithACL(ctx, p, map[string]AccessLevel{" legacy ": AccessRead}, true))
	acl, err := s.EvaluateProjectACL(ctx, p.ID, " legacy ")
	must(t, err)
	if acl.Access != AccessRead {
		t.Fatalf("legacy agent access = %s, want read", acl.Access)
	}
}

func TestProtectedProjectACLRejectsGrantsAndIgnoresStaleOverrides(t *testing.T) {
	ctx := t.Context()
	s := newTestStore(t)
	must(t, s.UpsertRegistryDefaults(ctx, RegistryDefaults{Access: AccessMaintain, Capture: true, AutoProcess: true}))
	must(t, s.UpsertAgent(ctx, Agent{ID: "agent", Name: "Agent", DefaultAccess: AccessMaintain}))
	none, read, maintain, off, on := AccessNone, AccessRead, AccessMaintain, false, true
	for field, p := range map[string]Project{
		"name":         {ID: "by-name", Name: "ml-user-profiles"},
		"dataset name": {ID: "by-dataset-name", Name: "Profiles", DatasetName: "ml-user-profiles"},
		"project ID":   {ID: "ml-user-profiles", Name: "Profiles"},
		"dataset ID":   {ID: "by-dataset-id", Name: "Profiles", DatasetID: "ml-user-profiles"},
	} {
		t.Run(field, func(t *testing.T) {
			p.AutoCapture = field != "dataset ID"
			must(t, s.CreateProjectWithACL(ctx, p, nil, true))
			before, err := s.GetRegistryDefaults(ctx)
			must(t, err)
			for _, grant := range []ACLOverride{
				{Access: &read}, {Access: &maintain}, {Capture: &on}, {AutoProcess: &on},
			} {
				grant.TargetKind, grant.TargetID, grant.AgentID = "project", p.ID, "agent"
				wantError(t, s.SetACLOverride(ctx, grant), ErrProjectProtected)
				wantError(t, s.UpdateACLOverride(ctx, grant, &before.Revision), ErrProjectProtected)
			}
			after, err := s.GetRegistryDefaults(ctx)
			must(t, err)
			if before.Revision != after.Revision {
				t.Fatalf("rejected grants changed revision from %d to %d", before.Revision, after.Revision)
			}
			must(t, s.UpdateACLOverride(ctx, ACLOverride{TargetKind: "project", TargetID: p.ID, AgentID: "agent",
				Access: &none, Capture: &off, AutoProcess: &off}, &before.Revision))
			_, err = s.DB().ExecContext(ctx, `INSERT OR REPLACE INTO registry(record_kind,target_kind,target_id,agent_id,access,capture,auto_process)
				VALUES('acl','project',?,'agent','maintain',1,1)`, p.ID)
			must(t, err)
			acl, err := s.EvaluateProjectACL(ctx, p.ID, "agent")
			must(t, err)
			if acl.Access != AccessNone || acl.Capture || acl.AutoProcess || acl.CanCapture || acl.CanAutoProcess ||
				!reflect.DeepEqual(acl.Permissions, []string{}) || acl.CaptureScope != "default" || acl.ProjectAutoCapture != p.AutoCapture {
				t.Fatalf("protected project ACL = %+v", acl)
			}
			wantError(t, s.DeleteProject(ctx, p.ID), ErrForbidden)
		})
	}
}

func TestCreateProjectWithACLRejectsInvalidCreation(t *testing.T) {
	s := newTestStore(t)
	ctx := t.Context()
	for _, agent := range []Agent{
		{ID: "active", Name: "Active"},
		{ID: "archived", Name: "Archived", Archived: true},
		{ID: "retired", Name: "Retired", RetiredAt: "2026-11-25T00:00:00Z"},
	} {
		must(t, s.UpsertAgent(ctx, agent))
	}

	for _, tc := range []struct {
		id, agentID string
		level       AccessLevel
		protected   bool
		want        error
	}{
		{id: "invalid-level", agentID: "active", level: "write", want: ErrInvalidArgument},
		{id: "missing-level", agentID: "active", level: "", want: ErrInvalidArgument},
		{id: "empty-agent", agentID: "", level: AccessRead, want: ErrInvalidArgument},
		{id: "unknown-agent", agentID: "unknown", level: AccessRead, want: ErrNotFound},
		{id: "archived-agent", agentID: "archived", level: AccessNone, want: ErrForbidden},
		{id: "retired-agent", agentID: "retired", level: AccessMaintain, want: ErrForbidden},
		{id: "protected-read", agentID: "active", level: AccessRead, protected: true, want: ErrProjectProtected},
		{id: "protected-maintain", agentID: "active", level: AccessMaintain, protected: true, want: ErrProjectProtected},
	} {
		t.Run(tc.id, func(t *testing.T) {
			p := Project{ID: tc.id, Name: "Project", Aliases: []string{"/work/" + tc.id}}
			if tc.protected {
				p.DatasetName = "ml-user-profiles"
			}
			err := s.CreateProjectWithACL(ctx, p, map[string]AccessLevel{tc.agentID: tc.level}, true)
			wantError(t, err, tc.want)
			if tc.protected {
				wantError(t, err, ErrForbidden)
			}
			_, err = s.GetProject(ctx, p.ID)
			wantError(t, err, ErrNotFound)
			overrides, err := s.ListACLOverrides(ctx, "project", p.ID)
			must(t, err)
			var aliases int
			must(t, s.DB().QueryRowContext(ctx, "SELECT COUNT(*) FROM project_aliases WHERE project_id=?", p.ID).Scan(&aliases))
			if len(overrides) != 0 || aliases != 0 {
				t.Fatalf("failed creation left %d ACL overrides and %d aliases", len(overrides), aliases)
			}
		})
	}

	p := Project{ID: "duplicate", Name: "Original", Aliases: []string{"/work/original"}}
	must(t, s.CreateProjectWithACL(ctx, p, map[string]AccessLevel{"active": AccessRead}, true))
	replacement := Project{ID: p.ID, Name: "Replacement", Aliases: []string{"/work/replacement"}}
	wantError(t, s.CreateProjectWithACL(ctx, replacement, nil, true), ErrConflict)
	persisted, err := s.GetProject(ctx, p.ID)
	must(t, err)
	override, err := s.GetACLOverride(ctx, "project", p.ID, "active")
	must(t, err)
	if persisted.Name != p.Name || !reflect.DeepEqual(persisted.Aliases, p.Aliases) ||
		override.Access == nil || *override.Access != AccessRead {
		t.Fatalf("duplicate changed existing project or ACL: project=%+v ACL=%+v", persisted, override)
	}
}

func TestRegistryACLRejectsInactiveAgents(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	must(t, s.UpsertProject(ctx, Project{ID: "p", Name: "Project", AutoCapture: true}))
	must(t, s.UpsertCommonConfig(ctx, CommonConfig{ID: "common", Name: "Common"}))
	must(t, s.UpsertAgent(ctx, Agent{ID: "archived", Name: "Archived", DefaultAccess: AccessMaintain, Archived: true}))
	must(t, s.UpsertAgent(ctx, Agent{ID: "retired", Name: "Retired", DefaultAccess: AccessMaintain, RetiredAt: "2026-11-25T00:00:00Z"}))

	maintain, enabled := AccessMaintain, true
	for _, id := range []string{"unknown", "archived", "retired"} {
		t.Run(id, func(t *testing.T) {
			for _, target := range []struct {
				kind, id string
				evaluate func() (EffectiveACL, error)
			}{
				{"project", "p", func() (EffectiveACL, error) { return s.EvaluateProjectACL(ctx, "p", id) }},
				{"common", "common", func() (EffectiveACL, error) { return s.EvaluateCommonACL(ctx, id) }},
			} {
				t.Run(target.kind, func(t *testing.T) {
					must(t, s.SetACLOverride(ctx, ACLOverride{TargetKind: target.kind, TargetID: target.id,
						AgentID: id, Access: &maintain, Capture: &enabled, AutoProcess: &enabled}))
					acl, err := target.evaluate()
					wantError(t, err, ErrForbidden)
					if !reflect.DeepEqual(acl, EffectiveACL{}) {
						t.Fatalf("denied agent received an ACL: %+v", acl)
					}
				})
			}
		})
	}
}

func TestRegistryCommonACLIsReadOnly(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	must(t, s.UpsertCommonConfig(ctx, CommonConfig{ID: "common", Name: "Common"}))
	must(t, s.UpsertRegistryDefaults(ctx, RegistryDefaults{Access: AccessMaintain, Capture: true, AutoProcess: true}))
	must(t, s.UpsertAgent(ctx, Agent{ID: "agent", Name: "Agent", DefaultAccess: AccessMaintain}))

	read, maintain, none, enabled := AccessRead, AccessMaintain, AccessNone, true
	for _, tc := range []struct {
		name        string
		override    *AccessLevel
		access      AccessLevel
		permissions []string
	}{
		{"inherited maintain", nil, AccessRead, []string{"read"}},
		{"read override", &read, AccessRead, []string{"read"}},
		{"maintain override", &maintain, AccessRead, []string{"read"}},
		{"none override", &none, AccessNone, []string{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.override != nil {
				must(t, s.SetACLOverride(ctx, ACLOverride{TargetKind: "common", TargetID: "common", AgentID: "agent",
					Access: tc.override, Capture: &enabled, AutoProcess: &enabled}))
			}
			acl, err := s.EvaluateCommonACL(ctx, "agent")
			must(t, err)
			want := EffectiveACL{Access: tc.access, Permissions: tc.permissions, CaptureScope: "project", AutoCaptureVersion: 1}
			if !reflect.DeepEqual(acl, want) {
				t.Fatalf("common ACL = %+v, want %+v", acl, want)
			}
		})
	}
}

func TestRegistryProjectPathAndSessionLifecycle(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	must(t, s.UpsertProject(ctx, Project{ID: "outer", Name: "outer", Aliases: []string{"/repo"}}))
	must(t, s.UpsertProject(ctx, Project{ID: "inner", Name: "inner", Aliases: []string{"/repo/modules/sub"}}))
	for path, want := range map[string]string{"/repo/modules/sub//src/../main.go": "inner", "/repo/modules/submarine/file": "outer"} {
		p, err := s.MatchProjectByPath(ctx, path)
		must(t, err)
		if p.ID != want {
			t.Fatalf("%s matched %s, want %s", path, p.ID, want)
		}
	}
	_, err := s.MatchProjectByPath(ctx, "/repo-other/file")
	wantError(t, err, ErrNotFound)
	must(t, s.UpsertSessionBinding(ctx, "session", "outer", 12))
	binding, err := s.GetSessionBinding(ctx, "session")
	must(t, err)
	if binding.ProjectID != "outer" || binding.UpdatedAt != 12 {
		t.Fatalf("new binding: %+v", binding)
	}
	must(t, s.UpsertSessionBinding(ctx, "session", "inner", 42))
	binding, err = s.GetSessionBinding(ctx, "session")
	must(t, err)
	outer, err := s.ListProjectSessions(ctx, "outer")
	must(t, err)
	inner, err := s.ListProjectSessions(ctx, "inner")
	must(t, err)
	if binding.ProjectID != "inner" || binding.UpdatedAt != 42 || len(outer) != 0 || len(inner) != 1 || inner[0] != binding {
		t.Fatalf("updated binding=%+v outer=%+v inner=%+v", binding, outer, inner)
	}
	must(t, s.DeleteProject(ctx, "inner"))
	_, err = s.GetSessionBinding(ctx, "session")
	wantError(t, err, ErrNotFound)
}

func TestProvenanceStatusAndEarliestEvidence(t *testing.T) {
	for status, want := range map[string]int{
		"unknown": 0, "unconfirmed": 0, "created_at": 1, "created_at_fallback": 1,
		"legacy_json_locked": 2, "session_date": 3, "linked_qa": 4,
	} {
		if rank := ProvenanceStatusRank(status); rank != want {
			t.Errorf("rank of %s = %d, want %d", status, rank, want)
		}
	}
	pairs := []DateEvidence{{"2026-04-01", "linked_qa"}, {"2026-03-01", "created_at"}, {"invalid", "linked_qa"}}
	date, status := SelectBestDateEvidence(pairs)
	if date != "2026-03-01" || status != "created_at" {
		t.Fatalf("later evidence affected earlier lock: %s %s", date, status)
	}
	date, status = SelectBestDateEvidence(append(pairs, DateEvidence{"2026-03-01T01:00:00Z", "session_date"}))
	if date != "2026-03-01" || status != "session_date" {
		t.Fatalf("same-day rank tie-break: %s %s", date, status)
	}
}

func TestDocumentProvenanceReplacementAndReadOnlyResolution(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	base := DocumentProvenance{DatasetID: "d", DocumentID: "old", LessonType: "lesson", StateKey: "key",
		FirstSourceDate: "2026-03-01", SourceDateStatus: "created_at", SourceQAIDs: []string{"old-qa"}}
	old, err := s.LockDocumentProvenance(ctx, base)
	must(t, err)
	base.DocumentID, base.FirstSourceDate, base.SourceDateStatus, base.SourceQAIDs = "new", "2026-04-01", "linked_qa", []string{"new-qa"}
	newDoc, err := s.LockDocumentProvenance(ctx, base)
	must(t, err)
	locked, err := s.GetKeyedProvenance(ctx, "d", "lesson", "key")
	must(t, err)
	if newDoc.SyncSeq <= old.SyncSeq || newDoc.FirstSourceDate != old.FirstSourceDate || newDoc.SourceDateStatus != old.SourceDateStatus ||
		locked.FirstSourceDate != old.FirstSourceDate || locked.SourceDateStatus != old.SourceDateStatus {
		t.Fatalf("replacement changed earliest evidence: old=%+v new=%+v keyed=%+v", old, newDoc, locked)
	}
	db := openReadOnlyTestDB(t, s.Path())
	readOnly := Store{db: db}
	input := ResolveLessonDateInput{DatasetID: "d", DocumentID: "new", LessonType: "lesson", StateKey: "key",
		SystemMetadata: map[string]any{"session_date": "2026-02-01"}, ExternalMetadata: map[string]any{"session_date": "2026-01-01"},
		CreatedAt: "2026-06-02T01:00:00Z", Location: time.FixedZone("west", -7*60*60)}
	assertDate := func(date, status string) {
		t.Helper()
		got, err := readOnly.ResolveLessonDate(ctx, input)
		must(t, err)
		if got.Date != date || got.Status != status {
			t.Fatalf("resolved %+v, want %s %s", got, date, status)
		}
	}
	assertDate("2026-03-01", "created_at")
	input.DocumentID = "unseen"
	assertDate("2026-03-01", "created_at")
	input.StateKey = "unknown"
	assertDate("2026-02-01", "session_date")
	input.SystemMetadata = nil
	assertDate("2026-01-01", "session_date")
	input.ExternalMetadata = nil
	assertDate("2026-06-01", "created_at")
	_, err = s.GetDocumentProvenance(ctx, "d", "unseen")
	wantError(t, err, ErrNotFound)
	doc, err := s.GetDocumentProvenance(ctx, "d", "new")
	must(t, err)
	if !reflect.DeepEqual(doc, newDoc) {
		t.Fatalf("resolution changed document provenance: before=%+v after=%+v", newDoc, doc)
	}
}

func openTestSQLite(t *testing.T, path string) *sql.DB {
	t.Helper()
	db, err := OpenPrivateSQLite(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := db.Close(); err != nil {
			t.Error(err)
		}
	})
	return db
}

func checkFileMode(t *testing.T, path string, want fs.FileMode) {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if got := info.Mode().Perm(); got != want {
		t.Errorf("%s: permissions = %04o, want %04o", path, got, want)
	}
}

func TestOpenPrivateSQLite(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "directory with spaces", "nested")
	path := filepath.Join(dir, "memory database.sqlite")
	db := openTestSQLite(t, path)
	checkFileMode(t, dir, 0o700)
	checkFileMode(t, path, 0o600)

	if got := db.Stats().MaxOpenConnections; got != 1 {
		t.Errorf("MaxOpenConnections = %d, want 1", got)
	}
	// Force the pool to open fresh connections when reading the pragmas.
	db.SetMaxIdleConns(0)
	var mode string
	if err := db.QueryRow("PRAGMA journal_mode").Scan(&mode); err != nil {
		t.Fatal(err)
	}
	if mode != "wal" {
		t.Errorf("journal_mode = %q, want wal", mode)
	}
	for _, tc := range []struct {
		name string
		want int
	}{
		{"journal_size_limit", 4194304},
		{"busy_timeout", 5000},
		{"foreign_keys", 1},
		{"synchronous", 1},
	} {
		var got int
		if err := db.QueryRow("PRAGMA " + tc.name).Scan(&got); err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		if got != tc.want {
			t.Errorf("%s = %d, want %d", tc.name, got, tc.want)
		}
	}
	db.SetMaxIdleConns(1)

	if _, err := db.Exec("CREATE VIRTUAL TABLE memories USING fts5(body)"); err != nil {
		t.Fatal(err)
	}
	const memory = "SQLite full text search"
	if _, err := db.Exec("INSERT INTO memories(body) VALUES (?)", memory); err != nil {
		t.Fatal(err)
	}
	var found string
	if err := db.QueryRow("SELECT body FROM memories WHERE memories MATCH ?", "sqlite").Scan(&found); err != nil {
		t.Fatal(err)
	}
	if found != memory {
		t.Errorf("MATCH returned %q, want %q", found, memory)
	}
	checkFileMode(t, path+"-wal", 0o600)
	checkFileMode(t, path+"-shm", 0o600)
}

func TestOpenPrivateSQLiteRejectsEmptyPath(t *testing.T) {
	for _, path := range []string{"", " \t\n"} {
		db, err := OpenPrivateSQLite(path)
		if db != nil {
			if closeErr := db.Close(); closeErr != nil {
				t.Error(closeErr)
			}
		}
		if err == nil || db != nil {
			t.Errorf("OpenPrivateSQLite(%q) = (%v, %v), want nil and an error", path, db, err)
		}
	}
}

func TestOpenPrivateSQLiteTightensExistingPermissions(t *testing.T) {
	path := filepath.Join(t.TempDir(), "existing.sqlite")
	db, err := OpenPrivateSQLite(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, 0o644); err != nil {
		t.Fatal(err)
	}
	openTestSQLite(t, path)
	checkFileMode(t, path, 0o600)
}
