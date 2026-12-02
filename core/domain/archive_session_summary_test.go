package domain

import (
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"
)

type archiveSummaryResult struct {
	total, qa, traces, titleID, priority                      int
	label, parent, role, kind, lowKind, highKind, first, last string
}

func readArchiveSummary(t *testing.T, db *sql.DB, dataset, agent, user, session string) (archiveSummaryResult, bool) {
	t.Helper()
	var s archiveSummaryResult
	err := db.QueryRow(`SELECT archive_message_count,msg_count,tool_calls,archive_title_row_id,archive_title_priority,
		archive_title,parent_session_id,subagent_role,archive_auxiliary_kind,archive_min_auxiliary_kind,
		archive_max_auxiliary_kind,started_at,last_activity_at FROM conversation WHERE record_kind='archive_session'
		AND dataset_id=? AND agent_id=? AND user_id=? AND session_id=?`, dataset, agent, user, session).
		Scan(&s.total, &s.qa, &s.traces, &s.titleID, &s.priority, &s.label, &s.parent, &s.role, &s.kind, &s.lowKind, &s.highKind, &s.first, &s.last)
	if errors.Is(err, sql.ErrNoRows) {
		return s, false
	}
	must(t, err)
	return s, true
}

func TestArchiveSessionSummaryCorrectionsAndScopedProjection(t *testing.T) {
	const dash = "abcdef01-2345-6789-abcd-ef0123456789"
	const compact = "ABCDEF0123456789ABCDEF0123456789"
	db := newTestStore(t).DB()
	write := func(query string, args ...any) {
		t.Helper()
		_, err := db.Exec(query, args...)
		must(t, err)
	}
	entry := func(id int, dataset, agent, user, kind, state, event, title, parent, role, aux string) {
		t.Helper()
		write(`INSERT INTO conversation (message_row_id,id,dataset_id,agent_id,user_id,session_id,
			kind,archive_state,event_at,archive_title,archive_parent_id,archive_subagent_role,archive_auxiliary_kind)
			VALUES (?,?,?,?,?,'session',?,?,?,?,?,?,?)`, id, fmt.Sprint(id), dataset, agent, user, kind, state, event, title, parent, role, aux)
	}
	check := func(dataset, agent, user string, want archiveSummaryResult) {
		t.Helper()
		got, ok := readArchiveSummary(t, db, CatalogIdentityKey(dataset), agent, user, "session")
		if !ok || got != want {
			t.Fatalf("summary for %q/%q/%q = %+v (exists %t), want %+v", dataset, agent, user, got, ok, want)
		}
	}
	entry(501, dash, "codex", "owner", "capture_qa", "available", "2026-12-01", "background", "a", "btw", "codex_title")
	entry(504, compact, "codex", "owner", "capture_qa", "available", "2026-12-04", "second normal", "", "", "")
	entry(503, dash, "codex", "owner", "capture_qa", "available", "2026-12-04", "first normal", "", "", "")
	entry(505, dash, "codex", "owner", "capture_trace", "available", "2026-12-05", "ignored", "b", "worker", "")
	entry(506, dash, "codex", "owner", "capture_qa", "legacy_missing", "2026-12-06", "missing", "", "", "")
	entry(507, dash, "codex", "owner", "capture_trace", "", "2026-12-07", "", "", "", "")
	entry(508, dash, "codex", "other", "capture_qa", "available", "2026-12-08", "other user", "", "", "")
	entry(509, dash, "pi", "owner", "capture_qa", "available", "2026-12-09", "other host", "", "", "")
	entry(510, "other", "codex", "owner", "capture_qa", "available", "2026-12-10", "other dataset", "", "", "")
	primary := archiveSummaryResult{total: 5, qa: 3, traces: 1, titleID: 503, label: "first normal", parent: "b",
		role: "worker", highKind: "codex_title", first: "2026-12-01", last: "2026-12-06"}
	check(dash, "codex", "owner", primary)
	// A full rebuild must choose the very same title, counts and bounds as
	// out-of-order incremental inserts, even across legacy UUID spellings.
	write("DELETE FROM conversation WHERE record_kind='archive_session'")
	write(archiveSummaryProjection(""))
	check(dash, "codex", "owner", primary)

	write("UPDATE conversation SET attempts=attempts+1 WHERE message_row_id=503")
	write("UPDATE conversation SET archive_title=archive_title WHERE message_row_id=503")
	check(dash, "codex", "owner", primary)
	write("UPDATE conversation SET archive_state='available' WHERE message_row_id=507")
	primary.total++
	primary.traces++
	primary.last = "2026-12-07"
	check(dash, "codex", "owner", primary)
	write("UPDATE conversation SET archive_state='deleted' WHERE message_row_id=503")
	primary.total--
	primary.qa--
	primary.titleID, primary.label = 504, "second normal"
	check(dash, "codex", "owner", primary)
	write("DELETE FROM conversation WHERE message_row_id=505")
	primary.total--
	primary.traces--
	primary.parent, primary.role = "a", "btw"
	check(dash, "codex", "owner", primary)
	write("UPDATE conversation SET dataset_id=?,archive_title='corrected' WHERE message_row_id=504", dash)
	primary.label = "corrected"
	check(dash, "codex", "owner", primary)
	write("UPDATE conversation SET user_id='other' WHERE message_row_id=504")
	primary.total--
	primary.qa--
	primary.priority, primary.titleID, primary.label = 1, 501, "background"
	check(dash, "codex", "owner", primary)
	check(dash, "codex", "other", archiveSummaryResult{total: 2, qa: 2, titleID: 504, label: "corrected", first: "2026-12-04", last: "2026-12-08"})
	check(dash, "pi", "owner", archiveSummaryResult{total: 1, qa: 1, titleID: 509, label: "other host", first: "2026-12-09", last: "2026-12-09"})
	check("other", "codex", "owner", archiveSummaryResult{total: 1, qa: 1, titleID: 510, label: "other dataset", first: "2026-12-10", last: "2026-12-10"})
	write("DELETE FROM conversation WHERE message_row_id IN (506,507)")
	check(dash, "codex", "owner", archiveSummaryResult{total: 1, qa: 1, titleID: 501, priority: 1, label: "background", parent: "a", role: "btw",
		kind: "codex_title", lowKind: "codex_title", highKind: "codex_title", first: "2026-12-01", last: "2026-12-01"})
	write("DELETE FROM conversation WHERE message_row_id=501")
	if _, ok := readArchiveSummary(t, db, CatalogIdentityKey(dash), "codex", "owner", "session"); ok {
		t.Fatal("empty archive still has a summary")
	}
}

func TestArchiveSessionSummaryConcurrentWritesAndRollback(t *testing.T) {
	store := newTestStore(t)
	other, err := openPrivateSQLite(store.Path(), true)
	must(t, err)
	defer other.Close()
	const insert = `INSERT INTO conversation(id,dataset_id,agent_id,user_id,session_id,archive_state,kind,event_at,archive_title)
		VALUES (?,'ds','pi','u','s','available','capture_qa','2026-12-01','label')`
	tx, err := store.DB().Begin()
	must(t, err)
	_, err = tx.Exec(insert, "rolled-back")
	must(t, err)
	if _, ok := readArchiveSummary(t, other, "ds", "pi", "u", "s"); ok {
		t.Fatal("another connection saw an uncommitted summary")
	}
	must(t, tx.Rollback())
	const n = 20
	results := make(chan error, n)
	for i := range n {
		db := []*sql.DB{store.DB(), other}[i%2]
		go func() { _, err := db.Exec(insert, fmt.Sprint(i)); results <- err }()
	}
	for range n {
		must(t, <-results)
	}
	got, ok := readArchiveSummary(t, other, "ds", "pi", "u", "s")
	if !ok || got.total != n || got.qa != n || got.label != "label" {
		t.Fatalf("summary after concurrent writes = %+v (exists %t)", got, ok)
	}
}

func TestArchiveSessionSummaryBulkErasureIsAtomicAndSkipsRowRepairs(t *testing.T) {
	store := newTestStore(t)
	ctx := t.Context()
	db := store.DB()
	const count = 3771
	const canonical = "abcdef01-2345-6789-abcd-ef0123456789"
	_, err := db.Exec(`WITH RECURSIVE seq(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM seq WHERE i<?)
		INSERT INTO conversation(id,dataset_id,agent_id,session_id,user_id,archive_state,kind,event_at)
		SELECT printf('%04d',i), CASE WHEN i%2=1 THEN ? ELSE 'ABCDEF0123456789ABCDEF0123456789' END,
			'codex','shared','owner','available','capture_trace','2026-12-01' FROM seq`, count, canonical)
	must(t, err)
	_, err = db.Exec(`INSERT INTO conversation(id,dataset_id,agent_id,session_id,user_id,archive_state,kind,event_at)
		VALUES ('unrelated',?,'codex','shared','other','available','capture_qa','2026-12-02')`, canonical)
	must(t, err)
	// Fail midway through the source update and forbid any reconstruction of
	// a summary. The latter also makes this a deterministic work-bound check.
	_, err = db.Exec(`CREATE TRIGGER forbid_per_row_rebuild BEFORE INSERT ON conversation
		WHEN NEW.record_kind='archive_session' BEGIN SELECT RAISE(ABORT,'unexpected summary rebuild'); END;
		CREATE TRIGGER interrupt_bulk_erase BEFORE UPDATE OF archive_state ON conversation
		WHEN NEW.id='1000' BEGIN SELECT RAISE(ABORT,'injected erasure failure'); END;`)
	must(t, err)
	scope := CaptureArchiveScope{DatasetID: canonical, AgentID: "codex", SessionID: "shared", UserID: "owner"}
	if _, err := store.EraseCaptureArchive(ctx, scope); err == nil || !strings.Contains(err.Error(), "injected erasure failure") {
		t.Fatalf("missing failure during bulk erasure: %v", err)
	}
	before, ok := readArchiveSummary(t, db, CatalogIdentityKey(canonical), "codex", "owner", "shared")
	if !ok || before.total != count || before.traces != count {
		t.Fatalf("rollback lost original summary: %+v", before)
	}
	var remaining int
	must(t, db.QueryRow(`SELECT count(*) FROM capture_messages WHERE user_id='owner' AND archive_state='available'`).Scan(&remaining))
	if remaining != count {
		t.Fatalf("rollback left %d of %d messages", remaining, count)
	}
	_, err = db.Exec("DROP TRIGGER interrupt_bulk_erase")
	must(t, err)
	start := time.Now()
	_, err = store.EraseCaptureArchive(ctx, scope)
	must(t, err)
	t.Logf("erased %d messages in %s", count, time.Since(start))
	if _, ok := readArchiveSummary(t, db, CatalogIdentityKey(canonical), "codex", "owner", "shared"); ok {
		t.Fatal("erased summary still exists")
	}
	must(t, db.QueryRow(`SELECT count(*) FROM capture_messages WHERE user_id='owner' AND archive_state='deleted'`).Scan(&remaining))
	if remaining != count {
		t.Fatalf("erased %d of %d messages", remaining, count)
	}
	other, ok := readArchiveSummary(t, db, CatalogIdentityKey(canonical), "codex", "other", "shared")
	if !ok || other.total != 1 || other.qa != 1 {
		t.Fatalf("erasure crossed subjects: %+v", other)
	}
}
