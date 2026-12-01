package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"

	"golang.org/x/sys/unix"
)

func (m *migration) identify(state, action string) (bool, error) {
	if _, err := private(state, true); errors.Is(err, fs.ErrNotExist) {
		if action == "rollback" {
			return false, errors.New("no matching migration snapshot to roll back")
		}
		if _, err := os.Lstat(m.New); !errors.Is(err, fs.ErrNotExist) && !m.isStoreAlias(m.New, m.Old) {
			if err != nil {
				return false, err
			}
			return false, fmt.Errorf("destination already exists: %s", m.New)
		}
		stat, err := private(m.Old, true)
		m.Device, m.Inode = stat.Dev, stat.Ino
		return false, err
	} else if err != nil {
		return false, err
	}
	data, err := os.ReadFile(filepath.Join(state, "migration.json"))
	if err != nil {
		return false, err
	}
	var saved migration
	if err := json.Unmarshal(data, &saved); err != nil {
		return false, err
	}
	m.Device, m.Inode = saved.Device, saved.Inode
	if *m != saved {
		return false, errors.New("source, destination or configuration paths differ from the recorded migration")
	}
	if m.matches(m.New) && m.isStoreAlias(m.Old, m.New) {
		return true, nil
	}
	if m.matches(m.Old) {
		if _, err := os.Lstat(m.New); errors.Is(err, fs.ErrNotExist) || m.isStoreAlias(m.New, m.Old) || linkIs(m.New, m.New) {
			return false, nil
		}
	}
	return false, errors.New("store names differ from the recorded inode or compatibility link")
}

func (m migration) matches(path string) bool {
	stat, err := private(path, true)
	return err == nil && stat.Dev == m.Device && stat.Ino == m.Inode
}

func linkIs(path, target string) bool {
	value, err := os.Readlink(path)
	return err == nil && value == target
}

func (m migration) ensureBackup(state, root string) error {
	if _, err := private(state, true); err == nil {
		return nil
	} else if !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	staged, err := os.MkdirTemp(filepath.Dir(state), ".library-snapshot-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(staged)
	snapshot := filepath.Join(staged, "store")
	if err := validateStoreSQLite(root, "memlane.sqlite3", true); err != nil {
		return err
	}
	if err := validateStoreSQLite(root, "memory.sqlite3", false); err != nil {
		return err
	}
	if err := unix.Clonefile(root, snapshot, 0); err != nil {
		return fmt.Errorf("clone store snapshot: %w", err)
	}
	probe := filepath.Join(staged, "sqlite-readback")
	if err := os.Mkdir(probe, 0o700); err != nil {
		return err
	}
	if err := verifyClonedSQLite(snapshot, probe, "memlane.sqlite3", true); err != nil {
		return err
	}
	if err := verifyClonedSQLite(snapshot, probe, "memory.sqlite3", false); err != nil {
		return err
	}
	if err := os.RemoveAll(probe); err != nil {
		return err
	}
	for i, path := range m.Configs {
		if err := unix.Clonefile(path, filepath.Join(staged, fmt.Sprintf("runtime-%d.json", i+1)), 0); err != nil {
			return fmt.Errorf("clone runtime configuration: %w", err)
		}
	}
	data, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(staged, "migration.json"), data, 0o600); err != nil {
		return err
	}
	if err := syncFile(filepath.Join(staged, "migration.json")); err != nil {
		return err
	}
	if err := syncDir(staged); err != nil {
		return err
	}
	if err := unix.RenamexNp(staged, state, unix.RENAME_EXCL); err != nil {
		return err
	}
	return syncDir(filepath.Dir(state))
}

func validateStoreSQLite(dir, dbName string, required bool) error {
	database := filepath.Join(dir, dbName)
	_, err := private(database, false)
	missing := !required && errors.Is(err, fs.ErrNotExist)
	if err != nil && !missing {
		return err
	}
	for _, suffix := range []string{"-wal", "-shm"} {
		sidecar := database + suffix
		if missing {
			_, err := os.Lstat(sidecar)
			if err == nil {
				return fmt.Errorf("orphan SQLite sidecar %s exists without its database %s", sidecar, dbName)
			}
			if !errors.Is(err, fs.ErrNotExist) {
				return err
			}
			continue
		}
		if _, err := private(sidecar, false); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
	}
	return nil
}

func verifyClonedSQLite(snapshot, probe, dbName string, required bool) error {
	if err := validateStoreSQLite(snapshot, dbName, required); err != nil {
		return err
	}
	source := filepath.Join(snapshot, dbName)
	if !required {
		if _, err := os.Lstat(source); errors.Is(err, fs.ErrNotExist) {
			return nil
		} else if err != nil {
			return err
		}
	}
	target := filepath.Join(probe, dbName)
	if err := unix.Clonefile(source, target, 0); err != nil {
		return fmt.Errorf("clone %s for SQLite quick_check: %w", dbName, err)
	}
	if err := unix.Clonefile(source+"-wal", target+"-wal", 0); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("clone %s WAL for SQLite quick_check: %w", dbName, err)
	}
	// A closed WAL database can lack both sidecars. SQLite can recreate them
	// in this disposable clone while query_only protects its database contents.
	cmd := exec.Command("/usr/bin/sqlite3", "-batch", "-bail", filepath.Join(probe, dbName),
		"PRAGMA query_only=ON; PRAGMA quick_check(1);")
	output, err := cmd.Output()
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		return fmt.Errorf("SQLite quick_check of cloned %s failed: %w: %.1024s", dbName, err, bytes.TrimSpace(exitErr.Stderr))
	}
	if err != nil {
		return fmt.Errorf("run SQLite quick_check of cloned %s: %w", dbName, err)
	}
	if result := bytes.TrimSpace(output); !bytes.Equal(result, []byte("ok")) {
		return fmt.Errorf("SQLite quick_check of cloned %s failed: %.1024s", dbName, result)
	}
	return nil
}

func (m migration) exchangeName() string {
	sum := sha256.Sum256([]byte(m.Old + "\x00" + m.New))
	return fmt.Sprintf(".library-exchange-%x", sum[:8])
}

func (m migration) isStoreAlias(path, target string) bool {
	name := m.exchangeName()
	return linkIs(path, target) ||
		(linkIs(path, name) && linkIs(filepath.Join(filepath.Dir(path), name), target))
}

func (m migration) checkExchangeLinks() error {
	for _, pair := range [][2]string{{m.Old, m.New}, {m.New, m.Old}} {
		path := filepath.Join(filepath.Dir(pair[0]), m.exchangeName())
		if _, err := os.Lstat(path); errors.Is(err, fs.ErrNotExist) {
			continue
		} else if err != nil {
			return err
		}
		if !linkIs(path, pair[1]) {
			return fmt.Errorf("unrelated exchange entry %s", path)
		}
	}
	return nil
}

func replaceAlias(path, target string) error {
	if linkIs(path, target) {
		return nil
	}
	dir := filepath.Dir(path)
	stage, err := os.MkdirTemp(dir, ".library-alias-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(stage)
	staged := filepath.Join(stage, "alias")
	if err := os.Symlink(target, staged); err != nil {
		return err
	}
	info, err := os.Lstat(path)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		err = unix.RenamexNp(staged, path, unix.RENAME_EXCL)
	case err == nil && info.Mode()&os.ModeSymlink != 0:
		err = os.Rename(staged, path)
	case err == nil:
		return fmt.Errorf("refusing to replace non-symlink alias %s", path)
	}
	if err != nil {
		return err
	}
	return syncDir(dir)
}

func (m migration) prepareExchange(physical, alias string) error {
	name := m.exchangeName()
	for _, pair := range [][2]string{{m.Old, m.New}, {m.New, m.Old}} {
		dir := filepath.Dir(pair[0])
		path := filepath.Join(dir, name)
		if linkIs(path, pair[1]) {
			continue
		}
		if err := os.Symlink(pair[1], path); err != nil {
			return fmt.Errorf("reserve exchange link %s: %w", path, err)
		}
		if err := syncDir(dir); err != nil {
			return err
		}
	}
	if !m.matches(physical) {
		return errors.New("store inode changed before exchange")
	}
	return replaceAlias(alias, name)
}

func (m migration) finishExchange(alias, physical string) error {
	if err := replaceAlias(alias, physical); err != nil {
		return err
	}
	for _, pair := range [][2]string{{m.Old, m.New}, {m.New, m.Old}} {
		dir := filepath.Dir(pair[0])
		path := filepath.Join(dir, m.exchangeName())
		if _, err := os.Lstat(path); errors.Is(err, fs.ErrNotExist) {
			continue
		} else if err != nil {
			return err
		}
		if !linkIs(path, pair[1]) {
			return fmt.Errorf("refusing to remove unrelated exchange entry %s", path)
		}
		if err := os.Remove(path); err != nil {
			return err
		}
		if err := syncDir(dir); err != nil {
			return err
		}
	}
	return nil
}

// The alias follows a relative name present in both parents. When swapped into
// the other parent, that name resolves to the new location of the same inode.
func (m migration) exchangeStore(physical, alias string) error {
	if err := m.prepareExchange(physical, alias); err != nil {
		return err
	}
	if err := unix.RenamexNp(physical, alias, unix.RENAME_SWAP); err != nil {
		return fmt.Errorf("atomic store exchange: %w", err)
	}
	if err := errors.Join(syncDir(filepath.Dir(physical)), syncDir(filepath.Dir(alias))); err != nil {
		return err
	}
	return m.finishExchange(physical, alias)
}

func syncFile(path string) error {
	file, err := os.Open(path)
	if err != nil {
		return err
	}
	defer file.Close()
	return file.Sync()
}

func syncDir(path string) error {
	return syncFile(path)
}

const rollbackMarker = "rolled-back"

func recordRollback(state string) error {
	marker := filepath.Join(state, rollbackMarker)
	file, err := os.OpenFile(marker, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if errors.Is(err, fs.ErrExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if err := file.Close(); err != nil {
		return err
	}
	return syncDir(state)
}

func archiveRolledBackSnapshot(state string) error {
	if _, err := private(filepath.Join(state, rollbackMarker), false); errors.Is(err, fs.ErrNotExist) {
		return nil
	} else if err != nil {
		return err
	}
	parent := filepath.Dir(state)
	archive, err := os.MkdirTemp(parent, ".library-migration-archive-")
	if err != nil {
		return err
	}
	if err := unix.RenamexNp(state, filepath.Join(archive, "snapshot"), unix.RENAME_EXCL); err != nil {
		_ = os.Remove(archive)
		return err
	}
	return errors.Join(syncDir(archive), syncDir(parent))
}
