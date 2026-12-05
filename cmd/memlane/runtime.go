package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"syscall"

	"github.com/zwhu/memlane/core/domain"
	"github.com/zwhu/memlane/core/hooks"
	"github.com/zwhu/memlane/internal/bootstrap"
	owners "github.com/zwhu/memlane/internal/supervisor"
)

var deprecatedEmbeddingWarnOnce sync.Once

const defaultGatewayURL = "http://127.0.0.1:18790"

type runtimeConfig struct {
	Engine              string            `json:"engine,omitempty"`
	Embedding           json.RawMessage   `json:"embedding,omitempty"`
	ExplicitStore       string            `json:"-"`
	ExplicitGateway     string            `json:"-"`
	Path                string            `json:"-"`
	StoreRoot           string            `json:"store_root"`
	OfficialData        string            `json:"official_data"`
	GatewayURL          string            `json:"gateway_url"`
	ControlURL          string            `json:"control_url"`
	ManagementTokenFile string            `json:"management_token_file"`
	EngineWorkDir       string            `json:"engine_work_dir"`
	CompletionTokenFile string            `json:"completion_token_file"`
	OutputLanguage      string            `json:"output_language"`
	AgentKeyFiles       map[string]string `json:"agent_key_files"`
	Control             struct {
		URL                 string            `json:"url"`
		ManagementTokenFile string            `json:"management_token_file"`
		AgentKeyFiles       map[string]string `json:"agent_control_token_files"`
		RegistryFile        string            `json:"registry_file"`
	} `json:"project_control"`
	firstRuntime    firstRuntimeConfig
	firstRuntimeErr error
}

type firstRuntimeConfig struct {
	CompletionURL       string                       `json:"completion_url"`
	Installation        *bootstrap.FirstInstallation `json:"first_install"`
	ResourcesDir        string                       `json:"resources_dir"`
	GenerationMode      string                       `json:"generation_mode"`
	GenerationReference *owners.GenerationReference  `json:"generation_reference"`
}

func randomHex(size int) string {
	secret := make([]byte, size)
	rand.Read(secret)
	return hex.EncodeToString(secret)
}

func runtimeConfigPath(path string) string {
	return firstNonempty(path, os.Getenv("MEMLANE_DEV_RUNTIME_CONFIG"))
}

func readRuntime(path string) (runtimeConfig, error) {
	return readRuntimeWithOptions(path, true)
}

func readRuntimeNoCWD(path string) (runtimeConfig, error) {
	return readRuntimeWithOptions(path, false)
}

func readRuntimeWithOptions(path string, allowCWD bool) (runtimeConfig, error) {
	cfg := runtimeConfig{}
	path = runtimeConfigPath(path)
	if !allowCWD && path != "" && !filepath.IsAbs(path) {
		return cfg, fmt.Errorf("runtime config path must be absolute: %q", path)
	}
	if path == "" && allowCWD {
		const daily = ".local/daily/runtime.json"
		if _, err := os.Stat(daily); err == nil {
			path = daily
		} else if !errors.Is(err, os.ErrNotExist) {
			return cfg, err
		}
	}
	if path == "" {
		var err error
		path, err = bootstrap.DefaultRuntimeConfig()
		if err != nil {
			return cfg, err
		}
	}
	var err error
	cfg.Path, err = filepath.Abs(path)
	if err != nil {
		return cfg, err
	}
	raw, err := os.ReadFile(cfg.Path)
	if err != nil {
		return cfg, err
	}
	if err := json.Unmarshal(raw, &cfg); err != nil {
		return cfg, err
	}
	cfg.firstRuntimeErr = json.Unmarshal(raw, &cfg.firstRuntime)
	cfg.Engine = strings.TrimSpace(cfg.Engine)
	cfg.ExplicitStore = strings.TrimSpace(cfg.StoreRoot)
	cfg.ExplicitGateway = strings.TrimSpace(firstNonempty(cfg.GatewayURL, cfg.ControlURL, cfg.Control.URL))
	if trimmed := bytes.TrimSpace(cfg.Embedding); len(trimmed) > 0 && !bytes.Equal(trimmed, []byte("null")) {
		deprecatedEmbeddingWarnOnce.Do(func() {
			log.Printf(`runtime config: "embedding" config is deprecated and ignored`)
		})
	}
	cfg.StoreRoot = cfg.localPath(cfg.ExplicitStore)
	cfg.OfficialData = cfg.localPath(strings.TrimSpace(cfg.OfficialData))
	cfg.GatewayURL = strings.TrimRight(cfg.ExplicitGateway, "/")
	if cfg.Engine == "" && cfg.GatewayURL == "" {
		cfg.GatewayURL = defaultGatewayURL
	}
	cfg.ManagementTokenFile = cfg.localPath(firstNonempty(cfg.ManagementTokenFile, cfg.Control.ManagementTokenFile))
	cfg.EngineWorkDir = cfg.localPath(cfg.EngineWorkDir)
	cfg.CompletionTokenFile = cfg.localPath(cfg.CompletionTokenFile)
	return cfg, nil
}

func (cfg runtimeConfig) localPath(path string) string {
	if path == "" || filepath.IsAbs(path) {
		return path
	}
	return filepath.Join(filepath.Dir(cfg.Path), path)
}

func (cfg runtimeConfig) agentKeyFile(host string) string {
	legacy := strings.ReplaceAll(host, "-", "_")
	return cfg.localPath(firstNonempty(cfg.AgentKeyFiles[host], cfg.AgentKeyFiles[legacy], cfg.Control.AgentKeyFiles[legacy], cfg.Control.AgentKeyFiles[host]))
}

func (cfg runtimeConfig) validateStore() error {
	if !filepath.IsAbs(cfg.StoreRoot) {
		return errors.New("runtime store root is required")
	}
	return hooks.ValidateGatewayURL(cfg.GatewayURL)
}

type resolvedRuntime struct {
	Engine             string
	CanonicalStoreRoot string
	GovernanceDBPath   string
	GatewayURL         string
	OwnerLockDir       string
}

func resolveRuntime(cfg runtimeConfig) (resolvedRuntime, error) {
	if err := validateNativeEngine(cfg.Engine); err != nil {
		return resolvedRuntime{}, err
	}
	storeRoot := cfg.ExplicitStore
	gatewayURL := strings.TrimRight(cfg.ExplicitGateway, "/")
	if cfg.Engine == "" {
		if storeRoot == "" {
			if strings.TrimSpace(cfg.OfficialData) != "" {
				return resolvedRuntime{}, errors.New("native engine cannot open a legacy Cognee store specified only by official_data; use a separate native store_root")
			}
			home, err := os.UserHomeDir()
			if err != nil {
				return resolvedRuntime{}, err
			}
			storeRoot = filepath.Join(home, ".memlane", "library-native")
		} else {
			storeRoot = cfg.localPath(storeRoot)
		}
		gatewayURL = firstNonempty(gatewayURL, defaultGatewayURL)
	}
	if !filepath.IsAbs(storeRoot) {
		return resolvedRuntime{}, errors.New("native engine requires an explicit absolute store_root")
	}
	if gatewayURL == "" {
		return resolvedRuntime{}, errors.New("native engine requires an explicit gateway_url")
	}
	if _, err := loopbackAddress(gatewayURL); err != nil {
		return resolvedRuntime{}, err
	}
	root, err := canonicalizeExistingOrParent(storeRoot)
	if err != nil {
		return resolvedRuntime{}, fmt.Errorf("native store_root: %w", err)
	}
	if official := strings.TrimSpace(cfg.OfficialData); official != "" {
		canonical, err := canonicalizeExistingOrParent(official)
		if err != nil {
			return resolvedRuntime{}, fmt.Errorf("native official_data: %w", err)
		}
		if canonical != root {
			return resolvedRuntime{}, errors.New("native engine does not permit a separate official_data directory")
		}
	}
	if err := validateNativeStoreFiles(root, cfg.Path); err != nil {
		return resolvedRuntime{}, err
	}
	return resolvedRuntime{
		Engine: "native", CanonicalStoreRoot: root, GatewayURL: gatewayURL,
		GovernanceDBPath: filepath.Join(root, "memlane.sqlite3"), OwnerLockDir: root,
	}, nil
}

func validateNativeEngine(name string) error {
	switch name {
	case "", "native":
		return nil
	case "cognee":
		return errors.New("cognee engine has been retired; Memlane now uses the built-in Go native engine")
	default:
		return fmt.Errorf("unsupported engine %q", name)
	}
}

// refuseLegacyRuntimeStore checks the source before any runtime database is opened.
func refuseLegacyRuntimeStore(ctx context.Context, root string) error {
	current := filepath.Join(root, "memlane.sqlite3")
	unified, err := domain.IsUnifiedDatabase(ctx, current)
	if err != nil || unified {
		return err
	}
	for _, path := range []string{current, filepath.Join(root, "memory.sqlite3")} {
		if _, err := os.Lstat(path); err == nil {
			return fmt.Errorf("unsupported native store; expected a v30 database: %w", domain.ErrConflict)
		} else if !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	return nil
}

func (cfg runtimeConfig) validateNativeStore() error {
	original := cfg.localPath(cfg.ExplicitStore)
	if original != "" && original != cfg.StoreRoot {
		if err := validateNativeStoreFiles(original, cfg.Path); err != nil {
			return err
		}
	}
	return validateNativeStoreFiles(cfg.StoreRoot, cfg.Path)
}

func validateNativeAncestors(root string) error {
	path, err := canonicalizeExistingOrParent(root)
	if err != nil {
		return err
	}
	for dir := filepath.Dir(path); ; dir = filepath.Dir(dir) {
		info, err := os.Lstat(dir)
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		if err == nil && (!info.IsDir() || info.Mode()&os.ModeSymlink != 0 ||
			(info.Mode().Perm()&0o022 != 0 && info.Mode()&os.ModeSticky == 0)) {
			return fmt.Errorf("unsafe native store ancestor %q", dir)
		}
		if filepath.Dir(dir) == dir {
			return nil
		}
	}
}

func validateNativeStoreFiles(root, configPath string) error {
	if err := validateNativeAncestors(root); err != nil {
		return err
	}
	var forbiddenRoots []string
	for _, forbidden := range cogneeStoreRoots(configPath) {
		forbiddenRoots = append(forbiddenRoots, forbidden)
		if canonical, err := canonicalizeExistingOrParent(forbidden); err == nil && canonical != forbidden {
			forbiddenRoots = append(forbiddenRoots, canonical)
		}
	}
	check := func(path string) error {
		for _, forbidden := range forbiddenRoots {
			if pathsOverlap(path, forbidden) {
				return fmt.Errorf("native store path %q overlaps with Cognee library", path)
			}
		}
		return nil
	}
	if err := check(root); err != nil {
		return err
	}
	for _, marker := range []string{"cognee_db", "cache.db", filepath.Join("system", "databases", "cognee_db"), filepath.Join("system", "databases", "cache.db"), "cognee.lancedb", "cognee_graph_kuzu"} {
		if _, err := os.Lstat(filepath.Join(root, marker)); !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("native store_root %q contains legacy Cognee store artifact %q; use a separate native store_root", root, marker)
		}
	}
	for _, name := range []string{"", "memlane.sqlite3", "memlane.sqlite3-wal", "memlane.sqlite3-shm",
		"memory.sqlite3", "memory.sqlite3-wal", "memory.sqlite3-shm", ".service-owner", appInstanceLockFilename} {
		path := filepath.Join(root, name)
		info, err := os.Lstat(path)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return err
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("native store path %q must not be a symlink", path)
		}
		if name == "" {
			if err := validateNativeRootInfo(path, info); err != nil {
				return err
			}
		} else if !info.Mode().IsRegular() {
			return fmt.Errorf("invalid native store entry %q", path)
		}
		target, err := filepath.EvalSymlinks(path)
		if err != nil {
			return err
		}
		if err := check(target); err != nil {
			return err
		}
		if name == "" {
			continue
		}
		for _, forbidden := range forbiddenRoots {
			for _, oldName := range []string{"memlane.sqlite3", "memlane.sqlite3-wal", "memlane.sqlite3-shm", "cache.db", "cognee_db", ".service-owner", appInstanceLockFilename} {
				oldInfo, err := os.Stat(filepath.Join(forbidden, oldName))
				if errors.Is(err, os.ErrNotExist) {
					continue
				}
				if err != nil {
					return err
				}
				if os.SameFile(info, oldInfo) {
					return fmt.Errorf("native store path %q is a hard link to a Cognee library file", path)
				}
			}
		}
		f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
		if err != nil {
			return err
		}
		opened, statErr := f.Stat()
		if err := errors.Join(statErr, f.Close()); err != nil {
			return err
		}
		if hasMultipleLinks(opened) {
			return fmt.Errorf("native store path %q has multiple hard links", path)
		}
		if !os.SameFile(info, opened) {
			return fmt.Errorf("native store entry %q changed during validation", path)
		}
	}
	return nil
}

func validateNativeRootInfo(path string, info os.FileInfo) error {
	if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("native store_root %q must be a directory without a symlink", path)
	}
	if st, ok := info.Sys().(*syscall.Stat_t); ok && int(st.Uid) != os.Geteuid() {
		return fmt.Errorf("native store_root %q must be owned by the effective user", path)
	}
	if info.Mode().Perm()&0o077 != 0 {
		return fmt.Errorf("native store_root %q must have private permissions", path)
	}
	return nil
}

func hasMultipleLinks(info os.FileInfo) bool {
	st, ok := info.Sys().(*syscall.Stat_t)
	return ok && st.Nlink > 1
}

func cogneeStoreRoots(configPath string) []string {
	var roots, dailyDirs []string
	if home, err := os.UserHomeDir(); err == nil {
		roots = append(roots, filepath.Join(home, ".memlane", "library"))
	}
	if cwd, err := os.Getwd(); err == nil {
		dailyDirs = append(dailyDirs, filepath.Join(cwd, ".local", "daily"))
	}
	if configPath != "" {
		configDir := filepath.Dir(configPath)
		dailyDirs = append(dailyDirs, filepath.Join(configDir, "..", "daily"))
		if canonicalDir, err := canonicalizeExistingOrParent(configDir); err == nil && canonicalDir != configDir {
			dailyDirs = append(dailyDirs, filepath.Join(canonicalDir, "..", "daily"))
		}
	}
	for _, dir := range dailyDirs {
		roots = append(roots, filepath.Join(dir, "official-store"))
		data, err := os.ReadFile(filepath.Join(dir, "runtime.json"))
		if err != nil {
			continue
		}
		var cfg struct {
			Engine       string `json:"engine"`
			StoreRoot    string `json:"store_root"`
			OfficialData string `json:"official_data"`
		}
		if json.Unmarshal(data, &cfg) != nil {
			continue
		}
		configuredRoots := []string{cfg.StoreRoot, cfg.OfficialData}
		if strings.TrimSpace(cfg.Engine) == "native" {
			configuredRoots = []string{cfg.OfficialData}
		}
		for _, configured := range configuredRoots {
			trimmed := strings.TrimSpace(configured)
			for i, path := range []string{configured, trimmed} {
				if path == "" || (i == 1 && path == configured) {
					continue
				}
				if !filepath.IsAbs(path) {
					path = filepath.Join(dir, path)
				}
				roots = append(roots, path)
			}
		}
	}
	return roots
}

func canonicalizeExistingOrParent(path string) (string, error) {
	parent, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	var tail string
	for {
		if _, err := os.Lstat(parent); err == nil {
			canonical, err := filepath.EvalSymlinks(parent)
			if err != nil {
				return "", err
			}
			return filepath.Abs(filepath.Join(canonical, tail))
		} else if !errors.Is(err, os.ErrNotExist) {
			return "", err
		}
		next := filepath.Dir(parent)
		if next == parent {
			return "", fmt.Errorf("no existing ancestor for %q", path)
		}
		tail = filepath.Join(filepath.Base(parent), tail)
		parent = next
	}
}

func pathsOverlap(a, b string) bool {
	within := func(parent, child string) bool {
		compareParent, compareChild := parent, child
		// Conservatively reserve case variants on macOS, including missing tails.
		if runtime.GOOS == "darwin" {
			compareParent, compareChild = strings.ToLower(parent), strings.ToLower(child)
		}
		rel, err := filepath.Rel(compareParent, compareChild)
		if err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			return true
		}
		// EvalSymlinks can preserve differing spellings on case-insensitive volumes.
		parentInfo, err := os.Stat(parent)
		if err != nil {
			return false
		}
		for current := child; ; current = filepath.Dir(current) {
			if info, err := os.Stat(current); err == nil && os.SameFile(parentInfo, info) {
				return true
			}
			if filepath.Dir(current) == current {
				return false
			}
		}
	}
	return within(a, b) || within(b, a)
}
