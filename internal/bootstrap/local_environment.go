package bootstrap

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"

	"github.com/zwhu/memlane/core/setup"
)

func localRuntimeEnvironment(ctx context.Context, configPath, executable string, assets fs.FS, options EnvironmentOptions, config firstRuntimeConfig, existing, prepare bool) (*environment, error) {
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
	manifestAssets, err := fs.Sub(assets, "engine")
	if err != nil {
		return nil, err
	}
	service, modelSpec, err := setup.LoadRuntimeManifests(manifestAssets)
	if err != nil {
		return nil, err
	}
	if executable == "" {
		executable, err = os.Executable()
		if err != nil {
			return nil, err
		}
	}
	executable = canonicalRuntimePath(executable)
	bundle := filepath.Join(filepath.Dir(filepath.Dir(executable)), "Resources", "onboarding")
	sourceSpec := service.SourceSpec
	env := &environment{Options: options, source: sourceSpec, model: modelSpec, prospectiveStore: prospectiveStore}
	add := func(req Requirement, obs Observation) {
		env.plan.Items = append(env.plan.Items, Item{Requirement: req, Observation: obs})
	}
	pythonReq := Requirement{ID: "python", Name: "Python", Purpose: "运行本地记忆引擎"}
	runtimeReq := Requirement{ID: "runtime", Name: "Cognee", Purpose: "提供本地数据库、向量计算及服务能力"}
	uvReq := Requirement{ID: "uv", Name: "安装工具", Purpose: "安装标准 Python 依赖"}
	sourceReq := Requirement{
		ID: "cognee-source", Name: "Cognee 官方源码归档", Version: sourceSpec.Commit, Digest: sourceSpec.SHA256,
		Destination: filepath.Join(root, "cognee-"+sourceSpec.Commit[:12]),
	}
	modelDigest := modelSpec.Digest()
	modelReq := Requirement{
		ID: "embedding", Name: "本地向量模型", Version: modelSpec.Model, Digest: modelDigest,
		Destination: filepath.Join(root, "embedding-"+modelDigest[:12]),
	}
	candidate := options.Python
	if candidate == "" {
		candidate = defaultLocalPython()
	}
	defaultCandidate := candidate
	if existing && config.Python != "" {
		candidate = config.Python
	}
	python, engine, err := inspectLocalPython(ctx, candidate, service.SDKVersion)
	if err != nil {
		return nil, err
	}
	if engine.Status != Available && defaultCandidate != "" && defaultCandidate != candidate {
		fallbackPython, fallbackEngine, err := inspectLocalPython(ctx, defaultCandidate, service.SDKVersion)
		if err != nil {
			return nil, err
		}
		if fallbackEngine.Status == Available || python.Status != Available && fallbackPython.Status == Available {
			candidate = defaultCandidate
			python, engine = fallbackPython, fallbackEngine
		}
	}
	pythonReq.Destination, pythonReq.Version = candidate, "3.10–3.14"
	runtimeReq.Destination, runtimeReq.Version = candidate, service.SDKVersion
	add(pythonReq, python)
	add(runtimeReq, engine)
	env.Options.Python = candidate
	if engine.Status != Available {
		uv := env.Options.UV
		if uv == "" {
			uv = discoverUV()
		}
		uvObservation := Observation{Status: Missing, Path: uv, Reason: "找不到 uv"}
		if info, err := os.Stat(uv); err == nil && info.Mode().IsRegular() && info.Mode().Perm()&0111 != 0 {
			uvObservation.Status, uvObservation.Reason = Available, ""
		}
		uvReq.Destination = uv
		add(uvReq, uvObservation)
	}
	var stored firstStoreInput
	if existing {
		stored, err = readFirstStoreInput(config.Root, config.receipt)
		if err != nil {
			return nil, err
		}
		if config.Commit != sourceSpec.Commit || stored.ModelDigest != modelSpec.Digest() {
			return nil, errors.New("已有内容库与随包组件版本不同")
		}
	}

	source := Observation{Status: Missing, Version: sourceSpec.Commit, Fingerprint: sourceSpec.SHA256}
	model := Observation{Status: Missing, Version: modelSpec.Model, Fingerprint: modelSpec.Digest()}
	archive := filepath.Join(bundle, "service.tar.gz")
	switch {
	case existing:
		source.Path, archive = stored.Source, stored.Archive
		err = VerifySource(archive, source.Path, sourceSpec.SHA256, sourceSpec.Packages)
	case options.Source != "" && options.Archive != "":
		source.Path, archive = options.Source, options.Archive
		err = VerifySource(archive, source.Path, sourceSpec.SHA256, sourceSpec.Packages)
	default:
		managedSource := filepath.Join(sourceReq.Destination, "source")
		managedArchive := filepath.Join(sourceReq.Destination, "service.tar.gz")
		if VerifySource(managedArchive, managedSource, sourceSpec.SHA256, sourceSpec.Packages) == nil {
			source.Path, archive = managedSource, managedArchive
		} else {
			source.Path = archive
			err = checkBundledArchive(ctx, archive, sourceSpec.SHA256)
		}
	}
	source.Status, source.Reason = localAssetResult(err, "Cognee 官方源码归档")
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	model.Path = filepath.Join(bundle, "models")
	switch {
	case existing:
		model.Path = stored.ModelCache
	case options.ModelCache != "":
		model.Path = options.ModelCache
	default:
		if VerifyModelFiles(ctx, modelReq.Destination, modelSpec) == nil {
			model.Path = modelReq.Destination
		}
	}
	err = VerifyModelFiles(ctx, model.Path, modelSpec)
	model.Status, model.Reason = localAssetResult(err, "固定向量模型")
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	add(sourceReq, source)
	add(modelReq, model)

	if prepare && env.plan.Complete() {
		if err := ProbeModel(ctx, candidate, model.Path, modelSpec); err != nil {
			return nil, err
		}
		if source.Path == archive {
			source.Path, archive, err = stageLocalSource(ctx, env, sourceReq, archive)
			if err != nil {
				return nil, err
			}
		}
		if model.Path == filepath.Join(bundle, "models") {
			model.Path, err = stageLocalModel(ctx, env, modelReq.Destination, model.Path)
			if err != nil {
				return nil, err
			}
		}
		env.Options.Archive = archive
		env.Options.Source = source.Path
		env.Options.ModelCache = model.Path
	}
	return env, nil
}

func localAssetResult(err error, name string) (Status, string) {
	if err == nil {
		return Available, ""
	}
	if errors.Is(err, os.ErrNotExist) {
		return Missing, name + "缺失"
	}
	return Incompatible, name + "校验失败：" + RedactInstallerText(err.Error())
}
