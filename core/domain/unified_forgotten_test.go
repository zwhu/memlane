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

func TestGetForgottenMemory(t *testing.T) {
	ctx := t.Context()
	store, err := OpenUnifiedStore(filepath.Join(t.TempDir(), "memlane.sqlite3"))
	must(t, err)
	defer store.Close()

	must(t, store.UpsertProject(ctx, Project{ID: "p1", DatasetID: "ds1", Name: "Project 1"}))
	must(t, store.UpsertProject(ctx, Project{ID: "p2", DatasetID: "ds2", Name: "Project 2"}))
	must(t, store.WriteTx(ctx, func(tx *sql.Tx) error {
		return execSQL(ctx, tx, `INSERT INTO memories(
 id,dataset_id,kind,lifecycle_state,superseded_by_id,category,lesson_type,state_key,title,content,content_hash,effective_date,sort_ts_desc_key,created_at,updated_at
) VALUES
 ('new-1','ds1','memory','active',NULL,'architecture','state','k1','New Decision','new content','hash-new','2026-12-07',10,'2026-12-07T01:00:00Z','2026-12-07T02:00:00Z'),
 ('old-direct','ds1','memory','superseded','new-1','architecture','state','k1','Old Decision','# Old\nBody content','hash-old','2026-12-01',20,'2026-12-01T01:00:00Z','2026-12-05T03:00:00Z'),
 ('old-redirect','ds1','memory','superseded',NULL,'bugfix','pitfall','','Redirected Old','redirected body','hash-redir','2026-12-02',25,'2026-12-02T01:00:00Z','2026-12-05T04:00:00Z'),
 ('old-missing-target','ds1','memory','superseded',NULL,'ops','rule','','Orphan Redirect','orphan body','hash-orphan','2026-12-03',30,'2026-12-03T01:00:00Z','2026-12-05T05:00:00Z'),
 ('stale-1','ds1','memory','stale',NULL,'architecture','state','','Stale Mem','stale body','hash-stale','2026-12-04',35,'2026-12-04T01:00:00Z','2026-12-04T01:00:00Z'),
 ('deleted-1','ds1','memory','deleted',NULL,'architecture','state','','Deleted Mem','deleted body','hash-del','2026-12-04',40,'2026-12-04T01:00:00Z','2026-12-04T01:00:00Z'),
 ('other-ds-mem','ds2','memory','superseded',NULL,'architecture','state','','Other DS Old','other ds body','hash-other','2026-12-04',45,'2026-12-04T01:00:00Z','2026-12-04T01:00:00Z');
INSERT INTO ops_records(id,kind,scope_id,subject_id,ref_id,status,payload_json,created_at,updated_at) VALUES
 ('doc:redirect:1','doc_redirect','ds1','old-redirect','redirect','active','{"target_dataset_id":"ds1","target_doc_id":"new-1"}','2026-12-05T04:00:00Z','2026-12-05T04:00:00Z'),
 ('doc:redirect:2','doc_redirect','ds1','old-missing-target','redirect','active','{"target_dataset_id":"ds1","target_doc_id":"ghost-id"}','2026-12-05T05:00:00Z','2026-12-05T05:00:00Z');`)
	}))

	// 1. Direct superseded_by_id with full metadata & replacement title/content/state/date.
	detail, err := store.GetForgottenMemory(ctx, "ds1", "old-direct")
	must(t, err)
	wantContent := `# Old\nBody content`
	if detail.ID != "old-direct" || detail.DatasetID != "ds1" || detail.SortKey != 20 ||
		detail.Title != "Old Decision" || detail.Content != wantContent ||
		detail.MimeType != "text/markdown" || detail.ContentHash != "hash-old" ||
		detail.EffectiveDate != "2026-12-01" || detail.CreatedAt != "2026-12-01T01:00:00Z" ||
		detail.UpdatedAt != "2026-12-05T03:00:00Z" || detail.Category != "architecture" ||
		detail.LessonType != "state" || detail.SupersededBy != "new-1" ||
		detail.SupersededByTitle != "New Decision" || detail.SupersededByContent != "new content" ||
		detail.SupersededByState != "active" || detail.SupersededByDate != "2026-12-07" ||
		detail.BytesTotal != len(wantContent) ||
		detail.Truncated {
		t.Fatalf("unexpected detail: %+v", detail)
	}

	// 2. Fallback via ops_records(kind='doc_redirect') resolves id, title, content, state, and date.
	redir, err := store.GetForgottenMemory(ctx, "ds1", "old-redirect")
	must(t, err)
	if redir.SupersededBy != "new-1" || redir.SupersededByTitle != "New Decision" ||
		redir.SupersededByContent != "new content" || redir.SupersededByState != "active" ||
		redir.SupersededByDate != "2026-12-07" || redir.Content != "redirected body" {
		t.Fatalf("unexpected redirect detail: %+v", redir)
	}

	// 3. Missing replacement target marks state as missing and leaves replacement title/content empty without failing.
	orphan, err := store.GetForgottenMemory(ctx, "ds1", "old-missing-target")
	must(t, err)
	if orphan.SupersededBy != "ghost-id" || orphan.SupersededByTitle != "" ||
		orphan.SupersededByContent != "" || orphan.SupersededByState != "missing" ||
		orphan.Content != "orphan body" {
		t.Fatalf("unexpected orphan detail: %+v", orphan)
	}

	// 3b. Deleted replacement target marks state as deleted and never leaks deleted title/content.
	must(t, store.WriteTx(ctx, func(tx *sql.Tx) error {
		return execSQL(ctx, tx, `INSERT INTO memories(
 id,dataset_id,kind,lifecycle_state,superseded_by_id,category,lesson_type,state_key,title,content,content_hash,effective_date,sort_ts_desc_key,created_at,updated_at
) VALUES ('old-to-deleted','ds1','memory','superseded','deleted-1','ops','rule','','Old To Deleted','body','h-od','2026-12-03',32,'2026-12-03T01:00:00Z','2026-12-05T05:00:00Z')`)
	}))
	delTarget, err := store.GetForgottenMemory(ctx, "ds1", "old-to-deleted")
	must(t, err)
	if delTarget.SupersededBy != "deleted-1" || delTarget.SupersededByState != "deleted" ||
		delTarget.SupersededByTitle != "" || delTarget.SupersededByContent != "" {
		t.Fatalf("deleted replacement leaked title or content: %+v", delTarget)
	}

	// 4. Non-superseded states, unknown id, and cross-dataset queries return ErrNotFound.
	for _, tc := range []struct {
		name, ds, id string
	}{
		{"active", "ds1", "new-1"},
		{"stale", "ds1", "stale-1"},
		{"deleted", "ds1", "deleted-1"},
		{"missing", "ds1", "does-not-exist"},
		{"cross-dataset", "ds1", "other-ds-mem"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := store.GetForgottenMemory(ctx, tc.ds, tc.id); !errors.Is(err, ErrNotFound) {
				t.Fatalf("GetForgottenMemory(%q, %q) err = %v, want ErrNotFound", tc.ds, tc.id, err)
			}
		})
	}

	// 5. Empty arguments return ErrInvalidArgument.
	for _, tc := range []struct {
		name, ds, id string
	}{
		{"empty-ds", "", "old-direct"},
		{"empty-id", "ds1", ""},
		{"both-empty", "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := store.GetForgottenMemory(ctx, tc.ds, tc.id); !errors.Is(err, ErrInvalidArgument) {
				t.Fatalf("GetForgottenMemory(%q, %q) err = %v, want ErrInvalidArgument", tc.ds, tc.id, err)
			}
		})
	}
}

func TestRestoreForgottenMemoryTransfersAdoptionCounts(t *testing.T) {
	s := openUnifiedRepoTest(t)
	ctx := t.Context()
	must(t, execSQL(ctx, s.Writer(), `INSERT INTO memories(id,dataset_id,kind,title,content,content_hash,lifecycle_state,superseded_by_id,recall_total,meta_json,created_at,updated_at,sort_ts_desc_key)
		VALUES
		('old-v1','d','memory','Old v1','body','h1','superseded','new-v2',1,'{"recall_auto":1,"recall_rev":1,"recall_adopted_sessions":1,"recall_adopted_reads":1,"recall_adopted_edits":0,"last_adopted_at":"2026-12-10T01:00:00.000000Z"}','2026-12-10T00:00:00Z','2026-12-10T00:00:00Z',100),
		('new-v2','d','memory','New v2','body2','h2','active',NULL,3,'{"recall_auto":2,"recall_explicit":1,"recall_rev":3,"recall_adopted_sessions":2,"recall_adopted_reads":1,"recall_adopted_edits":2,"last_adopted_at":"2026-12-15T02:00:00.000000Z"}','2026-12-15T00:00:00Z','2026-12-15T00:00:00Z',50)`))

	must(t, s.RestoreForgottenMemory(ctx, "d", "old-v1", func(context.Context, *sql.Tx, string, string, []string) error { return nil }))

	winner, err := s.RecallCount(ctx, "d", "old-v1")
	must(t, err)
	if winner.TotalHits != 4 || winner.AdoptedSessions != 3 || winner.AdoptedReads != 2 || winner.AdoptedEdits != 2 || winner.LastAdoptedAt != "2026-12-15T02:00:00.000000Z" {
		t.Fatalf("winner recall/adoption not merged: %+v", winner)
	}
	loser, err := s.RecallCount(ctx, "d", "new-v2")
	must(t, err)
	if loser.TotalHits != 0 || loser.AdoptedSessions != 0 || loser.AdoptedReads != 0 || loser.AdoptedEdits != 0 || loser.LastAdoptedAt != "" {
		t.Fatalf("loser recall/adoption not cleared: %+v", loser)
	}
}
