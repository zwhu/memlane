package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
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
	"github.com/zwhu/memlane/core/engine"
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
	Store                           *domain.Store
	Unified                         *domain.UnifiedStore
	Native                          *native.Config
	ManagementToken                 string
	CompletionToken                 string
	BridgeEndpoint, BridgeTokenFile string
	ProbeRuntime                    map[string]any
	AgentTokens                     map[string]string
	DaemonStatus                    func(context.Context) map[string]any
	DiscoveryOptions                agents.DiscoveryOptions
	GatewayURL                      string
	DiscoverHostWorkspaces          bool
	HookBinaryPath                  string
	HookBinaryPathFn                func(hostKind, profileDir string) string
	OutputLanguage                  string
	CompletionMaxConcurrency        int
	CompletionTurnTimeout           time.Duration
	InboxWorkers                    int
	SessionExtractFallback          time.Duration
	SessionExtractBatchSize         int
	DatasetExtractCooldown          time.Duration
	ConflictReviewInterval          time.Duration
	ConflictReviewIdleDelay         time.Duration
}

type GatewayStack struct {
	Gateway      *gateway.Server
	Profiles     *profiles.Service
	EngineCloser io.Closer
}

type activeProfileGate struct {
	store     *domain.Store
	unified   *domain.UnifiedStore
	discovery agents.DiscoveryOptions
}

func (g activeProfileGate) ResolveActive(ctx context.Context) (*completion.ActiveProfile, error) {
	if g.unified != nil {
		p, err := g.unified.ActiveGenerationProfile(ctx)
		if errors.Is(err, domain.ErrNotFound) {
			return nil, nil
		}
		if err != nil || p.Mode != "agent_bridge" {
			return nil, err
		}
		return gateway.AgentCompletionProfile(p, g.discovery, true), nil
	}
	state, err := g.store.GetGenerationConfiguration(ctx)
	if err != nil {
		return nil, err
	}
	if state.ActiveProfileID == "" {
		return nil, nil
	}
	p, err := g.store.GetGenerationProfile(ctx, state.ActiveProfileID, state.ActiveRevision)
	if err != nil {
		return nil, err
	}
	if p.Removed || p.Mode != "agent_bridge" {
		return nil, nil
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
	if cfg.Unified != nil {
		return mountUnifiedGatewayStack(ctx, cfg)
	}
	gate := activeProfileGate{store: cfg.Store, discovery: cfg.DiscoveryOptions}
	sharedExec, err := completion.NewExecutor(completion.ExecutorConfig{
		MaxConcurrency: cfg.CompletionMaxConcurrency, TurnTimeout: cfg.CompletionTurnTimeout, Gate: gate,
	})
	if err != nil {
		return nil, err
	}
	nativeCfg := *cfg.Native
	nativeCfg.Completer = bridgeCompleter{executor: sharedExec, discovery: cfg.DiscoveryOptions}
	adapter, err := native.Open(ctx, nativeCfg)
	if err != nil {
		return nil, err
	}
	defer func() {
		if err != nil {
			err = errors.Join(err, adapter.Close())
		}
	}()
	mcpServer, err := mcp.NewServer(mcp.Config{Store: cfg.Store, Engine: adapter})
	if err != nil {
		return nil, err
	}
	if cfg.CompletionToken == "" {
		var secret [32]byte
		if _, err := rand.Read(secret[:]); err != nil {
			return nil, err
		}
		cfg.CompletionToken = hex.EncodeToString(secret[:])
	}
	completions, err := completion.NewServer(completion.Config{
		Token: cfg.CompletionToken, SharedExecutor: sharedExec,
	})
	if err != nil {
		return nil, err
	}
	profileService, err := profiles.NewService(profiles.Config{Store: cfg.Store, Engine: adapter})
	if err != nil {
		return nil, err
	}
	server, err := gateway.NewServer(gateway.Config{
		Store: cfg.Store, Engine: adapter, Models: adapter, Projector: adapter,
		ManagementToken: cfg.ManagementToken, AgentTokens: cfg.AgentTokens, DaemonStatus: cfg.DaemonStatus,
		GatewayURL: cfg.GatewayURL, DiscoverHostWorkspaces: cfg.DiscoverHostWorkspaces,
		DiscoveryOptions:  cfg.DiscoveryOptions,
		HookBinaryPath:    cfg.HookBinaryPath,
		HookBinaryPathFn:  cfg.HookBinaryPathFn,
		CompletionHandler: completions.Handler(), MCPHandler: mcpServer.Handler(), ProfilesHandler: profileService.Handler(),
		InProcessBridge: true,
		OutputLanguage:  cfg.OutputLanguage, BridgeEndpoint: cfg.BridgeEndpoint, BridgeTokenFile: cfg.BridgeTokenFile,
		ProbeRuntime: cfg.ProbeRuntime, InboxWorkers: cfg.InboxWorkers,
		SessionExtractFallback:  cfg.SessionExtractFallback,
		SessionExtractBatchSize: cfg.SessionExtractBatchSize,
		DatasetExtractCooldown:  cfg.DatasetExtractCooldown,
		ConflictReviewInterval:  cfg.ConflictReviewInterval,
		ConflictReviewIdleDelay: cfg.ConflictReviewIdleDelay,
	})
	if err != nil {
		return nil, errors.Join(err, profileService.Close(context.Background()))
	}
	mcpServer.SetRememberService(server.MCPRememberService())
	mcpServer.SetRegistryLocker(server.RegistryLocker())
	mcpServer.SetUnassociatedWorkspaceObserver(server.ObserveUnassociatedWorkspace)
	return &GatewayStack{Gateway: server, Profiles: profileService, EngineCloser: adapter}, nil
}

func runDaemon(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	flags := flag.NewFlagSet("daemon", flag.ContinueOnError)
	flags.SetOutput(stderr)
	path := flags.String("config", "", "runtime configuration")
	listen := flags.String("listen", "", "IPv4 loopback listen address")
	flags.String("engine-url", "", "existing engine URL")
	store := flags.String("store-root", "", "store root")
	managementKey := flags.String("management-token-file", "", "gateway management token file")
	flags.Bool("no-engine-spawn", false, "attach to an existing engine")
	if err := flags.Parse(args); errors.Is(err, flag.ErrHelp) {
		return 0
	} else if err != nil || flags.NArg() != 0 {
		return 2
	}
	attach := false
	flags.Visit(func(f *flag.Flag) {
		if f.Name == "engine-url" || f.Name == "no-engine-spawn" {
			attach = true
		}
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
	if err := serveResolvedDaemon(ctx, cfg, resolved, attach, stdout); err != nil {
		return reportError(stderr, err)
	}
	return 0
}

func serveDaemon(ctx context.Context, cfg runtimeConfig, attach bool, stdout io.Writer) error {
	resolved, err := resolveRuntime(cfg)
	if err != nil {
		return err
	}
	return serveResolvedDaemon(ctx, cfg, resolved, attach, stdout)
}

func serveResolvedDaemon(ctx context.Context, cfg runtimeConfig, resolved resolvedRuntime, attach bool, stdout io.Writer) (err error) {
	if attach {
		return errors.New("native engine does not support --engine-url or --no-engine-spawn attach mode")
	}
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
	if original := cfg.localPath(cfg.ExplicitStore); original != "" && original != cfg.StoreRoot {
		if err := validateNativeStoreFiles(original, cfg.Path); err != nil {
			return err
		}
	}
	if err := validateNativeStoreFiles(cfg.StoreRoot, cfg.Path); err != nil {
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
	var unified *domain.UnifiedStore
	var stack *GatewayStack
	shutdown := func() {
		stop, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		var gatewayStopErr error
		if stack != nil {
			gatewayStopErr = stack.Gateway.Shutdown(stop)
			err = errors.Join(err, gatewayStopErr)
			if stack.Profiles != nil {
				err = errors.Join(err, stack.Profiles.Close(stop))
			}
		}
		err = errors.Join(err, supervisor.Stop(stop))
		bridge.CloseAllPools()
		if errors.Is(gatewayStopErr, gateway.ErrWorkersStillActive) {
			log.Printf("daemon shutdown: background workers still active after drain timeout; skipping engine/store close")
			return
		}
		if stack != nil && stack.EngineCloser != nil {
			err = errors.Join(err, stack.EngineCloser.Close())
		}
		if store != nil {
			err = errors.Join(err, store.Close())
		}
		if unified != nil {
			err = errors.Join(err, unified.Close())
		}
	}
	// Cover failures before the gateway and its dependencies have been assembled.
	defer func() {
		if store == nil && unified == nil {
			shutdown()
		}
	}()

	// P0 + P2 #1: sweep stale daemon-run directories only after holding the
	// exclusive .service-owner flock, and before staging this run's directories.
	cleanupStaleDaemonRunDirs(cfg.StoreRoot)

	if cfg.CompletionTokenFile == "" {
		dir, tempErr := canonicalStoreRuntimeDir(cfg.StoreRoot, "memlane-completion-")
		if tempErr != nil {
			return tempErr
		}
		defer func() { err = errors.Join(err, os.RemoveAll(dir)) }()
		var secret [32]byte
		if _, err := rand.Read(secret[:]); err != nil {
			return err
		}
		completionToken = hex.EncodeToString(secret[:])
		cfg.CompletionTokenFile = filepath.Join(dir, "completion.token")
		if err := os.WriteFile(cfg.CompletionTokenFile, []byte(completionToken), 0o600); err != nil {
			return err
		}
	}
	stackCfg := StackConfig{ManagementToken: management, CompletionToken: completionToken,
		GatewayURL: cfg.GatewayURL, DiscoverHostWorkspaces: true,
		BridgeTokenFile: cfg.CompletionTokenFile, OutputLanguage: cfg.OutputLanguage,
		BridgeEndpoint: strings.TrimRight(cfg.GatewayURL, "/") + "/v1"}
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
		StorePath: cfg.StoreRoot, DBPath: resolved.NativeDBPath,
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
	useUnified, err := domain.IsUnifiedDatabase(ctx, resolved.GovernanceDBPath)
	if err != nil {
		return err
	}
	if useUnified {
		unified, err = domain.OpenUnifiedStore(resolved.GovernanceDBPath)
		stackCfg.Unified = unified
	} else {
		store, err = domain.OpenStore(resolved.GovernanceDBPath)
	}
	if err != nil {
		return err
	}
	defer shutdown()
	stackCfg.Store = store
	stack, err = mountGatewayStack(ctx, stackCfg)
	if err != nil {
		return err
	}

	// P1 #7: gate InboxWorker consumption until the target engine is verified
	// ready and startup preparation completes so new captures stay pending.
	if unified != nil {
		if err := unified.RecoverGatewayWork(ctx); err != nil {
			return err
		}
		if err := stack.Gateway.ApplyActiveGeneration(ctx); err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			stack.Gateway.RecordStartupGenerationFailure(ctx, err)
		}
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
	stack.Gateway.SetManagedEngineGate(false)

	address, err := loopbackAddress(cfg.GatewayURL)
	if err != nil {
		return err
	}
	if _, err := stack.Gateway.StartLoopback(address); err != nil {
		return err
	}
	startupCtx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		runNativeStartup(startupCtx, stack.Gateway, &nativeStartupSettled, time.Second)
		if nativeStartupSettled.Load() {
			lock := stack.Gateway.RegistryLocker()
			lock.Lock()
			defer lock.Unlock()
			registered, err := store.ListAgents(startupCtx, true)
			if err != nil {
				log.Printf("list agents for managed integration sync: %v", err)
				return
			}
			bound := make([]hooks.BoundAgent, 0, len(registered))
			for _, a := range registered {
				bound = append(bound, hooks.BoundAgent{ID: a.ID, Kind: a.Kind, ProfileDir: a.HostProfile,
					KeyFile: a.KeyFile, Inactive: a.Archived || a.RetiredAt != ""})
			}
			if err := hooks.SyncManagedIntegrations(cfg.StoreRoot, cfg.GatewayURL, stackCfg.HookBinaryPath, stackCfg.DiscoveryOptions, bound); err != nil {
				log.Printf("sync managed integrations: %v", err)
			}
		}
	}()
	defer func() {
		cancel()
		<-done
	}()
	if err := supervisor.StartServicesAsync(startupCtx, nil, nil); err != nil {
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

func runNativeStartup(ctx context.Context, server *gateway.Server, settled *atomic.Bool, retryDelay time.Duration) {
	for ctx.Err() == nil {
		if err := prepareNativeGateway(ctx, server); err == nil {
			if ctx.Err() != nil {
				return
			}
			server.ClearStartupPrepareFailure()
			server.SetManagedEngineGate(true)
			settled.Store(true)
			server.NotifyEngineStatus(true, "")
			server.Inbox().Notify()
			return
		}
		timer := time.NewTimer(retryDelay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
	}
}

func prepareNativeGateway(ctx context.Context, server *gateway.Server) error {
	if !server.VerifyEngineReachable(ctx) {
		err := errors.New("native engine is unreachable")
		if ctx.Err() == nil {
			server.RecordStartupEngineFailure(ctx, err)
		}
		return err
	}
	if err := prepareGatewayStartup(ctx, server); err != nil {
		if ctx.Err() == nil {
			log.Printf("gateway startup preparation failed: %v", err)
			server.RecordStartupPrepareFailure(ctx, err)
		}
		return err
	}
	return nil
}

func prepareGatewayStartup(ctx context.Context, server *gateway.Server) error {
	if err := server.ApplyActiveGeneration(ctx); err != nil {
		server.RecordStartupGenerationFailure(ctx, err)
		log.Printf("generation startup failed (extraction paused until model is verified): %s", err)
	}
	return syncGatewayStartupCatalog(ctx, server)
}

func syncGatewayStartupCatalog(ctx context.Context, server *gateway.Server) error {
	started := time.Now()
	stats, err := server.SyncCatalog(ctx)
	if errors.Is(err, os.ErrNotExist) {
		stats = &engine.SyncStats{}
	} else if err != nil {
		return errors.New("initial catalog projection failed")
	}
	log.Printf("catalog startup: datasets=%d docs=%d sessions=%d duration=%s",
		stats.Datasets, stats.DocsProjected, stats.SessionsProjected, time.Since(started).Round(time.Millisecond))
	return nil
}

// daemonOwnerConfig keeps first-install owners visible to bootstrap across process boundaries.
// Daily/dev stores (first_install == nil) use .daemon-owner.json; first-install stores
// (first_install != nil) use .memlane-dev-owner.json via the unified owners.OwnerCodec.
func daemonOwnerConfig(cfg runtimeConfig, endpoints []string) (daemon.Config, error) {
	config := daemon.Config{StoreRoot: cfg.StoreRoot, ConfigPath: cfg.Path, Endpoints: endpoints, LogDir: filepath.Join(cfg.StoreRoot, "logs")}
	if len(cfg.raw) == 0 {
		return config, nil
	}
	var first struct {
		CompletionURL       string                       `json:"completion_url"`
		Installation        *bootstrap.FirstInstallation `json:"first_install"`
		ResourcesDir        string                       `json:"resources_dir"`
		GenerationMode      string                       `json:"generation_mode"`
		GenerationReference *owners.GenerationReference  `json:"generation_reference"`
	}
	if err := json.Unmarshal(cfg.raw, &first); err != nil {
		return config, err
	}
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
	resolvedStore, err := filepath.EvalSymlinks(storeRoot)
	if err != nil {
		return nil, "", err
	}
	canonicalStore, err := filepath.Abs(resolvedStore)
	if err != nil {
		return nil, "", err
	}
	storeInfo, err := os.Stat(canonicalStore)
	if err != nil {
		return nil, "", err
	}
	if !storeInfo.IsDir() {
		return nil, "", errors.New("store root must be a directory")
	}
	storeRootFS, err := os.OpenRoot(canonicalStore)
	if err != nil {
		return nil, "", err
	}
	defer storeRootFS.Close()

	if create {
		if mkErr := storeRootFS.Mkdir("cache", 0o700); mkErr != nil && !errors.Is(mkErr, os.ErrExist) {
			return nil, "", mkErr
		}
	}
	cacheInfo, err := storeRootFS.Lstat("cache")
	if err != nil {
		return nil, "", err
	}
	if cacheInfo.Mode()&os.ModeSymlink != 0 || !cacheInfo.IsDir() {
		return nil, "", errors.New("managed runtime cache directory must be a non-symlink directory")
	}
	cacheRoot, err := storeRootFS.OpenRoot("cache")
	if err != nil {
		return nil, "", err
	}
	defer cacheRoot.Close()

	if create {
		if mkErr := cacheRoot.Mkdir("daemon-run", 0o700); mkErr != nil && !errors.Is(mkErr, os.ErrExist) {
			return nil, "", mkErr
		}
	}
	runInfo, err := cacheRoot.Lstat("daemon-run")
	if err != nil {
		return nil, "", err
	}
	if runInfo.Mode()&os.ModeSymlink != 0 || !runInfo.IsDir() {
		return nil, "", errors.New("managed runtime daemon-run directory must be a non-symlink directory")
	}
	runRoot, err := cacheRoot.OpenRoot("daemon-run")
	if err != nil {
		return nil, "", err
	}
	return runRoot, filepath.Clean(filepath.Join(canonicalStore, "cache", "daemon-run")), nil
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
		var suffix [8]byte
		if _, err := rand.Read(suffix[:]); err != nil {
			return "", err
		}
		name := pattern + hex.EncodeToString(suffix[:])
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
	dirFile, err := runRoot.Open(".")
	if err != nil {
		log.Printf("daemon-run cleanup open dir failed: %v", err)
		return
	}
	entries, err := dirFile.ReadDir(-1)
	_ = dirFile.Close()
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

func mountUnifiedGatewayStack(ctx context.Context, cfg StackConfig) (_ *GatewayStack, err error) {
	nativeCfg := *cfg.Native
	sharedExec, err := completion.NewExecutor(completion.ExecutorConfig{
		MaxConcurrency: cfg.CompletionMaxConcurrency, TurnTimeout: cfg.CompletionTurnTimeout,
		Gate: activeProfileGate{unified: cfg.Unified, discovery: cfg.DiscoveryOptions},
	})
	if err != nil {
		return nil, err
	}
	if nativeCfg.Completer == nil {
		nativeCfg.Completer = bridgeCompleter{executor: sharedExec, discovery: cfg.DiscoveryOptions}
	}
	adapter, err := native.OpenWithHandles(ctx, nativeCfg, cfg.Unified.SQLiteHandles())
	if err != nil {
		return nil, err
	}
	defer func() {
		if err != nil {
			err = errors.Join(err, adapter.Close())
		}
	}()
	mcpServer, err := mcp.NewServer(mcp.Config{Unified: cfg.Unified, Engine: adapter})
	if err != nil {
		return nil, err
	}
	if cfg.CompletionToken == "" {
		var secret [32]byte
		if _, err := rand.Read(secret[:]); err != nil {
			return nil, err
		}
		cfg.CompletionToken = hex.EncodeToString(secret[:])
	}
	completions, err := completion.NewServer(completion.Config{Token: cfg.CompletionToken, SharedExecutor: sharedExec})
	if err != nil {
		return nil, err
	}
	profileService, err := profiles.NewService(profiles.Config{Store: cfg.Unified, Engine: adapter})
	if err != nil {
		return nil, err
	}
	server, err := gateway.NewServer(gateway.Config{Unified: cfg.Unified, Engine: adapter, Models: adapter,
		ManagementToken: cfg.ManagementToken, AgentTokens: cfg.AgentTokens, DaemonStatus: cfg.DaemonStatus,
		OutputLanguage: cfg.OutputLanguage, InboxWorkers: cfg.InboxWorkers, InProcessBridge: true,
		BridgeEndpoint: cfg.BridgeEndpoint, BridgeTokenFile: cfg.BridgeTokenFile, DiscoveryOptions: cfg.DiscoveryOptions,
		GatewayURL: cfg.GatewayURL, ProbeRuntime: cfg.ProbeRuntime, MCPHandler: mcpServer.Handler(),
		CompletionHandler: completions.Handler(), ProfilesHandler: profileService.Handler()})
	if err != nil {
		return nil, errors.Join(err, profileService.Close(context.Background()))
	}
	mcpServer.SetRememberService(server.MCPRememberService())
	mcpServer.SetRegistryLocker(server.RegistryLocker())
	return &GatewayStack{Gateway: server, Profiles: profileService, EngineCloser: adapter}, nil
}
