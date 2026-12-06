package hooks

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"

	"github.com/zwhu/memlane/core/hooks/assets/skills"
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
