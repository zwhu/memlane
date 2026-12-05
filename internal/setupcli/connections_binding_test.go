package setupcli

import (
	"bytes"
	"os"
	"path/filepath"
	"strconv"
	"testing"

	"github.com/zwhu/memlane/core/hooks"
	"github.com/zwhu/memlane/internal/controlplane"
	"github.com/zwhu/memlane/kit/agents"
)

func TestConnectSwitchStoreBinding(t *testing.T) {
	base, err := filepath.EvalSymlinks(t.TempDir())
	requireNoError(t, err)
	home, state := filepath.Join(base, "home"), filepath.Join(base, "state")
	profile, binary := filepath.Join(home, ".codex"), filepath.Join(base, "bin", "Memlane")
	writeExecutable(t, binary, "#!/bin/sh\nexit 0\n")
	stores := map[int]string{}
	for port, suffix := range map[int]string{18791: "a", 18792: "b", 18793: "c"} {
		stores[port] = filepath.Join(base, "store-"+suffix)
	}
	for _, dir := range []string{profile, state, stores[18791], stores[18792]} {
		requireNoError(t, os.MkdirAll(dir, 0700))
	}
	host := agents.DetectedHost{Kind: agents.HostCodex, ProfileDir: profile, Detected: true}
	env := onlyEnv("MEMLANE_STATE_DIR", state)
	hostWrites := 0
	connect := func(port int, reviewedSHA string) envelope {
		flags := map[string]string{}
		if reviewedSHA != "" {
			flags["apply"], flags["reviewed-sha"] = "true", reviewedSHA
		}
		s := session{
			Runner: Runner{
				Executable: binary, HomeDir: home, Environ: env,
				DetectAgentsFn:  func(agents.DiscoveryOptions) []agents.DetectedHost { return []agents.DetectedHost{host} },
				ScanConflictsFn: agents.ScanHostConflicts,
				InstallHostConfigFn: func(opts hooks.InstallOptions) (hooks.InstallResult, error) {
					if port != 18791 && opts.Apply {
						hostWrites++
					}
					return hooks.InstallHostConfig(opts)
				},
			},
			envelope: &envelope{}, options: options{values: flags}, ctx: t.Context(),
			config: runtimeConfig{Root: stores[port], Control: controlplane.Config{URL: "http://127.0.0.1:" + strconv.Itoa(port)}},
		}
		s.configureHostHooks(host.Kind, false)
		return *s.envelope
	}
	previewA := connect(18791, "")
	failIf(t, previewA.Artifacts.ReviewedSHA == "", "expected Store A reviewed SHA")
	connect(18791, previewA.Artifacts.ReviewedSHA)
	hooksPath := filepath.Join(profile, "hooks.json")
	before := readTestFile(t, hooksPath)
	previewB, previewC := connect(18792, ""), connect(18793, "")
	shaB, shaC := previewB.Artifacts.ReviewedSHA, previewC.Artifacts.ReviewedSHA
	failIf(t, previewB.ExitCode != ExitActionRequired || shaC == "" || shaC == shaB, "invalid store-specific previews: B=%+v C=%+v", previewB, previewC)
	stale := connect(18793, shaB)
	failIf(t, stale.ExitCode != ExitPreflightBlocked || !hasBlocker(stale, "reviewed_sha_mismatch"), "accepted Store B SHA for Store C: %+v", stale)
	connect(18792, shaB)
	failIf(t, hostWrites != 0 || !bytes.Equal(before, readTestFile(t, hooksPath)), "store switch edited host hooks, apply calls=%d", hostWrites)
	path, err := hooks.ResolveBindingFilePath(home, env)
	requireNoError(t, err)
	binding, entry, found, err := hooks.ReadHookBinding(path, host.Kind, profile)
	failIf(t, err != nil || !found, "cannot read switched binding: found=%v err=%v", found, err)
	failIf(t, binding.StoreRoot != stores[18792] || entry.GatewayURL != "http://127.0.0.1:18792", "incorrect switched binding: %+v %+v", binding, entry)
	removed, err := hooks.RemoveHookBinding(path, host.Kind, profile)
	failIf(t, err != nil || !removed, "disconnect failed: removed=%v err=%v", removed, err)
	_, _, found, err = hooks.ReadHookBinding(path, host.Kind, profile)
	failIf(t, err != nil || found, "binding persisted after disconnect: found=%v err=%v", found, err)
}

func TestConnectFormalExecutableTakesPriorityOverStagedDev(t *testing.T) {
	root := t.TempDir()
	stateDir, store := filepath.Join(root, "state"), filepath.Join(root, "store")
	host := agents.DetectedHost{Kind: agents.HostCodex, ProfileDir: filepath.Join(root, ".codex")}
	historical := filepath.Join(stateDir, "dev", "memlane")
	requireNoError(t, os.MkdirAll(filepath.Dir(historical), 0o700))
	requireNoError(t, os.WriteFile(historical, []byte("dev"), 0o700))
	if err := hooks.RecordSyncedHookBinaries(store, []hooks.SyncedHookBinary{{
		Host: host.Kind, ConfigDir: host.ProfileDir, BinaryPath: historical,
	}}); err != nil {
		t.Fatal(err)
	}
	s := &session{Runner: Runner{
		HomeDir: root,
		Environ: onlyEnv("MEMLANE_STATE_DIR", stateDir),
	}, config: runtimeConfig{Root: store}}
	for name, formal := range map[string]string{
		"app": "/Applications/Memlane.app/Contents/MacOS/Memlane",
		"cli": "/usr/local/bin/memlane",
	} {
		t.Run(name, func(t *testing.T) {
			s.Executable = formal
			if got := s.hookBinaryPath(host); got != formal {
				t.Fatalf("formal hook binary = %q, want %q", got, formal)
			}
			if got := s.hookConflictPolicyFor(host).HookBinaryPath; got != historical {
				t.Fatalf("expected the historical binary for migration, got %q", got)
			}
		})
	}
}
