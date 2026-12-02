package native

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/sys/unix"
	"modernc.org/sqlite"
	_ "modernc.org/sqlite/vec"
)

type sqliteStore struct {
	writerDB, readerDB *sql.DB
	path               string
	dirStat, mainStat  unix.Stat_t
	closed             atomic.Bool
	once               sync.Once
	closeErr           error
}

func OpenStore(ctx context.Context, path string, maxReadConns int) (Store, error) {
	return openStore(ctx, path, maxReadConns, nil)
}

func openStore(ctx context.Context, path string, maxReadConns int, afterSidecarCheck func()) (Store, error) {
	path, err := filepath.Abs(path)
	if err != nil {
		return nil, err
	}
	dirFD, preDir, err := ensureSQLiteDir(filepath.Dir(path))
	if err != nil {
		return nil, fmt.Errorf("prepare SQLite directory: %w", err)
	}
	dsn := (&url.URL{Scheme: "file", Path: path}).String()
	preMain, err := prepareSQLiteFiles(ctx, dirFD, path, dsn, afterSidecarCheck)
	if err != nil {
		return nil, err
	}
	dsn += "?_pragma=foreign_keys(1)&_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)&_pragma=synchronous(NORMAL)&_pragma=journal_size_limit(4194304)&_pragma=cache_size(-8192)&_pragma=temp_store(MEMORY)"
	writer, err := sql.Open("sqlite", dsn+"&_txlock=immediate")
	if err != nil {
		return nil, err
	}
	reader, err := sql.Open("sqlite", dsn+"&mode=ro")
	if err != nil {
		return nil, errors.Join(err, writer.Close())
	}
	if maxReadConns <= 0 {
		maxReadConns = DefaultMaxReadConns
	}
	writer.SetMaxOpenConns(1)
	reader.SetMaxOpenConns(maxReadConns)
	reader.SetMaxIdleConns(maxReadConns)
	s := &sqliteStore{writerDB: writer, readerDB: reader, path: path, dirStat: preDir, mainStat: preMain}
	if err := pingSQLiteContext(ctx, writer); err != nil {
		return nil, errors.Join(err, writer.Close(), reader.Close())
	}
	if err := verifySQLiteFiles(path, &preDir, &preMain); err != nil {
		return nil, errors.Join(err, writer.Close(), reader.Close())
	}
	err = s.verifyOrUpgradeSchema(ctx)
	if err == nil {
		err = verifySQLiteFiles(path, &preDir, &preMain)
	}
	if err == nil {
		err = s.VerifyExtensions(ctx)
	}
	if err != nil {
		return nil, errors.Join(err, writer.Close(), reader.Close())
	}
	return s, nil
}

func pingSQLiteContext(ctx context.Context, db *sql.DB) error {
	deadline := time.Now().Add(5 * time.Second)
	// A WAL lock upgrade can return SQLITE_BUSY immediately during database creation.
	for delay := 10 * time.Millisecond; ; delay = min(delay*2+5*time.Millisecond, 50*time.Millisecond) {
		err := db.PingContext(ctx)
		if err == nil {
			return nil
		}
		var se *sqlite.Error
		if !errors.As(err, &se) || se.Code()&0xff != 5 {
			return err
		}
		if remaining := time.Until(deadline); remaining > 0 {
			timer := time.NewTimer(min(delay, remaining))
			select {
			case <-ctx.Done():
				timer.Stop()
				return ctx.Err()
			case <-timer.C:
			}
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if !time.Now().Before(deadline) {
			return err
		}
	}
}

const sqliteDirFlags = unix.O_RDONLY | unix.O_DIRECTORY | unix.O_NOFOLLOW | unix.O_CLOEXEC

func normalizeDarwinRootPrefix(dir string) string {
	if runtime.GOOS == "darwin" {
		for _, prefix := range []string{"/tmp", "/var", "/etc"} {
			if dir == prefix || strings.HasPrefix(dir, prefix+"/") {
				if resolved, err := filepath.EvalSymlinks(prefix); err == nil && resolved == "/private"+prefix {
					return "/private" + dir
				}
			}
		}
	}
	return dir
}

func openChildDirNoFollow(parentFD int, name string) (int, error) {
	fd, err := unix.Openat(parentFD, name, sqliteDirFlags, 0)
	if errors.Is(err, unix.ENOTDIR) {
		var entry unix.Stat_t
		if unix.Fstatat(parentFD, name, &entry, unix.AT_SYMLINK_NOFOLLOW) == nil && entry.Mode&unix.S_IFMT == unix.S_IFLNK {
			err = unix.ELOOP
		}
	}
	return fd, err
}

func walkSQLiteDir(dir string, create bool) (int, unix.Stat_t, error) {
	absDir, err := filepath.Abs(dir)
	if err != nil {
		return -1, unix.Stat_t{}, err
	}
	absDir = normalizeDarwinRootPrefix(filepath.Clean(absDir))
	curFD, err := unix.Open("/", sqliteDirFlags, 0)
	if err != nil {
		return -1, unix.Stat_t{}, err
	}
	for _, seg := range strings.Split(strings.TrimPrefix(absDir, "/"), "/") {
		if seg == "" || seg == "." {
			continue
		}
		nextFD, err := openChildDirNoFollow(curFD, seg)
		if create && errors.Is(err, unix.ENOENT) {
			if mkErr := unix.Mkdirat(curFD, seg, 0o700); mkErr != nil && !errors.Is(mkErr, unix.EEXIST) {
				_ = unix.Close(curFD)
				return -1, unix.Stat_t{}, mkErr
			}
			nextFD, err = openChildDirNoFollow(curFD, seg)
		}
		if err != nil {
			_ = unix.Close(curFD)
			return -1, unix.Stat_t{}, err
		}
		_ = unix.Close(curFD)
		curFD = nextFD
	}
	return statSQLiteDir(curFD, nil)
}

func openDirNoFollow(dir string) (int, unix.Stat_t, error) {
	return walkSQLiteDir(dir, false)
}

func ensureSQLiteDir(dir string) (int, unix.Stat_t, error) {
	return walkSQLiteDir(dir, true)
}

func statSQLiteDir(fd int, err error) (int, unix.Stat_t, error) {
	var st unix.Stat_t
	if err != nil {
		return -1, st, err
	}
	if err := unix.Fstat(fd, &st); err != nil {
		return -1, unix.Stat_t{}, errors.Join(err, unix.Close(fd))
	}
	return fd, st, nil
}

func prepareSQLiteFiles(ctx context.Context, dirFD int, path, dsn string, afterSidecarCheck func()) (_ unix.Stat_t, err error) {
	defer func() { err = errors.Join(err, unix.Close(dirFD)) }()
	base := filepath.Base(path)
	// Validate the paths before SQLite opens them. Reject unsupported databases
	// before preparing sidecars or allowing the writer to switch to WAL.
	var existing unix.Stat_t
	var hasWAL, hasSHM bool
	for _, suffix := range []string{"", "-wal", "-shm"} {
		var st unix.Stat_t
		err := unix.Fstatat(dirFD, base+suffix, &st, unix.AT_SYMLINK_NOFOLLOW)
		if errors.Is(err, unix.ENOENT) {
			continue
		}
		if err != nil {
			return unix.Stat_t{}, err
		}
		switch st.Mode & unix.S_IFMT {
		case unix.S_IFLNK:
			return unix.Stat_t{}, fmt.Errorf("open SQLite file %q: %w", path+suffix, unix.ELOOP)
		case unix.S_IFREG:
			switch suffix {
			case "":
				existing = st
			case "-wal":
				hasWAL = true
			case "-shm":
				hasSHM = true
			}
		default:
			return unix.Stat_t{}, fmt.Errorf("SQLite entry %q must be a regular file", path+suffix)
		}
	}
	if afterSidecarCheck != nil {
		afterSidecarCheck()
	}
	if existing.Mode != 0 {
		if err := inspectSQLiteSchema(ctx, dsn, !hasWAL && !hasSHM); err != nil {
			return unix.Stat_t{}, err
		}
	}
	main, err := prepareSQLiteFileAt(dirFD, path, base)
	if err != nil {
		return unix.Stat_t{}, err
	}
	if existing.Mode != 0 && (existing.Dev != main.Dev || existing.Ino != main.Ino) {
		return unix.Stat_t{}, fmt.Errorf("invalid or replaced SQLite file %q", path)
	}
	for _, suffix := range []string{"-wal", "-shm"} {
		if _, err := prepareSQLiteFileAt(dirFD, path+suffix, base+suffix); err != nil {
			return unix.Stat_t{}, err
		}
	}
	return main, nil
}

func prepareSQLiteFileAt(dirFD int, fullPath, name string) (unix.Stat_t, error) {
	for attempt := 0; attempt < 8; attempt++ {
		var st unix.Stat_t
		err := unix.Fstatat(dirFD, name, &st, unix.AT_SYMLINK_NOFOLLOW)
		if err == nil {
			// Closing a descriptor for an existing file can release SQLite's POSIX locks.
			if st.Mode&unix.S_IFMT == unix.S_IFLNK {
				return unix.Stat_t{}, fmt.Errorf("open SQLite file %q: %w", fullPath, unix.ELOOP)
			}
			if st.Mode&unix.S_IFMT != unix.S_IFREG {
				return unix.Stat_t{}, fmt.Errorf("SQLite entry %q must be a regular file", fullPath)
			}
			if st.Mode&0o7777 != 0o600 {
				err := unix.Fchmodat(dirFD, name, 0o600, unix.AT_SYMLINK_NOFOLLOW)
				if errors.Is(err, unix.ENOENT) {
					continue
				}
				if err != nil {
					return unix.Stat_t{}, err
				}
				var updated unix.Stat_t
				err = unix.Fstatat(dirFD, name, &updated, unix.AT_SYMLINK_NOFOLLOW)
				if errors.Is(err, unix.ENOENT) {
					continue
				}
				if err != nil {
					return unix.Stat_t{}, err
				}
				if updated.Mode&unix.S_IFMT != unix.S_IFREG || updated.Mode&0o7777 != 0o600 ||
					updated.Dev != st.Dev || updated.Ino != st.Ino {
					return unix.Stat_t{}, fmt.Errorf("invalid or replaced SQLite file %q", fullPath)
				}
				st = updated
			}
			return st, nil
		}
		if !errors.Is(err, unix.ENOENT) {
			return unix.Stat_t{}, fmt.Errorf("open SQLite file %q: %w", fullPath, err)
		}

		fd, err := unix.Openat(dirFD, name, unix.O_RDWR|unix.O_CREAT|unix.O_EXCL|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0o600)
		if errors.Is(err, unix.EEXIST) {
			continue
		}
		if err != nil {
			return unix.Stat_t{}, fmt.Errorf("open SQLite file %q: %w", fullPath, err)
		}
		statErr := unix.Fstat(fd, &st)
		if statErr == nil && st.Mode&0o7777 != 0o600 {
			statErr = unix.Fchmod(fd, 0o600)
		}
		closeErr := unix.Close(fd)
		if err := errors.Join(statErr, closeErr); err != nil {
			return unix.Stat_t{}, err
		}
		if st.Mode&unix.S_IFMT != unix.S_IFREG {
			return unix.Stat_t{}, fmt.Errorf("SQLite entry %q must be a regular file", fullPath)
		}
		return st, nil
	}
	return unix.Stat_t{}, fmt.Errorf("open SQLite file %q: %w", fullPath, unix.EAGAIN)
}

// An independent descriptor close can release SQLite's POSIX record locks.
func verifySQLiteFiles(path string, expectedDir, expectedMain *unix.Stat_t) error {
	dirFD, dirSt, err := openDirNoFollow(filepath.Dir(path))
	if err != nil {
		return err
	}
	defer unix.Close(dirFD)

	if expectedDir != nil && (dirSt.Dev != expectedDir.Dev || dirSt.Ino != expectedDir.Ino) {
		return fmt.Errorf("invalid or replaced SQLite directory %q", filepath.Dir(path))
	}

	base := filepath.Base(path)
	for _, suffix := range []string{"", "-wal", "-shm"} {
		name := base + suffix
		var st unix.Stat_t
		err := unix.Fstatat(dirFD, name, &st, unix.AT_SYMLINK_NOFOLLOW)
		if suffix != "" && errors.Is(err, unix.ENOENT) {
			continue
		}
		if err != nil {
			return err
		}
		if st.Mode&unix.S_IFMT != unix.S_IFREG {
			return fmt.Errorf("invalid or replaced SQLite file %q", path+suffix)
		}
		if suffix == "" && expectedMain != nil && (st.Dev != expectedMain.Dev || st.Ino != expectedMain.Ino) {
			return fmt.Errorf("invalid or replaced SQLite file %q", path)
		}
		if st.Mode&0o7777 == 0o600 {
			continue
		}

		if err := unix.Fchmodat(dirFD, name, 0o600, unix.AT_SYMLINK_NOFOLLOW); err != nil {
			return err
		}
		var updated unix.Stat_t
		if err := unix.Fstatat(dirFD, name, &updated, unix.AT_SYMLINK_NOFOLLOW); err != nil {
			return err
		}
		if updated.Mode&unix.S_IFMT != unix.S_IFREG || updated.Mode&0o7777 != 0o600 ||
			updated.Dev != st.Dev || updated.Ino != st.Ino {
			return fmt.Errorf("invalid or replaced SQLite file %q", path+suffix)
		}
	}
	return nil
}

func (s *sqliteStore) Writer() *sql.DB { return s.writerDB }
func (s *sqliteStore) Reader() *sql.DB { return s.readerDB }
func (s *sqliteStore) WithWriteTx(ctx context.Context, fn func(*sql.Tx) error) error {
	if s.closed.Load() {
		return ErrEngineClosed
	}
	for attempt := 0; ; attempt++ {
		tx, err := s.writerDB.BeginTx(ctx, nil)
		if err == nil {
			return finishTx(tx, fn)
		}
		var se *sqlite.Error
		if attempt >= 2 || !errors.As(err, &se) || se.Code()&255 != 5 {
			return err
		}
		timer := time.NewTimer(time.Duration(attempt+1) * 25 * time.Millisecond)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
	}
}
func (s *sqliteStore) WithReadTx(ctx context.Context, fn func(*sql.Tx) error) error {
	if s.closed.Load() {
		return ErrEngineClosed
	}
	tx, err := s.readerDB.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return err
	}
	return finishTx(tx, fn)
}
func finishTx(tx *sql.Tx, fn func(*sql.Tx) error) error {
	defer tx.Rollback()
	if err := fn(tx); err != nil {
		return err
	}
	return tx.Commit()
}
func (s *sqliteStore) VerifyExtensions(ctx context.Context) error {
	return s.WithReadTx(ctx, func(tx *sql.Tx) error {
		var version string
		if err := tx.QueryRowContext(ctx, "SELECT vec_version()").Scan(&version); err != nil {
			return err
		}
		var count int
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM chunks_fts WHERE chunks_fts MATCH '"nativeextensionprobe"'`).Scan(&count); err != nil {
			return err
		}
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM graph_fts WHERE graph_fts MATCH '"nativeextensionprobe"'`).Scan(&count); err != nil {
			return err
		}
		rows, err := tx.QueryContext(ctx, `SELECT DISTINCT e.dims FROM embedding_spaces e JOIN datasets d
 ON e.id=d.embed_active_space_id OR e.id=d.embed_building_space_id`)
		if err != nil {
			return err
		}
		dimensions, err := collectRows(rows, func(rows *sql.Rows) (int, error) {
			var dim int
			err := rows.Scan(&dim)
			return dim, err
		})
		if err != nil {
			return err
		}
		for _, dims := range dimensions {
			table, err := vecTable(dims)
			if err != nil {
				return err
			}
			var id int64
			err = tx.QueryRowContext(ctx, "SELECT chunk_id FROM "+table+" LIMIT 1").Scan(&id)
			if err != nil && !isMissing(err) {
				return err
			}
			graphTable, err := graphVecTable(dims)
			if err != nil {
				return err
			}
			exists, err := migrationTableExists(ctx, tx, graphTable)
			if err != nil {
				return err
			}
			if exists {
				err = tx.QueryRowContext(ctx, "SELECT graph_vec_id FROM "+graphTable+" LIMIT 1").Scan(&id)
				if err != nil && !isMissing(err) {
					return err
				}
			}
		}
		return nil
	})
}
func (s *sqliteStore) CheckpointPassive(ctx context.Context) error {
	if s.closed.Load() {
		return ErrEngineClosed
	}
	return s.checkpoint(ctx)
}
func (s *sqliteStore) checkpoint(ctx context.Context) error {
	var busy, frames, written int
	err := s.writerDB.QueryRowContext(ctx, "PRAGMA wal_checkpoint(PASSIVE)").Scan(&busy, &frames, &written)
	if err != nil {
		err = fmt.Errorf("passive checkpoint: %w", err)
	}
	return errors.Join(err, verifySQLiteFiles(s.path, &s.dirStat, &s.mainStat))
}
func (s *sqliteStore) Close() error {
	s.once.Do(func() {
		s.closed.Store(true)
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		s.closeErr = errors.Join(s.checkpoint(ctx), s.readerDB.Close(), s.writerDB.Close())
	})
	return s.closeErr
}
