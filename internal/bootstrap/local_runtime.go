package bootstrap

import (
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"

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
	env, err := localRuntimeEnvironment(ctx, configPath, executable, assets, options, config, existing, false)
	if err != nil {
		return LocalRuntimeStatus{}, err
	}
	state := LocalRuntimeStatus{State: "stopped", Plan: env.plan}
	var problems []string
	for _, item := range state.Plan.Items {
		if item.Observation.Status == Available {
			continue
		}
		problems = append(problems, item.Observation.Reason)
		if item.Observation.transientTimeout {
			state.State = "error"
		} else if item.Requirement.ID == "python" || item.Requirement.ID == "runtime" || item.Requirement.ID == "uv" {
			if state.State != "error" {
				state.State = "needs_install"
			}
		} else {
			state.State = "error"
		}
	}
	state.Detail = strings.Join(problems, "；")
	return state, nil
}

func inspectLiveLocalRuntime(ctx context.Context, configPath string, config firstRuntimeConfig) (LocalRuntimeStatus, error) {
	inspection, err := supervisor.InspectOwnerReadOnly(config.Root)
	if err != nil {
		return LocalRuntimeStatus{}, err
	}
	if !inspection.Locked {
		return LocalRuntimeStatus{State: "stopped"}, nil
	}
	if inspection.ReceiptErr != nil {
		return LocalRuntimeStatus{State: "error", Detail: RedactInstallerText(inspection.ReceiptErr.Error())}, nil
	}
	if !inspection.HasReceipt {
		return LocalRuntimeStatus{State: "starting"}, nil
	}
	ready, err := FirstRuntimeReady(ctx, configPath)
	if err != nil {
		return LocalRuntimeStatus{State: "error", Detail: RedactInstallerText(err.Error())}, nil
	}
	if ready {
		return LocalRuntimeStatus{State: "ready"}, nil
	}
	switch inspection.Record.Phase {
	case "", "starting", "first_install_setup", "ready":
		health, err := loopbackJSON(ctx, config.Control.URL, "/api/health", config.Control.TokenFile, "Authorization", "Bearer ")
		if err == nil {
			switch health["status"] {
			case "starting", "pending", "initializing":
				return LocalRuntimeStatus{State: "starting"}, nil
			default:
				detail, _ := health["engine_error"].(string)
				if detail == "" {
					detail = "网关或记忆引擎健康检查未通过"
				}
				return LocalRuntimeStatus{State: "error", Detail: RedactInstallerText(detail)}, nil
			}
		}
		if inspection.Record.Phase == "starting" {
			return LocalRuntimeStatus{State: "starting"}, nil
		}
	}
	return LocalRuntimeStatus{State: "error", Detail: "已运行的服务未通过健康检查"}, nil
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
	resources := config.EngineWorkDir
	// The normal startup path refreshes this managed binding to the staged
	// generation, while the original engine_work_dir may reference an older one.
	var graphPath string
	if json.Unmarshal(config.GraphAssets, &graphPath) == nil {
		installation := filepath.Dir(resources)
		if hash, ok := managedGraphAssetsHash(installation, graphPath); ok {
			resources = filepath.Join(installation, "runtime-"+hash)
		}
	}
	if _, ok := RuntimeHashFromDir(resources); !ok || !filepath.IsAbs(resources) {
		return FirstRuntime{}, errors.New("已有运行配置缺少可用的资源版本")
	}
	info, err := os.Stat(resources)
	if err != nil {
		return FirstRuntime{}, err
	}
	if !info.IsDir() {
		return FirstRuntime{}, errors.New("已有运行配置的资源路径不是目录")
	}
	prepared := FirstRuntime{ConfigPath: configPath, StoreRoot: config.Root, Python: config.Python, Resources: resources, HostHome: hostHome, Executable: executable}
	_, err = validateFirstRuntimeLaunch(prepared)
	return prepared, err
}

// PrepareLocalRuntime verifies the user's interpreter and prepares only local assets.
func PrepareLocalRuntime(ctx context.Context, configPath, executable string, assets fs.FS, options EnvironmentOptions) (FirstRuntime, error) {
	config, existing, err := localRuntimeConfig(configPath)
	if err != nil {
		return FirstRuntime{}, err
	}
	prepared, err := prepareLocalRuntime(ctx, configPath, executable, assets, options, config, existing)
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
	return prepareLocalRuntime(ctx, configPath, executable, assets, options, config, true)
}

func prepareLocalRuntime(ctx context.Context, configPath, executable string, assets fs.FS, options EnvironmentOptions, config firstRuntimeConfig, existing bool) (FirstRuntime, error) {
	env, err := localRuntimeEnvironment(ctx, configPath, executable, assets, options, config, existing, true)
	if err != nil {
		return FirstRuntime{}, err
	}
	if !env.plan.Complete() {
		if !existing {
			current, appeared, err := localRuntimeConfig(configPath)
			if err != nil {
				return FirstRuntime{Plan: env.plan}, err
			}
			if appeared {
				return FirstRuntime{Plan: env.plan}, env.concurrentBinding(current)
			}
		}
		var problems []string
		for _, item := range env.plan.Items {
			if item.Observation.Status != Available {
				problems = append(problems, item.Requirement.ID+"： "+item.Observation.Reason)
			}
		}
		return FirstRuntime{Plan: env.plan}, errors.New(strings.Join(problems, "；"))
	}
	result, err := env.PrepareFirstRuntime(ctx, configPath, assets)
	if err == nil && existing && result.Python != config.Python {
		err = replaceStoppedRuntimePython(configPath, config, result.Python)
	}
	if executable != "" {
		result.Executable = executable
	}
	return result, err
}

// PrepareLocalRuntimeForUpgrade stages a new runtime generation for a verified
// existing store. The running owner's paths and Python remain untouched.
func PrepareLocalRuntimeForUpgrade(ctx context.Context, configPath, executable string, assets fs.FS, options EnvironmentOptions) (FirstRuntime, error) {
	config, existing, err := localRuntimeConfig(configPath)
	if err != nil {
		return FirstRuntime{}, err
	}
	if !existing {
		return FirstRuntime{}, os.ErrNotExist
	}
	env, err := localRuntimeEnvironment(ctx, configPath, executable, assets, options, config, true, false)
	if err != nil {
		return FirstRuntime{}, err
	}
	if env.Options.Python != config.Python {
		return FirstRuntime{Plan: env.plan}, errors.New("请停止服务并修复配置中的 Python 后再升级")
	}
	prepared, err := env.PrepareFirstRuntimeForUpgrade(ctx, configPath, assets)
	if executable != "" {
		prepared.Executable = executable
	}
	return prepared, err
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
	prepared, err := prepareLocalRuntime(ctx, configPath, executable, assets, options, config, existing)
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
	if errors.Is(err, os.ErrNotExist) {
		return config, false, nil
	}
	if err != nil {
		return config, false, err
	}
	config, err = loadFirstRuntimeConfig(configPath)
	return config, true, err
}

func replaceStoppedRuntimePython(configPath string, expected firstRuntimeConfig, python string) error {
	upgrade, err := supervisor.AcquireUpgradeLock(expected.Root)
	if err != nil {
		return err
	}
	defer upgrade.Release()
	owner, err := supervisor.AcquireOwner(expected.Root)
	if err != nil {
		return err
	}
	defer owner.Release()
	parent, err := os.OpenFile(filepath.Dir(configPath), os.O_RDONLY|syscall.O_DIRECTORY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return err
	}
	defer parent.Close()
	if err := syscall.Flock(int(parent.Fd()), syscall.LOCK_EX); err != nil {
		return err
	}
	raw, err := privateRead(configPath)
	if err != nil {
		return err
	}
	var doc map[string]json.RawMessage
	if err := json.Unmarshal(raw, &doc); err != nil {
		return err
	}
	current, err := loadFirstRuntimeConfig(configPath)
	if err != nil {
		return err
	}
	if current.Root != expected.Root || current.receipt != expected.receipt {
		return errors.New("已有内容库已变化")
	}
	if current.Python == python {
		return nil
	}
	if current.Python != expected.Python {
		return errors.New("Python 配置已变化")
	}
	if !filepath.IsAbs(python) {
		return errors.New("替换运行配置需要明确的 Python 路径")
	}
	doc["python"], err = json.Marshal(python)
	if err != nil {
		return err
	}
	return writeFirstRuntimeJSON(configPath, doc)
}
