package domain

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"strings"

	"github.com/zwhu/memlane/kit/daemon"
)

type V30Inspection struct {
	Historical     bool                      `json:"historical_store_blocked"`
	Running        bool                      `json:"running_lock_blocked"`
	RecoveryNeeded bool                      `json:"owner_recovery_required"`
	Pending        bool                      `json:"migration_pending"`
	DomainVersion  int                       `json:"domain_version"`
	NativeVersion  *int                      `json:"native_version,omitempty"`
	Rows           map[string]map[string]int `json:"table_rows,omitempty"`
	Operations     []string                  `json:"operations,omitempty"`
	Checks         []string                  `json:"checks,omitempty"`
}

// InspectV30 touches no database, journal or ownership files in the source.
// SQLite reads WAL and executes the FTS command exclusively on a private copy.
func InspectV30(ctx context.Context, root string, verify bool) (out V30Inspection, err error) {
	root, err = sqliteAbsolutePath(root)
	if err != nil {
		return out, err
	}
	if isV30OfficialStorePath(root) {
		out.Historical = true
		return out, ErrConflict
	}
	root, err = filepath.EvalSymlinks(root)
	if err != nil {
		return out, err
	}
	if err := rejectV30HistoricalRoot(root); err != nil {
		out.Historical = true
		return out, err
	}
	probe := func() error {
		owner, err := daemon.InspectOwnerReadOnly(root)
		if err != nil {
			return err
		}
		upgrade, _, err := daemon.ProbeFileLockedReadOnly(filepath.Join(root, daemon.DefaultLockConfig().UpgradeLockFilename))
		if err != nil {
			return err
		}
		out.Running, out.RecoveryNeeded = owner.Locked || upgrade, owner.HasReceipt
		if out.Running || out.RecoveryNeeded {
			return ErrConflict
		}
		return nil
	}
	if err := probe(); err != nil {
		return out, err
	}
	if _, err := os.Lstat(filepath.Join(root, v30JournalName)); !errors.Is(err, os.ErrNotExist) {
		out.Pending = true
		out.Operations = []string{"resume_migration_journal"}
		return out, ErrConflict
	}
	if err := requireV30Regular(filepath.Join(root, v30DomainName)); err != nil {
		return out, err
	}
	temp, err := os.MkdirTemp("", "memlane-v30-inspect-")
	if err != nil {
		return out, err
	}
	defer os.RemoveAll(temp)
	names := []string{v30DomainName, v30DomainName + "-wal", v30DomainName + "-journal"}
	if !verify {
		names = append(names, v30NativeName, v30NativeName+"-wal", v30NativeName+"-journal")
	}
	if _, err := snapshotLegacyFiles(root, temp, names); err != nil {
		return out, err
	}
	if err := probe(); err != nil {
		return out, err
	}
	db, err := openMigrationSQLite(filepath.Join(temp, v30DomainName), "rw")
	if err != nil {
		return out, err
	}
	defer db.Close()
	if err := db.QueryRowContext(ctx, "PRAGMA user_version").Scan(&out.DomainVersion); err != nil {
		return out, err
	}
	out.Rows = make(map[string]map[string]int)
	if out.DomainVersion != UnifiedSchemaVersion {
		if verify {
			return out, ErrConflict
		}
		out.DomainVersion, err = readStoreVersion(ctx, filepath.Join(temp, v30DomainName))
		if err != nil {
			return out, err
		}
		nativePath := filepath.Join(temp, v30NativeName)
		if err := requireV30Regular(nativePath); err != nil {
			return out, err
		}
		nativeDB, err := openMigrationSQLite(nativePath, "rw")
		if err != nil {
			return out, err
		}
		defer nativeDB.Close()
		var version int
		if err := nativeDB.QueryRowContext(ctx, "PRAGMA user_version").Scan(&version); err != nil {
			return out, err
		}
		out.NativeVersion = &version
		out.Rows["native"], err = v30TableCounts(ctx, nativeDB)
		if err != nil {
			return out, err
		}
		if out.DomainVersion < 1 || out.DomainVersion > 29 || !supportedV30Native(version, true) {
			return out, ErrConflict
		}
		out.Operations = []string{"acquire_exclusive_owner_lock", "snapshot_and_upgrade_legacy_copies", "convert_and_reconcile_v30", "retain_read_only_backups", "publish_atomically"}
	}
	out.Rows["domain"], err = v30TableCounts(ctx, db)
	if err != nil || !verify {
		return out, err
	}
	if err := verifyV30Invariants(ctx, db); err != nil {
		return out, err
	}
	for _, table := range unifiedDigestOrder {
		if _, ok := out.Rows["domain"][table.table]; !ok {
			return out, ErrConflict
		}
	}
	if err := checkV30FTS(ctx, db); err != nil {
		return out, err
	}
	out.Checks = []string{"integrity_check", "foreign_key_check", "search_fts_integrity_check_rank_1"}
	return out, nil
}

func v30TableCounts(ctx context.Context, db *sql.DB) (map[string]int, error) {
	rows, err := db.QueryContext(ctx, `SELECT name FROM pragma_table_list
 WHERE schema='main' AND type='table' AND name NOT LIKE 'sqlite_%' ORDER BY name`)
	if err != nil {
		return nil, err
	}
	var names []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			rows.Close()
			return nil, err
		}
		names = append(names, name)
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	out := make(map[string]int, len(names))
	for _, name := range names {
		var count int
		if err := db.QueryRowContext(ctx, `SELECT count(*) FROM "`+strings.ReplaceAll(name, `"`, `""`)+`"`).Scan(&count); err != nil {
			return nil, err
		}
		out[name] = count
	}
	return out, nil
}
