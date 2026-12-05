package domain

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/zwhu/memlane/core/domain/internal/privatesqlite"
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

func boolToInt(b bool) int {
	if b {
		return 1
	}
	return 0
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

func requireAffected(result sql.Result, err error) error {
	if err != nil {
		return err
	}
	rows, err := result.RowsAffected()
	if err == nil && rows == 0 {
		return ErrNotFound
	}
	return err
}

func queryList[T any](ctx context.Context, db sqlReader, scan func(scanner) (T, error), query string, args ...any) ([]T, error) {
	return privatesqlite.QueryList(ctx, db, scan, []T{}, query, args...)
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

func pageLimit(limit int) int {
	if limit <= 0 {
		return 100
	}
	return limit
}

const SchemaVersion = UnifiedSchemaVersion

func OpenStore(path string) (*Store, error) { return OpenUnifiedStore(path) }

func (s *Store) DB() *sql.DB { return s.Writer() }

func (s *Store) WithTx(ctx context.Context, fn func(*sql.Tx) error) error { return s.WriteTx(ctx, fn) }

var transact = privatesqlite.Transact
