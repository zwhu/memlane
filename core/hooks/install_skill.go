package hooks

import (
	"bytes"
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/zwhu/memlane/engine/skills"
	"github.com/zwhu/memlane/kit/agents"
)

const (
	MemlaneRecallSkillVersion = 3
	MemlaneRecallSkillName    = "memlane-recall"
	memlaneRecallSkillMarker  = "managed-by: memlane"
)

type SkillInstallOptions struct {
	HomeDir string
	DryRun  bool
}

type SkillInstallResult struct {
	Path            string
	Action          string // "created" | "updated" | "unchanged" | "skipped_user_modified" | "removed" | "not_installed"
	SHA256          string
	Version         int
	PreviousVersion int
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
// Only an unmodified official release is eligible for automatic upgrade.
func InstallHostSkill(opts SkillInstallOptions) (SkillInstallResult, error) {
	target, err := MemlaneRecallSkillPath(opts.HomeDir)
	if err != nil {
		return SkillInstallResult{}, err
	}
	desired := skills.MemlaneRecallSkillMD
	result := SkillInstallResult{Path: target, Action: "created", SHA256: fmt.Sprintf("%x", sha256.Sum256(desired)), Version: MemlaneRecallSkillVersion}
	existing, err := agents.SafeReadFile(target, 1<<20)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return SkillInstallResult{}, err
	}
	if err == nil {
		managed, version := parseSkillFrontmatter(existing)
		result.PreviousVersion = version
		switch {
		case bytes.Equal(existing, desired):
			result.Action = "unchanged"
			return result, nil
		case !managed || version >= MemlaneRecallSkillVersion || !isOfficialSkillContent(existing):
			result.Action, result.Version = "skipped_user_modified", 0
			return result, nil
		}
		result.Action = "updated"
	}
	if !opts.DryRun {
		preview := agents.EditPreview{Path: target, Before: existing, After: desired, Changed: true,
			BeforeSHA256: fmt.Sprintf("%x", sha256.Sum256(existing)), AfterSHA256: result.SHA256}
		if err := agents.ApplyEditPreview(preview, 0o644); err != nil {
			return SkillInstallResult{}, err
		}
	}
	return result, nil
}

func parseSkillFrontmatter(content []byte) (managed bool, version int) {
	first, rest, _ := strings.Cut(string(content), "\n")
	if strings.TrimSuffix(first, "\r") != "---" {
		return false, 0
	}
	for line := range strings.SplitSeq(rest, "\n") {
		line = strings.TrimRight(line, " \t\r")
		if line == "---" {
			return managed, version
		}
		if line == memlaneRecallSkillMarker {
			managed = true
		}
		if value, ok := strings.CutPrefix(line, "version:"); ok {
			n, err := strconv.Atoi(strings.TrimSpace(value))
			if err == nil && n >= 0 {
				version = n
			}
		}
	}
	return false, 0
}

// UninstallHostSkill removes an unmodified official Memlane skill.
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
	existing, err := agents.SafeReadFile(target, 1<<20)
	if errors.Is(err, os.ErrNotExist) {
		return SkillInstallResult{Path: target, Action: "not_installed"}, nil
	}
	if err != nil {
		return SkillInstallResult{}, err
	}
	if managed, _ := parseSkillFrontmatter(existing); !managed || !isOfficialSkillContent(existing) {
		return SkillInstallResult{Path: target, Action: "skipped_user_modified"}, nil
	}
	if opts.DryRun {
		return SkillInstallResult{Path: target, Action: "removed"}, nil
	}
	if err := agents.RemoveReviewedFile(target, existing); err != nil && !errors.Is(err, os.ErrNotExist) {
		return SkillInstallResult{}, err
	}
	return SkillInstallResult{Path: target, Action: "removed"}, nil
}

var officialSkillDigests = map[string]bool{
	"d76393e11474f65294909eac9f01bcedd8e4fea08920d47611ec480780ae6902": true,
	"618db4852583297343559125734ca759958f0670702866356aba34ad98c5fb1b": true,
	"09ff06575c2e83b53d289bd5a5ea663a79fcc7c1883672cf8ca10f1c5abbdd2d": true,
}

func isOfficialSkillContent(existing []byte) bool {
	return bytes.Equal(existing, skills.MemlaneRecallSkillMD) || officialSkillDigests[fmt.Sprintf("%x", sha256.Sum256(existing))]
}
