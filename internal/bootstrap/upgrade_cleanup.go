package bootstrap

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/zwhu/memlane/internal/supervisor"
)

// ErrUpgradeCleanupPlanChanged indicates that the on-disk upgrade cleanup targets
// changed between --dry-run preview and --apply confirmation.
var ErrUpgradeCleanupPlanChanged = errors.New("upgrade cleanup plan changed since preview")

type UpgradeCleanupOptions struct {
	ComponentRoot     string
	StoreRoot         string
	KeepRuntimeHashes []string
}

type UpgradeCleanupPlan struct {
	LegacyPycCount     int      `json:"legacy_pyc_count"`
	LegacyPycacheDirs  int      `json:"legacy_pycache_dirs"`
	RetiredRuntimeDirs []string `json:"retired_runtime_dirs"`
	InstallItems       []string `json:"install_items"`
	CleanupItems       []string `json:"cleanup_items"`
	PreservedItems     []string `json:"preserved_items"`
	NeedsCleanup       bool     `json:"needs_cleanup"`
	PlanSHA            string   `json:"plan_sha"`

	retiredPaths []string
}

type UpgradeCleanupResult struct {
	Applied            bool     `json:"applied"`
	RemovedPycCount    int      `json:"removed_pyc_count"`
	RemovedPycacheDirs int      `json:"removed_pycache_dirs"`
	RemovedRuntimeDirs []string `json:"removed_runtime_dirs"`
	PlanSHA            string   `json:"plan_sha"`
}

func defaultUpgradeManifestItems(plan *UpgradeCleanupPlan) {
	plan.InstallItems = []string{
		"新版 /Applications/Memlane.app（Go 单二进制桌面端、后台守护与原生记忆引擎）",
		"受管内嵌运行资源 components/installation/runtime-<新hash>（Pi 扩展、提示词与官方图谱资源）",
		"方案 C 宿主接入（Go Memlane hook 与极薄 pi 扩展，需按 next_actions 预览确认）",
	}
	cleanup := []string{}
	if len(plan.RetiredRuntimeDirs) > 0 {
		cleanup = append(cleanup, fmt.Sprintf("已停用且未被活跃守护引用的旧运行代目录（%d 个：%s）", len(plan.RetiredRuntimeDirs), strings.Join(plan.RetiredRuntimeDirs, "、")))
	} else {
		cleanup = append(cleanup, "已停用旧版 components/installation/runtime-* 目录（当前无残留）")
	}
	plan.CleanupItems = cleanup
	plan.PreservedItems = []string{
		"原生记忆库（library-native/ 下的 memlane.sqlite3 与 memory.sqlite3）",
		"已归档的旧版记忆库及历史备份",
		"模型配置与凭据",
		"各宿主工具原有第三方插件、Hooks 与 MCP 配置",
	}
}

// PlanUpgradeCleanup inspects managed component directories read-only and computes
// a fail-closed allowlisted cleanup plan for retired runtime directories.
func PlanUpgradeCleanup(opts UpgradeCleanupOptions) (UpgradeCleanupPlan, error) {
	plan := UpgradeCleanupPlan{
		RetiredRuntimeDirs: []string{},
	}
	keep := map[string]bool{}
	for _, h := range opts.KeepRuntimeHashes {
		if trimmed := strings.TrimSpace(h); trimmed != "" {
			keep[trimmed] = true
		}
	}

	if opts.ComponentRoot != "" {
		names, paths, err := scanRetiredRuntimes(opts.ComponentRoot, keep)
		if err != nil {
			return plan, err
		}
		plan.RetiredRuntimeDirs = names
		plan.retiredPaths = paths
	}

	plan.NeedsCleanup = len(plan.RetiredRuntimeDirs) > 0
	defaultUpgradeManifestItems(&plan)
	plan.PlanSHA = computeUpgradePlanSHA(plan)
	return plan, nil
}

// ApplyUpgradeCleanup executes a previously reviewed allowlisted upgrade cleanup plan.
func ApplyUpgradeCleanup(ctx context.Context, opts UpgradeCleanupOptions, reviewedSHA string) (UpgradeCleanupResult, error) {
	result := UpgradeCleanupResult{
		RemovedRuntimeDirs: []string{},
	}
	if err := ctx.Err(); err != nil {
		return result, err
	}
	if opts.StoreRoot != "" {
		if _, err := os.Stat(opts.StoreRoot); err == nil {
			lock, err := supervisor.AcquireUpgradeLock(opts.StoreRoot)
			if err != nil {
				return result, err
			}
			defer func() { _ = lock.Release() }()
		}
	}

	plan, err := PlanUpgradeCleanup(opts)
	if err != nil {
		return result, err
	}
	result.PlanSHA = plan.PlanSHA
	if reviewedSHA != "" && plan.PlanSHA != reviewedSHA {
		return result, ErrUpgradeCleanupPlanChanged
	}
	if !plan.NeedsCleanup {
		result.Applied = true
		return result, nil
	}

	installRoot := filepath.Join(opts.ComponentRoot, "installation")
	for i, dirPath := range plan.retiredPaths {
		if err := ctx.Err(); err != nil {
			return result, err
		}
		if !isStrictChild(installRoot, dirPath) {
			return result, errors.New("retired runtime path escapes managed installation root")
		}
		info, err := os.Lstat(dirPath)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return result, err
		}
		if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
			return result, errors.New("refusing to remove non-directory or symlink runtime entry")
		}
		if _, ok := RuntimeHashFromDir(dirPath); !ok {
			return result, errors.New("refusing to remove non-managed installation directory")
		}
		if err := os.RemoveAll(dirPath); err != nil {
			return result, err
		}
		result.RemovedRuntimeDirs = append(result.RemovedRuntimeDirs, plan.RetiredRuntimeDirs[i])
	}
	result.Applied = true
	return result, nil
}

func scanRetiredRuntimes(componentRoot string, keep map[string]bool) ([]string, []string, error) {
	installRoot := filepath.Join(componentRoot, "installation")
	info, err := os.Lstat(installRoot)
	if errors.Is(err, os.ErrNotExist) {
		return []string{}, nil, nil
	}
	if err != nil {
		return nil, nil, err
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return nil, nil, errors.New("managed installation directory must not be a symlink")
	}
	entries, err := os.ReadDir(installRoot)
	if err != nil {
		return nil, nil, err
	}
	names := []string{}
	var paths []string
	for _, entry := range entries {
		candidate := filepath.Join(installRoot, entry.Name())
		hash, ok := RuntimeHashFromDir(candidate)
		if !ok || keep[hash] {
			continue
		}
		st, err := os.Lstat(candidate)
		if err != nil || st.Mode()&os.ModeSymlink != 0 || !st.IsDir() {
			continue
		}
		names = append(names, entry.Name())
	}
	slices.Sort(names)
	for _, name := range names {
		paths = append(paths, filepath.Join(installRoot, name))
	}
	return names, paths, nil
}

func isStrictChild(root, target string) bool {
	rel, err := filepath.Rel(filepath.Clean(root), filepath.Clean(target))
	if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return false
	}
	return true
}

func computeUpgradePlanSHA(plan UpgradeCleanupPlan) string {
	encoded, _ := json.Marshal(plan.RetiredRuntimeDirs)
	sum := sha256.Sum256(encoded)
	return hex.EncodeToString(sum[:])
}
