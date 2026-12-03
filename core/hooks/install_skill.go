package hooks

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/zwhu/memlane/engine/skills"
)

const (
	MemlaneRecallSkillName   = "memlane-recall"
	memlaneRecallSkillMarker = "managed-by: memlane"
)

type SkillInstallOptions struct {
	HomeDir string
	DryRun  bool
}

type SkillInstallResult struct {
	Path   string
	Action string // "created" | "updated" | "unchanged" | "skipped_user_modified" | "removed" | "not_installed"
	SHA256 string
}

func MemlaneRecallSkillPath(homeDir string) (string, error) {
	homeDir = strings.TrimSpace(homeDir)
	if homeDir == "" {
		var err error
		homeDir, err = os.UserHomeDir()
		if err != nil {
			return "", err
		}
	}
	return filepath.Join(homeDir, ".agents", "skills", MemlaneRecallSkillName, "SKILL.md"), nil
}

// InstallHostSkill installs or updates the managed memlane-recall SKILL.md
// independently of InstallHostConfig (preserving DG007 preview counts).
// If an existing SKILL.md does not carry the `managed-by: memlane` marker,
// it is treated as user-owned and never overwritten.
func InstallHostSkill(opts SkillInstallOptions) (SkillInstallResult, error) {
	target, err := MemlaneRecallSkillPath(opts.HomeDir)
	if err != nil {
		return SkillInstallResult{}, err
	}
	desired := skills.MemlaneRecallSkillMD
	sum := sha256.Sum256(desired)
	digest := hex.EncodeToString(sum[:])

	existing, err := os.ReadFile(target)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return SkillInstallResult{}, err
	}
	if err == nil {
		if bytes.Equal(existing, desired) {
			return SkillInstallResult{Path: target, Action: "unchanged", SHA256: digest}, nil
		}
		if !isManagedSkillContent(existing) {
			return SkillInstallResult{Path: target, Action: "skipped_user_modified", SHA256: digest}, nil
		}
		if opts.DryRun {
			return SkillInstallResult{Path: target, Action: "updated", SHA256: digest}, nil
		}
		if err := writeSkillAtomic(target, desired); err != nil {
			return SkillInstallResult{}, err
		}
		return SkillInstallResult{Path: target, Action: "updated", SHA256: digest}, nil
	}

	if opts.DryRun {
		return SkillInstallResult{Path: target, Action: "created", SHA256: digest}, nil
	}
	if err := writeSkillAtomic(target, desired); err != nil {
		return SkillInstallResult{}, err
	}
	return SkillInstallResult{Path: target, Action: "created", SHA256: digest}, nil
}

// UninstallHostSkill removes the managed memlane-recall SKILL.md if and only if
// it carries the `managed-by: memlane` marker.
func UninstallHostSkill(opts SkillInstallOptions) (SkillInstallResult, error) {
	target, err := MemlaneRecallSkillPath(opts.HomeDir)
	if err != nil {
		return SkillInstallResult{}, err
	}
	info, err := os.Lstat(target)
	if errors.Is(err, os.ErrNotExist) {
		return SkillInstallResult{Path: target, Action: "not_installed"}, nil
	}
	if err != nil {
		return SkillInstallResult{}, err
	}
	if !info.Mode().IsRegular() {
		return SkillInstallResult{Path: target, Action: "skipped_user_modified"}, nil
	}
	existing, err := os.ReadFile(target)
	if errors.Is(err, os.ErrNotExist) {
		return SkillInstallResult{Path: target, Action: "not_installed"}, nil
	}
	if err != nil {
		return SkillInstallResult{}, err
	}
	if !isManagedSkillContent(existing) {
		return SkillInstallResult{Path: target, Action: "skipped_user_modified"}, nil
	}
	if opts.DryRun {
		return SkillInstallResult{Path: target, Action: "removed"}, nil
	}
	current, err := os.Lstat(target)
	if errors.Is(err, os.ErrNotExist) {
		return SkillInstallResult{Path: target, Action: "not_installed"}, nil
	}
	if err != nil {
		return SkillInstallResult{}, err
	}
	if !os.SameFile(info, current) || !current.ModTime().Equal(info.ModTime()) || current.Size() != info.Size() {
		return SkillInstallResult{Path: target, Action: "skipped_user_modified"}, nil
	}
	if err := os.Remove(target); err != nil && !errors.Is(err, os.ErrNotExist) {
		return SkillInstallResult{}, err
	}
	return SkillInstallResult{Path: target, Action: "removed"}, nil
}

func isManagedSkillContent(content []byte) bool {
	lines := strings.SplitSeq(string(content), "\n")
	for line := range lines {
		if strings.TrimSpace(line) == memlaneRecallSkillMarker {
			return true
		}
	}
	return false
}

func writeSkillAtomic(target string, data []byte) error {
	dir := filepath.Dir(target)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".skill-*.tmp")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
		return fmt.Errorf("write temp skill: %w", err)
	}
	if err := tmp.Chmod(0o644); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
		return err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpName)
		return err
	}
	return os.Rename(tmpName, target)
}
