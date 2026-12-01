package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/zwhu/memlane/core/hooks"
	"github.com/zwhu/memlane/internal/bootstrap"
)

type runtimeEmbeddingConfig struct {
	Provider     string `json:"provider,omitempty"`
	BaseURL      string `json:"base_url,omitempty"`
	Model        string `json:"model,omitempty"`
	APIKeyFile   string `json:"api_key_file,omitempty"`
	Dims         int    `json:"dims,omitempty"`
	MRLSupported bool   `json:"mrl_supported,omitempty"`
	TimeoutMS    int    `json:"timeout_ms,omitempty"`
}

type runtimeConfig struct {
	Engine              string                  `json:"engine,omitempty"`
	Embedding           *runtimeEmbeddingConfig `json:"embedding,omitempty"`
	ExplicitStore       string                  `json:"-"`
	ExplicitGateway     string                  `json:"-"`
	Path                string                  `json:"-"`
	StoreRoot           string                  `json:"store_root"`
	OfficialData        string                  `json:"official_data"`
	GatewayURL          string                  `json:"gateway_url"`
	ControlURL          string                  `json:"control_url"`
	ManagementTokenFile string                  `json:"management_token_file"`
	EngineURL           string                  `json:"engine_url"`
	ServiceURL          string                  `json:"service_url"`
	EngineTokenFile     string                  `json:"engine_token_file"`
	InternalTokenFile   string                  `json:"internal_token_file"`
	EngineConfig        string                  `json:"engine_config"`
	EngineWorkDir       string                  `json:"engine_work_dir"`
	CompletionTokenFile string                  `json:"completion_token_file"`
	Python              string                  `json:"python"`
	OutputLanguage      string                  `json:"output_language"`
	AgentKeyFiles       map[string]string       `json:"agent_key_files"`
	Control             struct {
		URL                 string            `json:"url"`
		ManagementTokenFile string            `json:"management_token_file"`
		AgentKeyFiles       map[string]string `json:"agent_control_token_files"`
		RegistryFile        string            `json:"registry_file"`
	} `json:"project_control"`
	raw []byte
}

func readRuntime(path string) (runtimeConfig, error) {
	cfg := runtimeConfig{}
	path = firstNonempty(path, os.Getenv("MEMLANE_DEV_RUNTIME_CONFIG"))
	if path == "" {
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
	cfg.raw, err = os.ReadFile(cfg.Path)
	if err != nil {
		return cfg, err
	}
	if err := json.Unmarshal(cfg.raw, &cfg); err != nil {
		return cfg, err
	}
	cfg.ExplicitStore = strings.TrimSpace(cfg.StoreRoot)
	cfg.ExplicitGateway = strings.TrimSpace(firstNonempty(cfg.GatewayURL, cfg.ControlURL, cfg.Control.URL))
	if cfg.Embedding != nil {
		cfg.Embedding.APIKeyFile = cfg.localPath(cfg.Embedding.APIKeyFile)
	}
	if cfg.Engine == "native" {
		cfg.StoreRoot = cfg.ExplicitStore
		cfg.OfficialData = strings.TrimSpace(cfg.OfficialData)
		cfg.GatewayURL = strings.TrimRight(cfg.ExplicitGateway, "/")
	} else {
		cfg.StoreRoot = cfg.localPath(firstNonempty(cfg.StoreRoot, cfg.OfficialData))
		cfg.GatewayURL = strings.TrimRight(firstNonempty(cfg.GatewayURL, cfg.ControlURL, cfg.Control.URL, "http://127.0.0.1:18790"), "/")
	}
	cfg.OfficialData = cfg.localPath(cfg.OfficialData)
	cfg.ManagementTokenFile = cfg.localPath(firstNonempty(cfg.ManagementTokenFile, cfg.Control.ManagementTokenFile))
	cfg.EngineURL = strings.TrimRight(firstNonempty(cfg.EngineURL, cfg.ServiceURL), "/")
	cfg.EngineTokenFile = cfg.localPath(firstNonempty(cfg.EngineTokenFile, cfg.InternalTokenFile))
	cfg.EngineConfig = cfg.localPath(cfg.EngineConfig)
	cfg.EngineWorkDir = cfg.localPath(cfg.EngineWorkDir)
	cfg.CompletionTokenFile = cfg.localPath(cfg.CompletionTokenFile)
	cfg.Python = cfg.localPath(cfg.Python)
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
	Engine                 string
	CanonicalStoreRoot     string
	GovernanceDBPath       string
	NativeDBPath           string
	GatewayURL             string
	OwnerLockDir           string
	RequiresPython         bool
	RequiresEngineLoopback bool
}

func resolveRuntime(cfg runtimeConfig) (resolvedRuntime, error) {
	result := resolvedRuntime{GatewayURL: cfg.GatewayURL, CanonicalStoreRoot: cfg.StoreRoot}
	switch cfg.Engine {
	case "", "cognee":
		if err := cfg.validateStore(); err != nil {
			return resolvedRuntime{}, err
		}
		result.Engine = "cognee"
		result.RequiresPython = true
		result.RequiresEngineLoopback = true
	case "native":
		if !filepath.IsAbs(cfg.ExplicitStore) {
			return resolvedRuntime{}, errors.New("native engine requires an explicit absolute store_root")
		}
		if cfg.ExplicitGateway == "" {
			return resolvedRuntime{}, errors.New("native engine requires an explicit gateway_url")
		}
		if _, err := loopbackAddress(cfg.GatewayURL); err != nil {
			return resolvedRuntime{}, err
		}
		root, err := canonicalizeExistingOrParent(cfg.ExplicitStore)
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
		for _, forbidden := range cogneeStoreRoots(cfg.Path) {
			canonical, err := canonicalizeExistingOrParent(forbidden)
			if pathsOverlap(root, forbidden) || (err == nil && pathsOverlap(root, canonical)) {
				return resolvedRuntime{}, errors.New("native store_root overlaps with Cognee library")
			}
		}
		result.Engine = "native"
		result.CanonicalStoreRoot = root
		result.NativeDBPath = filepath.Join(root, "memory.sqlite3")
	default:
		return resolvedRuntime{}, fmt.Errorf("unsupported engine %q", cfg.Engine)
	}
	result.GovernanceDBPath = filepath.Join(result.CanonicalStoreRoot, "memlane.sqlite3")
	result.OwnerLockDir = result.CanonicalStoreRoot
	return result, nil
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
			OfficialData string `json:"official_data"`
		}
		if json.Unmarshal(data, &cfg) == nil {
			if path := strings.TrimSpace(cfg.OfficialData); path != "" {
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
		rel, err := filepath.Rel(parent, child)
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
