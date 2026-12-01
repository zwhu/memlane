package memlane_test

import (
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

func recordLintInputs(t *testing.T) {
	t.Helper()
	for _, root := range []string{"tools/devtool", "kit/ui", "app", "docs"} {
		err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, walkErr error) error {
			if walkErr != nil {
				return walkErr
			}
			if entry.IsDir() {
				if entry.Name() == ".local" {
					return filepath.SkipDir
				}
				if path == "docs/process" || path == "docs/archive" {
					return filepath.SkipDir
				}
				return nil
			}
			ext := filepath.Ext(entry.Name())
			if ext == ".go" || (root == "docs" && ext == ".md") {
				if _, err := os.Stat(path); err != nil {
					return err
				}
			}
			return nil
		})
		if err != nil {
			t.Fatalf("walk lint inputs under %s: %v", root, err)
		}
	}
}

func TestStaticLintGate(t *testing.T) {
	recordLintInputs(t)
	out, err := exec.Command("sh", "scripts/devtool.sh", "lint").CombinedOutput()
	if err != nil {
		t.Fatalf("static lint failed: %v\n%s", err, out)
	}
}
