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
	officialLegacyDigests := map[string]string{
		"unversioned": "618db4852583297343559125734ca759958f0670702866356aba34ad98c5fb1b",
		"v1":          "09ff06575c2e83b53d289bd5a5ea663a79fcc7c1883672cf8ca10f1c5abbdd2d",
		"v2":          "d76393e11474f65294909eac9f01bcedd8e4fea08920d47611ec480780ae6902",
		"v3-83960a6e": "beb3874922286244b6c617bdb40fdee9cfb746b5d7a10646a2e4f3ff3ab81ee7",
		"v3-3237c694": "dd19afa03d8b1193218f923d681e8a251bd60f74fa0ffb852ef796041538001e",
		"v3-49b13bf2": "e2d27390ff892ffac94474b57693e0940449ae8f775b5c09db7f7254bd7b85bf",
	}
	for label, digest := range officialLegacyDigests {
		reject(t, !slices.Contains(memlaneRecallSkillLegacyDigests, digest), "legacy digests missing official %s release SHA-256 (%s)", label, digest)
	}

	legacyCases := []struct {
		name    string
		content []byte
	}{
		{name: "v1", content: []byte("---\nname: memlane-recall\nversion: 1\n---\nlegacy official v1 skill body\n")},
		{name: "v2", content: []byte("---\nname: memlane-recall\nversion: 2\n---\nlegacy official v2 skill body\n")},
		{name: "v3", content: []byte("---\nname: memlane-recall\nversion: 3\n---\nlegacy official v3 skill body\n")},
	}
	origDigests := memlaneRecallSkillLegacyDigests
	extended := slices.Clone(origDigests)
	for _, tc := range legacyCases {
		extended = append(extended, agents.SHA256Hex(tc.content))
	}
	memlaneRecallSkillLegacyDigests = extended
	t.Cleanup(func() { memlaneRecallSkillLegacyDigests = origDigests })

	for _, tc := range legacyCases {
		t.Run(tc.name, func(t *testing.T) {
			home := t.TempDir()
			target, err := MemlaneRecallSkillPath(home)
			requireOK(t, err)
			requireOK(t, os.MkdirAll(filepath.Dir(target), 0o755))
			requireOK(t, os.WriteFile(target, tc.content, 0o644))

			dryRes, err := InstallHostSkill(SkillInstallOptions{HomeDir: home, DryRun: true})
			reject(t, err != nil || dryRes.Action != "updated" || dryRes.Version != MemlaneRecallSkillVersion, "dry-run upgrade = %+v, %v", dryRes, err)
			onDisk, err := os.ReadFile(target)
			requireOK(t, err)
			reject(t, !bytes.Equal(onDisk, tc.content), "dry-run modified legacy skill on disk")

			applyRes, err := InstallHostSkill(SkillInstallOptions{HomeDir: home})
			reject(t, err != nil || applyRes.Action != "updated" || applyRes.Version != MemlaneRecallSkillVersion, "apply upgrade = %+v, %v", applyRes, err)
			onDisk, err = os.ReadFile(target)
			requireOK(t, err)
			reject(t, !bytes.Equal(onDisk, skills.MemlaneRecallSkillMD), "apply upgrade did not write v4 SKILL.md")

			// Unmodified legacy copy is also cleanly removable on uninstall.
			requireOK(t, os.WriteFile(target, tc.content, 0o644))
			unRes, err := UninstallHostSkill(SkillInstallOptions{HomeDir: home})
			reject(t, err != nil || unRes.Action != "removed", "uninstall legacy = %+v, %v", unRes, err)
			expectMissingFile(t, os.Stat, target)

			// User-modified legacy copy must still be preserved as skipped_user_modified.
			modifiedLegacy := append(bytes.Clone(tc.content), []byte("\n## User note\n")...)
			requireOK(t, os.WriteFile(target, modifiedLegacy, 0o644))
			skipInstall, err := InstallHostSkill(SkillInstallOptions{HomeDir: home})
			reject(t, err != nil || skipInstall.Action != "skipped_user_modified" || skipInstall.Version != 0, "modified legacy install = %+v, %v", skipInstall, err)
			skipUninstall, err := UninstallHostSkill(SkillInstallOptions{HomeDir: home})
			reject(t, err != nil || skipUninstall.Action != "skipped_user_modified", "modified legacy uninstall = %+v, %v", skipUninstall, err)
			onDisk, err = os.ReadFile(target)
			requireOK(t, err)
			reject(t, !bytes.Equal(onDisk, modifiedLegacy), "modified legacy content was altered")
		})
	}
}
