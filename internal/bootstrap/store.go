package bootstrap

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"

	"github.com/zwhu/memlane/kit/aiinstaller"
)

type StoreIdentity struct {
	Schema       int    `json:"schema"`
	StoreID      string `json:"store_id"`
	SourceCommit string `json:"source_commit"`
	ModelDigest  string `json:"model_digest"`
}
type StoreReceipt struct {
	Schema             int    `json:"schema"`
	StoreID            string `json:"store_id"`
	OwnerID            string `json:"owner_id"`
	KeyID              string `json:"key_id"`
	SourceCommit       string `json:"source_commit"`
	StorageInitialized bool   `json:"storage_initialized"`
}
type StoreResult struct {
	Receipt                                              StoreReceipt
	Root, TokenFile, Python, Source, Archive, ModelCache string
	Resources                                            string
}

// InitializeStore is an explicit first-use operation, not a normal startup
// fallback. It refuses any environment already bound to a daily content store.
// SDK initialization is resumed under one lock; no running service is replaced.
func (e *environment) InitializeStore(ctx context.Context, root string, assets fs.FS) (StoreResult, error) {
	var result StoreResult
	if e.Options.ProtectedStore != "" {
		return result, errors.New("已有日常库必须沿用现有配置，不能创建另一套库")
	}
	if !filepath.IsAbs(root) {
		return result, errors.New("首次存储位置必须为绝对路径")
	}
	if err := validateComponentLocation(EnvironmentOptions{Root: e.Options.Root, ProtectedStore: root}); err != nil {
		return result, err
	}
	installer := e.Installer()
	err := installer.withLock(func() error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if !e.plan.Complete() {
			return errors.New("环境组件尚未准备完成，未创建内容库")
		}
		python, sourcePath, archive := e.Options.Python, e.Options.Source, e.Options.Archive
		if err := VerifySource(archive, sourcePath, e.source.SHA256, e.source.Packages); err != nil {
			return err
		}
		modelCache := e.Options.ModelCache
		if err := VerifyModelFiles(ctx, modelCache, e.model); err != nil {
			return err
		}
		resources, err := prepareRuntimeResources(ctx, installer.Root, assets)
		if err != nil {
			return err
		}
		identity := StoreIdentity{Schema: 1, SourceCommit: e.source.Commit, ModelDigest: e.model.Digest()}
		if _, err := PrepareDefaultStoreParent(root); err != nil {
			return err
		}
		marker := filepath.Join(root, ".memlane-first-store.json")
		b, err := privateRead(marker)
		if err == nil {
			var existing StoreIdentity
			if err := json.Unmarshal(b, &existing); err != nil {
				return err
			}
			if existing.Schema != 1 || existing.SourceCommit != identity.SourceCommit || existing.ModelDigest != identity.ModelDigest || len(existing.StoreID) != 32 {
				return errors.New("首次存储归属或固定组件已变化，保留原目录")
			}
			identity = existing
		} else if !errors.Is(err, os.ErrNotExist) {
			return err
		} else {
			var id [16]byte
			if _, err := rand.Read(id[:]); err != nil {
				return err
			}
			identity.StoreID = hex.EncodeToString(id[:])
		}
		b, err = json.Marshal(identity)
		if err != nil {
			return err
		}
		if err := aiinstaller.ClaimComponentRoot(root, ".memlane-first-store.json", b); err != nil {
			return err
		}
		spec := firstStoreInput{StoreIdentity: identity, Root: root, Source: sourcePath, Archive: archive, ModelCache: modelCache}
		b, err = json.MarshalIndent(spec, "", "  ")
		if err != nil {
			return err
		}
		input := filepath.Join(root, "first-install-input.json")
		if err := atomicPrivateFile(input, b); err != nil {
			return err
		}
		if err := runFirstStore(ctx, root, python, resources, "--config", input); err != nil {
			return err
		}
		b, err = privateRead(filepath.Join(root, "store-identity.json"))
		if err != nil {
			return err
		}
		var receipt StoreReceipt
		if err := json.Unmarshal(b, &receipt); err != nil {
			return err
		}
		if receipt.Schema != 1 || !receipt.StorageInitialized || receipt.StoreID != identity.StoreID || receipt.SourceCommit != identity.SourceCommit || receipt.OwnerID == "" || receipt.KeyID == "" {
			return errors.New("官方存储初始化回执不完整")
		}
		if _, err := privateRead(filepath.Join(root, "owner.token")); err != nil {
			return err
		}
		result = StoreResult{Receipt: receipt, Root: root, TokenFile: filepath.Join(root, "owner.token"), Python: python, Source: sourcePath, Archive: archive, ModelCache: modelCache, Resources: resources}
		return nil
	})
	return result, err
}

func runFirstStore(ctx context.Context, root, python, resources string, args ...string) error {
	command := []string{"-s", "-B", "-m", "engines.cognee.first_install_store"}
	return runManagedInDir(ctx, root, resources, python, []string{"PYTHONPATH=" + resources, "PYTHONNOUSERSITE=1"}, append(command, args...)...)
}

// CheckFirstStoreResources exercises the packaged initializer in a disposable
// directory using only the application's verified runtime resources.
func CheckFirstStoreResources(ctx context.Context, python string, assets fs.FS) error {
	if !filepath.IsAbs(python) {
		return errors.New("first-store resource check needs an absolute Python executable path")
	}
	temp, err := filepath.EvalSymlinks(os.TempDir())
	if err != nil {
		return err
	}
	root, err := os.MkdirTemp(temp, "memlane-first-store-check-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(root)
	resources, err := PrepareRuntimeResources(ctx, filepath.Join(root, "installation"), assets)
	if err != nil {
		return err
	}
	return runFirstStore(ctx, root, python, resources, "--check-resources")
}
