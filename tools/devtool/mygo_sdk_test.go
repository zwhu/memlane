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
const fixtureSDKSum = "original sums\n"

func sdkFixture(t *testing.T) (root, manifest, source string) {
	t.Helper()
	root = filepath.Join(t.TempDir(), "sdk directory")
	manifest = filepath.Join(root, "patch.json")
	source = filepath.Join(root, ".local/gopath/pkg/mod/example/sdk@v1/ui/theme.go")
	putTest(t, filepath.Join(root, "go.mod"), fixtureMod)
	putTest(t, filepath.Join(root, "go.sum"), fixtureSDKSum)
	putTest(t, source, fixtureSDKInput)
	jsonTest(t, manifest, map[string]any{"module": "example/sdk", "version": "v1", "files": map[string]any{
		"ui/theme.go": map[string]any{"sha256": fmt.Sprintf("%x", sha256.Sum256([]byte(fixtureSDKInput))),
			"replacements": []map[string]string{{"old": "old theme", "new": "new theme"}}},
	}})
	return root, manifest, source
}

func readTest(t *testing.T, path string) string {
	t.Helper()
	data := result(os.ReadFile(path)).must(t)
	return string(data)
}

func TestMyGoPinnedInputIsImmutableAndOutputIsIdempotent(t *testing.T) {
	t.Parallel()
	root, manifest, source := sdkFixture(t)
	data := readTest(t, manifest)
	hash := fmt.Sprintf("%x", sha256.Sum256([]byte(data)))
	name := "v1-" + hash[:12]
	parent := filepath.Join(root, ".local/mygo-sdk")
	modfile, target := filepath.Join(parent, "project-"+name+".mod"), filepath.Join(parent, name)
	t.Run("concurrent preparation", func(t *testing.T) {
		for i := range 4 {
			t.Run(fmt.Sprint(i), func(t *testing.T) {
				t.Parallel()
				requireEqual(t, result(prepareMyGoSDK(root, manifest)).must(t), modfile)
			})
		}
	})
	patched := filepath.Join(target, "ui/theme.go")
	sumfile := strings.TrimSuffix(modfile, ".mod") + ".sum"
	for path, want := range map[string]string{
		filepath.Join(root, "go.mod"): fixtureMod, filepath.Join(root, "go.sum"): fixtureSDKSum,
		patched: "new theme\n", sumfile: fixtureSDKSum, filepath.Join(target, ".prepared"): data,
		source: fixtureSDKInput, modfile: fixtureMod + "\nreplace example/sdk => " + encodeFixture(t, canonicalPath(target)) + "\n",
	} {
		requireEqual(t, readTest(t, path), want)
	}
	old := time.Unix(1000000, 0)
	for _, file := range []string{patched, modfile, sumfile} {
		must(t, os.Chtimes(file, old, old))
	}
	requireEqual(t, result(prepareMyGoSDK(root, manifest)).must(t), modfile)
	for _, file := range []string{patched, modfile, sumfile} {
		info := result(os.Stat(file)).must(t)
		expect(t, info.ModTime().Equal(old), "rewrote unchanged file %s", file)
	}
	require(t, readTest(t, source) == fixtureSDKInput, "modified module cache")
	for _, tc := range []struct{ path, content, restored, diagnostic string }{
		{patched, "unexpected local modification\n", "new theme\n", "changed after preparation"},
		{filepath.Join(root, "go.mod"), strings.Replace(fixtureMod, "v1", "v2", 1), fixtureMod, "version changed"},
		{source, "changed SDK\n", fixtureSDKInput, "input changed"},
	} {
		putTest(t, tc.path, tc.content)
		result(prepareMyGoSDK(root, manifest)).fails(t, tc.diagnostic)
		putTest(t, tc.path, tc.restored)
	}
	must(t, os.Remove(filepath.Join(target, ".prepared")))
	result(prepareMyGoSDK(root, manifest)).fails(t, "Incomplete private MyGo SDK")
}

func TestMyGoPreservesGoFlagsAndRejectsOtherModfiles(t *testing.T) {
	t.Parallel()
	root, manifest, _ := sdkFixture(t)
	env := []string{`GOFLAGS=-trimpath '-tags=one two'`, "GOPATH=/fixture"}
	patched := result(withPatchedSDK(env, root, manifest)).must(t)
	modfile := result(prepareMyGoSDK(root, manifest)).must(t)
	flags := result(shellWords(envValue(patched, "GOFLAGS"))).must(t)
	if !slices.Equal(flags, []string{"-trimpath", "-tags=one two", "-modfile=" + modfile}) ||
		envValue(patched, "GOPATH") != "/fixture" || env[0] != `GOFLAGS=-trimpath '-tags=one two'` {
		t.Fatal(patched)
	}
	twice := result(withPatchedSDK(patched, root, manifest)).must(t)
	require(t, slices.Equal(patched, twice), "%+v", twice)
	for _, flags := range []string{"-modfile=/other/project.mod", "-modfile /other/project.mod"} {
		if _, err := withPatchedSDK([]string{"GOFLAGS=" + flags}, root, manifest); err == nil || !strings.Contains(err.Error(), "unrelated Go modfile") {
			t.Fatalf("%s: %v", flags, err)
		}
	}
}
