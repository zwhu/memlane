package hooks

import (
	"bytes"
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/zwhu/memlane/engine/skills"
)

func TestInstallAndUninstallHostSkillProtectsUserEdits(t *testing.T) {
	opts := SkillInstallOptions{HomeDir: t.TempDir(), DryRun: true}
	res, err := InstallHostSkill(opts)
	if err != nil || res.Action != "created" || res.Path != filepath.Join(opts.HomeDir, ".agents", "skills", "memlane-recall", "SKILL.md") {
		t.Fatalf("preview = %+v, %v", res, err)
	}
	if _, err := os.Stat(res.Path); !os.IsNotExist(err) {
		t.Fatalf("dry run wrote skill: %v", err)
	}
	opts.DryRun = false
	checkAction := func(operation func(SkillInstallOptions) (SkillInstallResult, error), want string) SkillInstallResult {
		t.Helper()
		got, err := operation(opts)
		if err != nil || got.Action != want {
			t.Fatalf("skill action = %+v, %v, want %s", got, err, want)
		}
		return got
	}
	checkAction(InstallHostSkill, "created")
	checkAction(InstallHostSkill, "unchanged")
	v0, err := os.ReadFile("testdata/memlane-recall-v0.md")
	syncMust(t, err)
	v1, err := os.ReadFile("testdata/memlane-recall-v1.md")
	syncMust(t, err)
	v2, err := os.ReadFile("testdata/memlane-recall-v2.md")
	syncMust(t, err)
	const v2SHA256 = "d76393e11474f65294909eac9f01bcedd8e4fea08920d47611ec480780ae6902"
	if got := fmt.Sprintf("%x", sha256.Sum256(v2)); got != v2SHA256 {
		t.Fatalf("frozen v2 skill digest = %s, want %s", got, v2SHA256)
	}
	current := skills.MemlaneRecallSkillMD
	if _, version := parseSkillFrontmatter(current); version != 3 {
		t.Fatalf("embedded skill version = %d, want 3", version)
	}
	assertContent := func(want []byte) {
		t.Helper()
		got, err := os.ReadFile(res.Path)
		if err != nil || !bytes.Equal(got, want) {
			t.Fatalf("skill content changed: %v", err)
		}
	}
	for version, original := range [][]byte{v0, v1, v2} {
		syncMust(t, os.WriteFile(res.Path, original, 0o644))
		updated := checkAction(InstallHostSkill, "updated")
		if updated.PreviousVersion != version || updated.Version != MemlaneRecallSkillVersion {
			t.Fatalf("unexpected upgrade: %+v", updated)
		}
		assertContent(current)
		checkAction(InstallHostSkill, "unchanged")
	}
	for name, content := range map[string][]byte{
		"v0 with user notes":      append(bytes.Clone(v0), []byte("\n## Local rules\n")...),
		"v1 with user notes":      append(bytes.Clone(v1), []byte("\n## Local rules\n")...),
		"v2 with user notes":      append(bytes.Clone(v2), []byte("\n## Local rules\n")...),
		"current with user notes": append(bytes.Clone(current), []byte("\n## Local rules\n")...),
		"marker in body":          []byte("---\nname: memlane-recall\n---\nmanaged-by: memlane\n"),
	} {
		t.Run(name, func(t *testing.T) {
			syncMust(t, os.WriteFile(res.Path, content, 0o644))
			for _, operation := range []func(SkillInstallOptions) (SkillInstallResult, error){InstallHostSkill, UninstallHostSkill} {
				got, err := operation(opts)
				if err != nil || got.Action != "skipped_user_modified" {
					t.Fatalf("edited skill = %+v, %v", got, err)
				}
				assertContent(content)
			}
		})
	}
	for _, original := range [][]byte{v0, v1, v2, current} {
		syncMust(t, os.WriteFile(res.Path, original, 0o644))
		checkAction(UninstallHostSkill, "removed")
		if _, err := os.Stat(res.Path); !os.IsNotExist(err) {
			t.Fatalf("official skill remains: %v", err)
		}
	}
}

func TestParseSkillFrontmatter(t *testing.T) {
	for input, want := range map[string]int{
		"---\nversion: 12\n---\nversion: 23": 12,
		"---\n---\nversion: 1":               0,
		"title\n---\nversion: 1\n---":        0,
		"---\nversion: -1\n---":              0,
		"---\nversion: x\n---":               0,
		"---\nversion: 1":                    0,
	} {
		if _, got := parseSkillFrontmatter([]byte(input)); got != want {
			t.Errorf("parseSkillFrontmatter(%q) version = %d, want %d", input, got, want)
		}
	}
	if managed, _ := parseSkillFrontmatter([]byte("---\nname: memlane-recall\n---\nmanaged-by: memlane\n")); managed {
		t.Error("recognized ownership from the body")
	}
}

func TestInstallHostSkillRejectsLinkedAncestor(t *testing.T) {
	home, external := t.TempDir(), t.TempDir()
	syncMust(t, os.Symlink(external, filepath.Join(home, ".agents")))
	if _, err := InstallHostSkill(SkillInstallOptions{HomeDir: home}); err == nil {
		t.Fatal("installed Skill through a symlink")
	}
	files, err := os.ReadDir(external)
	syncMust(t, err)
	if len(files) != 0 {
		t.Fatal("installation wrote outside the home")
	}
}
