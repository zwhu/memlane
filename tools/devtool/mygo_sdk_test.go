package main

import (
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

const fixtureMod = "module example/app\nrequire example/sdk v1\n"
const fixtureSDKInput = "old theme\n"

func sdkFixture(t *testing.T) (root, manifest, source string) {
	t.Helper()
	root = t.TempDir()
	manifest = filepath.Join(root, "patch.json")
	source = filepath.Join(root, ".local/gopath/pkg/mod/example/sdk@v1/ui/theme.go")
	putTest(t, filepath.Join(root, "go.mod"), fixtureMod)
	putTest(t, filepath.Join(root, "go.sum"), "original sums\n")
	putTest(t, source, fixtureSDKInput)
	jsonTest(t, manifest, map[string]any{"module": "example/sdk", "version": "v1", "files": map[string]any{
		"ui/theme.go": map[string]any{"sha256": fmt.Sprintf("%x", sha256.Sum256([]byte(fixtureSDKInput))),
			"replacements": []map[string]string{{"old": "old theme", "new": "new theme"}}},
	}})
	return root, manifest, source
}

func readTest(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	must(t, err)
	return string(data)
}

func TestMyGoPinnedInputIsImmutableAndOutputIsIdempotent(t *testing.T) {
	t.Parallel()
	root, manifest, source := sdkFixture(t)
	modfile, err := prepareMyGoSDK(root, manifest)
	must(t, err)
	target := filepath.Join(filepath.Dir(modfile), strings.TrimSuffix(strings.TrimPrefix(filepath.Base(modfile), "project-"), ".mod"))
	patched := filepath.Join(target, "ui/theme.go")
	sumfile := strings.TrimSuffix(modfile, ".mod") + ".sum"
	if !strings.Contains(readTest(t, modfile), "replace example/sdk") ||
		readTest(t, filepath.Join(root, "go.mod")) != fixtureMod ||
		readTest(t, filepath.Join(root, "go.sum")) != "original sums\n" ||
		readTest(t, sumfile) != "original sums\n" || readTest(t, patched) != "new theme\n" ||
		readTest(t, filepath.Join(target, ".prepared")) != readTest(t, manifest) {
		t.Fatal("unexpected SDK preparation output")
	}
	old := time.Unix(1000000, 0)
	for _, file := range []string{patched, modfile, sumfile} {
		must(t, os.Chtimes(file, old, old))
	}
	again, err := prepareMyGoSDK(root, manifest)
	must(t, err)
	if again != modfile {
		t.Fatalf("modfile changed: %s", again)
	}
	for _, file := range []string{patched, modfile, sumfile} {
		info, err := os.Stat(file)
		must(t, err)
		if !info.ModTime().Equal(old) {
			t.Errorf("rewrote unchanged file %s", file)
		}
	}
	if readTest(t, source) != fixtureSDKInput {
		t.Fatal("modified module cache")
	}
	checkError := func(fragment string) {
		t.Helper()
		if _, err := prepareMyGoSDK(root, manifest); err == nil || !strings.Contains(err.Error(), fragment) {
			t.Fatalf("want %q, got %v", fragment, err)
		}
	}
	putTest(t, patched, "unexpected local modification\n")
	checkError("changed after preparation")
	putTest(t, patched, "new theme\n")
	putTest(t, filepath.Join(root, "go.mod"), strings.Replace(fixtureMod, "v1", "v2", 1))
	checkError("version changed")
	putTest(t, filepath.Join(root, "go.mod"), fixtureMod)
	putTest(t, source, "changed SDK\n")
	checkError("input changed")
	putTest(t, source, fixtureSDKInput)
	must(t, os.Remove(filepath.Join(target, ".prepared")))
	checkError("Incomplete private MyGo SDK")
}

func TestMyGoPreservesGoFlagsAndRejectsOtherModfiles(t *testing.T) {
	t.Parallel()
	fixture, _, _ := sdkFixture(t)
	root := filepath.Join(filepath.Dir(fixture), filepath.Base(fixture)+" directory")
	must(t, os.Rename(fixture, root))
	t.Cleanup(func() { must(t, os.RemoveAll(root)) })
	manifest := filepath.Join(root, "patch.json")
	env := []string{`GOFLAGS=-trimpath '-tags=one two'`, "GOPATH=/fixture"}
	patched, err := withPatchedSDK(env, root, manifest)
	must(t, err)
	modfile, err := prepareMyGoSDK(root, manifest)
	must(t, err)
	flags, err := shellWords(envValue(patched, "GOFLAGS"))
	must(t, err)
	if !slices.Equal(flags, []string{"-trimpath", "-tags=one two", "-modfile=" + modfile}) ||
		envValue(patched, "GOPATH") != "/fixture" || env[0] != `GOFLAGS=-trimpath '-tags=one two'` {
		t.Fatal(patched)
	}
	twice, err := withPatchedSDK(patched, root, manifest)
	must(t, err)
	if !slices.Equal(patched, twice) {
		t.Fatal(twice)
	}
	for _, flags := range []string{"-modfile=/other/project.mod", "-modfile /other/project.mod"} {
		if _, err := withPatchedSDK([]string{"GOFLAGS=" + flags}, root, manifest); err == nil || !strings.Contains(err.Error(), "unrelated Go modfile") {
			t.Fatalf("%s: %v", flags, err)
		}
	}
}
