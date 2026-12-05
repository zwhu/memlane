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
	"runtime"
	"strings"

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
	Receipt         StoreReceipt
	Root, TokenFile string
	Resources       string
}

// InitializeStore is an explicit first-use operation, not a normal startup
// fallback. It refuses any environment already bound to a daily content store.
// The store identity and credentials can be reused after an interrupted setup.
func (e *environment) InitializeStore(ctx context.Context, root string, assets fs.FS) (StoreResult, error) {
	var result StoreResult
	if e.Options.ProtectedStore != "" {
		return result, errors.New("已有日常库必须沿用现有配置，不能创建另一套库")
	}
	if !filepath.IsAbs(root) {
		return result, errors.New("首次存储位置必须为绝对路径")
	}
	if err := validateComponentLocation(e.Options.Root, root); err != nil {
		return result, err
	}
	if err := checkNativeStoreLocation(root); err != nil {
		return result, err
	}
	installer := e.installer()
	err := installer.WithLock(func() error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := checkNativeStoreLocation(root); err != nil {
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
			if decodeErr != nil || len(id) != 16 || existing.Schema != 1 || existing.SourceCommit != identity.SourceCommit || existing.ModelDigest != identity.ModelDigest {
				return errors.New("首次存储归属或固定组件已变化，保留原目录")
			}
			identity = existing
		} else {
			var id [16]byte
			if _, err := rand.Read(id[:]); err != nil {
				return err
			}
			identity.StoreID = hex.EncodeToString(id[:])
		}
		b, err := json.Marshal(identity)
		if err != nil {
			return err
		}
		if err := aiinstaller.ClaimComponentRoot(root, ".memlane-first-store.json", b); err != nil {
			return err
		}
		tokenFile := filepath.Join(root, "owner.token")
		if err := ensurePrivateToken(tokenFile); err != nil {
			return err
		}
		receipt := StoreReceipt{Schema: 1, StoreID: identity.StoreID, OwnerID: "native-local", KeyID: "native-local", SourceCommit: "native", StorageInitialized: true}
		receiptPath := filepath.Join(root, "store-identity.json")
		raw, err := aiinstaller.PrivateRead(receiptPath)
		if errors.Is(err, os.ErrNotExist) {
			err = writeFirstRuntimeJSON(receiptPath, receipt)
		} else if err == nil {
			var existing StoreReceipt
			if json.Unmarshal(raw, &existing) != nil || existing != receipt {
				return errors.New("原生存储初始化回执与内容库身份不同")
			}
		}
		if err != nil {
			return err
		}
		result = StoreResult{Receipt: receipt, Root: root, TokenFile: tokenFile, Resources: resources}
		return nil
	})
	return result, err
}

// CheckNativeStoreLocation rejects historical libraries without writing to disk.
func CheckNativeStoreLocation(root string) error {
	return checkNativeStoreLocation(root)
}

func checkNativeStoreLocation(root string) error {
	resolved, err := prospectivePath(root)
	if err != nil {
		return err
	}
	const official = "/.local/daily/official-store"
	protected := []string{".local/daily/official-store"}
	if home, err := os.UserHomeDir(); err == nil {
		protected = append(protected, filepath.Join(home, ".memlane", "library"))
	}
	for _, path := range []string{root, resolved} {
		if strings.Contains(strings.ToLower(filepath.ToSlash(filepath.Clean(path)))+"/", official+"/") {
			return errors.New("原生日常库必须与旧版内容库分开")
		}
	}
	for _, path := range protected {
		absolute, err := filepath.Abs(path)
		if err != nil {
			return err
		}
		canonical, err := prospectivePath(absolute)
		if nativePathsOverlap(root, absolute) || root != resolved && nativePathsOverlap(resolved, absolute) ||
			err == nil && canonical != absolute && (nativePathsOverlap(root, canonical) || nativePathsOverlap(resolved, canonical)) {
			return errors.New("原生日常库必须与旧版内容库分开")
		}
	}
	for _, marker := range []string{"cognee_db", "cache.db", filepath.Join("system", "databases", "cognee_db"), filepath.Join("system", "databases", "cache.db"), "cognee.lancedb", "cognee_graph_kuzu"} {
		if _, err := os.Lstat(filepath.Join(resolved, marker)); err == nil {
			return errors.New("检测到旧版内容库，请使用独立的原生库目录")
		} else if !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	return nil
}

func nativePathsOverlap(a, b string) bool {
	within := func(parent, child string) bool {
		compareParent, compareChild := parent, child
		// Conservatively reserve case variants on macOS, including missing tails.
		if runtime.GOOS == "darwin" {
			compareParent, compareChild = strings.ToLower(parent), strings.ToLower(child)
		}
		rel, err := filepath.Rel(compareParent, compareChild)
		if err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			return true
		}
		// EvalSymlinks can preserve differing spellings on case-insensitive volumes.
		parentInfo, err := os.Stat(parent)
		if err != nil {
			return false
		}
		for current := child; ; current = filepath.Dir(current) {
			if info, err := os.Stat(current); err == nil && os.SameFile(parentInfo, info) {
				return true
			}
			if filepath.Dir(current) == current {
				return false
			}
		}
	}
	return within(a, b) || within(b, a)
}
