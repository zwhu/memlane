package memlane_test

import (
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/zwhu/memlane"
	"github.com/zwhu/memlane/internal/bootstrap"
)

func TestRuntimeAssetsMaterializeAndEmbedLocalScriptImports(t *testing.T) {
	parent, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	root := filepath.Join(parent, "resources")
	destination, err := bootstrap.PrepareRuntimeResources(context.Background(), root, memlane.RuntimeAssets)
	if err != nil {
		t.Fatal(err)
	}
	for _, pattern := range []string{
		"engine/agents/pi/*.ts", "engine/agents/pi/LICENSE.pi-cognee",
		"engine/prompts/*", "web/official-graph/dist/*",
	} {
		matches, err := filepath.Glob(pattern)
		if err != nil || len(matches) == 0 {
			t.Fatalf("missing asset group %s: %v", pattern, err)
		}
		for _, name := range matches {
			disk, err := os.Stat(name)
			if err != nil {
				t.Fatal(err)
			}
			if disk.IsDir() {
				continue
			}
			if _, err := fs.Stat(memlane.RuntimeAssets, filepath.ToSlash(name)); err != nil {
				t.Fatal(err)
			}
			if _, err := os.Stat(filepath.Join(destination, name)); err != nil {
				t.Fatal(err)
			}
		}
	}
	// Verify embedded graph build.json reports zero missing distribution license texts.
	buildRaw, err := fs.ReadFile(memlane.RuntimeAssets, "web/official-graph/dist/build.json")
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
		if _, err := fs.Stat(memlane.RuntimeAssets, name); !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("retired asset %s: stat error = %v, want not exist", name, err)
		}
	}
	if err := fs.WalkDir(memlane.RuntimeAssets, ".", func(name string, entry fs.DirEntry, walkErr error) error {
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

	second, err := bootstrap.PrepareRuntimeResources(context.Background(), root, memlane.RuntimeAssets)
	if err != nil {
		t.Fatalf("idempotent PrepareRuntimeResources failed: %v", err)
	}
	if second != destination {
		t.Fatalf("idempotent destination mismatch: got %q, want %q", second, destination)
	}

}
