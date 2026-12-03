package setupcli

import (
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"testing"

	"github.com/zwhu/memlane/core/hooks"
	"github.com/zwhu/memlane/internal/controlplane"
	"github.com/zwhu/memlane/kit/agents"
)

func TestSetupCLISwitchStoreFastPathZeroHostEdits(t *testing.T) {
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	home := filepath.Join(base, "home")
	stateDir := filepath.Join(base, "state")
	storeA := filepath.Join(base, "store-a")
	storeB := filepath.Join(base, "store-b")
	profileDir := filepath.Join(home, ".codex")
	for _, dir := range []string{profileDir, stateDir, storeA, storeB, filepath.Join(base, "bin")} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	stableBin := filepath.Join(base, "bin", "Memlane")
	if err := os.WriteFile(stableBin, []byte("#!/bin/sh\nexit 0\n"), 0o700); err != nil {
		t.Fatal(err)
	}

	envFn := func(k string) string {
		if k == "MEMLANE_STATE_DIR" {
			return stateDir
		}
		return ""
	}
	host := agents.DetectedHost{Kind: agents.HostCodex, ProfileDir: profileDir, Detected: true}

	// Step 1: Connect Store A (writes V2 hooks.json + config.toml + hook-binding.json).
	newSess := func(storeRoot, gatewayURL string, flags map[string]string, installFn func(hooks.InstallOptions) (hooks.InstallResult, error)) *session {
		s := &session{
			Runner: Runner{
				Executable:          stableBin,
				HomeDir:             home,
				Environ:             envFn,
				DetectAgentsFn:      func(agents.DiscoveryOptions) []agents.DetectedHost { return []agents.DetectedHost{host} },
				ScanConflictsFn:     agents.ScanHostConflicts,
				InstallHostConfigFn: installFn,
			},
			envelope: &envelope{},
			options:  options{values: flags},
			ctx:      t.Context(),
			config: runtimeConfig{
				Root: storeRoot,
				Control: controlplane.Config{
					URL: gatewayURL,
				},
			},
		}
		return s
	}

	previewA := newSess(storeA, "http://127.0.0.1:18791", map[string]string{}, hooks.InstallHostConfig)
	previewA.configureHostHooks(agents.HostCodex, false)
	if previewA.Artifacts.ReviewedSHA == "" {
		t.Fatal("expected reviewed SHA from Store A preview")
	}
	applyA := newSess(storeA, "http://127.0.0.1:18791", map[string]string{
		"apply":        "true",
		"reviewed-sha": previewA.Artifacts.ReviewedSHA,
	}, hooks.InstallHostConfig)
	applyA.configureHostHooks(agents.HostCodex, false)

	hooksPath := filepath.Join(profileDir, "hooks.json")
	rawBefore, err := os.ReadFile(hooksPath)
	if err != nil {
		t.Fatal(err)
	}
	shaBefore := sha256.Sum256(rawBefore)

	// Step 2: Switch to Store B — host config is already V2, so Apply must NOT write host files.
	applyCalls := 0
	countingInstall := func(opts hooks.InstallOptions) (hooks.InstallResult, error) {
		if opts.Apply {
			applyCalls++
		}
		return hooks.InstallHostConfig(opts)
	}
	previewB := newSess(storeB, "http://127.0.0.1:18792", map[string]string{}, countingInstall)
	previewB.configureHostHooks(agents.HostCodex, false)
	if previewB.ExitCode != ExitActionRequired {
		t.Fatalf("expected Store B preview to require confirmation for binding update, got exit=%d blockers=%+v", previewB.ExitCode, previewB.Blockers)
	}
	applyB := newSess(storeB, "http://127.0.0.1:18792", map[string]string{
		"apply":        "true",
		"reviewed-sha": previewB.Artifacts.ReviewedSHA,
	}, countingInstall)
	applyB.configureHostHooks(agents.HostCodex, false)

	if applyCalls != 0 {
		t.Fatalf("expected 0 host file Apply calls on store switch fast-path, got %d", applyCalls)
	}
	rawAfter, err := os.ReadFile(hooksPath)
	if err != nil {
		t.Fatal(err)
	}
	shaAfter := sha256.Sum256(rawAfter)
	if hex.EncodeToString(shaBefore[:]) != hex.EncodeToString(shaAfter[:]) {
		t.Fatalf("hooks.json changed during store switch fast-path")
	}

	bindingPath, err := hooks.ResolveBindingFilePath(home, envFn)
	if err != nil {
		t.Fatal(err)
	}
	bf, entry, found, err := hooks.ReadHookBinding(bindingPath, agents.HostCodex, profileDir)
	if err != nil || !found {
		t.Fatalf("ReadHookBinding after store B switch: found=%v err=%v", found, err)
	}
	if bf.StoreRoot != storeB || entry.GatewayURL != "http://127.0.0.1:18792" {
		t.Fatalf("binding not switched to store B: file=%+v entry=%+v", bf, entry)
	}

	// Step 3: RemoveHookBinding cleans up host binding on disconnect.
	removed, err := hooks.RemoveHookBinding(bindingPath, agents.HostCodex, profileDir)
	if err != nil || !removed {
		t.Fatalf("RemoveHookBinding: removed=%v err=%v", removed, err)
	}
	_, _, found, err = hooks.ReadHookBinding(bindingPath, agents.HostCodex, profileDir)
	if err != nil || found {
		t.Fatalf("expected codex binding removed, found=%v err=%v", found, err)
	}
}
