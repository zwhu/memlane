package bootstrap

import (
	"cmp"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io/fs"
	"net"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/zwhu/memlane/core/domain"
	"github.com/zwhu/memlane/kit/daemon"
)

type RuntimeConfig struct {
	Embedding           json.RawMessage           `json:"embedding,omitempty"`
	ControlURL          string                    `json:"control_url"`
	ManagementTokenFile string                    `json:"management_token_file"`
	EngineWorkDir       string                    `json:"engine_work_dir"`
	CompletionTokenFile string                    `json:"completion_token_file"`
	OutputLanguage      string                    `json:"output_language"`
	AgentKeyFiles       map[string]string         `json:"agent_key_files"`
	GenerationReference *FirstGenerationReference `json:"generation_reference"`
	First               *FirstInstallation        `json:"first_install"`
	OfficialData        string                    `json:"official_data"`
	Commit              string                    `json:"service_commit"`
	StoreRoot           string                    `json:"store_root"`
	ResourcesDir        string                    `json:"resources_dir"`
	Engine              string                    `json:"engine"`
	GatewayURL          string                    `json:"gateway_url"`
	GraphAssets         json.RawMessage           `json:"graph_assets"`
	CompletionURL       string                    `json:"completion_url"`
	TokenFile           string                    `json:"token_file"`
	GenerationFile      string                    `json:"generation_file"`
	GenerationMode      string                    `json:"generation_mode"`
	Model               string                    `json:"model"`
	Control             ProjectControlConfig      `json:"project_control"`

	ExplicitStore, ExplicitGateway, Path string `json:"-"`
}

type ProjectControlConfig struct {
	URL                 string            `json:"url"`
	RegistryFile        string            `json:"registry_file"`
	ManagementTokenFile string            `json:"management_token_file"`
	AgentKeyFiles       map[string]string `json:"agent_control_token_files"`
}

type firstRuntimeConfig struct {
	RuntimeConfig
	Root    string `json:"-"`
	receipt StoreReceipt
}

type RuntimeOwnerMetadata struct {
	ResourcesDir        string                    `json:"resources_dir,omitempty"`
	ResourcesHash       string                    `json:"resources_hash,omitempty"`
	RuntimeConfig       string                    `json:"runtime_config,omitempty"`
	GenerationMode      string                    `json:"generation_mode,omitempty"`
	GenerationReference *FirstGenerationReference `json:"generation_reference,omitempty"`
}

func (m RuntimeOwnerMetadata) Encode() json.RawMessage {
	raw, _ := json.Marshal(m)
	return raw
}

const defaultRuntimeConfigRelativePath = "Library/Application Support/Memlane/runtime.json"

func DefaultRuntimeConfig() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, defaultRuntimeConfigRelativePath), nil
}

func loadFirstRuntimeConfig(path string) (firstRuntimeConfig, error) {
	config, err := readJSON[firstRuntimeConfig](path)
	if err != nil {
		return config, err
	}
	config.Root = cmp.Or(config.StoreRoot, config.OfficialData)
	config.Control.URL = cmp.Or(config.Control.URL, config.GatewayURL, config.ControlURL)
	config.Control.ManagementTokenFile = cmp.Or(config.Control.ManagementTokenFile, config.ManagementTokenFile)
	if config.First == nil || config.First.Schema != 1 || len(config.First.StoreID) != 32 || !filepath.IsAbs(config.Root) {
		return config, errors.New("已有配置不属于首次安装，保留原配置与内容库")
	}
	receipt, err := readJSON[StoreReceipt](filepath.Join(config.Root, "store-identity.json"))
	if err != nil {
		return config, err
	}
	if receipt.Schema != 1 || !receipt.StorageInitialized || receipt.StoreID != config.First.StoreID ||
		(config.Commit != "" && receipt.SourceCommit != "" && receipt.SourceCommit != config.Commit) ||
		(config.TokenFile != "" && config.TokenFile != filepath.Join(config.Root, "owner.token")) {
		return config, errors.New("首次运行配置与内容库身份不同，保留原配置")
	}
	config.receipt = receipt
	return config, nil
}

func loadWritableRuntimeConfig(path string) (firstRuntimeConfig, error) {
	config, err := loadFirstRuntimeConfig(path)
	if err == nil {
		err = domain.ValidateStorePath(context.Background(), config.Root, path)
	}
	return config, err
}

func (config firstRuntimeConfig) sameStore(other firstRuntimeConfig) bool {
	return config.Root == other.Root && config.receipt == other.receipt
}

var errStoreBindingChanged = errors.New("已有内容库绑定不同，不能切换或新建另一套库")

func (e *environment) prepareFirstRuntime(ctx context.Context, configPath string, assets fs.FS, upgrade bool) (FirstRuntime, error) {
	var prepared FirstRuntime
	config, existing, err := localRuntimeConfig(configPath)
	if err != nil {
		return prepared, err
	}
	root := config.Root
	switch {
	case existing && cmp.Or(e.Options.ProtectedStore, e.prospectiveStore) != root:
		return prepared, errStoreBindingChanged
	case !existing && upgrade:
		return prepared, os.ErrNotExist
	case !existing && e.Options.ProtectedStore != "":
		return prepared, errors.New("已有内容库缺少原运行配置，请恢复配置后继续")
	case !existing:
		root = e.prospectiveStore
		if root == "" {
			root, err = ProspectiveStoreRoot(configPath)
			if err != nil {
				return prepared, err
			}
		}
	}
	prepared.Plan = e.plan
	executable, err := os.Executable()
	if err != nil {
		return prepared, err
	}
	binding, err := runtimeBinding(configPath, root, "", executable)
	if err != nil {
		return prepared, err
	}
	if err := ctx.Err(); err != nil {
		return prepared, err
	}
	binding.Plan = e.plan
	if !existing {
		binding.Resources, config, err = e.initializeRuntimeBinding(ctx, configPath, root, assets)
		if err != nil {
			return prepared, err
		}
		if config.First == nil {
			return binding, nil
		}
	}
	if err := domain.ValidateStorePath(ctx, root, configPath); err != nil {
		return prepared, err
	}
	binding.Resources, err = PrepareRuntimeResources(ctx, e.installer().Root, assets)
	if err == nil && !upgrade {
		err = updateRuntimeResources(configPath, config, binding.Resources)
	}
	if err != nil {
		return prepared, err
	}
	return binding, nil
}

// Serialize publication on the parent inode, which survives replacing the config.
// A matching peer binding is returned for the normal existing-store path.
func (e *environment) initializeRuntimeBinding(ctx context.Context, configPath, root string, assets fs.FS) (string, firstRuntimeConfig, error) {
	var peer firstRuntimeConfig
	parentPath := filepath.Dir(configPath)
	if err := validateManagedResourcePath(parentPath); err != nil {
		return "", peer, err
	}
	if err := os.MkdirAll(parentPath, 0700); err != nil {
		return "", peer, err
	}
	unlock, err := lockDirectory(parentPath, syscall.LOCK_EX|syscall.LOCK_NB)
	if errors.Is(err, syscall.EWOULDBLOCK) {
		err = ErrPreparationBusy
	}
	if err != nil {
		return "", peer, err
	}
	defer unlock()
	if config, existing, err := localRuntimeConfig(configPath); err != nil {
		return "", peer, err
	} else if existing {
		if config.Root != root {
			return "", peer, errStoreBindingChanged
		}
		return "", config, nil
	}
	store, err := e.InitializeStore(ctx, root, configPath, assets)
	if err != nil {
		return "", peer, err
	}
	return store.Resources, peer, writeFirstRuntimeConfig(configPath, store)
}

func writeFirstRuntimeConfig(configPath string, store StoreResult) error {
	root := store.Root
	owner, err := daemon.AcquireOwner(root)
	if err != nil {
		return err
	}
	defer owner.Release()
	if _, err := os.Lstat(configPath); !errors.Is(err, os.ErrNotExist) {
		return errors.Join(errors.New("首次运行配置已存在或无法核对"), err)
	}
	if err := validatePrivateToken(store.TokenFile); err != nil {
		return err
	}
	completionToken, managementToken := filepath.Join(root, "completion.token"), filepath.Join(root, "management.token")
	for _, name := range []string{completionToken, managementToken} {
		if err := ensurePrivateToken(name); err != nil {
			return err
		}
	}
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		return err
	}
	defer listener.Close()
	gateway := "http://" + listener.Addr().String()
	return writeFirstRuntimeJSON(configPath, map[string]any{
		"engine":        "native",
		"first_install": FirstInstallation{Schema: 1, StoreID: store.Receipt.StoreID, Setup: true},
		"store_root":    root, "resources_dir": store.Resources,
		"completion_url": gateway, "completion_token_file": completionToken, "management_token_file": managementToken, "gateway_url": gateway,
		"generation_file": filepath.Join(root, "generation.json"), "generation_mode": "unconfigured", "model": "",
		"client_state_file": filepath.Join(root, "app-state.json"),
		"projects": []any{},
		"common_datasets": []any{map[string]any{
			"id":         domain.DefaultCommonID,
			"name":       domain.DefaultCommonName,
			"dataset_id": domain.DefaultCommonDatasetID,
		}},
		"project_control": map[string]any{
			"url": gateway, "registry_file": filepath.Join(root, "projects.json"), "management_token_file": managementToken,
			"agent_control_token_files": map[string]string{},
		},
	})
}

func readFirstRuntimeSecretFile(path string) ([]byte, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if info.Mode() != 0600 {
		return nil, errors.New("首次运行凭据文件需要权限 0600")
	}
	return privateRead(path)
}

func validatePrivateToken(path string) error {
	raw, err := readFirstRuntimeSecretFile(path)
	if err != nil {
		return err
	}
	if strings.TrimSpace(string(raw)) == "" {
		return errors.New("首次运行凭据为空")
	}
	return nil
}

func ensurePrivateToken(path string) error {
	if err := validatePrivateToken(path); !errors.Is(err, os.ErrNotExist) {
		return err
	}
	var secret [48]byte
	rand.Read(secret[:])
	return atomicPrivateFile(path, []byte(base64.RawURLEncoding.EncodeToString(secret[:])))
}

const graphAssetsSuffix = "web/official-graph/dist"

func validateManagedResourcePath(path string) error {
	if !filepath.IsAbs(path) {
		return errors.New("managed resource paths must be absolute")
	}
	for p := filepath.Clean(path); ; p = filepath.Dir(p) {
		info, err := os.Lstat(p)
		if err == nil && info.Mode()&os.ModeSymlink != 0 {
			return errors.New("managed resource paths must not contain symlinks")
		}
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		if p == filepath.Dir(p) {
			return nil
		}
	}
}

func lockDirectory(path string, flags int) (func(), error) {
	file, err := os.OpenFile(path, os.O_RDONLY|syscall.O_DIRECTORY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return nil, err
	}
	if err := daemon.Flock(file, flags); err != nil {
		file.Close()
		return nil, err
	}
	return func() { file.Close() }, nil
}

func lockBoundConfig(path string, expected firstRuntimeConfig, bindingErr error) (firstRuntimeConfig, func(), error) {
	unlock, err := lockDirectory(filepath.Dir(path), syscall.LOCK_EX)
	if err != nil {
		return firstRuntimeConfig{}, nil, err
	}
	current, err := loadFirstRuntimeConfig(path)
	if err == nil && !current.sameStore(expected) {
		err = bindingErr
	}
	if err != nil {
		unlock()
		return firstRuntimeConfig{}, nil, err
	}
	return current, unlock, nil
}

func updateRuntimeResources(configPath string, config firstRuntimeConfig, resources string) error {
	if config.ResourcesDir == resources && len(config.GraphAssets) == 0 {
		return nil
	}
	if config.ResourcesDir != "" {
		if _, managed := RuntimeHashFromDir(config.ResourcesDir); !managed || filepath.Dir(config.ResourcesDir) != filepath.Dir(resources) {
			return nil
		}
	}
	bindingErr := errors.New("运行资源绑定已变化")
	latest, unlock, err := lockBoundConfig(configPath, config, bindingErr)
	if err != nil {
		return err
	}
	defer unlock()
	if latest.ResourcesDir != config.ResourcesDir && latest.ResourcesDir != resources {
		return bindingErr
	}
	fields := map[string]any{"resources_dir": resources}
	if currentGraph, ok := jsonString(latest.GraphAssets); ok && filepath.Clean(currentGraph) == filepath.Join(latest.ResourcesDir, graphAssetsSuffix) {
		fields["graph_assets"] = ""
	}
	return updateRuntimeJSON(configPath, fields)
}
