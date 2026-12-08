package domain

import (
	"context"
	"database/sql"
	"errors"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func openTestUnified(t *testing.T) *UnifiedStore {
	t.Helper()
	s, err := OpenUnifiedStore(filepath.Join(t.TempDir(), "store.sqlite3"))
	must(t, err)
	t.Cleanup(func() { must(t, s.Close()) })
	return s
}

func TestUnifiedStoreRejectsHistoricalDatabasesWithoutWrites(t *testing.T) {
	type fileState struct {
		mode    fs.FileMode
		mtime   time.Time
		content string
	}
	snapshot := func(t *testing.T, root string) map[string]fileState {
		t.Helper()
		files := make(map[string]fileState)
		must(t, filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			info, err := entry.Info()
			if err != nil {
				return err
			}
			state := fileState{mode: info.Mode(), mtime: info.ModTime()}
			if !entry.IsDir() {
				data, err := os.ReadFile(path)
				if err != nil {
					return err
				}
				state.content = string(data)
			}
			files[path] = state
			return nil
		}))
		return files
	}
	assertRejected := func(t *testing.T, root, path string) {
		t.Helper()
		before := snapshot(t, root)
		unified, err := IsUnifiedDatabase(t.Context(), path)
		if unified || err != nil && !errors.Is(err, ErrConflict) {
			t.Errorf("unexpected version probe result: unified=%v err=%v", unified, err)
		}
		store, err := OpenUnifiedStore(path)
		if store != nil {
			must(t, store.Close())
		}
		if !errors.Is(err, ErrConflict) {
			t.Errorf("OpenUnifiedStore error = %v, want ErrConflict", err)
		}
		if after := snapshot(t, root); !maps.Equal(before, after) {
			t.Error("store contents, permissions, or modification times changed after rejected probes")
		}
	}
	t.Run("historical roots", func(t *testing.T) {
		root := t.TempDir()
		t.Setenv("HOME", root)
		for _, location := range []string{".memlane/library", ".local/daily/official-store"} {
			historical := filepath.Join(root, location)
			must(t, os.MkdirAll(historical, 0o700))
			assertRejected(t, root, filepath.Join(historical, "child", "memlane.sqlite3"))
		}
	})
	for _, marker := range []string{
		"cognee_db", "cache.db", "system/databases/cognee_db", "system/databases/cache.db",
		"cognee.lancedb", "cognee_graph_kuzu",
	} {
		t.Run(marker, func(t *testing.T) {
			root := t.TempDir()
			path := filepath.Join(root, marker)
			must(t, os.MkdirAll(filepath.Dir(path), 0o700))
			must(t, os.WriteFile(path, []byte("historical content"), 0o644))
			assertRejected(t, root, filepath.Join(root, "memlane.sqlite3"))
		})
	}
	for name, ddl := range map[string]string{
		"unversioned": "CREATE TABLE historical (id INTEGER)",
		"v29":         "PRAGMA user_version=29",
		"v32":         "PRAGMA user_version=32",
	} {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			path := filepath.Join(root, "memlane.sqlite3")
			db, err := sql.Open("sqlite", path)
			must(t, err)
			retirementExec(t, db, ddl)
			must(t, db.Close())
			assertRejected(t, root, path)
		})
	}
	t.Run("version in a WAL without shared memory", func(t *testing.T) {
		source := filepath.Join(t.TempDir(), "memlane.sqlite3")
		db, err := sql.Open("sqlite", source)
		must(t, err)
		t.Cleanup(func() { must(t, db.Close()) })
		retirementExec(t, db, "PRAGMA journal_mode=WAL; PRAGMA user_version=29")
		root := t.TempDir()
		path := filepath.Join(root, "memlane.sqlite3")
		for _, suffix := range []string{"", "-wal"} {
			data, err := os.ReadFile(source + suffix)
			must(t, err)
			must(t, os.WriteFile(path+suffix, data, 0o644))
		}
		assertRejected(t, root, path)
	})
}

func TestUnifiedStoreReopensV30WithHistoricalCapturePhase(t *testing.T) {
	path := filepath.Join(t.TempDir(), "memlane.sqlite3")
	must(t, os.WriteFile(path, nil, 0o600))
	store, err := OpenUnifiedStore(path)
	must(t, err)
	must(t, store.UpsertProject(t.Context(), Project{ID: "p", DatasetID: "d", Name: "Project"}, 0))
	_, err = store.InsertMessage(t.Context(), UnifiedMessage{
		DatasetID: "d", ProjectID: "p", SessionID: "s", Kind: "capture_qa",
		CapturePhase: "historical_unknown", ArchiveState: "available",
		EventAt: NowUTCMicro(), PayloadJSON: "{}",
	})
	must(t, err)
	must(t, store.Close())

	store, err = OpenUnifiedStore(path)
	must(t, err)
	t.Cleanup(func() { must(t, store.Close()) })
	var phase string
	must(t, store.Reader().QueryRowContext(t.Context(),
		"SELECT capture_phase FROM messages WHERE session_id='s'").Scan(&phase))
	if phase != "historical_unknown" {
		t.Fatalf("reopened capture phase = %q", phase)
	}
}

func TestUnifiedDDL(t *testing.T) {
	s := openTestUnified(t)
	db := s.Reader()
	for _, tc := range []struct {
		query string
		want  int
	}{
		{"PRAGMA user_version", 31},
		{"PRAGMA foreign_keys", 1},
		{"PRAGMA journal_size_limit", 4194304},
		{"SELECT count(*) FROM pragma_table_list WHERE schema='main' AND type='table' AND name NOT LIKE 'sqlite_%'", 9},
		{"SELECT count(*) FROM pragma_table_list WHERE schema='main' AND type='virtual' AND name='search_fts'", 1},
		{"SELECT count(*) FROM sqlite_schema WHERE type IN ('view','trigger')", 0},
		{"SELECT count(*) FROM sqlite_schema WHERE type='index' AND sql IS NOT NULL", 28},
	} {
		var got int
		must(t, db.QueryRow(tc.query).Scan(&got))
		if got != tc.want {
			t.Errorf("%s: got %d want %d", tc.query, got, tc.want)
		}
	}
	first, err := db.Conn(t.Context())
	must(t, err)
	defer first.Close()
	second, err := db.Conn(t.Context())
	must(t, err)
	defer second.Close()
	var fk int
	must(t, second.QueryRowContext(t.Context(), "PRAGMA foreign_keys").Scan(&fk))
	if fk != 1 {
		t.Fatal("second reader has foreign keys disabled")
	}
	if _, err := second.ExecContext(t.Context(), "DELETE FROM projects"); err == nil {
		t.Fatal("reader accepted a write")
	}
}

func TestUnifiedConstraints(t *testing.T) {
	s := openTestUnified(t)
	db := s.Writer()
	retirementExec(t, db, `
INSERT INTO projects(dataset_id,id,kind,name,created_at,updated_at) VALUES ('a','a','project','a','',''),('b','b','project','b','','');
INSERT INTO memories(id,dataset_id,kind,title,content,content_hash,created_at,updated_at) VALUES ('m','a','memory','title','','','','');
INSERT INTO model_profiles(profile_id,revision,digest,mode,is_active,created_at) VALUES('primary',1,'d','provider',1,'');
`)
	for _, tc := range []struct{ name, sql string }{
		{"delete project with history", `DELETE FROM projects WHERE dataset_id='a'`},
		{"second active model", `INSERT INTO model_profiles(profile_id,revision,digest,mode,is_active,created_at) VALUES('next',1,'d','provider',1,'')`},
		{"cross dataset chunk", `INSERT INTO search_chunks(dataset_id,source_kind,memory_id,updated_at) VALUES('b','memory','m','')`},
		{"retired entity chunk kind", `INSERT INTO search_chunks(dataset_id,source_kind,memory_id,updated_at) VALUES('a','entity','m','')`},
		{"retired tool_graph_job ops kind", `INSERT INTO ops_records(id,kind,created_at,updated_at) VALUES('tg','tool_graph_job','','')`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := db.Exec(tc.sql); err == nil {
				t.Fatal("invalid write accepted")
			}
		})
	}
	retirementExec(t, db, `INSERT INTO search_chunks(dataset_id,source_kind,memory_id,exact_tokens,updated_at) VALUES('a','memory','m','needle','')`)
	const checkFTS = "INSERT INTO search_fts(search_fts, rank) VALUES('integrity-check', 1)"
	if _, err := db.ExecContext(t.Context(), checkFTS); err == nil {
		t.Fatal("missing FTS row passed integrity check")
	}
	retirementExec(t, db, "INSERT INTO search_fts(search_fts) VALUES('rebuild')")
	retirementExec(t, db, checkFTS)
}

func TestUnifiedPagination(t *testing.T) {
	db := openTestUnified(t).Reader()
	for _, tc := range []struct{ index, query string }{
		{"idx_memories_project_date", `SELECT * FROM memories WHERE dataset_id='ds' AND lifecycle_state IN ('active','stale') AND kind IN ('memory','direct') AND (effective_date<'2026-01-01' OR (effective_date='2026-01-01' AND (sort_ts_desc_key,id)>(-10,'id'))) ORDER BY effective_date DESC,sort_ts_desc_key,id LIMIT 20`},
		{"idx_memories_project_recall", `SELECT * FROM memories WHERE dataset_id='ds' AND lifecycle_state IN ('active','stale') AND kind IN ('memory','direct') AND (recall_total<1 OR (recall_total=1 AND (effective_date<'2026-01-01' OR (effective_date='2026-01-01' AND id>'id')))) ORDER BY recall_total DESC,effective_date DESC,id LIMIT 20`},
		{"idx_memories_recent_all", `SELECT * FROM memories WHERE lifecycle_state IN ('active','stale') AND kind IN ('memory','direct','common') AND (effective_date<'2026-01-01' OR (effective_date='2026-01-01' AND (sort_ts_desc_key,dataset_id,id)>(-10,'ds','id'))) ORDER BY effective_date DESC,sort_ts_desc_key,dataset_id,id LIMIT 20`},
		{"idx_memories_recent_all", `SELECT effective_date,count(*) FROM memories WHERE lifecycle_state IN ('active','stale') AND kind IN ('memory','direct','common') AND effective_date BETWEEN '2025-01-01' AND '2026-01-01' GROUP BY effective_date ORDER BY effective_date DESC`},
		{"idx_memories_common_date", `SELECT * FROM memories WHERE dataset_id='ds' AND lifecycle_state IN ('active','stale') AND kind='common' AND (sort_ts_desc_key,id)>(-10,'id') ORDER BY sort_ts_desc_key,id LIMIT 20`},
		{"idx_memories_superseded", `SELECT id FROM memories WHERE dataset_id='ds' AND lifecycle_state='superseded' AND (sort_ts_desc_key,id)>(-10,'id') ORDER BY sort_ts_desc_key,id LIMIT 20`},
		{"idx_sessions_top_level", `SELECT * FROM sessions WHERE dataset_id='ds' AND is_top_level=1 AND status<>'deleted' AND auxiliary_kind<>'codex_title' AND (sort_ts_desc_key,user_id,agent_id,session_id)>(-10,'u','a','s') ORDER BY sort_ts_desc_key,user_id,agent_id,session_id LIMIT 20`},
		{"idx_sessions_parent", `SELECT * FROM sessions WHERE dataset_id='ds' AND parent_session_id='parent' AND is_top_level=0 AND status<>'deleted' AND auxiliary_kind<>'codex_title' AND (sort_ts_desc_key,user_id,agent_id,session_id)>(-10,'u','a','s') ORDER BY sort_ts_desc_key,user_id,agent_id,session_id LIMIT 20`},
	} {
		t.Run(tc.index, func(t *testing.T) {
			var matched bool
			for _, r := range retirementSnapshot(t, db, "EXPLAIN QUERY PLAN "+tc.query) {
				detail := r[3].(string)
				if strings.Contains(detail, "TEMP B-TREE") {
					t.Errorf("temporary sort: %s", detail)
				}
				matched = matched || strings.Contains(detail, tc.index)
			}
			if !matched {
				t.Fatal("expected index missing")
			}
		})
	}
}

func TestWriteCoordinatorCancellationAndConcurrency(t *testing.T) {
	s := openTestUnified(t)
	retirementExec(t, s.Writer(), "CREATE TABLE counter(n INTEGER); INSERT INTO counter VALUES(0)")
	entered, release := make(chan struct{}), make(chan struct{})
	result := make(chan error, 1)
	go func() {
		result <- s.WriteTx(t.Context(), func(*sql.Tx) error { close(entered); <-release; return nil })
	}()
	<-entered
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Millisecond)
	defer cancel()
	err := s.WriteTx(ctx, func(*sql.Tx) error { return errors.New("cancelled waiter ran") })
	close(release)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("waiting returned %v", err)
	}
	must(t, <-result)
	const workers = 32
	var wg sync.WaitGroup
	for range workers {
		wg.Go(func() {
			if err := s.WriteTx(t.Context(), func(tx *sql.Tx) error {
				var n int
				if err := tx.QueryRow("SELECT n FROM counter").Scan(&n); err != nil {
					return err
				}
				return execSQL(t.Context(), tx, "UPDATE counter SET n=?", n+1)
			}); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	var n int
	must(t, s.Reader().QueryRow("SELECT n FROM counter").Scan(&n))
	if n != workers {
		t.Fatalf("committed %d of %d writes", n, workers)
	}
}

func TestMigrateV30ToV31LosslessAndDropsGraphTables(t *testing.T) {
	ctx := t.Context()
	root := filepath.Join(t.TempDir(), "v30-store")
	must(t, os.MkdirAll(root, 0o700))
	path := filepath.Join(root, "memlane.sqlite3")

	rawDB, err := sql.Open("sqlite", path)
	must(t, err)
	const v30DDL = `
PRAGMA foreign_keys = ON;
CREATE TABLE projects (
    dataset_id TEXT PRIMARY KEY,
    id TEXT NOT NULL,
    kind TEXT NOT NULL CHECK(kind IN ('project','common','profile','code')),
    name TEXT NOT NULL,
    dataset_name TEXT NOT NULL DEFAULT '',
    code_dataset_id TEXT NOT NULL DEFAULT '',
    root_path TEXT NOT NULL DEFAULT '',
    aliases_json TEXT NOT NULL DEFAULT '[]' CHECK(json_type(aliases_json)='array'),
    is_protected INTEGER NOT NULL DEFAULT 0 CHECK(is_protected IN (0,1)),
    status TEXT NOT NULL DEFAULT 'active' CHECK(status IN ('active','unbound','disabled','removing')),
    auto_capture INTEGER NOT NULL DEFAULT 1 CHECK(auto_capture IN (0,1)),
    auto_capture_version INTEGER NOT NULL DEFAULT 0,
    auto_capture_updated_at TEXT NOT NULL DEFAULT '',
    auto_capture_reason TEXT NOT NULL DEFAULT '',
    auto_capture_actor TEXT NOT NULL DEFAULT '',
    tool_graph_json TEXT NOT NULL DEFAULT '{}' CHECK(json_type(tool_graph_json)='object'),
    conflict_last_reviewed_seq INTEGER NOT NULL DEFAULT 0,
    conflict_dirty INTEGER NOT NULL DEFAULT 0 CHECK(conflict_dirty IN (0,1)),
    conflict_state_json TEXT NOT NULL DEFAULT '{}' CHECK(json_type(conflict_state_json)='object'),
    config_json TEXT NOT NULL DEFAULT '{}' CHECK(json_type(config_json)='object'),
    catalog_version TEXT NOT NULL DEFAULT '1',
    deleted_at TEXT NOT NULL DEFAULT '',
    created_at TEXT NOT NULL,
    updated_at TEXT NOT NULL
);
CREATE UNIQUE INDEX idx_projects_active_id ON projects(id) WHERE status <> 'unbound';

CREATE TABLE agents (
    id TEXT PRIMARY KEY, kind TEXT NOT NULL DEFAULT '', name TEXT NOT NULL,
    principal_id TEXT NOT NULL DEFAULT '', key_file TEXT NOT NULL DEFAULT '',
    control_token_file TEXT NOT NULL DEFAULT '',
    default_access TEXT NOT NULL DEFAULT 'none' CHECK(default_access IN ('none','read','maintain')),
    host_profile TEXT NOT NULL DEFAULT '', host_profile_fingerprint TEXT NOT NULL DEFAULT '',
    capabilities_json TEXT NOT NULL DEFAULT '{}' CHECK(json_valid(capabilities_json)),
    entrypoints_json TEXT NOT NULL DEFAULT '{}' CHECK(json_valid(entrypoints_json)),
    installation_json TEXT NOT NULL DEFAULT '{}' CHECK(json_valid(installation_json)),
    archived INTEGER NOT NULL DEFAULT 0 CHECK(archived IN (0,1)),
    retired_at TEXT NOT NULL DEFAULT '',
    extra_json TEXT NOT NULL DEFAULT '{}' CHECK(json_type(extra_json)='object'),
    last_seen_at TEXT NOT NULL DEFAULT '', created_at TEXT NOT NULL, updated_at TEXT NOT NULL
);
CREATE INDEX idx_agents_principal ON agents(principal_id) WHERE principal_id <> '';

CREATE TABLE acl_overrides (
    target_kind TEXT NOT NULL CHECK(target_kind IN ('project','common')),
    target_id TEXT NOT NULL,
    agent_id TEXT NOT NULL REFERENCES agents(id) ON DELETE CASCADE,
    access TEXT NULL CHECK(access IS NULL OR access IN ('none','read','maintain')),
    capture INTEGER NULL CHECK(capture IS NULL OR capture IN (0,1)),
    auto_process INTEGER NULL CHECK(auto_process IS NULL OR auto_process IN (0,1)),
    created_at TEXT NOT NULL, updated_at TEXT NOT NULL,
    PRIMARY KEY (target_kind, target_id, agent_id)
);

CREATE TABLE model_profiles (
    profile_id TEXT NOT NULL, revision INTEGER NOT NULL, digest TEXT NOT NULL,
    name TEXT NOT NULL DEFAULT '',
    mode TEXT NOT NULL CHECK(mode IN ('provider','local','in_session','agent_bridge')),
    provider TEXT NOT NULL DEFAULT '', endpoint TEXT NOT NULL DEFAULT '',
    model TEXT NOT NULL DEFAULT '', credential_ref TEXT NOT NULL DEFAULT '',
    credential_version INTEGER NOT NULL DEFAULT 0, bridge_kind TEXT NOT NULL DEFAULT '',
    bridge_provider TEXT NOT NULL DEFAULT '', agent_model_mode TEXT NOT NULL DEFAULT '',
    reasoning_effort TEXT NOT NULL DEFAULT '', temperature REAL,
    max_output_tokens INTEGER, max_concurrent_requests INTEGER,
    is_active INTEGER NOT NULL DEFAULT 0 CHECK(is_active IN (0,1)),
    is_next INTEGER NOT NULL DEFAULT 0 CHECK(is_next IN (0,1)),
    removed INTEGER NOT NULL DEFAULT 0 CHECK(removed IN (0,1)),
    removed_at TEXT NOT NULL DEFAULT '',
    validation_status TEXT NOT NULL DEFAULT 'unvalidated' CHECK(validation_status IN ('unvalidated','running','passed','failed','result_unknown')),
    validation_json TEXT NOT NULL DEFAULT '{}' CHECK(json_type(validation_json)='object'),
    created_at TEXT NOT NULL, PRIMARY KEY (profile_id, revision)
);
CREATE UNIQUE INDEX idx_model_profiles_single_active ON model_profiles(is_active) WHERE is_active = 1 AND removed = 0;
CREATE UNIQUE INDEX idx_model_profiles_single_next ON model_profiles(is_next) WHERE is_next = 1 AND removed = 0;
CREATE INDEX idx_model_profiles_digest ON model_profiles(digest);

CREATE TABLE sessions (
    dataset_id TEXT NOT NULL REFERENCES projects(dataset_id) ON DELETE RESTRICT,
    session_id TEXT NOT NULL, agent_id TEXT NOT NULL DEFAULT '', user_id TEXT NOT NULL DEFAULT '',
    project_id TEXT NOT NULL DEFAULT '', parent_session_id TEXT NOT NULL DEFAULT '',
    root_session_id TEXT NOT NULL DEFAULT '', subagent_role TEXT NOT NULL DEFAULT '',
    nesting_depth INTEGER NOT NULL DEFAULT 0,
    is_top_level INTEGER NOT NULL DEFAULT 1 CHECK(is_top_level IN (0,1)),
    child_count INTEGER NOT NULL DEFAULT 0, title TEXT NOT NULL DEFAULT '',
    title_priority INTEGER NOT NULL DEFAULT 2, title_event_at TEXT NOT NULL DEFAULT '',
    title_row_id INTEGER NOT NULL DEFAULT 0, auxiliary_kind TEXT NOT NULL DEFAULT '',
    status TEXT NOT NULL DEFAULT 'active' CHECK(status IN ('active','ended','archived','deleted')),
    archive_msg_count INTEGER NOT NULL DEFAULT 0, qa_count INTEGER NOT NULL DEFAULT 0,
    trace_count INTEGER NOT NULL DEFAULT 0, started_at TEXT NOT NULL DEFAULT '',
    last_activity_at TEXT NOT NULL DEFAULT '', sort_ts_desc_key INTEGER NOT NULL DEFAULT 0,
    cache_cleanup_state TEXT NOT NULL DEFAULT '' CHECK(cache_cleanup_state IN ('','pending','complete','needs_review')),
    updated_at TEXT NOT NULL,
    PRIMARY KEY (dataset_id, session_id, agent_id, user_id)
);
CREATE INDEX idx_sessions_top_level ON sessions(dataset_id, sort_ts_desc_key ASC, user_id ASC, agent_id ASC, session_id ASC) WHERE is_top_level = 1 AND status <> 'deleted' AND auxiliary_kind <> 'codex_title';
CREATE INDEX idx_sessions_parent ON sessions(dataset_id, parent_session_id, sort_ts_desc_key ASC, user_id ASC, agent_id ASC, session_id ASC) WHERE is_top_level = 0 AND status <> 'deleted' AND auxiliary_kind <> 'codex_title';

CREATE TABLE messages (
    row_id INTEGER PRIMARY KEY AUTOINCREMENT,
    task_id TEXT NULL, entry_id TEXT NOT NULL DEFAULT '',
    capture_key TEXT NOT NULL DEFAULT '', native_idem_key TEXT NOT NULL DEFAULT '',
    dataset_id TEXT NOT NULL, project_id TEXT NOT NULL, session_id TEXT NOT NULL,
    agent_id TEXT NOT NULL DEFAULT '', user_id TEXT NOT NULL DEFAULT '',
    kind TEXT NOT NULL CHECK(kind IN ('capture_qa','capture_trace','document','session_end')),
    delivery_purpose TEXT NOT NULL DEFAULT 'qa' CHECK(delivery_purpose IN ('qa','tool_evidence','archive_only','direct_memory','document','in_session_pending')),
    archive_state TEXT NOT NULL DEFAULT 'available' CHECK(archive_state IN ('','available','legacy_missing','deleted')),
    auxiliary_kind TEXT NOT NULL DEFAULT '',
    capture_phase TEXT NOT NULL DEFAULT 'pending' CHECK(capture_phase IN ('pending','claimed','saved','failed','cancelled_project_removed','historical_unknown')),
    extract_phase TEXT NOT NULL DEFAULT 'not_required' CHECK(extract_phase IN ('awaiting_capture','not_required','debouncing','queued','claimed','dispatched','engine_waiting','engine_started','retry_backoff','succeeded','reviewed_empty','evidence_rejected','in_session_waiting','in_session_committed','in_session_failed','paused_config_error','failed_permanent','cancelled_project_removed','historical_unknown')),
    session_end_phase TEXT NOT NULL DEFAULT '' CHECK(session_end_phase IN ('','not_required','debouncing','queued','claimed','dispatched','engine_waiting','engine_started','retry_backoff','succeeded','reviewed_empty','evidence_rejected','paused_config_error','failed_permanent','cancelled_project_removed','historical_unknown')),
    extract_result_unknown INTEGER NOT NULL DEFAULT 0 CHECK(extract_result_unknown IN (0,1)),
    extract_batch_id TEXT NOT NULL DEFAULT '', extract_attempt_id TEXT NOT NULL DEFAULT '',
    extract_ready_at TEXT NOT NULL DEFAULT '',
    payload_json TEXT NOT NULL CHECK(json_valid(payload_json)),
    meta_json TEXT NOT NULL DEFAULT '{}' CHECK(json_type(meta_json)='object'),
    event_at TEXT NOT NULL, updated_at TEXT NOT NULL,
    UNIQUE(dataset_id, row_id)
);

CREATE TABLE memories (
    id TEXT PRIMARY KEY,
    dataset_id TEXT NOT NULL REFERENCES projects(dataset_id) ON DELETE RESTRICT,
    kind TEXT NOT NULL CHECK(kind IN ('memory','common','direct','file','profile')),
    idempotency_key TEXT NOT NULL DEFAULT '', file_key TEXT NOT NULL DEFAULT '',
    lifecycle_state TEXT NOT NULL DEFAULT 'active' CHECK(lifecycle_state IN ('active','stale','superseded','deleted')),
    superseded_by_id TEXT NULL, category TEXT NOT NULL DEFAULT '',
    lesson_type TEXT NOT NULL DEFAULT '', state_key TEXT NOT NULL DEFAULT '',
    title TEXT NOT NULL, content TEXT NOT NULL, content_hash TEXT NOT NULL,
    session_id TEXT NOT NULL DEFAULT '', agent_id TEXT NOT NULL DEFAULT '',
    effective_date TEXT NOT NULL DEFAULT '', sort_ts_desc_key INTEGER NOT NULL DEFAULT 0,
    source_message_ids_json TEXT NOT NULL DEFAULT '[]' CHECK(json_type(source_message_ids_json)='array'),
    source_phrases_json TEXT NOT NULL DEFAULT '[]' CHECK(json_type(source_phrases_json)='array'),
    search_terms_json TEXT NOT NULL DEFAULT '[]' CHECK(json_type(search_terms_json)='array'),
    code_anchors_json TEXT NOT NULL DEFAULT '[]' CHECK(json_type(code_anchors_json)='array'),
    meta_json TEXT NOT NULL DEFAULT '{}' CHECK(json_type(meta_json)='object'),
    recall_total INTEGER NOT NULL DEFAULT 0, created_at TEXT NOT NULL, updated_at TEXT NOT NULL,
    UNIQUE(dataset_id, id),
    CHECK(superseded_by_id IS NULL OR superseded_by_id <> id),
    FOREIGN KEY(dataset_id, superseded_by_id) REFERENCES memories(dataset_id, id)
);

CREATE TABLE graph_entities (
    id TEXT PRIMARY KEY,
    dataset_id TEXT NOT NULL REFERENCES projects(dataset_id) ON DELETE RESTRICT,
    name TEXT NOT NULL, norm_name TEXT NOT NULL, entity_type TEXT NOT NULL DEFAULT 'concept',
    summary TEXT NOT NULL DEFAULT '', aliases_json TEXT NOT NULL DEFAULT '[]' CHECK(json_type(aliases_json)='array'),
    meta_json TEXT NOT NULL DEFAULT '{}' CHECK(json_type(meta_json)='object'),
    mention_count INTEGER NOT NULL DEFAULT 1, created_at TEXT NOT NULL, updated_at TEXT NOT NULL,
    UNIQUE(dataset_id, id), UNIQUE(dataset_id, entity_type, norm_name)
);
CREATE INDEX idx_graph_entities_dataset_name ON graph_entities(dataset_id, norm_name);

CREATE TABLE graph_edges (
    seq INTEGER PRIMARY KEY AUTOINCREMENT,
    id TEXT NOT NULL UNIQUE,
    dataset_id TEXT NOT NULL REFERENCES projects(dataset_id) ON DELETE RESTRICT,
    src_id TEXT NOT NULL, dst_id TEXT NOT NULL, rel TEXT NOT NULL, norm_rel TEXT NOT NULL,
    fact_text TEXT NOT NULL, source_date TEXT NOT NULL DEFAULT '',
    superseded_by TEXT NULL, superseded_at TEXT NOT NULL DEFAULT '',
    sources_json TEXT NOT NULL DEFAULT '[]' CHECK(json_type(sources_json)='array'),
    confidence REAL NOT NULL DEFAULT 1.0,
    meta_json TEXT NOT NULL DEFAULT '{}' CHECK(json_type(meta_json)='object'),
    created_at TEXT NOT NULL, updated_at TEXT NOT NULL,
    UNIQUE(dataset_id, id), CHECK(src_id <> dst_id),
    CHECK(superseded_by IS NULL OR superseded_by <> id),
    FOREIGN KEY(dataset_id, src_id) REFERENCES graph_entities(dataset_id, id) ON DELETE CASCADE,
    FOREIGN KEY(dataset_id, dst_id) REFERENCES graph_entities(dataset_id, id) ON DELETE CASCADE,
    FOREIGN KEY(dataset_id, superseded_by) REFERENCES graph_edges(dataset_id, id)
);
CREATE UNIQUE INDEX idx_graph_edges_active_fact ON graph_edges(dataset_id, src_id, dst_id, rel, fact_text) WHERE superseded_by IS NULL;
CREATE INDEX idx_graph_edges_active_seq ON graph_edges(dataset_id, superseded_by, seq);
CREATE INDEX idx_graph_edges_src_dst ON graph_edges(dataset_id, src_id, dst_id);

CREATE TABLE search_chunks (
    chunk_rowid INTEGER PRIMARY KEY AUTOINCREMENT,
    dataset_id TEXT NOT NULL REFERENCES projects(dataset_id) ON DELETE RESTRICT,
    source_kind TEXT NOT NULL CHECK(source_kind IN ('memory','common','direct','file','qa','entity','edge')),
    memory_id TEXT NULL, message_row_id INTEGER NULL, entity_id TEXT NULL, edge_id TEXT NULL,
    ordinal INTEGER NOT NULL DEFAULT 0,
    lifecycle_state TEXT NOT NULL DEFAULT 'active' CHECK(lifecycle_state IN ('active','stale','superseded')),
    title TEXT NOT NULL DEFAULT '', heading_path TEXT NOT NULL DEFAULT '',
    content TEXT NOT NULL DEFAULT '', exact_tokens TEXT NOT NULL DEFAULT '',
    fts_tokens TEXT NOT NULL DEFAULT '', phrase_exact_tokens TEXT NOT NULL DEFAULT '',
    phrase_fts_tokens TEXT NOT NULL DEFAULT '', synonym_tokens TEXT NOT NULL DEFAULT '',
    content_hash TEXT NOT NULL DEFAULT '', updated_at TEXT NOT NULL,
    CHECK(((memory_id IS NOT NULL) + (message_row_id IS NOT NULL) + (entity_id IS NOT NULL) + (edge_id IS NOT NULL)) = 1),
    CHECK(
        (source_kind IN ('memory','common','direct','file') AND memory_id IS NOT NULL) OR
        (source_kind = 'qa' AND message_row_id IS NOT NULL) OR
        (source_kind = 'entity' AND entity_id IS NOT NULL) OR
        (source_kind = 'edge' AND edge_id IS NOT NULL)
    ),
    FOREIGN KEY(dataset_id, memory_id) REFERENCES memories(dataset_id, id) ON DELETE RESTRICT,
    FOREIGN KEY(dataset_id, message_row_id) REFERENCES messages(dataset_id, row_id) ON DELETE RESTRICT,
    FOREIGN KEY(dataset_id, entity_id) REFERENCES graph_entities(dataset_id, id) ON DELETE RESTRICT,
    FOREIGN KEY(dataset_id, edge_id) REFERENCES graph_edges(dataset_id, id) ON DELETE RESTRICT
);
CREATE INDEX idx_search_chunks_memory ON search_chunks(dataset_id, memory_id) WHERE memory_id IS NOT NULL;
CREATE INDEX idx_search_chunks_message ON search_chunks(dataset_id, message_row_id) WHERE message_row_id IS NOT NULL;
CREATE INDEX idx_search_chunks_graph ON search_chunks(dataset_id, source_kind, entity_id, edge_id) WHERE entity_id IS NOT NULL OR edge_id IS NOT NULL;

CREATE VIRTUAL TABLE search_fts USING fts5(
    exact_tokens, fts_tokens, title, heading_path, phrase_exact_tokens, phrase_fts_tokens, synonym_tokens,
    content='search_chunks', content_rowid='chunk_rowid', tokenize='unicode61 tokenchars ''_.-:/'''
);

CREATE TABLE ops_records (
    id TEXT PRIMARY KEY,
    kind TEXT NOT NULL CHECK(kind IN (
        'app_config','extract_attempt','extract_group_run',
        'recall_event','recall_stat','recall_count',
        'session_binding','removed_owner','removed_binding','key_evidence',
        'doc_redirect','filter_event','discovered_workspace','user_profile',
        'profile_attempt','tool_graph_job','file_scan_run','legacy_history',
        'model_validation','model_handoff','model_receipt','migration_quarantine'
    )),
    scope_id TEXT NOT NULL DEFAULT '', subject_id TEXT NOT NULL DEFAULT '',
    ref_id TEXT NOT NULL DEFAULT '',
    status TEXT NOT NULL DEFAULT '' CHECK(status IN (
        '','active','pending','running','staged','linked','dismissed',
        'passed','committed','applied','succeeded','partial_failed',
        'failed','rejected_conflict','result_unknown','interrupted',
        'cancelled','aborted_unbind','archived'
    )),
    error_code TEXT NOT NULL DEFAULT '', attempt_count INTEGER NOT NULL DEFAULT 0,
    schema_ver INTEGER NOT NULL DEFAULT 1,
    payload_json TEXT NOT NULL DEFAULT '{}' CHECK(json_type(payload_json)='object'),
    created_at TEXT NOT NULL, updated_at TEXT NOT NULL,
    CHECK(kind <> 'removed_binding' OR (scope_id <> '' AND subject_id <> '' AND ref_id <> '')),
    CHECK(kind <> 'model_receipt' OR (subject_id = '' AND ((scope_id = 'generation' AND ref_id <> '') OR (scope_id = 'generation_source' AND ref_id = 'source'))))
);
CREATE UNIQUE INDEX idx_ops_records_identity ON ops_records(kind, scope_id, subject_id, ref_id) WHERE ref_id <> '';
CREATE UNIQUE INDEX idx_ops_records_group_committed ON ops_records(scope_id, ref_id) WHERE kind = 'extract_group_run' AND status = 'committed';
CREATE INDEX idx_ops_records_kind_created ON ops_records(kind, created_at DESC, id);
CREATE INDEX idx_ops_records_scope_kind ON ops_records(scope_id, kind, status, updated_at DESC) WHERE scope_id <> '';

INSERT INTO projects(dataset_id,id,kind,name,tool_graph_json,created_at,updated_at)
VALUES('ds-1','proj-1','project','Demo','{"enabled":false,"changed_at":"2026-01-02T00:00:00Z"}','2026-01-01T00:00:00Z','2026-01-02T00:00:00Z');
INSERT INTO sessions(dataset_id,session_id,project_id,title,updated_at)
VALUES('ds-1','sess-1','proj-1','Session 1','2026-01-02T00:00:00Z');
INSERT INTO messages(row_id,dataset_id,project_id,session_id,kind,payload_json,event_at,updated_at)
VALUES(42,'ds-1','proj-1','sess-1','capture_qa','{"content":"qa body"}','2026-01-02T00:00:00Z','2026-01-02T00:00:00Z');
INSERT INTO messages(row_id,dataset_id,project_id,session_id,kind,delivery_purpose,capture_phase,extract_phase,extract_result_unknown,extract_ready_at,extract_attempt_id,extract_batch_id,payload_json,meta_json,event_at,updated_at)
VALUES
  (43,'ds-1','proj-1','sess-1','capture_trace','tool_evidence','saved','queued',0,'2026-01-02T00:01:00Z','att-1','batch-1','{"extract_mode":"tool_graph"}','{"extract_mode":"tool_graph","tool_graph":{"job":"j1"},"keep":"yes"}','2026-01-02T00:00:01Z','2026-01-02T00:00:01Z'),
  (44,'ds-1','proj-1','sess-1','capture_trace','tool_evidence','saved','dispatched',1,'2026-01-02T00:02:00Z','att-2','batch-2','{}','{"tool_graph":{"job":"j2"}}','2026-01-02T00:00:02Z','2026-01-02T00:00:02Z'),
  (45,'ds-1','proj-1','sess-1','capture_trace','archive_only','saved','queued',0,'2026-01-02T00:03:00Z','att-3','batch-3','{}','{"extract_mode":"tool_graph"}','2026-01-02T00:00:03Z','2026-01-02T00:00:03Z'),
  (46,'ds-1','proj-1','sess-1','document','document','saved','queued',1,'2026-01-02T00:04:00Z','att-4','batch-4','{"extract_mode":"tool_graph"}','{"extract_mode":"tool_graph","tool_graph":{"job":"j4"}}','2026-01-02T00:00:04Z','2026-01-02T00:00:04Z');
INSERT INTO memories(id,dataset_id,kind,title,content,content_hash,meta_json,created_at,updated_at)
VALUES('mem-1','ds-1','memory','Strict Hook Policy','Hook relevance details','hash-1','{"doc_name":"keep-me","graph_entity_ids":["e1"],"graph_entity_hash":"gh1"}','2026-01-02T00:00:00Z','2026-01-02T00:00:00Z');
INSERT INTO graph_entities(id,dataset_id,name,norm_name,created_at,updated_at)
VALUES('e1','ds-1','Entity1','entity1','2026-01-02T00:00:00Z','2026-01-02T00:00:00Z'),
      ('e2','ds-1','Entity2','entity2','2026-01-02T00:00:00Z','2026-01-02T00:00:00Z');
INSERT INTO graph_edges(id,dataset_id,src_id,dst_id,rel,norm_rel,fact_text,created_at,updated_at)
VALUES('edge-1','ds-1','e1','e2','uses','uses','Entity1 uses Entity2','2026-01-02T00:00:00Z','2026-01-02T00:00:00Z');
INSERT INTO search_chunks(chunk_rowid,dataset_id,source_kind,memory_id,title,exact_tokens,fts_tokens,updated_at)
VALUES(101,'ds-1','memory','mem-1','Strict Hook Policy','strict_hook_relevance','strict hook policy','2026-01-02T00:00:00Z');
INSERT INTO search_chunks(chunk_rowid,dataset_id,source_kind,message_row_id,title,exact_tokens,fts_tokens,updated_at)
VALUES(202,'ds-1','qa',42,'QA Session','qa_needle_token','qa needle token','2026-01-02T00:00:00Z');
INSERT INTO search_chunks(chunk_rowid,dataset_id,source_kind,entity_id,title,exact_tokens,fts_tokens,updated_at)
VALUES(303,'ds-1','entity','e1','Entity1','graph_only_entity','graph only entity','2026-01-02T00:00:00Z');
INSERT INTO search_chunks(chunk_rowid,dataset_id,source_kind,edge_id,title,exact_tokens,fts_tokens,updated_at)
VALUES(404,'ds-1','edge','edge-1','Edge1','graph_only_edge','graph only edge','2026-01-02T00:00:00Z');
INSERT INTO search_fts(search_fts) VALUES('rebuild');
INSERT INTO ops_records(id,kind,scope_id,subject_id,ref_id,status,payload_json,created_at,updated_at)
VALUES('config:defaults','app_config','global','','global_defaults','active','{"access":"maintain","tool_graph":{"enabled":false,"changed_at":"2026-01-01T00:00:00Z"}}','2026-01-01T00:00:00Z','2026-01-01T00:00:00Z'),
      ('tool-graph:["control","op1"]','tool_graph_job','ds-1','control','op1','succeeded','{"legacy_status":"completed"}','2026-01-02T00:00:00Z','2026-01-02T00:00:00Z'),
      ('fe-1','filter_event','','','','committed','{"project_id":"proj-1"}','2026-01-02T00:00:00Z','2026-01-02T00:00:00Z');
PRAGMA user_version = 30;
`
	retirementExec(t, rawDB, v30DDL)
	must(t, rawDB.Close())

	// Pre-upgrade v30 store must be recognized as valid native unified store.
	isUnified, err := IsUnifiedDatabase(ctx, path)
	must(t, err)
	if !isUnified {
		t.Fatal("IsUnifiedDatabase returned false for valid v30 store")
	}
	must(t, ValidateStorePath(ctx, root, ""))

	// OpenUnifiedStore must atomically migrate v30 -> v31.
	store, err := OpenUnifiedStore(path)
	must(t, err)
	t.Cleanup(func() { must(t, store.Close()) })

	var userVer int
	must(t, store.Reader().QueryRowContext(ctx, "PRAGMA user_version").Scan(&userVer))
	if userVer != 31 {
		t.Fatalf("user_version = %d, want 31", userVer)
	}

	// Graph tables must be gone.
	var graphTables int
	must(t, store.Reader().QueryRowContext(ctx,
		"SELECT count(*) FROM sqlite_schema WHERE name IN ('graph_entities','graph_edges')").Scan(&graphTables))
	if graphTables != 0 {
		t.Fatalf("graph tables still present: %d", graphTables)
	}

	// Verify projects.tool_evidence_json preserved boolean setting.
	proj, err := store.GetProject(ctx, "proj-1")
	must(t, err)
	if enabled := ParseToolEvidenceEnabled(proj.ToolEvidenceJSON); enabled == nil || *enabled {
		t.Fatalf("project ToolEvidenceJSON = %q, want enabled=false", proj.ToolEvidenceJSON)
	}

	// Verify app_config $.tool_graph migrated to $.tool_evidence as JSON object.
	defs, err := store.GetRegistryDefaults(ctx)
	must(t, err)
	if enabled := ParseToolEvidenceEnabled(defs.ToolEvidenceJSON); enabled == nil || *enabled {
		t.Fatalf("defaults ToolEvidenceJSON = %q, want enabled=false", defs.ToolEvidenceJSON)
	}
	var oldToolGraphType sql.NullString
	must(t, store.Reader().QueryRowContext(ctx,
		"SELECT json_type(payload_json, '$.tool_graph') FROM ops_records WHERE id='config:defaults'").Scan(&oldToolGraphType))
	if oldToolGraphType.Valid {
		t.Fatalf("legacy $.tool_graph still present with type %q", oldToolGraphType.String)
	}

	// Verify tool_graph_job deleted and non-graph ops_records preserved.
	var toolGraphJobs, filterEvents int
	must(t, store.Reader().QueryRowContext(ctx, "SELECT count(*) FROM ops_records WHERE kind='tool_graph_job'").Scan(&toolGraphJobs))
	must(t, store.Reader().QueryRowContext(ctx, "SELECT count(*) FROM ops_records WHERE kind='filter_event'").Scan(&filterEvents))
	if toolGraphJobs != 0 || filterEvents != 1 {
		t.Fatalf("ops_records counts: tool_graph_job=%d filter_event=%d, want 0 and 1", toolGraphJobs, filterEvents)
	}
	if _, err := store.Writer().ExecContext(ctx,
		`INSERT INTO ops_records(id,kind,created_at,updated_at) VALUES('bad-tg','tool_graph_job','','')`); err == nil {
		t.Fatal("v31 ops_records accepted retired tool_graph_job kind")
	}

	// Verify memories.meta_json stripped graph keys while keeping other keys.
	var docName string
	var graphKeys int
	must(t, store.Reader().QueryRowContext(ctx, `SELECT coalesce(json_extract(meta_json,'$.doc_name'),''),
		(json_type(meta_json,'$.graph_entity_ids') IS NOT NULL) + (json_type(meta_json,'$.graph_entity_hash') IS NOT NULL)
		FROM memories WHERE id='mem-1'`).Scan(&docName, &graphKeys))
	if docName != "keep-me" || graphKeys != 0 {
		t.Fatalf("memories.meta_json doc_name=%q graphKeys=%d, want keep-me and 0", docName, graphKeys)
	}

	// Verify search_chunks kept memory(101) and qa(202) with original rowids, dropped entity(303) and edge(404).
	var chunkCount int
	must(t, store.Reader().QueryRowContext(ctx, "SELECT count(*) FROM search_chunks").Scan(&chunkCount))
	if chunkCount != 2 {
		t.Fatalf("search_chunks count = %d, want 2", chunkCount)
	}
	var memRowID, qaRowID int64
	must(t, store.Reader().QueryRowContext(ctx, "SELECT rowid FROM search_fts WHERE search_fts MATCH 'strict_hook_relevance'").Scan(&memRowID))
	must(t, store.Reader().QueryRowContext(ctx, "SELECT rowid FROM search_fts WHERE search_fts MATCH 'qa_needle_token'").Scan(&qaRowID))
	if memRowID != 101 || qaRowID != 202 {
		t.Fatalf("search_fts rowids = (%d, %d), want (101, 202)", memRowID, qaRowID)
	}
	var graphHits int
	must(t, store.Reader().QueryRowContext(ctx, "SELECT count(*) FROM search_fts WHERE search_fts MATCH 'graph_only_entity OR graph_only_edge'").Scan(&graphHits))
	if graphHits != 0 {
		t.Fatalf("retired graph chunks still in search_fts: %d", graphHits)
	}
	retirementExec(t, store.Writer(), "INSERT INTO search_fts(search_fts, rank) VALUES('integrity-check', 1)")

	// Verify legacy tool_graph messages (capture_trace queued/unknown/archive_only + document) were normalized.
	type msgCheck struct {
		rowID      int64
		wantPhase  string
		wantKeep   string
	}
	for _, tc := range []msgCheck{
		{rowID: 43, wantPhase: "reviewed_empty", wantKeep: "yes"},
		{rowID: 44, wantPhase: "reviewed_empty", wantKeep: ""},
		{rowID: 45, wantPhase: "not_required", wantKeep: ""},
		{rowID: 46, wantPhase: "not_required", wantKeep: ""},
	} {
		var phase, readyAt, attemptID, batchID, keep string
		var unknown, staleMeta int
		must(t, store.Reader().QueryRowContext(ctx, `SELECT extract_phase, extract_result_unknown, extract_ready_at,
			extract_attempt_id, extract_batch_id, coalesce(json_extract(meta_json,'$.keep'),''),
			(json_type(meta_json,'$.tool_graph') IS NOT NULL) + (coalesce(json_extract(meta_json,'$.extract_mode'),'')='tool_graph')
			FROM messages WHERE row_id=?`, tc.rowID).Scan(&phase, &unknown, &readyAt, &attemptID, &batchID, &keep, &staleMeta))
		if phase != tc.wantPhase || unknown != 0 || readyAt != "" || staleMeta != 0 || keep != tc.wantKeep {
			t.Fatalf("row %d after v30->v31: phase=%q unknown=%d readyAt=%q staleMeta=%d keep=%q",
				tc.rowID, phase, unknown, readyAt, staleMeta, keep)
		}
		if tc.rowID != 46 && (attemptID != "" || batchID != "") {
			t.Fatalf("capture_trace row %d kept attempt=%q batch=%q", tc.rowID, attemptID, batchID)
		}
	}

	// Verify PRAGMA foreign_key_check is clean.
	fkRows, err := store.Reader().QueryContext(ctx, "PRAGMA foreign_key_check")
	must(t, err)
	defer fkRows.Close()
	if fkRows.Next() {
		t.Fatal("PRAGMA foreign_key_check reported violations after v30->v31 migration")
	}

	// Verify v29 DB is still rejected with ErrConflict.
	v29Path := filepath.Join(t.TempDir(), "v29.sqlite3")
	v29DB, err := sql.Open("sqlite", v29Path)
	must(t, err)
	retirementExec(t, v29DB, "PRAGMA user_version = 29")
	must(t, v29DB.Close())
	if _, err := OpenUnifiedStore(v29Path); !errors.Is(err, ErrConflict) {
		t.Fatalf("v29 OpenUnifiedStore error = %v, want ErrConflict", err)
	}
}
