package domain

import (
	"context"
	"database/sql"
	"errors"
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

func TestUnifiedDDL(t *testing.T) {
	s := openTestUnified(t)
	db := s.Reader()
	for _, tc := range []struct {
		query string
		want  int
	}{
		{"PRAGMA user_version", 30},
		{"PRAGMA foreign_keys", 1},
		{"PRAGMA journal_size_limit", 4194304},
		{"SELECT count(*) FROM pragma_table_list WHERE schema='main' AND type='table' AND name NOT LIKE 'sqlite_%'", 11},
		{"SELECT count(*) FROM pragma_table_list WHERE schema='main' AND type='virtual' AND name='search_fts'", 1},
		{"SELECT count(*) FROM sqlite_schema WHERE type IN ('view','trigger')", 0},
		{"SELECT count(*) FROM sqlite_schema WHERE type='index' AND sql IS NOT NULL", 33},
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
INSERT INTO graph_entities(id,dataset_id,name,norm_name,created_at,updated_at) VALUES ('a1','a','a1','a1','',''),('a2','a','a2','a2','',''),('b1','b','b1','b1','','');
INSERT INTO graph_edges(id,dataset_id,src_id,dst_id,rel,norm_rel,fact_text,created_at,updated_at) VALUES
 ('e','a','a1','a2','r','r','fact','',''),('e2','a','a1','a2','r','r','another fact','','');
INSERT INTO memories(id,dataset_id,kind,title,content,content_hash,created_at,updated_at) VALUES ('m','a','memory','title','','','','');
INSERT INTO model_profiles(profile_id,revision,digest,mode,is_active,created_at) VALUES('primary',1,'d','provider',1,'');
`)
	for _, tc := range []struct{ name, sql string }{
		{"cross dataset edge", `INSERT INTO graph_edges(id,dataset_id,src_id,dst_id,rel,norm_rel,fact_text,created_at,updated_at) VALUES('bad','a','a1','b1','r','r','fact','','')`},
		{"duplicate active fact", `INSERT INTO graph_edges(id,dataset_id,src_id,dst_id,rel,norm_rel,fact_text,created_at,updated_at) VALUES('bad','a','a1','a2','r','r','fact','','')`},
		{"delete project with history", `DELETE FROM projects WHERE dataset_id='a'`},
		{"second active model", `INSERT INTO model_profiles(profile_id,revision,digest,mode,is_active,created_at) VALUES('next',1,'d','provider',1,'')`},
		{"cross dataset chunk", `INSERT INTO search_chunks(dataset_id,source_kind,memory_id,updated_at) VALUES('b','memory','m','')`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := db.Exec(tc.sql); err == nil {
				t.Fatal("invalid write accepted")
			}
		})
	}
	retirementExec(t, db, "DELETE FROM graph_edges")
	retirementExec(t, db, `INSERT INTO search_chunks(dataset_id,source_kind,memory_id,exact_tokens,updated_at) VALUES('a','memory','m','needle','')`)
	if err := checkV30FTS(t.Context(), db); err == nil {
		t.Fatal("missing FTS row passed integrity check")
	}
	digests, err := unifiedDigests(t.Context(), db)
	must(t, err)
	var filename string
	must(t, db.QueryRow("SELECT file FROM pragma_database_list WHERE name='main'").Scan(&filename))
	if err := VerifyUnifiedMigration(t.Context(), filename, UnifiedMigrationReport{Tables: digests}); err == nil || !strings.Contains(err.Error(), "search_fts integrity") {
		t.Fatalf("read-only verification did not detect missing FTS row: %v", err)
	}
	retirementExec(t, db, "INSERT INTO search_fts(search_fts) VALUES('rebuild')")
	must(t, checkV30FTS(t.Context(), db))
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
