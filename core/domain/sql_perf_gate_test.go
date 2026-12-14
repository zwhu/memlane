package domain

import (
	"bytes"
	"database/sql"
	"fmt"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) Reset() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.buf.Reset()
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func extractLoggedSQLStatements(logOutput string) []string {
	var stmts []string
	for line := range strings.SplitSeq(logOutput, "\n") {
		if !strings.Contains(line, " event=sql ") {
			continue
		}
		idx := strings.Index(line, ` sql="`)
		if idx < 0 {
			continue
		}
		if sqlText, err := strconv.Unquote(line[idx+5:]); err == nil && sqlText != "" {
			stmts = append(stmts, sqlText)
		}
	}
	return stmts
}

func explainPlanDetails(t *testing.T, db *sql.DB, query string) []string {
	t.Helper()
	// Bind dummy text/int values that work for all queue query placeholders.
	var maxParam int
	for i := 1; i <= 8; i++ {
		if strings.Contains(query, fmt.Sprintf("?%d", i)) {
			maxParam = i
		}
	}
	qMarks := strings.Count(query, "?")
	nArgs := max(maxParam, qMarks)
	args := make([]any, nArgs)
	for i := range args {
		args[i] = "proj-1"
	}
	rows, err := db.Query("EXPLAIN QUERY PLAN "+query, args...)
	if err != nil {
		t.Fatalf("EXPLAIN QUERY PLAN failed for %s: %v", query, err)
	}
	defer rows.Close()
	var details []string
	for rows.Next() {
		var id, parent, notused int
		var detail string
		if err := rows.Scan(&id, &parent, &notused, &detail); err != nil {
			t.Fatalf("scan EXPLAIN QUERY PLAN: %v", err)
		}
		details = append(details, detail)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("rows.Err: %v", err)
	}
	return details
}

func TestMessagesQueueQueriesNeverFullScanAndUpgradeLegacyV31Indexes(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "memlane.sqlite3")
	s, err := OpenUnifiedStore(dbPath)
	if err != nil {
		t.Fatalf("initial OpenUnifiedStore: %v", err)
	}
	// Simulate a pre-optimization v31 store with legacy partial indexes and no idx_messages_saved_stats.
	retirementExec(t, s.Writer(), `
DROP INDEX IF EXISTS idx_messages_saved_stats;
DROP INDEX IF EXISTS idx_messages_extract_claim;
CREATE INDEX idx_messages_extract_claim
    ON messages(extract_phase, extract_ready_at, dataset_id, session_id, event_at)
    WHERE extract_phase NOT IN ('not_required','succeeded','reviewed_empty','in_session_committed','cancelled_project_removed')
       OR session_end_phase IN ('debouncing','queued','claimed','dispatched','engine_waiting','engine_started','retry_backoff')
       OR extract_result_unknown = 1;
DROP INDEX IF EXISTS idx_messages_project_work;
CREATE INDEX idx_messages_project_work
    ON messages(project_id, capture_phase, extract_phase, extract_result_unknown, updated_at DESC)
    WHERE capture_phase IN ('pending','claimed','failed')
       OR extract_phase NOT IN ('not_required','succeeded','reviewed_empty','in_session_committed','cancelled_project_removed')
       OR session_end_phase IN ('debouncing','queued','claimed','dispatched','engine_waiting','engine_started','retry_backoff')
       OR extract_result_unknown = 1;
`)
	if err := s.Close(); err != nil {
		t.Fatalf("close pre-upgrade store: %v", err)
	}

	// Reopening must online-upgrade all 3 indexes idempotently.
	s, err = OpenUnifiedStore(dbPath)
	if err != nil {
		t.Fatalf("reopen OpenUnifiedStore: %v", err)
	}
	defer s.Close()

	logBuf := &lockedBuffer{}
	logger := NewSQLLogger(SQLLogConfig{Writer: logBuf, Mode: SQLLogRaw, SlowThreshold: time.Second})
	prev := SetSQLLogger(logger)
	t.Cleanup(func() {
		SetSQLLogger(prev)
		_ = logger.Close()
	})

	ctx := t.Context()
	checks := []struct {
		name      string
		run       func() error
		wantIndex string
	}{
		{
			name:      "NextGatewayWork",
			run:       func() error { _, err := s.NextGatewayWork(ctx); return err },
			wantIndex: "idx_messages_extract_claim",
		},
		{
			name:      "MonitorProjectQueues",
			run:       func() error { _, err := s.MonitorProjectQueues(ctx); return err },
			wantIndex: "idx_messages_project_work",
		},
		{
			name:      "ReadInboxWorkSnapshot_all",
			run:       func() error { _, err := s.ReadInboxWorkSnapshot(ctx, ""); return err },
			wantIndex: "COVERING INDEX idx_messages_saved_stats",
		},
		{
			name:      "ReadInboxWorkSnapshot_single_project",
			run:       func() error { _, err := s.ReadInboxWorkSnapshot(ctx, "proj-1"); return err },
			wantIndex: "COVERING INDEX idx_messages_saved_stats",
		},
		{
			name:      "ReadInboxFailures_all",
			run:       func() error { _, err := s.ReadInboxFailures(ctx, ""); return err },
			wantIndex: "idx_messages_project_work",
		},
		{
			name:      "ReadInboxFailures_single_project",
			run:       func() error { _, err := s.ReadInboxFailures(ctx, "proj-1"); return err },
			wantIndex: "idx_messages_project_work",
		},
		{
			name:      "RetryableInboxWork_all",
			run:       func() error { _, _, err := s.RetryableInboxWork(ctx, ""); return err },
			wantIndex: "idx_messages_project_work",
		},
	}

	for _, tc := range checks {
		t.Run(tc.name, func(t *testing.T) {
			logBuf.Reset()
			if err := tc.run(); err != nil {
				t.Fatalf("%s failed: %v", tc.name, err)
			}
			stmts := extractLoggedSQLStatements(logBuf.String())
			if len(stmts) == 0 {
				t.Fatalf("%s emitted no SQL statements", tc.name)
			}
			hitWanted := false
			for _, sqlText := range stmts {
				details := explainPlanDetails(t, s.Reader(), sqlText)
				for _, d := range details {
					trimmed := strings.TrimSpace(d)
					if trimmed == "SCAN m" || trimmed == "SCAN u" || trimmed == "SCAN messages" {
						t.Fatalf("%s regressed to full table scan (%q) on SQL:\n%s\nplan: %v", tc.name, d, sqlText, details)
					}
					if strings.Contains(trimmed, "idx_messages_task_id (task_id>?)") {
						t.Fatalf("%s regressed to full idx_messages_task_id range scan (%q) on SQL:\n%s", tc.name, d, sqlText)
					}
					if strings.Contains(trimmed, "sqlite_autoindex_messages_1") {
						t.Fatalf("%s regressed to full dataset messages scan (%q) on SQL:\n%s", tc.name, d, sqlText)
					}
					if strings.Contains(d, tc.wantIndex) {
						hitWanted = true
					}
				}
			}
			if !hitWanted {
				t.Fatalf("%s did not hit expected index %q across statements", tc.name, tc.wantIndex)
			}
		})
	}
}

func TestScale12kMessagesQueueAndMonitorLatencyBudgets(t *testing.T) {
	s := openTestUnified(t)
	ctx := t.Context()

	// Seed 2 active projects + 12,000 archived saved messages (~16 MB inline payload) + active/failed queue items.
	bigPayload := `{"content":{"question":"` + strings.Repeat(" realistic-code-context", 48) + `","answer":"ok"}}`
	bigMeta := `{"capture_origin":"hook","engine_user_id":"u1","payload_sha256":"deadbeef"}`
	err := s.WriteTx(ctx, func(tx *sql.Tx) error {
		for _, p := range [][2]string{{"proj-1", "ds-1"}, {"proj-2", "ds-2"}} {
			if _, err := tx.ExecContext(ctx, `INSERT INTO projects(dataset_id,id,kind,name,status,created_at,updated_at)
				VALUES(?,?,'project',?,'active','2026-12-13T00:00:00Z','2026-12-13T00:00:00Z')`, p[1], p[0], p[0]); err != nil {
				return err
			}
		}
		stmt, err := tx.PrepareContext(ctx, `INSERT INTO messages(
			task_id, entry_id, capture_key, dataset_id, project_id, session_id, agent_id, user_id,
			kind, delivery_purpose, archive_state, capture_phase, extract_phase,
			payload_json, meta_json, event_at, updated_at
		) VALUES(?,?,?,?,?,?,?,'u1','capture_qa','qa','available',?,?,?,?,?,?)`)
		if err != nil {
			return err
		}
		defer stmt.Close()

		const stamp = "2026-12-13T10:00:00.000000+00:00"
		for i := range 12000 {
			proj, ds := "proj-1", "ds-1"
			if i%3 == 0 {
				proj, ds = "proj-2", "ds-2"
			}
			id := fmt.Sprintf("hist-%d", i)
			sess := fmt.Sprintf("sess-%d", i%120)
			if _, err := stmt.ExecContext(ctx, id, id, id, ds, proj, sess, "antigravity", "saved", "succeeded", bigPayload, bigMeta, stamp, stamp); err != nil {
				return err
			}
		}
		// Add 3 queued extraction items and 1 failed item on proj-1.
		for i := range 3 {
			id := fmt.Sprintf("queued-%d", i)
			if _, err := stmt.ExecContext(ctx, id, id, id, "ds-1", "proj-1", "sess-active", "antigravity", "saved", "queued", bigPayload, bigMeta, stamp, stamp); err != nil {
				return err
			}
		}
		if _, err := stmt.ExecContext(ctx, "failed-1", "failed-1", "failed-1", "ds-2", "proj-2", "sess-fail", "antigravity", "saved", "failed_permanent", bigPayload,
			`{"extract_error_code":"bridge_timeout","extract_attempts":2}`, stamp, stamp); err != nil {
			return err
		}
		return nil
	})
	if err != nil {
		t.Fatalf("seed 12k messages: %v", err)
	}

	// Attach SQLLogger with a strict 35ms slow budget to fail mechanically if any query regresses.
	logBuf := &lockedBuffer{}
	logger := NewSQLLogger(SQLLogConfig{Writer: logBuf, Mode: SQLLogRaw, SlowThreshold: 35 * time.Millisecond})
	prev := SetSQLLogger(logger)
	t.Cleanup(func() {
		SetSQLLogger(prev)
		_ = logger.Close()
	})

	work, err := s.NextGatewayWork(ctx)
	if err != nil || len(work) != 3 {
		t.Fatalf("NextGatewayWork len=%d err=%v, want 3 queued items", len(work), err)
	}
	queues, err := s.MonitorProjectQueues(ctx)
	if err != nil || len(queues) != 2 || queues[0].Pending != 3 || queues[1].Failed != 1 {
		t.Fatalf("MonitorProjectQueues = %+v, err=%v", queues, err)
	}
	allSnap, err := s.ReadInboxWorkSnapshot(ctx, "")
	if err != nil || allSnap.Succeeded != 12004 || allSnap.Pending != 3 || allSnap.Failed != 1 {
		t.Fatalf("ReadInboxWorkSnapshot(all) = %+v, err=%v", allSnap, err)
	}
	p1Snap, err := s.ReadInboxWorkSnapshot(ctx, "proj-1")
	if err != nil || p1Snap.Succeeded != 8003 || p1Snap.Pending != 3 || p1Snap.Failed != 0 {
		t.Fatalf("ReadInboxWorkSnapshot(proj-1) = %+v, err=%v", p1Snap, err)
	}
	failures, err := s.ReadInboxFailures(ctx, "")
	if err != nil || len(failures) != 1 || failures[0].ID != "failed-1" {
		t.Fatalf("ReadInboxFailures = %+v, err=%v", failures, err)
	}

	logs := logBuf.String()
	if strings.Contains(logs, "slow=true") {
		t.Fatalf("12k-row SQL latency budget exceeded (slow=true detected at 35ms threshold):\n%s", logs)
	}
}
