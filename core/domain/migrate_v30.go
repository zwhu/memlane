package domain

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"database/sql/driver"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/zwhu/memlane/core/domain/internal/privatesqlite"
	"github.com/zwhu/memlane/core/domain/legacymigrate"
	"github.com/zwhu/memlane/kit/daemon"
	"modernc.org/sqlite"
)

//go:embed migrate_v30_rows.sql
var migrateV30Rows string

const (
	v30JournalName    = ".migrate-v30.journal"
	v30DomainName     = "memlane.sqlite3"
	v30NativeName     = "memory.sqlite3"
	v30GenerationName = "store-generation.json"
)

type UnifiedMigrationReport struct {
	AlreadyMigrated                                                    bool
	DomainVersion, NativeVersion                                       int
	DiscardedStagedGroups, FilteredGraphSources, QuarantinedRawEntries int
	BackupDir                                                          string
	Tables                                                             map[string]UnifiedTableDigest
}

type v30FileIdentity struct {
	Device, Inode uint64
	SHA256        string
}

type v30Journal struct {
	Stage, WorkDir         string
	Domain, Native, Target v30FileIdentity
	Report                 UnifiedMigrationReport
}

func init() {
	sqlite.MustRegisterDeterministicScalarFunction("memlane_v30_tuple", 3, func(_ *sqlite.FunctionContext, args []driver.Value) (driver.Value, error) {
		raw, err := json.Marshal(args)
		return fmt.Sprintf("%x", sha256.Sum256(raw)), err
	})
	sqlite.MustRegisterDeterministicScalarFunction("memlane_v30_sort", 1, func(_ *sqlite.FunctionContext, args []driver.Value) (driver.Value, error) {
		raw, _ := args[0].(string)
		raw = strings.Replace(strings.TrimSpace(raw), " ", "T", 1)
		for _, layout := range []string{time.RFC3339Nano, "2006-01-02T15:04:05"} {
			if stamp, err := time.Parse(layout, raw); err == nil && !stamp.IsZero() {
				switch {
				case stamp.Before(time.Unix(0, math.MinInt64+1)):
					return int64(math.MaxInt64), nil
				case stamp.After(time.Unix(0, math.MaxInt64)):
					return int64(-math.MaxInt64), nil
				default:
					return -stamp.UnixNano(), nil
				}
			}
		}
		return int64(0), nil
	})
}

// V30NativeUpgrade upgrades an isolated copy through the existing Native migration chain.
type V30NativeUpgrade func(context.Context, string) error

// MigrateV30 performs an explicit offline upgrade of a stopped native store.
func MigrateV30(ctx context.Context, root string, upgrade ...V30NativeUpgrade) (UnifiedMigrationReport, error) {
	return migrateV30(ctx, root, nil, upgrade...)
}

func migrateV30(ctx context.Context, root string, boundary func(string) error, upgrade ...V30NativeUpgrade) (_ UnifiedMigrationReport, err error) {
	root, err = sqliteAbsolutePath(root)
	if err != nil {
		return UnifiedMigrationReport{}, err
	}
	if isV30OfficialStorePath(root) {
		return UnifiedMigrationReport{}, fmt.Errorf("historical store location: %w", ErrConflict)
	}
	root, err = filepath.EvalSymlinks(root)
	if err != nil {
		return UnifiedMigrationReport{}, err
	}
	if err := rejectV30HistoricalRoot(root); err != nil {
		return UnifiedMigrationReport{}, err
	}
	lock, err := daemon.AcquireOwner(root)
	if err != nil {
		return UnifiedMigrationReport{}, err
	}
	defer func() { err = errors.Join(err, lock.Release()) }()
	root = lock.StoreRoot()
	upgradeLock, err := daemon.AcquireUpgradeLock(root)
	if err != nil {
		return UnifiedMigrationReport{}, err
	}
	defer func() { err = errors.Join(err, upgradeLock.Release()) }()
	journalPath := filepath.Join(root, v30JournalName)
	j, err := loadV30Journal(journalPath)
	if err == nil {
		switch j.Stage {
		case "preparing":
			if err := clearV30Journal(root, j); err != nil {
				return j.Report, err
			}
		case "rolling_back":
			return j.Report, errors.Join(fmt.Errorf("migration rolled back: %w", ErrConflict), rollbackV30(root, j))
		default:
			return j.Report, finishV30(ctx, root, j, boundary)
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return UnifiedMigrationReport{}, err
	}
	if published, err := loadV30Journal(filepath.Join(root, v30GenerationName)); err == nil {
		published.Report.AlreadyMigrated = true
		db, err := openUnifiedReader(filepath.Join(root, v30DomainName), false)
		if err != nil {
			return published.Report, err
		}
		defer db.Close()
		return published.Report, unifiedVersion(ctx, db, false)
	} else if !errors.Is(err, os.ErrNotExist) {
		return UnifiedMigrationReport{}, err
	}
	j, err = prepareV30(ctx, root, boundary, upgrade...)
	if err != nil {
		return j.Report, err
	}
	return j.Report, finishV30(ctx, root, j, boundary)
}

func isV30OfficialStorePath(root string) bool {
	path := "/" + strings.TrimPrefix(filepath.ToSlash(filepath.Clean(root)), "/")
	const protected = "/.local/daily/official-store"
	return strings.HasSuffix(path, protected) || strings.Contains(path, protected+"/")
}

func rejectV30HistoricalRoot(root string) error {
	if isV30OfficialStorePath(root) {
		return fmt.Errorf("historical store location: %w", ErrConflict)
	}
	protected := []string{".local/daily/official-store"}
	if home, err := os.UserHomeDir(); err == nil {
		protected = append(protected, filepath.Join(home, ".memlane", "library"))
	}
	for _, path := range protected {
		abs, err := filepath.Abs(path)
		if err != nil {
			return err
		}
		if resolved, err := filepath.EvalSymlinks(abs); err == nil {
			abs = resolved
		}
		if root == abs || strings.HasPrefix(root, abs+string(filepath.Separator)) {
			return fmt.Errorf("historical store location: %w", ErrConflict)
		}
	}
	for _, name := range []string{"cognee_db", "cache.db", "system/databases/cognee_db", "system/databases/cache.db", "cognee.lancedb", "cognee_graph_kuzu"} {
		if _, err := os.Lstat(filepath.Join(root, name)); !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("historical store marker: %w", ErrConflict)
		}
	}
	return nil
}

func prepareV30(ctx context.Context, root string, boundary func(string) error, upgrade ...V30NativeUpgrade) (j v30Journal, err error) {
	domainPath, nativePath := filepath.Join(root, v30DomainName), filepath.Join(root, v30NativeName)
	for _, path := range []string{domainPath, nativePath} {
		if err := requireV30Regular(path); err != nil {
			return j, err
		}
	}
	j.Report.DomainVersion, err = readStoreVersion(ctx, domainPath)
	if err != nil {
		return j, err
	}
	j.Report.NativeVersion, err = nativeV30SourceVersion(ctx, nativePath)
	if err != nil {
		return j, err
	}
	if j.Report.DomainVersion < 1 || j.Report.DomainVersion > 29 || !supportedV30Native(j.Report.NativeVersion, len(upgrade) == 1 && upgrade[0] != nil) {
		return j, fmt.Errorf("unsupported migration source versions %d/%d: %w", j.Report.DomainVersion, j.Report.NativeVersion, ErrConflict)
	}
	for _, path := range []string{domainPath, nativePath} {
		if err := checkpointV30File(path); err != nil {
			return j, err
		}
	}
	j.Domain, err = v30Identity(domainPath)
	if err != nil {
		return j, err
	}
	j.Native, err = v30Identity(nativePath)
	if err != nil {
		return j, err
	}
	work, err := os.MkdirTemp(root, ".migrate-v30-")
	if err != nil {
		return j, err
	}
	j.WorkDir = filepath.Base(work)
	publishing := false
	defer func() {
		if err != nil && !publishing {
			err = errors.Join(err, os.RemoveAll(work))
		}
	}()
	j.Stage = "preparing"
	j.Report.BackupDir = filepath.Join("backups", fmt.Sprintf("v%d-v%d-%s-%s", j.Report.DomainVersion, j.Report.NativeVersion, j.Domain.SHA256[:8], j.Native.SHA256[:8]))
	if err := writeV30JSON(root, v30JournalName, j); err != nil {
		return j, err
	}
	defer func() {
		if err != nil && !publishing {
			err = errors.Join(err, clearV30Journal(root, j))
		}
	}()
	src := filepath.Join(work, "src")
	if err := os.Mkdir(src, 0o700); err != nil {
		return j, err
	}
	if _, err := snapshotLegacyFiles(root, src, []string{v30DomainName, v30NativeName}); err != nil {
		return j, err
	}
	if err := checkV30Digest(filepath.Join(src, v30DomainName), j.Domain); err != nil {
		return j, err
	}
	if err := checkV30Digest(filepath.Join(src, v30NativeName), j.Native); err != nil {
		return j, err
	}
	target := filepath.Join(work, v30DomainName)
	if err := buildV30(ctx, src, target, &j.Report, boundary, upgrade...); err != nil {
		return j, err
	}
	j.Target, err = v30Identity(target)
	if err != nil {
		return j, err
	}
	if err := saveV30Backup(root, j); err != nil {
		return j, err
	}
	if err := syncPath(work); err != nil {
		return j, err
	}
	publishing = true
	j.Stage = "committing"
	if err := writeV30JSON(root, v30JournalName, j); err != nil {
		return j, err
	}
	return j, nil

}

func saveV30Backup(root string, j v30Journal) error {
	backup := filepath.Join(root, j.Report.BackupDir)
	fd, _, err := privatesqlite.EnsureDir(backup)
	if err != nil {
		return err
	}
	syscall.Close(fd)
	for name, expected := range map[string]v30FileIdentity{v30DomainName: j.Domain, v30NativeName: j.Native} {
		dst := filepath.Join(backup, name)
		if _, err := os.Lstat(dst); errors.Is(err, os.ErrNotExist) {
			src := filepath.Join(root, name)
			info, err := os.Lstat(src)
			if err != nil {
				return err
			}
			tmp, err := os.MkdirTemp(filepath.Dir(backup), ".v30-backup-")
			if err != nil {
				return err
			}
			defer os.RemoveAll(tmp)
			staged := filepath.Join(tmp, name)
			if err := copyLegacyFile(src, staged, info); err != nil {
				return err
			}
			if err := errors.Join(os.Chmod(staged, 0o444), syncPath(staged)); err != nil {
				return err
			}
			if err := os.Rename(staged, dst); err != nil {
				return err
			}
		}
		if err := checkV30Digest(dst, expected); err != nil {
			return err
		}
	}
	return errors.Join(os.Chmod(backup, 0o500), syncPath(backup), syncPath(filepath.Dir(backup)), syncPath(root))
}

func finishV30(ctx context.Context, root string, j v30Journal, boundary func(string) error) error {
	domain, native := filepath.Join(root, v30DomainName), filepath.Join(root, v30NativeName)
	identity, err := v30Identity(domain)
	if err != nil {
		return err
	}
	if identity == j.Domain {
		if err := checkV30Frozen(native, j.Native); err != nil {
			return err
		}
		target := filepath.Join(root, j.WorkDir, v30DomainName)
		if err := checkV30Identity(target, j.Target); err != nil {
			return err
		}
		if err := checkV30Frozen(domain, j.Domain); err != nil {
			return err
		}
		if err := removeV30Sidecars(domain); err != nil {
			return err
		}
		if err := v30Boundary(ctx, boundary, "before-rename"); err != nil {
			return err
		}
		if err := os.Rename(target, domain); err != nil {
			return err
		}
		if err := syncPath(root); err != nil {
			return err
		}
		if err := v30Boundary(ctx, boundary, "after-rename"); err != nil {
			return err
		}
	} else if err := checkV30Frozen(domain, j.Target); err != nil {
		return fmt.Errorf("domain database changed during migration: %w", ErrConflict)
	}
	backup := filepath.Join(root, j.Report.BackupDir)
	if err := checkV30Digest(filepath.Join(backup, v30DomainName), j.Domain); err != nil {
		return err
	}
	if err := checkV30Digest(filepath.Join(backup, v30NativeName), j.Native); err != nil {
		return err
	}
	if err := checkV30Frozen(native, j.Native); err == nil {
		if err := removeV30Sidecars(native); err != nil {
			return err
		}
		if err := os.Remove(native); err != nil {
			return err
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err := syncPath(root); err != nil {
		return err
	}
	if err := VerifyUnifiedMigration(ctx, domain, j.Report); err != nil {
		if ctx.Err() != nil {
			return err
		}
		j.Stage = "rolling_back"
		if journalErr := writeV30JSON(root, v30JournalName, j); journalErr != nil {
			return errors.Join(err, journalErr)
		}
		return errors.Join(err, rollbackV30(root, j))
	}
	j.Stage = "published"
	if err := writeV30JSON(root, v30GenerationName, j); err != nil {
		return err
	}
	return clearV30Journal(root, j)
}

func rollbackV30(root string, j v30Journal) error {
	for _, name := range []string{v30NativeName, v30DomainName} {
		src := filepath.Join(root, j.Report.BackupDir, name)
		identity := j.Native
		if name == v30DomainName {
			identity = j.Domain
		}
		if err := checkV30Digest(src, identity); err != nil {
			return err
		}
		dst := filepath.Join(root, name)
		if current, err := v30Identity(dst); err == nil {
			if current.SHA256 == identity.SHA256 {
				continue
			}
			if name != v30DomainName || current != j.Target {
				return ErrConflict
			}
		} else if !errors.Is(err, os.ErrNotExist) {
			return err
		}
		tmp, err := os.MkdirTemp(root, ".v30-restore-")
		if err != nil {
			return err
		}
		defer os.RemoveAll(tmp)
		info, err := os.Stat(src)
		if err != nil {
			return err
		}
		staged := filepath.Join(tmp, name)
		if err := copyLegacyFile(src, staged, info); err != nil {
			return err
		}
		if name == v30DomainName {
			if err := checkV30Frozen(dst, j.Target); err != nil {
				return err
			}
		}
		if err := removeV30Sidecars(dst); err != nil {
			return err
		}
		if err := os.Rename(staged, dst); err != nil {
			return err
		}
		if err := syncPath(root); err != nil {
			return err
		}
	}
	return clearV30Journal(root, j)
}

func clearV30Journal(root string, j v30Journal) error {
	if err := os.RemoveAll(filepath.Join(root, j.WorkDir)); err != nil {
		return err
	}
	if err := os.Remove(filepath.Join(root, v30JournalName)); err != nil {
		return err
	}
	return syncPath(root)

}

func requireV30Regular(path string) error {
	for _, suffix := range []string{"", "-wal", "-shm", "-journal"} {
		info, err := os.Lstat(path + suffix)
		if suffix != "" && errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return err
		}
		if !info.Mode().IsRegular() {
			return ErrInvalidArgument
		}
	}
	return nil
}

func nativeV30SourceVersion(ctx context.Context, path string) (int, error) {
	db, err := openMigrationSQLite(path, "ro")
	if err != nil {
		return 0, err
	}
	defer db.Close()
	var v int
	err = db.QueryRowContext(ctx, "PRAGMA user_version").Scan(&v)
	return v, err
}

func checkpointV30File(path string) error {
	db, err := openMigrationSQLite(path, "rw")
	if err != nil {
		return err
	}
	return errors.Join(checkpointMigrationDB(db), db.Close())
}

func removeV30Sidecars(path string) error {
	for _, suffix := range []string{"-wal", "-shm", "-journal"} {
		if err := syscall.Unlink(path + suffix); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	return nil
}

func v30Identity(path string) (v30FileIdentity, error) {
	fd, err := syscall.Open(path, syscall.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK|syscall.O_CLOEXEC, 0)
	if err != nil {
		return v30FileIdentity{}, err
	}
	file := os.NewFile(uintptr(fd), path)
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return v30FileIdentity{}, err
	}
	if !info.Mode().IsRegular() {
		return v30FileIdentity{}, ErrInvalidArgument
	}
	stat := info.Sys().(*syscall.Stat_t)
	h := sha256.New()
	_, err = io.Copy(h, file)
	return v30FileIdentity{uint64(stat.Dev), uint64(stat.Ino), fmt.Sprintf("%x", h.Sum(nil))}, err
}

func checkV30Identity(path string, want v30FileIdentity) error {
	got, err := v30Identity(path)
	if err != nil {
		return err
	}
	if got != want {
		return fmt.Errorf("migration file identity changed: %w", ErrConflict)
	}
	return nil
}

func checkV30Frozen(path string, want v30FileIdentity) error {
	if err := checkV30Identity(path, want); err != nil {
		return err
	}
	for _, suffix := range []string{"-wal", "-journal", "-shm"} {
		info, err := os.Lstat(path + suffix)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return err
		}
		if !info.Mode().IsRegular() || suffix != "-shm" && info.Size() != 0 {
			return fmt.Errorf("migration source has a nonempty journal: %w", ErrConflict)
		}
	}
	return nil
}

func checkV30Digest(path string, want v30FileIdentity) error {
	got, err := v30Identity(path)
	if err != nil {
		return err
	}
	if got.SHA256 != want.SHA256 {
		return fmt.Errorf("migration backup digest mismatch: %w", ErrConflict)
	}
	return nil
}

func loadV30Journal(path string) (j v30Journal, err error) {
	info, err := os.Lstat(path)
	if err != nil {
		return j, err
	}
	if !info.Mode().IsRegular() {
		return j, ErrInvalidArgument
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return j, err
	}
	if err := json.Unmarshal(data, &j); err != nil {
		return j, err
	}
	if (j.Stage != "preparing" && j.Stage != "committing" && j.Stage != "rolling_back" && j.Stage != "published") ||
		!strings.HasPrefix(j.WorkDir, ".migrate-v30-") || filepath.Base(j.WorkDir) != j.WorkDir ||
		filepath.Dir(j.Report.BackupDir) != "backups" || !strings.HasPrefix(filepath.Base(j.Report.BackupDir), "v") {
		return j, ErrInvalidArgument
	}
	return j, nil
}

func writeV30JSON(dir, name string, value any) error {
	f, err := os.CreateTemp(dir, ".v30-json-")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	if err := errors.Join(json.NewEncoder(f).Encode(value), f.Sync(), f.Close()); err != nil {
		return err
	}
	if err := os.Rename(f.Name(), filepath.Join(dir, name)); err != nil {
		return err
	}
	return syncPath(dir)
}

func v30Boundary(ctx context.Context, fn func(string) error, stage string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if fn != nil {
		return fn(stage)
	}
	return nil
}

func buildV30(ctx context.Context, src, target string, report *UnifiedMigrationReport, boundary func(string) error, upgrade ...V30NativeUpgrade) (err error) {
	domainPath, nativePath := filepath.Join(src, v30DomainName), filepath.Join(src, v30NativeName)
	if report.DomainVersion < 29 {
		if err := legacymigrate.UpgradeDomainToV29(ctx, domainPath); err != nil {
			return err
		}
	}
	if report.NativeVersion < 8 && len(upgrade) == 1 && upgrade[0] != nil {
		if err := upgrade[0](ctx, nativePath); err != nil {
			return err
		}
	} else if report.NativeVersion == 7 {
		if err := upgradeV30NativeCopy(ctx, nativePath); err != nil {
			return err
		}
	}
	store, err := OpenUnifiedStore(target)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, store.Close()) }()
	for _, source := range []struct{ alias, path string }{{"old_domain", domainPath}, {"old_native", nativePath}} {
		if err := execSQL(ctx, store.Writer(), "ATTACH DATABASE ? AS "+source.alias, source.path); err != nil {
			return err
		}
	}
	if err := store.WriteTx(ctx, func(tx *sql.Tx) error {
		if err := execSQL(ctx, tx, migrateV30Rows); err != nil {
			return fmt.Errorf("convert legacy rows: %w", err)
		}
		for _, item := range []struct {
			out   *int
			query string
		}{
			{&report.DiscardedStagedGroups, "SELECT coalesce(sum(json_array_length(groups_json)),0) FROM old_native.session_extract_work"},
			{&report.FilteredGraphSources, "SELECT (SELECT count(*) FROM old_native.edge_sources)-(SELECT count(*) FROM v30_valid_sources)"},
			{&report.QuarantinedRawEntries, "SELECT count(*) FROM ops_records WHERE kind='migration_quarantine' AND subject_id='raw_entries'"},
		} {
			if err := tx.QueryRowContext(ctx, item.query).Scan(item.out); err != nil {
				return err
			}
		}
		if err := verifyV30Conversion(ctx, tx); err != nil {
			return err
		}
		report.Tables, err = unifiedDigests(ctx, tx)
		return err
	}); err != nil {
		return err
	}
	if err := v30Boundary(ctx, boundary, "before-checkpoint"); err != nil {
		return err
	}
	if err := checkpointMigrationDB(store.Writer()); err != nil {
		return err
	}
	if err := store.Close(); err != nil {
		return err
	}
	if err := removeV30Sidecars(target); err != nil {
		return err
	}
	if err := syncPath(target); err != nil {
		return err
	}
	return v30Boundary(ctx, boundary, "after-checkpoint")
}

func upgradeV30NativeCopy(ctx context.Context, path string) error {
	db, err := openPrivateSQLite(path, true)
	if err != nil {
		return err
	}
	defer db.Close()
	// Compatibility projection of v7 → v8. The temporary checkpoint table
	// is never copied into v30.
	return transact(ctx, db, nil, func(tx *sql.Tx) error {
		return execSQL(ctx, tx, `
DROP TRIGGER IF EXISTS delete_session_extract_work_doc;
CREATE TRIGGER delete_session_extract_work_doc AFTER UPDATE OF lifecycle_state ON documents
WHEN NEW.lifecycle_state <> 'active' AND NEW.lifecycle_state <> OLD.lifecycle_state BEGIN
 DELETE FROM session_extract_work WHERE dataset_id=OLD.dataset_id
 AND EXISTS (SELECT 1 FROM json_each(session_extract_work.references_json) WHERE value='document:'||OLD.id);
END;
DELETE FROM session_extract_work WHERE EXISTS (
 SELECT 1 FROM json_each(session_extract_work.references_json) AS ref
 JOIN documents d ON ref.value='document:'||d.id AND d.dataset_id=session_extract_work.dataset_id
 WHERE d.lifecycle_state<>'active'
);
PRAGMA user_version=8;`)
	})
}

func supportedV30Native(version int, hasLegacyUpgrade bool) bool {
	return version >= 0 && version <= 8 && (version >= 7 || hasLegacyUpgrade)
}
