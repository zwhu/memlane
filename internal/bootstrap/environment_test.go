package bootstrap

import (
	"bytes"
	"encoding/json"
	"github.com/zwhu/memlane/kit/aiinstaller"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestPrivateReadRejectsFIFOWithoutBlocking(t *testing.T) {
	path := filepath.Join(privateTestRoot(t), "state.fifo")
	requireNoError(t, syscall.Mkfifo(path, 0600))
	done := make(chan error, 1)
	go func() {
		_, err := aiinstaller.PrivateRead(path)
		done <- err
	}()
	select {
	case err := <-done:
		requireTestf(t, err != nil && strings.Contains(err.Error(), "private regular file"), "privateRead FIFO error = %v", err)
	case <-time.After(2 * time.Second):
		// Release a blocked open before reporting a regression.
		if fd, err := syscall.Open(path, syscall.O_WRONLY|syscall.O_NONBLOCK, 0); err == nil {
			_ = syscall.Close(fd)
		}
		t.Fatal("privateRead blocked opening a FIFO")
	}
}

func TestSelectionPersistence(t *testing.T) {
	const config = "/daily/runtime.json"
	cases := []struct {
		name  string
		check func(*testing.T, EnvironmentOptions, string)
	}{
		{"first choice and legacy dependencies", func(t *testing.T, opts EnvironmentOptions, file string) {
			_, err := LoadSelections(opts.Root, config)
			requireErrorIs(t, err, os.ErrNotExist)
			requireMissing(t, opts.Root)
			opts.SelectedAgents = []string{"codex", "pi"}
			requireNoError(t, SaveSelections(opts, config))
			requireSelection(t, opts.Root, config, true, "codex", "pi")
			_, err = LoadSelections(opts.Root, "/different/runtime.json")
			requireErrorIs(t, err, os.ErrNotExist)
			requireMissing(t, filepath.Join(opts.Root, "installation/installation.json"))
			writeBootstrapTestJSON(t, file, map[string]any{
				"schema": 1, "binding": selectionBinding(config), "selected_agents_configured": true,
				"selected_agents": []string{"codex", "antigravity"}, "python": "/existing/venv/bin/python",
				"uv": "/existing/uv", "source": "/existing/source", "archive": "/existing/archive",
				"model_cache": "/existing/model", "plugin": "/existing/plugin",
			})
			requireSelection(t, opts.Root, config, true, "codex", "antigravity")
			requireNoError(t, SaveSelectedAgents(opts.Root, config, []string{"pi"}))
			requireSelection(t, opts.Root, config, true, "pi")
			opts.SelectedAgents = []string{}
			requireNoError(t, SaveSelections(opts, config))
			requireSelection(t, opts.Root, config, true)
		}},
		{"normalize and preserve unknown fields", func(t *testing.T, opts EnvironmentOptions, file string) {
			requireNoError(t, SaveSelectedAgents(opts.Root, config, []string{"antigravity", "invalid", "codex", "codex"}))
			requireSelection(t, opts.Root, config, true, "codex", "antigravity")
			requireNoError(t, SaveSelections(opts, config))
			requireSelection(t, opts.Root, config, true, "codex", "antigravity")
			var doc map[string]json.RawMessage
			requireNoError(t, json.Unmarshal(readTestFile(t, file), &doc))
			doc["python"] = json.RawMessage(`"/usr/bin/python3"`)
			doc["uv"] = json.RawMessage(`"/usr/local/bin/uv"`)
			doc["future_field"] = json.RawMessage(`{"value":9007199254740993}`)
			writeBootstrapTestJSON(t, file, doc)
			requireNoError(t, SaveSelectedAgents(opts.Root, config, []string{"pi", "trae_ide"}))
			requireSelection(t, opts.Root, config, true, "trae_ide", "pi")
			requireTest(t, bytes.Contains(readTestFile(t, file), []byte("9007199254740993")), "lost precision in future_field")
			opts.SelectedAgents = []string{}
			requireNoError(t, SaveSelections(opts, config))
			requireSelection(t, opts.Root, config, true)
		}},
		{"legacy versus explicitly empty", func(t *testing.T, opts EnvironmentOptions, file string) {
			requireNoError(t, os.MkdirAll(filepath.Dir(file), 0700))
			writeBootstrapTestJSON(t, file, Selections{Schema: 1, Binding: selectionBinding(config), SelectedAgents: []string{"codex"}})
			requireSelection(t, opts.Root, config, false, "codex")
			requireNoError(t, SaveSelections(opts, config))
			requireSelection(t, opts.Root, config, false, "codex")
			requireNoError(t, SaveSelectedAgents(opts.Root, config, []string{}))
			requireSelection(t, opts.Root, config, true)
			requireNoError(t, SaveSelections(opts, config))
			requireSelection(t, opts.Root, config, true)
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			root := filepath.Join(privateTestRoot(t), "components")
			tc.check(t, EnvironmentOptions{Root: root}, selectionPath(root, config))
		})
	}
}

func requireSelection(t *testing.T, root, config string, configured bool, want ...string) {
	t.Helper()
	got, err := LoadSelections(root, config)
	requireNoError(t, err)
	requireTest(t, got.Schema == 1 && got.Binding == selectionBinding(config) &&
		got.SelectedAgentsConfigured == configured && slices.Equal(got.SelectedAgents, want), "unexpected selection", got)
}

func TestSelectionsProtectDailyStoreAndRejectPublicOrLinkedState(t *testing.T) {
	base := privateTestRoot(t)
	store := filepath.Join(base, "daily")
	requireNoError(t, os.Mkdir(store, 0700))
	requireTest(t, SaveSelections(EnvironmentOptions{Root: filepath.Join(store, "components"), ProtectedStore: store}, "daily") != nil, "selection state written inside content store")
	root := filepath.Join(base, "components")
	requireNoError(t, SaveSelections(EnvironmentOptions{Root: root}, "daily"))
	file := selectionPath(root, "daily")
	requireNoError(t, os.Chmod(file, 0644))
	if _, err := LoadSelections(root, "daily"); err == nil {
		t.Fatal("public state accepted")
	}
	requireNoError(t, os.Rename(file, file+".original"))
	requireNoError(t, os.Symlink(file+".original", file))
	if _, err := LoadSelections(root, "daily"); err == nil {
		t.Fatal("linked state accepted")
	}
}
