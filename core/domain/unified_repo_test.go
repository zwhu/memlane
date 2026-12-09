package domain

import (
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestUnifiedRegistryCASAndReattach(t *testing.T) {
	s := openUnifiedRepoTest(t)
	ctx := t.Context()
	write := func(q string, args ...any) { t.Helper(); must(t, execSQL(ctx, s.Writer(), q, args...)) }
	write(`INSERT INTO agents(id,name,created_at,updated_at) VALUES('a','Agent','','')`)
	write(`INSERT INTO memories(id,dataset_id,kind,title,content,content_hash,created_at,updated_at) VALUES('m','d','memory','M','','','','')`)
	write(`INSERT INTO sessions(dataset_id,session_id,agent_id,user_id,updated_at) VALUES('d','s','a','u','')`)
	write(`INSERT INTO ops_records(id,kind,ref_id,status,payload_json,created_at,updated_at)
		VALUES('binding','session_binding','["u","s"]','active','{"project_id":"p"}','','')`)
	access := AccessMaintain
	capture, auto := false, true
	acl := ACLOverride{"project", "p", "a", &access, &capture, &auto}
	must(t, s.SetACLOverride(ctx, acl, 1))
	got, err := s.GetACLOverride(ctx, "project", "p", "a")
	must(t, err)
	if got.Access == nil || *got.Access != access || got.Capture == nil || *got.Capture || got.AutoProcess == nil || !*got.AutoProcess {
		t.Fatalf("ACL: %+v", got)
	}
	if err := s.DeleteProject(ctx, "p", "d", 1); !errors.Is(err, ErrConflict) {
		t.Fatalf("stale delete: %v", err)
	}
	must(t, s.DeleteProject(ctx, "p", "d", 2))
	_, err = s.GetACLOverride(ctx, "project", "p", "a")
	if !errors.Is(err, ErrNotFound) {
		t.Fatalf("persisted old ACL: %v", err)
	}
	var owners, bindings, memory int
	must(t, s.Reader().QueryRowContext(ctx, `SELECT
		(SELECT count(*) FROM ops_records WHERE kind='removed_owner' AND scope_id='d' AND subject_id='s'),
		(SELECT count(*) FROM ops_records WHERE kind='removed_binding' AND scope_id='d' AND subject_id='s'),
		(SELECT count(*) FROM memories WHERE dataset_id='d')`).Scan(&owners, &bindings, &memory))
	if owners != 1 || bindings != 2 || memory != 1 {
		t.Fatalf("owners=%d bindings=%d memories=%d", owners, bindings, memory)
	}
	must(t, s.UpsertProject(ctx, Project{ID: "p", Name: "New project", DatasetID: "new"}, 3))
	p, err := s.GetProject(ctx, "p")
	must(t, err)
	if p.DatasetID != "new" {
		t.Fatalf("active project: %+v", p)
	}
	_, err = s.GetACLOverride(ctx, "project", "p", "a")
	if !errors.Is(err, ErrNotFound) {
		t.Fatalf("old access revived: %v", err)
	}
	must(t, s.DeleteProject(ctx, "p", "new", 4))
	must(t, s.UpsertProject(ctx, Project{ID: "p", Name: "Reattached project", DatasetID: "d"}, 5))
	rev, err := s.RegistryRevision(ctx)
	must(t, err)
	if rev != 6 {
		t.Fatalf("revision = %d", rev)
	}
}

func TestUnifiedCommitHooksLeaseAndRollback(t *testing.T) {
	s := openUnifiedRepoTest(t)
	ctx := t.Context()
	must(t, execSQL(ctx, s.Writer(), `INSERT INTO agents(id,name,created_at,updated_at) VALUES('a','Agent','','')`))
	access := AccessMaintain
	must(t, s.SetACLOverride(ctx, ACLOverride{TargetKind: "project", TargetID: "p", AgentID: "a", Access: &access}, 1))
	must(t, execSQL(ctx, s.Writer(), `INSERT INTO memories(id,dataset_id,kind,title,content,content_hash,created_at,updated_at)
		VALUES('doc','d','file','','','digest','','')`))
	seed := func(kind, entry string) UnifiedMessageVersion {
		t.Helper()
		row, err := s.InsertMessage(ctx, UnifiedMessage{EntryID: entry, DatasetID: "d", ProjectID: "p", SessionID: "s", Kind: kind,
			CapturePhase: "saved", ArchiveState: "available", ExtractPhase: "claimed", BatchID: "batch", AttemptID: "attempt",
			PayloadJSON: "{}", MetaJSON: `{"document_id":"doc"}`, EventAt: "2026-12-04T00:00:00Z"})
		must(t, err)
		var stamp string
		must(t, s.Reader().QueryRowContext(ctx, "SELECT updated_at FROM messages WHERE row_id=?", row).Scan(&stamp))
		return UnifiedMessageVersion{row, stamp}
	}
	a, b := seed("capture_qa", "a"), seed("capture_trace", "b")
	doc := seed("document", "doc-entry")
	phase := func(row UnifiedMessageVersion, want string) {
		t.Helper()
		var got string
		must(t, s.Reader().QueryRowContext(ctx, "SELECT extract_phase FROM messages WHERE row_id=?", row.RowID).Scan(&got))
		if got != want {
			t.Fatalf("phase = %s, want %s", got, want)
		}
	}
	lease := UnifiedCommitLease{DatasetID: "d", ProjectID: "p", AgentID: "a", BatchID: "batch", AttemptID: "attempt", RegistryRevision: 2}
	group := func(members ...UnifiedMessageVersion) error {
		hook := BuildGroupCommitHook(lease, map[string]UnifiedGroupCommit{"group": {InputDigest: "input", Members: members}})
		return s.WriteTx(ctx, func(tx *sql.Tx) error { return hook(ctx, tx, "group", "input") })
	}
	if err := group(a, UnifiedMessageVersion{b.RowID, "stale"}); !errors.Is(err, ErrConflict) {
		t.Fatalf("stale member: %v", err)
	}
	phase(a, "claimed")
	must(t, group(a, b))
	phase(a, "succeeded")
	phase(b, "succeeded")
	if err := group(a, b); !errors.Is(err, ErrConflict) {
		t.Fatalf("duplicate commit: %v", err)
	}
	docHook := BuildDocCommitHook(lease, map[string]UnifiedDocCommit{"doc": {ContentHash: "digest", Member: doc}})
	runDoc := func(digest string) error {
		return s.WriteTx(ctx, func(tx *sql.Tx) error { return docHook(ctx, tx, "doc", digest) })
	}
	if err := runDoc("stale"); !errors.Is(err, ErrConflict) {
		t.Fatalf("stale document: %v", err)
	}
	phase(doc, "claimed")
	must(t, runDoc("digest"))
	phase(doc, "succeeded")
}

func TestUnifiedPagingAndRecall(t *testing.T) {
	s := openUnifiedRepoTest(t)
	ctx := t.Context()
	must(t, execSQL(ctx, s.Writer(), `INSERT INTO memories(id,dataset_id,kind,title,content,content_hash,lifecycle_state,effective_date,sort_ts_desc_key,created_at,updated_at)
		VALUES('a','d','memory','A','','','active','2026-12-04',-3,'',''),
		('b','d','direct','B','','','stale','2026-12-04',-2,'',''),
		('c','d','common','C','','','active','2026-12-03',-1,'',''),
		('old','d','memory','Old','','','superseded','2026-12-03',-4,'','')`))
	seed := RecallEventInput{AgentID: "a", EventID: "event", Channel: "automatic", Hits: []RecallHit{{"d", "b"}, {"d", "b"}, {"d", "rawqa:item"}}}
	applied, err := s.RecordRecallQuery(ctx, seed)
	must(t, err)
	if !applied {
		t.Fatal("missing new recall event")
	}
	applied, err = s.RecordRecallQuery(ctx, seed)
	must(t, err)
	if applied {
		t.Fatal("recall replay double counted")
	}
	seed.Channel = "explicit"
	if _, err := s.RecordRecallQuery(ctx, seed); !errors.Is(err, ErrConflict) {
		t.Fatalf("event identity collision: %v", err)
	}
	seed.EventID = "explicit"
	_, err = s.RecordRecallEvent(ctx, seed)
	must(t, err)
	for _, id := range []string{"b", "rawqa:item"} {
		count, err := s.RecallCount(ctx, "d", id)
		must(t, err)
		if count.TotalHits != 2 || count.AutoHits != 1 || count.ExplicitHits != 1 {
			t.Fatalf("recall count: %+v", count)
		}
	}
	for _, tt := range []struct{ view, first, next string }{{"project_date", "a", "b"}, {"project_recall", "b", "a"}, {"recent", "a", "b"}, {"common", "c", ""}, {"superseded", "old", ""}} {
		page, err := s.ListMemoryPage(ctx, tt.view, "d", nil, 1)
		must(t, err)
		if len(page) != 1 || page[0].ID != tt.first {
			t.Fatalf("%s: first page %+v", tt.view, page)
		}
		next, err := s.ListMemoryPage(ctx, tt.view, "d", &page[0].UnifiedPageCursor, 1)
		must(t, err)
		if tt.next == "" && len(next) != 0 || tt.next != "" && (len(next) != 1 || next[0].ID != tt.next) {
			t.Fatalf("%s: next page %+v", tt.view, next)
		}
	}
	heat, err := s.MemoryHeatmap(ctx, "2026-12-03", "2026-12-05")
	must(t, err)
	if heat["2026-12-03"] != 1 || heat["2026-12-04"] != 2 {
		t.Fatalf("heatmap: %+v", heat)
	}
}

func TestUnifiedUnknownAttemptRequiresIndependentProof(t *testing.T) {
	s := openUnifiedRepoTest(t)
	ctx := t.Context()
	row, err := s.InsertMessage(ctx, UnifiedMessage{DatasetID: "d", ProjectID: "p", SessionID: "s", EntryID: "entry", Kind: "capture_qa",
		ArchiveState: "available", EventAt: "2026-12-04T00:00:00Z", PayloadJSON: "{}", AttemptID: "message", ExtractPhase: "engine_started",
		SessionEndPhase: "engine_started", MetaJSON: `{"session_end_attempt_id":"end","session_end_result_unknown":1}`})
	must(t, err)
	must(t, execSQL(ctx, s.Writer(), "UPDATE messages SET extract_result_unknown=1 WHERE row_id=?", row))
	must(t, execSQL(ctx, s.Writer(), `INSERT INTO ops_records(id,kind,scope_id,ref_id,status,payload_json,created_at,updated_at)
		VALUES('message','extract_attempt','d','message','committed','{"entries":[{"entry_id":"entry","outcome":"reviewed_empty"}]}','',''),
		('end','extract_attempt','d','end','failed','{}','','')`))
	out, err := s.ReconcileUnknownAttempt(ctx, "d", row)
	must(t, err)
	if out.Extraction != "reviewed_empty" || out.SessionEnd != "unknown" {
		t.Fatalf("independent result: %+v", out)
	}
	var unknown, endUnknown int
	must(t, s.Reader().QueryRowContext(ctx, `SELECT extract_result_unknown,json_extract(meta_json,'$.session_end_result_unknown') FROM messages WHERE row_id=?`, row).Scan(&unknown, &endUnknown))
	if unknown != 0 || endUnknown != 1 {
		t.Fatalf("unknown flags: %d %d", unknown, endUnknown)
	}
	must(t, execSQL(ctx, s.Writer(), `UPDATE ops_records SET payload_json='{"terminated_at":"2026-12-04T00:00:01Z"}' WHERE id='end'`))
	out, err = s.ReconcileUnknownAttempt(ctx, "d", row)
	must(t, err)
	if out.Extraction != "" || out.SessionEnd != "queued" {
		t.Fatalf("terminated result: %+v", out)
	}
}

func TestUnifiedIndexedPageQueries(t *testing.T) {
	s := openUnifiedRepoTest(t)
	must(t, s.CheckHotQueryPlans(t.Context(), "d", "parent"))
}

func TestUnifiedWireSeeds(t *testing.T) {
	s := openUnifiedRepoTest(t)
	ctx := t.Context()
	must(t, s.UpsertProject(ctx, Project{ID: "project", DatasetID: "dataset", Name: "Project"}, 1))
	archiveID, err := SeedArchivedMessagesForTest(ctx, s, "dataset")
	must(t, err)
	must(t, SeedUnconfirmedAttemptForTest(ctx, s, "p"))
	must(t, SeedQueueWorkMatrixForTest(ctx, s))
	must(t, SeedCodexAuxiliarySessionsForTest(ctx, s, map[string]string{"title": "codex_title", "summary": "codex_summary", "ordinary": ""}))
	var entry string
	must(t, s.Reader().QueryRowContext(ctx, "SELECT entry_id FROM messages WHERE row_id=? AND archive_state='available'", archiveID).Scan(&entry))
	if entry != "entry" {
		t.Fatalf("archive ID resolves to %q", entry)
	}
	var n int
	must(t, s.Reader().QueryRowContext(ctx, "SELECT count(*) FROM messages WHERE task_id LIKE 'record-%'").Scan(&n))
	if n != 473 {
		t.Fatalf("queue matrix: %d rows", n)
	}
	must(t, s.Reader().QueryRowContext(ctx, "SELECT extract_result_unknown FROM messages WHERE task_id='next-unknown'").Scan(&n))
	if n != 1 {
		t.Fatalf("unconfirmed fixture: %d", n)
	}
}

func TestUnifiedUnknownAttemptRecoversEmptyGroup(t *testing.T) {
	s := openUnifiedRepoTest(t)
	ctx := t.Context()
	for _, tc := range []struct{ documents, want string }{
		{"[]", "reviewed_empty"},
		{"null", "reviewed_empty"},
		{`["document"]`, "succeeded"},
	} {
		t.Run(tc.documents, func(t *testing.T) {
			must(t, s.WriteTx(ctx, func(tx *sql.Tx) error {
				if err := execSQL(ctx, tx, `INSERT INTO ops_records(id,kind,scope_id,subject_id,ref_id,status,payload_json,created_at,updated_at)
					VALUES('empty-group','extract_group_run','d','previous','group','committed',
					json_object('entry_ids',json_array('entry'),'document_ids',json(?)),'','')
					ON CONFLICT(id) DO UPDATE SET payload_json=excluded.payload_json`, tc.documents); err != nil {
					return err
				}
				got, err := resolveUnifiedAttempt(ctx, tx, "d", "session", "entry", "attempt", "engine_started", false)
				if err == nil && got != tc.want {
					t.Errorf("recovered phase = %q, want %q", got, tc.want)
				}
				return err
			}))
		})
	}
}

func TestProtectedProjectOverrideOnlyAllowsDenial(t *testing.T) {
	s := openUnifiedRepoTest(t)
	ctx := t.Context()
	must(t, execSQL(ctx, s.Writer(), `UPDATE projects SET is_protected=1 WHERE id='p'`))
	must(t, execSQL(ctx, s.Writer(), `INSERT INTO agents(id,name,created_at,updated_at) VALUES('protected-agent','Agent','','')`))

	read, maintain, none := AccessRead, AccessMaintain, AccessNone
	on, off := true, false
	base := ACLOverride{TargetKind: "project", TargetID: "p", AgentID: "protected-agent"}
	for _, tc := range []struct {
		name          string
		access        *AccessLevel
		capture, auto *bool
	}{
		{"read", &read, nil, nil},
		{"maintain", &maintain, nil, nil},
		{"capture", &none, &on, &off},
		{"auto process", &none, &off, &on},
	} {
		t.Run(tc.name, func(t *testing.T) {
			in := base
			in.Access, in.Capture, in.AutoProcess = tc.access, tc.capture, tc.auto
			if err := s.SetACLOverride(t.Context(), in, 1); !errors.Is(err, ErrProjectProtected) {
				t.Fatalf("grant error = %v, want ErrProjectProtected", err)
			}
		})
	}
	denial := base
	denial.Access, denial.Capture, denial.AutoProcess = &none, &off, &off
	must(t, s.SetACLOverride(ctx, denial, 1))
	got, err := s.GetACLOverride(ctx, base.TargetKind, base.TargetID, base.AgentID)
	must(t, err)
	if got.Access == nil || *got.Access != AccessNone || got.Capture == nil || *got.Capture ||
		got.AutoProcess == nil || *got.AutoProcess {
		t.Fatalf("denial override = %+v", got)
	}
	must(t, s.SetACLOverride(ctx, base, 2))
	if _, err := s.GetACLOverride(ctx, base.TargetKind, base.TargetID, base.AgentID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("deleted override error = %v, want ErrNotFound", err)
	}
}

func TestCountDatedKnowledgeMatchesHeatmapForStaleAndUnbound(t *testing.T) {
	s := openUnifiedRepoTest(t)
	ctx := t.Context()
	// Seed a common project and an unbound project alongside active project "p"/"d".
	must(t, execSQL(ctx, s.Writer(), `INSERT INTO projects(dataset_id,id,kind,name,status,created_at,updated_at)
		VALUES('d-common','common','common','Common','active','',''),
		('d-unbound','old-proj','project','Unbound','unbound','','')`))
	must(t, execSQL(ctx, s.Writer(), `INSERT INTO memories(id,dataset_id,kind,title,content,content_hash,lifecycle_state,effective_date,sort_ts_desc_key,created_at,updated_at)
		VALUES('m-active','d','memory','Active','','','active','2026-12-04',-5,'',''),
		('m-stale','d','direct','Stale','','','stale','2026-12-04',-4,'',''),
		('m-common','d-common','common','Common','','','active','2026-12-04',-3,'',''),
		('m-superseded','d','memory','Superseded','','','superseded','2026-12-04',-2,'',''),
		('m-unbound','d-unbound','memory','Unbound','','','active','2026-12-04',-1,'','')`))

	dated, err := s.CountDatedKnowledge(ctx, "2026-12-04")
	must(t, err)
	heat, err := s.MemoryHeatmap(ctx, "2026-12-04", "2026-12-05")
	must(t, err)
	if dated != 3 || heat["2026-12-04"] != 3 {
		t.Fatalf("CountDatedKnowledge=%d MemoryHeatmap=%d, want both 3 (active + stale + common, excluding superseded and unbound)", dated, heat["2026-12-04"])
	}
	must(t, s.CheckHotQueryPlans(ctx, "d", "parent"))
}

func TestProjectAliasConflictAndCanonicalization(t *testing.T) {
	s := openTestUnified(t)
	ctx := t.Context()

	base := t.TempDir()
	realDir := filepath.Join(base, "real-repo")
	subDir := filepath.Join(realDir, "packages", "web")
	must(t, os.MkdirAll(subDir, 0o700))
	symlinkDir := filepath.Join(base, "repo-link")
	must(t, os.Symlink(realDir, symlinkDir))

	// Create first active project via symlinked path; stored alias is canonicalized.
	must(t, s.UpsertProject(ctx, Project{
		ID: "proj-a", DatasetID: "ds-a", Name: "Repo A", Aliases: []string{symlinkDir, realDir},
	}))
	projA, err := s.GetProject(ctx, "proj-a")
	must(t, err)
	wantCanon := CanonicalWorkspacePath(realDir)
	if len(projA.Aliases) != 1 || projA.Aliases[0] != wantCanon {
		t.Fatalf("canonical deduplicated aliases = %v, want [%q]", projA.Aliases, wantCanon)
	}

	// Exact duplicate canonical path across distinct active projects must fail with ErrConflict.
	for _, dupPath := range []string{realDir, symlinkDir, realDir + "/"} {
		err := s.UpsertProject(ctx, Project{
			ID: "proj-b", DatasetID: "ds-b", Name: "Repo B", Aliases: []string{dupPath},
		})
		if !errors.Is(err, ErrConflict) {
			t.Fatalf("UpsertProject duplicate %q = %v, want ErrConflict", dupPath, err)
		}
		err = s.CreateProjectWithACL(ctx, Project{
			ID: "proj-b", DatasetID: "ds-b", Name: "Repo B", Aliases: []string{dupPath},
		}, nil, false)
		if !errors.Is(err, ErrConflict) {
			t.Fatalf("CreateProjectWithACL duplicate %q = %v, want ErrConflict", dupPath, err)
		}
	}

	// Updating the same project with its own path succeeds.
	must(t, s.UpsertProject(ctx, Project{
		ID: "proj-a", DatasetID: "ds-a", Name: "Repo A Renamed", Aliases: []string{symlinkDir},
	}))

	// Legacy SQL-seeded root_path on an active project also blocks duplicate binding.
	legacyDir := filepath.Join(base, "legacy-root")
	must(t, os.Mkdir(legacyDir, 0o700))
	legacyLink := filepath.Join(base, "legacy-link")
	must(t, os.Symlink(legacyDir, legacyLink))
	must(t, execSQL(ctx, s.Writer(), `INSERT INTO projects(dataset_id,id,kind,name,root_path,aliases_json,status,created_at,updated_at)
		VALUES('ds-legacy','proj-legacy','project','Legacy',?,'[]','active','','')`, legacyLink))
	if err := s.UpsertProject(ctx, Project{
		ID: "proj-dup-legacy", DatasetID: "ds-dup-legacy", Name: "Dup Legacy", Aliases: []string{legacyDir},
	}); !errors.Is(err, ErrConflict) {
		t.Fatalf("duplicate against legacy root_path = %v, want ErrConflict", err)
	}

	// Nested parent/child directories (monorepo root vs sub-package) are allowed,
	// and deepest-ancestor matching selects the more specific child project.
	must(t, s.UpsertProject(ctx, Project{
		ID: "proj-sub", DatasetID: "ds-sub", Name: "Web Package", Aliases: []string{subDir},
	}))
	nestedLeaf := filepath.Join(symlinkDir, "packages", "web", "src")
	gotChild, err := s.MatchProjectByPath(ctx, nestedLeaf)
	must(t, err)
	if gotChild.ID != "proj-sub" {
		t.Fatalf("nested leaf resolved to %q, want proj-sub", gotChild.ID)
	}
	siblingLeaf := filepath.Join(symlinkDir, "scripts", "ci")
	gotParent, err := s.MatchProjectByPath(ctx, siblingLeaf)
	must(t, err)
	if gotParent.ID != "proj-a" {
		t.Fatalf("sibling leaf resolved to %q, want proj-a", gotParent.ID)
	}

	// After unbinding proj-a, another active project may claim its path.
	must(t, s.DeleteProject(ctx, "proj-a"))
	must(t, s.UpsertProject(ctx, Project{
		ID: "proj-rebound", DatasetID: "ds-rebound", Name: "Rebound", Aliases: []string{realDir},
	}))
}

func TestProjectAliasesMalformedJSONFailsClosed(t *testing.T) {
	s := openTestUnified(t)
	ctx := t.Context()

	base := t.TempDir()
	otherDir := filepath.Join(base, "other")
	must(t, os.MkdirAll(otherDir, 0o700))

	// SQLite CHECK(json_type(aliases_json)='array') allows non-string array elements such as [123].
	must(t, execSQL(ctx, s.Writer(), `INSERT INTO projects(dataset_id,id,kind,name,root_path,aliases_json,status,created_at,updated_at)
		VALUES('ds-bad','proj-bad','project','Bad Aliases','','[123]','active','','')`))

	if err := s.CheckProjectAliasConflict(ctx, "proj-new", []string{otherDir}); err == nil || !strings.Contains(err.Error(), "decode project aliases") {
		t.Fatalf("CheckProjectAliasConflict with malformed aliases_json = %v, want decode project aliases error", err)
	}
	if err := s.UpsertProject(ctx, Project{
		ID: "proj-new", DatasetID: "ds-new", Name: "New", Aliases: []string{otherDir},
	}); err == nil || !strings.Contains(err.Error(), "decode project aliases") {
		t.Fatalf("UpsertProject with malformed aliases_json = %v, want decode project aliases error", err)
	}
	if _, err := s.MatchProjectByPath(ctx, otherDir); err == nil || !strings.Contains(err.Error(), "decode project aliases") {
		t.Fatalf("MatchProjectByPath with malformed aliases_json = %v, want decode project aliases error", err)
	}
}

func TestEnsureProtectedProfileDataset(t *testing.T) {
	s := openTestUnified(t)
	ctx := t.Context()

	ds, err := s.EnsureProtectedProfileDataset(ctx)
	must(t, err)
	if ds != DefaultProfileDatasetID {
		t.Fatalf("dataset_id = %q, want %q", ds, DefaultProfileDatasetID)
	}
	// Idempotent second call returns the same dataset.
	again, err := s.EnsureProtectedProfileDataset(ctx)
	must(t, err)
	if again != ds {
		t.Fatalf("second EnsureProtectedProfileDataset = %q, want %q", again, ds)
	}
	var kind, status string
	var protected, autoCapture int
	must(t, s.Reader().QueryRowContext(ctx,
		`SELECT kind, status, is_protected, auto_capture FROM projects WHERE dataset_id=?`, ds).
		Scan(&kind, &status, &protected, &autoCapture))
	if kind != "profile" || status != "active" || protected != 1 || autoCapture != 0 {
		t.Fatalf("profile project row = kind:%q status:%q protected:%d auto_capture:%d", kind, status, protected, autoCapture)
	}
	// Protected profile dataset must never surface in user-facing ListProjects.
	projects, err := s.ListProjects(ctx)
	must(t, err)
	if len(projects) != 0 {
		t.Fatalf("ListProjects leaked protected profile dataset: %+v", projects)
	}

	// Reuses a legacy protected project row when one is already present.
	legacy := openTestUnified(t)
	must(t, legacy.UpsertProject(ctx, Project{
		ID: "legacy-profiles", Name: "Profiles", DatasetID: "custom-prof-ds", DatasetName: "ml-user-profiles",
	}))
	gotLegacy, err := legacy.EnsureProtectedProfileDataset(ctx)
	must(t, err)
	if gotLegacy != "custom-prof-ds" {
		t.Fatalf("legacy protected dataset = %q, want custom-prof-ds", gotLegacy)
	}
}
