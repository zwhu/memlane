package bootstrap

import (
	"cmp"
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/zwhu/memlane/core/setup"
	"github.com/zwhu/memlane/internal/supervisor"
)

type LocalRuntimeStatus struct {
	State  string `json:"state"`
	Plan   Plan   `json:"plan"`
	Detail string `json:"detail,omitempty"`
}

// InspectLocalRuntime checks the live owner before inspecting offline dependencies.
func InspectLocalRuntime(ctx context.Context, configPath, executable string, assets fs.FS, options EnvironmentOptions) (LocalRuntimeStatus, error) {
	config, existing, err := localRuntimeConfig(configPath)
	if err != nil {
		return LocalRuntimeStatus{}, err
	}
	if existing {
		state, err := inspectLiveLocalRuntime(ctx, configPath, config)
		if err != nil || state.State != "stopped" {
			return state, err
		}
	}
	env, err := localRuntimeEnvironment(ctx, configPath, assets, options, config, existing)
	if err != nil {
		return LocalRuntimeStatus{}, err
	}
	return LocalRuntimeStatus{State: "stopped", Plan: env.plan}, nil
}

func inspectLiveLocalRuntime(ctx context.Context, configPath string, config firstRuntimeConfig) (LocalRuntimeStatus, error) {
	inspection, err := supervisor.InspectOwnerReadOnly(config.Root)
	switch {
	case err != nil:
		return LocalRuntimeStatus{}, err
	case !inspection.Locked:
		return LocalRuntimeStatus{State: "stopped"}, nil
	case inspection.ReceiptErr != nil:
		return runtimeStatusError(inspection.ReceiptErr.Error()), nil
	}
	starting := LocalRuntimeStatus{State: "starting", Plan: NativeEnginePlan(config.Root, Available, "")}
	if !inspection.HasReceipt {
		return starting, nil
	}
	ready, health, err := config.runtimeHealth(ctx, configPath)
	switch {
	case err != nil:
		return runtimeStatusError(err.Error()), nil
	case ready:
		return LocalRuntimeStatus{State: "ready", Plan: NativeEnginePlan(config.Root, Ready, "")}, nil
	case health["status"] == "starting", health["status"] == "pending", health["status"] == "initializing",
		health == nil && inspection.Record.Phase == "starting":
		return starting, nil
	}
	detail, _ := health["engine_error"].(string)
	return runtimeStatusError(cmp.Or(detail, "已运行的服务未通过健康检查")), nil
}

func runtimeStatusError(detail string) LocalRuntimeStatus {
	return LocalRuntimeStatus{State: "error", Detail: RedactInstallerText(detail)}
}

// OpenLocalRuntime opens the existing runtime binding for first-run activation.
func OpenLocalRuntime(configPath, executable string) (FirstRuntime, error) {
	if !filepath.IsAbs(configPath) {
		return FirstRuntime{}, errors.New("首次运行配置需要绝对路径")
	}
	config, err := loadWritableRuntimeConfig(configPath)
	if err != nil {
		return FirstRuntime{}, err
	}
	resources := config.ResourcesDir
	if _, ok := RuntimeHashFromDir(resources); !ok || !filepath.IsAbs(resources) {
		return FirstRuntime{}, errors.New("已有运行配置缺少可用的资源版本")
	}
	switch info, err := os.Stat(resources); {
	case err != nil:
		return FirstRuntime{}, err
	case !info.IsDir():
		return FirstRuntime{}, errors.New("已有运行配置的资源路径不是目录")
	}
	return runtimeBinding(configPath, config.Root, resources, executable)
}

func runtimeBinding(configPath, root, resources, executable string) (FirstRuntime, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return FirstRuntime{}, err
	}
	return FirstRuntime{ConfigPath: configPath, StoreRoot: root, Resources: resources, HostHome: home, Executable: executable}, nil
}

// PrepareLocalRuntime prepares the native store binding and bundled resources.
func PrepareLocalRuntime(ctx context.Context, configPath, executable string, assets fs.FS, options EnvironmentOptions) (FirstRuntime, error) {
	return prepareLocalRuntime(ctx, configPath, executable, assets, options, false)
}

// PrepareLocalRuntimeForUpgrade stages assets without publishing the resource binding.
func PrepareLocalRuntimeForUpgrade(ctx context.Context, configPath, executable string, assets fs.FS, options EnvironmentOptions) (FirstRuntime, error) {
	return prepareLocalRuntime(ctx, configPath, executable, assets, options, true)
}

func prepareLocalRuntime(ctx context.Context, configPath, executable string, assets fs.FS, options EnvironmentOptions, upgrade bool) (FirstRuntime, error) {
	config, existing, err := localRuntimeConfig(configPath)
	if err != nil {
		return FirstRuntime{}, err
	}
	if upgrade && !existing {
		return FirstRuntime{}, os.ErrNotExist
	}
	return prepareRuntimeBinding(ctx, configPath, executable, assets, options, config, existing, upgrade)
}

func prepareRuntimeBinding(ctx context.Context, configPath, executable string, assets fs.FS, options EnvironmentOptions, config firstRuntimeConfig, existing, upgrade bool) (FirstRuntime, error) {
	env, err := localRuntimeEnvironment(ctx, configPath, assets, options, config, existing)
	if err != nil {
		return FirstRuntime{}, err
	}
	result, err := env.prepareFirstRuntime(ctx, configPath, assets, upgrade)
	var peer concurrentRuntimeBinding
	if errors.As(err, &peer) {
		config, err = loadFirstRuntimeConfig(configPath)
		if err == nil {
			err = peer.verify(config)
		}
		if err != nil {
			return FirstRuntime{}, err
		}
		env.Options.ProtectedStore, env.prospectiveStore = peer.root, ""
		result, err = env.prepareFirstRuntime(ctx, configPath, assets, upgrade)
	}
	if executable != "" {
		result.Executable = executable
	}
	return result, err
}

// StartLocalRuntime joins a concurrent startup or launches the stopped service.
func StartLocalRuntime(ctx context.Context, configPath, executable string, assets fs.FS, options EnvironmentOptions) error {
	for {
		err := startLocalRuntime(ctx, configPath, executable, assets, options)
		if !errors.Is(err, ErrPreparationBusy) && !errors.Is(err, supervisor.ErrUpgradeLocked) &&
			!errors.Is(err, supervisor.ErrOwnerLocked) && !errors.Is(err, supervisor.ErrOwnerBusy) {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(250 * time.Millisecond):
		}
	}
}

func startLocalRuntime(ctx context.Context, configPath, executable string, assets fs.FS, options EnvironmentOptions) error {
	config, existing, err := localRuntimeConfig(configPath)
	if err != nil {
		return err
	}
	if options.ProtectedStore != "" && (!existing || config.Root != options.ProtectedStore) {
		return errors.New("已有内容库绑定不同，不能切换或新建另一套库")
	}
	if existing {
		if err := checkNativeStoreLocation(config.Root); err != nil {
			return err
		}
		state, err := inspectLiveLocalRuntime(ctx, configPath, config)
		if err != nil {
			return err
		}
		switch state.State {
		case "ready":
			return nil
		case "starting":
			return waitFirstRuntimeDetached(ctx, config.Root, configPath, nil)
		case "error":
			return errors.New(state.Detail)
		}
	}
	prepared, err := prepareRuntimeBinding(ctx, configPath, executable, assets, options, config, existing, false)
	if err != nil {
		return err
	}
	return StartFirstRuntimeDetached(ctx, prepared)
}

func localRuntimeConfig(configPath string) (firstRuntimeConfig, bool, error) {
	var config firstRuntimeConfig
	if !filepath.IsAbs(configPath) {
		return config, false, errors.New("首次运行配置需要绝对路径")
	}
	if _, err := os.Lstat(configPath); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			err = nil
		}
		return config, false, err
	}
	config, err := loadFirstRuntimeConfig(configPath)
	return config, true, err
}

type EnvironmentOptions struct {
	Root           string
	ProtectedStore string

	SelectedAgents []string
}

type environment struct {
	Options          EnvironmentOptions
	plan             Plan
	prospectiveStore string
}

func (e *environment) installer() installerLock {
	return componentInstaller(e.Options.Root)
}

func componentInstaller(root string) installerLock {
	return installerLock{Root: filepath.Join(root, "installation")}
}

func validateComponentLocation(componentRoot, protectedStore string) error {
	if protectedStore == "" {
		return nil
	}
	root, err := prospectivePath(componentRoot)
	if err != nil {
		return err
	}
	store, err := prospectivePath(protectedStore)
	if err != nil {
		return err
	}
	if nativePathsOverlap(root, store) {
		return errors.New("组件目录必须与现有日常库分开，保留原目录不变")
	}
	return nil
}

func prospectivePath(p string) (string, error) {
	p, err := filepath.Abs(p)
	if err != nil {
		return "", err
	}
	resolved, err := filepath.EvalSymlinks(p)
	if !errors.Is(err, os.ErrNotExist) {
		return resolved, err
	}
	if _, statErr := os.Lstat(p); !errors.Is(statErr, os.ErrNotExist) || filepath.Dir(p) == p {
		return "", err
	}
	parent, err := prospectivePath(filepath.Dir(p))
	if err != nil {
		return "", err
	}
	return filepath.Join(parent, filepath.Base(p)), nil
}

func NativeEnginePlan(storeRoot string, status Status, reason string) Plan {
	return Plan{Items: []Item{{
		Requirement: Requirement{
			ID:      "native-engine",
			Name:    "Memlane 原生记忆引擎",
			Purpose: "内置 Go SQLite + FTS5 + 向量检索引擎",
			Version: setup.DefaultVersion,
		},
		Observation: Observation{
			Status:  status,
			Version: setup.DefaultVersion,
			Path:    strings.TrimSpace(storeRoot),
			Reason:  strings.TrimSpace(reason),
		},
	}}}
}

func localRuntimeEnvironment(ctx context.Context, configPath string, assets fs.FS, options EnvironmentOptions, config firstRuntimeConfig, existing bool) (*environment, error) {
	if runtime.GOOS != "darwin" {
		return nil, errors.New("此安装入口需要 macOS")
	}
	root, err := ComponentRoot(options.Root)
	if err != nil {
		return nil, err
	}
	options.Root = root
	storeRoot := config.Root
	prospectiveStore := ""
	if existing {
		if options.ProtectedStore != "" && options.ProtectedStore != storeRoot {
			return nil, errors.New("已有内容库绑定不同")
		}
		options.ProtectedStore = storeRoot
	} else {
		if options.ProtectedStore != "" {
			return nil, errors.New("已有内容库缺少原运行配置，请恢复配置后继续")
		}
		storeRoot, err = ProspectiveStoreRoot(configPath)
		if err != nil {
			return nil, err
		}
		prospectiveStore = storeRoot
	}
	if err := validateComponentLocation(root, storeRoot); err != nil {
		return nil, err
	}
	if assets == nil {
		return nil, errors.New("随包运行资源缺失")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return &environment{
		Options:          options,
		prospectiveStore: prospectiveStore,
		plan:             NativeEnginePlan(storeRoot, Available, ""),
	}, nil
}
