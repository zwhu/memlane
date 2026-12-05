package bootstrap

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io/fs"
	"path/filepath"

	"github.com/zwhu/memlane/core/domain"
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
	Receipt         StoreReceipt
	Root, TokenFile string
	Resources       string
}

// InitializeStore is an explicit first-use operation, not a normal startup
// fallback. It refuses any environment already bound to a daily content store.
// The store identity and credentials can be reused after an interrupted setup.
func (e *environment) InitializeStore(ctx context.Context, root, configPath string, assets fs.FS) (StoreResult, error) {
	if !filepath.IsAbs(root) {
		return StoreResult{}, errors.New("首次存储位置必须为绝对路径")
	}
	var result StoreResult
	if e.Options.ProtectedStore != "" {
		return result, errors.New("已有日常库必须沿用现有配置，不能创建另一套库")
	}
	if err := validateComponentLocation(e.Options.Root, root); err != nil {
		return result, err
	}
	if err := domain.ValidateStorePath(ctx, root, configPath); err != nil {
		return result, err
	}
	installer := e.installer()
	err := installer.WithLock(func() error {
		if err := domain.ValidateStorePath(ctx, root, configPath); err != nil {
			return err
		}
		if !e.plan.Complete() {
			return errors.New("环境组件尚未准备完成，未创建内容库")
		}
		resources, err := prepareRuntimeResources(ctx, installer.Root, assets, true)
		if err != nil {
			return err
		}
		identity := StoreIdentity{Schema: 1, SourceCommit: "native", ModelDigest: "native"}
		if _, err := PrepareDefaultStoreParent(root); err != nil {
			return err
		}
		marker := filepath.Join(root, ".memlane-first-store.json")
		existing, found, err := readOptionalJSON[StoreIdentity](marker)
		if err != nil {
			return err
		}
		if found {
			id, decodeErr := hex.DecodeString(existing.StoreID)
			if decodeErr != nil || len(id) != 16 || existing.Schema != identity.Schema || existing.SourceCommit != identity.SourceCommit || existing.ModelDigest != identity.ModelDigest {
				return errors.New("首次存储归属或固定组件已变化，保留原目录")
			}
			identity = existing
		} else {
			var id [16]byte
			rand.Read(id[:])
			identity.StoreID = hex.EncodeToString(id[:])
		}
		b, _ := json.Marshal(identity)
		if err := claimComponentRoot(root, ".memlane-first-store.json", b); err != nil {
			return err
		}
		tokenFile := filepath.Join(root, "owner.token")
		if err := ensurePrivateToken(tokenFile); err != nil {
			return err
		}
		receipt := StoreReceipt{Schema: 1, StoreID: identity.StoreID, OwnerID: "native-local", KeyID: "native-local", SourceCommit: "native", StorageInitialized: true}
		receiptPath := filepath.Join(root, "store-identity.json")
		current, found, err := readOptionalJSON[StoreReceipt](receiptPath)
		switch {
		case err != nil:
			return err
		case found && current != receipt:
			return errors.New("原生存储初始化回执与内容库身份不同")
		case !found:
			if err := writeFirstRuntimeJSON(receiptPath, receipt); err != nil {
				return err
			}
		}
		result = StoreResult{Receipt: receipt, Root: root, TokenFile: tokenFile, Resources: resources}
		return nil
	})
	return result, err
}
