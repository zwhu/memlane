package domain

import (
	"database/sql"

	"github.com/zwhu/memlane/core/domain/internal/privatesqlite"
	"golang.org/x/sys/unix"
)

func OpenPrivateSQLite(path string) (*sql.DB, error) {
	return openPrivateSQLite(path, false)
}

const DefaultSQLiteJournalSizeLimit = privatesqlite.DefaultSQLiteJournalSizeLimit
const DefaultSQLiteBusyTimeoutMS = privatesqlite.DefaultSQLiteBusyTimeoutMS

func openPrivateSQLite(path string, immediate bool, pragmas ...string) (*sql.DB, error) {
	return privatesqlite.Open(path, immediate, pragmas...)
}

func sqliteAbsolutePath(path string) (string, error) { return privatesqlite.AbsolutePath(path) }

func verifySQLiteFiles(path string, dir, main *unix.Stat_t) error {
	return privatesqlite.VerifyFiles(path, dir, main)
}
