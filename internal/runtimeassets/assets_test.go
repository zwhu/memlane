package runtimeassets_test

import (
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/zwhu/memlane/internal/bootstrap"
	"github.com/zwhu/memlane/internal/runtimeassets"
)

func TestRuntimeAssetsFSConformance(t *testing.T) {
	if err := fstest.TestFS(
		runtimeassets.FS,
		"engine/agents/pi/index.ts",
		"engine/agents/pi/tools.ts",
		"engine/agents/pi/LICENSE.pi-cognee",
		"engine/prompts/user-profile-export.md",
		"web/official-graph/dist/index.html",
		"web/official-graph/dist/build.json",
	); err != nil {
		t.Fatalf("runtimeassets.FS failed fstest.TestFS: %v", err)
	}
}

func TestRuntimeAssetsMaterializeAndEmbedLocalScriptImports(t *testing.T) {
	parent, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	root := filepath.Join(parent, "resources")
	destination, err := bootstrap.PrepareRuntimeResources(context.Background(), root, runtimeassets.FS)
	if err != nil {
		t.Fatal(err)
	}
	repoRoot := filepath.Join("..", "..")
	for _, group := range []struct {
		diskPattern   string
		assetPrefix   string
		stripDiskBase string
	}{
		{filepath.Join(repoRoot, "core/hooks/assets/pi/*.ts"), "engine/agents/pi", filepath.Join(repoRoot, "core/hooks/assets/pi")},
		{filepath.Join(repoRoot, "core/hooks/assets/pi/LICENSE.pi-cognee"), "engine/agents/pi", filepath.Join(repoRoot, "core/hooks/assets/pi")},
		{filepath.Join(repoRoot, "core/profiles/prompts/*.md"), "engine/prompts", filepath.Join(repoRoot, "core/profiles/prompts")},
		{filepath.Join(repoRoot, "web/official-graph/dist/*"), "web/official-graph/dist", filepath.Join(repoRoot, "web/official-graph/dist")},
	} {
		matches, err := filepath.Glob(group.diskPattern)
		if err != nil || len(matches) == 0 {
			t.Fatalf("missing asset group %s: %v", group.diskPattern, err)
		}
		for _, diskPath := range matches {
			info, err := os.Stat(diskPath)
			if err != nil {
				t.Fatal(err)
			}
			if info.IsDir() {
				continue
			}
			rel, err := filepath.Rel(group.stripDiskBase, diskPath)
			if err != nil {
				t.Fatal(err)
			}
			assetName := filepath.ToSlash(filepath.Join(group.assetPrefix, rel))
			if _, err := fs.Stat(runtimeassets.FS, assetName); err != nil {
				t.Fatal(err)
			}
			if _, err := os.Stat(filepath.Join(destination, assetName)); err != nil {
				t.Fatal(err)
			}
		}
	}

	buildRaw, err := fs.ReadFile(runtimeassets.FS, "web/official-graph/dist/build.json")
	if err != nil {
		t.Fatalf("read embedded build.json failed: %v", err)
	}
	var buildMeta struct {
		MissingLicenseTexts []string `json:"missingLicenseTexts"`
	}
	if err := json.Unmarshal(buildRaw, &buildMeta); err != nil {
		t.Fatalf("unmarshal embedded build.json failed: %v", err)
	}
	if len(buildMeta.MissingLicenseTexts) != 0 {
		t.Fatalf("embedded graph build.json still has missingLicenseTexts: %v", buildMeta.MissingLicenseTexts)
	}

	forbidden := []string{
		"engines/", "engine/python/", "engine/agents/opencode/", "engine/patches/",
		"scripts/", "deps/cognee-rs/",
	}
	for _, name := range []string{
		"engine/coding-memory-components.json", "engine/embedding-components.json",
		"engine/cognee-adapter-rules.json", "engine/prompts/cognee-knowledge-language.txt",
	} {
		if _, err := fs.Stat(runtimeassets.FS, name); !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("retired asset %s: stat error = %v, want not exist", name, err)
		}
	}
	if err := fs.WalkDir(runtimeassets.FS, ".", func(name string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil || entry.IsDir() {
			return walkErr
		}
		for _, prefix := range forbidden {
			if strings.HasPrefix(name, prefix) {
				t.Errorf("forbidden asset embedded: %s", name)
			}
		}
		if strings.HasSuffix(name, ".py") {
			t.Errorf("Python file embedded: %s", name)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	second, err := bootstrap.PrepareRuntimeResources(context.Background(), root, runtimeassets.FS)
	if err != nil {
		t.Fatalf("idempotent PrepareRuntimeResources failed: %v", err)
	}
	if second != destination {
		t.Fatalf("idempotent destination mismatch: got %q, want %q", second, destination)
	}
}
