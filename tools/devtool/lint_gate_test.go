package main

import (
	"io/fs"
	"os"
	"path/filepath"
	"testing"
)

func recordLintInputs(t *testing.T, repo string) {
	t.Helper()
	for _, dir := range []string{"tools/devtool", "kit/ui", "app", "docs"} {
		base := filepath.Join(repo, dir)
		err := filepath.WalkDir(base, func(path string, entry fs.DirEntry, walkErr error) error {
			if walkErr != nil {
				return walkErr
			}
			rel, err := filepath.Rel(repo, path)
			if err != nil {
				return err
			}
			rel = filepath.ToSlash(rel)
			if entry.IsDir() {
				if entry.Name() == ".local" || rel == "docs/process" || rel == "docs/archive" {
					return filepath.SkipDir
				}
				return nil
			}
			ext := filepath.Ext(entry.Name())
			if ext == ".go" || (dir == "docs" && ext == ".md") {
				if _, err := os.Stat(path); err != nil {
					return err
				}
			}
			return nil
		})
		if err != nil {
			t.Fatalf("walk lint inputs under %s: %v", dir, err)
		}
	}
}

func TestStaticLintGate(t *testing.T) {
	repo, err := repoRoot()
	if err != nil {
		t.Fatalf("resolve repo root: %v", err)
	}
	recordLintInputs(t, repo)
	issues, err := lintRepo(repo)
	if err != nil {
		t.Fatalf("static lint failed: %v", err)
	}
	for _, issue := range issues {
		t.Errorf("%s:%d: %s %s", issue.Path, issue.Line, issue.Code, issue.Message)
	}
}
