package domain

import (
	"errors"
	"path/filepath"
	"testing"
)

func TestMigrateRegistryPreservesRawIdentitiesAndDormantACL(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "registry-v20.sqlite3")
	old, err := OpenPrivateSQLite(path)
	must(t, err)
	must(t, execSQL(ctx, old, storeBaseDDL+catalogDocumentsDDL+catalogDocumentIndexes+catalogDocumentViews+
		conversationUnifiedDDL+conversationUnifiedIndexes+operationsWorkDDL+recallViewsDDL+operationsWorkViews+`
		INSERT INTO schema_meta VALUES(1,20,'created','updated');
		INSERT INTO projects(id,name,dataset_id) VALUES
			('same','Project','main'),('other','Other','other'),(NULL,'historical project 1','old1'),
			(NULL,'historical project 2','old2'),('','historical blank project','old3'),(char(9)||' ','whitespace project','old4');
		INSERT INTO project_aliases VALUES('same','/primary'),('other','/other'),('','/other'),('','/primary/shadow'),(char(9)||' ','/primary/blank');
		INSERT INTO conversation(message_row_id,record_kind,project_id,filter_id) VALUES(31,'filter','same','filter-same'),(32,'filter','other','filter-other');
		INSERT INTO conversation(message_row_id,record_kind,id,project_id,dataset_id,session_id)
			VALUES(33,'message','saved-message','same','main','session');
		INSERT INTO agents(id,name,principal_id,retired_at) VALUES
			('same','Agent','principal',''),('retired','Retired','old-principal','retired-time'),
			(NULL,'historical agent 1','historical',''),(NULL,'historical agent 2','historical',''),('','historical blank agent','historical',''),(char(9)||' ','whitespace agent','historical','');
		INSERT INTO common_config(singleton,id,name,dataset_id) VALUES(1,'same','Common','common-dataset');
		INSERT INTO project_acl_overrides(target_kind,target_id,agent_id,access,capture,auto_process) VALUES
			('project','same','same','read',NULL,0),('common','same','same','maintain',0,NULL),
			('project','same','retired','maintain',1,1),('project','future','returning','maintain',1,NULL);
		UPDATE defaults SET revision=5,service_namespace='service',extra_json='{"kept":"defaults"}';
		INSERT INTO generation_profiles(profile_id,revision,digest,mode,model,credential_ref,max_output_tokens,created_at,agent_model_mode,reasoning_effort)
			VALUES('same',2,'digest','provider','model','credential-reference',64,'profile-time','selected','high');
		INSERT INTO generation_state(singleton,revision,active_profile_id,active_revision,next_profile_id,next_revision,updated_at,operations_json)
			VALUES(1,8,'same',2,'missing-legacy-revision',11,'state-time','{"receipt":{"recorded":true}}');
	`))
	must(t, old.Close())

	store, err := OpenStore(path)
	must(t, err)
	t.Cleanup(func() { must(t, store.Close()) })
	for _, table := range []string{"projects", "agents"} {
		var nullIDs, blank int
		must(t, store.DB().QueryRow("SELECT SUM(id IS NULL),SUM(CASE WHEN id='' THEN 1 ELSE 0 END) FROM "+table).Scan(&nullIDs, &blank))
		if nullIDs != 2 || blank != 1 {
			t.Fatalf("%s lost a legacy nullable or blank key: NULL=%d blank=%d", table, nullIDs, blank)
		}
	}
	for lookup, want := range map[string]string{"/other/child": "other", "/primary/shadow/child": "same", "/primary/blank/child": "same"} {
		project, err := store.MatchProjectByPath(ctx, lookup)
		if err != nil || project.ID != want {
			t.Errorf("matching %s returned project=%q err=%v, want %q", lookup, project.ID, err, want)
		}
	}
	projects, err := store.ListProjects(ctx)
	must(t, err)
	agents, err := store.ListAgents(ctx, true)
	must(t, err)
	if len(projects) != 2 || len(agents) != 2 {
		t.Errorf("registered entities include historical rows with no identity: projects=%d agents=%d", len(projects), len(agents))
	}
	projectACL, err := store.EvaluateProjectACL(ctx, "same", "same")
	must(t, err)
	commonACL, err := store.EvaluateCommonACL(ctx, "same")
	must(t, err)
	commonOverride, err := store.GetACLOverride(ctx, "common", "same", "same")
	must(t, err)
	if projectACL.Access != AccessRead || projectACL.AutoProcess || commonACL.Access != AccessRead ||
		commonOverride.Access == nil || *commonOverride.Access != AccessMaintain {
		t.Fatalf("common and project ACLs were mixed: %+v %+v", projectACL, commonACL)
	}
	if _, err := store.EvaluateProjectACL(ctx, "same", "retired"); !errors.Is(err, ErrForbidden) {
		t.Fatalf("retired actor became eligible: %v", err)
	}
	if _, err := store.GetProject(ctx, "future"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("migration manufactured an ACL project: %v", err)
	}
	if _, err := store.GetAgent(ctx, "returning"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("migration manufactured an ACL agent: %v", err)
	}
	must(t, store.UpsertProject(ctx, Project{ID: "future", Name: "Future", DatasetID: "future-data"}))
	if _, err := store.EvaluateProjectACL(ctx, "future", "returning"); !errors.Is(err, ErrForbidden) {
		t.Fatalf("unregistered agent affected ACL: %v", err)
	}
	must(t, store.ConnectAgent(ctx, Agent{ID: "returning", Name: "Returned"}))
	returned, err := store.EvaluateProjectACL(ctx, "future", "returning")
	must(t, err)
	if returned.Access != AccessMaintain {
		t.Fatalf("reconnect lost original ACL: %+v", returned)
	}

	defaults, err := store.GetRegistryDefaults(ctx)
	must(t, err)
	state, err := store.GetGenerationState(ctx)
	must(t, err)
	model, err := store.GetGenerationProfile(ctx, "same", 2)
	must(t, err)
	if defaults.Revision != 5 || state.Revision != 8 || state.NextProfileID != "missing-legacy-revision" ||
		model.CredentialRef != "credential-reference" || model.MaxOutputTokens == nil || *model.MaxOutputTokens != 64 || model.AgentModelMode != "selected" || model.ReasoningEffort != "high" {
		t.Fatalf("model and defaults state changed: defaults %d state %+v model %+v", defaults.Revision, state, model)
	}

	_, err = store.DB().Exec(`INSERT INTO registry(record_kind,project_id,alias_path) VALUES('alias','unregistered','/orphan')`)
	if err == nil {
		t.Fatal("orphan aliases must keep the original foreign key rejection")
	}
	must(t, store.DeleteProject(ctx, "same"))
	var aliases int
	must(t, store.DB().QueryRow(`SELECT COUNT(*) FROM project_aliases WHERE project_id='same'`).Scan(&aliases))
	if aliases != 0 {
		t.Fatalf("project deletion left %d aliases", aliases)
	}
	var retainedFilter, retainedMessage, deletedFilter int
	must(t, store.DB().QueryRow(`SELECT
		(SELECT COUNT(*) FROM conversation WHERE record_kind='filter' AND message_row_id=32),
		(SELECT COUNT(*) FROM conversation WHERE record_kind='message' AND message_row_id=33),
		(SELECT COUNT(*) FROM conversation WHERE record_kind='filter' AND message_row_id=31)`).
		Scan(&retainedFilter, &retainedMessage, &deletedFilter))
	if retainedFilter != 1 || retainedMessage != 1 || deletedFilter != 0 {
		t.Fatalf("filter cascade changed unrelated archive rows: filter=%d message=%d deleted=%d", retainedFilter, retainedMessage, deletedFilter)
	}
	other, err := store.MatchProjectByPath(ctx, "/other/child")
	must(t, err)
	if other.ID != "other" {
		t.Fatalf("alias cascade affected a different project: %+v", other)
	}
	if _, err := store.GetAgent(ctx, "same"); err != nil {
		t.Fatalf("project deletion affected same-named agent: %v", err)
	}
	if _, err := store.GetACLOverride(ctx, "common", "same", "same"); err != nil {
		t.Fatalf("project deletion affected common ACL: %v", err)
	}
}

func TestRegistryModelSelectionKeepsV13DigestAndValidation(t *testing.T) {
	store := newTestStore(t)
	capacity := 3
	p := GenerationProfile{ProfileID: "test-bridge", Mode: "agent_bridge", BridgeKind: "traex", Model: "trae",
		AgentModelMode: "custom", ReasoningEffort: "high", MaxConcurrentRequests: &capacity}
	got, err := store.PutGenerationProfile(t.Context(), p)
	must(t, err)
	const digest = "09d328a6f0b1175004273067ebf8840655ae54d034d1a667d922575fec58eecb"
	if got.Digest != digest {
		t.Errorf("digest differs from the v13 model encoding: %s", got.Digest)
	}
	for _, invalid := range []GenerationProfile{
		{Mode: "agent_bridge", BridgeKind: "antigravity", Model: "agent", AgentModelMode: "custom"},
		{Mode: "agent_bridge", BridgeKind: "traex", Model: "agent", AgentModelMode: "custom", ReasoningEffort: "invalid/scope"},
		{Mode: "agent_bridge", BridgeKind: "traex", Model: "agent", ReasoningEffort: "high"},
	} {
		if err := ValidateGenerationProfile(invalid); !errors.Is(err, ErrInvalidArgument) {
			t.Errorf("v13 rejected model selection %+v, got %v", invalid, err)
		}
	}
}
