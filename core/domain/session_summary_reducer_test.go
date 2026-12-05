package domain

import (
	"database/sql"
	"path/filepath"
	"testing"
	"time"
)

func openUnifiedRepoTest(t *testing.T) *UnifiedStore {
	t.Helper()
	s, err := OpenUnifiedStore(filepath.Join(t.TempDir(), "test.sqlite3"))
	must(t, err)
	t.Cleanup(func() { must(t, s.Close()) })
	must(t, s.UpsertProject(t.Context(), Project{ID: "p", DatasetID: "d", Name: "Project"}, 0))
	return s
}

func TestSessionSummaryReducerArchiveTransitions(t *testing.T) {
	s := openUnifiedRepoTest(t)
	ctx := t.Context()
	const stamp = "2026-12-04T00:00:00.000900123Z"
	ts, err := time.Parse(time.RFC3339Nano, stamp)
	must(t, err)
	add := func(session, state, aux, title, parent string) int64 {
		t.Helper()
		row, err := s.InsertMessage(ctx, UnifiedMessage{DatasetID: "d", ProjectID: "p", SessionID: session, Kind: "capture_qa",
			ArchiveState: state, AuxiliaryKind: aux, EventAt: stamp, PayloadJSON: "{}", MetaJSON: `{"archive_title":"` + title + `","archive_parent_id":"` + parent + `"}`})
		must(t, err)
		return row
	}
	assert := func(session, title, root, status string, depth, children, count, qa int) {
		t.Helper()
		var gotTitle, gotRoot, gotStatus string
		var gotDepth, gotChildren, gotCount, gotQA, top int
		var key int64
		must(t, s.Reader().QueryRowContext(ctx, `SELECT title,root_session_id,status,nesting_depth,child_count,archive_msg_count,qa_count,is_top_level,sort_ts_desc_key FROM sessions WHERE dataset_id='d' AND session_id=?`, session).
			Scan(&gotTitle, &gotRoot, &gotStatus, &gotDepth, &gotChildren, &gotCount, &gotQA, &top, &key))
		if gotTitle != title || gotRoot != root || gotStatus != status || gotDepth != depth || gotChildren != children || gotCount != count || gotQA != qa ||
			(top == 1) != (depth == 0) || count > 0 && key != -ts.UnixNano() {
			t.Fatalf("%s: title=%q root=%q state=%s depth=%d children=%d archives=%d QA=%d top=%d sort=%d", session, gotTitle, gotRoot, gotStatus, gotDepth, gotChildren, gotCount, gotQA, top, key)
		}
	}
	aux := add("child", "available", "codex_summary", "Aux", "parent")
	assert("child", "Aux", "child", "archived", 0, 0, 1, 1)
	ordinary := add("child", "available", "", "Ordinary", "parent")
	add("child", "legacy_missing", "", "Missing", "parent")
	assert("child", "Ordinary", "child", "archived", 0, 0, 3, 2)
	parent := add("parent", "available", "", "Parent", "")
	assert("child", "Ordinary", "parent", "archived", 1, 0, 3, 2)
	assert("parent", "Parent", "parent", "archived", 0, 1, 1, 1)
	add("other", "available", "", "Other", "")
	update := func(query string, before, after string, args ...any) {
		t.Helper()
		must(t, s.WriteTx(ctx, func(tx *sql.Tx) error {
			if err := execSQL(ctx, tx, query, args...); err != nil {
				return err
			}
			return ApplyMessageArchiveDeltaTx(ctx, tx, SessionArchiveSubject{"d", before}, SessionArchiveSubject{"d", after})
		}))
	}
	update(`UPDATE messages SET session_id='moved',meta_json=json_remove(meta_json,'$.archive_parent_id') WHERE row_id=?`, "child", "moved", ordinary)
	assert("child", "Aux", "parent", "archived", 1, 0, 2, 1)
	assert("moved", "Ordinary", "moved", "archived", 0, 0, 1, 1)
	update(`UPDATE messages SET meta_json=json_set(meta_json,'$.archive_parent_id','other') WHERE session_id='child'`, "child", "child")
	assert("child", "Aux", "other", "archived", 1, 0, 2, 1)
	assert("parent", "Parent", "parent", "archived", 0, 0, 1, 1)
	assert("other", "Other", "other", "archived", 0, 1, 1, 1)
	update(`UPDATE messages SET archive_state='deleted' WHERE row_id=?`, "parent", "", parent)
	assert("parent", "", "parent", "deleted", 0, 0, 0, 0)
	update(`DELETE FROM messages WHERE row_id=?`, "child", "", aux)
	assert("child", "", "other", "archived", 1, 0, 1, 0)
	update(`DELETE FROM messages WHERE session_id='child'`, "child", "")
	assert("child", "", "child", "deleted", 0, 0, 0, 0)
	assert("other", "Other", "other", "archived", 0, 0, 1, 1)
}
