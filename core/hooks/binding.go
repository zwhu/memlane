package hooks

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/zwhu/memlane/kit/agents"
	"github.com/zwhu/memlane/kit/daemon"
)

const (
	HookBindingSchemaVersion = 1
	hookBindingFileLimit     = 256 << 10
	hookKeyFileLimit         = 4096
)

// HookBindingFile is the user-level dynamic pointer mapping (host, profile)
// to the active Memlane store's gateway URL, key file, and stable binary path.
type HookBindingFile struct {
	SchemaVersion int                                   `json:"schema_version"`
	StoreRoot     string                                `json:"store_root"`
	GatewayURL    string                                `json:"gateway_url"`
	UpdatedAt     string                                `json:"updated_at"`
	Hosts         map[string]map[string]HookHostBinding `json:"hosts"`
}

// HookHostBinding stores the active store binding for one host profile.
type HookHostBinding struct {
	AgentID    string `json:"agent_id,omitempty"`
	KeyFile    string `json:"key_file"`
	GatewayURL string `json:"gateway_url,omitempty"`
	BinaryPath string `json:"binary_path,omitempty"`
}

// HookBindingUpdate describes one host profile binding entry to upsert.
type HookBindingUpdate struct {
	Host       string
	ProfileDir string
	AgentID    string
	KeyFile    string
	GatewayURL string
	BinaryPath string
}

// UserStateDir returns the user-level Memlane state directory, honoring
// MEMLANE_STATE_DIR when set (for multi-instance and test isolation).
func UserStateDir(home string, env func(string) string) (string, error) {
	if env != nil {
		if raw := strings.TrimSpace(env("MEMLANE_STATE_DIR")); raw != "" {
			if !filepath.IsAbs(raw) || slices.Contains(strings.Split(raw, string(filepath.Separator)), "..") {
				return "", fmt.Errorf("invalid MEMLANE_STATE_DIR %q: must be an absolute path without '..'", raw)
			}
			return filepath.Clean(raw), nil
		}
	}
	resolvedHome := strings.TrimSpace(home)
	if resolvedHome == "" {
		var err error
		resolvedHome, err = os.UserHomeDir()
		if err != nil {
			return "", fmt.Errorf("resolve user home dir: %w", err)
		}
	}
	if !filepath.IsAbs(resolvedHome) {
		return "", fmt.Errorf("home directory must be absolute: %q", resolvedHome)
	}
	if runtime.GOOS == "darwin" {
		return filepath.Join(resolvedHome, "Library", "Application Support", "Memlane"), nil
	}
	return filepath.Join(resolvedHome, ".local", "state", "memlane"), nil
}

// CanonicalHookProfileKey normalizes an absolute profile directory path to both
// its cleaned spelling and its symlink-resolved canonical spelling (resolving
// the deepest existing ancestor so non-existent leaf paths are also stable,
// eliminating macOS /var vs /private/var lookup misses).
func CanonicalHookProfileKey(dir string) (cleaned, canonical string) {
	return hookProfilePaths(dir)
}

// ResolveBindingFilePath resolves the path to hook-binding.json.
// Priority: MEMLANE_HOOK_BINDING_FILE > <UserStateDir>/hook-binding.json.
func ResolveBindingFilePath(home string, env func(string) string) (string, error) {
	if env != nil {
		if raw := strings.TrimSpace(env("MEMLANE_HOOK_BINDING_FILE")); raw != "" {
			if !filepath.IsAbs(raw) || slices.Contains(strings.Split(raw, string(filepath.Separator)), "..") {
				return "", fmt.Errorf("invalid MEMLANE_HOOK_BINDING_FILE %q: must be an absolute path without '..'", raw)
			}
			return filepath.Clean(raw), nil
		}
	}
	stateDir, err := UserStateDir(home, env)
	if err != nil {
		return "", err
	}
	return filepath.Join(stateDir, "hook-binding.json"), nil
}

// ValidateBoundKeyFile verifies that keyFile is a private 0600 regular file
// strictly contained inside <storeRoot>/agent-keys/ (no symlinks, hardlinks,
// traversal, or group/world-writable agent-keys directory) and returns its
// trimmed printable-ASCII token.
func ValidateBoundKeyFile(storeRoot, keyFile string) (string, error) {
	if !filepath.IsAbs(storeRoot) || !filepath.IsAbs(keyFile) {
		return "", errors.New("storeRoot and keyFile must be absolute paths")
	}
	_, canonicalStore := CanonicalHookProfileKey(storeRoot)
	if canonicalStore == "" {
		return "", fmt.Errorf("invalid store root: %q", storeRoot)
	}
	agentKeysDir := filepath.Join(canonicalStore, "agent-keys")
	if _, err := agents.ValidatePrivateDir(agentKeysDir); err != nil {
		return "", fmt.Errorf("invalid agent-keys directory: %w", err)
	}
	cleanKey := filepath.Clean(keyFile)
	base := filepath.Base(cleanKey)
	if base == "" || base == "." || base == ".." || strings.ContainsRune(base, filepath.Separator) {
		return "", fmt.Errorf("invalid key file name: %q", keyFile)
	}
	_, canonicalKeyDir := CanonicalHookProfileKey(filepath.Dir(cleanKey))
	_, canonicalAgentKeysDir := CanonicalHookProfileKey(agentKeysDir)
	if canonicalKeyDir == "" || canonicalAgentKeysDir == "" || canonicalKeyDir != canonicalAgentKeysDir {
		return "", fmt.Errorf("key file %s escapes %s", keyFile, agentKeysDir)
	}
	resolvedKeyPath := filepath.Join(canonicalAgentKeysDir, base)
	raw, _, err := agents.SafeReadPrivateFile(resolvedKeyPath, hookKeyFileLimit)
	if err != nil {
		return "", fmt.Errorf("read bound key file: %w", err)
	}
	key := strings.TrimSpace(string(raw))
	if key == "" || strings.ContainsFunc(key, func(r rune) bool { return r < 0x21 || r > 0x7e }) {
		return "", fmt.Errorf("bound key file %s contains invalid token bytes", resolvedKeyPath)
	}
	return key, nil
}

// ReadHookBinding safely loads hook-binding.json and optionally resolves the
// binding entry for (host, profileDir) using CanonicalHookProfileKey.
func ReadHookBinding(bindingPath, host, profileDir string) (HookBindingFile, HookHostBinding, bool, error) {
	raw, _, err := agents.SafeReadPrivateFile(bindingPath, hookBindingFileLimit)
	if err != nil {
		return HookBindingFile{}, HookHostBinding{}, false, err
	}
	var file HookBindingFile
	if err := json.Unmarshal(raw, &file); err != nil {
		return HookBindingFile{}, HookHostBinding{}, false, fmt.Errorf("decode hook binding file: %w", err)
	}
	if file.SchemaVersion != HookBindingSchemaVersion {
		return HookBindingFile{}, HookHostBinding{}, false, fmt.Errorf("unsupported hook binding schema_version %d", file.SchemaVersion)
	}
	if !filepath.IsAbs(file.StoreRoot) {
		return HookBindingFile{}, HookHostBinding{}, false, errors.New("hook binding store_root must be absolute")
	}
	if err := ValidateGatewayURL(file.GatewayURL); err != nil {
		return HookBindingFile{}, HookHostBinding{}, false, fmt.Errorf("invalid hook binding gateway_url: %w", err)
	}
	if strings.TrimSpace(host) == "" {
		return file, HookHostBinding{}, false, nil
	}
	ch := CanonicalHost(host)
	if ch == "" {
		return file, HookHostBinding{}, false, fmt.Errorf("unsupported hook host: %q", host)
	}
	profiles := file.Hosts[ch]
	if len(profiles) == 0 {
		return file, HookHostBinding{}, false, nil
	}
	cleaned, canonical := CanonicalHookProfileKey(profileDir)
	if canonical == "" {
		return file, HookHostBinding{}, false, fmt.Errorf("invalid profile directory: %q", profileDir)
	}
	entry, found := lookupHookHostBinding(profiles, cleaned, canonical)
	if !found {
		return file, HookHostBinding{}, false, nil
	}
	if strings.TrimSpace(entry.GatewayURL) == "" {
		entry.GatewayURL = file.GatewayURL
	}
	if err := ValidateGatewayURL(entry.GatewayURL); err != nil {
		return file, HookHostBinding{}, false, fmt.Errorf("invalid host binding gateway_url: %w", err)
	}
	if _, err := ValidateBoundKeyFile(file.StoreRoot, entry.KeyFile); err != nil {
		return file, HookHostBinding{}, false, err
	}
	return file, entry, true, nil
}

func lookupHookHostBinding(profiles map[string]HookHostBinding, cleaned, canonical string) (HookHostBinding, bool) {
	if entry, ok := profiles[canonical]; ok {
		return entry, true
	}
	if cleaned != "" && cleaned != canonical {
		if entry, ok := profiles[cleaned]; ok {
			return entry, true
		}
	}
	matchedKey := ""
	for k := range profiles {
		if _, resolved := CanonicalHookProfileKey(k); resolved == canonical {
			if matchedKey == "" || k < matchedKey {
				matchedKey = k
			}
		}
	}
	if matchedKey != "" {
		return profiles[matchedKey], true
	}
	return HookHostBinding{}, false
}

// PreviewHookBindingUpsert computes the next HookBindingFile and reports whether
// applying the updates would change the persisted binding state.
func PreviewHookBindingUpsert(bindingPath, storeRoot, gatewayURL string, updates []HookBindingUpdate, replaceStore bool) (bool, HookBindingFile, error) {
	existing, hasExisting, err := readExistingBindingForEdit(bindingPath)
	if err != nil {
		return false, HookBindingFile{}, err
	}
	next, changed, err := computeNextHookBinding(existing, hasExisting, storeRoot, gatewayURL, updates, replaceStore)
	if err != nil {
		return false, HookBindingFile{}, err
	}
	return changed, next, nil
}

// UpsertHookBinding atomically updates one host profile entry in hook-binding.json.
func UpsertHookBinding(bindingPath, storeRoot, gatewayURL string, update HookBindingUpdate) (bool, error) {
	return SyncStoreHookBindings(bindingPath, storeRoot, gatewayURL, []HookBindingUpdate{update}, false)
}

// SyncStoreHookBindings atomically merges or replaces host bindings in hook-binding.json.
func SyncStoreHookBindings(bindingPath, storeRoot, gatewayURL string, updates []HookBindingUpdate, replaceStore bool) (bool, error) {
	if !filepath.IsAbs(bindingPath) {
		return false, fmt.Errorf("binding file path must be absolute: %q", bindingPath)
	}
	unlock, err := lockBindingDir(filepath.Dir(bindingPath))
	if err != nil {
		return false, err
	}
	defer unlock()

	existing, hasExisting, err := readExistingBindingForEdit(bindingPath)
	if err != nil {
		return false, err
	}
	next, changed, err := computeNextHookBinding(existing, hasExisting, storeRoot, gatewayURL, updates, replaceStore)
	if err != nil {
		return false, err
	}
	if !changed {
		return false, nil
	}
	next.UpdatedAt = time.Now().UTC().Format(time.RFC3339)
	if err := writeHookBindingFile(bindingPath, next); err != nil {
		return false, err
	}
	return true, nil
}

// RemoveHookBinding removes one (host, profileDir) entry from hook-binding.json.
func RemoveHookBinding(bindingPath, host, profileDir string) (bool, error) {
	if !filepath.IsAbs(bindingPath) {
		return false, fmt.Errorf("binding file path must be absolute: %q", bindingPath)
	}
	ch := CanonicalHost(host)
	if ch == "" {
		return false, fmt.Errorf("unsupported hook host: %q", host)
	}
	cleaned, canonical := CanonicalHookProfileKey(profileDir)
	if canonical == "" {
		return false, fmt.Errorf("invalid profile directory: %q", profileDir)
	}
	unlock, err := lockBindingDir(filepath.Dir(bindingPath))
	if err != nil {
		return false, err
	}
	defer unlock()

	existing, hasExisting, err := readExistingBindingForEdit(bindingPath)
	if err != nil {
		return false, err
	}
	if !hasExisting || len(existing.Hosts[ch]) == 0 {
		return false, nil
	}
	profiles := existing.Hosts[ch]
	removed := false
	for _, k := range slices.Collect(maps.Keys(profiles)) {
		if k == canonical || k == cleaned {
			delete(profiles, k)
			removed = true
			continue
		}
		if _, resolved := CanonicalHookProfileKey(k); resolved == canonical {
			delete(profiles, k)
			removed = true
		}
	}
	if !removed {
		return false, nil
	}
	if len(profiles) == 0 {
		delete(existing.Hosts, ch)
	}
	if existing.Hosts == nil {
		existing.Hosts = make(map[string]map[string]HookHostBinding)
	}
	existing.UpdatedAt = time.Now().UTC().Format(time.RFC3339)
	if err := writeHookBindingFile(bindingPath, existing); err != nil {
		return false, err
	}
	return true, nil
}

func lockBindingDir(stateDir string) (func(), error) {
	if !filepath.IsAbs(stateDir) {
		return nil, fmt.Errorf("state directory must be absolute: %q", stateDir)
	}
	if err := os.MkdirAll(stateDir, 0o700); err != nil {
		return nil, fmt.Errorf("create state directory %s: %w", stateDir, err)
	}
	if _, err := agents.ValidatePrivateDir(stateDir); err != nil {
		return nil, err
	}
	lockPath := filepath.Join(stateDir, ".hook-binding.lock")
	f, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, fmt.Errorf("open hook binding lock %s: %w", lockPath, err)
	}
	if err := daemon.Flock(f, syscall.LOCK_EX); err != nil {
		_ = f.Close()
		return nil, fmt.Errorf("lock hook binding %s: %w", lockPath, err)
	}
	return func() {
		_ = f.Close()
	}, nil
}

func readExistingBindingForEdit(bindingPath string) (HookBindingFile, bool, error) {
	_, err := os.Lstat(bindingPath)
	if errors.Is(err, os.ErrNotExist) {
		return HookBindingFile{}, false, nil
	}
	if err != nil {
		return HookBindingFile{}, false, err
	}
	raw, _, err := agents.SafeReadPrivateFile(bindingPath, hookBindingFileLimit)
	if err != nil {
		return HookBindingFile{}, false, err
	}
	var file HookBindingFile
	if err := json.Unmarshal(raw, &file); err != nil {
		return HookBindingFile{}, false, fmt.Errorf("decode hook binding file: %w", err)
	}
	if file.Hosts == nil {
		file.Hosts = make(map[string]map[string]HookHostBinding)
	}
	return file, true, nil
}

func computeNextHookBinding(existing HookBindingFile, hasExisting bool, storeRoot, gatewayURL string, updates []HookBindingUpdate, replaceStore bool) (HookBindingFile, bool, error) {
	if !filepath.IsAbs(storeRoot) {
		return HookBindingFile{}, false, fmt.Errorf("store root must be absolute: %q", storeRoot)
	}
	if err := ValidateGatewayURL(gatewayURL); err != nil {
		return HookBindingFile{}, false, fmt.Errorf("invalid gateway URL: %w", err)
	}
	_, canonicalStore := CanonicalHookProfileKey(storeRoot)
	if canonicalStore == "" {
		return HookBindingFile{}, false, fmt.Errorf("invalid store root: %q", storeRoot)
	}

	sameStore := false
	if hasExisting && existing.SchemaVersion == HookBindingSchemaVersion && filepath.IsAbs(existing.StoreRoot) {
		_, existingCanonicalStore := CanonicalHookProfileKey(existing.StoreRoot)
		sameStore = existingCanonicalStore != "" && existingCanonicalStore == canonicalStore
	}

	next := HookBindingFile{
		SchemaVersion: HookBindingSchemaVersion,
		StoreRoot:     canonicalStore,
		GatewayURL:    gatewayURL,
		UpdatedAt:     existing.UpdatedAt,
		Hosts:         make(map[string]map[string]HookHostBinding),
	}
	if sameStore && !replaceStore {
		for h, profiles := range existing.Hosts {
			copied := make(map[string]HookHostBinding, len(profiles))
			for p, entry := range profiles {
				if entry.GatewayURL == "" || entry.GatewayURL == existing.GatewayURL {
					entry.GatewayURL = gatewayURL
				}
				copied[p] = entry
			}
			next.Hosts[h] = copied
		}
	}

	for _, upd := range updates {
		ch := CanonicalHost(upd.Host)
		if ch == "" {
			return HookBindingFile{}, false, fmt.Errorf("unsupported hook host: %q", upd.Host)
		}
		cleaned, canonical := CanonicalHookProfileKey(upd.ProfileDir)
		if canonical == "" {
			return HookBindingFile{}, false, fmt.Errorf("invalid profile directory for %s: %q", ch, upd.ProfileDir)
		}
		entryGateway := strings.TrimSpace(upd.GatewayURL)
		if entryGateway == "" {
			entryGateway = gatewayURL
		}
		if err := ValidateGatewayURL(entryGateway); err != nil {
			return HookBindingFile{}, false, fmt.Errorf("invalid gateway URL for %s: %w", ch, err)
		}
		if !filepath.IsAbs(upd.KeyFile) {
			return HookBindingFile{}, false, fmt.Errorf("key_file for %s must be absolute: %q", ch, upd.KeyFile)
		}
		if next.Hosts[ch] == nil {
			next.Hosts[ch] = make(map[string]HookHostBinding)
		}
		// Remove any alias spelling of the same canonical profile directory.
		for _, k := range slices.Collect(maps.Keys(next.Hosts[ch])) {
			if k == cleaned && k != canonical {
				delete(next.Hosts[ch], k)
				continue
			}
			if _, resolved := CanonicalHookProfileKey(k); resolved == canonical && k != canonical {
				delete(next.Hosts[ch], k)
			}
		}
		next.Hosts[ch][canonical] = HookHostBinding{
			AgentID:    strings.TrimSpace(upd.AgentID),
			KeyFile:    filepath.Clean(upd.KeyFile),
			GatewayURL: entryGateway,
			BinaryPath: strings.TrimSpace(upd.BinaryPath),
		}
	}

	if !hasExisting {
		return next, true, nil
	}
	return next, !hookBindingContentEqual(existing, next), nil
}

func hookBindingContentEqual(a, b HookBindingFile) bool {
	if a.SchemaVersion != b.SchemaVersion || a.StoreRoot != b.StoreRoot || a.GatewayURL != b.GatewayURL {
		return false
	}
	if len(a.Hosts) != len(b.Hosts) {
		return false
	}
	for host, ap := range a.Hosts {
		bp, ok := b.Hosts[host]
		if !ok || len(ap) != len(bp) {
			return false
		}
		for profile, ae := range ap {
			be, ok := bp[profile]
			if !ok || ae != be {
				return false
			}
		}
	}
	return true
}

func writeHookBindingFile(bindingPath string, file HookBindingFile) error {
	raw, err := json.MarshalIndent(file, "", "  ")
	if err != nil {
		return fmt.Errorf("encode hook binding file: %w", err)
	}
	if len(raw)+1 > hookBindingFileLimit {
		return errors.New("hook binding file exceeds size limit")
	}
	return agents.AtomicWriteFile(bindingPath, append(raw, '\n'), 0o600)
}
