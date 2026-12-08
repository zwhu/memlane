package hooks

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/zwhu/memlane/core/hooks/assets/skills"
	"github.com/zwhu/memlane/kit/agents"
)

const (
	MemlaneRecallSkillVersion = 4
	MemlaneRecallSkillName    = "memlane-recall"
)

// memlaneRecallSkillLegacyDigests lists SHA-256 hex digests of prior unmodified
// official memlane-recall SKILL.md releases so InstallHostSkill upgrades them
// in place and UninstallHostSkill removes them cleanly while still protecting
// user-modified copies.
var memlaneRecallSkillLegacyDigests = []string{
	"e2d27390ff892ffac94474b57693e0940449ae8f775b5c09db7f7254bd7b85bf", // v3 (v0.1.0-beta.3)
}

func isOfficialMemlaneRecallSkill(content []byte) bool {
	return bytes.Equal(content, skills.MemlaneRecallSkillMD) ||
		slices.Contains(memlaneRecallSkillLegacyDigests, agents.SHA256Hex(content))
}

type SkillInstallOptions struct {
	HomeDir string
	DryRun  bool
}

type SkillInstallResult struct {
	Path    string
	Action  string // "created" | "updated" | "unchanged" | "skipped_user_modified" | "removed" | "not_installed"
	SHA256  string
	Version int
}

func MemlaneRecallSkillPath(homeDir string) (string, error) {
	homeDir, err := homeOrDefault(strings.TrimSpace(homeDir))
	if err != nil {
		return "", err
	}
	return filepath.Join(homeDir, ".agents", "skills", MemlaneRecallSkillName, "SKILL.md"), nil
}

func homeOrDefault(home string) (string, error) {
	if home != "" {
		return home, nil
	}
	return os.UserHomeDir()
}

// InstallHostSkill installs the managed memlane-recall SKILL.md
// independently of InstallHostConfig (preserving DG007 preview counts).
func InstallHostSkill(opts SkillInstallOptions) (SkillInstallResult, error) {
	target, err := MemlaneRecallSkillPath(opts.HomeDir)
	if err != nil {
		return SkillInstallResult{}, err
	}
	desired := skills.MemlaneRecallSkillMD
	result := SkillInstallResult{Path: target, Action: "created", SHA256: agents.SHA256Hex(desired), Version: MemlaneRecallSkillVersion}
	existing, err := agents.SafeReadFile(target, 1<<20)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return SkillInstallResult{}, err
	}
	if err == nil {
		if bytes.Equal(existing, desired) {
			result.Action = "unchanged"
			return result, nil
		}
		if !slices.Contains(memlaneRecallSkillLegacyDigests, agents.SHA256Hex(existing)) {
			result.Action = "skipped_user_modified"
			result.Version = 0
			return result, nil
		}
		result.Action = "updated"
	}
	if !opts.DryRun {
		if err := agents.ApplyEditPreview(agents.NewEditPreview(target, existing, desired, ""), 0o644); err != nil {
			return SkillInstallResult{}, err
		}
	}
	return result, nil
}

// UninstallHostSkill removes an unmodified official Memlane skill.
func UninstallHostSkill(opts SkillInstallOptions) (SkillInstallResult, error) {
	target, err := MemlaneRecallSkillPath(opts.HomeDir)
	if err != nil {
		return SkillInstallResult{}, err
	}
	result := SkillInstallResult{Path: target, Action: "not_installed"}
	info, err := os.Lstat(target)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return result, nil
		}
		return SkillInstallResult{}, err
	}
	result.Action = "skipped_user_modified"
	if !info.Mode().IsRegular() {
		return result, nil
	}
	existing, err := agents.SafeReadFile(target, 1<<20)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			result.Action = "not_installed"
			return result, nil
		}
		return SkillInstallResult{}, err
	}
	if !isOfficialMemlaneRecallSkill(existing) {
		return result, nil
	}
	if !opts.DryRun {
		if err := agents.RemoveReviewedFile(target, existing); err != nil && !errors.Is(err, os.ErrNotExist) {
			return SkillInstallResult{}, err
		}
	}
	result.Action = "removed"
	return result, nil
}
