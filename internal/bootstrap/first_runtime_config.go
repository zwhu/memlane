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

	"github.com/zwhu/memlane/internal/supervisor"
)

type firstRuntimeConfig struct {
	First          *FirstInstallation `json:"first_install"`
	Root           string             `json:"official_data"`
	Commit         string             `json:"service_commit"`
	StoreRoot      string             `json:"store_root"`
	ResourcesDir   string             `json:"resources_dir"`
	Engine         string             `json:"engine"`
	GatewayURL     string             `json:"gateway_url"`
	GraphAssets    json.RawMessage    `json:"graph_assets"`
	CompletionURL  string             `json:"completion_url"`
	TokenFile      string             `json:"token_file"`
	GenerationFile string             `json:"generation_file"`
	GenerationMode string             `json:"generation_mode"`
	Model          string             `json:"model"`
	Control        struct {
		URL          string `json:"url"`
		RegistryFile string `json:"registry_file"`
		TokenFile    string `json:"management_token_file"`
	} `json:"project_control"`

	receipt StoreReceipt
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
	config.Root = cmp.Or(config.StoreRoot, config.Root)
	config.Control.URL = cmp.Or(config.Control.URL, config.GatewayURL)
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
		err = checkNativeStoreLocation(config.Root)
	}
	return config, err
}

type concurrentRuntimeBinding struct {
	root    string
	receipt StoreReceipt
}

func (concurrentRuntimeBinding) Error() string { return "first runtime was bound concurrently" }

func (binding concurrentRuntimeBinding) verify(config firstRuntimeConfig) error {
	if config.Root != binding.root || config.receipt != binding.receipt {
		return errors.New("已有内容库绑定不同，不能切换或新建另一套库")
	}
	return nil
}

func (e *environment) concurrentBinding(config firstRuntimeConfig) error {
	if config.Root != e.prospectiveStore {
		return errors.New("已有内容库绑定不同，不能切换或新建另一套库")
	}
	return concurrentRuntimeBinding{root: config.Root, receipt: config.receipt}
}

func (e *environment) prepareFirstRuntime(ctx context.Context, configPath string, assets fs.FS, upgrade bool) (FirstRuntime, error) {
	var prepared FirstRuntime
	config, existing, err := localRuntimeConfig(configPath)
	if err != nil {
		return prepared, err
	}
	root := config.Root
	switch {
	case existing && e.prospectiveStore != "":
		return prepared, e.concurrentBinding(config)
	case existing && e.Options.ProtectedStore != root:
		return prepared, errors.New("已有内容库绑定不同，不能切换或新建另一套库")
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
	var resources string
	if existing {
		if err := checkNativeStoreLocation(root); err != nil {
			return prepared, err
		}
		resources, err = PrepareRuntimeResources(ctx, e.installer().Root, assets)
		if err != nil {
			return prepared, err
		}
		if !upgrade {
			if err := updateRuntimeResources(configPath, config, resources); err != nil {
				return prepared, err
			}
		}
	} else {
		store, err := e.initializeRuntimeBinding(ctx, configPath, root, assets)
		if err != nil {
			return prepared, err
		}
		resources = store.Resources
	}
	binding.Resources = resources
	return binding, nil
}

// Serialize cold initialization and publication across callers that may use
// different component directories. The parent inode survives the config rename.
func (e *environment) initializeRuntimeBinding(ctx context.Context, configPath, root string, assets fs.FS) (StoreResult, error) {
	parentPath := filepath.Dir(configPath)
	if err := validateManagedResourcePath(parentPath); err != nil {
		return StoreResult{}, err
	}
	if err := os.MkdirAll(parentPath, 0700); err != nil {
		return StoreResult{}, err
	}
	unlock, err := lockRuntimeConfigDir(configPath, syscall.LOCK_EX|syscall.LOCK_NB)
	if errors.Is(err, syscall.EWOULDBLOCK) {
		err = ErrPreparationBusy
	}
	if err != nil {
		return StoreResult{}, err
	}
	defer unlock()
	if config, existing, err := localRuntimeConfig(configPath); err != nil {
		return StoreResult{}, err
	} else if existing {
		return StoreResult{}, e.concurrentBinding(config)
	}
	store, err := e.InitializeStore(ctx, root, assets)
	if err != nil {
		return StoreResult{}, err
	}
	return store, writeFirstRuntimeConfig(configPath, store)
}

func writeFirstRuntimeConfig(configPath string, store StoreResult) error {
	root := store.Root
	owner, err := supervisor.AcquireOwner(root)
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
		"client_state_file": filepath.Join(root, "app-state.json"), "graph_assets": filepath.Join(store.Resources, graphAssetsSuffix),
		"projects": []any{}, "common_datasets": []any{},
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
	if _, err := rand.Read(secret[:]); err != nil {
		return err
	}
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

func lockRuntimeConfigDir(configPath string, flags int) (func(), error) {
	return lockDirectory(filepath.Dir(configPath), flags)
}

func lockDirectory(path string, flags int) (func(), error) {
	file, err := os.OpenFile(path, os.O_RDONLY|syscall.O_DIRECTORY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(file.Fd()), flags); err != nil {
		file.Close()
		return nil, err
	}
	return func() { file.Close() }, nil
}

func updateRuntimeResources(configPath string, config firstRuntimeConfig, resources string) error {
	if config.ResourcesDir == resources {
		return nil
	}
	if config.ResourcesDir != "" {
		if _, managed := RuntimeHashFromDir(config.ResourcesDir); !managed || filepath.Dir(config.ResourcesDir) != filepath.Dir(resources) {
			return nil
		}
	}
	unlock, err := lockRuntimeConfigDir(configPath, syscall.LOCK_EX)
	if err != nil {
		return err
	}
	defer unlock()
	latest, err := loadFirstRuntimeConfig(configPath)
	if err != nil {
		return err
	}
	if latest.Root != config.Root || latest.First.StoreID != config.First.StoreID {
		return errors.New("运行资源绑定已变化")
	}
	if latest.ResourcesDir == resources {
		return nil
	}
	if latest.ResourcesDir != config.ResourcesDir {
		return errors.New("运行资源绑定已变化")
	}
	fields := map[string]any{"resources_dir": resources}
	if currentGraph, ok := jsonString(latest.GraphAssets); !ok || currentGraph == "" || strings.HasPrefix(currentGraph, filepath.Dir(resources)+string(filepath.Separator)) {
		fields["graph_assets"] = filepath.Join(resources, graphAssetsSuffix)
	}
	return updateRuntimeJSON(configPath, fields)
}
