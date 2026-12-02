package hooks

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/zwhu/memlane/kit/agents"
	"github.com/zwhu/memlane/kit/daemon"
)

// SyncedHookBinary identifies the executable installed for one host profile.
type SyncedHookBinary struct {
	Host, ConfigDir, BinaryPath string
}

const syncedBinaryLimit = 1 << 20

type syncedHookBinaries map[string]map[string]json.RawMessage

func loadSyncedHookBinaries(path string) (syncedHookBinaries, error) {
	raw, err := agents.SafeReadFile(path, syncedBinaryLimit)
	if err != nil {
		return nil, err
	}
	var entries syncedHookBinaries
	if err := json.Unmarshal(raw, &entries); err != nil {
		return nil, err
	}
	return entries, nil
}

func validSyncedHookBinary(path string) bool {
	return filepath.IsAbs(path) && path == filepath.Clean(path) && !strings.ContainsAny(path, "\x00\r\n")
}

func hookProfilePaths(dir string) (cleaned, canonical string) {
	if !filepath.IsAbs(dir) {
		return "", ""
	}
	cleaned = filepath.Clean(dir)
	path := cleaned
	for {
		resolved, err := filepath.EvalSymlinks(path)
		if err == nil {
			return cleaned, filepath.Join(resolved, strings.TrimPrefix(cleaned, path))
		}
		parent := filepath.Dir(path)
		if !errors.Is(err, os.ErrNotExist) || parent == path {
			return cleaned, cleaned
		}
		path = parent
	}
}

func syncedProfileValue(profiles map[string]json.RawMessage, dir string) json.RawMessage {
	if len(profiles) == 0 {
		return nil
	}
	cleaned, canonical := hookProfilePaths(dir)
	if canonical == "" {
		return nil
	}
	for _, key := range []string{canonical, cleaned} {
		if value, ok := profiles[key]; ok {
			return value
		}
	}
	// Accept an existing key written with the cleaned spelling of an alias.
	matched := ""
	for key := range profiles {
		if _, resolved := hookProfilePaths(key); resolved == canonical && (matched == "" || key < matched) {
			matched = key
		}
	}
	if matched != "" {
		return profiles[matched]
	}
	return nil
}

// RecordSyncedHookBinaries merges successfully synced targets into the store cache.
func RecordSyncedHookBinaries(storeRoot string, updates []SyncedHookBinary) error {
	if len(updates) == 0 {
		return nil
	}
	if !filepath.IsAbs(storeRoot) {
		return errors.New("absolute store root required to record hook binaries")
	}
	cache := filepath.Join(storeRoot, "cache")
	if err := os.MkdirAll(cache, 0o700); err != nil {
		return err
	}
	// Serialize read/modify/write across independent sync-hooks processes.
	dir, err := os.Open(cache)
	if err != nil {
		return err
	}
	defer dir.Close()
	if err := daemon.Flock(dir, syscall.LOCK_EX); err != nil {
		return err
	}

	path := filepath.Join(cache, "hook-binaries.json")
	entries, err := loadSyncedHookBinaries(path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if entries == nil {
		entries = make(syncedHookBinaries)
	}
	for _, update := range updates {
		host := CanonicalHost(update.Host)
		cleaned, canonical := hookProfilePaths(update.ConfigDir)
		if host == "" || canonical == "" || !validSyncedHookBinary(update.BinaryPath) {
			return fmt.Errorf("invalid synced hook target for %q", update.Host)
		}
		if entries[host] == nil {
			entries[host] = make(map[string]json.RawMessage)
		}
		encoded, err := json.Marshal(update.BinaryPath)
		if err != nil {
			return err
		}
		delete(entries[host], cleaned)
		entries[host][canonical] = encoded
	}
	raw, err := json.MarshalIndent(entries, "", "  ")
	if err != nil {
		return err
	}
	if len(raw)+1 > syncedBinaryLimit {
		return errors.New("synced hook binary cache exceeds size limit")
	}
	return agents.AtomicWriteFile(path, append(raw, '\n'), 0o600)
}

// ReadSyncedHookBinary looks up one profile, with a legacy fallback for absent targets.
func ReadSyncedHookBinary(storeRoot, host, configDir string) string {
	if !filepath.IsAbs(storeRoot) {
		return ""
	}
	cache := filepath.Join(storeRoot, "cache")
	entries, err := loadSyncedHookBinaries(filepath.Join(cache, "hook-binaries.json"))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return ""
	}
	if value := syncedProfileValue(entries[CanonicalHost(host)], configDir); value != nil {
		var path string
		if json.Unmarshal(value, &path) == nil && validSyncedHookBinary(path) {
			return path
		}
		return ""
	}
	raw, err := agents.SafeReadFile(filepath.Join(cache, "hook-binary.path"), 64<<10)
	if err == nil {
		if path := strings.TrimSuffix(string(raw), "\n"); validSyncedHookBinary(path) {
			return path
		}
	}
	return ""
}

// ResolveHookBinary uses the synced path when available, or the caller's default.
func ResolveHookBinary(storeRoot, host, configDir, fallback string) string {
	if path := ReadSyncedHookBinary(storeRoot, host, configDir); path != "" {
		return path
	}
	return strings.TrimSpace(fallback)
}
