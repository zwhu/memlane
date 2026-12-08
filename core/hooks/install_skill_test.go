package hooks

import (
	"bytes"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/zwhu/memlane/core/hooks/assets/skills"
	"github.com/zwhu/memlane/kit/agents"
)

func TestInstallAndUninstallHostSkillProtectsUserEdits(t *testing.T) {
	opts := SkillInstallOptions{HomeDir: t.TempDir(), DryRun: true}
	res, err := InstallHostSkill(opts)
	reject(t, err != nil || res.Action != "created" || res.Path != filepath.Join(opts.HomeDir, ".agents", "skills", "memlane-recall", "SKILL.md"), "preview = %+v, %v", res, err)
	expectMissingFile(t, os.Stat, res.Path)
	opts.DryRun = false
	checkAction := func(operation func(SkillInstallOptions) (SkillInstallResult, error), want string) SkillInstallResult {
		t.Helper()
		got, err := operation(opts)
		reject(t, err != nil || got.Action != want, "skill action = %+v, %v, want %s", got, err, want)
		return got
	}
	checkAction(InstallHostSkill, "created")
	checkAction(InstallHostSkill, "unchanged")
	current := skills.MemlaneRecallSkillMD
	assertContent := func(want []byte) {
		t.Helper()
		got, err := os.ReadFile(res.Path)
		reject(t, err != nil || !bytes.Equal(got, want), "skill content changed: %v", err)
	}
	for name, content := range map[string][]byte{
		"current with user notes": append(bytes.Clone(current), []byte("\n## Local rules\n")...),
		"marker in body":          []byte("---\nname: memlane-recall\n---\nmanaged-by: memlane\n"),
	} {
		t.Run(name, func(t *testing.T) {
			requireOK(t, os.WriteFile(res.Path, content, 0o644))
			for _, operation := range []func(SkillInstallOptions) (SkillInstallResult, error){InstallHostSkill, UninstallHostSkill} {
				got, err := operation(opts)
				reject(t, err != nil || got.Action != "skipped_user_modified", "edited skill = %+v, %v", got, err)
				assertContent(content)
			}
		})
	}

	requireOK(t, os.WriteFile(res.Path, current, 0o644))
	checkAction(UninstallHostSkill, "removed")
	expectMissingFile(t, os.Stat, res.Path)
}

func TestInstallHostSkillRejectsLinkedAncestor(t *testing.T) {
	home, external := t.TempDir(), t.TempDir()
	requireOK(t, os.Symlink(external, filepath.Join(home, ".agents")))
	if _, err := InstallHostSkill(SkillInstallOptions{HomeDir: home}); err == nil {
		t.Fatal("installed Skill through a symlink")
	}
	files, err := os.ReadDir(external)
	requireOK(t, err)
	reject(t, len(files) != 0, "installation wrote outside the home")
}

func TestInstallAndUninstallHostSkillUpgradesLegacyOfficialRelease(t *testing.T) {
	const officialV3Digest = "e2d27390ff892ffac94474b57693e0940449ae8f775b5c09db7f7254bd7b85bf"
	reject(t, !slices.Contains(memlaneRecallSkillLegacyDigests, officialV3Digest), "legacy digests missing official v3 release SHA-256")

	legacyContent := []byte("---\nname: memlane-recall\nversion: 3\n---\nlegacy official skill body\n")
	origDigests := memlaneRecallSkillLegacyDigests
	memlaneRecallSkillLegacyDigests = append(slices.Clone(origDigests), agents.SHA256Hex(legacyContent))
	t.Cleanup(func() { memlaneRecallSkillLegacyDigests = origDigests })

	home := t.TempDir()
	target, err := MemlaneRecallSkillPath(home)
	requireOK(t, err)
	requireOK(t, os.MkdirAll(filepath.Dir(target), 0o755))
	requireOK(t, os.WriteFile(target, legacyContent, 0o644))

	dryRes, err := InstallHostSkill(SkillInstallOptions{HomeDir: home, DryRun: true})
	reject(t, err != nil || dryRes.Action != "updated" || dryRes.Version != MemlaneRecallSkillVersion, "dry-run upgrade = %+v, %v", dryRes, err)
	onDisk, err := os.ReadFile(target)
	requireOK(t, err)
	reject(t, !bytes.Equal(onDisk, legacyContent), "dry-run modified legacy skill on disk")

	applyRes, err := InstallHostSkill(SkillInstallOptions{HomeDir: home})
	reject(t, err != nil || applyRes.Action != "updated" || applyRes.Version != MemlaneRecallSkillVersion, "apply upgrade = %+v, %v", applyRes, err)
	onDisk, err = os.ReadFile(target)
	requireOK(t, err)
	reject(t, !bytes.Equal(onDisk, skills.MemlaneRecallSkillMD), "apply upgrade did not write v4 SKILL.md")

	// Unmodified legacy copy is also cleanly removable on uninstall.
	requireOK(t, os.WriteFile(target, legacyContent, 0o644))
	unRes, err := UninstallHostSkill(SkillInstallOptions{HomeDir: home})
	reject(t, err != nil || unRes.Action != "removed", "uninstall legacy = %+v, %v", unRes, err)
	expectMissingFile(t, os.Stat, target)

	// User-modified legacy copy must still be preserved as skipped_user_modified.
	modifiedLegacy := append(bytes.Clone(legacyContent), []byte("\n## User note\n")...)
	requireOK(t, os.WriteFile(target, modifiedLegacy, 0o644))
	skipInstall, err := InstallHostSkill(SkillInstallOptions{HomeDir: home})
	reject(t, err != nil || skipInstall.Action != "skipped_user_modified" || skipInstall.Version != 0, "modified legacy install = %+v, %v", skipInstall, err)
	skipUninstall, err := UninstallHostSkill(SkillInstallOptions{HomeDir: home})
	reject(t, err != nil || skipUninstall.Action != "skipped_user_modified", "modified legacy uninstall = %+v, %v", skipUninstall, err)
	onDisk, err = os.ReadFile(target)
	requireOK(t, err)
	reject(t, !bytes.Equal(onDisk, modifiedLegacy), "modified legacy content was altered")
}
