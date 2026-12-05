package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"log"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/zwhu/memlane/core/domain"

	"github.com/zwhu/memlane/core/engine/native"
	"github.com/zwhu/memlane/core/gateway"
	"github.com/zwhu/memlane/core/gateway/completion"
	"github.com/zwhu/memlane/core/gateway/mcp"
	"github.com/zwhu/memlane/core/hooks"
	"github.com/zwhu/memlane/core/profiles"
	"github.com/zwhu/memlane/internal/bootstrap"
	owners "github.com/zwhu/memlane/internal/supervisor"
	"github.com/zwhu/memlane/kit/agents"
	"github.com/zwhu/memlane/kit/agents/bridge"
	"github.com/zwhu/memlane/kit/daemon"
)

type StackConfig struct {
	gateway.Config
	Native                   *native.Config
	CompletionToken          string
	CompletionMaxConcurrency int
	CompletionTurnTimeout    time.Duration
}

type GatewayStack struct {
	Gateway  *gateway.Server
	Profiles *profiles.Service
	Engine   *native.Engine
}

type activeProfileGate struct {
	store     *domain.Store
	discovery agents.DiscoveryOptions
}

func (g activeProfileGate) ResolveActive(ctx context.Context) (*completion.ActiveProfile, error) {
	p, err := g.store.ActiveGenerationProfile(ctx)
	if errors.Is(err, domain.ErrNotFound) {
		return nil, nil
	}
	if err != nil || p.Mode != "agent_bridge" {
		return nil, err
	}
	return gateway.AgentCompletionProfile(p, g.discovery, true), nil
}

func MountGatewayStack(cfg StackConfig) (*GatewayStack, error) {
	return mountGatewayStack(context.Background(), cfg)
}

func mountGatewayStack(ctx context.Context, cfg StackConfig) (_ *GatewayStack, err error) {
	if cfg.Native == nil {
		return nil, errors.New("native engine configuration is required")
	}
	if cfg.Store == nil {
		return nil, errors.New("domain store is required")
	}
	nativeCfg := *cfg.Native
	sharedExec, err := completion.NewExecutor(completion.ExecutorConfig{
		MaxConcurrency: cfg.CompletionMaxConcurrency, TurnTimeout: cfg.CompletionTurnTimeout,
		Gate: activeProfileGate{store: cfg.Store, discovery: cfg.DiscoveryOptions},
	})
	if err != nil {
		return nil, err
	}
	if nativeCfg.Completer == nil {
		nativeCfg.Completer = bridgeCompleter{executor: sharedExec, discovery: cfg.DiscoveryOptions}
	}
	adapter, err := native.OpenWithHandles(ctx, nativeCfg, cfg.Store.SQLiteHandles())
	if err != nil {
		return nil, err
	}
	defer func() {
		if err != nil {
			err = errors.Join(err, adapter.Close())
		}
	}()
	mcpServer, err := mcp.NewServer(mcp.Config{Unified: cfg.Store, Engine: adapter})
	if err != nil {
		return nil, err
	}
	if cfg.CompletionToken == "" {
		cfg.CompletionToken = randomHex(32)
	}
	completions, err := completion.NewServer(completion.Config{Token: cfg.CompletionToken, SharedExecutor: sharedExec})
	if err != nil {
		return nil, err
	}
	profileService, err := profiles.NewService(profiles.Config{Store: cfg.Store, Engine: adapter})
	if err != nil {
		return nil, err
	}
	cfg.Unified, cfg.Engine, cfg.Models = cfg.Store, adapter, adapter
	cfg.InProcessBridge = true
	cfg.MCPHandler, cfg.CompletionHandler, cfg.ProfilesHandler = mcpServer.Handler(), completions.Handler(), profileService.Handler()
	server, err := gateway.NewServer(cfg.Config)
	if err != nil {
		return nil, errors.Join(err, profileService.Close(context.Background()))
	}
	mcpServer.SetRememberService(server.MCPRememberService())
	mcpServer.SetRegistryLocker(server.RegistryLocker())
	return &GatewayStack{Gateway: server, Profiles: profileService, Engine: adapter}, nil
}

func runDaemon(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	flags := commandFlags("daemon", stderr)
	path := flags.String("config", "", "runtime configuration")
	listen := flags.String("listen", "", "IPv4 loopback listen address")
	flags.String("engine-url", "", "existing engine URL")
	store := flags.String("store-root", "", "store root")
	managementKey := flags.String("management-token-file", "", "gateway management token file")
	flags.Bool("no-engine-spawn", false, "attach to an existing engine")
	if ok, code := parseFlags(flags, args, true); !ok {
		return code
	}
	attach := false
	flags.Visit(func(f *flag.Flag) {
		attach = attach || f.Name == "engine-url" || f.Name == "no-engine-spawn"
	})
	if attach {
		return reportError(stderr, errors.New("native engine does not support --engine-url or --no-engine-spawn attach mode"))
	}
	cfg, err := readRuntime(*path)
	if err != nil {
		return reportError(stderr, err)
	}
	if *store != "" {
		cfg.StoreRoot = *store
		cfg.ExplicitStore = strings.TrimSpace(*store)
	}
	cfg.ManagementTokenFile = firstNonempty(*managementKey, cfg.ManagementTokenFile)
	if *listen != "" {
		cfg.GatewayURL = "http://" + *listen
		cfg.ExplicitGateway = cfg.GatewayURL
	}
	resolved, err := resolveRuntime(cfg)
	if err != nil {
		return reportError(stderr, err)
	}
	gatewayAddr, err := loopbackAddress(resolved.GatewayURL)
	if err != nil {
		return reportError(stderr, err)
	}
	resolved.GatewayURL = "http://" + gatewayAddr
	ctx, stop := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
	defer stop()
	return reportError(stderr, serveResolvedDaemon(ctx, cfg, resolved, stdout))
}

func serveDaemon(ctx context.Context, cfg runtimeConfig, stdout io.Writer) error {
	resolved, err := resolveRuntime(cfg)
	if err != nil {
		return err
	}
	return serveResolvedDaemon(ctx, cfg, resolved, stdout)
}

func serveResolvedDaemon(ctx context.Context, cfg runtimeConfig, resolved resolvedRuntime, stdout io.Writer) (err error) {
	cfg.StoreRoot, cfg.GatewayURL = resolved.CanonicalStoreRoot, resolved.GatewayURL
	if cur, rlimitErr := daemon.EnsureFileDescriptorLimit(daemon.DefaultTargetNoFileLimit); rlimitErr != nil {
		log.Printf("daemon rlimit nofile raise skipped: current=%d err=%v", cur, rlimitErr)
	}
	management, err := hooks.ReadPrivateKey(cfg.ManagementTokenFile)
	if err != nil {
		return fmt.Errorf("management token: %w", err)
	}
	var completionToken string
	if cfg.CompletionTokenFile != "" {
		completionToken, err = hooks.ReadPrivateKey(cfg.CompletionTokenFile)
		if err != nil {
			return fmt.Errorf("completion token: %w", err)
		}
	}
	if err := cfg.validateNativeStore(); err != nil {
		return err
	}
	daemonConfig, err := daemonOwnerConfig(cfg, []string{cfg.GatewayURL})
	if err != nil {
		return err
	}
	if err := ensureNativeStoreRoot(cfg.StoreRoot); err != nil {
		return err
	}
	supervisor := daemon.New(daemonConfig)
	if err := supervisor.StartOwner(ctx); err != nil {
		return err
	}
	var store *domain.Store
	var stack *GatewayStack
	var tokenDir string
	defer func() {
		defer func() {
			if tokenDir != "" {
				err = errors.Join(err, os.RemoveAll(tokenDir))
			}
		}()
		stop, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		var gatewayStopErr error
		if stack != nil {
			gatewayStopErr = stack.Gateway.Shutdown(stop)
			err = errors.Join(err, gatewayStopErr)
			err = errors.Join(err, stack.Profiles.Close(stop))
		}
		err = errors.Join(err, supervisor.Stop(stop))
		bridge.CloseAllPools()
		if errors.Is(gatewayStopErr, gateway.ErrWorkersStillActive) {
			log.Printf("daemon shutdown: background workers still active after drain timeout; skipping engine/store close")
			return
		}
		if stack != nil {
			err = errors.Join(err, stack.Engine.Close())
		}
		if store != nil {
			err = errors.Join(err, store.Close())
		}
	}()

	// P0 + P2 #1: sweep stale daemon-run directories only after holding the
	// exclusive .service-owner flock, and before staging this run's directories.
	cleanupStaleDaemonRunDirs(cfg.StoreRoot)

	if cfg.CompletionTokenFile == "" {
		tokenDir, err = canonicalStoreRuntimeDir(cfg.StoreRoot, "memlane-completion-")
		if err != nil {
			return err
		}
		completionToken = randomHex(32)
		cfg.CompletionTokenFile = filepath.Join(tokenDir, "completion.token")
		if err := os.WriteFile(cfg.CompletionTokenFile, []byte(completionToken), 0o600); err != nil {
			return err
		}
	}
	stackCfg := StackConfig{CompletionToken: completionToken, Config: gateway.Config{ManagementToken: management,
		GatewayURL: cfg.GatewayURL, DiscoverHostWorkspaces: true,
		BridgeTokenFile: cfg.CompletionTokenFile, OutputLanguage: cfg.OutputLanguage,
		BridgeEndpoint: strings.TrimRight(cfg.GatewayURL, "/") + "/v1"}}
	if exe, err := os.Executable(); err == nil && filepath.IsAbs(exe) && !isEphemeralExecutable(exe) {
		stackCfg.HookBinaryPath = filepath.Clean(exe)
	}
	stackCfg.HookBinaryPathFn = func(hostKind, profileDir string) string {
		if bindingPath, err := hooks.ResolveBindingFilePath("", os.Getenv); err == nil {
			if file, entry, found, err := hooks.ReadHookBinding(bindingPath, hostKind, profileDir); err == nil && found && entry.BinaryPath != "" {
				_, bindingStore := hooks.CanonicalHookProfileKey(file.StoreRoot)
				_, currentStore := hooks.CanonicalHookProfileKey(cfg.StoreRoot)
				if bindingStore != "" && bindingStore == currentStore {
					return entry.BinaryPath
				}
			}
		}
		if stable, _, err := hooks.ResolveStableHookBinary(stackCfg.HookBinaryPath, "", os.Getenv); err == nil && stable != "" {
			return stable
		}
		return hooks.ReadSyncedHookBinary(cfg.StoreRoot, hostKind, profileDir)
	}
	stackCfg.Native = &native.Config{
		StorePath:      cfg.StoreRoot,
		OutputLanguage: cfg.OutputLanguage,
	}
	stackCfg.ProbeRuntime = map[string]any{"output_language": cfg.OutputLanguage}

	var nativeStartupSettled atomic.Bool
	stackCfg.DaemonStatus = func(context.Context) map[string]any {
		s := supervisor.Snapshot()
		state := s.State
		if !nativeStartupSettled.Load() {
			state = daemon.StateStarting
		}
		return map[string]any{"owner_pid": s.OwnerPID, "phase": s.Phase, "state": state, "services": s.Services}
	}
	// Coalesce active-session Q&As into debounced session flushes, space out
	// per-dataset extracts, and keep workers available for capture_trace and capture_qa
	// ingestion while extraction calls occupy bridge slots.
	stackCfg.CompletionMaxConcurrency = completion.DefaultBridgeMaxConcurrency
	stackCfg.CompletionTurnTimeout = bridge.DefaultTurnTimeout
	stackCfg.InboxWorkers = 4
	stackCfg.SessionExtractFallback = 24 * time.Hour
	stackCfg.SessionExtractBatchSize = 150
	stackCfg.DatasetExtractCooldown = 0
	stackCfg.ConflictReviewInterval = gateway.DefaultConflictReviewInterval
	stackCfg.ConflictReviewIdleDelay = gateway.DefaultConflictReviewIdleDelay
	if err := validateNativeStoreFiles(cfg.StoreRoot, cfg.Path); err != nil {
		return err
	}
	if err := refuseLegacyRuntimeStore(ctx, resolved.CanonicalStoreRoot); err != nil {
		return err
	}
	store, err = domain.OpenStore(resolved.GovernanceDBPath)
	if err != nil {
		return err
	}
	stackCfg.Store = store
	stack, err = mountGatewayStack(ctx, stackCfg)
	if err != nil {
		return err
	}
	if err := store.RecoverGatewayWork(ctx); err != nil {
		return err
	}
	if err := stack.Gateway.ApplyActiveGeneration(ctx); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		stack.Gateway.RecordStartupGenerationFailure(ctx, err)
	}
	nativeStartupSettled.Store(true)
	address, err := loopbackAddress(cfg.GatewayURL)
	if err != nil {
		return err
	}
	if _, err := stack.Gateway.StartLoopback(address); err != nil {
		return err
	}
	if err := supervisor.StartServicesAsync(ctx, nil, nil); err != nil {
		return err
	}
	if _, err := fmt.Fprintf(stdout, "Memlane gateway listening on %s\n", address); err != nil {
		return err
	}
	return stack.Gateway.WaitLoopback(ctx)
}

func ensureNativeStoreRoot(root string) error {
	if err := validateNativeAncestors(root); err != nil {
		return err
	}
	if err := os.MkdirAll(root, 0o700); err != nil {
		return fmt.Errorf("create native store_root: %w", err)
	}
	f, err := os.OpenFile(root, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_DIRECTORY, 0)
	if err != nil {
		return fmt.Errorf("open native store_root: %w", err)
	}
	defer f.Close()
	opened, err := f.Stat()
	if err != nil {
		return err
	}
	if err := validateNativeRootInfo(root, opened); err != nil {
		return err
	}
	info, err := os.Lstat(root)
	if err != nil {
		return err
	}
	if !os.SameFile(info, opened) {
		return fmt.Errorf("native store_root %q changed during validation", root)
	}
	return nil
}

// daemonOwnerConfig keeps first-install owners visible to bootstrap across process boundaries.
// Daily/dev stores (first_install == nil) use .daemon-owner.json; first-install stores
// (first_install != nil) use .memlane-dev-owner.json via the unified owners.OwnerCodec.
func daemonOwnerConfig(cfg runtimeConfig, endpoints []string) (daemon.Config, error) {
	if cfg.firstRuntimeErr != nil {
		return daemon.Config{}, cfg.firstRuntimeErr
	}
	config := daemon.Config{StoreRoot: cfg.StoreRoot, ConfigPath: cfg.Path, Endpoints: endpoints, LogDir: filepath.Join(cfg.StoreRoot, "logs")}
	first := cfg.firstRuntime
	if first.Installation == nil {
		return config, nil
	}
	resourcesDir := cfg.localPath(firstNonempty(first.ResourcesDir, cfg.EngineWorkDir))
	hash, _ := bootstrap.RuntimeHashFromDir(resourcesDir)
	if first.Installation.Setup {
		config.PhaseOnReady = "first_install_setup"
	}
	config.Endpoints = []string{"", firstNonempty(first.CompletionURL, cfg.GatewayURL), cfg.GatewayURL}
	config.OwnerMetadata = owners.OwnerMetadata{
		ResourcesDir:        resourcesDir,
		ResourcesHash:       hash,
		RuntimeConfig:       cfg.Path,
		GenerationMode:      first.GenerationMode,
		GenerationReference: first.GenerationReference,
	}.Encode()
	config.LockConfig = owners.FirstInstallLockConfig()
	return config, nil
}

func loopbackAddress(raw string) (string, error) {
	if err := hooks.ValidateGatewayURL(raw); err != nil {
		return "", err
	}
	u, err := url.Parse(raw)
	if err != nil {
		return "", err
	}
	return "127.0.0.1:" + u.Port(), nil
}

var managedDaemonRunPrefixes = []string{
	"memlane-completion-",
	"memlane-engine-code-",
	"memlane-engine-",
}

func isManagedDaemonRunEntry(name string) bool {
	for _, prefix := range managedDaemonRunPrefixes {
		if strings.HasPrefix(name, prefix) {
			return true
		}
	}
	return false
}

// openSafeDaemonRunRoot anchors storeRoot -> cache -> daemon-run via fd-backed
// os.OpenRoot handles so directory creation and cleanup are immune to symlink
// swaps and path re-resolution TOCTOU.
func openSafeDaemonRunRoot(storeRoot string, create bool) (*os.Root, string, error) {
	canonicalStore, err := filepath.EvalSymlinks(storeRoot)
	if err != nil {
		return nil, "", err
	}
	canonicalStore, err = filepath.Abs(canonicalStore)
	if err != nil {
		return nil, "", err
	}
	root, err := os.OpenRoot(canonicalStore)
	if err != nil {
		return nil, "", err
	}
	for _, name := range []string{"cache", "daemon-run"} {
		child, err := openDaemonRunChild(root, name, create)
		_ = root.Close()
		if err != nil {
			return nil, "", err
		}
		root = child
	}
	return root, filepath.Join(canonicalStore, "cache", "daemon-run"), nil
}

func openDaemonRunChild(parent *os.Root, name string, create bool) (*os.Root, error) {
	if create {
		if err := parent.Mkdir(name, 0o700); err != nil && !errors.Is(err, os.ErrExist) {
			return nil, err
		}
	}
	info, err := parent.Lstat(name)
	if err != nil {
		return nil, err
	}
	if !info.IsDir() {
		return nil, fmt.Errorf("managed runtime %s directory must be a non-symlink directory", name)
	}
	child, err := parent.OpenRoot(name)
	if err != nil {
		return nil, err
	}
	opened, err := child.Stat(".")
	if err == nil && !os.SameFile(info, opened) {
		err = fmt.Errorf("managed runtime %s directory changed during validation", name)
	}
	if err != nil {
		return nil, errors.Join(err, child.Close())
	}
	return child, nil
}

// canonicalStoreRuntimeDir creates a symlink-free private directory under
// storeRoot using fd-anchored os.OpenRoot so detached daemons survive ephemeral
// wrapper TMPDIR cleanup without path re-resolution TOCTOU.
func canonicalStoreRuntimeDir(storeRoot, pattern string) (string, error) {
	runRoot, basePath, err := openSafeDaemonRunRoot(storeRoot, true)
	if err != nil {
		return "", err
	}
	defer runRoot.Close()

	for range 8 {
		name := pattern + randomHex(8)
		if err := runRoot.Mkdir(name, 0o700); err != nil {
			if errors.Is(err, os.ErrExist) {
				continue
			}
			return "", err
		}
		return filepath.Join(basePath, name), nil
	}
	return "", errors.New("failed to allocate unique managed runtime directory")
}

// cleanupStaleDaemonRunDirs sweeps leftover managed runtime directories under
// <storeRoot>/cache/daemon-run via fd-anchored os.Root after the exclusive
// .service-owner lock is held, refusing symlinks and preserving active dirs.
func cleanupStaleDaemonRunDirs(storeRoot string, keepDirs ...string) {
	runRoot, basePath, err := openSafeDaemonRunRoot(storeRoot, false)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			log.Printf("daemon-run cleanup skipped: %v", err)
		}
		return
	}
	defer runRoot.Close()

	keep := make(map[string]struct{}, len(keepDirs))
	for _, dir := range keepDirs {
		if strings.TrimSpace(dir) == "" {
			continue
		}
		keep[filepath.Clean(dir)] = struct{}{}
	}
	entries, err := fs.ReadDir(runRoot.FS(), ".")
	if err != nil {
		log.Printf("daemon-run cleanup read dir failed: %v", err)
		return
	}
	for _, entry := range entries {
		name := entry.Name()
		if !isManagedDaemonRunEntry(name) {
			continue
		}
		candidate := filepath.Clean(filepath.Join(basePath, name))
		if _, protected := keep[candidate]; protected {
			continue
		}
		info, statErr := runRoot.Lstat(name)
		if statErr != nil {
			continue
		}
		if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
			log.Printf("daemon-run cleanup skipped non-directory or symlink entry %s", name)
			continue
		}
		if rmErr := runRoot.RemoveAll(name); rmErr != nil {
			log.Printf("daemon-run cleanup remove %s failed: %v", name, rmErr)
		}
	}
}
