package domain

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/zwhu/memlane/core/domain/internal/privatesqlite"
	"golang.org/x/sys/unix"
	"modernc.org/sqlite"
)

const utcNSLayout = "2006-01-02T15:04:05.000000000Z"

const utcMicroLayout = "2006-01-02T15:04:05.000000+00:00"

var (
	ErrNotFound              = errors.New("not found")
	ErrConflict              = errors.New("conflict")
	ErrInvalidArgument       = errors.New("invalid argument")
	ErrForbidden             = errors.New("forbidden")
	ErrProjectProtected      = fmt.Errorf("project protected: %w", ErrForbidden)
	ErrInboxCapacityExceeded = errors.New("inbox capacity exceeded")
)

func NowUTCNS() string { return FormatUTCNS(time.Now()) }

func NowUTCMicro() string { return FormatUTCMicro(time.Now()) }

func FormatUTCMicro(t time.Time) string { return t.UTC().Format(utcMicroLayout) }

func FormatUTCNS(t time.Time) string { return t.UTC().Format(utcNSLayout) }

func ParseUTCMicro(s string) (time.Time, bool) {
	t, err := time.Parse(utcMicroLayout, strings.TrimSpace(s))
	if err != nil {
		return time.Time{}, false
	}
	return t.UTC(), true
}

type scanner = privatesqlite.Scanner
type sqlReader interface{ privatesqlite.Reader }
type sqlExecer interface{ privatesqlite.Execer }

func rowError(err error) error {
	if errors.Is(err, sql.ErrNoRows) {
		return ErrNotFound
	}
	return err
}

func insertError(err error) error {
	var constraint *sqlite.Error
	if errors.As(err, &constraint) {
		switch constraint.Code() {
		case 1555, 2067: // SQLITE_CONSTRAINT_PRIMARYKEY, SQLITE_CONSTRAINT_UNIQUE
			return errors.Join(ErrConflict, err)
		}
	}
	return err
}

var execSQL = privatesqlite.Exec
var queryEach = privatesqlite.QueryEach

func execRequired(ctx context.Context, db sqlExecer, query string, args ...any) error {
	rows, err := execAffected(ctx, db, query, args...)
	if err == nil && rows == 0 {
		return ErrNotFound
	}
	return err
}

func execOne(ctx context.Context, db sqlExecer, query string, args ...any) error {
	rows, err := execAffected(ctx, db, query, args...)
	if err == nil && rows != 1 {
		return ErrConflict
	}
	return err
}

func queryRow[T any](ctx context.Context, db sqlReader, scan func(scanner) (T, error), query string, args ...any) (T, error) {
	return scan(db.QueryRowContext(ctx, query, args...))
}

func scanScalar[T any](row scanner) (value T, err error) {
	err = row.Scan(&value)
	return
}

func queryScalar[T any](ctx context.Context, db sqlReader, query string, args ...any) (T, error) {
	return queryRow(ctx, db, scanScalar[T], query, args...)
}

// queryOptionalList preserves nil for readers whose empty result is exposed as null.
func queryOptionalList[T any](ctx context.Context, db sqlReader, query string, scan func(scanner) (T, error), args ...any) ([]T, error) {
	return privatesqlite.QueryList(ctx, db, scan, nil, query, args...)
}

func queryList[T any](ctx context.Context, db sqlReader, scan func(scanner) (T, error), query string, args ...any) ([]T, error) {
	return privatesqlite.QueryList(ctx, db, scan, []T{}, query, args...)
}

func queryRequiredScalar[T any](ctx context.Context, db sqlReader, query string, args ...any) (T, error) {
	value, err := queryScalar[T](ctx, db, query, args...)
	return value, rowError(err)
}

func queryStrings(ctx context.Context, db sqlReader, query string, args ...any) ([]string, error) {
	return queryOptionalList(ctx, db, query, scanScalar[string], args...)
}

func execAffected(ctx context.Context, db sqlExecer, query string, args ...any) (int64, error) {
	result, err := db.ExecContext(ctx, query, args...)
	if err != nil {
		return 0, err
	}
	return result.RowsAffected()
}

func (s *Store) write(ctx context.Context, query string, args ...any) error {
	return s.WriteTx(ctx, func(tx *sql.Tx) error {
		return execSQL(ctx, tx, query, args...)
	})
}

func writeValue[T any](ctx context.Context, s *Store, fn func(*sql.Tx) (T, error)) (value T, err error) {
	err = s.WriteTx(ctx, func(tx *sql.Tx) error {
		value, err = fn(tx)
		return err
	})
	return
}

func (s *Store) writeRequired(ctx context.Context, query string, args ...any) error {
	return s.WriteTx(ctx, func(tx *sql.Tx) error {
		return execRequired(ctx, tx, query, args...)
	})
}

func ensureAppConfig(ctx context.Context, tx *sql.Tx, id, ref, payload, stamp string) error {
	return execSQL(ctx, tx, `INSERT INTO ops_records(id,kind,scope_id,ref_id,status,payload_json,created_at,updated_at)
		VALUES(?,'app_config','global',?,'active',?,?,?) ON CONFLICT DO NOTHING`, id, ref, payload, stamp, stamp)
}

func defaultText(value, otherwise string) string {
	if value == "" {
		return otherwise
	}
	return value
}

func requireIDs(values ...string) error {
	for _, value := range values {
		if strings.TrimSpace(value) == "" {
			return fmt.Errorf("missing identifier: %w", ErrInvalidArgument)
		}
	}
	return nil
}

func pageLimit(limit int) int { return positiveOr(limit, 100) }

func positiveOr(value, fallback int) int {
	if value > 0 {
		return value
	}
	return fallback
}

const messageInDatasets = `EXISTS(SELECT 1 FROM json_each(?)
	WHERE memlane_catalog_identity(value)=memlane_catalog_identity(messages.dataset_id))`

func stringListJSON(values []string) string {
	raw, _ := json.Marshal(values) // A slice of strings always encodes as JSON.
	return string(raw)
}

const SchemaVersion = UnifiedSchemaVersion

func OpenStore(path string) (*Store, error) { return OpenUnifiedStore(path) }

func (s *Store) DB() *sql.DB { return s.Writer() }

type (
	SQLLogMode   = privatesqlite.SQLLogMode
	SQLLogConfig = privatesqlite.SQLLogConfig
	SQLLogger    = privatesqlite.SQLLogger
)

const (
	SQLLogOff               = privatesqlite.SQLLogOff
	SQLLogFolded            = privatesqlite.SQLLogFolded
	SQLLogRaw               = privatesqlite.SQLLogRaw
	DefaultSQLSlowThreshold = privatesqlite.DefaultSQLSlowThreshold
)

func NewSQLLogger(cfg SQLLogConfig) *SQLLogger { return privatesqlite.NewSQLLogger(cfg) }
func SetSQLLogger(l *SQLLogger) *SQLLogger     { return privatesqlite.SetSQLLogger(l) }

func WithBackgroundPoll(ctx context.Context, tag string) context.Context {
	return privatesqlite.WithBackgroundPoll(ctx, tag)
}

func WithBackgroundStatusPoll(ctx context.Context, tag string) context.Context {
	return privatesqlite.WithBackgroundStatusPoll(ctx, tag)
}

var transact = privatesqlite.Transact

func OpenPrivateSQLite(path string) (*sql.DB, error) {
	return privatesqlite.Open(path, false)
}

func verifySQLiteFiles(path string, dir, main *unix.Stat_t) error {
	return privatesqlite.VerifyFiles(path, dir, main)
}

// WriteCoordinator borrows both pools. The owner closes them after all
// consumers have stopped.
type WriteCoordinator struct {
	writer, reader *sql.DB
	token          chan struct{}
}

func NewWriteCoordinator(writer, reader *sql.DB) *WriteCoordinator {
	return &WriteCoordinator{writer: writer, reader: reader, token: make(chan struct{}, 1)}
}

func (c *WriteCoordinator) Writer() *sql.DB { return c.writer }
func (c *WriteCoordinator) Reader() *sql.DB { return c.reader }

func (c *WriteCoordinator) WriteTx(ctx context.Context, fn func(*sql.Tx) error) error {
	waitStart := time.Now()
	select {
	case c.token <- struct{}{}:
		defer func() { <-c.token }()
	case <-ctx.Done():
		return fmt.Errorf("wait for unified write transaction: %w", ctx.Err())
	}
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("wait for unified write transaction: %w", err)
	}
	if privatesqlite.CurrentSQLLogger() != nil {
		ctx = privatesqlite.WithTxGateWait(ctx, time.Since(waitStart))
	}
	return transact(ctx, c.writer, nil, fn)
}
