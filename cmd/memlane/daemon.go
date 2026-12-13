package main

import (
	"context"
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
	RecallBurstCapacity      int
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
	mcpServer, err := mcp.NewServer(mcp.Config{Store: cfg.Store, Engine: adapter, RecallBurstCapacity: cfg.RecallBurstCapacity})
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
	profileService, err := profiles.NewService(profiles.Config{
		Store:               cfg.Store,
		Engine:              adapter,
		DatasetResolver:     cfg.Store.EnsureProtectedProfileDataset,
		Discovery:           cfg.DiscoveryOptions,
		FilterDetectedHosts: true,
	})
	if err != nil {
		return nil, err
	}
	cfg.Engine, cfg.Models = adapter, adapter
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
	var attach bool
	flags.Visit(func(f *flag.Flag) {
		switch f.Name {
		case "engine-url", "no-engine-spawn":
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
		cfg.ExplicitStore = strings.TrimSpace(*store)
	}
	cfg.ManagementTokenFile = firstNonempty(*managementKey, cfg.ManagementTokenFile)
	if *listen != "" {
		cfg.ExplicitGateway = "http://" + *listen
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
	if err := cfg.validateNativeStore(ctx); err != nil {
		return err
	}
	daemonConfig := daemonOwnerConfig(cfg)
	if err := ensureNativeStoreRoot(cfg.StoreRoot); err != nil {
		return err
	}
	owner, err := daemon.AcquireOwnerSession(ctx, daemonConfig)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, owner.Stop()) }()
	currentExe, _ := os.Executable()
	sqlLogMode, sqlSlowThreshold := resolveDaemonSQLLogMode(cfg, os.Getenv, currentExe)
	stopSQLLog, err := startDaemonSQLLogger(cfg.StoreRoot, sqlLogMode, sqlSlowThreshold)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, stopSQLLog()) }()
	var store *domain.Store
	var stack *GatewayStack
	var tokenPath string
	defer func() {
		if tokenPath != "" {
			err = errors.Join(err, os.Remove(tokenPath))
		}
	}()
	defer func() {
		stop, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		var gatewayStopErr error
		if stack != nil {
			gatewayStopErr = stack.Gateway.Shutdown(stop)
			err = errors.Join(err, gatewayStopErr, stack.Profiles.Close(stop))
		}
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

	if cfg.CompletionTokenFile == "" {
		completionToken = randomHex(32)
		tokenPath, err = writeDaemonToken(cfg.StoreRoot, completionToken)
		if err != nil {
			return err
		}
		cfg.CompletionTokenFile = tokenPath
	}
	stackCfg := StackConfig{
		CompletionToken: completionToken, CompletionMaxConcurrency: completion.DefaultBridgeMaxConcurrency,
		CompletionTurnTimeout: bridge.DefaultTurnTimeout,
		Native:                &native.Config{StorePath: cfg.StoreRoot, OutputLanguage: cfg.OutputLanguage},
		Config: gateway.Config{
			ManagementToken: management, GatewayURL: cfg.GatewayURL, DiscoverHostWorkspaces: true,
			BridgeTokenFile: cfg.CompletionTokenFile, OutputLanguage: cfg.OutputLanguage,
			BridgeEndpoint:          strings.TrimRight(cfg.GatewayURL, "/") + "/v1",
			InboxWorkers:            4,
			SessionExtractIdle:      30 * time.Minute,
			SessionExtractFallback:  2 * time.Hour,
			SessionExtractBatchSize: 12,
			ProbeRuntime:            map[string]any{"output_language": cfg.OutputLanguage},
		},
	}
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
	stackCfg.DaemonStatus = func(context.Context) map[string]any {
		s := owner.Snapshot()
		return map[string]any{"owner_pid": s.OwnerPID, "phase": s.Phase, "state": s.State, "services": []any{}}
	}
	if err := domain.ValidateStorePath(ctx, cfg.StoreRoot, cfg.Path); err != nil {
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
	address, err := loopbackAddress(cfg.GatewayURL)
	if err != nil {
		return err
	}
	if _, err := stack.Gateway.StartLoopback(address); err != nil {
		return err
	}
	if err := owner.MarkReady(); err != nil {
		return err
	}
	if _, err := fmt.Fprintf(stdout, "Memlane gateway listening on %s\n", address); err != nil {
		return err
	}
	return stack.Gateway.WaitLoopback(ctx)
}

func ensureNativeStoreRoot(root string) error {
	if err := domain.ValidateStorePath(context.Background(), root, ""); err != nil {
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
	opened, statErr := f.Stat()
	info, pathErr := os.Lstat(root)
	if err := errors.Join(statErr, pathErr); err != nil {
		return err
	}
	if err := domain.ValidateStoreRootInfo(root, opened); err != nil {
		return err
	}
	if !os.SameFile(info, opened) {
		return fmt.Errorf("native store_root %q changed during validation", root)
	}
	return nil
}

func daemonOwnerConfig(cfg runtimeConfig) daemon.OwnerSessionConfig {
	config := daemon.OwnerSessionConfig{StoreRoot: cfg.StoreRoot, ConfigPath: cfg.Path, Endpoints: []string{cfg.GatewayURL}}
	exePath, _ := bootstrap.CurrentExecutablePath()
	exeHash, _ := bootstrap.CurrentExecutableHash()
	if cfg.First == nil {
		if exePath != "" || exeHash != "" {
			config.OwnerMetadata = bootstrap.RuntimeOwnerMetadata{
				ExecutablePath: exePath,
				ExecutableHash: exeHash,
				RuntimeConfig:  cfg.Path,
			}.Encode()
		}
		return config
	}
	if cfg.First.Setup {
		config.PhaseOnReady = "first_install_setup"
	}
	bootstrap.ConfigureLauncherLogs(&config)
	resourcesDir := cfg.localPath(firstNonempty(cfg.ResourcesDir, cfg.EngineWorkDir))
	hash, _ := bootstrap.RuntimeHashFromDir(resourcesDir)
	config.OwnerMetadata = bootstrap.RuntimeOwnerMetadata{
		ResourcesDir: resourcesDir, ResourcesHash: hash,
		ExecutablePath: exePath, ExecutableHash: exeHash,
		RuntimeConfig: cfg.Path, GenerationMode: cfg.GenerationMode, GenerationReference: cfg.GenerationReference,
	}.Encode()
	if cfg.CompletionURL != "" && cfg.CompletionURL != cfg.GatewayURL {
		config.Endpoints = append(config.Endpoints, cfg.CompletionURL)
	}
	return config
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

// Keep the bridge token beside the private store so it outlives the launching
// command's scratch directory. Each owner removes only the file it created.
func writeDaemonToken(store, token string) (string, error) {
	f, err := os.CreateTemp(store, ".completion-*.token")
	if err != nil {
		return "", err
	}
	_, writeErr := f.WriteString(token)
	if err := errors.Join(writeErr, f.Close()); err != nil {
		return "", errors.Join(err, os.Remove(f.Name()))
	}
	return f.Name(), nil
}
