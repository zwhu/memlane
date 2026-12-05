package bootstrap

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/zwhu/memlane/core/setup"
	"github.com/zwhu/memlane/internal/supervisor"
	"github.com/zwhu/memlane/kit/aiinstaller"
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
	ready, err := FirstRuntimeReady(ctx, configPath)
	if err != nil {
		return runtimeStatusError(err.Error()), nil
	}
	if ready {
		return LocalRuntimeStatus{State: "ready", Plan: NativeEnginePlan(config.Root, Ready, "")}, nil
	}
	if awaitingOwner(inspection.Record.Phase) {
		health, err := config.checkControl(ctx, "/api/health")
		if err == nil {
			switch health["status"] {
			case "starting", "pending", "initializing":
				return starting, nil
			default:
				detail, _ := health["engine_error"].(string)
				detail = cmp.Or(detail, "网关或记忆引擎健康检查未通过")
				return runtimeStatusError(detail), nil
			}
		}
		if inspection.Record.Phase == "starting" {
			return starting, nil
		}
	}
	return LocalRuntimeStatus{State: "error", Detail: "已运行的服务未通过健康检查"}, nil
}

func runtimeStatusError(detail string) LocalRuntimeStatus {
	return LocalRuntimeStatus{State: "error", Detail: RedactInstallerText(detail)}
}

// OpenLocalRuntime opens the existing runtime binding for first-run activation.
func OpenLocalRuntime(configPath, executable string) (FirstRuntime, error) {
	config, err := loadFirstRuntimeConfig(configPath)
	if err != nil {
		return FirstRuntime{}, err
	}
	hostHome, err := os.UserHomeDir()
	if err != nil {
		return FirstRuntime{}, err
	}
	resources := config.ResourcesDir
	// Older configs may only identify the current generation through graph_assets.
	var graphPath string
	if (resources == "" || resources == config.EngineWorkDir) && json.Unmarshal(config.GraphAssets, &graphPath) == nil {
		installation := filepath.Dir(resources)
		if resources == "" {
			installation = filepath.Dir(filepath.Dir(filepath.Dir(filepath.Dir(graphPath))))
		}
		if hash, ok := managedGraphAssetsHash(installation, graphPath); ok {
			resources = filepath.Join(installation, "runtime-"+hash)
		}
	}
	if _, ok := RuntimeHashFromDir(resources); !ok || !filepath.IsAbs(resources) {
		return FirstRuntime{}, errors.New("已有运行配置缺少可用的资源版本")
	}
	switch info, err := os.Stat(resources); {
	case err != nil:
		return FirstRuntime{}, err
	case !info.IsDir():
		return FirstRuntime{}, errors.New("已有运行配置的资源路径不是目录")
	}
	prepared := FirstRuntime{ConfigPath: configPath, StoreRoot: config.Root, Resources: resources, HostHome: hostHome, Executable: executable}
	_, err = validateFirstRuntimeLaunch(prepared)
	return prepared, err
}

// PrepareLocalRuntime prepares the native store binding and bundled resources.
func PrepareLocalRuntime(ctx context.Context, configPath, executable string, assets fs.FS, options EnvironmentOptions) (FirstRuntime, error) {
	config, existing, err := localRuntimeConfig(configPath)
	if err != nil {
		return FirstRuntime{}, err
	}
	prepared, err := prepareLocalRuntime(ctx, configPath, executable, assets, options, config, existing, false)
	var binding concurrentRuntimeBinding
	if !errors.As(err, &binding) {
		return prepared, err
	}
	config, err = loadFirstRuntimeConfig(configPath)
	if err != nil {
		return FirstRuntime{}, err
	}
	if err := binding.verify(config); err != nil {
		return FirstRuntime{}, err
	}
	options.ProtectedStore = binding.root
	return prepareLocalRuntime(ctx, configPath, executable, assets, options, config, true, false)
}

func prepareLocalRuntime(ctx context.Context, configPath, executable string, assets fs.FS, options EnvironmentOptions, config firstRuntimeConfig, existing, upgrade bool) (FirstRuntime, error) {
	env, err := localRuntimeEnvironment(ctx, configPath, assets, options, config, existing)
	if err != nil {
		return FirstRuntime{}, err
	}
	result, err := env.prepareFirstRuntime(ctx, configPath, assets, upgrade)
	if executable != "" {
		result.Executable = executable
	}
	return result, err
}

// PrepareLocalRuntimeForUpgrade stages a new runtime generation for a verified
// existing store without changing its running owner.
func PrepareLocalRuntimeForUpgrade(ctx context.Context, configPath, executable string, assets fs.FS, options EnvironmentOptions) (FirstRuntime, error) {
	config, existing, err := localRuntimeConfig(configPath)
	if err != nil {
		return FirstRuntime{}, err
	}
	if !existing {
		return FirstRuntime{}, os.ErrNotExist
	}
	return prepareLocalRuntime(ctx, configPath, executable, assets, options, config, true, true)
}

// StartLocalRuntime joins a concurrent startup or launches the stopped service.
func StartLocalRuntime(ctx context.Context, configPath, executable string, assets fs.FS, options EnvironmentOptions) error {
	var adopted *concurrentRuntimeBinding
	for {
		err := startLocalRuntime(ctx, configPath, executable, assets, options, adopted)
		var binding concurrentRuntimeBinding
		if errors.As(err, &binding) {
			adopted = &binding
			options.ProtectedStore = binding.root
			continue
		}
		if !errors.Is(err, ErrPreparationBusy) && !errors.Is(err, supervisor.ErrUpgradeLocked) &&
			!errors.Is(err, supervisor.ErrOwnerLocked) && !errors.Is(err, supervisor.ErrOwnerBusy) {
			return err
		}
		timer := time.NewTimer(250 * time.Millisecond)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
	}
}

func startLocalRuntime(ctx context.Context, configPath, executable string, assets fs.FS, options EnvironmentOptions, adopted *concurrentRuntimeBinding) error {
	config, existing, err := localRuntimeConfig(configPath)
	if err != nil {
		return err
	}
	if adopted != nil {
		if err := adopted.verify(config); err != nil {
			return err
		}
	}
	if options.ProtectedStore != "" && (!existing || config.Root != options.ProtectedStore) {
		return errors.New("已有内容库绑定不同，不能切换或新建另一套库")
	}
	if existing {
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
	prepared, err := prepareLocalRuntime(ctx, configPath, executable, assets, options, config, existing, false)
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
	_, err := os.Lstat(configPath)
	switch {
	case errors.Is(err, os.ErrNotExist):
		return config, false, nil
	case err != nil:
		return config, false, err
	}
	config, err = loadFirstRuntimeConfig(configPath)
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

func (e *environment) installer() aiinstaller.Installer {
	return componentInstaller(e.Options.Root)
}

func componentInstaller(root string) aiinstaller.Installer {
	return aiinstaller.Installer{Root: filepath.Join(root, "installation")}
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
	tail := []string{}
	for {
		resolved, err := filepath.EvalSymlinks(p)
		if err == nil {
			for n := len(tail) - 1; n >= 0; n-- {
				resolved = filepath.Join(resolved, tail[n])
			}
			return resolved, nil
		}
		if !errors.Is(err, os.ErrNotExist) {
			return "", err
		}
		if _, statErr := os.Lstat(p); !errors.Is(statErr, os.ErrNotExist) {
			return "", err
		}
		parent := filepath.Dir(p)
		if parent == p {
			return "", err
		}
		tail = append(tail, filepath.Base(p))
		p = parent
	}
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
	var prospectiveStore string
	switch {
	case existing:
		if options.ProtectedStore != "" && options.ProtectedStore != storeRoot {
			return nil, errors.New("已有内容库绑定不同")
		}
		options.ProtectedStore = storeRoot
	case options.ProtectedStore != "":
		return nil, errors.New("已有内容库缺少原运行配置，请恢复配置后继续")
	default:
		prospectiveStore, err = ProspectiveStoreRoot(configPath)
		if err != nil {
			return nil, err
		}
		storeRoot = prospectiveStore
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

type Status = aiinstaller.Status
type Requirement = aiinstaller.ComponentSpec

const (
	Available    = aiinstaller.Available
	Missing      = aiinstaller.Missing
	Incompatible = aiinstaller.Incompatible
	Installing   = aiinstaller.Installing
	Failed       = aiinstaller.Failed
	Cancelled    = aiinstaller.Cancelled
	Ready        = aiinstaller.Ready
)

type Observation = aiinstaller.Observation
type Item = aiinstaller.Item
type Plan = aiinstaller.Plan

var ErrPreparationBusy = aiinstaller.ErrPreparationBusy

type DiagnosticInput = aiinstaller.DiagnosticInput

func RedactInstallerText(s string) string { return aiinstaller.RedactText(s) }

func Diagnostics(input DiagnosticInput) (string, string, error) {
	return setup.Diagnostics(input)
}
func ExportDiagnostic(path string, input DiagnosticInput) error {
	return setup.ExportDiagnostic(path, input)
}

var ProxyFunc = aiinstaller.ProxyFunc
