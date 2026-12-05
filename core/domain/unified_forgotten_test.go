package domain

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"strings"
	"testing"
)

func TestForgottenCoveringPageAndRestore(t *testing.T) {
	ctx := t.Context()
	store, err := OpenUnifiedStore(filepath.Join(t.TempDir(), "memlane.sqlite3"))
	must(t, err)
	defer store.Close()
	must(t, store.UpsertProject(ctx, Project{ID: "project", DatasetID: "ds", Name: "Project"}, 0))
	must(t, store.WriteTx(ctx, func(tx *sql.Tx) error {
		return execSQL(ctx, tx, `INSERT INTO memories(id,dataset_id,kind,lifecycle_state,superseded_by_id,lesson_type,state_key,title,content,content_hash,recall_total,created_at,updated_at)
 VALUES('b','ds','memory','stale',NULL,'state','other','B','','hash',3,'',''),
 ('c','ds','memory','active',NULL,'state','same','C','','hash',4,'',''),
 ('x','ds','memory','superseded','b','state','other','X','','hash',0,'',''),
 ('a','ds','memory','superseded','x','state','same','A','','hash',1,'','');
 UPDATE memories SET meta_json=json_object('anchor_stale',json_object('reason','blob_changed')) WHERE id='a';
 INSERT INTO ops_records(id,kind,scope_id,subject_id,ref_id,status,payload_json,created_at,updated_at)
 VALUES('redirect','doc_redirect','ds','known-alias','redirect','active','{"target_dataset_id":"ds","target_doc_id":"x"}','','');`)
	}))
	for _, extra := range []string{"", " AND (sort_ts_desc_key,id)>(0,'a')"} {
		plan, err := store.Reader().QueryContext(ctx, "EXPLAIN QUERY PLAN "+forgottenPageSQL+extra+" ORDER BY sort_ts_desc_key,id LIMIT 2", "ds")
		must(t, err)
		covering := false
		for plan.Next() {
			var id, parent, unused int
			var detail string
			must(t, plan.Scan(&id, &parent, &unused, &detail))
			if strings.Contains(detail, "TEMP B-TREE") {
				t.Fatal("forgotten page sorts in a temporary B-tree")
			}
			covering = covering || strings.Contains(detail, "COVERING INDEX idx_memories_superseded")
		}
		must(t, plan.Err())
		must(t, plan.Close())
		if !covering {
			t.Fatal("forgotten page did not use its covering index")
		}
	}
	page, err := store.ListForgottenMemories(ctx, "ds", 1, nil)
	must(t, err)
	if len(page) != 1 || page[0].ID != "a" || page[0].SupersededBy != "x" {
		t.Fatalf("wrong first page: %+v", page)
	}
	page, err = store.ListForgottenMemories(ctx, "ds", 2, &page[0].ForgottenCursor)
	must(t, err)
	if len(page) != 1 || page[0].ID != "x" {
		t.Fatalf("wrong second page: %+v", page)
	}
	failure := errors.New("index failure")
	callback := func(_ context.Context, _ *sql.Tx, dataset, id string, losers []string) error {
		if dataset != "ds" || id != "a" || strings.Join(losers, ",") != "b,c" {
			t.Fatalf("wrong synchronization scope: %s %s %v", dataset, id, losers)
		}
		return failure
	}
	if err := store.RestoreForgottenMemory(ctx, "ds", "a", callback); !errors.Is(err, failure) {
		t.Fatalf("callback failure was not propagated: %v", err)
	}
	var state string
	must(t, store.Reader().QueryRowContext(ctx, "SELECT lifecycle_state FROM memories WHERE id='b'").Scan(&state))
	if state != "stale" {
		t.Fatal("callback failure did not roll back lifecycle changes")
	}
	failure = nil
	must(t, store.RestoreForgottenMemory(ctx, "ds", "a", callback))
	var total int
	var last string
	var anchorStale sql.NullString
	must(t, store.Reader().QueryRowContext(ctx, "SELECT lifecycle_state,recall_total,json_type(meta_json,'$.anchor_stale') FROM memories WHERE id='a'").Scan(&state, &total, &anchorStale))
	must(t, store.Reader().QueryRowContext(ctx, "SELECT json_extract(payload_json,'$.target_doc_id') FROM ops_records WHERE subject_id='known-alias'").Scan(&last))
	if state != "active" || total != 8 || last != "a" || anchorStale.Valid {
		t.Fatalf("restore state=%s total=%d redirect=%s anchor_stale=%v", state, total, last, anchorStale)
	}
}
