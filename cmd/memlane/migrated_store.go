package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"syscall"

	"github.com/zwhu/memlane/kit/aiinstaller"
)

// Check the store-move receipt before any startup path can create a store
// directory, open its owner lock, or initialize a substitute SQLite database.
func (cfg runtimeConfig) validateMigratedStore() error {
	home, err := os.UserHomeDir()
	if err != nil {
		return nil
	}
	if resolved, err := filepath.EvalSymlinks(home); err == nil {
		home = resolved
	}
	parent := filepath.Join(home, ".memlane")
	newRoot := filepath.Join(parent, "library")
	state := filepath.Join(parent, ".library-migration")
	paths := []string{cfg.StoreRoot, cfg.OfficialData}
	usesPath := func(root string) bool {
		for _, path := range paths {
			if path == root || canonicalPathForLockKey(path) == root {
				return true
			}
		}
		return false
	}
	if _, err := os.Lstat(state); errors.Is(err, os.ErrNotExist) {
		return nil
	} else if err != nil {
		if usesPath(newRoot) {
			return fmt.Errorf("无法访问记忆库迁移回执: %w", err)
		}
		return nil
	}

	raw, err := aiinstaller.PrivateReadBounded(filepath.Join(state, "migration.json"), 64<<10)
	var receipt struct {
		Old    string `json:"old"`
		New    string `json:"new"`
		Device uint32 `json:"device"`
		Inode  uint64 `json:"inode"`
	}
	if err != nil || json.Unmarshal(raw, &receipt) != nil || receipt.New != newRoot ||
		!filepath.IsAbs(receipt.Old) || receipt.Old == receipt.New || receipt.Inode == 0 {
		if usesPath(newRoot) {
			return errors.New("迁移回执不可读，请核对记忆库和迁移回执后再启动")
		}
		return nil
	}
	if !usesPath(receipt.Old) && !usesPath(receipt.New) {
		return nil
	}
	for _, path := range paths {
		if path == "" {
			continue
		}
		info, err := os.Stat(path)
		if err != nil {
			return fmt.Errorf("无法访问已迁移记忆库 %s: %w", path, err)
		}
		stat, ok := info.Sys().(*syscall.Stat_t)
		if !info.IsDir() || !ok || uint32(stat.Dev) != receipt.Device || stat.Ino != receipt.Inode {
			return fmt.Errorf("记忆库位置 %s 与迁移回执的目录身份不同", path)
		}
	}
	file := filepath.Join(cfg.StoreRoot, "memlane.sqlite3")
	info, err := os.Lstat(file)
	if err != nil {
		return fmt.Errorf("无法访问已迁移的业务数据库 %s: %w", file, err)
	}
	if !info.Mode().IsRegular() || info.Size() < 100 {
		return fmt.Errorf("已迁移的业务数据库 %s 缺少有效的 SQLite 文件", file)
	}
	db, err := os.OpenFile(file, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return fmt.Errorf("无法读取已迁移的业务数据库 %s: %w", file, err)
	}
	defer db.Close()
	const sqliteHeader = "SQLite format 3\x00"
	var header [len(sqliteHeader)]byte
	if _, err := db.ReadAt(header[:], 0); err != nil || !bytes.Equal(header[:], []byte(sqliteHeader)) {
		return fmt.Errorf("已迁移的业务数据库 %s 缺少有效的 SQLite 文件头", file)
	}
	return nil
}
