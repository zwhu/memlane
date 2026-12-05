package domain

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"

	"github.com/zwhu/memlane/core/domain/internal/privatesqlite"
	"github.com/zwhu/memlane/core/domain/legacymigrate"
)

var openMigrationSQLite = privatesqlite.OpenMigrationSQLite

func copyLegacyFile(source, destination string, before os.FileInfo) error {
	return privatesqlite.CopyLegacyFile(source, destination, before, ErrConflict)
}

func snapshotLegacyFiles(source, destination string, names []string) ([]string, error) {
	return privatesqlite.SnapshotLegacyFiles(source, destination, names, ErrInvalidArgument, ErrConflict)
}

func checkpointMigrationDB(db *sql.DB) error {
	var busy, frames, checkpointed int
	if err := db.QueryRow("PRAGMA wal_checkpoint(TRUNCATE)").Scan(&busy, &frames, &checkpointed); err != nil {
		return err
	}
	if busy != 0 || frames != checkpointed {
		return fmt.Errorf("SQLite checkpoint incomplete: %w", ErrConflict)
	}
	return nil
}

func syncPath(path string) error {
	file, err := os.Open(path)
	if err != nil {
		return err
	}
	return errors.Join(file.Sync(), file.Close())
}

func readStoreVersion(ctx context.Context, path string) (int, error) {
	version, err := legacymigrate.ReadDomainVersion(ctx, path)
	if errors.Is(err, legacymigrate.ErrConflict) {
		return version, errors.Join(ErrConflict, err)
	}
	return version, err
}
