package bootstrap

import (
	"bytes"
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
	"github.com/zwhu/memlane/kit/aiinstaller"
)

type firstRuntimeConfig struct {
	First          *FirstInstallation `json:"first_install"`
	Root           string             `json:"official_data"`
	Commit         string             `json:"service_commit"`
	StoreRoot      string             `json:"store_root"`
	ResourcesDir   string             `json:"resources_dir"`
	Engine         string             `json:"engine"`
	GatewayURL     string             `json:"gateway_url"`
	EngineWorkDir  string             `json:"engine_work_dir"`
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
	config.ResourcesDir = cmp.Or(config.ResourcesDir, config.EngineWorkDir)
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
	if config.Root != e.prospectiveStore ||
		config.GenerationFile != filepath.Join(config.Root, "generation.json") {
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
	if upgrade && !existing {
		return prepared, os.ErrNotExist
	}
	var root string
	if existing {
		if !upgrade && e.prospectiveStore != "" {
			return prepared, e.concurrentBinding(config)
		}
		root = config.Root
		if e.Options.ProtectedStore != root {
			return prepared, errors.New("已有内容库绑定不同，不能切换或新建另一套库")
		}
	} else if e.Options.ProtectedStore != "" {
		return prepared, errors.New("已有内容库缺少原运行配置，请恢复配置后继续")
	} else {
		root = e.prospectiveStore
		if root == "" {
			root, err = ProspectiveStoreRoot(configPath)
			if err != nil {
				return prepared, err
			}
		}
		if err := validateComponentLocation(e.Options.Root, root); err != nil {
			return prepared, err
		}
	}
	prepared.Plan = e.plan
	if err := ctx.Err(); err != nil {
		return prepared, err
	}
	if !e.plan.Complete() {
		return prepared, errors.New("环境组件尚未全部准备完成")
	}
	executable, err := os.Executable()
	if err != nil {
		return prepared, err
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return prepared, err
	}
	var resources string
	if existing {
		if err := checkNativeStoreLocation(root); err != nil {
			return prepared, err
		}
		if config.GenerationFile != filepath.Join(root, "generation.json") {
			return prepared, errors.New("首次运行的提炼配置位置不同")
		}
		resources, err = PrepareRuntimeResources(ctx, e.installer().Root, assets)
		if err != nil {
			return prepared, err
		}
		if !upgrade {
			if _, err := RefreshManagedGraphAssets(configPath, e.installer().Root, resources); err != nil {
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
	return FirstRuntime{ConfigPath: configPath, StoreRoot: root, Resources: resources, HostHome: home, Executable: executable, Plan: e.plan}, nil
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
	if _, err := os.Lstat(configPath); err == nil {
		config, err := loadFirstRuntimeConfig(configPath)
		if err != nil {
			return err
		}
		if config.Root != root || config.First.StoreID != store.Receipt.StoreID || config.GenerationFile != filepath.Join(root, "generation.json") {
			return errors.New("首次运行配置已绑定到不同的内容库")
		}
		return nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	receipt, err := readJSON[StoreReceipt](filepath.Join(root, "store-identity.json"))
	if err != nil {
		return err
	}
	if receipt != store.Receipt || !receipt.StorageInitialized {
		return errors.New("首次安装内容库身份已变化")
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
		"client_state_file": filepath.Join(root, "client-state.json"), "graph_assets": filepath.Join(store.Resources, graphAssetsSuffix),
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
	return aiinstaller.PrivateRead(path)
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
	return aiinstaller.AtomicPrivateFile(path, []byte(base64.RawURLEncoding.EncodeToString(secret[:])))
}

func writeFirstRuntimeJSON(path string, doc any) error {
	return writePrivateJSON(path, doc, func(doc any) ([]byte, error) { return json.MarshalIndent(doc, "", "  ") })
}

func writePrivateJSON(path string, doc any, marshal func(any) ([]byte, error)) error {
	raw, err := marshal(doc)
	if err != nil {
		return err
	}
	return aiinstaller.AtomicPrivateFile(path, raw)
}

const graphAssetsSuffix = "web/official-graph/dist"

func managedGraphAssetsHash(root, path string) (string, bool) {
	if !filepath.IsAbs(path) || filepath.Clean(path) != path {
		return "", false
	}
	runtimeDir := filepath.Dir(filepath.Dir(filepath.Dir(path)))
	if filepath.Dir(runtimeDir) != root || filepath.Join(runtimeDir, graphAssetsSuffix) != path {
		return "", false
	}
	// Old generations may have been removed. Reject symlinks in the existing prefix.
	for p := path; p != root; p = filepath.Dir(p) {
		info, err := os.Lstat(p)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil || !info.IsDir() {
			return "", false
		}
	}
	return RuntimeHashFromDir(runtimeDir)
}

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

// RefreshManagedGraphAssets updates managed graph assets and the native resource binding.
func RefreshManagedGraphAssets(configPath, installationRoot, newResourcesDir string) (bool, error) {
	for _, p := range []string{configPath, installationRoot, newResourcesDir} {
		if err := validateManagedResourcePath(p); err != nil {
			return false, err
		}
	}
	installationRoot = filepath.Clean(installationRoot)
	newResourcesDir = filepath.Clean(newResourcesDir)
	if _, ok := RuntimeHashFromDir(newResourcesDir); !ok || filepath.Dir(newResourcesDir) != installationRoot {
		return false, errors.New("runtime resources must be a managed generation under installation root")
	}
	// The parent directory inode stays stable across the atomic config rename.
	// Locking it serializes concurrent refreshes without creating a lock file.
	unlock, err := lockRuntimeConfigDir(configPath, syscall.LOCK_EX)
	if err != nil {
		return false, err
	}
	defer unlock()
	original, err := aiinstaller.PrivateRead(configPath)
	if err != nil {
		return false, err
	}
	var doc map[string]any
	decoder := json.NewDecoder(bytes.NewReader(original))
	decoder.UseNumber()
	if !json.Valid(original) {
		return false, errors.New("invalid runtime configuration JSON")
	}
	if err := decoder.Decode(&doc); err != nil {
		return false, err
	}
	if doc == nil {
		return false, errors.New("runtime configuration must be an object")
	}
	changed := false
	target := filepath.Join(newResourcesDir, graphAssetsSuffix)
	existing, graphIsString := doc["graph_assets"].(string)
	if _, present := doc["graph_assets"]; (!present || graphIsString) && existing != target {
		if _, managed := managedGraphAssetsHash(installationRoot, existing); existing == "" || managed {
			doc["graph_assets"] = target
			changed = true
		}
	}
	// The native daemon reads resources_dir to advertise its running generation.
	// Keep it in sync even when graph_assets points at a custom location.
	if current, ok := doc["resources_dir"].(string); ok && current != newResourcesDir {
		_, managed := RuntimeHashFromDir(current)
		if current == "" || (managed && filepath.Dir(current) == installationRoot) {
			doc["resources_dir"] = newResourcesDir
			changed = true
		}
	}
	if !changed {
		return false, nil
	}
	updated, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return false, err
	}
	current, err := aiinstaller.PrivateRead(configPath)
	if err != nil {
		return false, err
	}
	if !bytes.Equal(original, current) {
		return false, errors.New("runtime configuration changed during graph assets refresh")
	}
	if err := aiinstaller.AtomicPrivateFile(configPath, append(updated, '\n')); err != nil {
		return false, err
	}
	return true, nil
}

func lockRuntimeConfigDir(configPath string, flags int) (func(), error) {
	return lockRuntimePath(filepath.Dir(configPath), os.O_RDONLY|syscall.O_DIRECTORY, flags, false)
}

func lockRuntimePath(path string, openFlags, lockFlags int, privateFile bool) (func(), error) {
	file, err := os.OpenFile(path, openFlags|syscall.O_NOFOLLOW, 0600)
	if err != nil {
		return nil, err
	}
	if privateFile {
		info, statErr := file.Stat()
		err = statErr
		if err == nil && (!info.Mode().IsRegular() || info.Mode().Perm()&0077 != 0) {
			err = errors.New("首次启用锁必须是私有文件")
		}
	}
	if err == nil {
		err = syscall.Flock(int(file.Fd()), lockFlags)
	}
	if err != nil {
		file.Close()
		return nil, err
	}
	return func() { file.Close() }, nil
}
