package bootstrap

import (
	"context"
	"errors"
	"io/fs"
	"runtime"

	"github.com/zwhu/memlane/core/setup"
)

func localRuntimeEnvironment(ctx context.Context, configPath string, assets fs.FS, options EnvironmentOptions, config firstRuntimeConfig, existing bool) (*environment, error) {
	if runtime.GOOS != "darwin" {
		return nil, errors.New("此安装入口需要 macOS")
	}
	root, err := ComponentRoot(options.Root)
	if err != nil {
		return nil, err
	}
	options.Root = root
	var prospectiveStore string
	if existing {
		if options.ProtectedStore != "" && options.ProtectedStore != config.Root {
			return nil, errors.New("已有内容库绑定不同")
		}
		options.ProtectedStore = config.Root
		if err := validateComponentLocation(options); err != nil {
			return nil, err
		}
	} else {
		if options.ProtectedStore != "" {
			return nil, errors.New("已有内容库缺少原运行配置，请恢复配置后继续")
		}
		prospectiveStore, err = ProspectiveStoreRoot(configPath)
		if err != nil {
			return nil, err
		}
		if err := validateComponentLocation(EnvironmentOptions{Root: root, ProtectedStore: prospectiveStore}); err != nil {
			return nil, err
		}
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
		plan: Plan{Items: []Item{{
			Requirement: Requirement{ID: "native-engine", Name: "Memlane 原生记忆引擎", Purpose: "内置 Go SQLite + FTS5 + 向量检索引擎（零 Python 依赖）", Version: setup.DefaultVersion},
			Observation: Observation{Status: Available, Version: setup.DefaultVersion},
		}}},
	}, nil
}
