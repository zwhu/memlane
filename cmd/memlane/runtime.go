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
	"strings"
	"sync"

	"github.com/zwhu/memlane/core/domain"
	"github.com/zwhu/memlane/core/hooks"
	"github.com/zwhu/memlane/internal/bootstrap"
)

var deprecatedEmbeddingWarnOnce sync.Once

const defaultGatewayURL = "http://127.0.0.1:18790"

type runtimeConfig bootstrap.RuntimeConfig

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

func readRuntimeWithOptions(path string, allowCWD bool) (cfg runtimeConfig, err error) {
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
		path, err = bootstrap.DefaultRuntimeConfig()
		if err != nil {
			return cfg, err
		}
	}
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
		storeRoot = cfg.localPath(storeRoot)
		gatewayURL = firstNonempty(gatewayURL, defaultGatewayURL)
		if storeRoot == "" {
			if strings.TrimSpace(cfg.OfficialData) != "" {
				return resolvedRuntime{}, errors.New("native engine cannot open a legacy Cognee store specified only by official_data; use a separate native store_root")
			}
			home, err := os.UserHomeDir()
			if err != nil {
				return resolvedRuntime{}, err
			}
			storeRoot = filepath.Join(home, ".memlane", "library-native")
		}
	}
	if !filepath.IsAbs(storeRoot) {
		return resolvedRuntime{}, errors.New("native engine requires an explicit absolute store_root")
	}
	if gatewayURL == "" {
		return resolvedRuntime{}, errors.New("native engine requires an explicit gateway_url")
	}
	if err := hooks.ValidateGatewayURL(gatewayURL); err != nil {
		return resolvedRuntime{}, err
	}
	root, err := domain.CanonicalStorePath(storeRoot)
	if err != nil {
		return resolvedRuntime{}, fmt.Errorf("native store_root: %w", err)
	}
	if official := strings.TrimSpace(cfg.OfficialData); official != "" {
		canonical, err := domain.CanonicalStorePath(official)
		if err != nil {
			return resolvedRuntime{}, fmt.Errorf("native official_data: %w", err)
		}
		if canonical != root {
			return resolvedRuntime{}, errors.New("native engine does not permit a separate official_data directory")
		}
	}
	if err := domain.ValidateStorePath(context.Background(), storeRoot, cfg.Path); err != nil {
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

func (cfg runtimeConfig) validateNativeStore(ctx context.Context) error {
	original := cfg.localPath(cfg.ExplicitStore)
	if original != "" && original != cfg.StoreRoot {
		if err := domain.ValidateStorePath(ctx, original, cfg.Path); err != nil {
			return err
		}
	}
	return domain.ValidateStorePath(ctx, cfg.StoreRoot, cfg.Path)
}
