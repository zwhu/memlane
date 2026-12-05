package domain

import (
	"database/sql"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/zwhu/memlane/core/domain/legacymigrate"
	"github.com/zwhu/memlane/kit/daemon"
)

func seedV30Sources(t *testing.T, domainVersion, nativeVersion int, populate bool) string {
	t.Helper()
	root := t.TempDir()
	t.Cleanup(func() {
		entries, _ := os.ReadDir(filepath.Join(root, "backups"))
		for _, entry := range entries {
			if entry.IsDir() {
				must(t, os.Chmod(filepath.Join(root, "backups", entry.Name()), 0o700))
			}
		}
	})
	s, err := legacymigrate.OpenV29ForTest(filepath.Join(root, v30DomainName))
	must(t, err)
	if domainVersion < 29 {
		must(t, transact(t.Context(), s, nil, func(tx *sql.Tx) error {
			if domainVersion >= 27 {
				return restoreV27FileReadObjects(t, tx, domainVersion)
			}
			return legacymigrate.PublishVersion(t.Context(), tx, domainVersion, NowUTCNS())
		}))
	}
	if populate {
		retirementExec(t, s, "INSERT INTO registry(record_kind,id,name,dataset_id) VALUES('project','p','Project','ds')")
		retirementExec(t, s, `
INSERT INTO registry(record_kind,id,name,principal_id) VALUES('agent','agent','Agent','hook-user');
INSERT INTO registry(record_kind,target_kind,target_id,agent_id,access,capture,auto_process) VALUES('acl','project','p','agent','read',NULL,0);
INSERT INTO conversation(record_kind,id,capture_key,project_id,dataset_id,session_id,agent_id,user_id,kind,archive_state,event_at,entry_id,status,payload_json,archive_cleanup_state)
VALUES ('message','task','key','p','ds','live','agent','hook-user','capture_qa','available','2026-12-01T02:00:00.000900Z','raw','succeeded','{"content":{"question":"example"},"engine_user_id":"native-user"}',''),
 ('message','erased','','p','ds','dead','agent','hook-user','capture_qa','deleted','2026-12-01T02:00:00Z','dead-raw','succeeded','{"content":{"question":"erased"}}','pending'),
 ('message','unknown','','p','ds','unknown','agent','hook-user','capture_qa','available','2026-12-01T02:00:00Z','unknown-raw','unconfirmed','{}',''),
 ('message','child','','p','ds','child','agent','hook-user','capture_trace','available','2026-12-01T02:00:00.000901Z','','succeeded','{}','');
UPDATE conversation SET archive_parent_id='live' WHERE id='child';
UPDATE conversation SET extract_work_phase='engine_started',extract_attempt_id='attempt' WHERE id IN ('task','unknown');
INSERT INTO catalog(record_kind,dataset_id,project_id,doc_id,effective_date,total_hits,auto_hits,explicit_hits,has_recall)
VALUES ('document','ds','p','doc','2026-12-02',7,5,2,1);
`)
	}
	must(t, s.Close())
	n, err := openPrivateSQLite(filepath.Join(root, v30NativeName), true)
	must(t, err)
	for _, name := range []string{"schema.sql", "session_work.sql"} {
		data, err := os.ReadFile(filepath.Join("..", "engine", "native", "legacyupgrade", name))
		must(t, err)
		retirementExec(t, n, string(data))
	}
	retirementExec(t, n, fmt.Sprintf("PRAGMA user_version=%d", nativeVersion))
	if populate {
		retirementExec(t, n, `
INSERT INTO datasets(id,name,created_at) VALUES('ds','Data','2026-12-01T02:00:00Z');
INSERT INTO documents(id,dataset_id,kind,title,content,content_hash,effective_date,created_at,updated_at)
VALUES('doc','ds','memory','Example','body','hash','2026-12-01','2026-12-01T02:00:00Z','2026-12-01T02:00:00.000900Z');
INSERT INTO raw_entries(id,dataset_id,session_id,agent_id,user_id,kind,idempotency_key,content_hash,payload_json,created_at)
VALUES('raw','ds','live','agent','native-user','qa',memlane_v30_tuple('agent','ds','key'),'h','{}','2026-12-01T02:00:00Z'),
 ('dead-raw','ds','dead','agent','','qa','dead','h','{"erased":true}','2026-12-01T02:00:00Z'),
 ('unknown-raw','ds','unknown','agent','','qa','unknown','h','{}','2026-12-01T02:00:00Z');
INSERT INTO session_extract_work(work_key,dataset_id,input_version,raw_versions_json,references_json,glossary,groups_json)
 VALUES('work','ds','v','[{"id":"raw"},{"id":"unknown-raw"}]','["document:doc"]','','[{},{}]');
INSERT INTO chunks(dataset_id,raw_entry_id,kind,text,fts_tokens,content_hash,created_at)
VALUES ('ds','raw','qa','live phrase','live','h',''),('ds','dead-raw','qa','erased','erased','h',''),('ds','unknown-raw','qa','unknown','unknown','h','');
INSERT INTO entities(id,dataset_id,name,norm_name,updated_at) VALUES('a','ds','A','a',''),('b','ds','B','b','');
INSERT INTO edges(id,dataset_id,src_id,dst_id,rel,fact_text,created_at) VALUES('edge','ds','a','b','r','fact',''),('edge-stale','ds','a','b','r','stale fact','');
INSERT INTO edge_sources(dataset_id,edge_id,document_id,content_hash) VALUES('ds','edge','doc','hash'),('ds','edge','doc','stale'),('ds','edge-stale','doc','wrong');
`)
	}
	must(t, n.Close())
	return root
}

func TestMigrateV30Samples(t *testing.T) {
	for _, versions := range [][2]int{{27, 7}, {28, 8}, {29, 8}} {
		t.Run(fmt.Sprint(versions), func(t *testing.T) {
			root := seedV30Sources(t, versions[0], versions[1], true)
			before, err := InspectV30(t.Context(), root, false)
			must(t, err)
			if before.DomainVersion != versions[0] || before.NativeVersion == nil || *before.NativeVersion != versions[1] {
				t.Fatalf("inspect returned unexpected source versions: %+v", before)
			}
			report, err := MigrateV30(t.Context(), root)
			must(t, err)
			if report.DomainVersion != versions[0] || report.NativeVersion != versions[1] || report.FilteredGraphSources != 2 || report.QuarantinedRawEntries != 2 || report.DiscardedStagedGroups != 2 {
				t.Fatalf("unexpected migration counters: versions %d/%d sources %d raw %d", report.DomainVersion, report.NativeVersion, report.FilteredGraphSources, report.QuarantinedRawEntries)
			}
			path := filepath.Join(root, v30DomainName)
			must(t, VerifyUnifiedMigration(t.Context(), path, report))
			after, err := InspectV30(t.Context(), root, true)
			must(t, err)
			if after.DomainVersion != UnifiedSchemaVersion || len(after.Checks) != 3 {
				t.Fatalf("inspect returned unexpected verification: %+v", after)
			}
			db, err := openUnifiedReader(path)
			must(t, err)
			defer db.Close()
			retirementEqual(t, [][]any{{"{}", int64(0)}, {"{}", int64(1)}}, retirementSnapshot(t, db, "SELECT payload_json,extract_result_unknown FROM messages WHERE task_id IN ('erased','unknown') ORDER BY task_id"))
			retirementEqual(t, [][]any{{"2026-12-02", int64(7)}}, retirementSnapshot(t, db, "SELECT effective_date,recall_total FROM memories"))
			retirementEqual(t, [][]any{{"live phrase"}}, retirementSnapshot(t, db, "SELECT content FROM search_chunks WHERE source_kind='qa'"))
			retirementEqual(t, [][]any{{"hash"}}, retirementSnapshot(t, db, "SELECT json_extract(sources_json,'$[0].content_hash') FROM graph_edges"))
			retirementEqual(t, [][]any{{"hook-user", "native-user", "queued", ""}, {"hook-user", nil, "engine_started", "attempt"}},
				retirementSnapshot(t, db, `SELECT user_id,json_extract(meta_json,'$.engine_user_id'),extract_phase,extract_attempt_id FROM messages WHERE task_id IN ('task','unknown') ORDER BY task_id`))
			retirementEqual(t, [][]any{{"child", int64(0), "live"}, {"live", int64(1), "live"}},
				retirementSnapshot(t, db, "SELECT session_id,is_top_level,root_session_id FROM sessions WHERE session_id IN ('child','live') ORDER BY session_id"))
			retirementEqual(t, [][]any{{"edge-stale", "no_current_evidence"}},
				retirementSnapshot(t, db, "SELECT ref_id,error_code FROM ops_records WHERE subject_id='edges'"))

			again, err := MigrateV30(t.Context(), root)
			must(t, err)
			if !again.AlreadyMigrated {
				t.Fatal("second run was not idempotent")
			}
		})
	}
}

func TestMigrateV30Interrupted(t *testing.T) {
	for _, stage := range []string{"before-checkpoint", "after-checkpoint", "before-rename", "after-rename"} {
		t.Run(stage, func(t *testing.T) {
			root := seedV30Sources(t, 29, 8, false)
			child := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestMigrateV30CrashProcess$")
			child.Env = append(os.Environ(), "MEMLANE_V30_TEST_ROOT="+root, "MEMLANE_V30_TEST_STAGE="+stage)
			output, err := child.CombinedOutput()
			var exit *exec.ExitError
			if !errors.As(err, &exit) || exit.ExitCode() != 86 {
				t.Fatalf("migration process did not stop at requested boundary: %v\n%s", err, output)
			}
			path := filepath.Join(root, v30DomainName)
			if stage == "after-rename" {
				if shared, err := OpenUnifiedStore(path); err == nil {
					shared.Close()
					t.Fatal("unpublished database accepted writes")
				}
				before, err := v30Identity(path)
				must(t, err)
				if old, err := legacymigrate.OpenV29ForTest(path); err == nil {
					old.Close()
					t.Fatal("old domain opener accepted v30")
				}
				must(t, checkV30Identity(path, before))
				_, err = os.Stat(filepath.Join(root, v30NativeName))
				must(t, err)
			}
			report, err := MigrateV30(t.Context(), root)
			must(t, err)
			if report.AlreadyMigrated {
				t.Fatal("recovery of the first migration reported an already migrated store")
			}
			must(t, VerifyUnifiedMigration(t.Context(), path, report))
			if _, err := os.Stat(filepath.Join(root, v30NativeName)); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("source Native not retired: %v", err)
			}
			for _, name := range []string{v30DomainName, v30NativeName} {
				file, err := os.Stat(filepath.Join(root, report.BackupDir, name))
				must(t, err)
				if file.Mode().Perm() != 0o444 {
					t.Fatal("backup is not read-only")
				}
			}
		})
	}
}

func TestMigrateV30CrashProcess(t *testing.T) {
	root := os.Getenv("MEMLANE_V30_TEST_ROOT")
	if root == "" {
		return
	}
	stage := os.Getenv("MEMLANE_V30_TEST_STAGE")
	_, err := migrateV30(t.Context(), root, func(boundary string) error {
		if boundary == stage {
			os.Exit(86)
		}
		return nil
	})
	t.Fatalf("missed crash boundary: %v", err)
}

func TestMigrateV30LockAndRollback(t *testing.T) {
	for _, versions := range [][2]int{{27, 7}, {29, 8}} {
		t.Run(fmt.Sprint(versions), func(t *testing.T) {
			testMigrateV30LockAndRollback(t, versions[0], versions[1])
		})
	}
}

func testMigrateV30LockAndRollback(t *testing.T, domainVersion, nativeVersion int) {
	t.Helper()
	root := seedV30Sources(t, domainVersion, nativeVersion, false)
	lock, err := daemon.AcquireOwner(root)
	must(t, err)
	if _, err := MigrateV30(t.Context(), root); !errors.Is(err, daemon.ErrOwnerLocked) {
		t.Fatalf("owned store was not refused: %v", err)
	}
	must(t, lock.Release())
	stop := errors.New("stop after publication")
	_, err = migrateV30(t.Context(), root, func(stage string) error {
		if stage == "after-rename" {
			return stop
		}
		return nil
	})
	if !errors.Is(err, stop) {
		t.Fatalf("missing interruption: %v", err)
	}
	j, err := loadV30Journal(filepath.Join(root, v30JournalName))
	must(t, err)
	delete(j.Report.Tables, "memories")
	must(t, writeV30JSON(root, v30JournalName, j))
	if _, err := MigrateV30(t.Context(), root); err == nil {
		t.Fatal("inconsistent manifest accepted")
	}
	version, err := readStoreVersion(t.Context(), filepath.Join(root, v30DomainName))
	must(t, err)
	if version != domainVersion {
		t.Fatalf("Domain source was not restored: %d", version)
	}
	version, err = nativeV30SourceVersion(t.Context(), filepath.Join(root, v30NativeName))
	must(t, err)
	if version != nativeVersion {
		t.Fatalf("Native source was not restored: %d", version)
	}
	if _, err := os.Stat(filepath.Join(root, v30JournalName)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("rollback journal still present: %v", err)
	}
}

func TestMigrateV30EarlierDomain(t *testing.T) {
	root := seedV30Sources(t, 25, 7, false)
	report, err := MigrateV30(t.Context(), root)
	must(t, err)
	if report.DomainVersion != 25 || report.NativeVersion != 7 {
		t.Fatal("migration lost the input version")
	}
	must(t, VerifyUnifiedMigration(t.Context(), filepath.Join(root, v30DomainName), report))
}

func TestMigrateV30UnpublishedDomain(t *testing.T) {
	root := seedV30Sources(t, 29, 7, true)
	path := filepath.Join(root, v30DomainName)
	must(t, os.Remove(path))
	db, err := OpenPrivateSQLite(path)
	must(t, err)
	retirementExec(t, db, `
CREATE TABLE schema_meta(singleton INTEGER PRIMARY KEY, schema_version INTEGER, created_at TEXT, updated_at TEXT);
INSERT INTO schema_meta VALUES(1,7,'2026-12-01T00:00:00Z','2026-12-01T00:00:00Z');
`)
	must(t, db.Close())

	before, err := InspectV30(t.Context(), root, false)
	must(t, err)
	if before.DomainVersion != 7 {
		t.Fatalf("inspect returned domain version %d, want 7", before.DomainVersion)
	}
	report, err := MigrateV30(t.Context(), root)
	must(t, err)
	if report.DomainVersion != 7 || report.NativeVersion != 7 || report.Tables["memories"].Rows != 1 {
		t.Fatalf("unexpected v7 migration report: %+v", report)
	}
	must(t, VerifyUnifiedMigration(t.Context(), path, report))
}

func TestMigrateV30FutureVersions(t *testing.T) {
	for _, tc := range []struct {
		name    string
		version int
	}{{v30DomainName, 31}, {v30NativeName, 9}} {
		t.Run(tc.name, func(t *testing.T) {
			root := seedV30Sources(t, 29, 8, false)
			path := filepath.Join(root, tc.name)
			db, err := openMigrationSQLite(path, "rw")
			must(t, err)
			retirementExec(t, db, fmt.Sprintf("PRAGMA user_version=%d", tc.version))
			must(t, db.Close())
			before, err := v30Identity(path)
			must(t, err)
			if _, err := MigrateV30(t.Context(), root); err == nil {
				t.Fatal("future version accepted")
			}
			if tc.name == v30DomainName {
				if s, err := OpenUnifiedStore(path); err == nil {
					s.Close()
					t.Fatal("future unified version accepted")
				}
			}
			must(t, checkV30Identity(path, before))
		})
	}
}

func TestMigrateV30LegacyRowShapes(t *testing.T) {
	root := seedV30Sources(t, 29, 8, true)
	s, err := legacymigrate.OpenV29ForTest(filepath.Join(root, v30DomainName))
	must(t, err)
	retirementExec(t, s, `
UPDATE conversation SET payload_json=json_set(payload_json,'$.idempotency_key','explicit-key') WHERE id='task';
INSERT INTO registry(record_kind,target_kind,target_id,agent_id,access) VALUES ('acl','project','p','deleted-agent','read');
INSERT INTO operations(kind,namespace,operation_id,dataset_id,op_status,op_details_json)
VALUES ('tool_graph','control','shared','ds','pending',''),('tool_graph','service','shared','ds','pending',NULL);
INSERT INTO operations(kind,operation_id,dataset_id,op_status,user_id,instance_id)
VALUES ('profile_current','a','ds','applied','same-user','instance-a'),
       ('profile_current','b','ds','applied','same-user','instance-b');
`)
	must(t, s.Close())
	n, err := openPrivateSQLite(filepath.Join(root, v30NativeName), true)
	must(t, err)
	retirementExec(t, n, `
DELETE FROM chunks WHERE raw_entry_id<>'raw';
DELETE FROM raw_entries WHERE id<>'raw';
UPDATE raw_entries SET agent_id='',idempotency_key='explicit-key' WHERE id='raw';
INSERT INTO chunks(dataset_id,raw_entry_id,kind,chunk_index,text,fts_tokens,content_hash,created_at)
VALUES ('ds','raw','qa',1,'second phrase','second','h','');
INSERT INTO edges(id,dataset_id,src_id,dst_id,rel,fact_text,created_at)
VALUES ('edge-new','ds','a','b','r','fact','2026-12-02T00:00:00Z');
INSERT INTO edge_sources(dataset_id,edge_id,document_id,content_hash) VALUES ('ds','edge-new','doc','hash');
`)
	must(t, n.Close())

	report, err := MigrateV30(t.Context(), root)
	must(t, err)
	if report.QuarantinedRawEntries != 0 {
		t.Fatalf("quarantined %d valid raw entries", report.QuarantinedRawEntries)
	}
	db, err := openUnifiedReader(filepath.Join(root, v30DomainName))
	must(t, err)
	defer db.Close()
	retirementEqual(t, [][]any{{"raw", "agent", "explicit-key", "engine_started"}}, retirementSnapshot(t, db,
		"SELECT entry_id,agent_id,native_idem_key,extract_phase FROM messages WHERE task_id='task'"))
	retirementEqual(t, [][]any{{"live phrase"}, {"second phrase"}}, retirementSnapshot(t, db,
		"SELECT content FROM search_chunks WHERE source_kind='qa' ORDER BY ordinal"))
	retirementEqual(t, [][]any{{"control", "shared", "null"}, {"service", "shared", "null"}}, retirementSnapshot(t, db,
		"SELECT subject_id,ref_id,json_type(payload_json,'$.details') FROM ops_records WHERE kind='tool_graph_job' ORDER BY subject_id"))
	retirementEqual(t, [][]any{{"same-user", "current:instance-a"}, {"same-user", "current:instance-b"}}, retirementSnapshot(t, db,
		"SELECT subject_id,ref_id FROM ops_records WHERE kind='user_profile' ORDER BY ref_id"))
	retirementEqual(t, [][]any{{"agent"}}, retirementSnapshot(t, db, "SELECT agent_id FROM acl_overrides"))
	retirementEqual(t, [][]any{{"edge-new"}}, retirementSnapshot(t, db, "SELECT id FROM graph_edges"))
	retirementEqual(t, [][]any{{"edge"}, {"edge-stale"}}, retirementSnapshot(t, db,
		"SELECT ref_id FROM ops_records WHERE kind='migration_quarantine' AND subject_id='edges' ORDER BY ref_id"))
}

func TestMigrateV30RejectsHistoricalRoots(t *testing.T) {
	repo := t.TempDir()
	official := filepath.Join(repo, ".local", "daily", "official-store")
	nested := filepath.Join(official, "nested")
	must(t, os.MkdirAll(nested, 0o700))
	cognee := t.TempDir()
	must(t, os.Mkdir(filepath.Join(cognee, "cognee_db"), 0o700))
	t.Chdir(t.TempDir())

	for _, root := range []string{official, nested, cognee} {
		if _, err := MigrateV30(t.Context(), root); !errors.Is(err, ErrConflict) {
			t.Fatalf("expected historical directory rejection for %s, got %v", root, err)
		}
		if _, err := os.Stat(filepath.Join(root, ".service-owner")); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("historical directory touched before rejection: %v", err)
		}
	}
}
