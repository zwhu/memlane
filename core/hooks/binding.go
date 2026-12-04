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
	"golang.org/x/sys/unix"
)

// ErrHookBindingMissing identifies absence of the binding file itself.
var ErrHookBindingMissing = errors.New("hook binding file missing")

const (
	HookBindingSchemaVersion = 1
	ManagedHooksVersion      = 1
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
	HooksVersion int    `json:"hooks_version,omitempty"`
	AgentID      string `json:"agent_id,omitempty"`
	KeyFile      string `json:"key_file"`
	GatewayURL   string `json:"gateway_url,omitempty"`
	BinaryPath   string `json:"binary_path,omitempty"`
}

// HookBindingUpdate describes one host profile binding entry to upsert.
type HookBindingUpdate struct {
	HooksVersion int
	Host         string
	ProfileDir   string
	AgentID      string
	KeyFile      string
	GatewayURL   string
	BinaryPath   string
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

// IsDevHookBinary reports whether binaryPath is a staged or ephemeral development executable.
func IsDevHookBinary(binaryPath, home string, env []string) bool {
	binaryPath = strings.TrimSpace(binaryPath)
	if binaryPath == "" {
		return false
	}
	if IsLegacyDevCacheBinary(binaryPath) {
		return true
	}
	lookupEnv := func(key string) string {
		for _, entry := range env {
			if name, value, ok := strings.Cut(entry, "="); ok && name == key {
				return value
			}
		}
		return ""
	}
	if stateDir, err := UserStateDir(home, lookupEnv); err == nil {
		devDir, canonicalDevDir := hookProfilePaths(filepath.Join(stateDir, "dev"))
		clean, canonical := hookProfilePaths(binaryPath)
		sep := string(filepath.Separator)
		if strings.HasPrefix(clean, devDir+sep) || strings.HasPrefix(canonical, canonicalDevDir+sep) {
			return true
		}
	}
	_, isDev, _ := ResolveStableHookBinary(binaryPath, home, lookupEnv)
	return isDev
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
// directly inside the private <storeRoot>/agent-keys/ directory, rejecting
// symlinks, hardlinks and traversal. It returns the
// trimmed printable-ASCII token.
func ValidateBoundKeyFile(storeRoot, keyFile string) (string, error) {
	resolvedKeyPath, err := boundKeyPath(storeRoot, keyFile)
	if err != nil {
		return "", err
	}
	raw, _, err := agents.SafeReadPrivateFileInPrivateDir(resolvedKeyPath, hookKeyFileLimit)
	if err != nil {
		return "", fmt.Errorf("read bound key file: %w", err)
	}
	key := strings.TrimSpace(string(raw))
	if key == "" || strings.ContainsFunc(key, func(r rune) bool { return r < 0x21 || r > 0x7e }) {
		return "", fmt.Errorf("bound key file %s contains invalid token bytes", resolvedKeyPath)
	}
	return key, nil
}

// boundKeyPath accepts the canonical store spelling and macOS system aliases.
func boundKeyPath(storeRoot, keyFile string) (string, error) {
	cleanKey := filepath.Clean(keyFile)
	cleanStore := filepath.Clean(storeRoot)
	if runtime.GOOS == "darwin" {
		for _, alias := range []string{"/var/", "/tmp/"} {
			if strings.HasPrefix(cleanKey, alias) {
				cleanKey = "/private" + cleanKey
			}
			if strings.HasPrefix(cleanStore, alias) {
				cleanStore = "/private" + cleanStore
			}
		}
	}
	agentKeysDir := filepath.Join(cleanStore, "agent-keys")
	if !filepath.IsAbs(storeRoot) || !filepath.IsAbs(keyFile) ||
		slices.Contains(strings.Split(keyFile, string(filepath.Separator)), "..") ||
		filepath.Dir(cleanKey) != agentKeysDir {
		return "", fmt.Errorf("key file %s escapes %s", keyFile, agentKeysDir)
	}
	return cleanKey, nil
}

// ReadHookBinding safely loads hook-binding.json and optionally resolves the
// binding entry for (host, profileDir) using CanonicalHookProfileKey.
func ReadHookBinding(bindingPath, host, profileDir string) (HookBindingFile, HookHostBinding, bool, error) {
	file, entry, _, found, err := ResolveHookBinding(bindingPath, host, profileDir)
	return file, entry, found, err
}

// ResolveHookBinding reads a binding and its token as one credential pair.
func ResolveHookBinding(bindingPath, host, profileDir string) (HookBindingFile, HookHostBinding, string, bool, error) {
	file, err := readHookBindingFile(bindingPath)
	if errors.Is(err, os.ErrNotExist) {
		return HookBindingFile{}, HookHostBinding{}, "", false, fmt.Errorf("%w: %w", ErrHookBindingMissing, err)
	}
	if err != nil {
		return HookBindingFile{}, HookHostBinding{}, "", false, err
	}
	if strings.TrimSpace(host) == "" {
		return file, HookHostBinding{}, "", false, nil
	}
	ch := CanonicalHost(host)
	if ch == "" {
		return file, HookHostBinding{}, "", false, fmt.Errorf("unsupported hook host: %q", host)
	}
	profiles := file.Hosts[ch]
	if len(profiles) == 0 {
		return file, HookHostBinding{}, "", false, nil
	}
	cleaned, canonical := CanonicalHookProfileKey(profileDir)
	if canonical == "" {
		return file, HookHostBinding{}, "", false, fmt.Errorf("invalid profile directory: %q", profileDir)
	}
	entry, found := lookupHookHostBinding(profiles, cleaned, canonical)
	if !found {
		return file, HookHostBinding{}, "", false, nil
	}
	entry, token, err := resolveBoundEntry(file, entry)
	if err != nil {
		return file, HookHostBinding{}, "", false, err
	}
	return file, entry, token, true, nil
}

func resolveBoundEntry(file HookBindingFile, entry HookHostBinding) (HookHostBinding, string, error) {
	if strings.TrimSpace(entry.GatewayURL) == "" {
		entry.GatewayURL = file.GatewayURL
	}
	if err := ValidateGatewayURL(entry.GatewayURL); err != nil {
		return HookHostBinding{}, "", fmt.Errorf("invalid host binding gateway_url: %w", err)
	}
	token, err := ValidateBoundKeyFile(file.StoreRoot, entry.KeyFile)
	return entry, token, err
}

func readHookBindingFile(bindingPath string) (HookBindingFile, error) {
	raw, _, err := agents.SafeReadPrivateFile(bindingPath, hookBindingFileLimit)
	if err != nil {
		return HookBindingFile{}, err
	}
	var file HookBindingFile
	if err := json.Unmarshal(raw, &file); err != nil {
		return HookBindingFile{}, fmt.Errorf("decode hook binding file: %w", err)
	}
	if file.SchemaVersion != HookBindingSchemaVersion {
		return HookBindingFile{}, fmt.Errorf("unsupported hook binding schema_version %d", file.SchemaVersion)
	}
	if !filepath.IsAbs(file.StoreRoot) {
		return HookBindingFile{}, errors.New("hook binding store_root must be absolute")
	}
	if err := ValidateGatewayURL(file.GatewayURL); err != nil {
		return HookBindingFile{}, fmt.Errorf("invalid hook binding gateway_url: %w", err)
	}
	return file, nil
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

func NewHookBindingUpdate(opts InstallOptions, agentID string, hooksVersion int) HookBindingUpdate {
	return HookBindingUpdate{Host: opts.Host, ProfileDir: opts.ProfileDir, AgentID: agentID,
		GatewayURL: opts.GatewayURL, KeyFile: opts.KeyFile, BinaryPath: opts.BinaryPath, HooksVersion: hooksVersion}
}

// PreviewHookBindingUpsert computes the next HookBindingFile and reports whether
// applying the updates would change the persisted binding state.
func PreviewHookBindingUpsert(bindingPath, storeRoot, gatewayURL string, updates []HookBindingUpdate, replaceStore bool) (bool, HookBindingFile, error) {
	preview, err := PlanHookBindingUpsert(bindingPath, storeRoot, gatewayURL, updates, replaceStore)
	if err != nil {
		return false, HookBindingFile{}, err
	}
	if err := preview.Validate(); err != nil {
		return false, HookBindingFile{}, err
	}
	return preview.Changed, preview.Target, nil
}

// HookBindingPlan snapshots the reviewed change without timestamps.
type HookBindingPlan struct {
	Path             string
	Baseline, Target HookBindingFile
	Changed          bool
}

// PlanHookBindingUpsert computes a read-only plan. Setup can plan an entry before
// provisioning its key. Apply validates every credential before editing files.
func PlanHookBindingUpsert(bindingPath, storeRoot, gatewayURL string, updates []HookBindingUpdate, replaceStore bool) (HookBindingPlan, error) {
	if !filepath.IsAbs(bindingPath) {
		return HookBindingPlan{}, fmt.Errorf("binding file path must be absolute: %q", bindingPath)
	}
	existing, hasExisting, err := readExistingBindingForEdit(bindingPath)
	if err != nil {
		return HookBindingPlan{}, err
	}
	next, changed, err := computeNextHookBinding(existing, hasExisting, storeRoot, gatewayURL, updates, replaceStore)
	if err != nil {
		return HookBindingPlan{}, err
	}
	existing.UpdatedAt, next.UpdatedAt = "", ""
	return HookBindingPlan{Path: filepath.Clean(bindingPath), Baseline: existing, Target: next, Changed: changed}, nil
}

type ReviewedHookBinding struct {
	StoreRoot, GatewayURL string
	Entry                 HookHostBinding
}

// ReviewedBinding excludes unrelated profiles from a same-store review.
func (p HookBindingPlan) ReviewedBinding(proposed bool, host, profile string) (ReviewedHookBinding, []string) {
	_, baseline := CanonicalHookProfileKey(p.Baseline.StoreRoot)
	store := p.Target.StoreRoot
	gateway := p.Baseline.GatewayURL
	file := p.Baseline
	var replaced []string
	if baseline != "" && baseline != store {
		replaced = slices.Sorted(maps.Keys(file.Hosts))
	}
	if proposed {
		file, gateway = p.Target, p.Target.GatewayURL
	} else {
		// An initially absent binding and an equivalent shared binding
		// created by another host give this profile the same baseline.
		if baseline == store || baseline == "" {
			baseline = ""
		}
		if gateway == p.Target.GatewayURL {
			gateway = ""
		}
		store = baseline
	}
	cleaned, canonical := CanonicalHookProfileKey(profile)
	entry, _ := lookupHookHostBinding(file.Hosts[CanonicalHost(host)], cleaned, canonical)
	return ReviewedHookBinding{store, gateway, entry}, replaced
}

// Validate checks the complete proposed binding. Provisioned keys may still be
// absent during preflight and must pass the normal checks before apply.
func (p HookBindingPlan) Validate(provisionedKeys ...string) error {
	if err := validateHookBindingEntries(p.Target, provisionedKeys...); err != nil {
		return err
	}
	target := p.Target
	if target.UpdatedAt == "" {
		target.UpdatedAt = "2000-01-01T00:00:00Z"
	}
	_, err := encodeHookBinding(target)
	return err
}

var ErrHookBindingChanged = errors.New("hook binding changed since preview")

// Apply verifies the reviewed baseline while holding the exclusive binding
// lock. Host edits run only after the complete target passes credential checks.
func (p HookBindingPlan) Apply(editHost func() error) (bool, error) {
	return p.apply(nil, func(_ []byte) error {
		if editHost != nil {
			return editHost()
		}
		return nil
	})
}

// ApplyMerged preserves other profiles added after this profile was reviewed.
// For a store switch, editHost receives the exact binding bytes to back up.
func (p HookBindingPlan) ApplyMerged(update HookBindingUpdate, editHost func([]byte) error) (bool, error) {
	return p.apply(&update, editHost)
}

func (p HookBindingPlan) apply(update *HookBindingUpdate, editHost func([]byte) error) (bool, error) {
	dir, name, unlock, err := lockBindingDir(p.Path, true)
	if err != nil {
		return false, err
	}
	defer unlock()
	raw, _, err := agents.ReadPrivateFileAt(dir, name, hookBindingFileLimit)
	existing, present, err := decodeBindingForEdit(raw, err)
	if err != nil {
		return false, err
	}
	var backup []byte
	if update == nil {
		if !hookBindingContentEqual(existing, p.Baseline) {
			return false, ErrHookBindingChanged
		}
	} else {
		before, names := p.ReviewedBinding(false, update.Host, update.ProfileDir)
		review := p
		review.Baseline = existing
		current, currentNames := review.ReviewedBinding(false, update.Host, update.ProfileDir)
		if before != current || !slices.Equal(names, currentNames) {
			return false, ErrHookBindingChanged
		}
		p.Target, p.Changed, err = computeNextHookBinding(existing, present, p.Target.StoreRoot, p.Target.GatewayURL, []HookBindingUpdate{*update}, false)
		if err != nil {
			return false, err
		}
		if current.StoreRoot != "" {
			backup = raw
		}
	}
	p.Target.UpdatedAt = time.Now().UTC().Format(time.RFC3339)
	if err := p.Validate(); err != nil {
		return false, err
	}
	if err := editHost(backup); err != nil {
		return false, err
	}
	if !p.Changed {
		return false, nil
	}
	if err := validateHookBindingEntries(p.Target); err != nil {
		return false, err
	}
	if err := writeHookBindingFile(dir, name, p.Target); err != nil {
		return false, err
	}
	return true, nil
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
	dir, name, unlock, err := lockBindingDir(bindingPath, true)
	if err != nil {
		return false, err
	}
	defer unlock()

	existing, hasExisting, err := readLockedBinding(dir, name)
	if err != nil {
		return false, err
	}
	next, changed, err := computeNextHookBinding(existing, hasExisting, storeRoot, gatewayURL, updates, replaceStore)
	if err != nil {
		return false, err
	}
	if err := validateHookBindingEntries(next); err != nil {
		return false, err
	}
	if !changed {
		return false, nil
	}
	next.UpdatedAt = time.Now().UTC().Format(time.RFC3339)
	if err := writeHookBindingFile(dir, name, next); err != nil {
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
	dir, name, unlock, err := lockBindingDir(bindingPath, false)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	defer unlock()

	existing, hasExisting, err := readLockedBinding(dir, name)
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
	if err := writeHookBindingFile(dir, name, existing); err != nil {
		return false, err
	}
	return true, nil
}

func lockBindingDir(path string, create bool) (*os.File, string, func(), error) {
	dir, name, err := agents.OpenPrivateFileParent(path, create)
	if err != nil {
		return nil, "", nil, err
	}
	const lockName = ".hook-binding.lock"
	const flags = unix.O_RDWR | unix.O_NOFOLLOW | unix.O_NONBLOCK | unix.O_CLOEXEC
	// Concurrent Openat calls with O_CREAT alone can return ENOENT on macOS.
	// Create exclusively, then open the lock published by the winning writer.
	fd, err := unix.Openat(int(dir.Fd()), lockName, flags|unix.O_CREAT|unix.O_EXCL, 0o600)
	if errors.Is(err, unix.EEXIST) {
		fd, err = unix.Openat(int(dir.Fd()), lockName, flags, 0)
	}
	if err != nil {
		dir.Close()
		return nil, "", nil, fmt.Errorf("open hook binding lock: %w", err)
	}
	f := os.NewFile(uintptr(fd), lockName)
	if err := daemon.Flock(f, syscall.LOCK_EX); err != nil {
		f.Close()
		dir.Close()
		return nil, "", nil, fmt.Errorf("lock hook binding: %w", err)
	}
	return dir, name, func() {
		f.Close()
		dir.Close()
	}, nil
}

func readExistingBindingForEdit(bindingPath string) (HookBindingFile, bool, error) {
	raw, _, err := agents.SafeReadPrivateFile(bindingPath, hookBindingFileLimit)
	return decodeBindingForEdit(raw, err)
}

func readLockedBinding(dir *os.File, name string) (HookBindingFile, bool, error) {
	raw, _, err := agents.ReadPrivateFileAt(dir, name, hookBindingFileLimit)
	return decodeBindingForEdit(raw, err)
}

func decodeBindingForEdit(raw []byte, err error) (HookBindingFile, bool, error) {
	if errors.Is(err, os.ErrNotExist) {
		return HookBindingFile{}, false, nil
	}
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
		if _, err := boundKeyPath(canonicalStore, upd.KeyFile); err != nil {
			return HookBindingFile{}, false, err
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
			HooksVersion: upd.HooksVersion,
			AgentID:      strings.TrimSpace(upd.AgentID),
			KeyFile:      filepath.Clean(upd.KeyFile),
			GatewayURL:   entryGateway,
			BinaryPath:   strings.TrimSpace(upd.BinaryPath),
		}
	}

	if !hasExisting {
		return next, true, nil
	}
	return next, !hookBindingContentEqual(existing, next), nil
}

func validateHookBindingEntries(file HookBindingFile, provisionedKeys ...string) error {
	for host, profiles := range file.Hosts {
		if CanonicalHost(host) != host || host == "" {
			return fmt.Errorf("invalid binding host %q", host)
		}
		for profile, entry := range profiles {
			if !filepath.IsAbs(profile) {
				return fmt.Errorf("invalid binding profile %q", profile)
			}
			if _, _, err := resolveBoundEntry(file, entry); err != nil &&
				!(errors.Is(err, os.ErrNotExist) && slices.Contains(provisionedKeys, entry.KeyFile)) {
				return fmt.Errorf("invalid binding for %s profile %s: %w", host, profile, err)
			}
		}
	}
	return nil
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

func writeHookBindingFile(dir *os.File, name string, file HookBindingFile) error {
	raw, err := encodeHookBinding(file)
	if err != nil {
		return err
	}
	return agents.AtomicWritePrivateFileAt(dir, name, raw)
}

func encodeHookBinding(file HookBindingFile) ([]byte, error) {
	raw, err := json.MarshalIndent(file, "", "  ")
	if err != nil {
		return nil, fmt.Errorf("encode hook binding file: %w", err)
	}
	if len(raw)+1 > hookBindingFileLimit {
		return nil, errors.New("hook binding file exceeds size limit")
	}
	return append(raw, '\n'), nil
}
