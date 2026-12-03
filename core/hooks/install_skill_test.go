package hooks

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestInstallAndUninstallHostSkillProtectsUserEdits(t *testing.T) {
	home := t.TempDir()

	// 1. Fresh install creates SKILL.md with managed-by marker.
	res, err := InstallHostSkill(SkillInstallOptions{HomeDir: home})
	if err != nil {
		t.Fatalf("InstallHostSkill fresh: %v", err)
	}
	if res.Action != "created" {
		t.Fatalf("fresh action = %q, want created", res.Action)
	}
	data, err := os.ReadFile(res.Path)
	if err != nil {
		t.Fatalf("read installed skill: %v", err)
	}
	if !strings.Contains(string(data), "managed-by: memlane") || !strings.Contains(string(data), "read_archive") {
		t.Fatalf("unexpected SKILL.md content")
	}

	// 2. Second install is idempotent.
	res2, err := InstallHostSkill(SkillInstallOptions{HomeDir: home})
	if err != nil || res2.Action != "unchanged" {
		t.Fatalf("idempotent install = (%+v, %v), want unchanged", res2, err)
	}

	// 3. Managed older version is upgraded.
	oldManaged := "---\nname: memlane-recall\nmanaged-by: memlane\n---\nold content\n"
	if err := os.WriteFile(res.Path, []byte(oldManaged), 0o644); err != nil {
		t.Fatalf("write old managed: %v", err)
	}
	res3, err := InstallHostSkill(SkillInstallOptions{HomeDir: home})
	if err != nil || res3.Action != "updated" {
		t.Fatalf("upgrade managed = (%+v, %v), want updated", res3, err)
	}

	// 4. User-modified file without managed-by marker is NEVER overwritten or deleted.
	userCustom := "---\nname: memlane-recall\n---\n# My custom rules\n"
	if err := os.WriteFile(res.Path, []byte(userCustom), 0o644); err != nil {
		t.Fatalf("write user custom: %v", err)
	}
	res4, err := InstallHostSkill(SkillInstallOptions{HomeDir: home})
	if err != nil || res4.Action != "skipped_user_modified" {
		t.Fatalf("user custom install = (%+v, %v), want skipped_user_modified", res4, err)
	}
	gotAfterInstall, _ := os.ReadFile(res.Path)
	if string(gotAfterInstall) != userCustom {
		t.Fatalf("user custom SKILL.md was overwritten")
	}
	res5, err := UninstallHostSkill(SkillInstallOptions{HomeDir: home})
	if err != nil || res5.Action != "skipped_user_modified" {
		t.Fatalf("user custom uninstall = (%+v, %v), want skipped_user_modified", res5, err)
	}

	// 5. Managed file is cleanly uninstalled.
	if err := os.WriteFile(res.Path, data, 0o644); err != nil {
		t.Fatalf("restore managed: %v", err)
	}
	res6, err := UninstallHostSkill(SkillInstallOptions{HomeDir: home})
	if err != nil || res6.Action != "removed" {
		t.Fatalf("managed uninstall = (%+v, %v), want removed", res6, err)
	}
	if _, err := os.Stat(filepath.Join(home, ".agents", "skills", "memlane-recall", "SKILL.md")); !os.IsNotExist(err) {
		t.Fatalf("expected SKILL.md removed, stat err = %v", err)
	}
}
