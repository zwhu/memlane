package privatesqlite

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func installTestSQLLogger(t *testing.T, cfg SQLLogConfig) (*SQLLogger, *syncBuffer, *[]string) {
	t.Helper()
	out := &syncBuffer{}
	var errMu sync.Mutex
	var errs []string
	cfg.Writer = out
	origOnErr := cfg.OnError
	cfg.OnError = func(summary string) {
		errMu.Lock()
		errs = append(errs, summary)
		errMu.Unlock()
		if origOnErr != nil {
			origOnErr(summary)
		}
	}
	logger := NewSQLLogger(cfg)
	prev := SetSQLLogger(logger)
	t.Cleanup(func() {
		SetSQLLogger(prev)
		_ = logger.Close()
	})
	return logger, out, &errs
}

func TestSQLLoggerStatementsTransactionsAndNoBoundValues(t *testing.T) {
	_, out, errs := installTestSQLLogger(t, SQLLogConfig{
		Mode:          SQLLogFolded,
		SlowThreshold: 100 * time.Millisecond,
	})

	dbPath := filepath.Join(t.TempDir(), "test.sqlite3")
	db, err := Open(dbPath, true)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer db.Close()

	ctx := context.Background()
	if err := Exec(ctx, db, `-- leading comment
CREATE TABLE items (
	id TEXT PRIMARY KEY,
	secret TEXT NOT NULL,
	body TEXT NOT NULL
)`); err != nil {
		t.Fatalf("CREATE TABLE: %v", err)
	}

	const (
		secretToken = "sk-live-super-secret-token-987654321"
		privateBody = "PRIVATE_CONVERSATION_PAYLOAD_DO_NOT_LEAK"
	)

	txCtx := WithTxGateWait(ctx, 12500*time.Microsecond)
	err = Transact(txCtx, db, nil, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(txCtx, `INSERT INTO items(id, secret, body) VALUES(?, ?, ?)`, "item-1", secretToken, privateBody); err != nil {
			return err
		}
		if _, err := tx.ExecContext(txCtx, `INSERT INTO items(id, secret, body) VALUES(?, ?, ?)`, "item-2", secretToken, privateBody); err != nil {
			return err
		}
		return nil
	})
	if err != nil {
		t.Fatalf("Transact commit: %v", err)
	}

	// Rolled-back transaction.
	rollbackSentinel := errors.New("abort tx")
	err = Transact(ctx, db, nil, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `DELETE FROM items WHERE id = ?`, "item-1"); err != nil {
			return err
		}
		return rollbackSentinel
	})
	if !errors.Is(err, rollbackSentinel) {
		t.Fatalf("Transact rollback err = %v, want %v", err, rollbackSentinel)
	}

	// CTE SELECT returning 2 rows.
	ids, err := QueryList(ctx, db, func(row Scanner) (string, error) {
		var id string
		return id, row.Scan(&id)
	}, nil, `WITH eligible AS NOT MATERIALIZED (
		SELECT id, secret FROM items WHERE secret = ?
	)
	SELECT id FROM eligible ORDER BY id`, secretToken)
	if err != nil || len(ids) != 2 {
		t.Fatalf("QueryList CTE = (%v, %v), want 2 rows", ids, err)
	}

	// Prepared statement Exec + Query.
	stmt, err := db.PrepareContext(ctx, `SELECT id FROM items WHERE id = ?`)
	if err != nil {
		t.Fatalf("PrepareContext: %v", err)
	}
	var gotID string
	if err := stmt.QueryRowContext(ctx, "item-1").Scan(&gotID); err != nil || gotID != "item-1" {
		t.Fatalf("stmt.QueryRowContext = (%q, %v)", gotID, err)
	}
	_ = stmt.Close()

	logs := out.String()
	if strings.Contains(logs, secretToken) || strings.Contains(logs, privateBody) || strings.Contains(logs, "item-1") {
		t.Fatalf("bound parameter values leaked into sql.log:\n%s", logs)
	}
	if len(*errs) != 0 {
		t.Fatalf("unexpected OnError calls: %v", *errs)
	}

	for _, want := range []string{
		`event=sql pool=writer tx=0 op=CREATE`,
		`event=sql pool=writer tx=1 op=INSERT slow=false`,
		`rows_affected=1 args=3`,
		`event=sql_tx pool=writer tx=1 op=COMMIT read_only=false slow=false gate_wait_ms=12.500`,
		`stmts=2`,
		`event=sql pool=writer tx=2 op=DELETE`,
		`event=sql_tx pool=writer tx=2 op=ROLLBACK`,
		`stmts=1`,
		`event=sql pool=writer tx=0 op=SELECT slow=false`,
		`rows=2 args=1`,
		`prep=true`,
		`rows=1 args=1`,
	} {
		if !strings.Contains(logs, want) {
			t.Errorf("sql.log missing %q; full log:\n%s", want, logs)
		}
	}
}

func TestSQLLoggerBackgroundPollFoldingAndRawMode(t *testing.T) {
	t.Run("folded_mode_aggregates_empty_fast_polls_and_exposes_slow_or_nonempty", func(t *testing.T) {
		logger, out, _ := installTestSQLLogger(t, SQLLogConfig{
			Mode:          SQLLogFolded,
			SlowThreshold: 25 * time.Millisecond,
			FlushInterval: time.Hour,
		})
		clock := time.Date(2026, 12, 13, 21, 0, 0, 0, time.Local)
		var clockMu sync.Mutex
		step := time.Millisecond
		logger.now = func() time.Time {
			clockMu.Lock()
			defer clockMu.Unlock()
			clock = clock.Add(step)
			return clock
		}

		db, err := Open(filepath.Join(t.TempDir(), "poll.sqlite3"), true)
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		defer db.Close()

		ctx := context.Background()
		if err := Exec(ctx, db, `CREATE TABLE queue (id INTEGER PRIMARY KEY, state TEXT)`); err != nil {
			t.Fatalf("CREATE TABLE: %v", err)
		}

		pollCtx := WithBackgroundPoll(ctx, "inbox_next_work")
		for range 4 {
			items, qErr := QueryList(pollCtx, db, func(r Scanner) (int, error) {
				var id int
				return id, r.Scan(&id)
			}, nil, `SELECT id FROM queue WHERE state = ?`, "pending")
			if qErr != nil || len(items) != 0 {
				t.Fatalf("empty poll = (%v, %v)", items, qErr)
			}
		}

		if strings.Contains(out.String(), "inbox_next_work") {
			t.Fatalf("expected 4 fast empty polls to remain folded in memory before flush, got:\n%s", out.String())
		}

		// A slow 0-row poll must flush the folded summary and log immediately as slow=true.
		clockMu.Lock()
		step = 20 * time.Millisecond // openDur(20ms) + Next(20ms) + Close(20ms) = 60ms >= 25ms
		clockMu.Unlock()
		_, err = QueryList(pollCtx, db, func(r Scanner) (int, error) {
			var id int
			return id, r.Scan(&id)
		}, nil, `SELECT id FROM queue WHERE state = ?`, "pending")
		if err != nil {
			t.Fatalf("slow poll: %v", err)
		}

		clockMu.Lock()
		step = time.Millisecond
		clockMu.Unlock()

		// Now insert 1 row; a non-empty poll must also log immediately.
		if err := Exec(ctx, db, `INSERT INTO queue(id, state) VALUES(1, ?)`, "pending"); err != nil {
			t.Fatalf("INSERT: %v", err)
		}
		items, err := QueryList(pollCtx, db, func(r Scanner) (int, error) {
			var id int
			return id, r.Scan(&id)
		}, nil, `SELECT id FROM queue WHERE state = ?`, "pending")
		if err != nil || len(items) != 1 {
			t.Fatalf("non-empty poll = (%v, %v)", items, err)
		}

		// Clear the queue; two more fast empty polls must fold and flush on Close().
		if err := Exec(ctx, db, `DELETE FROM queue`); err != nil {
			t.Fatalf("DELETE: %v", err)
		}
		for range 2 {
			_, _ = QueryList(pollCtx, db, func(r Scanner) (int, error) {
				var id int
				return id, r.Scan(&id)
			}, nil, `SELECT id FROM queue WHERE state = ?`, "pending")
		}
		_ = logger.Close()

		logs := out.String()
		for _, want := range []string{
			`event=sql_poll_folded tag=inbox_next_work pool=writer op=SELECT count=4`,
			`event=sql pool=writer tx=0 op=SELECT poll=inbox_next_work slow=true`,
			`rows=0 args=1`,
			`event=sql pool=writer tx=0 op=SELECT poll=inbox_next_work slow=false`,
			`rows=1 args=1`,
			`event=sql_poll_folded tag=inbox_next_work pool=writer op=SELECT count=2`,
		} {
			if !strings.Contains(logs, want) {
				t.Errorf("folded log missing %q; full log:\n%s", want, logs)
			}
		}
	})

	t.Run("raw_mode_logs_every_empty_poll_individually", func(t *testing.T) {
		_, out, _ := installTestSQLLogger(t, SQLLogConfig{
			Mode:          SQLLogRaw,
			SlowThreshold: time.Second,
		})
		db, err := Open(filepath.Join(t.TempDir(), "raw.sqlite3"), true)
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		defer db.Close()

		ctx := context.Background()
		if err := Exec(ctx, db, `CREATE TABLE queue (id INTEGER PRIMARY KEY)`); err != nil {
			t.Fatalf("CREATE TABLE: %v", err)
		}
		pollCtx := WithBackgroundPoll(ctx, "inbox_next_work")
		for range 3 {
			_, err := QueryList(pollCtx, db, func(r Scanner) (int, error) {
				var id int
				return id, r.Scan(&id)
			}, nil, `SELECT id FROM queue`)
			if err != nil {
				t.Fatalf("raw poll: %v", err)
			}
		}
		logs := out.String()
		if strings.Contains(logs, "event=sql_poll_folded") {
			t.Fatalf("raw mode must not fold polls:\n%s", logs)
		}
		if got := strings.Count(logs, "poll=inbox_next_work"); got != 3 {
			t.Fatalf("raw mode poll line count = %d, want 3:\n%s", got, logs)
		}
	})
}

func TestSQLLoggerErrorReportingSanitizesValues(t *testing.T) {
	_, out, errs := installTestSQLLogger(t, SQLLogConfig{Mode: SQLLogFolded})
	db, err := Open(filepath.Join(t.TempDir(), "err.sqlite3"), true)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer db.Close()

	ctx := context.Background()
	if err := Exec(ctx, db, `CREATE TABLE uniq_test (k TEXT UNIQUE, secret TEXT)`); err != nil {
		t.Fatalf("CREATE TABLE: %v", err)
	}
	const sensitiveVal = "secret-credential-value-xyz"
	if err := Exec(ctx, db, `INSERT INTO uniq_test(k, secret) VALUES(?, ?)`, "dup-key", sensitiveVal); err != nil {
		t.Fatalf("first INSERT: %v", err)
	}
	if err := Exec(ctx, db, `INSERT INTO uniq_test(k, secret) VALUES(?, ?)`, "dup-key", sensitiveVal); err == nil {
		t.Fatal("expected unique constraint error on duplicate key")
	}

	logs := out.String()
	if !strings.Contains(logs, "err_code=SQLITE_CONSTRAINT_UNIQUE(2067)") {
		t.Fatalf("expected SQLITE_CONSTRAINT_UNIQUE(2067) in sql.log, got:\n%s", logs)
	}
	if len(*errs) != 1 || !strings.Contains((*errs)[0], "err_code=SQLITE_CONSTRAINT_UNIQUE(2067)") {
		t.Fatalf("expected 1 sanitized OnError summary, got: %v", *errs)
	}
	for _, surface := range []string{logs, (*errs)[0]} {
		if strings.Contains(surface, sensitiveVal) || strings.Contains(surface, "dup-key") {
			t.Fatalf("sensitive parameter leaked into log surface:\n%s", surface)
		}
	}
}

func TestClassifySQLOpAndCompactSQL(t *testing.T) {
	cases := []struct {
		name   string
		sql    string
		wantOp string
	}{
		{
			name:   "cte_not_materialized_select",
			sql:    "-- header\nWITH eligible AS NOT MATERIALIZED (SELECT * FROM t WHERE a = '(not paren)'), second(x) AS (SELECT 1) SELECT x FROM second",
			wantOp: "SELECT",
		},
		{
			name:   "cte_recursive_update",
			sql:    "/* block */ WITH RECURSIVE tree(id) AS (SELECT 1 UNION ALL SELECT id+1 FROM tree WHERE id < 3) UPDATE items SET v = 1",
			wantOp: "UPDATE",
		},
		{
			name:   "pragma",
			sql:    "  PRAGMA user_version = 31; ",
			wantOp: "PRAGMA",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := classifySQLOp(tc.sql); got != tc.wantOp {
				t.Fatalf("classifySQLOp(%q) = %q, want %q", tc.sql, got, tc.wantOp)
			}
		})
	}

	compacted := compactSQL("-- comment 1\nSELECT  'a -- not comment\nb' /* c2 */ FROM\titems\nWHERE id = ?", 200)
	wantCompact := "SELECT 'a -- not comment b' FROM items WHERE id = ?"
	if compacted != wantCompact {
		t.Fatalf("compactSQL = %q, want %q", compacted, wantCompact)
	}

	truncated := compactSQL("SELECT '你好世界abc' FROM items", 14)
	if !strings.Contains(truncated, "...[truncated total=") {
		t.Fatalf("expected truncation suffix, got %q", truncated)
	}
}
